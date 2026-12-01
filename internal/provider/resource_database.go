package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/basekick-labs/terraform-provider-arc/internal/client"
)

var (
	_ resource.Resource                = &databaseResource{}
	_ resource.ResourceWithImportState = &databaseResource{}
)

// NewDatabaseResource is arc_database.
func NewDatabaseResource() resource.Resource { return &databaseResource{} }

type databaseResource struct{ base }

type databaseModel struct {
	ID               types.String   `tfsdk:"id"`
	Name             types.String   `tfsdk:"name"`
	ForceDestroy     types.Bool     `tfsdk:"force_destroy"`
	MeasurementCount types.Int64    `tfsdk:"measurement_count"`
	Timeouts         timeouts.Value `tfsdk:"timeouts"`
}

var databaseNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

var reservedDatabaseNames = map[string]bool{"system": true, "internal": true, "_internal": true}

func (r *databaseResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_database"
}

func (r *databaseResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An Arc database. Destroying it deletes **all of its data**, so the provider refuses unless `force_destroy = true`.\n\n" +
			"Arc's server must also allow deletes (`delete.enabled = true`). On a cluster with a designated primary writer (local storage, or a single-writer shared bucket), " +
			"point the provider at the primary writer.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The database name.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Database name: a letter first, then letters, digits, `_` or `-`, at most 64 characters.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					stringvalidator.RegexMatches(databaseNameRE, "must start with a letter and contain only letters, digits, _ or -, at most 64 characters"),
				},
			},
			"force_destroy": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				MarkdownDescription: "Allow `terraform destroy` (or a replacement) to delete the database and all of its data. Default `false`.",
			},
			"measurement_count": schema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: "Number of measurements in the database.",
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{Delete: true}),
		},
	}
}

// databaseNodeCheck refuses database operations on a node that cannot see
// every database: on a local-storage cluster, a database with no data yet
// exists only on the primary writer.
func (r *databaseResource) databaseNodeCheck(ctx context.Context, diags *diag.Diagnostics) bool {
	if !r.data.getCluster().IsCluster() {
		return true
	}
	cs := r.data.refreshCluster(ctx)
	primary := cs.PrimaryWriter()
	if primary == "" && !r.sharedHotStorage(ctx) {
		// No designation reported (Arc 26.09 shows it only on the primary
		// itself), but the data is on local disks: only the primary will do.
		n, err := r.data.client.LocalNode(ctx)
		if err == nil && n.WriterState == "primary" {
			return true
		}
		diags.AddError("Not the primary writer",
			fmt.Sprintf("This Arc cluster keeps data on each node's local storage, and node %q is not the primary writer "+
				"(this Arc version does not report which node is). Databases are created on, and until they hold data only visible on, the primary writer. "+
				"Point endpoint at the primary writer.", cs.LocalNodeID))
		return false
	}
	if primary != "" && primary != cs.LocalNodeID {
		diags.AddError("Not the primary writer",
			fmt.Sprintf("This Arc cluster has a designated primary writer (%q), and the provider talks to node %q. "+
				"On such a cluster database operations belong on the primary writer: with local storage, a database holds no data yet exists only there. "+
				"Point endpoint at the primary writer.",
				primary, cs.LocalNodeID))
		return false
	}
	return true
}

// sharedHotStorage reports hot storage in an object store (S3, Azure, GCS),
// where every node sees every database.
func (r *databaseResource) sharedHotStorage(ctx context.Context) bool {
	h, err := r.data.client.Health(ctx)
	if err != nil || h.Storage == nil || h.Storage.Hot == nil {
		return false
	}
	return h.Storage.Hot.Backend != "" && h.Storage.Hot.Backend != "local"
}

func (r *databaseResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan databaseModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) || !r.databaseNodeCheck(ctx, &resp.Diagnostics) {
		return
	}
	name := plan.Name.ValueString()
	if reservedDatabaseNames[strings.ToLower(name)] {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Reserved database name", fmt.Sprintf("%q is reserved by Arc.", name))
		return
	}
	c := r.data.client
	_, err := c.CreateDatabase(ctx, name)
	ambiguous := false
	for attempt := 1; err != nil; attempt++ {
		switch {
		case client.IsAmbiguous(err) && attempt < 4:
			// Arc's own advice for a forwarded create with no answer: a
			// retry answers 409 if it was created.
			ambiguous = true
			_, err = c.CreateDatabase(ctx, name)
			continue
		case client.IsAlreadyExists(err) && ambiguous:
			err = nil
		case client.IsAmbiguous(err):
			resp.Diagnostics.AddError("Outcome of the database create is unknown",
				fmt.Sprintf("Arc did not answer three create attempts clearly (%v). Check GET /api/v1/databases/%s: "+
					"if the database exists, import it (terraform import arc_database.<name> %s); otherwise re-run apply.", err, name, name))
			return
		case client.IsAlreadyExists(err):
			existsError(&resp.Diagnostics, "Database "+name, fmt.Sprintf("terraform import arc_database.<name> %s", name), err)
			return
		default:
			errorDiag(&resp.Diagnostics, "Creating the database failed", err)
			return
		}
	}
	d, err := r.readBack(ctx, name)
	if err != nil {
		errorDiag(&resp.Diagnostics, "Database created, but reading it back failed", err)
		return
	}
	plan.ID = types.StringValue(name)
	plan.MeasurementCount = types.Int64Value(d.MeasurementCount)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *databaseResource) readBack(ctx context.Context, name string) (*client.Database, error) {
	var d *client.Database
	err := r.data.client.Poll(ctx, func() (bool, error) {
		got, err := r.data.client.GetDatabase(ctx, name)
		if client.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		d = got
		return true, nil
	})
	if client.IsPollTimeout(err) {
		return nil, fmt.Errorf("the create was accepted, but GET /api/v1/databases/%s does not show it", name)
	}
	return d, err
}

func (r *databaseResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state databaseModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) {
		return
	}
	name := state.Name.ValueString()
	if name == "" {
		name = state.ID.ValueString()
	}
	d, err := r.data.client.GetDatabase(ctx, name)
	if client.IsNotFound(err) {
		if !r.databaseNodeCheck(ctx, &resp.Diagnostics) {
			return
		}
		gone, cerr := confirmGone(ctx, r.data.client, func() error { _, e := r.data.client.GetDatabase(ctx, name); return e })
		if cerr != nil {
			errorDiag(&resp.Diagnostics, "Reading the database failed", cerr)
			return
		}
		if gone {
			resp.State.RemoveResource(ctx)
			return
		}
		d, err = r.data.client.GetDatabase(ctx, name)
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the database failed", err)
		return
	}
	state.ID = types.StringValue(name)
	state.Name = types.StringValue(name)
	state.MeasurementCount = types.Int64Value(d.MeasurementCount)
	if state.ForceDestroy.IsNull() {
		state.ForceDestroy = types.BoolValue(false)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *databaseResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	// Only force_destroy and timeouts can change in place.
	var plan, state databaseModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = state.ID
	plan.MeasurementCount = state.MeasurementCount
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *databaseResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state databaseModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) {
		return
	}
	name := state.Name.ValueString()
	if !state.ForceDestroy.ValueBool() {
		resp.Diagnostics.AddError("Refusing to delete the database",
			fmt.Sprintf("Deleting database %q deletes all of its data. Set force_destroy = true on the resource and apply that first, then destroy.", name))
		return
	}
	if !r.databaseNodeCheck(ctx, &resp.Diagnostics) {
		return
	}
	c := r.data.client
	if dc, err := c.DeleteConfig(ctx); err == nil && !dc.Enabled {
		resp.Diagnostics.AddError("Deletes are disabled on this Arc",
			"Arc refuses database deletes while delete.enabled = false in its configuration.")
		return
	}
	timeout, diags := state.Timeouts.Delete(ctx, 10*time.Minute)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ambiguous := false
	ambiguousRuns := 0
	for {
		err := c.DeleteDatabase(ctx, name)
		switch {
		case err == nil:
			return
		case client.IsNotFound(err):
			// Gone: either before we started, or by our own earlier attempt.
			return
		case client.IsAmbiguous(err):
			// The delete may have run partly; a retry finishes it or finds
			// it gone. A failure that repeats is a real one: report it.
			ambiguous = true
			if ambiguousRuns++; ambiguousRuns >= 3 {
				errorDiag(&resp.Diagnostics, "Deleting the database failed", err)
				return
			}
		case client.IsPreCommitRefusal(apiErr(err)):
			// do() already retried for the consistency timeout; keep going
			// within the delete timeout (a tier scan can hold the lifecycle).
		default:
			if s := strings.ToLower(err.Error()); strings.Contains(s, "not primary writer") {
				leader := r.data.getCluster().LeaderID()
				resp.Diagnostics.AddError("This node cannot delete databases",
					fmt.Sprintf("Arc deletes a database only on the primary writer (the Raft leader writer on a shared-storage cluster; currently %q), "+
						"and this Arc does not forward the delete. Point endpoint at that node to destroy databases. Arc said: %v", leader, err))
				return
			}
			errorDiag(&resp.Diagnostics, "Deleting the database failed", err)
			return
		}
		select {
		case <-ctx.Done():
			msg := "Deleting the database did not finish within the delete timeout."
			if ambiguous {
				msg += " An attempt may still be running on Arc; re-run destroy (a database already gone counts as deleted)."
			}
			resp.Diagnostics.AddError("Database delete timed out", msg)
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (r *databaseResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("force_destroy"), false)...)
}

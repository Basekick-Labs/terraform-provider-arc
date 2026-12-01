package provider

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/basekick-labs/terraform-provider-arc/internal/client"
)

// schedulerWarning is added when a policy is made active on an Arc whose
// schedulers cannot run it (they need a license).
func (b *base) schedulerWarning(diags *diag.Diagnostics, active bool, what string) {
	if !active {
		return
	}
	if cs := b.data.getCluster(); cs.IsCluster() {
		return // a cluster runs only with a valid license
	}
	// The schedulers need a valid license; /health reports a configured one
	// even when it has expired or failed.
	if h, err := b.data.client.Health(context.Background()); err == nil && (h.License == nil || !licenseUsable(h.License.Status)) {
		diags.AddWarning(what+" will not run on its own on this Arc",
			"Arc stores the policy, but its scheduler needs an Arc Enterprise license; without one it runs only when executed manually through the API.")
	}
}

// licenseUsable reports a /health license status under which Arc's
// schedulers run.
func licenseUsable(status string) bool {
	switch strings.ToLower(status) {
	case "active", "grace_period":
		return true
	}
	return false
}

// createByName runs a create for a resource whose name is unique in Arc and
// resolves an unknown outcome by looking the name up. create returns the
// object (or nil when Arc accepted it without one); find looks it up, with
// since set when only an object created by this attempt may match.
func createByName[T any](diags *diag.Diagnostics, what, importHint string,
	create func() (*T, error), find func(since *time.Time) (*T, error)) *T {
	start := time.Now()
	obj, err := create()
	ambiguous := false
	for attempt := 1; err != nil; attempt++ {
		switch {
		case client.IsAmbiguous(err) && attempt < 4:
			// The name is unique: re-sending cannot duplicate it, and a
			// "name taken" answer then means the earlier attempt landed.
			ambiguous = true
			obj, err = create()
		case client.IsAlreadyExists(err) && ambiguous, client.IsAmbiguous(err):
			found, ferr := find(&start)
			if ferr != nil || found == nil {
				ambiguousCreate(diags, what, "the list endpoint", err)
				return nil
			}
			return found
		case client.IsAlreadyExists(err):
			existsError(diags, strings.ToUpper(what[:1])+what[1:], importHint, err)
			return nil
		default:
			errorDiag(diags, "Creating the "+what+" failed", err)
			return nil
		}
	}
	if obj != nil {
		return obj
	}
	// Committed but not applied on this node yet (Arc answered 202): the
	// name alone identifies it.
	found, ferr := find(nil)
	if ferr != nil || found == nil {
		diags.AddError("The "+what+" was created but is not visible yet",
			fmt.Sprintf("Arc accepted the create but the node has not applied it within the consistency timeout. Import it once it shows up. (%v)", ferr))
		return nil
	}
	return found
}

// pollFind polls list until match finds one element.
func pollFind[T any](ctx context.Context, c *client.Client, list func() ([]T, error), match func(*T) bool) (*T, error) {
	var found *T
	err := c.Poll(ctx, func() (bool, error) {
		items, err := list()
		if err != nil {
			return false, err
		}
		for i := range items {
			if match(&items[i]) {
				found = &items[i]
				return true, nil
			}
		}
		return false, nil
	})
	if client.IsPollTimeout(err) {
		return nil, fmt.Errorf("not found")
	}
	return found, err
}

// ================= arc_retention_policy =================

var (
	_ resource.Resource                = &retentionResource{}
	_ resource.ResourceWithImportState = &retentionResource{}
)

// NewRetentionPolicyResource is arc_retention_policy.
func NewRetentionPolicyResource() resource.Resource { return &retentionResource{} }

type retentionResource struct{ base }

type retentionModel struct {
	ID            types.String `tfsdk:"id"`
	Name          types.String `tfsdk:"name"`
	Database      types.String `tfsdk:"database"`
	Measurement   types.String `tfsdk:"measurement"`
	RetentionDays types.Int64  `tfsdk:"retention_days"`
	BufferDays    types.Int64  `tfsdk:"buffer_days"`
	IsActive      types.Bool   `tfsdk:"is_active"`
}

func (r *retentionResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_retention_policy"
}

func (r *retentionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A retention policy: Arc deletes data older than `retention_days` (+ `buffer_days`) from a database or one measurement. " +
			"An active policy **deletes data**; its scheduler needs an Arc Enterprise license.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name":     schema.StringAttribute{Required: true, MarkdownDescription: "Unique policy name.", Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"database": schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"measurement": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "One measurement; leave unset for the whole database.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"retention_days": schema.Int64Attribute{Required: true, Validators: []validator.Int64{int64validator.AtLeast(1)}},
			"buffer_days": schema.Int64Attribute{
				Optional: true, Computed: true, Default: int64default.StaticInt64(0),
				MarkdownDescription: "Extra days kept beyond `retention_days`. Default 0.",
				Validators:          []validator.Int64{int64validator.AtLeast(0)},
			},
			"is_active": schema.BoolAttribute{
				Required:            true,
				MarkdownDescription: "Whether the policy runs. Required, because an active policy deletes data.",
			},
		},
	}
}

func (r *retentionResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m retentionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || m.RetentionDays.IsUnknown() || m.BufferDays.IsUnknown() || m.RetentionDays.IsNull() {
		return
	}
	if !m.BufferDays.IsNull() && m.RetentionDays.ValueInt64() <= m.BufferDays.ValueInt64() {
		resp.Diagnostics.AddAttributeError(path.Root("retention_days"), "retention_days must be greater than buffer_days", "")
	}
}

func (r *retentionResource) input(m retentionModel) client.RetentionPolicyInput {
	return client.RetentionPolicyInput{
		Name: m.Name.ValueString(), Database: m.Database.ValueString(), Measurement: stringPtr(m.Measurement),
		RetentionDays: m.RetentionDays.ValueInt64(), BufferDays: m.BufferDays.ValueInt64(), IsActive: m.IsActive.ValueBool(),
	}
}

func (r *retentionResource) fill(m *retentionModel, p *client.RetentionPolicy) {
	m.ID = types.StringValue(strconv.FormatInt(p.ID, 10))
	m.Name = types.StringValue(p.Name)
	m.Database = types.StringValue(p.Database)
	m.Measurement = optStringPtr(p.Measurement)
	m.RetentionDays = types.Int64Value(p.RetentionDays)
	m.BufferDays = types.Int64Value(p.BufferDays)
	m.IsActive = types.BoolValue(p.IsActive)
}

func (r *retentionResource) guard(ctx context.Context, diags *diag.Diagnostics) bool {
	return r.ready(ctx, diags) && r.policyKindReady(ctx, "retention", "retention policies", diags)
}

func (r *retentionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan retentionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	c := r.data.client
	in := r.input(plan)
	p := createByName(&resp.Diagnostics, "retention policy", "terraform import arc_retention_policy.<name> <id>",
		func() (*client.RetentionPolicy, error) {
			p, err := c.CreateRetentionPolicy(ctx, in)
			return p, client.FeatureError(err, "Retention policies", "retention.enabled = true")
		},
		func(since *time.Time) (*client.RetentionPolicy, error) {
			return pollFind(ctx, c, func() ([]client.RetentionPolicy, error) { return c.ListRetentionPolicies(ctx) },
				func(p *client.RetentionPolicy) bool {
					return p.Name == in.Name && (since == nil || createdSince(c, p.CreatedAt, *since))
				})
		})
	if p == nil {
		return
	}
	r.fill(&plan, p)
	r.schedulerWarning(&resp.Diagnostics, p.IsActive, "The retention policy")
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *retentionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state retentionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	c := r.data.client
	p, err := c.GetRetentionPolicy(ctx, id)
	if client.IsNotFound(err) {
		gone, cerr := confirmGone(ctx, c, func() error { _, e := c.GetRetentionPolicy(ctx, id); return e })
		if cerr != nil {
			errorDiag(&resp.Diagnostics, "Reading the retention policy failed", cerr)
			return
		}
		if gone {
			resp.State.RemoveResource(ctx)
			return
		}
		p, err = c.GetRetentionPolicy(ctx, id)
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the retention policy failed", client.FeatureError(err, "Retention policies", "retention.enabled = true"))
		return
	}
	r.fill(&state, p)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *retentionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state retentionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	c := r.data.client
	p, err := c.UpdateRetentionPolicy(ctx, id, r.input(plan))
	if err != nil {
		errorDiag(&resp.Diagnostics, "Updating the retention policy failed", err)
		return
	}
	if p == nil {
		if p, err = c.GetRetentionPolicy(ctx, id); err != nil {
			errorDiag(&resp.Diagnostics, "Reading the retention policy after the update failed", err)
			return
		}
	}
	r.fill(&plan, p)
	r.schedulerWarning(&resp.Diagnostics, p.IsActive && !state.IsActive.ValueBool(), "The retention policy")
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *retentionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state retentionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	if err := r.data.client.DeleteRetentionPolicy(ctx, id); err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the retention policy failed", err)
	}
}

func (r *retentionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if _, err := parseID(req.ID); err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// ================= arc_continuous_query =================

var (
	_ resource.Resource                = &cqResource{}
	_ resource.ResourceWithImportState = &cqResource{}
)

// NewContinuousQueryResource is arc_continuous_query.
func NewContinuousQueryResource() resource.Resource { return &cqResource{} }

type cqResource struct{ base }

type cqModel struct {
	ID                     types.String `tfsdk:"id"`
	Name                   types.String `tfsdk:"name"`
	Description            types.String `tfsdk:"description"`
	Database               types.String `tfsdk:"database"`
	SourceMeasurement      types.String `tfsdk:"source_measurement"`
	DestinationMeasurement types.String `tfsdk:"destination_measurement"`
	Query                  types.String `tfsdk:"query"`
	Interval               types.String `tfsdk:"interval"`
	TagColumns             types.List   `tfsdk:"tag_columns"`
	RetentionDays          types.Int64  `tfsdk:"retention_days"`
	DeleteSourceAfterDays  types.Int64  `tfsdk:"delete_source_after_days"`
	IsActive               types.Bool   `tfsdk:"is_active"`
}

func (r *cqResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_continuous_query"
}

func (r *cqResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A continuous query: Arc runs `query` every `interval` and writes the result to `destination_measurement`. " +
			"Its scheduler needs an Arc Enterprise license.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name":                    schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"description":             schema.StringAttribute{Optional: true, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"database":                schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.RegexMatches(databaseNameRE, "must be a valid database name")}},
			"source_measurement":      schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"destination_measurement": schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"query": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "SQL with the `{start_time}` and `{end_time}` placeholders, which Arc fills with each run's window.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(regexpMust(`\{start_time\}`), "must contain {start_time}"),
					stringvalidator.RegexMatches(regexpMust(`\{end_time\}`), "must contain {end_time}"),
				},
			},
			"interval": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "How often the query runs, as a duration (`1h`, `15m`). At least `10s`.",
				Validators:          []validator.String{minDurationValidator{min: 10 * time.Second}},
			},
			"tag_columns": schema.ListAttribute{
				Optional: true, ElementType: types.StringType,
				MarkdownDescription: "Result columns to treat as tags.",
			},
			"retention_days":           schema.Int64Attribute{Optional: true, Validators: []validator.Int64{int64validator.AtLeast(1)}},
			"delete_source_after_days": schema.Int64Attribute{Optional: true, Validators: []validator.Int64{int64validator.AtLeast(1)}},
			"is_active":                schema.BoolAttribute{Required: true},
		},
	}
}

func (r *cqResource) input(ctx context.Context, m cqModel, diags *diag.Diagnostics) client.ContinuousQueryInput {
	var tags []string
	if !m.TagColumns.IsNull() && !m.TagColumns.IsUnknown() {
		diags.Append(m.TagColumns.ElementsAs(ctx, &tags, false)...)
	}
	return client.ContinuousQueryInput{
		Name: m.Name.ValueString(), Description: stringPtr(m.Description), Database: m.Database.ValueString(),
		SourceMeasurement: m.SourceMeasurement.ValueString(), DestinationMeasurement: m.DestinationMeasurement.ValueString(),
		Query: m.Query.ValueString(), Interval: m.Interval.ValueString(), TagColumns: tags,
		RetentionDays: int64Ptr(m.RetentionDays), DeleteSourceAfterDays: int64Ptr(m.DeleteSourceAfterDays), IsActive: m.IsActive.ValueBool(),
	}
}

func (r *cqResource) fill(m *cqModel, q *client.ContinuousQuery) {
	m.ID = types.StringValue(strconv.FormatInt(q.ID, 10))
	m.Name = types.StringValue(q.Name)
	m.Description = optStringPtr(q.Description)
	m.Database = types.StringValue(q.Database)
	m.SourceMeasurement = types.StringValue(q.SourceMeasurement)
	m.DestinationMeasurement = types.StringValue(q.DestinationMeasurement)
	m.Query = types.StringValue(q.Query)
	// Keep the configured spelling of an equal duration (1h vs 60m).
	if cur, err1 := time.ParseDuration(m.Interval.ValueString()); err1 != nil || m.Interval.IsNull() || m.Interval.IsUnknown() {
		m.Interval = types.StringValue(q.Interval)
	} else if got, err2 := time.ParseDuration(q.Interval); err2 != nil || got != cur {
		m.Interval = types.StringValue(q.Interval)
	}
	// Arc reads an empty list back as null: keep the configured one.
	if len(q.TagColumns) == 0 {
		if m.TagColumns.IsUnknown() || (!m.TagColumns.IsNull() && len(m.TagColumns.Elements()) > 0) {
			m.TagColumns = types.ListNull(types.StringType)
		}
	} else {
		m.TagColumns = stringsToList(q.TagColumns)
	}
	m.RetentionDays = optInt64Ptr(q.RetentionDays)
	m.DeleteSourceAfterDays = optInt64Ptr(q.DeleteSourceAfterDays)
	m.IsActive = types.BoolValue(q.IsActive)
}

func (r *cqResource) guard(ctx context.Context, diags *diag.Diagnostics) bool {
	return r.ready(ctx, diags) && r.policyKindReady(ctx, "cq", "continuous queries", diags)
}

const cqFeature = "continuous_query.enabled = true"

func (r *cqResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan cqModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	in := r.input(ctx, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	c := r.data.client
	q := createByName(&resp.Diagnostics, "continuous query", "terraform import arc_continuous_query.<name> <id>",
		func() (*client.ContinuousQuery, error) {
			q, err := c.CreateContinuousQuery(ctx, in)
			return q, client.FeatureError(err, "Continuous queries", cqFeature)
		},
		func(since *time.Time) (*client.ContinuousQuery, error) {
			return pollFind(ctx, c, func() ([]client.ContinuousQuery, error) { return c.ListContinuousQueries(ctx) },
				func(q *client.ContinuousQuery) bool {
					return q.Name == in.Name && (since == nil || createdSince(c, q.CreatedAt, *since))
				})
		})
	if q == nil {
		return
	}
	r.fill(&plan, q)
	r.schedulerWarning(&resp.Diagnostics, q.IsActive, "The continuous query")
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *cqResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state cqModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	c := r.data.client
	q, err := c.GetContinuousQuery(ctx, id)
	if client.IsNotFound(err) {
		gone, cerr := confirmGone(ctx, c, func() error { _, e := c.GetContinuousQuery(ctx, id); return e })
		if cerr != nil {
			errorDiag(&resp.Diagnostics, "Reading the continuous query failed", cerr)
			return
		}
		if gone {
			resp.State.RemoveResource(ctx)
			return
		}
		q, err = c.GetContinuousQuery(ctx, id)
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the continuous query failed", client.FeatureError(err, "Continuous queries", cqFeature))
		return
	}
	r.fill(&state, q)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *cqResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state cqModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	in := r.input(ctx, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	c := r.data.client
	q, err := c.UpdateContinuousQuery(ctx, id, in)
	if err != nil {
		errorDiag(&resp.Diagnostics, "Updating the continuous query failed", err)
		return
	}
	if q == nil {
		if q, err = c.GetContinuousQuery(ctx, id); err != nil {
			errorDiag(&resp.Diagnostics, "Reading the continuous query after the update failed", err)
			return
		}
	}
	r.fill(&plan, q)
	r.schedulerWarning(&resp.Diagnostics, q.IsActive && !state.IsActive.ValueBool(), "The continuous query")
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *cqResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state cqModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	if err := r.data.client.DeleteContinuousQuery(ctx, id); err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the continuous query failed", err)
	}
}

func (r *cqResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if _, err := parseID(req.ID); err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

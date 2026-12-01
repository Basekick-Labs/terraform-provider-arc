package provider

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/basekick-labs/terraform-provider-arc/internal/client"
)

var rbacNameRE = regexpMust(`^[a-zA-Z][a-zA-Z0-9_-]{0,63}$`)

// Arc's database/measurement pattern: a name with an optional trailing *,
// a * with an optional suffix, or * alone.
var rbacPatternRE = regexpMust(`^[a-zA-Z0-9_-]+\*?$|^\*[a-zA-Z0-9_-]*$|^\*$`)

func (b *base) rbacGuard(ctx context.Context, diags *diag.Diagnostics) bool {
	return b.ready(ctx, diags) && b.needAuth(diags, "RBAC resources")
}

func idAttr() schema.StringAttribute {
	return schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}}
}

func readWithConfirm[T any](ctx context.Context, c *client.Client, get func() (*T, error)) (*T, bool, error) {
	v, err := get()
	if client.IsNotFound(err) {
		gone, cerr := confirmGone(ctx, c, func() error { _, e := get(); return e })
		if cerr != nil {
			return nil, false, cerr
		}
		if gone {
			return nil, true, nil
		}
		v, err = get()
	}
	return v, false, err
}

// ================= arc_organization =================

// NewOrganizationResource is arc_organization.
func NewOrganizationResource() resource.Resource { return &orgResource{} }

type orgResource struct{ base }

type orgModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
	Enabled     types.Bool   `tfsdk:"enabled"`
}

func (r *orgResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_organization"
}

func (r *orgResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An RBAC organization (Arc Enterprise, `rbac` license feature). Deleting it deletes its teams, roles, measurement permissions and memberships.",
		Attributes: map[string]schema.Attribute{
			"id": idAttr(),
			"name": schema.StringAttribute{Required: true, MarkdownDescription: "Unique name (case-sensitive): a letter, then letters, digits, `_` or `-`, at most 64 characters.",
				Validators: []validator.String{stringvalidator.RegexMatches(rbacNameRE, "must start with a letter and contain only letters, digits, _ or -, at most 64 characters")}},
			"description": schema.StringAttribute{Optional: true, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"enabled":     schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true)},
		},
	}
}

func (r *orgResource) fill(m *orgModel, o *client.Organization) {
	m.ID = types.StringValue(strconv.FormatInt(o.ID, 10))
	m.Name = types.StringValue(o.Name)
	m.Description = optString(o.Description)
	m.Enabled = types.BoolValue(o.Enabled)
}

func (r *orgResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan orgModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	c := r.data.client
	in := client.OrgInput{Name: plan.Name.ValueString(), Description: plan.Description.ValueString()}
	o := createByName(&resp.Diagnostics, "organization", "terraform import arc_organization.<name> <id>",
		func() (*client.Organization, error) { return c.CreateOrganization(ctx, in) },
		func(since *time.Time) (*client.Organization, error) {
			return pollFind(ctx, c, func() ([]client.Organization, error) { return c.ListOrganizations(ctx) },
				func(o *client.Organization) bool {
					return o.Name == in.Name && (since == nil || createdSince(c, o.CreatedAt, *since))
				})
		})
	if o == nil {
		return
	}
	if !plan.Enabled.ValueBool() {
		f := false
		if err := c.UpdateOrganization(ctx, o.ID, client.NamedUpdate{Enabled: &f}); err != nil {
			r.fill(&plan, o)
			resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
			errorDiag(&resp.Diagnostics, "Organization created, but disabling it failed", err)
			return
		}
		o.Enabled = false
	}
	r.fill(&plan, o)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *orgResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state orgModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	o, gone, err := readWithConfirm(ctx, r.data.client, func() (*client.Organization, error) { return r.data.client.GetOrganization(ctx, id) })
	if gone {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the organization failed", err)
		return
	}
	r.fill(&state, o)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *orgResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state orgModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	if err := r.data.client.UpdateOrganization(ctx, id, namedUpdate(plan.Name, state.Name, plan.Description, state.Description, plan.Enabled, state.Enabled)); err != nil {
		errorDiag(&resp.Diagnostics, "Updating the organization failed", err)
		return
	}
	// PATCH answers with a message only; the plan is the new state.
	plan.ID = state.ID
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *orgResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state orgModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	if err := r.data.client.DeleteOrganization(ctx, id); err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the organization failed", err)
	}
}

func (r *orgResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importNumericID(ctx, req, resp)
}

func importNumericID(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if _, err := parseID(req.ID); err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// namedUpdate builds a PATCH body with only the changed fields. A removed
// description is sent as "".
func namedUpdate(pn, sn, pd, sd types.String, pe, se types.Bool) client.NamedUpdate {
	var u client.NamedUpdate
	if !pn.Equal(sn) {
		v := pn.ValueString()
		u.Name = &v
	}
	if !pd.Equal(sd) {
		v := pd.ValueString()
		u.Description = &v
	}
	if !pe.Equal(se) {
		v := pe.ValueBool()
		u.Enabled = &v
	}
	return u
}

// ================= arc_team =================

// NewTeamResource is arc_team.
func NewTeamResource() resource.Resource { return &teamResource{} }

type teamResource struct{ base }

type teamModel struct {
	ID             types.String `tfsdk:"id"`
	OrganizationID types.Int64  `tfsdk:"organization_id"`
	Name           types.String `tfsdk:"name"`
	Description    types.String `tfsdk:"description"`
	Enabled        types.Bool   `tfsdk:"enabled"`
}

func (r *teamResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_team"
}

func (r *teamResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An RBAC team in an organization (Arc Enterprise). Deleting it deletes its roles, measurement permissions and memberships.",
		Attributes: map[string]schema.Attribute{
			"id": idAttr(),
			"organization_id": schema.Int64Attribute{Required: true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()}},
			"name": schema.StringAttribute{Required: true, MarkdownDescription: "Unique within the organization.",
				Validators: []validator.String{stringvalidator.RegexMatches(rbacNameRE, "must start with a letter and contain only letters, digits, _ or -, at most 64 characters")}},
			"description": schema.StringAttribute{Optional: true, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"enabled":     schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true)},
		},
	}
}

func (r *teamResource) fill(m *teamModel, t *client.Team) {
	m.ID = types.StringValue(strconv.FormatInt(t.ID, 10))
	m.OrganizationID = types.Int64Value(t.OrganizationID)
	m.Name = types.StringValue(t.Name)
	m.Description = optString(t.Description)
	m.Enabled = types.BoolValue(t.Enabled)
}

func (r *teamResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan teamModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	c := r.data.client
	org := plan.OrganizationID.ValueInt64()
	in := client.OrgInput{Name: plan.Name.ValueString(), Description: plan.Description.ValueString()}
	t := createByName(&resp.Diagnostics, "team", "terraform import arc_team.<name> <id>",
		func() (*client.Team, error) { return c.CreateTeam(ctx, org, in) },
		func(since *time.Time) (*client.Team, error) {
			return pollFind(ctx, c, func() ([]client.Team, error) { return c.ListTeams(ctx, org) },
				func(t *client.Team) bool {
					return t.Name == in.Name && (since == nil || createdSince(c, t.CreatedAt, *since))
				})
		})
	if t == nil {
		return
	}
	if !plan.Enabled.ValueBool() {
		f := false
		if err := c.UpdateTeam(ctx, t.ID, client.NamedUpdate{Enabled: &f}); err != nil {
			r.fill(&plan, t)
			resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
			errorDiag(&resp.Diagnostics, "Team created, but disabling it failed", err)
			return
		}
		t.Enabled = false
	}
	r.fill(&plan, t)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *teamResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state teamModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	t, gone, err := readWithConfirm(ctx, r.data.client, func() (*client.Team, error) { return r.data.client.GetTeam(ctx, id) })
	if gone {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the team failed", err)
		return
	}
	r.fill(&state, t)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *teamResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state teamModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	if err := r.data.client.UpdateTeam(ctx, id, namedUpdate(plan.Name, state.Name, plan.Description, state.Description, plan.Enabled, state.Enabled)); err != nil {
		errorDiag(&resp.Diagnostics, "Updating the team failed", err)
		return
	}
	plan.ID = state.ID
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *teamResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state teamModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	if err := r.data.client.DeleteTeam(ctx, id); err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the team failed", err)
	}
}

func (r *teamResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importNumericID(ctx, req, resp)
}

// ================= arc_role =================

// NewRoleResource is arc_role.
func NewRoleResource() resource.Resource { return &roleResource{} }

type roleResource struct{ base }

type roleModel struct {
	ID              types.String `tfsdk:"id"`
	TeamID          types.Int64  `tfsdk:"team_id"`
	DatabasePattern types.String `tfsdk:"database_pattern"`
	Permissions     types.Set    `tfsdk:"permissions"`
}

func (r *roleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_role"
}

func (r *roleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An RBAC role: what a team may do on databases matching a pattern (Arc Enterprise). " +
			"Arc does not keep roles unique, so if a create's outcome is unknown the provider stops rather than risk a duplicate.",
		Attributes: map[string]schema.Attribute{
			"id": idAttr(),
			"team_id": schema.Int64Attribute{Required: true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()}},
			"database_pattern": schema.StringAttribute{Required: true,
				MarkdownDescription: "A database name, a prefix ending in `*` (`prod_*`), `*` with a suffix, or `*`.",
				Validators:          []validator.String{stringvalidator.RegexMatches(rbacPatternRE, "must be a name, name*, *suffix or *")}},
			"permissions": schema.SetAttribute{Required: true, ElementType: types.StringType,
				MarkdownDescription: "At least one of `read`, `write`, `delete`, `admin`."},
		},
	}
}

func (r *roleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m roleModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if !resp.Diagnostics.HasError() {
		validatePermissionSet(ctx, m.Permissions, false, path.Root("permissions"), &resp.Diagnostics)
	}
}

func (r *roleResource) fill(m *roleModel, ro *client.Role) {
	m.ID = types.StringValue(strconv.FormatInt(ro.ID, 10))
	m.TeamID = types.Int64Value(ro.TeamID)
	m.DatabasePattern = types.StringValue(ro.DatabasePattern)
	m.Permissions = stringsToSet(ro.Permissions)
}

func (r *roleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan roleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	in := client.RoleInput{DatabasePattern: plan.DatabasePattern.ValueString(), Permissions: setToStrings(ctx, plan.Permissions, &resp.Diagnostics)}
	ro, err := r.data.client.CreateRole(ctx, plan.TeamID.ValueInt64(), in)
	if client.IsAmbiguous(err) {
		resp.Diagnostics.AddError("Outcome of the role create is unknown",
			fmt.Sprintf("%v\n\nArc does not keep roles unique, so the provider will not retry. Check GET /api/v1/rbac/teams/%d/roles: "+
				"if the role is there, import it (terraform import arc_role.<name> <id>); otherwise re-run apply.", err, plan.TeamID.ValueInt64()))
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Creating the role failed", err)
		return
	}
	if ro == nil {
		resp.Diagnostics.AddError("Creating the role failed", "Arc's answer carried no role.")
		return
	}
	r.fill(&plan, ro)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *roleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state roleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	ro, gone, err := readWithConfirm(ctx, r.data.client, func() (*client.Role, error) { return r.data.client.GetRole(ctx, id) })
	if gone {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the role failed", err)
		return
	}
	r.fill(&state, ro)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *roleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state roleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	in := client.RoleInput{DatabasePattern: plan.DatabasePattern.ValueString(), Permissions: setToStrings(ctx, plan.Permissions, &resp.Diagnostics)}
	if err := r.data.client.UpdateRole(ctx, id, in); err != nil {
		errorDiag(&resp.Diagnostics, "Updating the role failed", err)
		return
	}
	plan.ID = state.ID
	plan.Permissions = stringsToSet(in.Permissions)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *roleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state roleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	if err := r.data.client.DeleteRole(ctx, id); err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the role failed", err)
	}
}

func (r *roleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importNumericID(ctx, req, resp)
}

// ================= arc_measurement_permission =================

// NewMeasurementPermissionResource is arc_measurement_permission.
func NewMeasurementPermissionResource() resource.Resource { return &mpResource{} }

type mpResource struct{ base }

type mpModel struct {
	ID                 types.String `tfsdk:"id"`
	RoleID             types.Int64  `tfsdk:"role_id"`
	MeasurementPattern types.String `tfsdk:"measurement_pattern"`
	Permissions        types.Set    `tfsdk:"permissions"`
}

func (r *mpResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_measurement_permission"
}

func (r *mpResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Narrows a role to measurements matching a pattern (Arc Enterprise). Arc has no update for these, so any change replaces it. " +
			"Import with `<role_id>/<id>`.",
		Attributes: map[string]schema.Attribute{
			"id": idAttr(),
			"role_id": schema.Int64Attribute{Required: true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()}},
			"measurement_pattern": schema.StringAttribute{Required: true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.RegexMatches(rbacPatternRE, "must be a name, name*, *suffix or *")}},
			"permissions": schema.SetAttribute{Required: true, ElementType: types.StringType,
				PlanModifiers: []planmodifier.Set{setplanmodifier.RequiresReplace()}},
		},
	}
}

func (r *mpResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m mpModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if !resp.Diagnostics.HasError() {
		validatePermissionSet(ctx, m.Permissions, false, path.Root("permissions"), &resp.Diagnostics)
	}
}

func (r *mpResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan mpModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	role := plan.RoleID.ValueInt64()
	in := client.MeasurementPermissionInput{MeasurementPattern: plan.MeasurementPattern.ValueString(), Permissions: setToStrings(ctx, plan.Permissions, &resp.Diagnostics)}
	mp, err := r.data.client.CreateMeasurementPermission(ctx, role, in)
	if client.IsAmbiguous(err) {
		resp.Diagnostics.AddError("Outcome of the measurement permission create is unknown",
			fmt.Sprintf("%v\n\nArc does not keep measurement permissions unique, so the provider will not retry. Check GET /api/v1/rbac/roles/%d/measurements: "+
				"if it is there, import it (terraform import arc_measurement_permission.<name> %d/<id>); otherwise re-run apply.", err, role, role))
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Creating the measurement permission failed", err)
		return
	}
	if mp == nil {
		resp.Diagnostics.AddError("Creating the measurement permission failed", "Arc's answer carried no measurement permission.")
		return
	}
	plan.ID = types.StringValue(strconv.FormatInt(mp.ID, 10))
	plan.Permissions = stringsToSet(mp.Permissions)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *mpResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state mpModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	c := r.data.client
	role := state.RoleID.ValueInt64()
	find := func() (*client.MeasurementPermission, error) {
		list, err := c.ListMeasurementPermissions(ctx, role)
		if err != nil {
			return nil, err
		}
		for i := range list {
			if list[i].ID == id {
				return &list[i], nil
			}
		}
		return nil, &client.APIError{Status: 404, Message: "measurement permission not found", Method: "GET", Path: "/api/v1/rbac/roles/" + strconv.FormatInt(role, 10) + "/measurements"}
	}
	mp, gone, err := readWithConfirm(ctx, c, find)
	if gone {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the measurement permission failed", err)
		return
	}
	state.MeasurementPattern = types.StringValue(mp.MeasurementPattern)
	state.Permissions = stringsToSet(mp.Permissions)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *mpResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError("Measurement permissions cannot be updated", "Every attribute forces replacement; this is a provider bug.")
}

func (r *mpResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state mpModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
		return
	}
	if err := r.data.client.DeleteMeasurementPermission(ctx, id); err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the measurement permission failed", err)
	}
}

func (r *mpResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	role, id, err := parsePair(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", "Import a measurement permission as <role_id>/<id>: "+err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), strconv.FormatInt(id, 10))...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("role_id"), role)...)
}

// ================= arc_token_team_membership =================

// NewTokenTeamMembershipResource is arc_token_team_membership.
func NewTokenTeamMembershipResource() resource.Resource { return &membershipResource{} }

type membershipResource struct{ base }

type membershipModel struct {
	ID      types.String `tfsdk:"id"`
	TokenID types.Int64  `tfsdk:"token_id"`
	TeamID  types.Int64  `tfsdk:"team_id"`
}

func (r *membershipResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_token_team_membership"
}

func (r *membershipResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Makes a token a member of an RBAC team, so it gets the team's roles (Arc Enterprise). Import with `<token_id>/<team_id>`.",
		Attributes: map[string]schema.Attribute{
			"id": idAttr(),
			"token_id": schema.Int64Attribute{Required: true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()}},
			"team_id": schema.Int64Attribute{Required: true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()}},
		},
	}
}

func membershipID(token, team int64) string {
	return strconv.FormatInt(token, 10) + "/" + strconv.FormatInt(team, 10)
}

func (r *membershipResource) isMember(ctx context.Context, token, team int64) (bool, error) {
	teams, err := r.data.client.TokenTeams(ctx, token)
	if err != nil {
		return false, err
	}
	return slices.Contains(teams, team), nil
}

func (r *membershipResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan membershipModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	token, team := plan.TokenID.ValueInt64(), plan.TeamID.ValueInt64()
	c := r.data.client
	err := c.AddTokenToTeam(ctx, token, team)
	if client.IsAmbiguous(err) {
		// The pair is the identity: retrying is safe.
		if err = c.AddTokenToTeam(ctx, token, team); client.IsAlreadyExists(err) {
			err = nil
		}
	}
	if client.IsAlreadyExists(err) {
		existsError(&resp.Diagnostics, "The membership", fmt.Sprintf("terraform import arc_token_team_membership.<name> %s", membershipID(token, team)), err)
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Adding the token to the team failed", err)
		return
	}
	plan.ID = types.StringValue(membershipID(token, team))
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *membershipResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state membershipModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	token, team := state.TokenID.ValueInt64(), state.TeamID.ValueInt64()
	c := r.data.client
	read := func() error {
		ok, err := r.isMember(ctx, token, team)
		if err != nil {
			return err
		}
		if !ok {
			return &client.APIError{Status: 404, Message: "membership not found"}
		}
		return nil
	}
	err := read()
	if client.IsNotFound(err) {
		gone, cerr := confirmGone(ctx, c, read)
		if cerr != nil {
			errorDiag(&resp.Diagnostics, "Reading the membership failed", cerr)
			return
		}
		if gone {
			resp.State.RemoveResource(ctx)
			return
		}
		err = nil
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the membership failed", err)
		return
	}
	state.ID = types.StringValue(membershipID(token, team))
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *membershipResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError("Memberships cannot be updated", "Every attribute forces replacement; this is a provider bug.")
}

func (r *membershipResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state membershipModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.rbacGuard(ctx, &resp.Diagnostics) {
		return
	}
	err := r.data.client.RemoveTokenFromTeam(ctx, state.TokenID.ValueInt64(), state.TeamID.ValueInt64())
	if err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Removing the token from the team failed", err)
	}
}

func (r *membershipResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	token, team, err := parsePair(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", "Import a membership as <token_id>/<team_id>: "+err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("token_id"), token)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("team_id"), team)...)
}

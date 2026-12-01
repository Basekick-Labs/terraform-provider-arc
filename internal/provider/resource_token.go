package provider

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/basekick-labs/terraform-provider-arc/internal/client"
)

var (
	_ resource.Resource                = &tokenResource{}
	_ resource.ResourceWithImportState = &tokenResource{}
	_ resource.ResourceWithModifyPlan  = &tokenResource{}
)

// NewTokenResource is arc_token.
func NewTokenResource() resource.Resource { return &tokenResource{} }

type tokenResource struct{ base }

type tokenModel struct {
	ID               types.String `tfsdk:"id"`
	Name             types.String `tfsdk:"name"`
	Description      types.String `tfsdk:"description"`
	Permissions      types.Set    `tfsdk:"permissions"`
	ExpiresAt        types.String `tfsdk:"expires_at"`
	RotationTriggers types.Map    `tfsdk:"rotation_triggers"`
	Value            types.String `tfsdk:"value"`
	Enabled          types.Bool   `tfsdk:"enabled"`
	CreatedAt        types.String `tfsdk:"created_at"`
	NodeLocal        types.Bool   `tfsdk:"node_local"`
}

// expiryTolerance absorbs the clock difference between Terraform and Arc,
// which computes the expiry from its own clock.
const expiryTolerance = 120 * time.Second

func (r *tokenResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_token"
}

func (r *tokenResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An Arc API token. The secret is in `value`: Arc shows it only when the token is created or rotated, " +
			"so it is kept in Terraform state. Use a state backend that encrypts at rest.\n\n" +
			"The provider refuses to rotate, delete or remove `admin` from the token it is itself configured with.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Arc's numeric token ID.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Token name, unique in Arc.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"description": schema.StringAttribute{
				Optional:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"permissions": schema.SetAttribute{
				Required:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Coarse permissions: any of `read`, `write`, `delete`, `admin`. " +
					"An empty set makes a token whose access comes only from RBAC team memberships.",
				Validators: nil,
			},
			"expires_at": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Expiry as an RFC 3339 timestamp. Arc cannot remove an expiry once set, so removing this replaces the token. " +
					"Use a fixed time (or the `time_offset` resource), not `timestamp()`, which changes on every plan.",
				Validators: []validator.String{rfc3339Validator{}},
			},
			"rotation_triggers": schema.MapAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "Arbitrary values; changing any of them rotates the secret (the token keeps its ID). Adding triggers to a token that had none, for example after an import, or removing them all, does not rotate it.",
			},
			"value": schema.StringAttribute{
				Computed:            true,
				Sensitive:           true,
				MarkdownDescription: "The secret. Null after `terraform import`: Arc cannot show it again (rotate to get a new one).",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"enabled": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "False once the token was revoked. A revoke cannot be undone, so a revoked token is replaced.",
			},
			"created_at": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"node_local": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "True for a token created before its node joined a cluster: it exists on that node only. The provider refuses to manage such tokens.",
			},
		},
	}
}

func (r *tokenResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m tokenModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	validatePermissionSet(ctx, m.Permissions, true, path.Root("permissions"), &resp.Diagnostics)
}

func (r *tokenResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state tokenModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !state.Enabled.IsNull() && !state.Enabled.ValueBool() {
		// Terraform replaces only when the planned value differs from the
		// prior one, so plan the replacement token as enabled.
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("enabled"), types.BoolValue(true))...)
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("enabled"))
		return
	}
	if !state.ExpiresAt.IsNull() && plan.ExpiresAt.IsNull() {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("expires_at"))
		return
	}
	// Keep a known expiry within tolerance of Arc's value from showing a diff.
	if !plan.ExpiresAt.IsNull() && !plan.ExpiresAt.IsUnknown() && !state.ExpiresAt.IsNull() &&
		sameInstant(plan.ExpiresAt.ValueString(), state.ExpiresAt.ValueString()) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("expires_at"), state.ExpiresAt)...)
	}
	if rotationRequested(plan.RotationTriggers, state.RotationTriggers) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("value"), types.StringUnknown())...)
	}
	plan.Enabled = state.Enabled
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("enabled"), state.Enabled)...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("node_local"), state.NodeLocal)...)
}

func (r *tokenResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan tokenModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) || !r.needAuth(&resp.Diagnostics, "Tokens") {
		return
	}
	in := client.TokenCreate{
		Name:        plan.Name.ValueString(),
		Description: plan.Description.ValueString(),
		Permissions: setToStrings(ctx, plan.Permissions, &resp.Diagnostics),
	}
	if in.Permissions == nil {
		in.Permissions = []string{}
	}
	if !plan.ExpiresAt.IsNull() {
		ein, err := expiresIn(plan.ExpiresAt.ValueString())
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("expires_at"), "Invalid expiry", err.Error())
			return
		}
		in.ExpiresIn = ein
	}
	if resp.Diagnostics.HasError() {
		return
	}
	c := r.data.client
	start := time.Now()
	secret, err := c.CreateToken(ctx, in)
	ambiguous := false
	for attempt := 1; err != nil; attempt++ {
		switch {
		case client.IsAmbiguous(err) && attempt < 4:
			ambiguous = true
			secret, err = c.CreateToken(ctx, in)
		case client.IsAlreadyExists(err) && ambiguous, client.IsAmbiguous(err):
			// It may exist, and Arc showed its secret to nobody: find it
			// and rotate it to get a secret only this run knows.
			info, ferr := r.findByName(ctx, in.Name, &start)
			if ferr != nil {
				ambiguousCreate(&resp.Diagnostics, "token", "GET /api/v1/auth/tokens", fmt.Errorf("%v; then: %v", err, ferr))
				return
			}
			secret, err = c.RotateToken(ctx, info.ID)
			if err != nil {
				errorDiag(&resp.Diagnostics, "The token exists, but rotating it to recover a secret failed", err)
				return
			}
		case client.IsAlreadyExists(err):
			existsError(&resp.Diagnostics, "Token "+in.Name, "terraform import arc_token.<name> <id>   # find the id with GET /api/v1/auth/tokens", err)
			return
		default:
			errorDiag(&resp.Diagnostics, "Creating the token failed", err)
			return
		}
	}
	// The secret exists from here on: whatever happens next, keep it.
	plan.Value = types.StringValue(secret)
	// Names are unique in Arc, so after a definite success the name alone
	// identifies the token (no clock comparison: Arc's clock may differ).
	info, err := r.findByName(ctx, in.Name, nil)
	if err != nil {
		// Save what we have: the next run finds the ID by name (Read and
		// Delete handle a null ID), and the secret is not lost.
		plan.ID = types.StringNull()
		plan.Enabled = types.BoolNull()
		plan.CreatedAt = types.StringNull()
		plan.NodeLocal = types.BoolNull()
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
		resp.Diagnostics.AddError("Token created, but finding its ID failed",
			fmt.Sprintf("%v\n\nThe token and its secret are saved in state without an ID; the next plan or apply looks the ID up by name.", err))
		return
	}
	r.fill(&plan, info)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// findByName finds a cluster token by name, waiting for it to become
// visible. With start set (resolving an unknown outcome), only a token
// created since start counts. A node-local token is never matched.
func (r *tokenResource) findByName(ctx context.Context, name string, start *time.Time) (*client.TokenInfo, error) {
	var found *client.TokenInfo
	err := r.data.client.Poll(ctx, func() (bool, error) {
		list, err := r.data.client.ListTokens(ctx)
		if err != nil {
			return false, err
		}
		for i := range list {
			t := &list[i]
			if t.Name == name && !t.NodeLocal && (start == nil || createdSince(r.data.client, t.CreatedAt, *start)) {
				found = t
				return true, nil
			}
		}
		return false, nil
	})
	if client.IsPollTimeout(err) {
		return nil, fmt.Errorf("%w: no cluster token named %q appeared in GET /api/v1/auth/tokens", errTokenNotFound, name)
	}
	return found, err
}

// errTokenNotFound: the lookup ran and the token is not there. Any other
// lookup error says nothing about whether the token exists.
var errTokenNotFound = errors.New("token not found")

func (r *tokenResource) fill(m *tokenModel, t *client.TokenInfo) {
	m.ID = types.StringValue(strconv.FormatInt(t.ID, 10))
	m.Name = types.StringValue(t.Name)
	m.Description = optString(t.Description)
	m.Permissions = stringsToSet(t.Permissions)
	m.Enabled = types.BoolValue(t.Enabled)
	m.CreatedAt = types.StringValue(t.CreatedAt)
	m.NodeLocal = types.BoolValue(t.NodeLocal)
	switch {
	case t.ExpiresAt == nil || *t.ExpiresAt == "":
		m.ExpiresAt = types.StringNull()
	case !m.ExpiresAt.IsNull() && !m.ExpiresAt.IsUnknown() && sameInstant(m.ExpiresAt.ValueString(), *t.ExpiresAt):
		// Within tolerance of the configured value: keep the configured text.
	default:
		m.ExpiresAt = types.StringValue(*t.ExpiresAt)
	}
}

func (r *tokenResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state tokenModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) || !r.needAuth(&resp.Diagnostics, "Tokens") {
		return
	}
	if state.ID.IsNull() {
		// A create that could not find its ID: find it by name now.
		info, err := r.findByName(ctx, state.Name.ValueString(), nil)
		if errors.Is(err, errTokenNotFound) {
			resp.State.RemoveResource(ctx)
			return
		}
		if err != nil {
			// Keep the state (and the secret in it): the token may exist.
			errorDiag(&resp.Diagnostics, "Looking up the token by name failed", err)
			return
		}
		state.ID = types.StringValue(strconv.FormatInt(info.ID, 10))
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid token ID in state", err)
		return
	}
	c := r.data.client
	t, err := c.GetToken(ctx, id)
	if client.IsNotFound(err) {
		gone, cerr := confirmGone(ctx, c, func() error { _, e := c.GetToken(ctx, id); return e })
		if cerr != nil {
			errorDiag(&resp.Diagnostics, "Reading the token failed", cerr)
			return
		}
		if gone {
			resp.State.RemoveResource(ctx)
			return
		}
		t, err = c.GetToken(ctx, id)
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the token failed", err)
		return
	}
	if t.NodeLocal {
		resp.Diagnostics.AddError("Node-local token",
			fmt.Sprintf("Token %d (%q) exists only on node %q: it was created before the node joined a cluster. "+
				"The provider manages cluster tokens only. Remove it from state (terraform state rm) and create a new token.", t.ID, t.Name, t.NodeID))
		return
	}
	r.fill(&state, t)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *tokenResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state tokenModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) || !r.needAuth(&resp.Diagnostics, "Tokens") {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid token ID in state", err)
		return
	}
	newPerms := setToStrings(ctx, plan.Permissions, &resp.Diagnostics)
	if newPerms == nil {
		newPerms = []string{}
	}
	rotate := rotationRequested(plan.RotationTriggers, state.RotationTriggers)
	if id == r.data.selfTokenID {
		if rotate {
			resp.Diagnostics.AddError("Refusing to rotate the provider's own token",
				"The provider is configured with this token; rotating it would lock the provider out mid-apply.")
			return
		}
		if !slices.Contains(newPerms, "admin") {
			resp.Diagnostics.AddError("Refusing to remove admin from the provider's own token",
				"The provider is configured with this token and needs admin.")
			return
		}
	}
	var u client.TokenUpdate
	changed := false
	if !plan.Name.Equal(state.Name) {
		n := plan.Name.ValueString()
		u.Name, changed = &n, true
	}
	if !plan.Description.Equal(state.Description) {
		d := plan.Description.ValueString()
		u.Description, changed = &d, true
	}
	if !slices.Equal(newPerms, setToStrings(ctx, state.Permissions, &resp.Diagnostics)) {
		u.Permissions, changed = &newPerms, true
	}
	if !plan.ExpiresAt.IsNull() && !plan.ExpiresAt.Equal(state.ExpiresAt) {
		ein, err := expiresIn(plan.ExpiresAt.ValueString())
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("expires_at"), "Invalid expiry", err.Error())
			return
		}
		u.ExpiresIn, changed = &ein, true
	}
	if resp.Diagnostics.HasError() {
		return
	}
	c := r.data.client
	if changed {
		if err := c.UpdateToken(ctx, id, u); err != nil {
			errorDiag(&resp.Diagnostics, "Updating the token failed", err)
			return
		}
	}
	plan.Value = state.Value
	if rotate {
		secret, err := c.RotateToken(ctx, id)
		if err != nil {
			errorDiag(&resp.Diagnostics, "Rotating the token failed", err)
			return
		}
		plan.Value = types.StringValue(secret)
		// The old secret no longer works: record the new one now, whatever
		// the read below does.
		saved := state
		saved.Value = plan.Value
		resp.Diagnostics.Append(resp.State.Set(ctx, saved)...)
	}
	// PATCH answers with a message only: read until the change shows.
	want := plan
	var got *client.TokenInfo
	err = c.Poll(ctx, func() (bool, error) {
		t, err := c.GetToken(ctx, id)
		if err != nil {
			return false, err
		}
		got = t
		return t.Name == want.Name.ValueString() && slices.Equal(normStrings(t.Permissions), newPerms), nil
	})
	if err != nil && !client.IsPollTimeout(err) {
		resp.Diagnostics.AddWarning("Reading the token after the update failed", err.Error())
	}
	if got != nil {
		r.fill(&plan, got)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *tokenResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state tokenModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) || !r.needAuth(&resp.Diagnostics, "Tokens") {
		return
	}
	if state.ID.IsNull() {
		info, err := r.findByName(ctx, state.Name.ValueString(), nil)
		if errors.Is(err, errTokenNotFound) {
			return // never created: nothing to delete
		}
		if err != nil {
			errorDiag(&resp.Diagnostics, "Looking up the token by name failed; it was not deleted", err)
			return
		}
		state.ID = types.StringValue(strconv.FormatInt(info.ID, 10))
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		errorDiag(&resp.Diagnostics, "Invalid token ID in state", err)
		return
	}
	if id == r.data.selfTokenID {
		resp.Diagnostics.AddError("Refusing to delete the provider's own token",
			"The provider is configured with this token. Remove the resource from state (terraform state rm) or configure the provider with another admin token first.")
		return
	}
	err = r.data.client.DeleteToken(ctx, id)
	if err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the token failed", err)
	}
}

func (r *tokenResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if _, err := parseID(req.ID); err != nil {
		resp.Diagnostics.AddError("Invalid import ID", "Import a token by its numeric ID: "+err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// rotationRequested reports a change to rotation_triggers that asks for a
// new secret: a value changed, added or removed while triggers remain.
// Setting triggers where there were none (a newly written config, or the
// first apply after an import), or removing them all, does not rotate: that
// would replace a secret clients may be using without anyone changing a
// value.
func rotationRequested(plan, state types.Map) bool {
	if state.IsNull() || len(state.Elements()) == 0 {
		return false
	}
	if plan.IsNull() || plan.IsUnknown() || len(plan.Elements()) == 0 {
		return false
	}
	return !plan.Equal(state)
}

// expiresIn converts an RFC 3339 expiry to Arc's expires_in duration.
func expiresIn(at string) (string, error) {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return "", fmt.Errorf("%q is not an RFC 3339 timestamp: %v", at, err)
	}
	d := time.Until(t)
	if d < time.Minute {
		return "", fmt.Errorf("expires_at %s is in the past or less than a minute away", at)
	}
	secs := int64(math.Ceil(d.Seconds()))
	if secs > 36500*24*3600 {
		return "", fmt.Errorf("expires_at %s is more than 36500 days away, Arc's limit", at)
	}
	return strconv.FormatInt(secs, 10) + "s", nil
}

func sameInstant(a, b string) bool {
	ta, err1 := time.Parse(time.RFC3339Nano, a)
	tb, err2 := time.Parse(time.RFC3339Nano, b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	d := ta.Sub(tb)
	return d <= expiryTolerance && d >= -expiryTolerance
}

type rfc3339Validator struct{}

func (rfc3339Validator) Description(context.Context) string { return "must be an RFC 3339 timestamp" }
func (v rfc3339Validator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}
func (rfc3339Validator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid timestamp", err.Error())
	}
}

// validatePermissionSet checks a permission set in config.
func validatePermissionSet(ctx context.Context, s types.Set, allowEmpty bool, p path.Path, diags *diag.Diagnostics) {
	if s.IsNull() || s.IsUnknown() {
		return
	}
	var vals []types.String
	diags.Append(s.ElementsAs(ctx, &vals, false)...)
	if !allowEmpty && len(vals) == 0 {
		diags.AddAttributeError(p, "At least one permission is required", "Set at least one of read, write, delete, admin.")
	}
	for _, v := range vals {
		if v.IsUnknown() {
			continue
		}
		if !slices.Contains(permissionValues, v.ValueString()) {
			diags.AddAttributeError(p, "Invalid permission", fmt.Sprintf("%q is not one of read, write, delete, admin.", v.ValueString()))
		}
	}
}

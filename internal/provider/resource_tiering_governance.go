package provider

import (
	"context"
	"fmt"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/basekick-labs/terraform-provider-arc/internal/client"
)

// ================= arc_tiering_policy =================

// NewTieringPolicyResource is arc_tiering_policy.
func NewTieringPolicyResource() resource.Resource { return &tieringResource{} }

type tieringResource struct{ base }

type tieringModel struct {
	ID            types.String `tfsdk:"id"`
	Database      types.String `tfsdk:"database"`
	HotOnly       types.Bool   `tfsdk:"hot_only"`
	HotMaxAgeDays types.Int64  `tfsdk:"hot_max_age_days"`
}

const tieringFeature = "tiered_storage.enabled = true (with an Arc Enterprise license that includes tiering)"

func (r *tieringResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_tiering_policy"
}

func (r *tieringResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A per-database tiered-storage policy (Arc Enterprise, `tiering`). Destroying it returns the database to the global tiering defaults; no data is touched.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, MarkdownDescription: "The database name.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"database": schema.StringAttribute{Required: true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.RegexMatches(databaseNameRE, "must be a valid database name")}},
			"hot_only": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Keep the database on hot storage only; it is never migrated to cold storage."},
			"hot_max_age_days": schema.Int64Attribute{Optional: true,
				MarkdownDescription: "Days data stays hot before migrating to cold storage. Unset uses the global default.",
				Validators:          []validator.Int64{int64validator.AtLeast(1)}},
		},
	}
}

func (r *tieringResource) guard(ctx context.Context, diags *diag.Diagnostics) bool {
	return r.ready(ctx, diags) && r.policyKindReady(ctx, "tiering", "tiering policies", diags)
}

func (r *tieringResource) put(ctx context.Context, m tieringModel, diags *diag.Diagnostics) bool {
	in := client.TieringPolicyInput{HotOnly: m.HotOnly.ValueBool(), HotMaxAgeDays: int64Ptr(m.HotMaxAgeDays)}
	err := r.data.client.PutTieringPolicy(ctx, m.Database.ValueString(), in)
	for attempt := 1; client.IsAmbiguous(err) && attempt < 3; attempt++ {
		// PUT replaces the whole policy: sending it again is safe.
		err = r.data.client.PutTieringPolicy(ctx, m.Database.ValueString(), in)
	}
	if client.IsNotFound(err) {
		diags.AddError("Database not found",
			fmt.Sprintf("Arc has no database %q on this node. Create it first (arc_database). On a local-storage cluster, point the provider at the primary writer.", m.Database.ValueString()))
		return false
	}
	if err != nil {
		errorDiag(diags, "Setting the tiering policy failed", client.FeatureError(err, "Tiering policies", tieringFeature))
		return false
	}
	return true
}

func (r *tieringResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan tieringModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	db := plan.Database.ValueString()
	// PUT is an upsert: never silently take over a policy someone set.
	_, err := r.data.client.GetTieringPolicy(ctx, db)
	switch {
	case err == nil:
		existsError(&resp.Diagnostics, "A tiering policy for "+db, "terraform import arc_tiering_policy.<name> "+db,
			fmt.Errorf("database %q already has a custom tiering policy", db))
		return
	case client.IsRouteMissing(err):
		errorDiag(&resp.Diagnostics, "Tiering is not available", client.FeatureError(err, "Tiering policies", tieringFeature))
		return
	case !client.IsNotFound(err):
		errorDiag(&resp.Diagnostics, "Reading the tiering policy failed", err)
		return
	}
	if !r.put(ctx, plan, &resp.Diagnostics) {
		return
	}
	plan.ID = types.StringValue(db)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *tieringResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state tieringModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) {
		return
	}
	db := state.Database.ValueString()
	if db == "" {
		db = state.ID.ValueString()
	}
	p, gone, err := readWithConfirm(ctx, r.data.client, func() (*client.TieringPolicy, error) { return r.data.client.GetTieringPolicy(ctx, db) })
	if gone {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the tiering policy failed", client.FeatureError(err, "Tiering policies", tieringFeature))
		return
	}
	state.ID = types.StringValue(db)
	state.Database = types.StringValue(db)
	state.HotOnly = types.BoolValue(p.HotOnly)
	state.HotMaxAgeDays = optInt64Ptr(p.HotMaxAgeDays)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *tieringResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan tieringModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	if !r.put(ctx, plan, &resp.Diagnostics) {
		return
	}
	plan.ID = types.StringValue(plan.Database.ValueString())
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *tieringResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state tieringModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	if err := r.data.client.DeleteTieringPolicy(ctx, state.Database.ValueString()); err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the tiering policy failed", err)
	}
}

func (r *tieringResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("database"), req.ID)...)
}

// ================= arc_governance_policy =================

// NewGovernancePolicyResource is arc_governance_policy.
func NewGovernancePolicyResource() resource.Resource { return &govResource{} }

type govResource struct{ base }

type govModel struct {
	ID                 types.String `tfsdk:"id"`
	TokenID            types.Int64  `tfsdk:"token_id"`
	RateLimitPerMinute types.Int64  `tfsdk:"rate_limit_per_minute"`
	RateLimitPerHour   types.Int64  `tfsdk:"rate_limit_per_hour"`
	MaxQueriesPerHour  types.Int64  `tfsdk:"max_queries_per_hour"`
	MaxQueriesPerDay   types.Int64  `tfsdk:"max_queries_per_day"`
	MaxRowsPerQuery    types.Int64  `tfsdk:"max_rows_per_query"`
	MaxScanDurationSec types.Int64  `tfsdk:"max_scan_duration_sec"`
}

const govFeature = "governance.enabled = true (with an Arc Enterprise license that includes query_governance)"

func (r *govResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_governance_policy"
}

func limitAttr(desc string) schema.Int64Attribute {
	return schema.Int64Attribute{Optional: true, Computed: true, Default: int64default.StaticInt64(0),
		MarkdownDescription: desc + " 0 means unlimited (the default).",
		Validators:          []validator.Int64{int64validator.AtLeast(0)}}
}

func (r *govResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Query limits for one token (Arc Enterprise, `query_governance`). One policy per token. On a cluster, the token must be a cluster token.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, MarkdownDescription: "The token ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"token_id": schema.Int64Attribute{Required: true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()}},
			"rate_limit_per_minute": limitAttr("Queries per minute."),
			"rate_limit_per_hour":   limitAttr("Queries per hour (rate limit)."),
			"max_queries_per_hour":  limitAttr("Query quota per hour."),
			"max_queries_per_day":   limitAttr("Query quota per day."),
			"max_rows_per_query":    limitAttr("Rows one query may return."),
			"max_scan_duration_sec": limitAttr("Seconds one query may run."),
		},
	}
}

func (r *govResource) toAPI(m govModel) client.GovernancePolicy {
	return client.GovernancePolicy{
		TokenID: m.TokenID.ValueInt64(), RateLimitPerMinute: m.RateLimitPerMinute.ValueInt64(), RateLimitPerHour: m.RateLimitPerHour.ValueInt64(),
		MaxQueriesPerHour: m.MaxQueriesPerHour.ValueInt64(), MaxQueriesPerDay: m.MaxQueriesPerDay.ValueInt64(),
		MaxRowsPerQuery: m.MaxRowsPerQuery.ValueInt64(), MaxScanDurationSec: m.MaxScanDurationSec.ValueInt64(),
	}
}

func (r *govResource) fill(m *govModel, p *client.GovernancePolicy) {
	m.ID = types.StringValue(strconv.FormatInt(p.TokenID, 10))
	m.TokenID = types.Int64Value(p.TokenID)
	m.RateLimitPerMinute = types.Int64Value(p.RateLimitPerMinute)
	m.RateLimitPerHour = types.Int64Value(p.RateLimitPerHour)
	m.MaxQueriesPerHour = types.Int64Value(p.MaxQueriesPerHour)
	m.MaxQueriesPerDay = types.Int64Value(p.MaxQueriesPerDay)
	m.MaxRowsPerQuery = types.Int64Value(p.MaxRowsPerQuery)
	m.MaxScanDurationSec = types.Int64Value(p.MaxScanDurationSec)
}

func (r *govResource) guard(ctx context.Context, diags *diag.Diagnostics) bool {
	return r.ready(ctx, diags) && r.needAuth(diags, "Governance policies") && r.policyKindReady(ctx, "governance", "governance policies", diags)
}

// notClusterToken: Arc answers 404 "is not a cluster token" while this node
// has not applied a token created moments ago, or for a node-local token.
func notClusterToken(err error) bool { return client.NotFoundIs(err, "not a cluster token") }

func (r *govResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan govModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	c := r.data.client
	in := r.toAPI(plan)
	var p *client.GovernancePolicy
	var err error
	ambiguous := false
	perr := c.Poll(ctx, func() (bool, error) {
		p, err = c.CreateGovernancePolicy(ctx, in)
		switch {
		case notClusterToken(err):
			return false, nil
		case client.IsAmbiguous(err):
			ambiguous = true
			return false, nil
		case client.IsAlreadyExists(err) && ambiguous:
			p, err = c.GetGovernancePolicy(ctx, in.TokenID)
			return true, nil
		}
		return true, nil
	})
	if client.IsPollTimeout(perr) && err == nil {
		err = perr
	}
	if client.IsAlreadyExists(err) {
		existsError(&resp.Diagnostics, "A governance policy for token "+strconv.FormatInt(in.TokenID, 10),
			"terraform import arc_governance_policy.<name> "+strconv.FormatInt(in.TokenID, 10), err)
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Creating the governance policy failed", client.FeatureError(err, "Governance policies", govFeature))
		return
	}
	if p == nil {
		resp.Diagnostics.AddError("Creating the governance policy failed", "Arc's answer carried no policy.")
		return
	}
	r.fill(&plan, p)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *govResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state govModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.ready(ctx, &resp.Diagnostics) || !r.needAuth(&resp.Diagnostics, "Governance policies") {
		return
	}
	tok := state.TokenID.ValueInt64()
	if tok == 0 {
		var err error
		if tok, err = parseID(state.ID.ValueString()); err != nil {
			errorDiag(&resp.Diagnostics, "Invalid ID in state", err)
			return
		}
	}
	p, gone, err := readWithConfirm(ctx, r.data.client, func() (*client.GovernancePolicy, error) {
		p, err := r.data.client.GetGovernancePolicy(ctx, tok)
		if notClusterToken(err) {
			// Not "gone": report it rather than drop the policy from state.
			return nil, fmt.Errorf("token %d is not a cluster token on this node (Arc said: %v)", tok, err)
		}
		return p, err
	})
	if gone {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading the governance policy failed", client.FeatureError(err, "Governance policies", govFeature))
		return
	}
	r.fill(&state, p)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *govResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan govModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	p, err := r.data.client.UpdateGovernancePolicy(ctx, r.toAPI(plan))
	if err != nil {
		errorDiag(&resp.Diagnostics, "Updating the governance policy failed", err)
		return
	}
	if p != nil {
		r.fill(&plan, p)
	}
	plan.ID = types.StringValue(strconv.FormatInt(plan.TokenID.ValueInt64(), 10))
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *govResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state govModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !r.guard(ctx, &resp.Diagnostics) {
		return
	}
	err := r.data.client.DeleteGovernancePolicy(ctx, state.TokenID.ValueInt64())
	if err != nil && !client.IsNotFound(err) {
		errorDiag(&resp.Diagnostics, "Deleting the governance policy failed", err)
	}
}

func (r *govResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	tok, err := parseID(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", "Import a governance policy by its token ID: "+err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("token_id"), tok)...)
}

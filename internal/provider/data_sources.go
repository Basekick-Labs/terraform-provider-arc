package provider

import (
	"context"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/basekick-labs/terraform-provider-arc/internal/client"
)

// ================= arc_server =================

// NewServerDataSource is data.arc_server.
func NewServerDataSource() datasource.DataSource { return &serverDS{} }

type serverDS struct{ dsBase }

var nodeAttrTypes = map[string]attr.Type{
	"id": types.StringType, "role": types.StringType, "state": types.StringType,
	"writer_state": types.StringType, "api_address": types.StringType, "version": types.StringType,
}

type serverModel struct {
	Mode              types.String `tfsdk:"mode"`
	AuthEnabled       types.Bool   `tfsdk:"auth_enabled"`
	LicenseTier       types.String `tfsdk:"license_tier"`
	LicenseStatus     types.String `tfsdk:"license_status"`
	Features          types.Set    `tfsdk:"features"`
	StorageBackend    types.String `tfsdk:"storage_backend"`
	LocalNodeID       types.String `tfsdk:"local_node_id"`
	LocalRole         types.String `tfsdk:"local_role"`
	PrimaryWriterID   types.String `tfsdk:"primary_writer_id"`
	LeaderID          types.String `tfsdk:"leader_id"`
	SeededPolicyKinds types.Set    `tfsdk:"seeded_policy_kinds"`
	Nodes             types.List   `tfsdk:"nodes"`
	ProviderTokenID   types.Int64  `tfsdk:"provider_token_id"`
}

func (d *serverDS) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_server"
}

func (d *serverDS) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	str := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, MarkdownDescription: desc}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "What the provider's Arc node reports about itself: mode, license, and in a cluster its role and the cluster's nodes.",
		Attributes: map[string]schema.Attribute{
			"mode":                str("`standalone` or `cluster`."),
			"auth_enabled":        schema.BoolAttribute{Computed: true},
			"license_tier":        str("License tier from /health; null without a license."),
			"license_status":      str("License status from /health."),
			"features":            schema.SetAttribute{Computed: true, ElementType: types.StringType, MarkdownDescription: "Licensed features (reported in cluster mode only)."},
			"storage_backend":     str("Hot storage backend."),
			"local_node_id":       str("This node's cluster ID."),
			"local_role":          str("This node's role: writer, reader, compactor."),
			"primary_writer_id":   str("The primary writer (local-storage clusters)."),
			"leader_id":           str("The Raft leader."),
			"seeded_policy_kinds": schema.SetAttribute{Computed: true, ElementType: types.StringType, MarkdownDescription: "Policy kinds that are cluster-wide."},
			"provider_token_id":   schema.Int64Attribute{Computed: true, MarkdownDescription: "ID of the token the provider runs with."},
			"nodes": schema.ListNestedAttribute{Computed: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
				"id": str(""), "role": str(""), "state": str(""), "writer_state": str(""), "api_address": str(""), "version": str(""),
			}}},
		},
	}
}

func (d *serverDS) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	if !d.ready(ctx, &resp.Diagnostics) {
		return
	}
	c := d.data.client
	h, err := c.Health(ctx)
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading /health failed", err)
		return
	}
	cs, err := c.Cluster(ctx)
	if err != nil {
		errorDiag(&resp.Diagnostics, "Reading /api/v1/cluster failed", err)
		return
	}
	m := serverModel{
		Mode:            types.StringValue("standalone"),
		AuthEnabled:     types.BoolValue(d.data.authEnabled),
		LicenseTier:     types.StringNull(),
		LicenseStatus:   types.StringNull(),
		StorageBackend:  types.StringNull(),
		LocalNodeID:     optString(cs.LocalNodeID),
		LocalRole:       optString(cs.LocalRole),
		PrimaryWriterID: optString(cs.PrimaryWriterID),
		LeaderID:        optString(cs.LeaderID()),
		ProviderTokenID: types.Int64Value(d.data.selfTokenID),
	}
	if cs.IsCluster() {
		m.Mode = types.StringValue("cluster")
	}
	if h.License != nil {
		m.LicenseTier = optString(h.License.Tier)
		m.LicenseStatus = optString(h.License.Status)
	}
	if h.Storage != nil && h.Storage.Hot != nil {
		m.StorageBackend = optString(h.Storage.Hot.Backend)
	}
	var feats []string
	if cs.License != nil {
		feats = cs.License.Features
	}
	m.Features = stringsToSet(feats)
	var kinds []string
	for _, k := range []string{"retention", "cq", "governance", "tiering"} {
		if cs.PolicyKindSeeded(k) {
			kinds = append(kinds, k)
		}
	}
	m.SeededPolicyKinds = stringsToSet(kinds)
	nodeType := types.ObjectType{AttrTypes: nodeAttrTypes}
	nodes := make([]attr.Value, 0, len(cs.Nodes))
	for _, n := range cs.Nodes {
		nodes = append(nodes, types.ObjectValueMust(nodeAttrTypes, map[string]attr.Value{
			"id": types.StringValue(n.ID), "role": types.StringValue(n.Role), "state": types.StringValue(n.State),
			"writer_state": types.StringValue(n.WriterState), "api_address": types.StringValue(n.APIAddress), "version": types.StringValue(n.Version),
		}))
	}
	m.Nodes = types.ListValueMust(nodeType, nodes)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

// ================= arc_databases =================

// NewDatabasesDataSource is data.arc_databases.
func NewDatabasesDataSource() datasource.DataSource { return &databasesDS{} }

type databasesDS struct{ dsBase }

func (d *databasesDS) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_databases"
}

func (d *databasesDS) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The databases on the provider's Arc node.",
		Attributes: map[string]schema.Attribute{
			"names": schema.SetAttribute{Computed: true, ElementType: types.StringType},
		},
	}
}

func (d *databasesDS) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	if !d.ready(ctx, &resp.Diagnostics) {
		return
	}
	dbs, err := d.data.client.ListDatabases(ctx)
	if err != nil {
		errorDiag(&resp.Diagnostics, "Listing databases failed", err)
		return
	}
	names := make([]string, 0, len(dbs))
	for _, db := range dbs {
		names = append(names, db.Name)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, pathRoot("names"), stringsToSet(names))...)
}

// ================= arc_token =================

// NewTokenDataSource is data.arc_token.
func NewTokenDataSource() datasource.DataSource { return &tokenDS{} }

type tokenDS struct{ dsBase }

type tokenDSModel struct {
	Name        types.String `tfsdk:"name"`
	ID          types.String `tfsdk:"id"`
	Description types.String `tfsdk:"description"`
	Permissions types.Set    `tfsdk:"permissions"`
	Enabled     types.Bool   `tfsdk:"enabled"`
	ExpiresAt   types.String `tfsdk:"expires_at"`
}

func (d *tokenDS) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_token"
}

func (d *tokenDS) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up a cluster (or standalone) token by name. Never returns its secret.",
		Attributes: map[string]schema.Attribute{
			"name":        schema.StringAttribute{Required: true},
			"id":          schema.StringAttribute{Computed: true},
			"description": schema.StringAttribute{Computed: true},
			"permissions": schema.SetAttribute{Computed: true, ElementType: types.StringType},
			"enabled":     schema.BoolAttribute{Computed: true},
			"expires_at":  schema.StringAttribute{Computed: true},
		},
	}
}

func (d *tokenDS) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	if !d.ready(ctx, &resp.Diagnostics) {
		return
	}
	var m tokenDSModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	list, err := d.data.client.ListTokens(ctx)
	if err != nil {
		errorDiag(&resp.Diagnostics, "Listing tokens failed", err)
		return
	}
	var found *client.TokenInfo
	for i := range list {
		if list[i].Name == m.Name.ValueString() && !list[i].NodeLocal {
			if found != nil {
				resp.Diagnostics.AddError("More than one token matches", "Arc lists more than one cluster token named "+strconv.Quote(m.Name.ValueString())+".")
				return
			}
			found = &list[i]
		}
	}
	if found == nil {
		resp.Diagnostics.AddError("Token not found", "No cluster token named "+strconv.Quote(m.Name.ValueString())+".")
		return
	}
	m.ID = types.StringValue(strconv.FormatInt(found.ID, 10))
	m.Description = optString(found.Description)
	m.Permissions = stringsToSet(found.Permissions)
	m.Enabled = types.BoolValue(found.Enabled)
	m.ExpiresAt = optStringPtr(found.ExpiresAt)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

func pathRoot(name string) path.Path { return path.Root(name) }

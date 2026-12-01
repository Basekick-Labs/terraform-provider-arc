// Package provider implements the Arc Terraform provider.
package provider

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/basekick-labs/terraform-provider-arc/internal/client"
)

var _ provider.Provider = &arcProvider{}

type arcProvider struct {
	version string
}

// New returns the provider factory.
func New(version string) func() provider.Provider {
	return func() provider.Provider { return &arcProvider{version: version} }
}

type providerModel struct {
	Endpoint           types.String `tfsdk:"endpoint"`
	Token              types.String `tfsdk:"token"`
	CACertPEM          types.String `tfsdk:"ca_cert_pem"`
	InsecureSkipVerify types.Bool   `tfsdk:"insecure_skip_verify"`
	RequestTimeout     types.String `tfsdk:"request_timeout"`
	ConsistencyTimeout types.String `tfsdk:"consistency_timeout"`
}

// providerData is what every resource and data source gets.
type providerData struct {
	client      *client.Client
	authEnabled bool
	// selfTokenID is the ID of the provider's own token (0 when auth is off).
	selfTokenID int64
	// cluster is the node's latest view of the cluster; read and replaced
	// concurrently by resources, so only through getCluster/setCluster.
	clusterMu sync.Mutex
	cluster   *client.ClusterStatus
}

func (d *providerData) getCluster() *client.ClusterStatus {
	d.clusterMu.Lock()
	defer d.clusterMu.Unlock()
	return d.cluster
}

func (d *providerData) setCluster(cs *client.ClusterStatus) {
	d.clusterMu.Lock()
	defer d.clusterMu.Unlock()
	d.cluster = cs
}

// refreshCluster re-reads the cluster status, keeping the old one on error.
func (d *providerData) refreshCluster(ctx context.Context) *client.ClusterStatus {
	if fresh, err := d.client.Cluster(ctx); err == nil {
		d.setCluster(fresh)
		return fresh
	}
	return d.getCluster()
}

func (p *arcProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "arc"
	resp.Version = p.version
}

func (p *arcProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Configures a running [Arc](https://basekick.net) over its HTTP API: databases, tokens, " +
			"retention policies, continuous queries and, on Arc Enterprise, RBAC, tiering and query governance.\n\n" +
			"**One node per cluster.** Cluster nodes see each other's changes with a short lag, so point `endpoint` at a single node's own address, " +
			"never at a load balancer that spreads requests. On a local-storage cluster, use the primary writer.",
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				MarkdownDescription: "Base URL of one Arc node, for example `https://arc-0.example.com:8000`. Falls back to `ARC_ENDPOINT`.",
				Optional:            true,
			},
			"token": schema.StringAttribute{
				MarkdownDescription: "An Arc API token with the `admin` permission. Falls back to `ARC_TOKEN`. Not needed when Arc runs with `auth.enabled = false`.",
				Optional:            true,
				Sensitive:           true,
			},
			"ca_cert_pem": schema.StringAttribute{
				MarkdownDescription: "PEM certificate(s) to trust for the endpoint's TLS, when it is signed by a private CA.",
				Optional:            true,
			},
			"insecure_skip_verify": schema.BoolAttribute{
				MarkdownDescription: "Skip TLS certificate verification. For testing only.",
				Optional:            true,
			},
			"request_timeout": schema.StringAttribute{
				MarkdownDescription: "Bound on one HTTP request, as a duration (`60s`). Default `60s`.",
				Optional:            true,
			},
			"consistency_timeout": schema.StringAttribute{
				MarkdownDescription: "How long to wait for Arc to settle after a write: retries of refusals that changed nothing " +
					"(a policy kind being adopted, a node catching up) and polls for a change to become visible. Default `30s`.",
				Optional: true,
			},
		},
	}
}

func (p *arcProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if cfg.Endpoint.IsUnknown() || cfg.Token.IsUnknown() {
		// Known only after apply; Terraform calls Configure again then.
		return
	}
	endpoint := cfg.Endpoint.ValueString()
	if endpoint == "" {
		endpoint = os.Getenv("ARC_ENDPOINT")
	}
	token := cfg.Token.ValueString()
	if token == "" {
		token = os.Getenv("ARC_TOKEN")
	}
	if endpoint == "" {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"), "Missing Arc endpoint",
			"Set endpoint in the provider block or ARC_ENDPOINT.")
		return
	}
	reqTimeout, err := parseDurationDefault(cfg.RequestTimeout, 60*time.Second)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("request_timeout"), "Invalid duration", err.Error())
		return
	}
	consTimeout, err := parseDurationDefault(cfg.ConsistencyTimeout, 30*time.Second)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("consistency_timeout"), "Invalid duration", err.Error())
		return
	}
	c, err := client.New(client.Config{
		Endpoint:           endpoint,
		Token:              token,
		CACertPEM:          cfg.CACertPEM.ValueString(),
		InsecureSkipVerify: cfg.InsecureSkipVerify.ValueBool(),
		RequestTimeout:     reqTimeout,
		ConsistencyTimeout: consTimeout,
		UserAgent:          "terraform-provider-arc/" + p.version,
	})
	if err != nil {
		resp.Diagnostics.AddError("Invalid Arc provider configuration", err.Error())
		return
	}
	if _, err := c.Health(ctx); err != nil {
		resp.Diagnostics.AddError("Cannot reach Arc", fmt.Sprintf("GET %s/health failed: %v", c.Endpoint(), err))
		return
	}
	data := &providerData{client: c, authEnabled: true}
	v, err := c.Verify(ctx)
	switch {
	case err == client.ErrAuthDisabled:
		data.authEnabled = false
	case err != nil && client.StatusOf(err) == 401:
		resp.Diagnostics.AddError("Arc rejected the token",
			"The token is missing, invalid, expired or revoked: "+err.Error())
		return
	case err != nil:
		resp.Diagnostics.AddError("Cannot verify the Arc token", err.Error())
		return
	case !v.Valid:
		resp.Diagnostics.AddError("Arc rejected the token", "Arc reports the token as not valid.")
		return
	case !slices.Contains(v.Permissions, "admin"):
		resp.Diagnostics.AddError("The Arc token is not an admin token",
			fmt.Sprintf("The provider needs a token with the admin permission; this one has %v.", v.Permissions))
		return
	default:
		if v.TokenInfo != nil {
			data.selfTokenID = v.TokenInfo.ID
			if v.TokenInfo.NodeLocal {
				resp.Diagnostics.AddWarning("The provider's token is node-local",
					"This token was created before the node joined a cluster and exists on this node only. "+
						"Create a new admin token on the cluster and use it instead.")
			}
		}
	}
	cs, err := c.Cluster(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read the Arc cluster status", err.Error())
		return
	}
	data.setCluster(cs)
	if cs.IsCluster() {
		if cs.LocalNodeID == "" {
			resp.Diagnostics.AddError("Cannot identify the Arc node", "GET /api/v1/cluster did not report local_node_id.")
			return
		}
		c.Pin(cs.LocalNodeID)
	}
	resp.DataSourceData = data
	resp.ResourceData = data
}

func (p *arcProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewDatabaseResource,
		NewTokenResource,
		NewRetentionPolicyResource,
		NewContinuousQueryResource,
		NewOrganizationResource,
		NewTeamResource,
		NewRoleResource,
		NewMeasurementPermissionResource,
		NewTokenTeamMembershipResource,
		NewTieringPolicyResource,
		NewGovernancePolicyResource,
	}
}

func (p *arcProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewServerDataSource,
		NewDatabasesDataSource,
		NewTokenDataSource,
	}
}

func parseDurationDefault(v types.String, def time.Duration) (time.Duration, error) {
	if v.IsNull() || v.IsUnknown() || v.ValueString() == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v.ValueString())
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("must be positive, got %s", d)
	}
	return d, nil
}

package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/basekick-labs/terraform-provider-arc/internal/client"
)

// base is embedded by every resource and data source.
type base struct {
	data *providerData
}

func (b *base) configure(pd any, diags *diag.Diagnostics) {
	if pd == nil {
		return
	}
	d, ok := pd.(*providerData)
	if !ok {
		diags.AddError("Unexpected provider data", fmt.Sprintf("got %T", pd))
		return
	}
	b.data = d
}

func (b *base) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	b.configure(req.ProviderData, &resp.Diagnostics)
}

type dsBase struct{ base }

func (b *dsBase) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	b.configure(req.ProviderData, &resp.Diagnostics)
}

// ready confirms the provider still talks to the node it was configured
// against. Every mutating operation calls it first.
func (b *base) ready(ctx context.Context, diags *diag.Diagnostics) bool {
	if b.data == nil {
		diags.AddError("Provider not configured", "The Arc provider was not configured.")
		return false
	}
	if err := b.data.client.CheckPinned(ctx); err != nil {
		diags.AddError("The Arc endpoint reaches a different node", err.Error())
		return false
	}
	return true
}

// needAuth refuses token and RBAC resources when Arc runs without auth.
func (b *base) needAuth(diags *diag.Diagnostics, what string) bool {
	if !b.data.authEnabled {
		diags.AddError("Authentication is disabled on this Arc",
			what+" need Arc's authentication: set auth.enabled = true on the server.")
		return false
	}
	return true
}

// policyKindReady refuses a policy kind that is not cluster-wide on this
// cluster: before a kind is seeded, Arc writes it to the local node's own
// tables only (and Arc before 27.01.1 never makes retention, continuous
// queries, governance or tiering cluster-wide).
func (b *base) policyKindReady(ctx context.Context, kind, what string, diags *diag.Diagnostics) bool {
	cs := b.data.getCluster()
	if !cs.IsCluster() {
		return true
	}
	if !cs.PolicyKindSeeded(kind) {
		// Re-read: adoption may have finished since configure.
		cs = b.data.refreshCluster(ctx)
	}
	if cs.PolicyKindSeeded(kind) {
		return true
	}
	if cs.ClusterPolicies == nil {
		diags.AddError(what+" are not cluster-wide on this Arc",
			"This cluster keeps "+what+" in each node's own tables, so a change made through one node would not reach the others. "+
				"Cluster-wide "+what+" need Arc 27.01.1 or later on every node.")
		return false
	}
	diags.AddError(what+" are not cluster-wide yet on this cluster",
		"The cluster has not adopted "+what+" yet (GET /api/v1/cluster shows cluster_policies.kinds."+kind+".seeded = false). "+
			"Until it does, a change made through one node stays on that node. Adoption completes once every node runs a release that supports it; retry then.")
	return false
}

// apiErr returns the APIError in err, or nil.
func apiErr(err error) *client.APIError {
	var ae *client.APIError
	if errors.As(err, &ae) {
		return ae
	}
	return nil
}

// errorDiag adds err with a summary.
func errorDiag(diags *diag.Diagnostics, summary string, err error) {
	diags.AddError(summary, err.Error())
}

// ambiguousCreate explains a create whose outcome could not be resolved.
func ambiguousCreate(diags *diag.Diagnostics, what, lookup string, err error) {
	diags.AddError("Outcome of the "+what+" create is unknown",
		fmt.Sprintf("Arc may or may not have created it (%v). The provider could not find it afterwards. "+
			"Check with %s and import it if it exists, or re-run apply if it does not.", err, lookup))
}

// existsError explains a create refused because the object already exists.
func existsError(diags *diag.Diagnostics, what, importCmd string, err error) {
	diags.AddError(what+" already exists",
		fmt.Sprintf("%v\n\nTo manage the existing one, import it:\n  %s", err, importCmd))
}

// ---- value helpers ----

var permissionValues = []string{"read", "write", "delete", "admin"}

// setToStrings returns the sorted, de-duplicated elements of a set.
func setToStrings(ctx context.Context, s types.Set, diags *diag.Diagnostics) []string {
	if s.IsNull() || s.IsUnknown() {
		return nil
	}
	var vals []string
	diags.Append(s.ElementsAs(ctx, &vals, false)...)
	return normStrings(vals)
}

func normStrings(in []string) []string {
	out := slices.Clone(in)
	sort.Strings(out)
	return slices.Compact(out)
}

func stringsToSet(in []string) types.Set {
	vals := make([]attr.Value, 0, len(in))
	for _, s := range normStrings(in) {
		vals = append(vals, types.StringValue(s))
	}
	return types.SetValueMust(types.StringType, vals)
}

// optString maps "" to null, the way Arc reads back an empty description.
func optString(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

func optStringPtr(s *string) types.String {
	if s == nil || *s == "" {
		return types.StringNull()
	}
	return types.StringValue(*s)
}

func optInt64Ptr(n *int64) types.Int64 {
	if n == nil {
		return types.Int64Null()
	}
	return types.Int64Value(*n)
}

func int64Ptr(v types.Int64) *int64 {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	n := v.ValueInt64()
	return &n
}

func stringPtr(v types.String) *string {
	if v.IsNull() || v.IsUnknown() || v.ValueString() == "" {
		return nil
	}
	s := v.ValueString()
	return &s
}

func parseID(s string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a positive integer ID", s)
	}
	return n, nil
}

func parsePair(s string) (int64, int64, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("%q is not of the form <a>/<b>", s)
	}
	a, err := parseID(parts[0])
	if err != nil {
		return 0, 0, err
	}
	b, err := parseID(parts[1])
	if err != nil {
		return 0, 0, err
	}
	return a, b, nil
}

// createdSince reports whether an Arc created_at timestamp is no earlier
// than start, as Arc's clock saw it: the offset between this host's clock
// and Arc's is measured from the Date header at configure time. It is used
// only to resolve a create whose outcome is unknown, so it must not match an
// object someone else created moments before. Without a measured offset the
// allowance is wider. An unparsable value is accepted: the name is the
// primary check.
func createdSince(c *client.Client, createdAt string, start time.Time) bool {
	if createdAt == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return true
	}
	allowance := 2 * time.Minute
	if off, ok := c.ServerClockOffset(); ok {
		start = start.Add(off)
		allowance = 5 * time.Second // the Date header has 1 s resolution
	}
	return !t.Before(start.Add(-allowance))
}

// confirmGone re-reads a resource that answered not-found, because a node
// that just took a write elsewhere may briefly not show it. It reports true
// only when every read within a third of the consistency timeout said gone.
func confirmGone(ctx context.Context, c *client.Client, read func() error) (bool, error) {
	// The provider reads its own writes (it talks to one node); the wait only
	// covers a change made through another node moments ago.
	deadline := time.Now().Add(min(c.ConsistencyTimeout()/3, 5*time.Second))
	for {
		err := read()
		if err == nil {
			return false, nil
		}
		if !client.IsNotFound(err) {
			return false, err
		}
		if time.Now().After(deadline) {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func stringsToList(in []string) types.List {
	vals := make([]attr.Value, 0, len(in))
	for _, s := range in {
		vals = append(vals, types.StringValue(s))
	}
	return types.ListValueMust(types.StringType, vals)
}

func regexpMust(expr string) *regexp.Regexp { return regexp.MustCompile(expr) }

// minDurationValidator checks a Go duration string against a minimum.
type minDurationValidator struct{ min time.Duration }

func (v minDurationValidator) Description(context.Context) string {
	return fmt.Sprintf("must be a duration of at least %s", v.min)
}

func (v minDurationValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v minDurationValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	d, err := time.ParseDuration(req.ConfigValue.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid duration", err.Error())
		return
	}
	if d < v.min {
		resp.Diagnostics.AddAttributeError(req.Path, "Duration too short", fmt.Sprintf("%s is less than %s, Arc's minimum.", d, v.min))
	}
}

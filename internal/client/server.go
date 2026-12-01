package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Health is GET /health.
type Health struct {
	Status  string `json:"status"`
	License *struct {
		Tier      string `json:"tier"`
		Status    string `json:"status"`
		ExpiresAt string `json:"expires_at"`
	} `json:"license"`
	Storage *struct {
		Hot *struct {
			Backend string `json:"backend"`
		} `json:"hot"`
	} `json:"storage"`
}

// Health reads /health (public).
func (c *Client) Health(ctx context.Context) (*Health, error) {
	var h Health
	sent := time.Now()
	resp, err := c.do(ctx, request{method: http.MethodGet, path: "/health"}, &h)
	if err != nil {
		return nil, err
	}
	if d, perr := http.ParseTime(resp.header.Get("Date")); perr == nil {
		// Server time minus local time, taken at the request's midpoint.
		mid := sent.Add(time.Since(sent) / 2)
		c.clockMu.Lock()
		c.clockOffset, c.clockKnown = d.Sub(mid), true
		c.clockMu.Unlock()
	}
	if h.Status == "" {
		return nil, fmt.Errorf("%s/health did not answer like Arc (no status field)", c.Endpoint())
	}
	return &h, nil
}

// Verify is GET /api/v1/auth/verify.
type Verify struct {
	Valid       bool       `json:"valid"`
	Permissions []string   `json:"permissions"`
	TokenInfo   *TokenInfo `json:"token_info"`
}

// ErrAuthDisabled means the server runs with auth.enabled=false.
var ErrAuthDisabled = errors.New("authentication is disabled on this Arc (auth.enabled=false)")

// Verify checks the provider's own token. ErrAuthDisabled when auth is off.
func (c *Client) Verify(ctx context.Context) (*Verify, error) {
	var v Verify
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/api/v1/auth/verify"}, &v)
	if IsRouteMissing(err) {
		return nil, ErrAuthDisabled
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// ClusterStatus is the part of GET /api/v1/cluster the provider reads.
type ClusterStatus struct {
	Enabled         bool   `json:"enabled"`
	Mode            string `json:"mode"`
	Reason          string `json:"reason"`
	LocalNodeID     string `json:"local_node_id"`
	LocalRole       string `json:"local_role"`
	PrimaryWriterID string `json:"primary_writer_id"`
	Raft            *struct {
		LeaderID string `json:"leader_id"`
		IsLeader bool   `json:"is_leader"`
	} `json:"raft"`
	License *struct {
		Valid    bool     `json:"valid"`
		Tier     string   `json:"tier"`
		Features []string `json:"features"`
	} `json:"license"`
	ClusterPolicies *struct {
		Enabled bool                             `json:"enabled"`
		Kinds   map[string]struct{ Seeded bool } `json:"kinds"`
	} `json:"cluster_policies"`
	Nodes []ClusterNode `json:"nodes"`
	// SharedStorage is derived: Pattern A clusters have no primary writer
	// designation.
}

// ClusterNode is one entry of /api/v1/cluster's nodes.
type ClusterNode struct {
	ID          string `json:"id"`
	Role        string `json:"role"`
	State       string `json:"state"`
	WriterState string `json:"writer_state"`
	APIAddress  string `json:"api_address"`
	Version     string `json:"version"`
}

// IsCluster reports a node running in a cluster.
func (s *ClusterStatus) IsCluster() bool { return s != nil && s.Enabled && s.Mode != "standalone" }

// LeaderID is the Raft leader as this node sees it.
func (s *ClusterStatus) LeaderID() string {
	if s == nil || s.Raft == nil {
		return ""
	}
	return s.Raft.LeaderID
}

// PolicyKindSeeded reports whether a policy kind (retention, cq,
// governance, tiering) is cluster-wide on this cluster. Before that, writes
// land in the local node's own tables.
func (s *ClusterStatus) PolicyKindSeeded(kind string) bool {
	if s == nil || s.ClusterPolicies == nil || !s.ClusterPolicies.Enabled {
		return false
	}
	k, ok := s.ClusterPolicies.Kinds[kind]
	return ok && k.Seeded
}

// HasFeature reports a licensed feature (cluster mode only).
func (s *ClusterStatus) HasFeature(f string) bool {
	if s == nil || s.License == nil {
		return false
	}
	for _, x := range s.License.Features {
		if x == f {
			return true
		}
	}
	return false
}

// Cluster reads /api/v1/cluster. In standalone mode Arc answers 200 with
// enabled=false.
func (c *Client) Cluster(ctx context.Context) (*ClusterStatus, error) {
	var s ClusterStatus
	if _, err := c.do(ctx, request{method: http.MethodGet, path: "/api/v1/cluster"}, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// LocalNode is the part of /api/v1/cluster/local the pin check reads.
type LocalNode struct {
	Enabled     *bool  `json:"enabled"`
	ID          string `json:"id"`
	Role        string `json:"role"`
	WriterState string `json:"writer_state"`
}

// LocalNode reads /api/v1/cluster/local.
func (c *Client) LocalNode(ctx context.Context) (*LocalNode, error) { return c.localNode(ctx) }

func (c *Client) localNode(ctx context.Context) (*LocalNode, error) {
	var n LocalNode
	if _, err := c.do(ctx, request{method: http.MethodGet, path: "/api/v1/cluster/local"}, &n); err != nil {
		return nil, err
	}
	return &n, nil
}

// Pin records the node this client talks to. Called once at configure time.
func (c *Client) Pin(nodeID string) {
	c.pinMu.Lock()
	defer c.pinMu.Unlock()
	c.pinned = nodeID
}

// ErrNodeChanged means requests reach different nodes.
type ErrNodeChanged struct{ Want, Got string }

func (e *ErrNodeChanged) Error() string {
	return fmt.Sprintf("the endpoint now reaches cluster node %q, but the provider was configured against node %q. "+
		"The provider must talk to one node for the whole run (cluster nodes see each other's changes with a lag); "+
		"point endpoint at one node's own address, not a load balancer", e.Got, e.Want)
}

// CheckPinned confirms that the endpoint still reaches the node recorded at
// configure time. Arc does not name the node that answered a request, so
// this probes twice in a row: a load balancer that rotates requests across
// nodes sends the two probes to different nodes. A balancer that keeps a
// client on one node mostly passes, which is safe for as long as it does.
// A no-op outside a cluster.
func (c *Client) CheckPinned(ctx context.Context) error {
	c.pinMu.Lock()
	want := c.pinned
	c.pinMu.Unlock()
	if want == "" {
		return nil
	}
	for i := 0; i < 2; i++ {
		n, err := c.localNode(ctx)
		if err != nil {
			return err
		}
		if n.ID != want {
			return &ErrNodeChanged{Want: want, Got: n.ID}
		}
	}
	return nil
}

// DeleteConfig is GET /api/v1/delete/config.
type DeleteConfig struct {
	Enabled bool `json:"enabled"`
}

// DeleteConfig reports whether deletes are enabled on this node.
func (c *Client) DeleteConfig(ctx context.Context) (*DeleteConfig, error) {
	var d DeleteConfig
	if _, err := c.do(ctx, request{method: http.MethodGet, path: "/api/v1/delete/config"}, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// ServerClockOffset is Arc's clock minus this host's, measured at the last
// /health call; ok is false before any measurement.
func (c *Client) ServerClockOffset() (time.Duration, bool) {
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	return c.clockOffset, c.clockKnown
}

// PrimaryWriter is the local-storage cluster's primary writer: Arc 27.01
// reports primary_writer_id; Arc 26.09 only marks the node's writer_state.
// "" on a shared-storage cluster, where there is no primary.
func (s *ClusterStatus) PrimaryWriter() string {
	if s == nil {
		return ""
	}
	if s.PrimaryWriterID != "" {
		return s.PrimaryWriterID
	}
	for _, n := range s.Nodes {
		if n.WriterState == "primary" {
			return n.ID
		}
	}
	return ""
}

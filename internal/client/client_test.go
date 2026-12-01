package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(Config{Endpoint: srv.URL, Token: "secret-token", RequestTimeout: 2 * time.Second, ConsistencyTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// Bodies recorded from Arc (main, afbb2a1a).
func TestClassification(t *testing.T) {
	cases := []struct {
		name                                   string
		status                                 int
		body                                   string
		routeMissing, notFound, exists, precom bool
	}{
		{"route missing", 404, `{"error":"Cannot GET /api/v1/governance/policies/1"}`, true, false, false, false},
		{"retention gone", 404, `{"error":"Retention policy not found"}`, false, true, false, false},
		{"token gone", 404, `{"error":"Token not found","success":false}`, false, true, false, false},
		{"token dup", 409, `{"error":"token with name 'x' already exists","success":false}`, false, false, true, false},
		{"token dup 26.09", 500, `{"error":"token with name 'x' already exists","success":false}`, false, false, true, false},
		{"retention dup", 400, `{"error":"Retention policy with name 'x' already exists"}`, false, false, true, false},
		{"membership dup", 400, `{"error":"token is already a member of this team","success":false}`, false, false, true, false},
		{"adopting", 503, `{"error":"retention policies are being adopted by the cluster; retry in a few seconds"}`, false, false, false, true},
		{"not caught up", 503, `{"success":false,"error":"x","code":"not_caught_up"}`, false, false, false, true},
		{"forward unreachable", 503, `{"error":"Database not created: the writer could not be reached; retry"}`, false, false, false, true},
		{"cluster could not take", 503, `{"error":"the cluster could not take the retention policy write right now; retry"}`, false, false, false, false},
		{"rbac license", 403, `{"error":"RBAC requires an enterprise license with the 'rbac' feature enabled","success":false}`, false, false, false, false},
		{"wrong node", 503, `{"error":"database delete rejected: node role \"writer\" is not primary writer; route to the primary writer","role":"writer"}`, false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, answer(tc.status, tc.body))
			_, err := c.do(context.Background(), request{method: http.MethodGet, path: "/x", noRetry: true}, nil)
			if err == nil {
				t.Fatal("want an error")
			}
			if got := IsRouteMissing(err); got != tc.routeMissing {
				t.Errorf("IsRouteMissing = %v", got)
			}
			if got := IsNotFound(err); got != tc.notFound {
				t.Errorf("IsNotFound = %v", got)
			}
			if got := IsAlreadyExists(err); got != tc.exists {
				t.Errorf("IsAlreadyExists = %v", got)
			}
			if got := IsPreCommitRefusal(apiError(err)); got != tc.precom {
				t.Errorf("IsPreCommitRefusal = %v", got)
			}
		})
	}
}

func apiError(err error) *APIError {
	var ae *APIError
	errors.As(err, &ae)
	return ae
}

func TestMutating5xxIsAmbiguousUnlessPreCommitOrWrongNode(t *testing.T) {
	cases := map[string]struct {
		status    int
		body      string
		ambiguous bool
	}{
		"could not take": {503, `{"error":"the cluster could not take the retention policy write right now; retry"}`, true},
		"500 read-back":  {500, `{"error":"failed to read back organization after Raft apply"}`, true},
		"adopting":       {503, `{"error":"continuous queries are being adopted by the cluster; retry in a few seconds"}`, false},
		"wrong node":     {503, `{"error":"database delete rejected: node role \"reader\" is not primary writer; route to the primary writer"}`, false},
		"conflict":       {409, `{"error":"x already exists"}`, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newTestClient(t, answer(tc.status, tc.body))
			_, err := c.do(context.Background(), request{method: http.MethodPost, path: "/x", mutating: true, noRetry: true}, nil)
			if got := IsAmbiguous(err); got != tc.ambiguous {
				t.Fatalf("IsAmbiguous = %v (%v)", got, err)
			}
		})
	}
}

func TestPreCommitRefusalIsRetriedUntilItClears(t *testing.T) {
	var n atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 3 {
			answer(503, `{"error":"retention policies are being adopted by the cluster; retry in a few seconds"}`)(w, r)
			return
		}
		answer(201, `{"id":7,"name":"p"}`)(w, r)
	})
	p, err := c.CreateRetentionPolicy(context.Background(), RetentionPolicyInput{Name: "p"})
	if err != nil || p == nil || p.ID != 7 {
		t.Fatalf("got %+v, %v", p, err)
	}
	if n.Load() != 3 {
		t.Fatalf("want 3 attempts, got %d", n.Load())
	}
}

func TestAmbiguousIsNotRetried(t *testing.T) {
	var n atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		answer(500, `{"error":"failed to create token"}`)(w, r)
	})
	_, err := c.CreateToken(context.Background(), TokenCreate{Name: "t"})
	if !IsAmbiguous(err) {
		t.Fatalf("want ambiguous, got %v", err)
	}
	if n.Load() != 1 {
		t.Fatalf("a create whose outcome is unknown was sent %d times", n.Load())
	}
}

func TestRetention202MeansLookUp(t *testing.T) {
	c := newTestClient(t, answer(202, `{"message":"Retention policy created; this node has not applied it yet, list the policies to see it"}`))
	p, err := c.CreateRetentionPolicy(context.Background(), RetentionPolicyInput{Name: "p"})
	if err != nil || p != nil {
		t.Fatalf("want (nil, nil) so the caller looks the policy up; got %+v, %v", p, err)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer other.Close()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	})
	_, err := c.do(context.Background(), request{method: http.MethodGet, path: "/x", noRetry: true}, nil)
	if err == nil {
		t.Fatal("a redirect must not read as success")
	}
	if leaked.Load() {
		t.Fatal("the token was sent to the redirect target")
	}
}

func TestBearerTokenAndPathEscaping(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-token" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		if got := r.URL.EscapedPath(); got != "/base/api/v1/databases/a%2Fb" {
			t.Errorf("escaped path %q", got)
		}
		if r.URL.Query().Get("confirm") != "true" {
			t.Errorf("confirm missing: %q", r.URL.RawQuery)
		}
		answer(200, `{}`)(w, r)
	})
	// A base path is kept, and a name is escaped exactly once.
	c2, err := New(Config{Endpoint: c.Endpoint() + "/base", Token: "secret-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.DeleteDatabase(context.Background(), "a/b"); err != nil {
		t.Fatal(err)
	}
}

func TestPinDetectsAnotherNode(t *testing.T) {
	var n atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		id := "w1"
		if n.Add(1)%2 == 0 {
			id = "w2"
		}
		answer(200, `{"id":"`+id+`","role":"writer"}`)(w, r)
	})
	c.Pin("w1")
	err := c.CheckPinned(context.Background())
	var nc *ErrNodeChanged
	if !errors.As(err, &nc) || nc.Got != "w2" {
		t.Fatalf("want ErrNodeChanged, got %v", err)
	}
}

func TestPolicyKindSeeded(t *testing.T) {
	c := newTestClient(t, answer(200, `{"enabled":true,"mode":"cluster","local_node_id":"w1",
		"cluster_policies":{"enabled":true,"kinds":{"retention":{"seeded":true},"cq":{"seeded":false}}}}`))
	cs, err := c.Cluster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !cs.IsCluster() || !cs.PolicyKindSeeded("retention") || cs.PolicyKindSeeded("cq") || cs.PolicyKindSeeded("tiering") {
		t.Fatalf("unexpected: %+v", cs.ClusterPolicies)
	}
	c2 := newTestClient(t, answer(200, `{"enabled":true,"mode":"cluster","local_node_id":"w1"}`))
	cs2, _ := c2.Cluster(context.Background())
	if cs2.PolicyKindSeeded("retention") {
		t.Fatal("a cluster without cluster_policies (Arc 26.09) has no cluster-wide retention")
	}
}

func TestPrimaryWriterFallsBackToWriterState(t *testing.T) {
	// Arc 26.09 has no primary_writer_id in /api/v1/cluster; the node list
	// marks the primary instead.
	c := newTestClient(t, answer(200, `{"enabled":true,"mode":"cluster","local_node_id":"w2",
		"nodes":[{"id":"w1","role":"writer","writer_state":"primary"},{"id":"w2","role":"writer","writer_state":"standby"}]}`))
	cs, err := c.Cluster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := cs.PrimaryWriter(); got != "w1" {
		t.Fatalf("PrimaryWriter = %q, want w1", got)
	}
	c2 := newTestClient(t, answer(200, `{"enabled":true,"mode":"cluster","local_node_id":"w2","primary_writer_id":"w3",
		"nodes":[{"id":"w1","role":"writer","writer_state":"primary"}]}`))
	cs2, _ := c2.Cluster(context.Background())
	if got := cs2.PrimaryWriter(); got != "w3" {
		t.Fatalf("primary_writer_id must win, got %q", got)
	}
}

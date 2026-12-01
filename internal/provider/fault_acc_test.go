package provider

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// lostAckProxy forwards everything to Arc, but for the first POST to each
// listed path it lets Arc perform the create and then answers 502, as when
// the acknowledgement of a committed write is lost. The provider must find
// what it created instead of failing or duplicating it.
type lostAckProxy struct {
	mu      sync.Mutex
	dropped map[string]bool
	paths   []string
	srv     *httptest.Server
}

func newLostAckProxy(t *testing.T, paths ...string) *lostAckProxy {
	t.Helper()
	target, err := url.Parse(os.Getenv("ARC_ENDPOINT"))
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	p := &lostAckProxy{dropped: map[string]bool{}, paths: paths}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && p.shouldDrop(r.URL.Path) {
			rec := httptest.NewRecorder()
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			rp.ServeHTTP(rec, r)
			if rec.Code >= 200 && rec.Code < 300 {
				http.Error(w, `{"error":"proxy: acknowledgement lost"}`, http.StatusBadGateway)
				return
			}
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *lostAckProxy) shouldDrop(path string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, want := range p.paths {
		if strings.TrimRight(path, "/") == want && !p.dropped[want] {
			p.dropped[want] = true
			return true
		}
	}
	return false
}

func (p *lostAckProxy) allDropped(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, want := range p.paths {
		if !p.dropped[want] {
			t.Errorf("the proxy never dropped a create on %s", want)
		}
	}
}

func TestAccLostAcknowledgement(t *testing.T) {
	preCheck(t)
	paths := []string{"/api/v1/auth/tokens", "/api/v1/databases", "/api/v1/retention", "/api/v1/continuous_queries"}
	enterprise := os.Getenv("ARC_ACC_ENTERPRISE") != ""
	if enterprise {
		paths = append(paths, "/api/v1/rbac/organizations")
	}
	proxy := newLostAckProxy(t, paths...)
	db, n := name("tfacc_lost_"), name("tfacc-lost-")
	cfg := fmt.Sprintf(`
provider "arc" {
  endpoint = %q
}
resource "arc_token" "t" {
  name        = %[2]q
  permissions = ["read"]
}
resource "arc_database" "d" {
  name          = %[3]q
  force_destroy = true
}
resource "arc_retention_policy" "r" {
  name           = %[2]q
  database       = arc_database.d.name
  retention_days = 30
  is_active      = false
}
resource "arc_continuous_query" "q" {
  name                    = %[2]q
  database                = arc_database.d.name
  source_measurement      = "cpu"
  destination_measurement = "cpu_1h"
  query                   = "SELECT 1 AS v WHERE {start_time} < {end_time}"
  interval                = "1h"
  is_active               = false
}
`, proxy.srv.URL, n, db)
	if enterprise {
		cfg += fmt.Sprintf(`
resource "arc_organization" "o" {
  name = %q
}
`, strings.ReplaceAll(n, "-", ""))
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("arc_token.t", "id"),
					resource.TestCheckResourceAttrSet("arc_retention_policy.r", "id"),
					resource.TestCheckResourceAttrSet("arc_continuous_query.q", "id"),
					tokenValueWorks("arc_token.t"),
					func(*terraform.State) error { proxy.allDropped(t); return nil },
				),
			},
			// The plan after apply is empty (checked by the framework), and a
			// second apply changes nothing.
			{Config: cfg, PlanOnly: true},
		},
	})
}

// tokenValueWorks checks that the secret in state is the token's current
// one: after a lost acknowledgement the provider rotates the token.
func tokenValueWorks(res string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		value := s.RootModule().Resources[res].Primary.Attributes["value"]
		req, err := http.NewRequest(http.MethodGet, strings.TrimRight(os.Getenv("ARC_ENDPOINT"), "/")+"/api/v1/auth/verify", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("the token value in state does not authenticate: %d", resp.StatusCode)
		}
		return nil
	}
}

// failingListProxy forwards to Arc but, while failList is set, answers 500
// to GET /api/v1/auth/tokens: the token create succeeds, the lookup of its
// ID does not.
type failingListProxy struct {
	failList atomic.Bool
	srv      *httptest.Server
}

func newFailingListProxy(t *testing.T) *failingListProxy {
	t.Helper()
	target, err := url.Parse(os.Getenv("ARC_ENDPOINT"))
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	p := &failingListProxy{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.failList.Load() && r.Method == http.MethodGet && strings.TrimRight(r.URL.Path, "/") == "/api/v1/auth/tokens" {
			http.Error(w, `{"error":"proxy: list failed"}`, http.StatusInternalServerError)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func TestAccTokenIDLookupFailureKeepsSecret(t *testing.T) {
	preCheck(t)
	proxy := newFailingListProxy(t)
	cfg := fmt.Sprintf(`
provider "arc" {
  endpoint = %q
}
resource "arc_token" "t" {
  name        = %q
  permissions = ["read"]
}`, proxy.srv.URL, name("tfacc-nullid-"))
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				// Created, but its ID cannot be looked up: the error names
				// it, and the token and its secret stay in state.
				PreConfig:   func() { proxy.failList.Store(true) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`finding its ID failed`),
			},
			{
				// The lookup still fails on refresh: an error, not a
				// silent removal of the token (and its secret) from state.
				PreConfig:   func() { proxy.failList.Store(true) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Looking up the token by name failed`),
			},
			{
				// Lookups work again: the run settles, and the token in
				// state authenticates.
				PreConfig: func() { proxy.failList.Store(false) },
				Config:    cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("arc_token.t", "id"),
					tokenValueWorks("arc_token.t"),
				),
			},
		},
	})
}

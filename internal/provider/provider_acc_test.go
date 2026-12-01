package provider

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Acceptance tests run against a live Arc:
//
//	TF_ACC=1 ARC_ENDPOINT=http://127.0.0.1:8000 ARC_TOKEN=<admin token> go test ./internal/provider/
//
// ARC_ACC_ENTERPRISE=1 adds RBAC and governance (needs a license with rbac
// and query_governance, and governance.enabled=true); ARC_ACC_TIERING=1 adds
// tiering policies (tiered_storage.enabled=true). The server must run with
// delete.enabled=true so databases can be destroyed.

var protoV6 = map[string]func() (tfprotov6.ProviderServer, error){
	"arc": providerserver.NewProtocol6WithError(New("test")()),
}

func preCheck(t *testing.T) {
	t.Helper()
	if os.Getenv("ARC_ENDPOINT") == "" {
		t.Fatal("ARC_ENDPOINT must be set for acceptance tests")
	}
}

func needEnv(t *testing.T, name string) {
	t.Helper()
	if os.Getenv(name) == "" {
		t.Skipf("%s not set", name)
	}
}

const providerBlock = `provider "arc" {}
`

func name(prefix string) string {
	return prefix + acctest.RandStringFromCharSet(8, "abcdefghijklmnopqrstuvwxyz0123456789")
}

func TestAccDatabase(t *testing.T) {
	db := name("tfacc_db_")
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				Config: providerBlock + fmt.Sprintf(`
resource "arc_database" "d" {
  name          = %q
  force_destroy = true
}`, db),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("arc_database.d", "id", db),
					resource.TestCheckResourceAttr("arc_database.d", "measurement_count", "0"),
				),
			},
			{
				ResourceName:            "arc_database.d",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"force_destroy", "timeouts"},
			},
			{
				// Without force_destroy the provider refuses to delete.
				Config: providerBlock + fmt.Sprintf(`
resource "arc_database" "d" {
  name = %q
}`, db),
			},
			{
				Config: providerBlock + fmt.Sprintf(`
resource "arc_database" "d" {
  name = %q
}`, db),
				Destroy:     true,
				ExpectError: regexp.MustCompile(`force_destroy`),
			},
			{
				Config: providerBlock + fmt.Sprintf(`
resource "arc_database" "d" {
  name          = %q
  force_destroy = true
}`, db),
			},
		},
	})
}

func TestAccToken(t *testing.T) {
	tok := name("tfacc-tok-")
	cfg := func(desc, perms, trigger string) string {
		return providerBlock + fmt.Sprintf(`
resource "arc_token" "t" {
  name              = %q
  description       = %q
  permissions       = %s
  rotation_triggers = { v = %q }
}`, tok, desc, perms, trigger)
	}
	var first string
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				Config: cfg("one", `["read", "write"]`, "1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("arc_token.t", "permissions.#", "2"),
					resource.TestCheckResourceAttr("arc_token.t", "enabled", "true"),
					resource.TestCheckResourceAttrSet("arc_token.t", "value"),
					captureAttr("arc_token.t", "value", &first),
				),
			},
			{
				// Update in place: description and permissions; the secret stays.
				Config: cfg("two", `["read"]`, "1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("arc_token.t", "description", "two"),
					resource.TestCheckResourceAttr("arc_token.t", "permissions.#", "1"),
					checkAttrEquals("arc_token.t", "value", &first),
				),
			},
			{
				// A trigger change rotates the secret, keeping the ID.
				Config: cfg("two", `["read"]`, "2"),
				Check:  checkAttrDiffers("arc_token.t", "value", &first),
			},
			{
				// RBAC-only token: an empty permission set.
				Config: cfg("two", `[]`, "2"),
				Check:  resource.TestCheckResourceAttr("arc_token.t", "permissions.#", "0"),
			},
			{
				ResourceName:            "arc_token.t",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"value", "rotation_triggers"},
			},
		},
	})
}

func TestAccTokenImportDoesNotRotate(t *testing.T) {
	tok := name("tfacc-imp-")
	withTriggers := providerBlock + fmt.Sprintf(`
resource "arc_token" "t" {
  name              = %q
  permissions       = ["read"]
  rotation_triggers = { v = "1" }
}`, tok)
	without := providerBlock + fmt.Sprintf(`
resource "arc_token" "t" {
  name        = %q
  permissions = ["read"]
}`, tok)
	var secret string
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: without, Check: captureAttr("arc_token.t", "value", &secret)},
			// Adding triggers where there were none (as after an import)
			// must not rotate the secret clients are using.
			{Config: withTriggers, Check: checkAttrEquals("arc_token.t", "value", &secret)},
			// Nor does removing them all.
			{Config: without, Check: checkAttrEquals("arc_token.t", "value", &secret)},
		},
	})
}

func TestAccTokenDuplicateName(t *testing.T) {
	tok := name("tfacc-dup-")
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{
				Config: providerBlock + fmt.Sprintf(`
resource "arc_token" "a" {
  name        = %[1]q
  permissions = ["read"]
}
resource "arc_token" "b" {
  name        = %[1]q
  permissions = ["read"]
  depends_on  = [arc_token.a]
}`, tok),
				ExpectError: regexp.MustCompile(`already exists`),
			},
		},
	})
}

func TestAccRetentionPolicy(t *testing.T) {
	db, rp := name("tfacc_rp_"), name("tfacc-rp-")
	cfg := func(days int, active bool, measurement string) string {
		m := ""
		if measurement != "" {
			m = fmt.Sprintf("measurement = %q", measurement)
		}
		return providerBlock + fmt.Sprintf(`
resource "arc_database" "d" {
  name          = %q
  force_destroy = true
}
resource "arc_retention_policy" "p" {
  name           = %q
  database       = arc_database.d.name
  retention_days = %d
  is_active      = %t
  %s
}`, db, rp, days, active, m)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: cfg(30, false, ""), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("arc_retention_policy.p", "retention_days", "30"),
				resource.TestCheckResourceAttr("arc_retention_policy.p", "buffer_days", "0"),
				resource.TestCheckNoResourceAttr("arc_retention_policy.p", "measurement"),
			)},
			{Config: cfg(60, true, "cpu"), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("arc_retention_policy.p", "retention_days", "60"),
				resource.TestCheckResourceAttr("arc_retention_policy.p", "is_active", "true"),
				resource.TestCheckResourceAttr("arc_retention_policy.p", "measurement", "cpu"),
			)},
			{Config: cfg(60, false, "")},
			{ResourceName: "arc_retention_policy.p", ImportState: true, ImportStateVerify: true},
		},
	})
}

func TestAccContinuousQuery(t *testing.T) {
	db, cq := name("tfacc_cq_"), name("tfacc-cq-")
	cfg := func(interval, tags string) string {
		return providerBlock + fmt.Sprintf(`
resource "arc_database" "d" {
  name          = %[1]q
  force_destroy = true
}
resource "arc_continuous_query" "q" {
  name                    = %[2]q
  database                = arc_database.d.name
  source_measurement      = "cpu"
  destination_measurement = "cpu_1h"
  query                   = "SELECT time_bucket(INTERVAL '1 hour', time) AS time, host, avg(usage) AS usage FROM %[1]s.cpu WHERE time >= {start_time} AND time < {end_time} GROUP BY 1, 2"
  interval                = %[3]q
  tag_columns             = %[4]s
  is_active               = false
}`, db, cq, interval, tags)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: cfg("5s", `[]`), ExpectError: regexp.MustCompile(`less than 10s`)},
			{Config: cfg("1h", `[]`)},
			{Config: cfg("30m", `["host"]`), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("arc_continuous_query.q", "interval", "30m"),
				resource.TestCheckResourceAttr("arc_continuous_query.q", "tag_columns.0", "host"),
			)},
			{ResourceName: "arc_continuous_query.q", ImportState: true, ImportStateVerify: true},
		},
	})
}

func TestAccRBAC(t *testing.T) {
	needEnv(t, "ARC_ACC_ENTERPRISE")
	org, team, tok := name("tfaccorg"), name("tfaccteam"), name("tfacc-member-")
	cfg := func(orgDesc, pattern, perms string, teamEnabled bool) string {
		return providerBlock + fmt.Sprintf(`
resource "arc_organization" "o" {
  name        = %q
  description = %q
}
resource "arc_team" "t" {
  organization_id = arc_organization.o.id
  name            = %q
  enabled         = %t
}
resource "arc_role" "r" {
  team_id          = arc_team.t.id
  database_pattern = %q
  permissions      = %s
}
resource "arc_measurement_permission" "m" {
  role_id             = arc_role.r.id
  measurement_pattern = "cpu*"
  permissions         = ["read"]
}
resource "arc_token" "member" {
  name        = %q
  permissions = []
}
resource "arc_token_team_membership" "x" {
  token_id = arc_token.member.id
  team_id  = arc_team.t.id
}`, org, orgDesc, team, teamEnabled, pattern, perms, tok)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: cfg("first", "prod_*", `["read"]`, true)},
			{Config: cfg("second", "prod*", `["read", "write"]`, false), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("arc_organization.o", "description", "second"),
				resource.TestCheckResourceAttr("arc_team.t", "enabled", "false"),
				resource.TestCheckResourceAttr("arc_role.r", "permissions.#", "2"),
			)},
			{ResourceName: "arc_organization.o", ImportState: true, ImportStateVerify: true},
			{ResourceName: "arc_team.t", ImportState: true, ImportStateVerify: true},
			{ResourceName: "arc_role.r", ImportState: true, ImportStateVerify: true},
			{ResourceName: "arc_measurement_permission.m", ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc: pairID("arc_measurement_permission.m", "role_id", "id")},
			{ResourceName: "arc_token_team_membership.x", ImportState: true, ImportStateVerify: true},
		},
	})
}

func TestAccGovernancePolicy(t *testing.T) {
	needEnv(t, "ARC_ACC_ENTERPRISE")
	tok := name("tfacc-gov-")
	cfg := func(perMin, rows int) string {
		return providerBlock + fmt.Sprintf(`
resource "arc_token" "t" {
  name        = %q
  permissions = ["read"]
}
resource "arc_governance_policy" "g" {
  token_id              = arc_token.t.id
  rate_limit_per_minute = %d
  max_rows_per_query    = %d
}`, tok, perMin, rows)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: cfg(60, 0)},
			{Config: cfg(120, 100000), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("arc_governance_policy.g", "rate_limit_per_minute", "120"),
				resource.TestCheckResourceAttr("arc_governance_policy.g", "max_rows_per_query", "100000"),
				resource.TestCheckResourceAttr("arc_governance_policy.g", "max_queries_per_day", "0"),
			)},
			{ResourceName: "arc_governance_policy.g", ImportState: true, ImportStateVerify: true},
		},
	})
}

func TestAccTieringPolicy(t *testing.T) {
	needEnv(t, "ARC_ACC_TIERING")
	db := name("tfacc_tier_")
	cfg := func(body string) string {
		return providerBlock + fmt.Sprintf(`
resource "arc_database" "d" {
  name          = %q
  force_destroy = true
}
resource "arc_tiering_policy" "p" {
  database = arc_database.d.name
  %s
}`, db, body)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: cfg(`hot_max_age_days = 7`)},
			{Config: cfg(`hot_only = true`), Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("arc_tiering_policy.p", "hot_only", "true"),
				resource.TestCheckNoResourceAttr("arc_tiering_policy.p", "hot_max_age_days"),
			)},
			{ResourceName: "arc_tiering_policy.p", ImportState: true, ImportStateVerify: true},
		},
	})
}

func TestAccServerDataSource(t *testing.T) {
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: providerBlock + `
data "arc_server" "s" {}
data "arc_databases" "all" {}`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestMatchResourceAttr("data.arc_server.s", "mode", regexp.MustCompile(`^(standalone|cluster)$`)),
				resource.TestCheckResourceAttrSet("data.arc_databases.all", "names.#"),
			),
		}},
	})
}

// ---- helpers ----

func captureAttr(res, attr string, into *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[res]
		if !ok {
			return fmt.Errorf("%s not in state", res)
		}
		*into = rs.Primary.Attributes[attr]
		return nil
	}
}

func checkAttrEquals(res, attr string, want *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		got := s.RootModule().Resources[res].Primary.Attributes[attr]
		if got != *want {
			return fmt.Errorf("%s.%s changed", res, attr)
		}
		return nil
	}
}

func checkAttrDiffers(res, attr string, old *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		got := s.RootModule().Resources[res].Primary.Attributes[attr]
		if got == "" || got == *old {
			return fmt.Errorf("%s.%s did not change", res, attr)
		}
		return nil
	}
}

func pairID(res, a, b string) resource.ImportStateIdFunc {
	return func(s *terraform.State) (string, error) {
		rs, ok := s.RootModule().Resources[res]
		if !ok {
			return "", fmt.Errorf("%s not in state", res)
		}
		return rs.Primary.Attributes[a] + "/" + rs.Primary.Attributes[b], nil
	}
}

func TestAccTokenRevokedIsReplaced(t *testing.T) {
	tok := name("tfacc-revoked-")
	cfg := providerBlock + fmt.Sprintf(`
resource "arc_token" "t" {
  name        = %q
  permissions = ["read"]
}`, tok)
	var firstID string
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { preCheck(t) },
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: cfg, Check: captureAttr("arc_token.t", "id", &firstID)},
			{
				// Revoke it behind Terraform's back: the next apply must
				// replace it, since a revoke cannot be undone.
				PreConfig: func() { revokeToken(t, firstID) },
				Config:    cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("arc_token.t", "enabled", "true"),
					checkAttrDiffers("arc_token.t", "id", &firstID),
				),
			},
		},
	})
}

func revokeToken(t *testing.T, id string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(os.Getenv("ARC_ENDPOINT"), "/")+"/api/v1/auth/tokens/"+id+"/revoke", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("ARC_TOKEN"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke answered %d", resp.StatusCode)
	}
}

package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ---- databases ----

// Database is a database as GET returns it.
type Database struct {
	Name             string `json:"name"`
	MeasurementCount int64  `json:"measurement_count"`
}

func (c *Client) CreateDatabase(ctx context.Context, name string) (*Database, error) {
	var d Database
	_, err := c.do(ctx, request{method: http.MethodPost, path: "/api/v1/databases", body: map[string]string{"name": name}, mutating: true}, &d)
	return &d, err
}

func (c *Client) GetDatabase(ctx context.Context, name string) (*Database, error) {
	var d Database
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/api/v1/databases/" + pathEscape(name)}, &d)
	return &d, err
}

func (c *Client) ListDatabases(ctx context.Context) ([]Database, error) {
	var out struct {
		Databases []Database `json:"databases"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/api/v1/databases"}, &out)
	return out.Databases, err
}

// DeleteDatabase deletes a database and all of its data. Arc refuses
// without confirm=true.
func (c *Client) DeleteDatabase(ctx context.Context, name string) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: "/api/v1/databases/" + pathEscape(name), query: url.Values{"confirm": {"true"}}, mutating: true, long: true}, nil)
	return err
}

// ---- tokens ----

// TokenInfo is a token as Arc lists it (never its secret).
type TokenInfo struct {
	ID          int64    `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Permissions []string `json:"permissions"`
	CreatedAt   string   `json:"created_at"`
	Enabled     bool     `json:"enabled"`
	ExpiresAt   *string  `json:"expires_at"`
	NodeLocal   bool     `json:"node_local"`
	NodeID      string   `json:"node_id"`
}

// TokenCreate is POST /api/v1/auth/tokens.
type TokenCreate struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Permissions []string `json:"permissions"`
	ExpiresIn   string   `json:"expires_in,omitempty"`
}

// CreateToken returns the secret. Arc's answer carries no ID.
func (c *Client) CreateToken(ctx context.Context, t TokenCreate) (string, error) {
	if t.Permissions == nil {
		t.Permissions = []string{}
	}
	var out struct {
		Token string `json:"token"`
	}
	_, err := c.do(ctx, request{method: http.MethodPost, path: "/api/v1/auth/tokens", body: t, mutating: true}, &out)
	if err == nil && out.Token == "" {
		return "", fmt.Errorf("token created, but the answer carried no secret")
	}
	return out.Token, err
}

func (c *Client) ListTokens(ctx context.Context) ([]TokenInfo, error) {
	var out struct {
		Tokens []TokenInfo `json:"tokens"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/api/v1/auth/tokens"}, &out)
	return out.Tokens, err
}

func (c *Client) GetToken(ctx context.Context, id int64) (*TokenInfo, error) {
	var out struct {
		Token *TokenInfo `json:"token"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath("/api/v1/auth/tokens", id)}, &out)
	if err != nil {
		return nil, err
	}
	if out.Token == nil {
		return nil, fmt.Errorf("the answer for token %d carried no token", id)
	}
	return out.Token, nil
}

// TokenUpdate is PATCH /api/v1/auth/tokens/:id; nil fields are unchanged.
type TokenUpdate struct {
	Name        *string   `json:"name,omitempty"`
	Description *string   `json:"description,omitempty"`
	Permissions *[]string `json:"permissions,omitempty"`
	ExpiresIn   *string   `json:"expires_in,omitempty"`
}

func (c *Client) UpdateToken(ctx context.Context, id int64, u TokenUpdate) error {
	_, err := c.do(ctx, request{method: http.MethodPatch, path: idPath("/api/v1/auth/tokens", id), body: u, mutating: true}, nil)
	return err
}

// RotateToken returns the new secret; the ID is kept.
func (c *Client) RotateToken(ctx context.Context, id int64) (string, error) {
	var out struct {
		NewToken string `json:"new_token"`
	}
	_, err := c.do(ctx, request{method: http.MethodPost, path: idPath("/api/v1/auth/tokens", id) + "/rotate", mutating: true}, &out)
	if err == nil && out.NewToken == "" {
		return "", fmt.Errorf("token %d rotated, but the answer carried no secret", id)
	}
	return out.NewToken, err
}

func (c *Client) DeleteToken(ctx context.Context, id int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath("/api/v1/auth/tokens", id), mutating: true}, nil)
	return err
}

// Membership is a token's membership of a team.
type Membership struct {
	ID      int64 `json:"id"`
	TokenID int64 `json:"token_id"`
	TeamID  int64 `json:"team_id"`
}

func (c *Client) AddTokenToTeam(ctx context.Context, tokenID, teamID int64) error {
	_, err := c.do(ctx, request{method: http.MethodPost, path: idPath("/api/v1/auth/tokens", tokenID) + "/teams", body: map[string]int64{"team_id": teamID}, mutating: true}, nil)
	return err
}

// TokenTeams lists the teams of a token (the team IDs).
func (c *Client) TokenTeams(ctx context.Context, tokenID int64) ([]int64, error) {
	var out map[string]any
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath("/api/v1/auth/tokens", tokenID) + "/teams"}, &out)
	if err != nil {
		return nil, err
	}
	var ids []int64
	if teams, ok := out["teams"].([]any); ok {
		for _, t := range teams {
			if m, ok := t.(map[string]any); ok {
				// A team object (id) or a membership (team_id).
				if v, ok := m["team_id"].(float64); ok {
					ids = append(ids, int64(v))
				} else if v, ok := m["id"].(float64); ok {
					ids = append(ids, int64(v))
				}
			}
		}
	}
	return ids, nil
}

func (c *Client) RemoveTokenFromTeam(ctx context.Context, tokenID, teamID int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath("/api/v1/auth/tokens", tokenID) + "/teams/" + strconv.FormatInt(teamID, 10), mutating: true}, nil)
	return err
}

// ---- retention policies ----

// RetentionPolicy as Arc returns it.
type RetentionPolicy struct {
	ID            int64   `json:"id"`
	Name          string  `json:"name"`
	Database      string  `json:"database"`
	Measurement   *string `json:"measurement"`
	RetentionDays int64   `json:"retention_days"`
	BufferDays    int64   `json:"buffer_days"`
	IsActive      bool    `json:"is_active"`
	CreatedAt     string  `json:"created_at"`
}

// RetentionPolicyInput is the create/update body; every field is sent.
type RetentionPolicyInput struct {
	Name          string  `json:"name"`
	Database      string  `json:"database"`
	Measurement   *string `json:"measurement"`
	RetentionDays int64   `json:"retention_days"`
	BufferDays    int64   `json:"buffer_days"`
	IsActive      bool    `json:"is_active"`
}

// CreateRetentionPolicy returns the policy, or nil when Arc answered 202
// (committed, not applied on this node yet): look it up by name.
func (c *Client) CreateRetentionPolicy(ctx context.Context, in RetentionPolicyInput) (*RetentionPolicy, error) {
	var p RetentionPolicy
	resp, err := c.do(ctx, request{method: http.MethodPost, path: "/api/v1/retention", body: in, mutating: true}, &p)
	if err != nil {
		return nil, err
	}
	if resp.status == http.StatusAccepted || p.ID == 0 {
		return nil, nil
	}
	return &p, nil
}

func (c *Client) GetRetentionPolicy(ctx context.Context, id int64) (*RetentionPolicy, error) {
	var p RetentionPolicy
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath("/api/v1/retention", id)}, &p)
	return &p, err
}

func (c *Client) ListRetentionPolicies(ctx context.Context) ([]RetentionPolicy, error) {
	var out []RetentionPolicy
	_, err := c.do(ctx, request{method: http.MethodGet, path: "/api/v1/retention"}, &out)
	return out, err
}

func (c *Client) UpdateRetentionPolicy(ctx context.Context, id int64, in RetentionPolicyInput) (*RetentionPolicy, error) {
	var p RetentionPolicy
	_, err := c.do(ctx, request{method: http.MethodPut, path: idPath("/api/v1/retention", id), body: in, mutating: true}, &p)
	if err != nil {
		return nil, err
	}
	if p.ID == 0 {
		return nil, nil
	}
	return &p, nil
}

func (c *Client) DeleteRetentionPolicy(ctx context.Context, id int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath("/api/v1/retention", id), mutating: true}, nil)
	return err
}

// ---- continuous queries ----

// ContinuousQuery as Arc returns it.
type ContinuousQuery struct {
	ID                     int64    `json:"id"`
	Name                   string   `json:"name"`
	Description            *string  `json:"description"`
	Database               string   `json:"database"`
	SourceMeasurement      string   `json:"source_measurement"`
	DestinationMeasurement string   `json:"destination_measurement"`
	Query                  string   `json:"query"`
	Interval               string   `json:"interval"`
	TagColumns             []string `json:"tag_columns"`
	RetentionDays          *int64   `json:"retention_days"`
	DeleteSourceAfterDays  *int64   `json:"delete_source_after_days"`
	IsActive               bool     `json:"is_active"`
	CreatedAt              string   `json:"created_at"`
}

// ContinuousQueryInput is the create/update body; every field is sent.
type ContinuousQueryInput struct {
	Name                   string   `json:"name"`
	Description            *string  `json:"description"`
	Database               string   `json:"database"`
	SourceMeasurement      string   `json:"source_measurement"`
	DestinationMeasurement string   `json:"destination_measurement"`
	Query                  string   `json:"query"`
	Interval               string   `json:"interval"`
	TagColumns             []string `json:"tag_columns"`
	RetentionDays          *int64   `json:"retention_days"`
	DeleteSourceAfterDays  *int64   `json:"delete_source_after_days"`
	IsActive               bool     `json:"is_active"`
}

const cqPath = "/api/v1/continuous_queries"

func (c *Client) CreateContinuousQuery(ctx context.Context, in ContinuousQueryInput) (*ContinuousQuery, error) {
	var q ContinuousQuery
	resp, err := c.do(ctx, request{method: http.MethodPost, path: cqPath, body: in, mutating: true}, &q)
	if err != nil {
		return nil, err
	}
	if resp.status == http.StatusAccepted || q.ID == 0 {
		return nil, nil
	}
	return &q, nil
}

func (c *Client) GetContinuousQuery(ctx context.Context, id int64) (*ContinuousQuery, error) {
	var q ContinuousQuery
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath(cqPath, id)}, &q)
	return &q, err
}

func (c *Client) ListContinuousQueries(ctx context.Context) ([]ContinuousQuery, error) {
	var out []ContinuousQuery
	_, err := c.do(ctx, request{method: http.MethodGet, path: cqPath}, &out)
	return out, err
}

func (c *Client) UpdateContinuousQuery(ctx context.Context, id int64, in ContinuousQueryInput) (*ContinuousQuery, error) {
	var q ContinuousQuery
	_, err := c.do(ctx, request{method: http.MethodPut, path: idPath(cqPath, id), body: in, mutating: true}, &q)
	if err != nil {
		return nil, err
	}
	if q.ID == 0 {
		return nil, nil
	}
	return &q, nil
}

func (c *Client) DeleteContinuousQuery(ctx context.Context, id int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath(cqPath, id), mutating: true}, nil)
	return err
}

// ---- RBAC ----

// Organization as Arc returns it.
type Organization struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	CreatedAt   string `json:"created_at"`
}

// Team as Arc returns it.
type Team struct {
	ID             int64  `json:"id"`
	OrganizationID int64  `json:"organization_id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Enabled        bool   `json:"enabled"`
	CreatedAt      string `json:"created_at"`
}

// Role as Arc returns it.
type Role struct {
	ID              int64    `json:"id"`
	TeamID          int64    `json:"team_id"`
	DatabasePattern string   `json:"database_pattern"`
	Permissions     []string `json:"permissions"`
	CreatedAt       string   `json:"created_at"`
}

// MeasurementPermission as Arc returns it.
type MeasurementPermission struct {
	ID                 int64    `json:"id"`
	RoleID             int64    `json:"role_id"`
	MeasurementPattern string   `json:"measurement_pattern"`
	Permissions        []string `json:"permissions"`
	CreatedAt          string   `json:"created_at"`
}

const rbac = "/api/v1/rbac"

// OrgInput is the create body; OrgUpdate the PATCH body.
type OrgInput struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type NamedUpdate struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Enabled     *bool   `json:"enabled,omitempty"`
}

func (c *Client) CreateOrganization(ctx context.Context, in OrgInput) (*Organization, error) {
	var out struct {
		Organization *Organization `json:"organization"`
	}
	_, err := c.do(ctx, request{method: http.MethodPost, path: rbac + "/organizations", body: in, mutating: true}, &out)
	return out.Organization, err
}

func (c *Client) GetOrganization(ctx context.Context, id int64) (*Organization, error) {
	var out struct {
		Organization *Organization `json:"organization"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath(rbac+"/organizations", id)}, &out)
	if err == nil && out.Organization == nil {
		err = fmt.Errorf("the answer for organization %d carried no organization", id)
	}
	return out.Organization, err
}

func (c *Client) ListOrganizations(ctx context.Context) ([]Organization, error) {
	var out struct {
		Organizations []Organization `json:"organizations"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: rbac + "/organizations"}, &out)
	return out.Organizations, err
}

func (c *Client) UpdateOrganization(ctx context.Context, id int64, u NamedUpdate) error {
	_, err := c.do(ctx, request{method: http.MethodPatch, path: idPath(rbac+"/organizations", id), body: u, mutating: true}, nil)
	return err
}

func (c *Client) DeleteOrganization(ctx context.Context, id int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath(rbac+"/organizations", id), mutating: true}, nil)
	return err
}

func (c *Client) CreateTeam(ctx context.Context, orgID int64, in OrgInput) (*Team, error) {
	var out struct {
		Team *Team `json:"team"`
	}
	_, err := c.do(ctx, request{method: http.MethodPost, path: idPath(rbac+"/organizations", orgID) + "/teams", body: in, mutating: true}, &out)
	return out.Team, err
}

func (c *Client) GetTeam(ctx context.Context, id int64) (*Team, error) {
	var out struct {
		Team *Team `json:"team"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath(rbac+"/teams", id)}, &out)
	if err == nil && out.Team == nil {
		err = fmt.Errorf("the answer for team %d carried no team", id)
	}
	return out.Team, err
}

func (c *Client) ListTeams(ctx context.Context, orgID int64) ([]Team, error) {
	var out struct {
		Teams []Team `json:"teams"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath(rbac+"/organizations", orgID) + "/teams"}, &out)
	return out.Teams, err
}

func (c *Client) UpdateTeam(ctx context.Context, id int64, u NamedUpdate) error {
	_, err := c.do(ctx, request{method: http.MethodPatch, path: idPath(rbac+"/teams", id), body: u, mutating: true}, nil)
	return err
}

func (c *Client) DeleteTeam(ctx context.Context, id int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath(rbac+"/teams", id), mutating: true}, nil)
	return err
}

// RoleInput is the create and PATCH body.
type RoleInput struct {
	DatabasePattern string   `json:"database_pattern"`
	Permissions     []string `json:"permissions"`
}

func (c *Client) CreateRole(ctx context.Context, teamID int64, in RoleInput) (*Role, error) {
	var out struct {
		Role *Role `json:"role"`
	}
	_, err := c.do(ctx, request{method: http.MethodPost, path: idPath(rbac+"/teams", teamID) + "/roles", body: in, mutating: true}, &out)
	return out.Role, err
}

func (c *Client) GetRole(ctx context.Context, id int64) (*Role, error) {
	var out struct {
		Role *Role `json:"role"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath(rbac+"/roles", id)}, &out)
	if err == nil && out.Role == nil {
		err = fmt.Errorf("the answer for role %d carried no role", id)
	}
	return out.Role, err
}

func (c *Client) UpdateRole(ctx context.Context, id int64, in RoleInput) error {
	_, err := c.do(ctx, request{method: http.MethodPatch, path: idPath(rbac+"/roles", id), body: in, mutating: true}, nil)
	return err
}

func (c *Client) DeleteRole(ctx context.Context, id int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath(rbac+"/roles", id), mutating: true}, nil)
	return err
}

// MeasurementPermissionInput is the create body.
type MeasurementPermissionInput struct {
	MeasurementPattern string   `json:"measurement_pattern"`
	Permissions        []string `json:"permissions"`
}

func (c *Client) CreateMeasurementPermission(ctx context.Context, roleID int64, in MeasurementPermissionInput) (*MeasurementPermission, error) {
	var out struct {
		MP *MeasurementPermission `json:"measurement_permission"`
	}
	_, err := c.do(ctx, request{method: http.MethodPost, path: idPath(rbac+"/roles", roleID) + "/measurements", body: in, mutating: true}, &out)
	return out.MP, err
}

func (c *Client) ListMeasurementPermissions(ctx context.Context, roleID int64) ([]MeasurementPermission, error) {
	var out struct {
		MPs []MeasurementPermission `json:"measurement_permissions"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath(rbac+"/roles", roleID) + "/measurements"}, &out)
	return out.MPs, err
}

func (c *Client) DeleteMeasurementPermission(ctx context.Context, id int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath(rbac+"/measurement-permissions", id), mutating: true}, nil)
	return err
}

// ---- tiering policies ----

// TieringPolicy as Arc returns it.
type TieringPolicy struct {
	ID            int64  `json:"id"`
	Database      string `json:"database"`
	HotOnly       bool   `json:"hot_only"`
	HotMaxAgeDays *int64 `json:"hot_max_age_days"`
}

// TieringPolicyInput is the PUT body (a full replacement).
type TieringPolicyInput struct {
	HotOnly       bool   `json:"hot_only"`
	HotMaxAgeDays *int64 `json:"hot_max_age_days"`
}

const tieringPath = "/api/v1/tiering/policies"

func (c *Client) GetTieringPolicy(ctx context.Context, database string) (*TieringPolicy, error) {
	var p TieringPolicy
	_, err := c.do(ctx, request{method: http.MethodGet, path: tieringPath + "/" + pathEscape(database)}, &p)
	return &p, err
}

func (c *Client) PutTieringPolicy(ctx context.Context, database string, in TieringPolicyInput) error {
	_, err := c.do(ctx, request{method: http.MethodPut, path: tieringPath + "/" + pathEscape(database), body: in, mutating: true}, nil)
	return err
}

func (c *Client) DeleteTieringPolicy(ctx context.Context, database string) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: tieringPath + "/" + pathEscape(database), mutating: true}, nil)
	return err
}

// ---- governance policies ----

// GovernancePolicy as Arc returns it.
type GovernancePolicy struct {
	ID                 int64 `json:"id"`
	TokenID            int64 `json:"token_id"`
	RateLimitPerMinute int64 `json:"rate_limit_per_minute"`
	RateLimitPerHour   int64 `json:"rate_limit_per_hour"`
	MaxQueriesPerHour  int64 `json:"max_queries_per_hour"`
	MaxQueriesPerDay   int64 `json:"max_queries_per_day"`
	MaxRowsPerQuery    int64 `json:"max_rows_per_query"`
	MaxScanDurationSec int64 `json:"max_scan_duration_sec"`
}

const govPath = "/api/v1/governance/policies"

func (c *Client) CreateGovernancePolicy(ctx context.Context, p GovernancePolicy) (*GovernancePolicy, error) {
	var out struct {
		Policy *GovernancePolicy `json:"policy"`
	}
	_, err := c.do(ctx, request{method: http.MethodPost, path: govPath, body: p, mutating: true}, &out)
	return out.Policy, err
}

func (c *Client) GetGovernancePolicy(ctx context.Context, tokenID int64) (*GovernancePolicy, error) {
	var out struct {
		Policy *GovernancePolicy `json:"policy"`
	}
	_, err := c.do(ctx, request{method: http.MethodGet, path: idPath(govPath, tokenID)}, &out)
	if err == nil && out.Policy == nil {
		err = fmt.Errorf("the answer for the governance policy of token %d carried no policy", tokenID)
	}
	return out.Policy, err
}

func (c *Client) UpdateGovernancePolicy(ctx context.Context, p GovernancePolicy) (*GovernancePolicy, error) {
	var out struct {
		Policy *GovernancePolicy `json:"policy"`
	}
	_, err := c.do(ctx, request{method: http.MethodPut, path: idPath(govPath, p.TokenID), body: p, mutating: true}, &out)
	return out.Policy, err
}

func (c *Client) DeleteGovernancePolicy(ctx context.Context, tokenID int64) error {
	_, err := c.do(ctx, request{method: http.MethodDelete, path: idPath(govPath, tokenID), mutating: true}, nil)
	return err
}

// ---- polling ----

// Poll calls f until it reports done or the consistency timeout passes.
func (c *Client) Poll(ctx context.Context, f func() (bool, error)) error {
	deadline := time.Now().Add(c.consistencyTimeout)
	wait := 100 * time.Millisecond
	for {
		done, err := f()
		if err != nil || done {
			return err
		}
		if time.Now().After(deadline) {
			return errPollTimeout
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if wait < 2*time.Second {
			wait *= 2
		}
	}
}

var errPollTimeout = fmt.Errorf("timed out waiting for Arc to show the change")

// IsPollTimeout reports Poll's timeout.
func IsPollTimeout(err error) bool { return err == errPollTimeout }

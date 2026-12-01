resource "arc_governance_policy" "grafana" {
  token_id              = arc_token.grafana.id
  rate_limit_per_minute = 120
  max_rows_per_query    = 1000000
  max_scan_duration_sec = 30
}

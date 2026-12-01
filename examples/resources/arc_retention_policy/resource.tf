resource "arc_retention_policy" "metrics_90d" {
  name           = "metrics-90d"
  database       = arc_database.metrics.name
  retention_days = 90
  buffer_days    = 1

  # An active policy deletes data older than retention_days + buffer_days.
  is_active = true
}

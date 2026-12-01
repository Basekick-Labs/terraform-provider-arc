resource "arc_tiering_policy" "metrics" {
  database         = arc_database.metrics.name
  hot_max_age_days = 7
}

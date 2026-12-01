resource "arc_token" "grafana" {
  name        = "grafana"
  description = "Grafana dashboards, read only"
  permissions = ["read"]

  # Change a value to rotate the secret; the token keeps its ID.
  rotation_triggers = {
    rotated = "2026-12"
  }
}

output "grafana_token" {
  value     = arc_token.grafana.value
  sensitive = true
}

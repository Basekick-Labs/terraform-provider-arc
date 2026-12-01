# Narrow the role to the cpu* measurements.
resource "arc_measurement_permission" "cpu_only" {
  role_id             = arc_role.prod_read.id
  measurement_pattern = "cpu*"
  permissions         = ["read"]
}

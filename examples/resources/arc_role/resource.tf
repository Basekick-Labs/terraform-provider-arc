# Read access to every database whose name starts with "prod_".
resource "arc_role" "prod_read" {
  team_id          = arc_team.analysts.id
  database_pattern = "prod_*"
  permissions      = ["read"]
}

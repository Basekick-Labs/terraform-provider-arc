# A token whose access comes only from its teams.
resource "arc_token" "analyst" {
  name        = "analyst-dashboards"
  permissions = []
}

resource "arc_token_team_membership" "analyst" {
  token_id = arc_token.analyst.id
  team_id  = arc_team.analysts.id
}

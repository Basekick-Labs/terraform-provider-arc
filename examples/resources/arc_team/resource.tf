resource "arc_team" "analysts" {
  organization_id = arc_organization.acme.id
  name            = "analysts"
}

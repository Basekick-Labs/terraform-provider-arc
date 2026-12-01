## Unreleased

- `arc_token`: removing every `rotation_triggers` entry no longer rotates the secret (adding them to a token that had none already did not).

## 0.1.0 (December 1, 2026)

First release.

- Resources: `arc_database`, `arc_token`, `arc_retention_policy`, `arc_continuous_query`, `arc_organization`, `arc_team`, `arc_role`, `arc_measurement_permission`, `arc_token_team_membership`, `arc_tiering_policy`, `arc_governance_policy`.
- Data sources: `arc_server`, `arc_databases`, `arc_token`.
- Works with Arc standalone and both Arc Enterprise cluster patterns, through one pinned node; the provider stops if requests reach a different node.
- Writes whose outcome is unknown (a lost acknowledgement) are resolved by name for uniquely named resources; a token is rotated so its secret is known.
- Tested with Terraform 1.5 and 1.17, OpenTofu 1.13, and Arc 26.09.4 (standalone and cluster) and Arc main.

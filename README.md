# Terraform provider for Arc

Manage a running [Arc](https://github.com/Basekick-Labs/arc) server with Terraform or OpenTofu: databases, API tokens, retention policies and continuous queries on any Arc, plus RBAC, tiered-storage policies and query governance on Arc Enterprise.

```hcl
terraform {
  required_providers {
    arc = { source = "basekick-labs/arc" }
  }
}

provider "arc" {
  endpoint = "https://arc.example.com:8000" # or ARC_ENDPOINT
  token    = var.arc_admin_token            # or ARC_TOKEN (an admin token)
}

resource "arc_database" "metrics" {
  name = "metrics"
}

resource "arc_token" "grafana" {
  name        = "grafana"
  permissions = ["read"]
}
```

- Documentation: [docs.basekick.net](https://docs.basekick.net/arc/integrations/terraform/) and the provider's page on the Terraform and OpenTofu registries.
- Resource reference: [`docs/`](docs/).

## Supported deployments

| Arc | Notes |
|---|---|
| Standalone, 26.09.4 or later | Every resource. Enterprise resources need the matching license feature. |
| Cluster, shared object storage | Point `endpoint` at **one node**. Destroying a database goes through the Raft leader writer. |
| Cluster, local storage | Point `endpoint` at the **primary writer**. |
| Cluster, 26.09.x | Tokens, RBAC and databases only. Policies are per node on these releases, so the provider refuses them. |

The provider always talks to one node. Cluster nodes apply each other's changes with a short lag, so a load balancer that spreads requests across nodes can make a resource you just created look missing. The provider checks this and stops if requests reach a different node.

## Development

```bash
make build      # compile
make lint       # golangci-lint
make test       # unit tests
make generate   # docs/ from the schema and examples/
```

### Acceptance tests

Acceptance tests run against a live Arc started with `delete.enabled = true`:

```bash
docker run -d -p 8000:8000 -e ARC_AUTH_BOOTSTRAP_TOKEN=dev-admin-token \
  -e ARC_DELETE_ENABLED=true -e ARC_TELEMETRY_ENABLED=false ghcr.io/basekick-labs/arc:26.09.4

ARC_ENDPOINT=http://127.0.0.1:8000 ARC_TOKEN=dev-admin-token make testacc
```

`ARC_ACC_ENTERPRISE=1` adds RBAC and governance. That needs an Enterprise license with `rbac` and `query_governance`, and `governance.enabled = true`. `ARC_ACC_TIERING=1` adds tiering policies, which needs `tiered_storage.enabled = true` and a cold tier.

To run the suite with OpenTofu, set `TF_ACC_TERRAFORM_PATH=$(which tofu)` and `TF_ACC_PROVIDER_HOST=registry.opentofu.org`.

## License

[MPL-2.0](LICENSE)

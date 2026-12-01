terraform {
  required_providers {
    arc = {
      source  = "basekick-labs/arc"
      version = "~> 0.1"
    }
  }
}

# One node's own address. On a cluster, never a load balancer that spreads
# requests across nodes; on a local-storage cluster, the primary writer.
provider "arc" {
  endpoint = "https://arc-0.example.com:8000" # or ARC_ENDPOINT
  token    = var.arc_admin_token              # or ARC_TOKEN
}

variable "arc_admin_token" {
  type      = string
  sensitive = true
}

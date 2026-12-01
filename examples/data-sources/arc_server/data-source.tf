data "arc_server" "this" {}

output "arc_mode" {
  value = data.arc_server.this.mode
}

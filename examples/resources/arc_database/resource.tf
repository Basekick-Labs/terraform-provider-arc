resource "arc_database" "metrics" {
  name = "metrics"

  # Destroying the database deletes all of its data; the provider refuses
  # unless this is true.
  force_destroy = false
}

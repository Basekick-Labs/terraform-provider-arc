resource "arc_continuous_query" "cpu_hourly" {
  name                    = "cpu-hourly"
  database                = arc_database.metrics.name
  source_measurement      = "cpu"
  destination_measurement = "cpu_1h"
  interval                = "1h"
  query                   = <<-SQL
    SELECT time_bucket(INTERVAL '1 hour', time) AS time, host, avg(usage_user) AS usage_user
    FROM metrics.cpu
    WHERE time >= {start_time} AND time < {end_time}
    GROUP BY 1, 2
  SQL
  tag_columns             = ["host"]
  is_active               = true
}

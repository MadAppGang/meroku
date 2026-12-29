output "endpoint" {
  value = var.aurora ? aws_rds_cluster.aurora[0].endpoint : aws_db_instance.database[0].address
}

output "reader_endpoint" {
  value = var.aurora ? aws_rds_cluster.aurora[0].reader_endpoint : null
}

output "port" {
  value = var.aurora ? aws_rds_cluster.aurora[0].port : aws_db_instance.database[0].port
}

output "user" {
  value = local.db_username
}

output "password" {
  value     = aws_ssm_parameter.postgres_password.value
  sensitive = true
}

output "backend_password_token" {
  description = "\"<parameter name>@<version>\" of the password under the backend's SSM path. The version is unknown at plan while the parameter is created or its value changes, so modules/workloads can make its read of that path wait for the write."
  value       = "${aws_ssm_parameter.postgres_password_backend.name}@${aws_ssm_parameter.postgres_password_backend.version}"
}

output "db_name" {
  value = local.db_name
}

output "is_aurora" {
  value = var.aurora
}
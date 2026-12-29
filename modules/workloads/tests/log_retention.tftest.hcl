mock_provider "aws" {
  mock_data "aws_iam_policy_document" {
    defaults = {
      json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}"
    }
  }

  mock_data "aws_vpc" {
    defaults = {
      cidr_block = "10.0.0.0/16"
    }
  }

  mock_data "aws_region" {
    defaults = {
      region = "us-east-1"
    }
  }

  mock_data "aws_caller_identity" {
    defaults = {
      account_id = "000000000000"
    }
  }

  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::000000000000:role/mock"
    }
  }
  mock_resource "aws_iam_policy" {
    defaults = {
      arn = "arn:aws:iam::000000000000:policy/mock"
    }
  }
  mock_resource "aws_cloudwatch_log_group" {
    defaults = {
      arn = "arn:aws:logs:us-east-1:000000000000:log-group:mock"
    }
  }
  mock_resource "aws_service_discovery_service" {
    defaults = {
      arn = "arn:aws:servicediscovery:us-east-1:000000000000:service/srv-mock"
    }
  }
  mock_resource "aws_lambda_function" {
    defaults = {
      arn = "arn:aws:lambda:us-east-1:000000000000:function:mock"
    }
  }
  mock_resource "aws_cloudwatch_event_rule" {
    defaults = {
      arn = "arn:aws:events:us-east-1:000000000000:rule/mock"
    }
  }
}

mock_provider "null" {}
mock_provider "random" {}

variables {
  # With autoscaling off, terraform_data.backend_desired_count runs the AWS CLI
  # in a local-exec. With it on, that resource has no instance.
  backend_autoscaling_enabled = true

  project          = "acme"
  env              = "dev"
  vpc_id           = "vpc-00000000000000000"
  subnet_ids       = ["subnet-00000000000000001", "subnet-00000000000000002"]
  private_dns_name = "acme.internal"
  api_domain       = "api.example.com"
  github_subjects  = ["repo:acme/acme:ref:refs/heads/main"]

  pgadmin_enabled = true
  xray_enabled    = true

  services = [
    { name = "orders" },
    { name = "billing" },
  ]
}

# REQ-6
run "no_settings_keep_existing_periods" {
  command = plan

  assert {
    condition     = aws_cloudwatch_log_group.backend.retention_in_days == 7
    error_message = "Expected backend to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["orders"].retention_in_days == 7
    error_message = "Expected services['orders'] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["billing"].retention_in_days == 7
    error_message = "Expected services['billing'] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.lambda_deploy[0].retention_in_days == 7
    error_message = "Expected lambda_deploy to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.adot_collector[0].retention_in_days == 7
    error_message = "Expected adot_collector[0] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.pgadmin[0].retention_in_days == 1
    error_message = "Expected pgadmin[0] to keep logs for 1 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.api_gateway_logs[0].retention_in_days == 30
    error_message = "Expected api_gateway_logs[0] to keep logs for 30 days."
  }
}

# REQ-7
run "all_groups_inherit_90_days" {
  command = plan

  variables {
    log_retention_days = 90
  }

  assert {
    condition     = aws_cloudwatch_log_group.backend.retention_in_days == 90
    error_message = "Expected backend to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["orders"].retention_in_days == 90
    error_message = "Expected services['orders'] to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["billing"].retention_in_days == 90
    error_message = "Expected services['billing'] to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.lambda_deploy[0].retention_in_days == 90
    error_message = "Expected lambda_deploy to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.adot_collector[0].retention_in_days == 90
    error_message = "Expected adot_collector[0] to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.pgadmin[0].retention_in_days == 90
    error_message = "Expected pgadmin[0] to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.api_gateway_logs[0].retention_in_days == 90
    error_message = "Expected api_gateway_logs[0] to keep logs for 90 days."
  }
}

# REQ-7
run "all_groups_inherit_7_days" {
  command = plan

  variables {
    log_retention_days = 7
  }

  assert {
    condition     = aws_cloudwatch_log_group.backend.retention_in_days == 7
    error_message = "Expected backend to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["orders"].retention_in_days == 7
    error_message = "Expected services['orders'] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["billing"].retention_in_days == 7
    error_message = "Expected services['billing'] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.lambda_deploy[0].retention_in_days == 7
    error_message = "Expected lambda_deploy to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.adot_collector[0].retention_in_days == 7
    error_message = "Expected adot_collector[0] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.pgadmin[0].retention_in_days == 7
    error_message = "Expected pgadmin[0] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.api_gateway_logs[0].retention_in_days == 7
    error_message = "Expected api_gateway_logs[0] to keep logs for 7 days."
  }
}

# REQ-8
run "overrides_without_environment" {
  command = plan

  variables {
    backend_log_retention_days = 30
    services                   = [{ name = "orders", log_retention_days = 14 }, { name = "billing" }]
  }

  assert {
    condition     = aws_cloudwatch_log_group.backend.retention_in_days == 30
    error_message = "Expected backend to keep logs for 30 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["orders"].retention_in_days == 14
    error_message = "Expected services['orders'] to keep logs for 14 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["billing"].retention_in_days == 7
    error_message = "Expected services['billing'] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.lambda_deploy[0].retention_in_days == 7
    error_message = "Expected lambda_deploy to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.adot_collector[0].retention_in_days == 7
    error_message = "Expected adot_collector[0] to keep logs for 7 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.pgadmin[0].retention_in_days == 1
    error_message = "Expected pgadmin[0] to keep logs for 1 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.api_gateway_logs[0].retention_in_days == 30
    error_message = "Expected api_gateway_logs[0] to keep logs for 30 days."
  }
}

# REQ-8
run "overrides_with_environment" {
  command = plan

  variables {
    log_retention_days         = 90
    backend_log_retention_days = 30
    services                   = [{ name = "orders", log_retention_days = 14 }, { name = "billing" }]
  }

  assert {
    condition     = aws_cloudwatch_log_group.backend.retention_in_days == 30
    error_message = "Expected backend to keep logs for 30 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["orders"].retention_in_days == 14
    error_message = "Expected services['orders'] to keep logs for 14 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.services["billing"].retention_in_days == 90
    error_message = "Expected services['billing'] to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.lambda_deploy[0].retention_in_days == 90
    error_message = "Expected lambda_deploy to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.adot_collector[0].retention_in_days == 90
    error_message = "Expected adot_collector[0] to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.pgadmin[0].retention_in_days == 90
    error_message = "Expected pgadmin[0] to keep logs for 90 days."
  }

  assert {
    condition     = aws_cloudwatch_log_group.api_gateway_logs[0].retention_in_days == 90
    error_message = "Expected api_gateway_logs[0] to keep logs for 90 days."
  }
}

# REQ-9
run "refuses_unsupported_log_retention_days" {
  command = plan

  variables {
    log_retention_days = 2
  }

  expect_failures = [var.log_retention_days]
}

# REQ-9
run "refuses_unsupported_backend_log_retention_days" {
  command = plan

  variables {
    backend_log_retention_days = 2
  }

  expect_failures = [var.backend_log_retention_days]
}

# REQ-9
run "refuses_unsupported_services" {
  command = plan

  variables {
    services = [{ name = "orders", log_retention_days = 2 }]
  }

  expect_failures = [var.services]
}

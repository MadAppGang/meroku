mock_provider "aws" {
  mock_data "aws_iam_policy_document" {
    defaults = {
      json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}"
    }
  }

  mock_data "aws_organizations_organization" {
    defaults = {
      id = "o-000000000000"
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
      arn = "arn:aws:logs:us-east-1:000000000000:log-group:acme_task_cleanup_dev"
    }
  }

  mock_resource "aws_ecs_task_definition" {
    defaults = {
      arn                  = "arn:aws:ecs:us-east-1:000000000000:task-definition/mock:1"
      arn_without_revision = "arn:aws:ecs:us-east-1:000000000000:task-definition/mock"
    }
  }
}

variables {
  project    = "acme"
  env        = "dev"
  task       = "cleanup"
  vpc_id     = "vpc-00000000000000000"
  subnet_ids = ["subnet-00000000000000001", "subnet-00000000000000002"]
  cluster    = "arn:aws:ecs:us-east-1:000000000000:cluster/acme_cluster_dev"

  docker_image = "public.ecr.aws/nginx/nginx:stable"

  api_domain       = "api.example.com"
  private_dns_name = "acme_dev.private"
}

# REQ-6
run "default_is_seven_days" {
  command = plan

  assert {
    condition     = aws_cloudwatch_log_group.task.retention_in_days == 7
    error_message = "Expected task to keep logs for 7 days."
  }
}

# REQ-7
run "inherits_environment_days" {
  command = plan

  variables {
    log_retention_days = 90
  }

  assert {
    condition     = aws_cloudwatch_log_group.task.retention_in_days == 90
    error_message = "Expected task to keep logs for 90 days."
  }
}

# REQ-8
run "override_without_environment" {
  command = plan

  variables {
    task_log_retention_days = 30
  }

  assert {
    condition     = aws_cloudwatch_log_group.task.retention_in_days == 30
    error_message = "Expected task to keep logs for 30 days."
  }
}

# REQ-8
run "override_wins_over_environment" {
  command = plan

  variables {
    log_retention_days      = 90
    task_log_retention_days = 30
  }

  assert {
    condition     = aws_cloudwatch_log_group.task.retention_in_days == 30
    error_message = "Expected task to keep logs for 30 days."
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
run "refuses_unsupported_task_log_retention_days" {
  command = plan

  variables {
    task_log_retention_days = 2
  }

  expect_failures = [var.task_log_retention_days]
}

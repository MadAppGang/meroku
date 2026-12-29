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
}

mock_provider "null" {}
mock_provider "random" {}

variables {
  # Keep the backend's desired-count helper from invoking the AWS CLI.
  backend_autoscaling_enabled = true

  project          = "acme"
  env              = "dev"
  vpc_id           = "vpc-00000000000000000"
  subnet_ids       = ["subnet-00000000000000001", "subnet-00000000000000002"]
  private_dns_name = "acme.internal"
  api_domain       = "api.example.com"
  github_subjects  = ["repo:acme/acme:ref:refs/heads/main"]

  enable_custom_domain       = true
  create_api_domain_record   = true
  api_certificate_arn        = "arn:aws:acm:us-east-1:000000000000:certificate/00000000-0000-0000-0000-000000000000"
  domain_zone_id             = "Z00000000000000000000"
  subdomains_certificate_arn = "arn:aws:acm:us-east-1:000000000000:certificate/00000000-0000-0000-0000-000000000000"

  backend_auto_deploy  = true
  scheduled_task_names = ["cleanup"]
  env_files_s3         = [{ bucket = "example-config", key = "dev/api.env" }]
  services = [
    { name = "web", network_access = "public", docker_image = "public.ecr.aws/nginx/nginx:stable", auto_deploy = true },
  ]
}

run "defaults_keep_gateway_and_deploy_function" {
  command = plan

  assert {
    condition = alltrue([
      length(aws_apigatewayv2_api.api_gateway) == 1,
      length(aws_apigatewayv2_stage.backend) == 1,
      length(aws_cloudwatch_log_group.api_gateway_logs) == 1,
      length(aws_apigatewayv2_vpc_link.backend) == 1,
      length(aws_apigatewayv2_integration.backend) == 1,
      length(aws_apigatewayv2_route.backend) == 1,
      length(aws_apigatewayv2_domain_name.backend) == 1,
      length(aws_apigatewayv2_api_mapping.backend) == 1,
      length(aws_route53_record.backend) == 1,
      length(aws_apigatewayv2_vpc_link.services) == 1,
      length(aws_apigatewayv2_integration.services) == 1,
      length(aws_apigatewayv2_route.services) == 1,
    ])
    error_message = "With both public switches at their defaults or false, the Gateway resources, including the service route and domain record, must exist."
  }

  assert {
    condition = alltrue([
      length(null_resource.build_ci_lambda) == 1,
      length(aws_iam_role.lambda_deploy_iam) == 1,
      length(aws_iam_role_policy_attachment.lambda_basic_esecution) == 1,
      length(aws_cloudwatch_log_group.lambda_deploy) == 1,
      length(aws_lambda_function.lambda_deploy) == 1,
      length(aws_iam_policy.lambda_ecs) == 1,
      length(aws_iam_role_policy_attachment.lambda_ecs) == 1,
      length(aws_iam_policy.lambda_kms) == 1,
      length(aws_iam_role_policy_attachment.lambda_kms) == 1,
      length(aws_cloudwatch_event_rule.ci_ecs_state) == 1,
      length(aws_cloudwatch_event_target.ci_ecs_state) == 1,
      length(aws_lambda_permission.ci_ecs_state) == 1,
      length(aws_cloudwatch_event_rule.ci_ssm_change) == 1,
      length(aws_cloudwatch_event_target.ci_ssm_change) == 1,
      length(aws_lambda_permission.ci_ssm_change) == 1,
      length(aws_cloudwatch_event_rule.ci_manual_deploy) == 1,
      length(aws_cloudwatch_event_target.ci_manual_deploy) == 1,
      length(aws_lambda_permission.ci_manual_deploy) == 1,
      length(aws_cloudwatch_event_rule.ci_manual_deploy_global) == 1,
      length(aws_cloudwatch_event_target.ci_manual_deploy_global) == 1,
      length(aws_lambda_permission.ci_manual_deploy_global) == 1,
      length(aws_lambda_invocation.backend_revision) == 1,
      length(aws_cloudwatch_event_rule.s3_env_file_change_rule) == 1,
      length(aws_cloudwatch_event_target.lambda_target) == 1,
      length(aws_lambda_permission.allow_eventbridge) == 1,
      length(aws_lambda_invocation.services_revision) == 1,
      length(aws_cloudwatch_event_rule.ci_ecr_push) == 1,
      length(aws_cloudwatch_event_target.ci_ecr_push) == 1,
      length(aws_lambda_permission.ci_ecr_push) == 1,
    ])
    error_message = "With both switches unset or false, the deploy build, function, IAM, logs, configured event wiring and revision invocations must exist."
  }
}

run "explicit_false_keeps_gateway_and_deploy_function" {
  command = plan

  variables {
    remove_api_gateway     = false
    remove_deploy_function = false
  }

  assert {
    condition = alltrue([
      length(aws_apigatewayv2_api.api_gateway) == 1,
      length(aws_apigatewayv2_stage.backend) == 1,
      length(aws_cloudwatch_log_group.api_gateway_logs) == 1,
      length(aws_apigatewayv2_vpc_link.backend) == 1,
      length(aws_apigatewayv2_integration.backend) == 1,
      length(aws_apigatewayv2_route.backend) == 1,
      length(aws_apigatewayv2_domain_name.backend) == 1,
      length(aws_apigatewayv2_api_mapping.backend) == 1,
      length(aws_route53_record.backend) == 1,
      length(aws_apigatewayv2_vpc_link.services) == 1,
      length(aws_apigatewayv2_integration.services) == 1,
      length(aws_apigatewayv2_route.services) == 1,
    ])
    error_message = "With both public switches at their defaults or false, the Gateway resources, including the service route and domain record, must exist."
  }

  assert {
    condition = alltrue([
      length(null_resource.build_ci_lambda) == 1,
      length(aws_iam_role.lambda_deploy_iam) == 1,
      length(aws_iam_role_policy_attachment.lambda_basic_esecution) == 1,
      length(aws_cloudwatch_log_group.lambda_deploy) == 1,
      length(aws_lambda_function.lambda_deploy) == 1,
      length(aws_iam_policy.lambda_ecs) == 1,
      length(aws_iam_role_policy_attachment.lambda_ecs) == 1,
      length(aws_iam_policy.lambda_kms) == 1,
      length(aws_iam_role_policy_attachment.lambda_kms) == 1,
      length(aws_cloudwatch_event_rule.ci_ecs_state) == 1,
      length(aws_cloudwatch_event_target.ci_ecs_state) == 1,
      length(aws_lambda_permission.ci_ecs_state) == 1,
      length(aws_cloudwatch_event_rule.ci_ssm_change) == 1,
      length(aws_cloudwatch_event_target.ci_ssm_change) == 1,
      length(aws_lambda_permission.ci_ssm_change) == 1,
      length(aws_cloudwatch_event_rule.ci_manual_deploy) == 1,
      length(aws_cloudwatch_event_target.ci_manual_deploy) == 1,
      length(aws_lambda_permission.ci_manual_deploy) == 1,
      length(aws_cloudwatch_event_rule.ci_manual_deploy_global) == 1,
      length(aws_cloudwatch_event_target.ci_manual_deploy_global) == 1,
      length(aws_lambda_permission.ci_manual_deploy_global) == 1,
      length(aws_lambda_invocation.backend_revision) == 1,
      length(aws_cloudwatch_event_rule.s3_env_file_change_rule) == 1,
      length(aws_cloudwatch_event_target.lambda_target) == 1,
      length(aws_lambda_permission.allow_eventbridge) == 1,
      length(aws_lambda_invocation.services_revision) == 1,
      length(aws_cloudwatch_event_rule.ci_ecr_push) == 1,
      length(aws_cloudwatch_event_target.ci_ecr_push) == 1,
      length(aws_lambda_permission.ci_ecr_push) == 1,
    ])
    error_message = "With both switches unset or false, the deploy build, function, IAM, logs, configured event wiring and revision invocations must exist."
  }
}

run "removing_deploy_function_keeps_gateway" {
  command = plan

  variables {
    remove_deploy_function = true
  }

  assert {
    condition = alltrue([
      length(aws_apigatewayv2_api.api_gateway) == 1,
      length(aws_apigatewayv2_stage.backend) == 1,
      length(aws_cloudwatch_log_group.api_gateway_logs) == 1,
      length(aws_apigatewayv2_vpc_link.backend) == 1,
      length(aws_apigatewayv2_integration.backend) == 1,
      length(aws_apigatewayv2_route.backend) == 1,
      length(aws_apigatewayv2_domain_name.backend) == 1,
      length(aws_apigatewayv2_api_mapping.backend) == 1,
      length(aws_route53_record.backend) == 1,
      length(aws_apigatewayv2_vpc_link.services) == 1,
      length(aws_apigatewayv2_integration.services) == 1,
      length(aws_apigatewayv2_route.services) == 1,
    ])
    error_message = "With both public switches at their defaults or false, the Gateway resources, including the service route and domain record, must exist."
  }

  assert {
    condition = alltrue([
      length(null_resource.build_ci_lambda) == 0,
      length(aws_iam_role.lambda_deploy_iam) == 0,
      length(aws_iam_role_policy_attachment.lambda_basic_esecution) == 0,
      length(aws_cloudwatch_log_group.lambda_deploy) == 0,
      length(aws_lambda_function.lambda_deploy) == 0,
      length(aws_iam_policy.lambda_ecs) == 0,
      length(aws_iam_role_policy_attachment.lambda_ecs) == 0,
      length(aws_iam_policy.lambda_kms) == 0,
      length(aws_iam_role_policy_attachment.lambda_kms) == 0,
      length(aws_cloudwatch_event_rule.ci_ecs_state) == 0,
      length(aws_cloudwatch_event_target.ci_ecs_state) == 0,
      length(aws_lambda_permission.ci_ecs_state) == 0,
      length(aws_cloudwatch_event_rule.ci_ssm_change) == 0,
      length(aws_cloudwatch_event_target.ci_ssm_change) == 0,
      length(aws_lambda_permission.ci_ssm_change) == 0,
      length(aws_cloudwatch_event_rule.ci_manual_deploy) == 0,
      length(aws_cloudwatch_event_target.ci_manual_deploy) == 0,
      length(aws_lambda_permission.ci_manual_deploy) == 0,
      length(aws_cloudwatch_event_rule.ci_manual_deploy_global) == 0,
      length(aws_cloudwatch_event_target.ci_manual_deploy_global) == 0,
      length(aws_lambda_permission.ci_manual_deploy_global) == 0,
      length(aws_lambda_invocation.backend_revision) == 0,
      length(aws_cloudwatch_event_rule.s3_env_file_change_rule) == 0,
      length(aws_cloudwatch_event_target.lambda_target) == 0,
      length(aws_lambda_permission.allow_eventbridge) == 0,
      length(aws_lambda_invocation.services_revision) == 0,
      length(aws_cloudwatch_event_rule.ci_ecr_push) == 0,
      length(aws_cloudwatch_event_target.ci_ecr_push) == 0,
      length(aws_lambda_permission.ci_ecr_push) == 0,
    ])
    error_message = "No deploy build, function, IAM, log, event wiring or revision invocation may remain after removing the deploy function."
  }
}

# Applying with the function removed never runs its local build.
run "removing_both_keeps_backend_discovery_and_security" {
  command = apply

  variables {
    remove_api_gateway     = true
    remove_deploy_function = true
  }

  assert {
    condition = alltrue([
      length(aws_apigatewayv2_api.api_gateway) == 0,
      length(aws_apigatewayv2_stage.backend) == 0,
      length(aws_cloudwatch_log_group.api_gateway_logs) == 0,
      length(aws_apigatewayv2_vpc_link.backend) == 0,
      length(aws_apigatewayv2_integration.backend) == 0,
      length(aws_apigatewayv2_route.backend) == 0,
      length(aws_apigatewayv2_domain_name.backend) == 0,
      length(aws_apigatewayv2_api_mapping.backend) == 0,
      length(aws_route53_record.backend) == 0,
      length(aws_apigatewayv2_vpc_link.services) == 0,
      length(aws_apigatewayv2_integration.services) == 0,
      length(aws_apigatewayv2_route.services) == 0,
    ])
    error_message = "With no ALB and the gateway removed, all Gateway resources and the API domain record must be absent."
  }

  assert {
    condition = alltrue([
      length(null_resource.build_ci_lambda) == 0,
      length(aws_iam_role.lambda_deploy_iam) == 0,
      length(aws_iam_role_policy_attachment.lambda_basic_esecution) == 0,
      length(aws_cloudwatch_log_group.lambda_deploy) == 0,
      length(aws_lambda_function.lambda_deploy) == 0,
      length(aws_iam_policy.lambda_ecs) == 0,
      length(aws_iam_role_policy_attachment.lambda_ecs) == 0,
      length(aws_iam_policy.lambda_kms) == 0,
      length(aws_iam_role_policy_attachment.lambda_kms) == 0,
      length(aws_cloudwatch_event_rule.ci_ecs_state) == 0,
      length(aws_cloudwatch_event_target.ci_ecs_state) == 0,
      length(aws_lambda_permission.ci_ecs_state) == 0,
      length(aws_cloudwatch_event_rule.ci_ssm_change) == 0,
      length(aws_cloudwatch_event_target.ci_ssm_change) == 0,
      length(aws_lambda_permission.ci_ssm_change) == 0,
      length(aws_cloudwatch_event_rule.ci_manual_deploy) == 0,
      length(aws_cloudwatch_event_target.ci_manual_deploy) == 0,
      length(aws_lambda_permission.ci_manual_deploy) == 0,
      length(aws_cloudwatch_event_rule.ci_manual_deploy_global) == 0,
      length(aws_cloudwatch_event_target.ci_manual_deploy_global) == 0,
      length(aws_lambda_permission.ci_manual_deploy_global) == 0,
      length(aws_lambda_invocation.backend_revision) == 0,
      length(aws_cloudwatch_event_rule.s3_env_file_change_rule) == 0,
      length(aws_cloudwatch_event_target.lambda_target) == 0,
      length(aws_lambda_permission.allow_eventbridge) == 0,
      length(aws_lambda_invocation.services_revision) == 0,
      length(aws_cloudwatch_event_rule.ci_ecr_push) == 0,
      length(aws_cloudwatch_event_target.ci_ecr_push) == 0,
      length(aws_lambda_permission.ci_ecr_push) == 0,
    ])
    error_message = "No deploy build, function, IAM, log, event wiring or revision invocation may remain after removing the deploy function."
  }

  assert {
    condition     = output.api_gateway_id == "" && output.api_gateway_endpoint == ""
    error_message = "Removing the gateway must leave both gateway outputs as empty strings."
  }

  assert {
    condition = alltrue([
      length(aws_service_discovery_service.backend) == 1,
      output.backend_cloud_map_arn != "",
      output.backend_cloud_map_arn == aws_service_discovery_service.backend[0].arn,
      one(aws_ecs_service.backend.service_registries).registry_arn == output.backend_cloud_map_arn,
      output.backend_workload.security_group_id != "",
      output.backend_workload.security_group_id == aws_security_group.backend.id,
    ])
    error_message = "The backend must retain its Cloud Map registration and security group, and expose both through its outputs."
  }
}

# ssm_dependencies: when the backend's SSM path is read.
#
# A parameter that is written in this apply must be there before the read, so
# an unknown token moves the read to apply. A known one leaves it at plan, and
# an environment without a new parameter plans no change.
#
# A test cannot ask whether a value is unknown. It plans with a parameter in the
# path that collides with a variable meroku sets, PORT. The precondition of the
# task definition refuses that as soon as the read has happened, so a plan that
# passes has not read the path yet. Each plan follows an apply, because the
# read of a new environment also waits for its own /env parameter.
#
# A run's variables cannot carry an unknown value, so the helper module in
# tests/ssm_token_at_plan makes one and calls this module as env/main.hbs does.
#
# override_resource does not stop a provisioner in a run that applies. So
# autoscaling is on here, which leaves out the provisioner that calls the AWS
# CLI (backend_autoscaling.tf); the local build of the CI Lambda runs.
#
# All runs use mocks; no AWS is reached. Account 000000000000 is synthetic;
# this repository is public.
#
# Run: terraform test -filter=tests/ssm_dependencies.tftest.hcl  (from modules/workloads)

mock_provider "aws" {
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}" }
  }
  mock_data "aws_caller_identity" {
    defaults = { account_id = "000000000000" }
  }
  mock_data "aws_region" {
    defaults = { region = "us-east-1", name = "us-east-1" }
  }
  mock_data "aws_organizations_organization" {
    defaults = { id = "o-000000000000" }
  }
  mock_data "aws_ssm_parameters_by_path" {
    defaults = { names = [] }
  }
  mock_data "aws_vpc" {
    defaults = { cidr_block = "10.0.0.0/16" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::000000000000:role/mock" }
  }
  mock_resource "aws_iam_policy" {
    defaults = { arn = "arn:aws:iam::000000000000:policy/mock" }
  }
  mock_resource "aws_ecs_task_definition" {
    defaults = {
      arn                  = "arn:aws:ecs:us-east-1:000000000000:task-definition/mock:1"
      arn_without_revision = "arn:aws:ecs:us-east-1:000000000000:task-definition/mock"
    }
  }
  mock_resource "aws_cloudwatch_log_group" {
    defaults = { arn = "arn:aws:logs:us-east-1:000000000000:log-group:mock" }
  }
  mock_resource "aws_service_discovery_service" {
    defaults = { arn = "arn:aws:servicediscovery:us-east-1:000000000000:service/srv-mock" }
  }
  mock_resource "aws_lambda_function" {
    defaults = { arn = "arn:aws:lambda:us-east-1:000000000000:function:mock" }
  }
  mock_resource "aws_cloudwatch_event_rule" {
    defaults = { arn = "arn:aws:events:us-east-1:000000000000:rule/mock" }
  }
}

mock_provider "null" {}
mock_provider "random" {}

variables {
  project          = "acme"
  env              = "dev"
  vpc_id           = "vpc-00000000000000000"
  subnet_ids       = ["subnet-00000000000000001", "subnet-00000000000000002"]
  private_dns_name = "acme.internal"
  api_domain       = "api.example.com"
  github_subjects  = ["repo:acme/acme:ref:refs/heads/main"]
  ssm_dependencies = { backend = "/dev/acme/backend/pg_database_password@1" }

  backend_autoscaling_enabled = true
}

run "an_environment_with_a_known_token" {
  command = apply

  override_resource {
    target = null_resource.build_ci_lambda
  }
}

run "a_known_token_reads_at_plan" {
  command = plan

  override_resource {
    target = null_resource.build_ci_lambda
  }
  override_data {
    target = data.aws_ssm_parameters_by_path.backend
    values = { names = ["/dev/acme/backend/port"] }
  }

  expect_failures = [aws_ecs_task_definition.backend]
}

run "an_environment_with_a_parameter" {
  command = apply

  module {
    source = "./tests/ssm_token_at_plan"
  }
  providers = {
    aws    = aws
    null   = null
    random = random
  }
  variables {
    password = "fake-password-one"
  }

  override_resource {
    target = module.workloads.null_resource.build_ci_lambda
  }
}

run "an_unknown_token_reads_at_apply" {
  command = plan

  module {
    source = "./tests/ssm_token_at_plan"
  }
  providers = {
    aws    = aws
    null   = null
    random = random
  }
  variables {
    password = "fake-password-two"
  }

  override_resource {
    target = module.workloads.null_resource.build_ci_lambda
  }
  override_data {
    target = module.workloads.data.aws_ssm_parameters_by_path.backend
    values = { names = ["/dev/acme/backend/port"] }
  }
}

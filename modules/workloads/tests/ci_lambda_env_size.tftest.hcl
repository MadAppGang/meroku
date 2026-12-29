# aws_lambda_function.lambda_deploy (lambda.tf) — the size of the CI Lambda's
# environment.
#
# Lambda refuses a function whose environment variables add up to more than
# 4 KB, measured as the sum of the byte lengths of every key and every value.
# The refusal comes from the CreateFunction / UpdateFunctionConfiguration call
# at APPLY time, as InvalidParameterValueException "... exceeded the 4KB limit",
# so a `terraform plan` that looks clean says nothing about it: the project
# finds out by failing to deploy.
#
# The environment must therefore not grow with the number of deploy targets. A
# per-target value in it — a JSON map keyed by every service, every repository,
# every SSM prefix — adds bytes for each service and crosses the limit
# somewhere past a dozen services. This run plans the module with 40 services
# and 5 scheduled tasks and asserts the environment stays under 2048 bytes:
# half the limit, so the margin is real and a few added constant variables
# cannot push a large project over.
#
# The sum is taken over the planned variables map, which with the mocks below is
# known at plan: service names, task families and identifiers are all derived
# from input variables, not from values the provider computes.
#
# The mock_provider blocks are the ones revision_notification.tftest.hcl uses,
# for the reasons given there.
#
# Run: terraform test -filter=tests/ci_lambda_env_size.tftest.hcl
#      (from modules/workloads)

mock_provider "aws" {
  # A generated mock string is not a policy document, and the provider rejects
  # it: seven resources fail with `"policy" contains an invalid JSON policy: not
  # a JSON object` before any assertion runs. The content is irrelevant to
  # everything asserted here — it only has to parse — so every
  # aws_iam_policy_document in the module gets the same empty-but-valid one.
  mock_data "aws_iam_policy_document" {
    defaults = {
      json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}"
    }
  }

  # Same shape, one resource: aws_security_group.backend puts
  # data.aws_vpc.selected.cidr_block straight into cidr_blocks, and the provider
  # validates it as a CIDR block.
  mock_data "aws_vpc" {
    defaults = {
      cidr_block = "10.0.0.0/16"
    }
  }

  # ARNs, for the one run below that APPLIES rather than plans. The provider
  # validates an ARN wherever one resource's is an argument of another —
  # aws_ecs_task_definition's task_role_arn and execution_role_arn,
  # aws_iam_role_policy_attachment's policy_arn, aws_ecs_service's
  # service_registries.registry_arn, aws_cloudwatch_event_target's arn,
  # aws_lambda_permission's source_arn, aws_apigatewayv2_stage's
  # access_log_settings.destination_arn.
  #
  # Keyed on the PRODUCING type, so this is six entries rather than one per
  # consuming attribute, and adding a seventh consumer of an ARN already listed
  # here costs nothing. When a NEW producer's ARN starts being consumed the apply
  # run fails with `"<attribute>" (<junk>) is an invalid ARN`, naming the
  # attribute; follow it to the resource it reads and add that type here.
  #
  # Account 000000000000 is synthetic. This repository is public and no real
  # identifier belongs in it.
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

# Every value is synthetic.
variables {
  # With autoscaling off, terraform_data.backend_desired_count runs the AWS CLI
  # in a local-exec; with it on, that resource has no instance.
  backend_autoscaling_enabled = true

  project     = "acme"
  env         = "dev"
  auto_deploy = true

  vpc_id           = "vpc-00000000000000000"
  subnet_ids       = ["subnet-00000000000000001", "subnet-00000000000000002"]
  private_dns_name = "acme.internal"
  api_domain       = "api.example.com"
  github_subjects  = ["repo:acme/acme:ref:refs/heads/main"]

  # 40 services with short, ordinary names. Real projects often use longer
  # ones, so this is the low end of what 40 services cost.
  services = [
    { name = "orders" },
    { name = "billing" },
    { name = "search" },
    { name = "payments" },
    { name = "invoices" },
    { name = "catalog" },
    { name = "inventory" },
    { name = "shipping" },
    { name = "notifications" },
    { name = "accounts" },
    { name = "reports" },
    { name = "analytics" },
    { name = "pricing" },
    { name = "checkout" },
    { name = "reviews" },
    { name = "recommend" },
    { name = "auth-gateway" },
    { name = "media" },
    { name = "uploads" },
    { name = "exports" },
    { name = "imports" },
    { name = "webhooks" },
    { name = "scheduler" },
    { name = "ledger" },
    { name = "refunds" },
    { name = "coupons" },
    { name = "loyalty" },
    { name = "messaging" },
    { name = "profiles" },
    { name = "sessions" },
    { name = "audit-log" },
    { name = "geo" },
    { name = "tax" },
    { name = "fraud" },
    { name = "partners" },
    { name = "admin-api" },
    { name = "public-api" },
    { name = "workers" },
    { name = "sync" },
    { name = "ingest" },
  ]

  scheduled_task_names = [
    "nightly-cleanup",
    "daily-report",
    "hourly-sync",
    "weekly-digest",
    "token-rotate",
  ]
}

run "ci_lambda_environment_stays_far_below_the_4kb_limit" {
  command = plan

  assert {
    condition = sum([
      for k, v in aws_lambda_function.lambda_deploy[0].environment[0].variables :
      length(k) + length(v)
    ]) < 2048
    error_message = "The CI Lambda's environment measures ${sum([for k, v in aws_lambda_function.lambda_deploy[0].environment[0].variables : length(k) + length(v)])} bytes with 40 services and 5 scheduled tasks; it must stay under 2048 (Lambda refuses more than 4096 at apply). Per-target data does not belong in environment variables."
  }
}

# The maps that left the environment still have to reach the Lambda. They
# travel as the `targets` trigger of null_resource.build_ci_lambda, which the
# build writes to targets.json in the zip, and the function's source_code_hash
# covers that trigger, so a changed map re-uploads the code.
run "the_maps_travel_in_the_build_trigger" {
  command = plan

  assert {
    condition = sort(keys(jsondecode(null_resource.build_ci_lambda[0].triggers.targets))) == sort([
      "ECS_SERVICE_MAP", "SCHEDULED_TASK_MAP", "S3_SERVICE_MAP",
      "AUTO_DEPLOY_MAP", "ECR_REPO_MAP", "SSM_SERVICE_MAP",
    ])
    error_message = "targets.json must carry exactly the six per-target maps config.Load reads. Got: ${jsonencode(keys(jsondecode(null_resource.build_ci_lambda[0].triggers.targets)))}"
  }

  assert {
    condition     = length(jsondecode(jsondecode(null_resource.build_ci_lambda[0].triggers.targets)["ECS_SERVICE_MAP"])) == 41
    error_message = "ECS_SERVICE_MAP in targets.json must name the backend and all 40 services."
  }

  assert {
    condition     = length(jsondecode(jsondecode(null_resource.build_ci_lambda[0].triggers.targets)["SCHEDULED_TASK_MAP"])) == 5
    error_message = "SCHEDULED_TASK_MAP in targets.json must name all 5 scheduled tasks."
  }

  assert {
    condition     = aws_lambda_function.lambda_deploy[0].source_code_hash == sha1("${null_resource.build_ci_lambda[0].triggers.src}:${null_resource.build_ci_lambda[0].triggers.targets}")
    error_message = "source_code_hash must cover the targets trigger, or a changed map never reaches the deployed code."
  }
}

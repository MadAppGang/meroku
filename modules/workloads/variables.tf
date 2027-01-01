locals {
  aws_account_id = data.aws_caller_identity.current.account_id
}

variable "env" {
  type = string
}

variable "project" {
  type = string
}

variable "backend_bucket_postfix" {
  default = ""
}


variable "backend_bucket_public" {
  default = true
}

# Deprecated and unused. lambda.tf builds the CI Lambda itself at apply time
# (null_resource.build_ci_lambda -> ci_lambda/.build/${var.env}/ci_lambda.zip),
# so nothing reads this path. env/main.hbs no longer emits it.
#
# It must stay declared: passing an undeclared variable is a hard Terraform
# error, and every env/*/main.tf generated before this change still sets it.
# Remove it only once those files have been regenerated.
variable "lambda_path" {
  description = "Deprecated, unused. The CI Lambda artifact is built by lambda.tf at apply time."
  type        = string
  default     = "../../infrastructure/modules/workloads/ci_lambda/bootstrap"
}

variable "docker_image" {
  type    = string
  default = ""
}

locals {
  ecr_image    = "${var.ecr_strategy == "local" ? join("", aws_ecr_repository.backend.*.repository_url) : var.ecr_url}:latest"
  docker_image = var.docker_image != "" ? var.docker_image : local.ecr_image
}

variable "xray_enabled" {
  description = "Whether to enable X-Ray daemon container"
  type        = bool
  default     = false
}

variable "xray_indexing_percentage" {
  description = "Percentage of spans X-Ray Transaction Search indexes as trace summaries (the account and region's Default indexing rule). 1 is the share indexed free. Used only when Transaction Search is on (local.transaction_search_on in xray_transaction_search.tf)."
  type        = number
  default     = 1

  validation {
    condition     = var.xray_indexing_percentage >= 0 && var.xray_indexing_percentage <= 100
    error_message = "xray_indexing_percentage must be between 0 and 100."
  }
}

variable "xray_transaction_search" {
  description = "X-Ray Transaction Search in this account and region. null derives it: on when the backend or a service has xray_enabled or xray_spans. true turns it on; false leaves it off for an env whose only X-Ray use is xray_spans. xray_enabled turns it on whatever this says."
  type        = bool
  default     = null
  nullable    = true
}

variable "backend_xray_spans" {
  description = "Grant the backend task role the XRaySpans statement (OTLP spans to the X-Ray endpoint) without the ADOT collector. Implied by xray_enabled."
  type        = bool
  default     = false
}

variable "slack_deployment_webhook" {
  default = ""
}

variable "vpc_id" {
  type = string
}

variable "mockoon_enabled" {
  type    = bool
  default = false
}

variable "subnet_ids" {
  type = list(string)
}

# Whether ECS tasks get their own public IPv4 address.
#
# True is the public_ip egress strategy: each task pays $0.005/hr for its
# address and reaches the internet through the Internet Gateway. False means a
# NAT Gateway provides egress instead and subnet_ids are private subnets, so an
# address would be both useless and unroutable. The vpc module decides this and
# exposes it as its assign_public_ip output; callers should pass that through
# rather than setting it directly. See ai_docs/EGRESS_COST_MODEL.md.
variable "assign_public_ip" {
  description = "Give each ECS task a public IPv4 address. False when a NAT Gateway provides egress."
  type        = bool
  default     = true
}

# The sub condition on the GitHub Actions role's trust policy: the only thing
# deciding which repositories can assume it.
#
# There is DELIBERATELY no default. This used to default to
# ["repo:MadAppGang/*:*"], which matches every token issued to a workflow in
# MadAppGang's own repositories — so a direct consumer of this module who forgot
# the variable silently granted a third-party organisation iam:PassRole over
# their task roles, ECR push and ecs:UpdateService in their own AWS account.
# Required means Terraform's own "No value for required variable" instead, which
# is a question rather than a grant.
#
# Generated configurations are unaffected: env/main.hbs always emits
# github_subjects, because the array helper renders [] for both a nil and an
# empty list (renderHCLList, app/raymond.go).
variable "github_subjects" {
  description = "GitHub OIDC sub patterns allowed to assume this project's deploy role. No default: an omitted value must fail, not fall back to a wildcard."
  type        = list(string)
}

variable "github_oidc_enabled" {
  type    = bool
  default = false
}

# Grant the deploy role push access to var.docker_image when it is an ECR
# repository in this account and region. Default false so env/*/main.tf files
# generated before this variable existed still plan, unchanged.
variable "github_push_external_image" {
  type        = bool
  default     = false
  description = "Grant the GitHub Actions role the scoped ECR actions on the docker_image repository (same account and region only)."
}

# AWS allows exactly one OIDC provider per issuer URL per account, so a second
# meroku project sharing an account cannot create its own. Set this to false
# there: the role is still created, and it federates against the provider the
# first project already owns. Default true leaves every existing project's plan
# unchanged.
variable "github_oidc_create_provider" {
  type        = bool
  default     = true
  description = "Create the account-level GitHub OIDC provider. Set false when another project in this AWS account already manages it."
}

variable "backend_image_port" {
  default = 8080
  type    = number
}

variable "backend_env" {
  default = [
    { "name" : "BACKEND_TEST", "value" : "TEST" },
  ]
}

variable "private_dns_name" {
  type = string
}

variable "backend_container_command" {
  type    = list(string)
  default = []
}

# The backend container's ECS health check. null (the default) adds no
# healthCheck key, so the container definition and the task definition are
# unchanged. command is ["CMD-SHELL", "<shell command>"] or
# ["CMD", "<program>", "<args>"...]; the YAML also accepts a plain string, which
# meroku turns into the CMD-SHELL form before rendering
# (app/health_check_command.go). The defaults are the ones services[] use
# (local.service_health_check in services.tf).
variable "backend_health_check" {
  type = object({
    command      = list(string)
    interval     = optional(number, 30)
    timeout      = optional(number, 5)
    retries      = optional(number, 3)
    start_period = optional(number, 60)
  })
  default = null

  # try() rather than a length guard: Terraform before 1.12 evaluates both
  # sides of && and ||, so command[0] on an empty list would raise
  # "Invalid index" instead of failing this validation.
  validation {
    condition = var.backend_health_check == null ? true : (
      (try(var.backend_health_check.command[0], "") == "CMD-SHELL" && length(var.backend_health_check.command) == 2) ||
      (try(var.backend_health_check.command[0], "") == "CMD" && length(var.backend_health_check.command) >= 2)
    )
    error_message = "backend_health_check.command must be [\"CMD-SHELL\", \"<shell command>\"] or [\"CMD\", \"<program>\", \"<args>\"...]."
  }

  validation {
    condition = var.backend_health_check == null ? true : (
      floor(var.backend_health_check.interval) == var.backend_health_check.interval &&
      var.backend_health_check.interval >= 5 && var.backend_health_check.interval <= 300
    )
    error_message = "backend_health_check.interval must be a whole number of seconds from 5 to 300."
  }

  validation {
    condition = var.backend_health_check == null ? true : (
      floor(var.backend_health_check.timeout) == var.backend_health_check.timeout &&
      var.backend_health_check.timeout >= 2 && var.backend_health_check.timeout <= 120
    )
    error_message = "backend_health_check.timeout must be a whole number of seconds from 2 to 120."
  }

  validation {
    condition = var.backend_health_check == null ? true : (
      floor(var.backend_health_check.retries) == var.backend_health_check.retries &&
      var.backend_health_check.retries >= 1 && var.backend_health_check.retries <= 10
    )
    error_message = "backend_health_check.retries must be a whole number from 1 to 10."
  }

  validation {
    condition = var.backend_health_check == null ? true : (
      floor(var.backend_health_check.start_period) == var.backend_health_check.start_period &&
      var.backend_health_check.start_period >= 0 && var.backend_health_check.start_period <= 300
    )
    error_message = "backend_health_check.start_period must be a whole number of seconds from 0 to 300."
  }
}

# The backend ECS service's deployment circuit breaker. null (the default)
# renders no deployment_circuit_breaker block. To turn a breaker off once it has
# been applied, set enable = false: removing the variable does not change the
# service (see aws_ecs_service.backend in backend.tf).
variable "backend_circuit_breaker" {
  type = object({
    enable   = optional(bool, true)
    rollback = optional(bool, true)
  })
  default = null
}


variable "backend_health_endpoint" {
  default = "/health/live"
}


variable "subdomains_certificate_arn" {
  type    = string
  default = ""
}

variable "api_certificate_arn" {
  type    = string
  default = ""
}

variable "api_domain" {
  type = string
}

variable "domain" {
  default = ""
}

# Env-resolved domain from the domain module ("<env>.<zone>" or "<zone>", per
# add_env_domain_prefix). Use this — never "${var.env}.${var.domain}" — whenever a
# hostname has to sit inside the environment's Route53 zone and wildcard certificate.
variable "env_domain" {
  description = "Env-resolved domain name (module.domain.domain_name)"
  type        = string
  default     = ""
}

variable "create_api_domain_record" {
  default = true
}


variable "domain_zone_id" {
  type    = string
  default = ""
}

variable "enable_custom_domain" {
  description = "Enable API Gateway custom domain resources (from domain module)"
  type        = bool
  default     = false
}


variable "ecr_strategy" {
  description = "ECR repository strategy: 'local' to create ECR in this account, 'cross_account' to pull from another account"
  type        = string
  default     = "local"

  validation {
    condition     = contains(["local", "cross_account"], var.ecr_strategy)
    error_message = "ecr_strategy must be either 'local' or 'cross_account'"
  }
}

variable "ecr_account_id" {
  description = "AWS account ID for cross-account ECR access (required when ecr_strategy is 'cross_account')"
  type        = string
  default     = ""
}

variable "ecr_account_region" {
  description = "AWS region for cross-account ECR access (required when ecr_strategy is 'cross_account')"
  type        = string
  default     = ""
}

variable "ecr_trusted_accounts" {
  description = "List of AWS accounts allowed to pull from this environment's ECR repositories"
  type = list(object({
    account_id = string
    env        = string
    region     = string
    # Send this registry's image-push events to that account and region.
    forward_image_events = optional(bool, false)
  }))
  default = []
}

variable "ecr_image_events" {
  description = "With ecr_strategy = cross_account, accept the source registry's image-push events and deploy from them, subject to auto_deploy."
  type        = bool
  default     = false
}

variable "is_prod" {
  description = "This environment is production, so it accepts the fixed action.production deploy event."
  type        = bool
  default     = false
}

variable "auto_deploy" {
  description = "Environment-wide default for services without their own auto_deploy."
  type        = bool
  default     = false
}

variable "remove_deploy_function" {
  description = "Do not create the CI/CD Lambda, its role, log group, event rules or build. An apply then registers new task definitions but does not roll them out to services that already run."
  type        = bool
  default     = false
  nullable    = false
}

variable "ecr_url" {
  default = ""
}

variable "db_endpoint" {
  default = ""
}

variable "db_user" {
  default = ""
}

variable "db_name" {
  default = ""
}

variable "setup_FCM_SNS" {
  default = false
}

variable "backend_sns_publish_topic_arns" {
  description = "ARNs of the SNS topics passed to the backend in its environment; its task role may publish to exactly these."
  type        = list(string)
  default     = []
}

variable "sqs_queue_url" {
  default = ""
}

variable "sqs_policy_arn" {
  default = ""
}

variable "sqs_enable" {
  default = false
}

variable "ses_enabled" {
  description = "Enable SES email sending permissions for backend and services"
  type        = bool
  default     = false
}

variable "env_files_s3" {
  type = list(object({
    bucket = string
    key    = string
  }))
  description = "List of S3 environment files to load"
  default     = []
}
locals {
  # Use bucket name as-is - user specifies the full bucket name in YAML
  env_files_s3 = [
    for file in var.env_files_s3 : {
      bucket = file.bucket
      key    = file.key
    }
  ]
}

variable "ecr_lifecycle_policy" {
  type    = string
  default = <<EOF
{
    "rules": [
        {
            "rulePriority": 1,
            "description": "Delete untagged images",
            "selection": {
                "tagStatus": "untagged",
                "countType": "imageCountMoreThan",
                "countNumber": 1
            },
            "action": {
                "type": "expire"
            }
        },
        {
            "rulePriority": 2,
            "description": "Keep no more than 10 recent images",
            "selection": {
                "tagStatus": "any",
                "countType": "imageCountMoreThan",
                "countNumber": 10
            },
            "action": {
                "type": "expire"
            }
        }
    ]
}
EOF
}

variable "available_efs" {
  description = "Map of available EFS resources"
  type = map(object({
    id              = string
    access_point_id = string
    dns_name        = string
    security_group  = string
    root_directory  = string
  }))
  default = {}
}


variable "backend_efs_mounts" {
  description = "List of EFS mounts for backend service"
  type = list(object({
    efs_name    = string                # Name of EFS to mount
    mount_point = optional(string, "/") # Container mount path
    read_only   = optional(bool, false)
  }))
  default = []
}



// domain name for expose backend with ALB
variable "backend_alb_domain_name" {
  default = ""
}

variable "alb_arn" {
  default = ""
}

# Security group of the ALB (created in modules/alb). The backend's security group uses
# it to allow ingress only from the load balancer.
variable "alb_security_group_id" {
  description = "Security group ID of the ALB, used as the source for backend ingress"
  type        = string
  default     = ""
}

variable "enable_alb" {
  description = "Enable ALB"
  type        = bool
  default     = false
}

variable "alb_ssl_policy" {
  description = "TLS policy of the ALB's HTTPS listener."
  type        = string
  default     = "ELBSecurityPolicy-2016-08"
  validation {
    condition     = can(regex("^[A-Za-z0-9-]+$", var.alb_ssl_policy))
    error_message = "alb_ssl_policy must be an ELB security policy name, e.g. ELBSecurityPolicy-TLS13-1-2-2021-06."
  }
}

variable "alb_deregistration_delay" {
  description = "Seconds the ALB's target groups keep draining a deregistering target."
  type        = number
  default     = 300
  validation {
    condition     = var.alb_deregistration_delay >= 0 && var.alb_deregistration_delay <= 3600 && floor(var.alb_deregistration_delay) == var.alb_deregistration_delay
    error_message = "alb_deregistration_delay must be a whole number from 0 to 3600."
  }
}

variable "backend_health_check_grace_period" {
  description = "Seconds ECS ignores failing ALB health checks on a new backend task. 0 = not set. Applies only while enable_alb is on."
  type        = number
  default     = 0
  validation {
    condition     = var.backend_health_check_grace_period >= 0 && var.backend_health_check_grace_period <= 2147483647 && floor(var.backend_health_check_grace_period) == var.backend_health_check_grace_period
    error_message = "backend_health_check_grace_period must be a whole number of seconds, 0 or more."
  }
}

variable "remove_api_gateway" {
  description = "Do not create the API Gateway: no API, stage, access-log group, VPC Links, integrations, routes, domain name or mapping. Works with enable_alb on or off; with it off, the backend and the services have no public address from this module."
  type        = bool
  default     = false
  nullable    = false
}


variable "backend_remote_access" {
  type    = bool
  default = false
}

variable "services" {
  type = list(object({
    name              = string
    remote_access     = optional(bool, false)
    container_port    = optional(number, 3000)
    container_command = optional(list(string), [])
    host_port         = optional(number, 3000)
    cpu               = optional(number, 256)
    memory            = optional(number, 512)
    xray_enabled      = optional(bool, false)
    xray_spans        = optional(bool, false)
    docker_image      = optional(string, "")
    env_vars          = optional(map(string), { "name" : "SERVICE_TEST", "value" : "PASSED" })
    essential         = optional(bool, true)
    desired_count     = optional(number, 1)
    # May the CI Lambda redeploy this service on its own? See
    # var.backend_auto_deploy for what false does and does not do. Absent means
    # the environment's var.auto_deploy.
    auto_deploy = optional(bool)
    # Where this service runs. "fargate" keeps the literal launch_type it has
    # today, byte-identical; "ec2" places it on compute_pool via a capacity
    # provider strategy.
    #
    # These two lines are load-bearing rather than decorative: without them the
    # per-service fields travel inside {{{array services}}} (env/main.hbs) and
    # are dropped without a word by Terraform's object-type conversion — the
    # exact failure mode app/autodeploy_template_test.go was written to catch.
    runtime      = optional(string, "fargate")
    compute_pool = optional(string, "")
    # Who may open a connection to the container port (schema v30). Outbound
    # traffic and the task's public IP are the same in every mode. See
    # local.service_network_access in services.tf for what each value creates.
    #   public    — only through the project's front door: the ALB when
    #               enable_alb is on, otherwise API Gateway. The default.
    #   internal  — only from inside the VPC. No ALB, no API Gateway route.
    #   full_open — front door AND the container port open to the internet.
    #               What every service got before v30; the migration pins
    #               existing services to it so their plans do not change.
    #   none      — no inbound connections at all (workers).
    #   public_internal — what public gives plus what internal gives: the front
    #               door, and the container port from inside the VPC.
    # Same load-bearing rule as runtime above: undeclared here, the field is
    # dropped by object conversion and every service silently gets "public".
    network_access = optional(string, "public")
    # Container health check command, always in ECS list form here:
    # ["CMD-SHELL", "<shell command>"] or ["CMD", "<program>", "<args>"...].
    # The YAML also accepts a plain string; meroku turns it into the CMD-SHELL
    # form before rendering (app/health_check_command.go). Empty renders no
    # healthCheck key, so the task definition is unchanged.
    # internal/none services have no ALB health check, so this is the only way
    # ECS learns that a running task is unhealthy.
    health_check_command = optional(list(string), [])
    # CloudWatch retention in days for this service's log group. null falls
    # back to var.log_retention_days, then to 7. Same load-bearing rule as
    # runtime above: undeclared here, the field is dropped by object conversion.
    log_retention_days = optional(number)
    env_files_s3 = optional(list(object({
      bucket = string
      key    = string
    })))
    ecr_config = optional(object({
      mode                = optional(string, "create_ecr")
      repository_uri      = optional(string, "")
      source_service_name = optional(string, "")
      source_service_type = optional(string, "")
    }))
  }))
  default = []

  validation {
    condition = alltrue([
      for s in var.services : contains(["public", "internal", "full_open", "none", "public_internal"], s.network_access)
    ])
    error_message = "services[].network_access must be one of: public, internal, full_open, none, public_internal."
  }

  # The conditional form, not ||: both operands of || are evaluated, and
  # contains() on a null value fails the check instead of passing it.
  validation {
    condition = alltrue([
      for s in var.services : s.log_retention_days == null ? true : contains([1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653], s.log_retention_days)
    ])
    error_message = "services[].log_retention_days must be one of: 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653."
  }
}

variable "log_retention_days" {
  description = "CloudWatch log retention in days for every log group of the environment. null keeps each log group's own value."
  type        = number
  default     = null

  validation {
    condition     = var.log_retention_days == null ? true : contains([1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653], var.log_retention_days)
    error_message = "log_retention_days must be one of: 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653."
  }
}

variable "backend_log_retention_days" {
  description = "CloudWatch log retention in days for the backend's log group. null falls back to log_retention_days, then to 7."
  type        = number
  default     = null

  validation {
    condition     = var.backend_log_retention_days == null ? true : contains([1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653], var.backend_log_retention_days)
    error_message = "backend_log_retention_days must be one of: 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653."
  }
}


locals {
  services_env_files_s3 = {
    for service in var.services :
    service.name => [
      for file in coalesce(service.env_files_s3, []) : {
        bucket = file.bucket
        key    = file.key
      }
    ]
  }
}

# The user's own IAM statements, from workload.policy and services[].policy.
# Both render through hclArray in env/main.hbs. effect defaults to Allow, and a
# statement with no conditions renders no Condition key, so a policy written
# before effect and conditions existed produces the document it always did.
variable "backend_policy" {
  type = list(object({
    effect    = optional(string, "Allow")
    actions   = list(string)
    resources = list(string)
    conditions = optional(list(object({
      test     = string
      variable = string
      values   = list(string)
    })), [])
  }))
  default     = []
  description = "Custom IAM statements for the backend task role, created as one customer-managed policy"

  validation {
    condition     = alltrue([for s in var.backend_policy : contains(["Allow", "Deny"], s.effect)])
    error_message = "backend_policy[].effect must be Allow or Deny."
  }

  # The checks below cover every statement, including those a custom/pre
  # module's backend_policies output adds, which app/workload_policy.go never
  # sees. They read only list lengths and condition keys, so a statement whose
  # resources are unknown at plan (a resource created in the same apply) still
  # validates.
  validation {
    condition     = alltrue([for s in var.backend_policy : length(s.actions) > 0])
    error_message = "A backend_policy statement has an empty actions list. Every statement, from workload.policy or from a custom/pre backend_policies output, must list at least one IAM action; IAM rejects a statement without one."
  }

  validation {
    condition     = alltrue([for s in var.backend_policy : length(s.resources) > 0])
    error_message = "A backend_policy statement has an empty resources list. Every statement, from workload.policy or from a custom/pre backend_policies output, must list at least one resource ARN (or \"*\"); IAM rejects a statement without one."
  }

  validation {
    condition = alltrue([
      for s in var.backend_policy :
      length(distinct([for c in s.conditions : [c.test, c.variable]])) == length(s.conditions)
    ])
    error_message = "A backend_policy statement has two conditions with the same test and variable. IAM keeps only one of them, so the other would be silently dropped: merge their values into one condition."
  }
}

variable "service_policies" {
  type = map(list(object({
    effect    = optional(string, "Allow")
    actions   = list(string)
    resources = list(string)
    conditions = optional(list(object({
      test     = string
      variable = string
      values   = list(string)
    })), [])
  })))
  default     = {}
  description = "Service name -> custom IAM statements for that service's task role, one customer-managed policy per service. A service with no entry gets no policy."

  validation {
    condition = alltrue(flatten([
      for statements in values(var.service_policies) : [for s in statements : contains(["Allow", "Deny"], s.effect)]
    ]))
    error_message = "service_policies[*][].effect must be Allow or Deny."
  }
}

# Backend service scaling configuration
variable "backend_cpu" {
  description = "CPU units for the backend task (256, 512, 1024, 2048, 4096)"
  type        = number
  default     = 256
}

variable "backend_memory" {
  description = "Memory for the backend task in MB"
  type        = number
  default     = 512
}

variable "backend_desired_count" {
  description = "Desired number of backend tasks"
  type        = number
  default     = 1
}

variable "backend_autoscaling_enabled" {
  description = "Enable autoscaling for backend service"
  type        = bool
  default     = false
}

variable "backend_autoscaling_min_capacity" {
  description = "Minimum number of tasks for autoscaling"
  type        = number
  default     = 1
}

variable "backend_autoscaling_max_capacity" {
  description = "Maximum number of tasks for autoscaling"
  type        = number
  default     = 10
}

variable "backend_autoscaling_target_cpu" {
  description = "Target CPU utilization percentage for autoscaling"
  type        = number
  default     = 70
}

# NOTE for existing deployments: until these two were wired into
# backend_autoscaling.tf, the memory policy hardcoded 75.0 while this variable
# documented 80. The first apply after that fix moves the memory target
# 75 -> 80 on any environment with backend autoscaling enabled and no explicit
# value set. That is the documented default taking effect, not a new default.
variable "backend_autoscaling_target_memory" {
  description = "Target memory utilization percentage for autoscaling"
  type        = number
  default     = 80
}

variable "scheduled_task_names" {
  description = "List of scheduled task names for Lambda CI/CD auto-deployment"
  type        = list(string)
  default     = []
}

variable "backend_auto_deploy" {
  description = <<-EOT
    May the CI/CD Lambda redeploy the backend on its own when a new image or a
    new configuration lands?

    false does NOT remove the backend from any map and does NOT remove its
    repository from the ECR event rule. The flag travels to the Lambda as data,
    the Lambda is still invoked, and it logs "auto_deploy is disabled for
    backend" instead of doing nothing silently or claiming the repository is
    unmapped. Manual deploys (detail-type DEPLOY / SERVICE_DEPLOY) are
    unaffected: this governs automatic triggers only.

    meroku writes the value into the YAML when it creates an environment.
  EOT
  type        = bool
  default     = false
}

variable "scheduled_task_auto_deploy" {
  description = <<-EOT
    Scheduled task name -> auto-deploy policy. An absent entry means false.

    An image push is the only automatic trigger for a task: an SSM change
    deliberately never redeploys one.
  EOT
  type        = map(bool)
  default     = {}
}

variable "pgadmin_enabled" {
  description = "Enable pgAdmin deployment"
  type        = bool
  default     = false
}

variable "pgadmin_email" {
  description = "Default email for pgAdmin login"
  type        = string
  default     = "admin@example.com"
}

# ---------------------------------------------------------------------------
# EC2 compute pools. See ec2_capacity.tf.
# ---------------------------------------------------------------------------

variable "backend_runtime" {
  description = "Where the backend service runs: \"fargate\" (default) or \"ec2\" on a compute pool."
  type        = string
  default     = "fargate"

  validation {
    condition     = contains(["fargate", "ec2"], var.backend_runtime)
    error_message = "backend_runtime must be \"fargate\" or \"ec2\"."
  }
}

variable "backend_compute_pool" {
  description = "Name of the compute pool the backend runs on. Required when backend_runtime is \"ec2\", ignored otherwise."
  type        = string
  default     = ""
}

variable "compute_pools" {
  description = <<-EOT
    ASG-backed ECS capacity providers. Absent (the default) means no EC2
    capacity and no diff — every resource in ec2_capacity.tf is guarded on this
    list being non-empty after the `enabled` filter.

    network_mode defaults to "bridge": the task shares the container instance's
    primary ENI, which already has a public IP, so egress works with no NAT
    gateway. "awsvpc" is a per-pool override that generate-time validation
    refuses unless the pool asserts an egress path.

    on_demand_base counts INSTANCES, not tasks — it renders as
    on_demand_base_capacity inside instances_distribution.

    `assume_egress` is a generate-time assertion only and is deliberately NOT
    declared here: nothing under modules/ reads it.
  EOT

  type = list(object({
    name            = string
    enabled         = optional(bool, true)
    instance_types  = list(string)
    capacity_type   = optional(string, "on_demand")
    on_demand_base  = optional(number, 0)
    min_size        = optional(number, 1)
    max_size        = optional(number, 6)
    target_capacity = optional(number, 100)
    # bridge is the default here, in the template, and in the Go structs —
    # three defaults that must agree, because a pool that omits the key must
    # render and plan identically whichever layer supplied the value.
    network_mode    = optional(string, "bridge")
    ami_family      = optional(string, "al2023")
    ami_id          = optional(string, "")
    root_volume_gb  = optional(number, 30)
    user_data_extra = optional(string, "")
    extra_volumes = optional(list(object({
      device_name = string
      size_gb     = number
      type        = optional(string, "gp3")
    })), [])
    instance_policies = optional(list(object({
      actions   = list(string)
      resources = list(string)
    })), [])
  }))

  default = []

  # optional(..., default) is what lets local.pools read p.enabled and
  # p.network_mode directly: Terraform substitutes the default during type
  # conversion, so the attribute is present and non-null on every element,
  # whatever the YAML omitted. With a bare optional(bool) the `if p.enabled`
  # filter would fail on a null condition.
  validation {
    condition     = alltrue([for p in var.compute_pools : contains(["bridge", "awsvpc"], p.network_mode)])
    error_message = "compute_pools[*].network_mode must be \"bridge\" or \"awsvpc\"."
  }
}

# ---------------------------------------------------------------------------
# SSM parameters written outside this module under a service's path.
# ---------------------------------------------------------------------------

variable "ssm_dependencies" {
  description = <<-EOT
    Service name ("backend" for the backend) => token ("<parameter name>@<version>")
    of an SSM parameter another module writes under that service's path, such
    as modules/neon_ssm's database_url or modules/postgres's
    pg_database_password. Several parameters of one service share its token,
    joined in any way that keeps it unknown while one of them is. That
    service's by-path read waits on its token, so a new or changed value
    reaches its task definition in the apply that writes it, and no other
    service's. Empty (the default) adds nothing to the plan.
  EOT
  type        = map(string)
  default     = {}
}

variable "ssm_exclude_names" {
  description = <<-EOT
    Full SSM parameter names left out of the by-path secret lists: parameters
    deleted in the same apply, which the by-path read would still list. Empty
    (the default) leaves the lists exactly as read.
  EOT
  type        = list(string)
  default     = []
}

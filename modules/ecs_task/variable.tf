
data "aws_organizations_organization" "org" {}


variable "env" {
  type    = string
  default = "dev"
}

variable "project" {
  type = string
}


variable "task" {
  type = string
}

variable "ecr_strategy" {
  description = "local creates this task's ECR repository here; cross_account pulls from var.ecr_url."
  type        = string
  default     = "local"

  validation {
    condition     = contains(["local", "cross_account"], var.ecr_strategy)
    error_message = "ecr_strategy must be either 'local' or 'cross_account'"
  }
}

variable "ecr_trusted_accounts" {
  description = "AWS account IDs allowed to pull this task's image."
  type        = list(string)
  default     = []
}

variable "ecr_url" {
  type    = string
  default = ""
}

variable "docker_image" {
  type    = string
  default = ""
}

variable "container_command" {
  type    = list(string)
  default = []
}


# https://docs.aws.amazon.com/scheduler/latest/UserGuide/schedule-types.html?icmpid=docs_console_unmapped#rate-based
variable "schedule" {
  type    = string
  default = "rate(1 days)"
}

variable "schedule_expression_timezone" {
  description = "IANA timezone the schedule expression is evaluated in. DST-aware, so a cron set for 09:00 stays at 09:00 local across the change."
  type        = string
  default     = "UTC"
}

variable "max_retry_attempts" {
  description = "Maximum retry attempts for the schedule target. null (the default) omits the retry_policy block entirely so AWS keeps its own default of 185; setting a bare default here would silently cut every existing task's retry budget to that number on the next apply."
  type        = number
  default     = null

  # A conditional, not `== null || (...)`. Terraform evaluates only the branch a
  # conditional takes, but `||` evaluates BOTH operands on the versions this
  # repository supports (required_version >= 1.10.0; CI pins 1.10.5), and
  # floor(null) is "argument must not be null". null is this variable's default
  # and, per the description above, its normal state, so the || form failed at
  # plan for every scheduled task that left it alone. Terraform 1.16
  # short-circuits and hides it, and `terraform validate` does not run a
  # variable validation at all, so no gate here could see it.
  validation {
    condition     = var.max_retry_attempts == null ? true : (var.max_retry_attempts >= 0 && var.max_retry_attempts <= 185 && floor(var.max_retry_attempts) == var.max_retry_attempts)
    error_message = "max_retry_attempts must be a whole number from 0 to 185."
  }
}

variable "create_dlq" {
  description = "Create an SQS queue for this task and make it the schedule's dead-letter target, with the scheduler role allowed to send to it."
  type        = bool
  default     = false
}

variable "dlq_arn" {
  description = "An existing SQS queue's ARN used as the schedule's dead-letter target. Empty (the default) and create_dlq false means no DLQ and no IAM grant."
  type        = string
  default     = ""

  validation {
    condition     = !(var.create_dlq && var.dlq_arn != "")
    error_message = "Set create_dlq or dlq_arn, not both: a schedule has one dead-letter target."
  }
}

variable "subnet_ids" {
  type = list(string)
}

# See modules/workloads/variables.tf for the full rationale. Scheduled tasks are
# short-lived, so their share of the public IPv4 charge is small either way, but
# they must follow the environment's egress strategy: in a NAT environment
# subnet_ids are private and a public address would be unroutable.
variable "assign_public_ip" {
  description = "Give the task a public IPv4 address. False when a NAT Gateway provides egress."
  type        = bool
  default     = true
}

variable "vpc_id" {
  type = string
}

variable "cluster" {
  type = string
}

variable "sqs_policy_arn" {
  default = ""
}

variable "sqs_queue_url" {
  default = ""
}

variable "sqs_enable" {
  default = false
}

variable "ses_enabled" {
  description = "Enable SES email sending permissions for this task"
  type        = bool
  default     = false
}

variable "api_domain" {
  description = "External API domain name"
  type        = string
  default     = ""
}

variable "private_dns_name" {
  description = "Private DNS namespace for service discovery"
  type        = string
  default     = ""
}

variable "cpu" {
  description = "CPU units for the task (Fargate)"
  type        = number
  default     = 256
}

variable "memory" {
  description = "Memory in MB for the task (Fargate)"
  type        = number
  default     = 512
}

variable "custom_env_vars" {
  description = "Custom environment variables to pass to the container"
  type = list(object({
    name  = string
    value = string
  }))
  default = []
}

data "aws_iam_policy_document" "default_ecr_policy" {
  statement {
    sid = "Default ECR policy"

    # THIS ACCOUNT, and nothing else.
    #
    # This is the statement that grants writes — ecr:PutImage,
    # ecr:BatchDeleteImage, ecr:DeleteRepository, ecr:SetRepositoryPolicy — and
    # its principal was `type = "*"` / `identifiers = ["*"]` with no condition
    # attached. On a RESOURCE policy that is not a permissive default; it is
    # public. Any principal in any AWS account could replace the image behind a
    # tag this infrastructure pulls, which is code execution here at the next
    # task start, or delete the repository outright. It was deployed that way,
    # in three modules at once.
    #
    # The account-root form is a delegation rather than a grant: a same-account
    # caller is allowed only if its OWN identity policy also allows the action,
    # and no principal outside the account is reached at all. Nothing here was
    # relying on the resource policy alone — every ECS execution role attaches
    # AmazonECSTaskExecutionRolePolicy (modules/workloads/backend.tf,
    # modules/workloads/services.tf, modules/workloads/pgadmin.tf,
    # modules/ecs_task/iam.tf, modules/event_bridge_task/iam.tf), which carries
    # the four pull actions by identity, and the GitHub Actions deploy role gets
    # its push actions from modules/github_policy. A human pushing by hand needs
    # ECR permissions of their own, which is the point.
    #
    # The SECOND statement below keeps its wildcard deliberately: it is
    # read-only AND carries aws:PrincipalOrgID, which is precisely the
    # confinement this one lacked. Do not "fix" it to match.
    #
    # This document exists three times, byte for byte, in the three modules
    # named above, and a fix applied to one copy is worth nothing. The guards in
    # modules/workloads/ci_lambda/internal/boundary/ecrtf_guard_test.go read all
    # three and fail if any of them regains an unconditioned wildcard principal
    # or drifts out of step with the others.
    principals {
      type        = "AWS"
      identifiers = ["arn:aws:iam::${data.aws_caller_identity.current.account_id}:root"]
    }
    actions = [
      "ecr:GetDownloadUrlForLayer",
      "ecr:BatchGetImage",
      "ecr:BatchCheckLayerAvailability",
      "ecr:PutImage",
      "ecr:InitiateLayerUpload",
      "ecr:UploadLayerPart",
      "ecr:CompleteLayerUpload",
      "ecr:DescribeRepositories",
      "ecr:GetRepositoryPolicy",
      "ecr:ListImages",
      "ecr:DeleteRepository",
      "ecr:BatchDeleteImage",
      "ecr:SetRepositoryPolicy",
      "ecr:DeleteRepositoryPolicy",
      "ssmmessages:CreateControlChannel",
      "ssmmessages:CreateDataChannel",
      "ssmmessages:OpenControlChannel",
      "ssmmessages:OpenDataChannel"
    ]
  }

  statement {
    sid = "External read ECR policy"
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    actions = [
      "ecr:BatchCheckLayerAvailability",
      "ecr:BatchGetImage",
      "ecr:DescribeImages",
      "ecr:DescribeRepositories",
      "ecr:GetDownloadUrlForLayer"
    ]
    condition {
      test     = "StringEquals"
      variable = "aws:PrincipalOrgID"
      values   = [data.aws_organizations_organization.org.id]
    }
  }
}


# Pull-only access for accounts named in ecr_trusted_accounts, added to the
# default policy so that accounts outside the AWS Organization can pull too.
data "aws_iam_policy_document" "trusted_ecr_policy" {
  count                   = length(var.ecr_trusted_accounts) > 0 ? 1 : 0
  source_policy_documents = [data.aws_iam_policy_document.default_ecr_policy.json]

  statement {
    sid    = "AllowTrustedAccountsPull"
    effect = "Allow"

    principals {
      type        = "AWS"
      identifiers = [for id in var.ecr_trusted_accounts : "arn:aws:iam::${id}:root"]
    }

    actions = [
      "ecr:BatchCheckLayerAvailability",
      "ecr:BatchGetImage",
      "ecr:GetDownloadUrlForLayer",
      "ecr:DescribeImages",
      "ecr:DescribeRepositories",
    ]
  }
}

variable "log_retention_days" {
  description = "CloudWatch log retention in days for every log group of the environment. null falls back to 7 for this task's log group."
  type        = number
  default     = null

  validation {
    condition     = var.log_retention_days == null ? true : contains([1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653], var.log_retention_days)
    error_message = "log_retention_days must be one of: 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653."
  }
}

variable "task_log_retention_days" {
  description = "CloudWatch log retention in days for this task's log group. null falls back to log_retention_days, then to 7."
  type        = number
  default     = null

  validation {
    condition     = var.task_log_retention_days == null ? true : contains([1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653], var.task_log_retention_days)
    error_message = "task_log_retention_days must be one of: 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653."
  }
}

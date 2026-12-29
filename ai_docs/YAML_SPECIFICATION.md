# YAML Configuration Specification

This document provides a complete specification for the YAML configuration files used in the infrastructure repository.

## Overview

The YAML configuration files (e.g., `dev.yaml`, `prod.yaml`) define environment-specific settings that are processed by Handlebars (using the Raymond Go package) to generate Terraform configurations. These files control all aspects of the AWS infrastructure deployment.

The configuration is processed through the `env/main.hbs` Handlebars template to generate Terraform configurations in the `env/` directory.

## Complete Configuration Schema

```yaml
# ===================================
# CORE SETTINGS (Required)
# ===================================

project: <string>              # Required: Project name (alphanumeric + dash, e.g., "my-app")
env: <string>                  # Required: Environment name (e.g., "dev", "staging", "prod")
is_prod: <boolean>             # Required: Whether this is a production environment (affects domain behavior)
region: <string>               # Required: AWS region (e.g., "us-east-1", "eu-central-1")
state_bucket: <string>         # Required: S3 bucket for Terraform state storage
state_file: <string>           # Required: Terraform state file name (default: "state.tfstate")

# Deploys
auto_deploy: <boolean>         # Optional: may a new image or configuration redeploy a workload on its own (default false)
remove_deploy_function: <boolean> # Optional: do not create the deploy function (default false). An apply then rolls
                               # nothing out to a service that already runs; the project's own pipeline must.
                               # See DEPLOY_FUNCTION.md

# ===================================
# ECR CONFIGURATION
# ===================================
# ECR repository strategy (Schema v7)
ecr_strategy: <string>         # Required: "local" (create ECR in this account) or "cross_account" (pull from another account)
                               # Default: "local"

# Cross-account ECR configuration (only needed when ecr_strategy is "cross_account")
ecr_account_id: <string>       # AWS account ID where ECR repositories are located
ecr_account_region: <string>   # AWS region where ECR repositories are located

# ===================================
# WORKLOAD CONFIGURATION
# ===================================

workload:
  # Basic backend configuration
  backend_health_endpoint: <string>          # Health check endpoint (default: "/health/live")
  backend_external_docker_image: <string>    # External Docker image URL (leave empty to use ECR)
  github_push_external_image: <boolean>      # Grant the GitHub Actions role push access to backend_external_docker_image (default: false)
                                             # Only for a private ECR image in this account and region; other accounts,
                                             # other regions and non-ECR images get no grant. With enable_github_oidc on
                                             # and this unset, deploy warns: "workload.backend_external_docker_image:
                                             # CI cannot push to <repo>; set github_push_external_image if CI builds this image"
  backend_container_command: <list>          # Container command override (uses backend Dockerfile CMD if not set)
    - <string>
  backend_image_port: <number>               # Container port (default: 8080)
  backend_remote_access: <boolean>           # Enable ECS Exec for debugging (default: true)
  backend_health_check:                      # Optional ECS container health check (absent: none)
    command: <string|list>                   # String = shell command (CMD-SHELL); list = ["CMD", ...] or ["CMD-SHELL", "<cmd>"]
    interval: <number>                       # Seconds, 5-300 (default: 30)
    timeout: <number>                        # Seconds, 2-120 (default: 5)
    retries: <number>                        # 1-10 (default: 3)
    start_period: <number>                   # Seconds, 0-300 (default: 60)
  backend_circuit_breaker:                   # Optional ECS deployment circuit breaker (absent: not managed)
    enable: <boolean>                        # Default: true. To turn off a deployed breaker set false; removing the key changes nothing
    rollback: <boolean>                      # Roll back to the last completed deployment on failure (default: true)
  # See ai_docs/BACKEND_HEALTH_CHECK.md
  # Backend scaling configuration
  backend_cpu: <number>                      # CPU units for backend (256, 512, 1024, 2048, 4096) (default: 256)
  backend_memory: <number>                   # Memory in MB for backend (default: 512)
  backend_desired_count: <number>            # Number of backend instances (default: 1)
  
  # Backend autoscaling configuration
  backend_autoscaling_enabled: <boolean>     # Enable autoscaling for backend service (default: false)
  backend_autoscaling_min_capacity: <number> # Minimum number of tasks (default: 1)
  backend_autoscaling_max_capacity: <number> # Maximum number of tasks (default: 10)
  backend_autoscaling_target_cpu: <number>   # Target CPU utilization % (default: 70)
  backend_autoscaling_target_memory: <number> # Target memory utilization % (default: 80)

  # S3 bucket configuration
  bucket_postfix: <string>                   # S3 bucket name suffix (alphanumeric + dash, max 30 chars)
  bucket_public: <boolean>                   # Make backend S3 bucket publicly accessible (default: true)

  # Environment configuration
  backend_env_variables: <map>               # NAME: value; ENV is reserved, see CONTAINER_ENV_AND_SSM.md
    <NAME>: <string>
  env_files_s3: <list>                       # S3-stored environment files
    - bucket: <string>                       # S3 bucket name
      key: <string>                          # S3 object key (e.g., "config/app.env")

  # Monitoring and observability
  xray_enabled: <boolean>                    # Enable AWS X-Ray distributed tracing (ADOT collector
                                             #   sidecar); turns on Transaction Search account-wide
  xray_spans: <boolean>                      # Optional, default false. XRaySpans (OTLP spans to
                                             #   https://xray.<region>.amazonaws.com/v1/traces) on the
                                             #   task role, no sidecar. Turns on X-Ray Transaction
                                             #   Search for the whole account and region unless
                                             #   xray.transaction_search is false
  backend_log_retention_days: <int>          # Optional. No schema migration. CloudWatch log retention
                                             #   of the backend log group only; overrides the top-level
                                             #   log_retention_days. See ai_docs/LOG_RETENTION.md

  # Notifications
  setup_fcnsns: <boolean>                    # Setup Firebase Cloud Messaging/SNS for push notifications
  slack_webhook: <string>                    # Slack webhook URL for deployment notifications

  # CI/CD configuration
  enable_github_oidc: <boolean>              # Enable GitHub OIDC for passwordless CI/CD
  github_oidc_subjects: <list>               # GitHub repos/branches allowed to assume roles
    - <string>                               # Format: "repo:Owner/Repo:ref:refs/heads/branch" or "repo:Owner/*"

  # Database admin tools
  install_pg_admin: <boolean>                # Install pgAdmin web interface
  pg_admin_email: <string>                   # pgAdmin admin email address

  # IAM policies
  policy: <list>                             # Extra IAM statements for the backend task role,
                                             #   one managed policy. See ai_docs/WORKLOAD_IAM.md
                                             #   The one key: backend_policies is moved here by
                                             #   migration v33, and a non-empty `policies`
                                             #   (managed policy ARNs) is refused at generate
    - effect: <Allow|Deny>                   # Optional. Absent means Allow
      actions: <list>                        # Required, non-empty (e.g., ["s3:GetObject", "s3:PutObject"])
        - <string>
      resources: <list>                      # Required, non-empty (e.g., ["arn:aws:s3:::my-bucket/*"])
        - <string>
      conditions: <list>                     # Optional; edited in YAML only (the web UI keeps them)
        - test: <string>                     # IAM condition operator, e.g. StringEquals
          variable: <string>                 # Condition key, e.g. aws:RequestedRegion
          values: <list>                     # Non-empty
            - <string>

  # EFS mounts
  efs: <list>                                # EFS volumes to mount in backend
    - name: <string>                         # EFS config name (must match EFS definition)
      mount_point: <string>                  # Container mount path (e.g., "/data")
      read_only: <boolean>                   # Mount the filesystem read-only (default: false)

  # Events: the backend subscribes and publishes like a service
  events:                                  # Optional. See ai_docs/EVENTS.md
    subscribes: <list>                     # Services and the backend only; each is a queue rule
      - detail_type: <string>              # Exactly one of detail_type | detail_type_prefix
        detail_type_prefix: <string>
        source: <string>                   # Optional source filter
        name: <string>                     # Optional key ^[a-z0-9][a-z0-9-]{0,31}$; derived when unset
        bus: <project|default>             # Optional; absent follows event_bus.enabled
    queue:                                 # Optional; only for a workload that subscribes
      visibility_timeout: <number>         # 0-43200 seconds (default: 30)
      max_receive_count: <number>          # 1-1000 (default: 5), then the application DLQ
    produces: <list>                       # PutEvents grants; without one the workload cannot publish
      - detail_types: <list>               # Exactly one of detail_types | any: true
        any: <boolean>
        own_source_only: <boolean>         # Default true: only the workload's own EVENT_SOURCE
        bus: <project|default>             # Optional; absent follows event_bus.enabled

  # ALB configuration (requires alb.enabled)
  backend_alb_domain_name: <string>          # Custom domain for ALB (e.g., "api.example.com")
  backend_health_check_grace_period: <integer> # Optional. Seconds ECS ignores ALB health checks on a new backend task; ALB only (default 0 = not set)

# ===================================
# DOMAIN CONFIGURATION
# ===================================

domain:
  enabled: <boolean>                         # Enable Route53 domain management
  create_domain_zone: <boolean>              # Create new hosted zone (default: true; false = use existing)
  domain_name: <string>                      # Base domain name (e.g., "example.com")
  api_domain_prefix: <string>                # API subdomain prefix (e.g., "api" → "api.example.com")
  add_domain_prefix: <boolean>               # Add environment prefix to domain (auto-false for prod env)

# ===================================
# DATABASE CONFIGURATION
# ===================================

postgres:
  enabled: <boolean>                         # Enable RDS PostgreSQL database
  dbname: <string>                           # Database name (default: the project name, with _ for a hyphen)
  username: <string>                         # Master username (default: "postgres")
  public_access: <boolean>                   # Allow public internet access (default: false)
  engine_version: <string>                   # PostgreSQL version: major ("16") or full ("17.5")
  private_subnets: <boolean>                 # Optional (default: false). Put a NEW database in private subnets.
                                             # Needs use_default_vpc: false, a NAT egress_strategy and
                                             # public_access: false. Fixed once the database is created.

# ===================================
# AUTHENTICATION CONFIGURATION
# ===================================

cognito:
  enabled: <boolean>                         # Enable AWS Cognito user pool
  enable_web_client: <boolean>               # Create web application client
  enable_dashboard_client: <boolean>         # Create dashboard/admin client
  dashboard_callback_urls: <list>            # OAuth callback URLs for dashboard
    - <string>                               # e.g., "https://dashboard.example.com/callback"
  enable_user_pool_domain: <boolean>         # Enable Cognito hosted UI
  user_pool_domain_prefix: <string>          # Cognito domain prefix (globally unique)
  backend_confirm_signup: <boolean>          # Allow backend to confirm user signups
  auto_verified_attributes: <list>           # Attributes auto-verified on signup
    - <string>                               # Options: "email", "phone_number"

# ===================================
# EMAIL SERVICE CONFIGURATION
# ===================================

ses:
  enabled: <boolean>                         # Enable AWS SES for sending emails
  domain_name: <string>                      # Custom domain for sending (uses main domain if empty)
  test_emails: <list>                        # Email addresses for testing
    - <string>

# ===================================
# MESSAGE QUEUE CONFIGURATION
# ===================================

sqs:
  enabled: <boolean>                         # Enable SQS message queue
  name: <string>                             # Queue name

# ===================================
# FILE STORAGE CONFIGURATION
# ===================================

# Elastic File System (EFS) volumes
efs: <list>
  - name: <string>                           # EFS configuration name
    path: <string>                           # Root directory path in EFS

# Additional S3 buckets
buckets: <list>
  - name: <string>                           # Bucket name suffix
    public: <boolean>                        # Make bucket publicly accessible

# ===================================
# LOAD BALANCER CONFIGURATION
# ===================================

alb:
  enabled: <boolean>                         # Enable Application Load Balancer
  ssl_policy: <string>                       # Optional. HTTPS listener TLS policy (default "ELBSecurityPolicy-2016-08")
  deregistration_delay: <integer>            # Optional. Target group draining seconds, 0-3600 (default 300)
  remove_api_gateway: <boolean>              # Optional. Do not create API Gateway (default false). With enabled: false the API then has no
                                             # public address from meroku. See ALB_SETTINGS.md

# ===================================
# SCHEDULED TASKS (CRON JOBS)
# ===================================

scheduled_tasks: <list>
  - name: <string>                           # Task name (alphanumeric + dash)
    schedule: <string>                       # Schedule expression (see examples below)
    docker_image: <string>                   # Docker image (optional, uses backend if empty)
    container_command: <string>              # Command in JSON array format: '["cmd", "arg1"]' (uses image default if not set)
    allow_public_access: <boolean>           # Assign public IP to task
    max_retry_attempts: <int>                # Optional; scheduler retries of a failed launch.
                                             #   Absent keeps AWS's default (185); 0 never retries
    dlq: <boolean>                           # Optional; true creates an SQS dead-letter queue for
                                             #   this task, <project>-task-<name>-dlq-<env>, which
                                             #   receives every launch the scheduler gives up on
    dlq_arn: <string>                        # Deprecated: an existing queue's ARN. Still works,
                                             #   with a config warning; use dlq: true. Not both
    policy: <list>                           # Extra IAM statements for the task role; same shape
                                             #   as workload.policy (ai_docs/WORKLOAD_IAM.md)
    events:                                  # Optional; a task may only produce
      produces: <list>                       # Same shape as services[].events.produces
    log_retention_days: <int>                # Optional. No schema migration. This task's log group
                                             #   only; overrides the top-level log_retention_days.
                                             #   See ai_docs/LOG_RETENTION.md

# Schedule expression examples:
# - "rate(5 minutes)"      - Every 5 minutes
# - "rate(1 hour)"         - Every hour
# - "rate(7 days)"         - Every 7 days
# - "cron(0 12 * * ? *)"   - Daily at 12:00 UTC
# - "cron(0 0 ? * SUN *)"  - Every Sunday at midnight

# ===================================
# EVENT-DRIVEN TASKS
# ===================================

event_processor_tasks: <list>
  - name: <string>                           # Task name
    rules: <list>                            # Preferred form; one EventBridge rule each
      - name: <string>                       # Rule key; AWS name <project>_rule_<name>_<env>
        sources: <list>
        detail_types: <list>
        bus: <project|default>               # Optional; absent follows event_bus.enabled
    rule_name: <string>                      # Legacy single rule; follows event_bus.enabled
    detail_types: <list>                     # Event detail types to match
      - <string>                             # e.g., "Order Created", "User Registered"
    sources: <list>                          # Event sources to match
      - <string>                             # e.g., "com.myapp.orders"
    docker_image: <string>                   # Docker image (optional)
    container_command: <string>              # Command in JSON array format
    allow_public_access: <boolean>           # Assign public IP to task
    policy: <list>                           # Extra IAM statements for the task role; same shape
                                             #   as workload.policy (ai_docs/WORKLOAD_IAM.md)
    events:                                  # Optional; a task may only produce
      produces: <list>                       # Same shape as services[].events.produces
    log_retention_days: <int>                # Optional. No schema migration. This task's log group
                                             #   only; overrides the top-level log_retention_days.
                                             #   See ai_docs/LOG_RETENTION.md

# ===================================
# EVENT BUS
# ===================================
# Optional. Absent or enabled: false keeps everything on the default bus.
# Full guide: ai_docs/EVENTS.md

event_bus:
  enabled: <boolean>                         # true creates <project>-<env>; EVENT_BUS_NAME names it
  type: <classic|enhanced>                   # Optional; absent = classic. enhanced = EventBridge V2
                                             #   bus: needs enabled: true and a supported region;
                                             #   every workload gets EVENT_BUS_ARN
  share:                                     # Optional; enhanced only. AWS RAM shares
    - organization: true                     # Exactly one of organization, ou, account, env
      ou: <string>                           #   ou-ab12-cd34ef56
      account: <string>                      #   12 digits, quoted
      env: <string>                          #   a sibling env of the same project; its account_id
      access: <publish|subscribe|full>       # Removing or downgrading a subscribe-capable entry
                                             #   revokes that account's subscribers (permanent)

# Per consumer (workload.events, services[].events), enhanced bus only:
#   subscribes[].ordered: <boolean>          # Deliver to the FIFO queue (EVENT_FIFO_QUEUE_URL),
#                                            #   in order per EventGroupId; project bus only
#   queue.fifo_retired: <boolean>            # Keep the deployed FIFO queues with no ordered
#                                            #   subscription; remove it to delete them

# ===================================
# X-RAY TRANSACTION SEARCH
# ===================================
# Optional. No schema migration. Transaction Search is on for the whole AWS
# account and region when a workload has xray_enabled or xray_spans, or when
# xray.transaction_search is true. Full guide: ai_docs/XRAY_TRANSACTION_SEARCH.md

xray:
  transaction_search: <boolean>              # Optional. Absent: derive it from xray_enabled /
                                             #   xray_spans. true: turn it on with no X-Ray workload.
                                             #   false: owned elsewhere (sibling env, console, another
                                             #   stack); refused while a workload has xray_enabled.
                                             #   false removes this env's log resource policy: the
                                             #   owner must keep its own, or spans are dropped
  indexing_percentage: <number>              # 0-100, default 1 (the share indexed free). Used only
                                             #   when Transaction Search is on here (warning
                                             #   xray_indexing_unused otherwise). One rule per account
                                             #   and region: siblings in the same account should set
                                             #   the same value (warning xray_indexing_conflict)

# ===================================
# LOG RETENTION
# ===================================
# Optional. No schema migration. Full guide: ai_docs/LOG_RETENTION.md
# Allowed values (days): 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545,
# 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653. Anything else, 0 included, is
# refused at meroku generate. Per-workload overrides: workload.backend_log_retention_days,
# services[].log_retention_days, scheduled_tasks[].log_retention_days,
# event_processor_tasks[].log_retention_days.

log_retention_days: <int>                    # Retention of every CloudWatch log group meroku creates
                                             #   in this env. Absent: each log group keeps its built-in
                                             #   value (7 days; pgAdmin 1; API Gateway 30)

# ===================================
# GRAPHQL API CONFIGURATION
# ===================================

pubsub_appsync:
  enabled: <boolean>                         # Enable AWS AppSync GraphQL API
  schema: <boolean>                          # Use custom/appsync/schema.graphql, not the bundled one
  auth_lambda: <boolean>                     # Package custom/appsync/auth_lambda instead of the
                                             #   bundled authorizer. Only meaningful in lambda mode;
                                             #   it never selected WHETHER a Lambda was used.
  resolvers: <boolean>                       # Use custom/appsync/vtl_templates.yaml, not the bundled one

  # --- Authorization (schema v23) ---
  # cognito and oidc are verified by AWS itself: no Lambda, no cold start, no
  # per-request invocation cost. lambda runs the bundled authorizer and is the
  # only mode that can check a claim beyond iss/aud. Absent means "lambda",
  # which is what the module hardcoded before this field existed.
  auth_mode: <cognito|oidc|lambda>           # Default: lambda
  api_key_enabled: <boolean>                 # Default: false. An API key BYPASSES auth_mode:
                                             #   whoever holds it skips token verification entirely.
                                             #   Existing environments were migrated to true to
                                             #   preserve a key their clients may already hold.
  iam_auth_enabled: <boolean>                # Default: false. SigV4 callers authorized by IAM;
                                             #   fields need @aws_iam in a custom schema
                                             #   (schema: true). null counts as absent.

  # cognito mode (requires cognito.enabled: true in the same environment)
  cognito_app_id_client_regex: <string>      # Which app clients are accepted, e.g. "1F4G9H|1J6L4B".
                                             #   UNSET ACCEPTS EVERY APP CLIENT IN THE POOL, and this
                                             #   repo's cognito module creates web + mobile +
                                             #   dashboard clients on one pool. Matched against `aud`
                                             #   in an ID token, `client_id` in an access token.

  # oidc mode
  oidc_issuer: <string>                      # Required. https:// issuer URL. NOTE: on an API whose
                                             #   only authorization type is OPENID_CONNECT, AppSync
                                             #   skips comparing the token's `iss` against this; the
                                             #   signature is still checked against this issuer's
                                             #   JWKS. Use lambda mode if `iss` must be asserted.
  oidc_client_id: <string>                   # Audience check, matched against `aud` then `azp`.
                                             #   Pipe-separated for several clients.

  # lambda mode (schema v21 + v23)
  jwks_uri: <string>                         # Required. https:// JWKS endpoint. No default.
  jwt_issuer: <string>                       # Optional expected `iss`. Comma-separated list allowed.
  jwt_audience: <string>                     # Optional expected `aud`. Comma-separated list allowed.
  required_claims: <map>                     # Claims a verified token must carry. Empty list means
                                             #   "must be present". Rejected at generate time in any
    <claim>: [<value>, ...]                  #   other mode. For POLICY claims (role, tenant_id,
                                             #   scope) - pinning `sub` to fixed values is refused.

# ===================================
# ADDITIONAL SERVICES
# ===================================

services: <list>
  - name: <string>                           # Service name
    # Container configuration
    docker_image: <string>                   # Docker image override
    container_command: <list>                # Command override (uses image CMD if not set)
      - <string>
    container_port: <number>                 # Container port (default: 3000)
    host_port: <number>                      # Host port (default: 3000)

    # Resource allocation
    cpu: <number>                            # CPU units (256, 512, 1024, etc.)
    memory: <number>                         # Memory in MB (512, 1024, 2048, etc.)
    desired_count: <number>                  # Number of running tasks (default: 1)

    # Features
    remote_access: <boolean>                 # Enable ECS Exec for debugging
    xray_enabled: <boolean>                  # Enable X-Ray tracing (X-Ray daemon sidecar)
    xray_spans: <boolean>                    # Optional. XRaySpans on this service's task role, no
                                             #   sidecar; works on bridge pools. Turns on X-Ray
                                             #   Transaction Search account-wide unless
                                             #   xray.transaction_search is false
    essential: <boolean>                     # Mark as essential container

    # Environment configuration
    env_vars: <map>                          # NAME: value; ENV is reserved, see CONTAINER_ENV_AND_SSM.md
      <NAME>: <string>
    env_files_s3: <list>                     # S3-stored environment files
      - bucket: <string>
        key: <string>

    # IAM
    policy: <list>                           # Extra IAM statements for the service task role;
                                             #   same shape as workload.policy (ai_docs/WORKLOAD_IAM.md)

    # Events
    events:                                  # Optional. See ai_docs/EVENTS.md
      subscribes: <list>                     # Services and the backend only; each is a queue rule
        - detail_type: <string>              # Exactly one of detail_type | detail_type_prefix
          detail_type_prefix: <string>
          source: <string>                   # Optional source filter
          name: <string>                     # Optional key ^[a-z0-9][a-z0-9-]{0,31}$; derived when unset
          bus: <project|default>             # Optional; absent follows event_bus.enabled
      queue:                                 # Optional; only for a workload that subscribes
        visibility_timeout: <number>         # 0-43200 seconds (default: 30)
        max_receive_count: <number>          # 1-1000 (default: 5), then the application DLQ
      produces: <list>                       # PutEvents grants; without one the workload cannot publish
        - detail_types: <list>               # Exactly one of detail_types | any: true
          any: <boolean>
          own_source_only: <boolean>         # Default true: only the workload's own EVENT_SOURCE
          bus: <project|default>             # Optional; absent follows event_bus.enabled

    # Logs
    log_retention_days: <int>                # Optional. No schema migration. This service's log
                                             #   group only; overrides the top-level log_retention_days.
                                             #   See ai_docs/LOG_RETENTION.md

# ===================================
# GITHUB ACTIONS RUNNERS (CodeBuild)
# ===================================
# Optional. Absent or enabled: false renders nothing. No schema migration.
# Full guide: ai_docs/GITHUB_RUNNERS.md

github_runners:
  enabled: <boolean>                         # Required when the block is present
  token_secret: <string>                     # Required when enabled. NAME (or ARN) of a Secrets
                                             #   Manager secret holding the GitHub token, created
                                             #   outside Terraform
  owner: <string>                            # Optional. GitHub user or organization of every
                                             #   runner; derived from the runners when unset
  vpc_access: <boolean>                      # Default false. true runs builds in the private
                                             #   subnets; needs egress_strategy nat_gateway or
                                             #   nat_gateway_ha and use_default_vpc: false
  runners: <list>                            # Required when enabled, at least one
    - name: <string>                         # [a-z0-9-], 1-40 chars, unique. Project name is
                                             #   <project>-gh-<name>-<env>
      repository: <string>                   # owner/repo. Exactly one of repository | organization
      organization: <string>                 # Org-level webhook: every repo in the organization
      compute_type: <string>                 # BUILD_GENERAL1_SMALL (default) | _MEDIUM | _LARGE |
                                             #   _XLARGE | _2XLARGE
      image: <string>                        # Default aws/codebuild/amazonlinux-x86_64-standard:5.0.
                                             #   An image containing "aarch64" runs on ARM
      docker: <boolean>                      # privileged_mode, default false
      timeout_minutes: <number>              # 5-2160, default 60
      env_variables: <list>                  # PLAINTEXT
        - name: <string>
          value: <string>
      secrets: <list>                        # Exactly one of ssm | secrets_manager per entry
        - name: <string>
          ssm: <string>                      # Parameter Store name -> PARAMETER_STORE
          secrets_manager: <string>          # name-or-arn[:json-key] -> SECRETS_MANAGER
                                             # Names are unique across env_variables and secrets,
                                             #   and may not start with CODEBUILD_
```

## Examples

### Minimal Development Configuration

```yaml
project: myapp
env: dev
is_prod: false
region: us-east-1
state_bucket: myapp-terraform-state-dev
state_file: state.tfstate

workload:
  bucket_postfix: dev123
  backend_image_port: 3000
```

### Production Configuration with All Features

```yaml
project: myapp
env: prod
is_prod: true
region: us-east-1
state_bucket: myapp-terraform-state-prod
state_file: state.tfstate

workload:
  backend_health_endpoint: "/health"
  backend_image_port: 8080
  bucket_postfix: prod456
  bucket_public: false
  xray_enabled: true
  
  # Backend scaling for production
  backend_cpu: 1024
  backend_memory: 2048
  backend_desired_count: 2
  backend_autoscaling_enabled: true
  backend_autoscaling_min_capacity: 2
  backend_autoscaling_max_capacity: 20
  backend_autoscaling_target_cpu: 70
  backend_autoscaling_target_memory: 80
  
  backend_env_variables:
    NODE_ENV: production
    LOG_LEVEL: info
  slack_webhook: "https://hooks.slack.com/services/XXX/YYY/ZZZ"
  enable_github_oidc: true
  github_oidc_subjects:
    - "repo:MyOrg/myapp:ref:refs/heads/main"
  policy:
    - actions:
        - "s3:GetObject"
        - "s3:PutObject"
      resources:
        - "arn:aws:s3:::myapp-uploads-prod/*"

domain:
  enabled: true
  create_domain_zone: false
  domain_name: myapp.com
  api_domain_prefix: api

postgres:
  enabled: true
  dbname: myapp
  username: dbadmin
  public_access: false
  engine_version: "15"

cognito:
  enabled: true
  enable_web_client: true
  enable_dashboard_client: true
  dashboard_callback_urls:
    - "https://admin.myapp.com/callback"
  enable_user_pool_domain: true
  user_pool_domain_prefix: myapp-auth
  auto_verified_attributes:
    - email

ses:
  enabled: true
  test_emails:
    - admin@myapp.com

sqs:
  enabled: true
  name: main-queue

scheduled_tasks:
  - name: daily-cleanup
    schedule: "rate(1 day)"
    container_command: '["node", "scripts/cleanup.js"]'
    allow_public_access: false

services:
  - name: worker
    container_command: ["node", "worker.js"]
    cpu: 512
    memory: 1024
    desired_count: 2
    env_vars:
      WORKER_TYPE: background
```

## Important Notes

1. **Project Naming**: Use only lowercase letters, numbers, and hyphens. Must start with a letter.

2. **Environment Naming**: Common values are "dev", "staging", "prod". This affects resource naming.

3. **State Management**: Each environment must have a unique state bucket or state file to prevent conflicts.

4. **Container Commands**: Must be valid JSON arrays when specified as strings.

5. **IAM Policies**: Follow the principle of least privilege. Only grant necessary permissions.

6. **Secrets**: Never put secrets in YAML files. Put them in Parameter Store under the workload's path; each parameter reaches the container as a secret. `ENV` is reserved for the parameter `<path>/env` that meroku creates, so it cannot be set in YAML. See [Container Environment Variables and SSM Secrets](./CONTAINER_ENV_AND_SSM.md).

7. **Domain Setup**: Requires valid DNS configuration. Certificate validation may take up to 30 minutes.

8. **Resource Limits**:

   - CPU: Must be 256, 512, 1024, 2048, or 4096
   - Memory: Must be compatible with CPU (see AWS Fargate limits)
   - Valid CPU/Memory combinations for Fargate:
     - 256 CPU: 512, 1024, 2048 MB
     - 512 CPU: 1024-4096 MB (in 1024 MB increments)
     - 1024 CPU: 2048-8192 MB (in 1024 MB increments)
     - 2048 CPU: 4096-16384 MB (in 1024 MB increments)
     - 4096 CPU: 8192-30720 MB (in 1024 MB increments)
   - When X-Ray is enabled, ensure total task resources accommodate both containers

9. **GitHub OIDC**: Subjects must match your GitHub repository structure exactly.

10. **Schedule Expressions**: Use UTC timezone for cron expressions.

11. **Backend Autoscaling**: 
    - When enabled, the backend service will scale based on CPU and memory utilization
    - Scaling policies use target tracking with configurable thresholds
    - Scale-out is faster (60s cooldown) than scale-in (300s cooldown) to handle traffic spikes
    - If ALB is enabled, an additional request-based scaling policy is created
    - Ensure min/max capacity aligns with your application's requirements and budget
    - With autoscaling on, `backend_desired_count` is only the size the service starts at. An
      apply never changes the running count; Application Auto Scaling sets it within min/max
    - With autoscaling off, a changed `backend_desired_count` is applied by
      `aws ecs update-service` during the apply, so the AWS CLI must be available where
      terraform runs. A count changed outside Terraform stays until the configured count changes

## Scheduled task dead-letter queue

EventBridge Scheduler retries a task launch that fails (an image that cannot be pulled, no
capacity, a bad task definition) up to `max_retry_attempts` times, 185 when it is not set.
Without a dead-letter queue, the launch is then dropped and nothing records it.

```yaml
scheduled_tasks:
  - name: cleanup
    schedule: rate(1 hour)
    max_retry_attempts: 3
    dlq: true
```

`dlq: true` creates an encrypted SQS queue, `<project>-task-<name>-dlq-<env>` (shortened by
`modules/naming` when that is too long), that keeps messages for 14 days. It is the schedule's
dead-letter target, and the scheduler role may send to that queue and to nothing else. It
catches failed launches, not a task that started and then exited with an error: that is in the
task's CloudWatch logs.

`dlq_arn: <ARN>` names an existing queue instead. It still works, and `meroku generate` shows
the `scheduled_task_dlq_arn` warning. To switch, replace it with `dlq: true`. The new queue
starts empty, so read or move what is left in the old one before deleting it. Setting both is
an error.

## Template Processing

### Helper Functions

The Handlebars template (processed by Raymond) uses several helper functions to process YAML configuration:

1. **`{{default value fallback}}`** - Provides default values when not specified
2. **`{{array list}}`** - Converts YAML lists to Terraform array format
3. **`{{envArray list}}`** - Converts environment variable lists to Terraform format
4. **`{{compare value operator value}}`** - Conditional logic (e.g., `{{compare env "==" "prod"}}`)
5. **`{{#if condition}}`** - Conditional blocks
6. **`{{#each list}}`** - Iteration over lists
7. **`{{@root.property}}`** - Access root context in loops
8. **`{{len list}}`** - Get length of lists to check if empty

### Module Dependencies

Based on the template, the following Terraform modules are conditionally loaded:

1. **domain** - Loaded when `domain.enabled` is true
2. **postgres** - Loaded when `postgres.enabled` is true
3. **sqs** - Loaded when `sqs.enabled` is true
4. **efs** - Loaded when `efs` list has items
5. **s3** - Loaded when `buckets` list has items
6. **alb** - Loaded when `alb.enabled` is true
7. **cognito** - Loaded when `cognito.enabled` is true
8. **ses** - Loaded when `ses.enabled` is true
9. **appsync** - Loaded when `pubsub_appsync.enabled` is true
10. **workloads** - Always loaded (core module)

### Special Template Behaviors

#### ECR Repository Strategy (Schema v7)

**Local Strategy** (`ecr_strategy: "local"`):
- Creates ECR repositories in the current AWS account
- Repositories are created for backend, services, and tasks
- Repository naming: `{project}_backend`, `{project}_service_{name}`, `{project}_task_{name}`
- Use this when you want each environment to have its own container registry

**Cross-Account Strategy** (`ecr_strategy: "cross_account"`):
- Pulls container images from another AWS account's ECR
- Requires `ecr_account_id` and `ecr_account_region` to be set
- No ECR repositories are created in this environment
- Use this when multiple environments share a single ECR (e.g., dev ECR used by staging and prod)

When `ecr_strategy` is "cross_account" and both `ecr_account_id` and `ecr_account_region` are set, ECR URLs are automatically generated:

- Backend: `{ecr_account_id}.dkr.ecr.{ecr_account_region}.amazonaws.com/{project}_backend`
- Scheduled tasks: `{ecr_account_id}.dkr.ecr.{ecr_account_region}.amazonaws.com/{project}_task_{name}`
- Event tasks: `{ecr_account_id}.dkr.ecr.{ecr_account_region}.amazonaws.com/{project}_task_{name}`

**Migration from Schema v6:**
- If `env == "dev"`: Sets `ecr_strategy: "local"`
- If `ecr_account_id` is set: Sets `ecr_strategy: "cross_account"`
- Otherwise: Sets `ecr_strategy: "local"`

#### Domain Prefix Handling

- Production environments (`env == "prod"`) automatically set `add_env_domain_prefix` to false
- Other environments default to true unless explicitly set
- This prevents production from having environment prefixes in domain names

#### Email Domain Default

- If `ses.domain_name` is not specified, defaults to `mail.{domain.domain_name}`
- Requires `domain.enabled` to be true for zone ID access

#### AppSync Custom Modules

When enabled, AppSync looks for custom files relative to the `custom_modules` path:

- Schema: `{custom_modules}/appsync/schema.graphql`
- Resolvers: `{custom_modules}/appsync/vtl_templates.yaml`
- Auth Lambda: `{custom_modules}/appsync/auth_lambda`

### Terraform Outputs

The generated Terraform configuration provides these outputs:

- `backend_ecr_repo_url` - ECR repository URL for the backend service
- `account_id` - AWS account ID
- `region` - AWS region
- `backend_task_role_name` - IAM role name for backend ECS tasks
- `backend_cloud_map_arn` - Service discovery ARN for the backend service
- `github_runner_projects` - Runner name => CodeBuild project name (only with `github_runners.enabled`)
- `github_runner_labels` - Runner name => the `runs-on` value a workflow job uses (only with `github_runners.enabled`)

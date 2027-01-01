locals {
  service_names = { for service in var.services : service.name => service }

  # network_access (schema v30) decides three things per service, and these
  # three locals are the only place each is decided:
  #
  #   value            ALB rule + LB     API Gateway route   container port open to
  #   ---------------  ----------------  ------------------  ---------------------------
  #   full_open        if enable_alb     always              0.0.0.0/0 + ::/0 (pre-v30)
  #   public           if enable_alb     if !enable_alb      ALB SG, or the VPC Link
  #   internal         no                no                  the VPC CIDR
  #   public_internal  if enable_alb     if !enable_alb      what public and internal open
  #   none             no                no                  nobody
  #
  # API Gateway route: never while remove_api_gateway is on
  # (local.api_gateway_enabled in api_gateway.tf), whatever the value.
  #
  # "ALB rule + LB" is the listener rule and the service's load_balancer block.
  # The target group is NOT in this table: it exists for every service while
  # enable_alb is on, whatever network_access says (see
  # aws_lb_target_group.services below).
  #
  # The API Gateway column is the one that is easy to miss. The services' routes
  # used to exist unconditionally, ALB or not, and the execute-api URL is public.
  # Its VPC Link sits inside the VPC, so narrowing the security group to the VPC
  # CIDR alone would have left an internal service reachable from the internet
  # through `https://<api-id>.execute-api.<region>.amazonaws.com/<service>/`.
  #
  # full_open reproduces the pre-v30 resources exactly; the v30 migration pins
  # every existing service to it, which is what keeps their plans empty.
  service_network_access = { for k, v in local.service_names : k => v.network_access }

  # Gates the listener rule and the load_balancer block only, never the target
  # group.
  service_on_alb = { for k, a in local.service_network_access :
    k => var.enable_alb && contains(["public", "public_internal", "full_open"], a)
  }

  service_on_api_gateway = { for k, a in local.service_network_access :
    k => local.api_gateway_enabled && (a == "full_open" || (contains(["public", "public_internal"], a) && !var.enable_alb))
  }

  # The security-group ingress per mode, in attribute form, so every field must
  # be stated. full_open is the pre-v30 inline rule with the values AWS reads
  # back for the fields it never set ("" / [] / false), which is what keeps its
  # plan empty. none is [] — and only the attribute form makes [] mean "remove".
  service_ingress_rule_template = {
    description      = ""
    protocol         = "tcp"
    cidr_blocks      = []
    ipv6_cidr_blocks = []
    prefix_list_ids  = []
    security_groups  = []
    self             = false
  }

  # Behind the ALB: only the ALB's own security group. Behind API Gateway: the
  # service's VPC Link carries THIS security group (api_gateway.tf), so `self`
  # admits the VPC Link and nothing else.
  service_ingress_public = { for k, v in local.service_names : k =>
    var.enable_alb ? (var.alb_security_group_id == "" ? [] : [merge(local.service_ingress_rule_template, {
      from_port       = v.container_port
      to_port         = v.container_port
      security_groups = [var.alb_security_group_id]
      description     = "network_access=public: from the ALB only"
      })]) : [merge(local.service_ingress_rule_template, {
      from_port   = v.container_port
      to_port     = v.container_port
      self        = true
      description = "network_access=public: from the API Gateway VPC Link only"
    })]
  }

  # Anything inside the VPC: other services, the backend, a bastion.
  service_ingress_internal = { for k, v in local.service_names : k =>
    [merge(local.service_ingress_rule_template, {
      from_port   = v.container_port
      to_port     = v.container_port
      cidr_blocks = [data.aws_vpc.selected.cidr_block]
      description = "network_access=internal: from inside the VPC only"
    })]
  }

  service_ingress_rules = { for k, v in local.service_names : k => {
    full_open = [merge(local.service_ingress_rule_template, {
      from_port        = v.container_port
      to_port          = v.container_port
      cidr_blocks      = ["0.0.0.0/0"]
      ipv6_cidr_blocks = ["::/0"]
    })]

    public   = local.service_ingress_public[k]
    internal = local.service_ingress_internal[k]

    # Both lists unchanged, descriptions included: a service that moves here from
    # public or internal keeps the rule its callers already use and only gains
    # the other one.
    public_internal = concat(local.service_ingress_public[k], local.service_ingress_internal[k])

    # Replies to the task's own outbound connections still arrive: security
    # groups are stateful.
    none = []
  }[v.network_access] }

  # The container health check, as a map holding at most one key. A `for` with
  # an `if` rather than `cond ? {healthCheck = ...} : {}`: the two arms of that
  # conditional are different object types and Terraform refuses to unify them.
  #
  # ECS runs the command INSIDE the container, so it must exist in the image —
  # a curl check on a distroless image fails every time and ECS replaces the
  # task in a loop. That is why meroku never invents one.
  service_health_check = { for k, v in local.service_names :
    k => { for key, hc in {
      healthCheck = {
        command     = v.health_check_command
        interval    = 30
        timeout     = 5
        retries     = 3
        startPeriod = 60
      }
    } : key => hc if length(v.health_check_command) > 0 }
  }

  # Target-group names come from modules/naming; see naming.tf for the request
  # map that defines them. Only the lookup lives here.
  service_tg_name          = { for k in keys(local.service_names) : k => module.naming.names["service_tg_${k}"] }
  service_tg_instance_name = { for k in keys(local.service_names) : k => module.naming.names["service_tg_instance_${k}"] }

  # Every target group that will actually exist: the two maps above are
  # complementary, so this is exactly one name per service.
  #
  # The cascade lets forms MIX — a service short enough keeps its historical
  # name while a longer one drops the decoration — and a service name that
  # spells out another service's decorated form ("service-<x>-tg", "svc-<x>-i")
  # can then land on a name already taken. It takes a perverse name to hit, but
  # without this check the failure is a DuplicateTargetGroupName from the AWS
  # API partway through an apply, naming neither service.
  active_tg_names = [
    for k, v in local.service_names :
    local.service_bridge[k] ? local.service_tg_instance_name[k] : local.service_tg_name[k]
  ]

  duplicate_tg_names = [
    for n in distinct(local.active_tg_names) : n
    if length([for m in local.active_tg_names : m if m == n]) > 1
  ]

  tg_name_collision_message = <<-EOT
    Two services resolve to the same ALB target-group name: ${join(", ", local.duplicate_tg_names)}.

    Target-group names are capped at 32 characters, so a service whose own name
    is long is rendered in a shortened form, and a service name that spells out
    another service's decorated form ("service-<x>-tg", "svc-<x>-i") can land on
    a name already taken.

    Rename one of the colliding services in the `services:` block of your
    environment YAML — anything not of the form "service-<x>-tg" or "svc-<x>-i"
    will do — then re-run `task infra-gen-<env>`. AWS would otherwise reject
    this with DuplicateTargetGroupName partway through the apply.
  EOT
}

# Create ALB target group for each service.
#
# target_type stays "ip" here forever — it is ForceNew, and a target group a
# listener rule still references cannot be deleted. A bridge-mode service gets
# the separate "instance" resource below instead; the two for_each expressions
# are complementary, so exactly one exists per service. For every Fargate service
# local.service_bridge[k] is false and this renders today's set.
#
# Gated on var.enable_alb, not local.service_on_alb: the target group outlives
# the service's time on the ALB. When moving a service to internal or
# none deleted it in the same apply, Terraform deleted it BEFORE the
# UpdateService that drops load_balancer, because the service's stored-state
# dependency orders the update after the destroy. ECS then never stopped the
# old task. A target group with no listener rule costs nothing and receives no
# traffic; its target shows "unused", so deregistration skips the
# deregistration delay. The old task still stops about 1-2 minutes after the
# new task is running.
resource "aws_lb_target_group" "services" {
  for_each = { for k, v in local.service_names : k => v if var.enable_alb && !local.service_bridge[k] }

  name        = local.service_tg_name[each.key]
  port        = each.value.container_port
  protocol    = "HTTP"
  vpc_id      = var.vpc_id
  target_type = "ip"

  deregistration_delay = var.alb_deregistration_delay

  # Repeated on the instance twin below rather than hoisted into a `check`
  # block: `check` only warns, and this must stop the apply. Between the two
  # resources every service with a target group is covered.
  lifecycle {
    precondition {
      condition     = length(local.duplicate_tg_names) == 0
      error_message = local.tg_name_collision_message
    }
  }

  health_check {
    enabled             = true
    healthy_threshold   = 2
    interval            = 30
    matcher             = "200"
    path                = "/health/live"
    port                = "traffic-port"
    protocol            = "HTTP"
    timeout             = 5
    unhealthy_threshold = 10
  }

  tags = {
    Name        = local.service_tg_name[each.key]
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    terraform   = "true"
    Application = "${var.project}-${var.env}"
  }
}

# The bridge-mode twin. Identical except for target_type and name.
#
# `port` is required but is a placeholder: with hostPort = 0 in the task
# definition, ECS registers the instance on the ephemeral port Docker assigned
# and that overrides it. health_check already probes "traffic-port", so it
# follows the registration with no further change, and ec2_capacity.tf's instance
# security group opens 32768-65535 from the ALB for exactly this.
#
# Gated on var.enable_alb for the same reason as the "ip" group above.
resource "aws_lb_target_group" "services_instance" {
  for_each = { for k, v in local.service_names : k => v if var.enable_alb && local.service_bridge[k] }

  # 32 characters is the AWS limit for a target-group name, and both groups exist
  # at once while a service is being flipped between runtimes, so the names must
  # differ: "-svc-<name>-i-" rather than "-service-<name>-tg-". Shortening for a
  # name that overflows even that form is modules/naming's job; the precondition
  # below is what proves the two stayed apart.
  name        = local.service_tg_instance_name[each.key]
  port        = each.value.container_port
  protocol    = "HTTP"
  vpc_id      = var.vpc_id
  target_type = "instance"

  deregistration_delay = var.alb_deregistration_delay

  lifecycle {
    precondition {
      condition     = length(local.duplicate_tg_names) == 0
      error_message = local.tg_name_collision_message
    }
  }

  health_check {
    enabled             = true
    healthy_threshold   = 2
    interval            = 30
    matcher             = "200"
    path                = "/health/live"
    port                = "traffic-port"
    protocol            = "HTTP"
    timeout             = 5
    unhealthy_threshold = 10
  }

  tags = {
    Name        = local.service_tg_instance_name[each.key]
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    terraform   = "true"
    Application = "${var.project}-${var.env}"
  }
}

# NOTE: ECR repository creation moved to ecr.tf for per-service configuration (Schema v10)
# ECR repositories are now managed in ecr.tf with support for:
# - create_ecr: Create dedicated ECR repository
# - manual_repo: Use existing ECR repository URI
# - use_existing: Share ECR from another service/task

# Service Discovery for each service
resource "aws_service_discovery_service" "services" {
  for_each = local.service_names

  name = "${var.project}_service_${each.key}_${var.env}"

  dns_config {
    namespace_id = aws_service_discovery_private_dns_namespace.local.id

    # See aws_service_discovery_service.backend in backend.tf: an A record cannot
    # describe a bridge task, whose host port is chosen at placement time, so the
    # bridge branch is SRV-only. One Cloud Map service either way, so the name
    # SERVICE_INTERNAL_URL and the API Gateway private integration resolve does
    # not change, and service_registries is never removed from a live service.
    #
    # ORDER IS LOAD-BEARING: dns_records is a LIST compared positionally. A before
    # SRV. Swapping them replaces every Cloud Map service in the environment.
    dynamic "dns_records" {
      for_each = local.service_bridge[each.key] ? [] : [1]
      content {
        ttl  = 10
        type = "A"
      }
    }

    # Always, in both network modes.
    dns_records {
      ttl  = 10
      type = "SRV"
    }

    routing_policy = "MULTIVALUE"
  }

  health_check_custom_config {
    failure_threshold = 1
  }
}

# Create ECS Service for each service
resource "aws_ecs_service" "services" {
  for_each = local.service_names

  name                               = "${var.project}_service_${each.key}_${var.env}"
  cluster                            = aws_ecs_cluster.main.id
  task_definition                    = aws_ecs_task_definition.services[each.key].arn
  desired_count                      = each.value.desired_count
  deployment_minimum_healthy_percent = 50
  scheduling_strategy                = "REPLICA"
  enable_ecs_managed_tags            = true
  enable_execute_command             = each.value.remote_access

  # See aws_ecs_service.backend in backend.tf for why these three are shaped the
  # way they are. In short: launch_type and capacity_provider_strategy are
  # strictly either/or with no ConflictsWith to enforce it, the strategy appears
  # only on the EC2 branch because under the pinned provider a service gaining
  # its first strategy is ForceNew, and force_new_deployment is EC2-only because
  # writing true into an existing Fargate service is a diff in every environment
  # that has ever applied.
  launch_type          = local.service_pools[each.key] == null ? "FARGATE" : null
  force_new_deployment = local.service_pools[each.key] != null

  dynamic "capacity_provider_strategy" {
    for_each = local.service_pools[each.key] == null ? [] : [local.service_pools[each.key]]
    content {
      capacity_provider = aws_ecs_capacity_provider.pool[capacity_provider_strategy.value].name

      # An omitted weight defaults to 0 via the API, and a strategy where every
      # weight is 0 fails every CreateService and RunTask.
      weight = 1
      base   = 0
    }
  }

  # awsvpc only — AWS rejects networkConfiguration on a task whose network mode
  # is not awsvpc. assign_public_ip is an expression rather than an omission
  # because a dynamic block has one content and an argument in it cannot be
  # conditionally absent: true for Fargate exactly as today, false (-> DISABLED)
  # for an awsvpc EC2 pool, which the API accepts — only ENABLED is rejected.
  dynamic "network_configuration" {
    for_each = local.service_network_modes[each.key] == "awsvpc" ? [1] : []
    content {
      security_groups = [aws_security_group.services[each.key].id]
      subnets         = var.subnet_ids
      # Fargate AND the egress strategy must both want an address. See the same
      # expression in backend.tf, and ai_docs/EGRESS_COST_MODEL.md.
      assign_public_ip = local.service_pools[each.key] == null && var.assign_public_ip
    }
  }

  # local.service_on_alb is var.enable_alb for public, public_internal and
  # full_open services, so every pre-v30 service renders the block exactly as
  # before. Removing it from a live service (moving it to internal or none) is
  # an in-place UpdateService under provider >= 5.x, not a replacement. The
  # target group is kept (it follows var.enable_alb), so ECS can deregister and
  # stop the old task.
  dynamic "load_balancer" {
    for_each = local.service_on_alb[each.key] ? [1] : []
    content {
      target_group_arn = local.service_target_group_arns[each.key]
      container_name   = "${var.project}_service_${each.key}_${var.env}"
      container_port   = each.value.container_port
    }
  }

  # EC2 only, so the Fargate plan is unchanged. ECS applies the strategies in
  # list order. Two tasks on one instance sit in one AZ, and losing that AZ
  # loses both, so the first strategy spreads tasks across Availability Zones.
  # The second binpacks on memory within each zone, which keeps the number of
  # instances down. On EC2 the spread is best effort: ECS places tasks only on
  # instances that already exist and never launches one to satisfy it.
  # Changing the strategies is an in-place UpdateService call (the provider
  # does not mark ordered_placement_strategy ForceNew) and does not start a new
  # deployment; running tasks move at the next deployment.
  dynamic "ordered_placement_strategy" {
    for_each = local.service_pools[each.key] == null ? [] : [1]
    content {
      type  = "spread"
      field = "attribute:ecs.availability-zone"
    }
  }

  dynamic "ordered_placement_strategy" {
    for_each = local.service_pools[each.key] == null ? [] : [1]
    content {
      type  = "binpack"
      field = "memory"
    }
  }

  # AZ rebalancing moves tasks back into an even spread after an AZ outage or a
  # scale-in. ECS allows it only when AZ spread comes first ("A service is
  # eligible when Availability Zone spread is the first task placement
  # strategy"), which the strategies above satisfy. On EC2 it is best effort
  # and never launches instances. Changing it is an in-place UpdateService
  # call that does not start a new deployment. null on Fargate leaves the
  # attribute to AWS, as before.
  availability_zone_rebalancing = local.service_pools[each.key] == null ? null : "ENABLED"

  service_registries {
    registry_arn   = aws_service_discovery_service.services[each.key].arn
    container_name = "${var.project}_service_${each.key}_${var.env}"
    container_port = each.value.container_port
  }

  tags = {
    Name        = "${var.project}-service-${each.key}-tg-${var.env}"
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    terraform   = "true"
    Application = "${var.project}-${var.env}"
  }

  # See aws_ecs_service.backend in backend.tf: CI owns the running revision,
  # Terraform owns the service around it. Without this an apply silently rolls
  # back whatever the CI Lambda last deployed.
  #
  # The precondition shares the block because a resource may carry only one
  # lifecycle block. Every other pool read is total, so this is the single site
  # that can fail on a compute_pool naming a pool that is missing or disabled.
  lifecycle {
    ignore_changes = [task_definition]

    precondition {
      condition     = module.service_pool_check.valid[each.key]
      error_message = module.service_pool_check.message[each.key]
    }
  }

  # The service must never be created before the cluster knows the capacity
  # provider its strategy names. With no pools this resource has count = 0 and
  # the dependency contributes no edge.
  depends_on = [aws_ecs_cluster_capacity_providers.main]
}

# Create Task Definition for each service
resource "aws_ecs_task_definition" "services" {
  for_each = local.service_names

  # "awsvpc" for Fargate and for a pool that overrode its network mode, "bridge"
  # otherwise. Every existing environment renders the identical string.
  #
  # No cpu/memory floors here, unlike backend.tf: these already pass through
  # untouched, because the 256/512 minimums are a Fargate task-size rule that was
  # only ever applied to the backend.
  network_mode             = local.service_network_modes[each.key]
  requires_compatibilities = local.service_pools[each.key] == null ? ["FARGATE"] : ["EC2"]
  family                   = "${var.project}_service_${each.key}_${var.env}"
  cpu                      = each.value.cpu
  memory                   = each.value.memory
  execution_role_arn       = aws_iam_role.services_task_execution[each.key].arn
  task_role_arn            = aws_iam_role.services_task[each.key].arn

  # local.service_arm64 is the total per-service local from ec2_capacity.tf. This
  # site is outside the reach of the ECS service's precondition, so a bad pool
  # name must render false rather than raise `Error: Invalid index`.
  dynamic "runtime_platform" {
    for_each = local.service_arm64[each.key] ? [1] : []
    content {
      cpu_architecture        = "ARM64"
      operating_system_family = "LINUX"
    }
  }

  # merge() with local.service_health_check adds a healthCheck key only when the
  # service sets health_check_command. Without one the container JSON, and so
  # the task definition, is byte-identical to what it was before v30.
  container_definitions = jsonencode(concat(
    each.value.xray_enabled ? local.xray_service_container : [],
    [merge({
      name   = "${var.project}_service_${each.key}_${var.env}"
      cpu    = each.value.cpu
      memory = each.value.memory
      # Use resolved ECR URL from ecr.tf (supports create_ecr, manual_repo, use_existing modes)
      #
      # `:latest` belongs INSIDE the ECR branch, and the parentheses are load
      # bearing. A user-supplied docker_image usually carries its own tag, so
      # appending here would render "public.ecr.aws/nginx/nginx:stable:latest" and
      # kill the task with CannotPullImageManifestError: invalid reference format.
      # Only the URL meroku resolved itself is untagged. Same shape as
      # modules/ecs_task/main.tf and modules/event_bridge_task/ecs.tf.
      image   = each.value.docker_image != "" ? each.value.docker_image : "${local.service_ecr_urls[each.key]}:latest"
      command = each.value.container_command


      // we support three types of env variables:
      // 1. from SSM
      // 2. from env_files_s3
      // 3. from env_vars variable
      secrets = local.services_container_secrets[each.key]

      # Assembled in env_services.tf, not here, so that the precondition below
      # compares the list this argument actually carries. Byte-identical to the
      # inline concat it replaces.
      environment = local.services_container_env[each.key]
      environmentFiles = [
        for file in local.services_env_files_s3[each.key] : {
          value = "arn:aws:s3:::${file.bucket}/${file.key}"
          type  = "s3"
        }
      ]
      essential = each.value.essential

      logConfiguration = {
        logDriver = "awslogs"
        options = {
          awslogs-group         = aws_cloudwatch_log_group.services[each.key].name
          awslogs-stream-prefix = "ecs"
          awslogs-region        = data.aws_region.current.region
        }
      }

      # host_port keeps its meaning on the awsvpc branch and is IGNORED on the
      # bridge branch, where the host port is chosen at placement time. A fixed
      # hostPort under bridge binds that port on the instance, so a second task
      # of the same service cannot place there and the ALB cannot tell two tasks
      # on one host apart; hostPort = 0 asks Docker for an ephemeral port, which
      # is what target_type = "instance" registration and Cloud Map SRV read.
      # The validator does not refuse a set host_port on a bridge service — a
      # service can move between pools, and refusing a now-meaningless value
      # would block the move.
      portMappings = [{
        protocol      = "tcp"
        containerPort = each.value.container_port
        hostPort      = local.service_bridge[each.key] ? 0 : each.value.host_port
        name          = "${var.project}_service_${each.key}_${var.env}"
      }]
    }, local.service_health_check[each.key])]
  ))

  tags = {
    Name        = "${var.project}-service-${each.key}-tg-${var.env}"
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    terraform   = "true"
    Application = "${var.project}-${var.env}"
  }

  # A name may not appear in both `environment` and `secrets` above. ECS refuses
  # the RegisterTaskDefinition call, so without this the apply dies part-way
  # through, naming a variable whoever ran it never touched — env_secret_check.tf
  # has the full account of how a project gets there.
  #
  # It lives on the TASK DEFINITION rather than on aws_ecs_service.services, and
  # deliberately: this is the resource AWS rejects, so the address Terraform
  # prints alongside the message is the one the reader has to fix. Both are
  # plan-time and either would stop the apply before an API call, so the only
  # thing to choose between them is where the error points. A first lifecycle
  # block here is also free of the constraint that applies over on the ECS
  # service, which already carries one — a resource may have only ONE lifecycle
  # block, so its compute_pool precondition and anything added beside it have to
  # share.
  #
  # Meta-argument: no state, no diff. Needs Terraform >= 1.2, which versions.tf
  # requires.
  #
  # On the FIRST apply of a new environment this condition is unknown at plan:
  # data.aws_ssm_parameters_by_path.services depends_on the SSM parameter being
  # created in that same apply, so the read is deferred and the secret names with
  # it. Terraform postpones an unknown precondition to apply time rather than
  # failing, which is the right answer — the check still runs, one step later.
  # Every subsequent plan, which is where a parameter added out of band shows up,
  # evaluates it at plan.
  lifecycle {
    # Two halves, so the one that can always be decided at plan never waits
    # for the one that may not be: ENV and vault collisions are refused at plan,
    # own-path collisions as soon as the own-path read is known.
    precondition {
      condition     = module.service_env_secret_check.valid_known[each.key]
      error_message = module.service_env_secret_check.message_known[each.key]
    }

    precondition {
      condition     = module.service_env_secret_check.valid_discovered[each.key]
      error_message = module.service_env_secret_check.message_discovered[each.key]
    }
  }
}

# The edge that tells CI a revision exists — see aws_lambda_invocation.backend_revision
# in backend.tf for the full account of why it has to exist at all.
#
# In short: aws_ecs_service.services above ignores task_definition, so Terraform
# registers a revision and deliberately does not deploy it, while the CI Lambda
# cannot produce a revision carrying a new `secrets` entry either — its
# RegisterRevisionWithImage clones the latest ACTIVE revision and copies
# container_definitions wholesale. Adding an SSM parameter changed that list
# (env_services.tf renders local.services_env_ssm from
# data.aws_ssm_parameters_by_path.services into container_definitions at the
# `secrets` argument above), so no component advanced the service and all of them
# reported success.
#
# And note what a green apply of THIS resource does not tell you. The invoke is
# synchronous, but the Lambda calls ecs:UpdateService and returns — ci_lambda has
# no stabilisation waiter at all. The apply fails only on an error
# deploy.Retryable() calls retryable (ServerException, 5xx, throttling, network)
# after the retry budget; a service that ECS ACCEPTS and that then crashloops, or
# cannot pull its image, or cannot resolve a secret in the new revision, returns
# 200 and the apply goes green. backend.tf carries the full account, including
# the configuration-shaped failures that are answered with "ignored" rather than
# an error.
resource "aws_lambda_invocation" "services_revision" {
  # Only the services whose operator left automatic deploys on. The Lambda's
  # manual path deliberately ignores the flag — a DEPLOY event is somebody asking
  # for that exact deployment — so the policy has to be applied here, by not
  # creating the resource at all.
  #
  # local.ci_service_auto_deploy (lambda.tf) is the same map that becomes
  # AUTO_DEPLOY_MAP, so what gates this resource and what the Lambda reports are
  # one derivation rather than two readings of service.auto_deploy.
  #
  # Without the function there is nothing to invoke.
  for_each = toset([for name, enabled in local.ci_service_auto_deploy : name if enabled && local.deploy_function_enabled])

  function_name = aws_lambda_function.lambda_deploy[0].function_name

  # The revision, not the ARN: it is the number that changes exactly when the
  # rendered content did, so an apply that re-renders identical content invokes
  # nothing.
  triggers = {
    revision = aws_ecs_task_definition.services[each.key].revision
  }

  # events.CloudWatchEvent, routed by handler.Handle on the detail-type. The
  # detail is manualDetail verbatim, and internal/boundary reads that struct's
  # json tags out of the AST to fail on a key encoding/json would silently drop.
  #
  # The identifier comes from module.ci_identifiers rather than from each.key,
  # because it must be the key ECS_SERVICE_MAP was built with; a service name and
  # its identifier are the same string today and nothing here should depend on
  # that staying true.
  #
  # `source` is a DISCRIMINATOR — handler/manual.go promotes "terraform.{env}" to
  # deploy.SourceTerraform, the only source allowed to poll through the IAM
  # propagation race that made the first apply of an environment report success
  # while deploying nothing. backend.tf carries the full account and the measured
  # timestamps; ci_lambda/internal/boundary pins the string in both files.
  input = jsonencode({
    source      = "terraform.${var.env}"
    detail-type = "SERVICE_DEPLOY"
    detail = {
      service = module.ci_identifiers.service_ids[each.key]
      project = var.project
      env     = var.env
      reason  = "Terraform registered ${var.project}_service_${each.key}_${var.env} revision ${aws_ecs_task_definition.services[each.key].revision}"
    }
  })

  # No depends_on: aws_lambda_function.lambda_deploy's source_code_hash reads
  # null_resource.build_ci_lambda.triggers.targets, which is built from
  # local.ecs_service_map and so from aws_ecs_service.services[*].name. Every
  # service is already upstream of this resource.
}

# Create Security Group for each service
resource "aws_security_group" "services" {
  for_each = local.service_names

  name   = "${var.project}_service_${each.key}_${var.env}"
  vpc_id = var.vpc_id

  # `ingress` is written as an ATTRIBUTE, not as blocks, and that is load
  # bearing. On aws_security_group the argument is optional AND computed: a
  # resource with zero `ingress {}` blocks does not mean "no rules", it means
  # "not managed", and the rules already on the group stay. Moving a full_open
  # service to none with dynamic blocks would have planned no change and left
  # 0.0.0.0/0 open. An attribute set to [] removes every rule.
  #
  # The rules are inline on purpose: an inline set is authoritative, so the
  # group holds exactly what the chosen mode allows and nothing a hand-added
  # rule left behind. See local.service_ingress_rules for the rule per mode.
  ingress = local.service_ingress_rules[each.key]

  egress {
    protocol         = "-1"
    from_port        = 0
    to_port          = 0
    cidr_blocks      = ["0.0.0.0/0"]
    ipv6_cidr_blocks = ["::/0"]
  }

  tags = {
    Name        = "${var.project}-service-${each.key}-tg-${var.env}"
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    terraform   = "true"
    Application = "${var.project}-${var.env}"
  }
}

# Create CloudWatch Log Group for each service
resource "aws_cloudwatch_log_group" "services" {
  for_each = local.service_names

  name              = "${var.project}_service_${each.key}_${var.env}"
  retention_in_days = coalesce(each.value.log_retention_days, var.log_retention_days, 7)

  tags = {
    Name        = "${var.project}-service-${each.key}-tg-${var.env}"
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    terraform   = "true"
    Application = "${var.project}-${var.env}"
  }
}

# Create IAM roles for each service
resource "aws_iam_role" "services_task" {
  for_each = local.service_names

  name               = module.naming.names["service_task_role_${each.key}"]
  assume_role_policy = data.aws_iam_policy_document.ecs_tasks_assume_role.json

  tags = {
    Name        = "${var.project}_service_${each.key}_task_${var.env}"
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    Application = "${var.project}-${var.env}"
  }
}

resource "aws_iam_role" "services_task_execution" {
  for_each = local.service_names

  name               = module.naming.names["service_task_execution_role_${each.key}"]
  assume_role_policy = data.aws_iam_policy_document.ecs_tasks_assume_role.json

  tags = {
    Name        = "${var.project}_service_${each.key}_task_execution_${var.env}"
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    Application = "${var.project}-${var.env}"
  }
}

# Attach policies to service roles
resource "aws_iam_role_policy_attachment" "services_task_execution" {
  for_each = local.service_names

  role       = aws_iam_role.services_task_execution[each.key].name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AmazonECSTaskExecutionRolePolicy"
}

# SES access for all services. On the task role, not the execution role: the
# container's own code calls SES, and the execution role is ECS's — it pulls the
# image, writes logs and reads SSM, and never sends an email.
resource "aws_iam_role_policy_attachment" "service_task_ses" {
  for_each = local.service_names

  role       = aws_iam_role.services_task[each.key].name
  policy_arn = aws_iam_policy.send_emails.arn
}



# SSM parameter access for services
resource "aws_iam_role_policy_attachment" "services_ssm_parameter_access" {
  for_each = local.service_names

  role       = aws_iam_role.services_task_execution[each.key].name
  policy_arn = aws_iam_policy.services_ssm_parameter_access[each.key].arn
}

resource "aws_iam_policy" "services_ssm_parameter_access" {
  for_each = local.service_names

  name = "ServiceSSMAccessPolicy_${var.project}_${each.key}_${var.env}"
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["ssm:GetParameter", "ssm:GetParameters", "ssm:GetParametersByPath"]
        Resource = ["arn:aws:ssm:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:parameter/${var.env}/${var.project}/${each.key}/*"]
      }
    ]
  })

  tags = {
    Name        = "ServiceSSMAccessPolicy_${var.project}_${each.key}_${var.env}"
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    Application = "${var.project}-${var.env}"
  }
}

resource "aws_iam_role_policy_attachment" "services_sqs_access" {
  for_each = { for k, v in local.service_names : k => v if var.sqs_enable }

  role       = aws_iam_role.services_task[each.key].name
  policy_arn = var.sqs_policy_arn
}


# S3 env files access for services. Each service is granted its own files and
# nothing else, and only a service that declares any gets a policy at all. On
# the execution role, because ECS is what reads --env-file: it fetches the files
# while it assembles the container definition, before the container runs.
# s3:GetObject is an object-level action and s3:GetBucketLocation a bucket-level
# one, so each gets its own statement on the ARNs IAM evaluates it against.
resource "aws_iam_role_policy" "services_s3_env" {
  for_each = { for k, v in local.services_env_files_s3 : k => v if length(v) > 0 }

  name = "${var.project}_${each.key}_s3_env_${var.env}"
  role = aws_iam_role.services_task_execution[each.key].name

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = ["s3:GetObject"]
        Resource = [
          for file in each.value :
          "arn:aws:s3:::${file.bucket}/${file.key}"
        ]
      },
      {
        Effect   = "Allow"
        Action   = ["s3:GetBucketLocation"]
        Resource = distinct([for file in each.value : "arn:aws:s3:::${file.bucket}"])
      }
    ]
  })
}

// create empty files if they don't exist for each env files services
resource "null_resource" "create_services_env_files" {
  for_each = {
    for pair in flatten([
      for service_name, files in local.services_env_files_s3 : [
        for file in files : {
          id     = "${file.bucket}-${file.key}"
          bucket = file.bucket
          key    = file.key
        }
      ]
    ]) : pair.id => pair
  }

  provisioner "local-exec" {
    interpreter = ["env", "-u", "NEON_API_KEY", "-u", "TF_VAR_neon_pg_credentials", "/bin/sh", "-c"]
    command     = <<-EOT
      set -e
      echo "Checking if file exists: ${each.value.bucket}/${each.value.key}"
      touch empty.tmp
      if ! aws s3api head-object --bucket ${each.value.bucket} --key ${each.value.key} 2>/dev/null; then
        aws s3api put-object --bucket ${each.value.bucket} --key ${each.value.key} --body empty.tmp
      fi
      rm -f empty.tmp
    EOT
  }

  triggers = {
    bucket = each.value.bucket
    key    = each.value.key
  }
}

# Remote exec policy for services
resource "aws_iam_role_policy" "services_ecs_exec_policy" {
  for_each = { for k, v in local.service_names : k => v if v.remote_access }

  name = "${var.project}-${each.key}-ecs-exec-policy-${var.env}"
  role = aws_iam_role.services_task[each.key].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = [
          "ssmmessages:CreateControlChannel",
          "ssmmessages:CreateDataChannel",
          "ssmmessages:OpenControlChannel",
          "ssmmessages:OpenDataChannel"
        ]
        Resource = "*"
      }
    ]
  })
}

# EventBridge read access: the buses and rules the service may describe.
# PutEvents is not here; modules/events grants it per events.produces entry.
resource "aws_iam_policy" "services_eventbridge" {
  for_each = local.service_names

  name = "EventBridgeAccess_${var.project}_${each.key}_${var.env}"
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat([
      {
        Effect = "Allow"
        Action = [
          "events:DescribeEventBus",
          "events:ListRules",
          "events:DescribeRule",
          "events:ListTargetsByRule",
          "events:ListEventBuses"
        ]
        Resource = local.eventbridge_read_resources
      }
    ], local.eventbridge_v2_read_statements)
  })

  tags = {
    Name        = "EventBridgeAccess_${var.project}_${each.key}_${var.env}"
    Environment = var.env
    Project     = var.project
    ManagedBy   = "meroku"
    Application = "${var.project}-${var.env}"
  }
}

resource "aws_iam_role_policy_attachment" "services_task_eventbridge" {
  for_each = local.service_names

  role       = aws_iam_role.services_task[each.key].name
  policy_arn = aws_iam_policy.services_eventbridge[each.key].arn
}

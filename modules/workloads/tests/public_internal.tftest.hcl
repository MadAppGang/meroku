# Check that public routing preserves VPC access without opening the service port to other sources.
# Both runs use Terraform's plan command only and apply no changes.
# Account 000000000000 is synthetic.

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
  project          = "acme"
  env              = "dev"
  vpc_id           = "vpc-00000000000000000"
  subnet_ids       = ["subnet-00000000000000001", "subnet-00000000000000002"]
  private_dns_name = "acme.internal"
  api_domain       = "api.example.com"
  github_subjects  = ["repo:acme/acme:ref:refs/heads/main"]
}

run "dual_access_via_gateway" {
  command = plan

  variables {
    enable_alb = false

    compute_pools = [
      { name = "general", instance_types = ["t3.small"], network_mode = "bridge" },
    ]
    services = [
      { name = "dual", network_access = "public_internal", container_port = 8080, host_port = 8080, docker_image = "example.com/app:1" },
      { name = "inside", network_access = "internal", container_port = 8080, host_port = 8080, docker_image = "example.com/app:1", health_check_command = ["CMD", "true"] },
      { name = "web", network_access = "public", container_port = 8080, host_port = 8080, docker_image = "example.com/app:1" },
      { name = "pool", network_access = "public_internal", runtime = "ec2", compute_pool = "general", docker_image = "example.com/app:1" },
    ]
  }

  override_resource {
    target = null_resource.build_ci_lambda
  }

  assert {
    condition = alltrue([
      for names in [keys(aws_apigatewayv2_route.services), keys(aws_apigatewayv2_integration.services), keys(aws_apigatewayv2_vpc_link.services)] :
      jsonencode(names) == jsonencode(["dual", "pool", "web"])
    ])
    error_message = "Routes, integrations and VPC Links must exist only for dual, pool and web."
  }

  assert {
    condition = (
      jsonencode(keys(aws_lb_listener_rule.services)) == jsonencode([]) &&
      length(aws_ecs_service.services["inside"].load_balancer) == 0 &&
      alltrue([for name in ["dual", "pool", "web"] : length(aws_ecs_service.services[name].load_balancer) == 0]) &&
      length(aws_ecs_service.services["pool"].network_configuration) == 0
    )
    error_message = "Listener and registration must follow public routing, including for bridge tasks without task ENIs."
  }

  assert {
    condition = (
      length(aws_security_group.services["dual"].ingress) == 2 &&
      alltrue([for r in aws_security_group.services["dual"].ingress :
        r.from_port == 8080 && r.to_port == 8080 && r.protocol == "tcp" &&
        length(r.ipv6_cidr_blocks) == 0 && length(r.prefix_list_ids) == 0
      ]) &&
      length([for r in aws_security_group.services["dual"].ingress : r if
        !r.self && length(r.security_groups) == 0 && jsonencode(r.cidr_blocks) == jsonencode(["10.0.0.0/16"])
      ]) == 1 &&
      length([for r in aws_security_group.services["dual"].ingress : r if
        length(r.cidr_blocks) == 0 && r.self && length(r.security_groups) == 0
      ]) == 1
    )
    error_message = "Only the VPC CIDR and the service group itself may reach TCP 8080; no other sources are allowed."
  }

  assert {
    condition = (
      one([for r in aws_security_group.services["dual"].ingress : r if length(r.cidr_blocks) > 0]) ==
      one(aws_security_group.services["inside"].ingress)
    )
    error_message = "The entire VPC rule, including its description, must match internal."
  }
}

run "dual_access_via_alb" {
  command = plan

  variables {
    enable_alb                 = true
    alb_arn                    = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/mock/0000000000000000"
    alb_security_group_id      = "sg-0a1b0000000000000"
    subdomains_certificate_arn = "arn:aws:acm:us-east-1:000000000000:certificate/00000000-0000-0000-0000-000000000000"
    domain_zone_id             = "Z00000000000000000000"

    compute_pools = [
      { name = "general", instance_types = ["t3.small"], network_mode = "bridge" },
    ]
    services = [
      { name = "dual", network_access = "public_internal", container_port = 8080, host_port = 8080, docker_image = "example.com/app:1" },
      { name = "inside", network_access = "internal", container_port = 8080, host_port = 8080, docker_image = "example.com/app:1", health_check_command = ["CMD", "true"] },
      { name = "web", network_access = "public", container_port = 8080, host_port = 8080, docker_image = "example.com/app:1" },
      { name = "pool", network_access = "public_internal", runtime = "ec2", compute_pool = "general", docker_image = "example.com/app:1" },
    ]
  }

  override_resource {
    target = null_resource.build_ci_lambda
  }

  assert {
    condition = alltrue([
      for names in [keys(aws_apigatewayv2_route.services), keys(aws_apigatewayv2_integration.services), keys(aws_apigatewayv2_vpc_link.services)] :
      jsonencode(names) == jsonencode([])
    ])
    error_message = "Routes, integrations and VPC Links must all be absent."
  }

  assert {
    condition = (
      jsonencode(keys(aws_lb_listener_rule.services)) == jsonencode(["dual", "pool", "web"]) &&
      length(aws_ecs_service.services["inside"].load_balancer) == 0 &&
      alltrue([for name in ["dual", "pool", "web"] : length(aws_ecs_service.services[name].load_balancer) == 1]) &&
      length(aws_ecs_service.services["pool"].network_configuration) == 0
    )
    error_message = "Listener and registration must follow public routing, including for bridge tasks without task ENIs."
  }

  assert {
    condition = (
      jsonencode(flatten([for c in aws_lb_listener_rule.services["dual"].condition : [for p in c.path_pattern : tolist(p.values)]])) == jsonencode(["/dual/*"]) &&
      one(aws_ecs_service.services["dual"].load_balancer).container_port == 8080
    )
    error_message = "The listener must match /dual/* and ECS must register port 8080."
  }

  assert {
    condition = alltrue([for name in ["inside", "dual"] :
      contains(keys(aws_lb_target_group.services), name) &&
      contains(keys(aws_service_discovery_service.services), name)
    ])
    error_message = "Internal and dual services both need target groups and internal DNS."
  }

  assert {
    condition = (
      length(aws_security_group.services["dual"].ingress) == 2 &&
      alltrue([for r in aws_security_group.services["dual"].ingress :
        r.from_port == 8080 && r.to_port == 8080 && r.protocol == "tcp" &&
        length(r.ipv6_cidr_blocks) == 0 && length(r.prefix_list_ids) == 0
      ]) &&
      length([for r in aws_security_group.services["dual"].ingress : r if
        !r.self && length(r.security_groups) == 0 && jsonencode(r.cidr_blocks) == jsonencode(["10.0.0.0/16"])
      ]) == 1 &&
      length([for r in aws_security_group.services["dual"].ingress : r if
        length(r.cidr_blocks) == 0 && !r.self && jsonencode(r.security_groups) == jsonencode([var.alb_security_group_id])
      ]) == 1
    )
    error_message = "Only the VPC CIDR and the ALB group may reach TCP 8080; no other sources are allowed."
  }

  assert {
    condition = (
      one([for r in aws_security_group.services["dual"].ingress : r if length(r.cidr_blocks) > 0]) ==
      one(aws_security_group.services["inside"].ingress)
    )
    error_message = "The entire VPC rule, including its description, must match internal."
  }
}

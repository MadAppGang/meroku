# ALB settings

Four optional keys tune how the API is reached. Every one defaults to what meroku has
always done. An environment that sets none of them generates the same `main.tf` as
before and plans no change. None of them needs a schema migration.

```yaml
alb:
  enabled: true
  ssl_policy: ELBSecurityPolicy-TLS13-1-2-2021-06   # default ELBSecurityPolicy-2016-08
  deregistration_delay: 30                          # seconds, 0-3600, default 300
  remove_api_gateway: true                          # default false

workload:
  backend_health_check_grace_period: 120            # seconds, default 0 (not set)
```

Absent keys render nothing into `env/<env>/main.tf`. The defaults live once, in the
`modules/workloads` variables. An explicit `0` or `false` is rendered as given.

| YAML key | Module variable | Default | What it sets |
|---|---|---|---|
| `alb.ssl_policy` | `alb_ssl_policy` | `ELBSecurityPolicy-2016-08` | `ssl_policy` of the HTTPS listener (`aws_lb_listener.https`) |
| `alb.deregistration_delay` | `alb_deregistration_delay` | `300` | `deregistration_delay` of every ALB target group: backend, backend_instance, services, services_instance |
| `workload.backend_health_check_grace_period` | `backend_health_check_grace_period` | `0` | `health_check_grace_period_seconds` of `aws_ecs_service.backend`, only while the ALB is on and the value is above 0; otherwise null |
| `alb.remove_api_gateway` | `remove_api_gateway` | `false` | The API Gateway resources below are not created, with the ALB on or off |

The first three change existing resources in place. `remove_api_gateway` deletes the
resources listed below.

## `ssl_policy`

An ELB security policy name, for example `ELBSecurityPolicy-TLS13-1-2-2021-06`.
`meroku generate` refuses anything that is not letters, digits and dashes. AWS checks
that the name exists at apply time.

## `deregistration_delay`

How long a target group keeps sending in-flight requests to a target that is being
deregistered, in seconds, 0 to 3600. A lower value makes rolling deploys finish faster;
a value lower than your longest request cuts that request off.

## `backend_health_check_grace_period`

How long ECS ignores failing ALB health checks on a newly started backend task. Set it
when the backend takes longer to become healthy than the target group's health check
allows, or ECS stops the task before it is ready.

**Set it in the same change that turns the ALB on.** Adding the load balancer to the
backend service starts a new deployment, and a slow-starting backend with no grace
period can be killed by the first failing health checks.

With the ALB off there is no load-balancer health check, so the value is ignored and
not refused. It can be set before `alb.enabled` is turned on.

## `remove_api_gateway`

With `remove_api_gateway: true`, whether the ALB is on or off, these are not created:

- `aws_apigatewayv2_api.api_gateway` (the execute-api URL)
- `aws_apigatewayv2_stage.backend`
- `aws_cloudwatch_log_group.api_gateway_logs` (API Gateway access logs)
- `aws_apigatewayv2_vpc_link.backend`, the backend's integration and route
- every service's API Gateway VPC Link, integration and route
- the gateway's custom domain name and its mapping

These stay, so that a gateway of the project's own can reach the backend:

- the backend's Cloud Map service, and the backend service's `service_registries`
- the backend security group, which accepts the container port from inside the VPC
- the `modules/workloads` outputs `backend_cloud_map_arn` and
  `backend_workload.security_group_id`

### With the load balancer off

With `remove_api_gateway: true` and `alb.enabled` not true, meroku creates neither an
API Gateway nor a load balancer. **The API has no public address from meroku.** Use this
only when the project has a gateway of its own.

**An environment that has `remove_api_gateway: true` and turns the load balancer off
loses its API address with the next deploy.** The load balancer is deleted and no API
Gateway takes over. To go back to API Gateway, remove `remove_api_gateway` in the same
change.

`meroku generate`, the web UI and the terminal UI's deploy show the warning
`api_no_public_address` for as long as both are off. It does not stop the deploy.

With `domain.enabled: true` and no `api_domain_prefix`, the zone and the certificates are
still created, and a gateway of the project's own can use them
(`local.bridge.domain_zone_id`, `local.bridge.api_certificate_arn`).

### A gateway of the project's own

Put it in `custom/terraform/<env>/`, for example `custom/terraform/dev/gateway.tf`:

```hcl
resource "aws_apigatewayv2_api" "own" {
  name          = "myapp-own-dev"
  protocol_type = "HTTP"
}

resource "aws_apigatewayv2_vpc_link" "own" {
  name               = "myapp-own-dev"
  subnet_ids         = local.bridge.subnet_ids
  security_group_ids = [module.workloads.backend_workload.security_group_id]
}

resource "aws_apigatewayv2_integration" "backend" {
  api_id             = aws_apigatewayv2_api.own.id
  integration_type   = "HTTP_PROXY"
  integration_method = "ANY"
  integration_uri    = local.bridge.backend_cloud_map_arn
  connection_type    = "VPC_LINK"
  connection_id      = aws_apigatewayv2_vpc_link.own.id
}

resource "aws_apigatewayv2_route" "backend" {
  api_id    = aws_apigatewayv2_api.own.id
  route_key = "$default"
  target    = "integrations/${aws_apigatewayv2_integration.backend.id}"
}

resource "aws_apigatewayv2_stage" "own" {
  api_id      = aws_apigatewayv2_api.own.id
  name        = "$default"
  auto_deploy = true
}
```

### Refused at `meroku generate`

| Situation | Why | Fix |
|---|---|---|
| A service has `network_access: full_open` | full_open always has an API Gateway route | ALB on: `network_access: public`, which serves it from the ALB, or `public_internal` if other services also call it directly. ALB off: `internal` or `none` |
| ALB off, and a service has `network_access: public` or none set (public is the default) | Nothing serves it | `network_access: internal` or `none`, or turn the ALB on |
| ALB off, and a service has `network_access: public_internal` | Nothing makes it public | `network_access: internal`, which keeps the calls from inside the VPC, or turn the ALB on |
| An `extensions.sns_topics[]` entry has `webhooks` | The webhooks are delivered to the API Gateway URL | Remove the webhooks, or keep the gateway |
| ALB off, `domain.enabled: true` and `domain.api_domain_prefix` is set | The prefix makes meroku create the API's address, and nothing answers there | Remove `api_domain_prefix`, or turn the ALB on |
| ALB off, and an `amplify_apps[].custom_rules` entry has `workload` | The rule proxies to the API's public address | Set `target` to the URL of the project's own gateway, or turn the ALB on |

A value that is not `true` or `false` is refused too. With `remove_api_gateway: true` the same
holds for `alb.enabled`, for example a quoted `"false"`.

Disabled services (`enabled: false`) are not checked. The rules live in
`app/alb_settings.go` (`validateALBSettingsConfigMap`) and, for the Amplify rules,
`app/amplify_rewrites.go`. Both are called from `preprocessEnvMap`.

Every service that existed before schema v30 was pinned to `full_open` by the v30
migration, so most older environments must first move their services to `public` (ALB on)
or `internal` (ALB off). With `public`, that change narrows each service's security group from the internet to the ALB's
security group. A service that other workloads call directly at its container port needs
`public_internal` instead of `public`, which also admits the VPC's range. Apply the change on its
own, before turning on `remove_api_gateway`.

### What becomes empty

With the gateway removed:

- the `api_gateway_endpoint` and `api_gateway_id` outputs of `modules/workloads` are `""`;
- so are the env outputs built from them, and `api_gateway_id` in the bridge passed to
  custom modules (`app/deploy.go`).

Anything that used the execute-api URL must be moved first: an external client, a custom
module, or a webhook configured outside meroku.

- **ALB on:** move it to `api_domain`, which the load balancer serves.
- **ALB off:** meroku serves no name. Move it to the project's own gateway.

In both cases, Terraform code that needs an API id has to use an API of the project's own. A
domain name does not replace an id.

### It is destructive and not cleanly reversible

Turning `remove_api_gateway` on deletes the execute-api URL, the stage and the access
log group with its logs. Deleting a VPC Link can take several minutes.

Turning it back off creates a **new** API with a **new** id and execute-api URL. The
old URL does not come back.

## The api_domain record during the switch

This section is about a switch between API Gateway and the load balancer, where one of
them serves `api_domain` before and after. With the ALB on that needs `domain.enabled`,
with API Gateway also `domain.api_domain_prefix`.

`api_domain` is then served by one Route 53 record, `aws_route53_record.backend` in
`modules/workloads/domain.tf`, in both ingress modes. Only its alias target differs:
API Gateway's custom domain with the ALB off, the ALB with it on. Flipping
`alb.enabled` is therefore one in-place UPSERT of that record, and the name keeps
resolving throughout.

Before this, each mode had its own record (`aws_route53_record.alb_alias` in `alb.tf`
for the ALB), and the switch deleted one record and created the other. The name did
not resolve between the two calls.

During the switch from API Gateway to the ALB, Terraform may delete the API Gateway
custom domain before it updates the record. For those seconds the record still
exists but points at a domain that no longer answers. This is a short window of
errors, not a name that fails to resolve.

With `remove_api_gateway: true`, turning the ALB off deletes the record instead, because
nothing is left to serve the name. Move clients to the project's own gateway before that
deploy.

## Address changes and `moved` blocks

These resources gained `count`, and `moved` blocks keep every environment's existing
objects, so upgrading meroku plans no change:

| From | To |
|---|---|
| `aws_route53_record.alb_alias` | `aws_route53_record.backend` |
| `aws_apigatewayv2_api.api_gateway` | `aws_apigatewayv2_api.api_gateway[0]` |
| `aws_apigatewayv2_vpc_link.backend` | `aws_apigatewayv2_vpc_link.backend[0]` |
| `aws_cloudwatch_log_group.api_gateway_logs` | `aws_cloudwatch_log_group.api_gateway_logs[0]` |
| `aws_apigatewayv2_stage.backend` | `aws_apigatewayv2_stage.backend[0]` |

The blocks must stay for as long as any environment may still hold the old address.
A plan after upgrading shows "has moved to" for each, and no change.

# Service network access

`services[].network_access` decides who may open a connection to a service's
container port. Added in schema v30.

```yaml
services:
  - name: web
    network_access: public      # default
  - name: magento-bridge
    network_access: internal
    # The image is oven/bun:*-slim, which has no wget or curl, so the probe
    # uses the runtime that is already there. See "Health check" below.
    health_check_command: ["CMD", "bun", "--eval", "await fetch('http://127.0.0.1:8080/health/live').then(r => process.exit(r.ok ? 0 : 1))"]
  - name: worker
    network_access: none
  - name: catalog
    network_access: public_internal
```

## The five values

| Value | Reachable from | ALB listener rule, `load_balancer` | API Gateway route, integration, VPC Link | Security group ingress on the container port |
|---|---|---|---|---|
| `public` *(default)* | the project's front door only | if `enable_alb` | if `enable_alb` is off | the ALB's security group, or the service's own group (`self`, which is what the VPC Link carries) |
| `internal` | inside the VPC only | no | no | the VPC CIDR |
| `full_open` | front door, and the task's public IP directly | if `enable_alb` | always | `0.0.0.0/0` and `::/0` |
| `none` | nobody | no | no | none |
| `public_internal` | the project's front door, and inside the VPC directly | if `enable_alb` | if `enable_alb` is off | two rules: the one `public` has and the one `internal` has |

The ALB target group is not in the table: it exists for every service while
`enable_alb` is on, whatever the value. Only the listener rule and the
service's `load_balancer` block follow the value, and they are what put a
service on the ALB. A target group with no listener rule receives no traffic.
See "Why the target group stays" below.

The decisions are made in three locals in `modules/workloads/services.tf`:
`service_on_alb`, `service_on_api_gateway` and `service_ingress_rules`. The
`public` and `internal` rules are defined once, in `service_ingress_public` and
`service_ingress_internal`, and `public_internal` is both lists joined.

**What no value changes:** the egress rule (all outbound open) and
`assign_public_ip`. With `egress_strategy: public_ip` there is no NAT gateway,
and the public IP is how a task pulls its image from ECR and reaches SSM,
CloudWatch Logs and anything else outside the VPC. Security groups are stateful,
so replies to the task's own outbound connections arrive without an ingress
rule, including under `none`.

## When to use `public_internal`

Use it for a service that is called from the internet and is also called by other
workloads in the VPC at its internal name and container port. The internet
reaches it only through the front door: no rule of the service holds `0.0.0.0/0`
or `::/0`, so the task's public IP does not answer on the container port.

**The whole VPC range reaches the container port, not only your services.** The
rule admits the VPC's primary CIDR, so anything with an address in it can connect:
every ECS task, a bastion, a Lambda attached to the VPC. Those calls do not pass
the ALB or API Gateway, so whatever only the front door enforces does not apply to
them: TLS, access logs, a WAF or an authorizer that you added there. The service
must check a caller's identity itself if that matters. A direct caller can also
send any header that the front door normally sets, for example `X-Forwarded-For`
or an identity header, so the service must not trust such a header by itself.

With `use_default_vpc: true` the range is the one of the account's default VPC.
Other environments and unrelated workloads placed in that VPC can connect too.

Choose `public` instead when:

- no other workload calls the service directly, or
- the other workloads can call it through the API address, or
- every request must pass the front door. Exception: on an EC2 pool in `bridge`
  network mode, the pool's instance security group admits the VPC range whatever
  the value, so `public` does not force requests through the front door there. For
  that, run the service on Fargate or on a pool with `network_mode: awsvpc`.

Choose `internal` when nothing on the internet calls the service.

A `public_internal` service without a `health_check_command` gets no
configuration warning, the same as a `public` one. With the ALB on, the target
group checks it. With the ALB off, nothing checks it unless you set
`health_check_command`.

## Making an `internal` service public too

Change `network_access: internal` to `public_internal`.

### Before you apply

- **With the ALB on, the service must answer `200` on `/health/live`** on its
  container port. An `internal` service never needed that. The target group checks
  the path every 30 seconds and marks the task unhealthy after 10 failures in a
  row. ECS then stops that task and starts another one, and repeats this for as
  long as the check fails.
- **The path differs between the two front doors.** The ALB forwards the path
  unchanged, so the service receives `/<service>/...`. API Gateway removes the
  `/<service>` prefix. A direct call inside the VPC has whatever path the caller sends.
  The front doors route only paths under `/<service>/` to the service. A request for
  `/<service>` with nothing after it does not reach the service: the ALB sends it to the
  backend, and API Gateway has no service route for it.
- **There is no grace period for services.** The setting
  `backend_health_check_grace_period` is for the backend only. A service that needs
  longer than those 10 checks to start is stopped before it is ready.
- **An existing Amplify rewrite can start to be refused.** The service now owns
  `/<service>/...` on the front door. An `amplify_apps[].custom_rules` entry with
  `workload: backend` whose target path is under `/<service>` would reach the
  service and not the backend, so `meroku generate` refuses it. Name the service as
  the workload, or set another `path`. See [Amplify](./amplify.md).
- **`alb.remove_api_gateway: true` with the ALB off is refused**, because then
  nothing makes the service public. See [ALB settings](./ALB_SETTINGS.md).

### What the plan shows

With the ALB on:

- `aws_lb_listener_rule.services["<name>"]`: created, for `/<name>/*`.
- `aws_ecs_service.services["<name>"]`: updated in place, `load_balancer` added.
  This starts a rolling deployment.
- `aws_security_group.services["<name>"]`: updated in place. It gains the rule for
  the ALB's security group. The VPC rule is the same in both values, so it does not
  change.
- The target group and the internal DNS name: no change.

With the ALB off:

- `aws_apigatewayv2_vpc_link`, `_integration` and `_route` for the service:
  created.
- `aws_security_group.services["<name>"]`: updated in place. It gains the rule for
  its own group, which the VPC Link carries.
- `aws_ecs_service.services["<name>"]`: no change.

Nothing in either list is replaced. If the plan says `must be replaced` for the
service, do not apply it.

ECS refuses a service whose target group is not attached to a load balancer yet,
and the listener rule that attaches it is created in the same apply. The AWS
provider (read at v6.47.0) retries that error for up to 4 minutes, so the module sets
no order between the two.

Changing back to `internal` plans the reverse: the listener rule or the API Gateway
resources are destroyed, `load_balancer` is removed in place, and the VPC rule stays.

## Why `internal` removes the API Gateway route

Before v30 every service had an API Gateway route (`ANY /<service>/{proxy+}`),
in ALB projects as well, and the `execute-api` URL is public. The route reaches
the task through a VPC Link whose network interfaces sit inside the VPC and
carry the service's own security group. A security group narrowed to the VPC
CIDR therefore still admits it. Without removing the route,
`https://<api-id>.execute-api.<region>.amazonaws.com/<service>/` would have
stayed open to the internet. The same reasoning applies to the ALB, whose nodes
are also inside the VPC.

## Why ingress is an attribute, not blocks

`ingress` on `aws_security_group` is optional and computed. A resource with
zero `ingress {}` blocks means "ingress not managed", so the rules already on
the group stay. Moving a `full_open` service to `none` would have planned no
change and left `0.0.0.0/0` open. The module writes `ingress = [...]` as an
attribute, where `[]` removes every rule. `tests/network_access.tftest.hcl`
asserts that `none` plans a known, empty set.

## Health check

ECS runs a container health check inside the container. Before v30 the only
health check was the ALB target group's (`/health/live`). An `internal` or
`none` service is not registered in a target group, so without
`health_check_command` ECS replaces a task only when its process exits. A task
that is running but hung stays in service.

`health_check_command` takes one of two forms:

```yaml
# A shell command. Runs through the container's /bin/sh.
health_check_command: "curl -f http://localhost:3000/health/live || exit 1"

# A program run directly, with no shell. The only option for images that have
# no /bin/sh (distroless, scratch).
health_check_command: ["CMD", "/app/healthcheck", "--port", "3000"]
```

The list is the AWS ECS form (`healthCheck.command` in the task definition,
copied from Docker's `HEALTHCHECK`): its first element is `CMD` (run the
program directly) or `CMD-SHELL` (run one string through the shell). meroku
turns the string form into `["CMD-SHELL", "<string>"]` before rendering
(`app/health_check_command.go`), so the Terraform module always receives a
list. A list that does not start with `CMD` or `CMD-SHELL` is refused at
generate time, naming the service; ECS would otherwise reject it partway
through the apply. The YAML keeps the form you wrote when meroku saves it.

### Check that the tool is in the image

Slim and distroless base images usually have no `wget` or `curl`:
`oven/bun:*-slim`, `node:*-slim`, `python:*-slim`, `gcr.io/distroless/*` and
`scratch` among them. Check before you write the command:

```bash
docker run --rm --entrypoint sh <image> -c 'command -v wget curl'
```

If neither is there, probe with the runtime the image already runs. Use the
list form, so no shell is needed:

```yaml
# Bun
health_check_command: ["CMD", "bun", "--eval", "await fetch('http://127.0.0.1:8080/health/live').then(r => process.exit(r.ok ? 0 : 1))"]
# Node 18+
health_check_command: ["CMD", "node", "-e", "fetch('http://127.0.0.1:3000/health/live').then(r => process.exit(r.ok ? 0 : 1), () => process.exit(1))"]
# Python
health_check_command: ["CMD", "python", "-c", "import urllib.request,sys; sys.exit(0 if urllib.request.urlopen('http://127.0.0.1:8000/health/live', timeout=4).status == 200 else 1)"]
```

If the Dockerfile already has a `HEALTHCHECK`, copy its command: ECS ignores
the Dockerfile's `HEALTHCHECK`, but the command in it is known to work in that
image.

meroku never invents the command, because the tool it calls must exist in the
image: a check whose tool is missing fails on every probe, and ECS replaces the
task in a loop. An `internal` or `none` service without one gets the
configuration warning `service_no_health_check` (item kind `service`, the
service's name). `meroku generate` prints it and continues. The web UI paints
the service's node in the warning colour, with the text and a link to this
section in the sidebar. A TUI deploy shows it on the warnings screen before
anything runs, with "Cancel and fix" and "Proceed anyway". A `public`,
`public_internal` or `full_open` service, or one with any non-empty
`health_check_command`, gets none. See
[Configuration warnings](./CONFIG_WARNINGS.md). When set, it renders as
`healthCheck` with interval 30s, timeout 5s, 3 retries and a 60s start period.
When empty, no `healthCheck` key is rendered and the task definition is
unchanged.

`aws_ecs_service.services` ignores `task_definition` changes (CI owns the
running revision), so a new health check reaches the running service on the
next deploy, not on the `terraform apply` that registers it.

## Upgrading: the v30 migration

First bring the project's `infrastructure/` to the same version as the binary:
`meroku update`. Older modules do not declare `network_access`, and
Terraform drops undeclared fields silently, so the plan would show no change.
Since v4.10.2 `meroku generate` refuses to run against an older
`infrastructure/`.

An absent value renders as `public`. Every service that existed before v30
behaved like `full_open`, so the v30 migration writes `network_access:
full_open` onto each existing service. An untouched environment plans no
change. The owner tightens a service by changing the value.

`full_open` is the pre-v30 ingress rule with every field stated
(`description = ""`, `prefix_list_ids = []`, `security_groups = []`,
`self = false`), which is what AWS reads back for a rule that never set them.
Confirm the first real environment you migrate plans 0 to change.

## What a change from `full_open` plans

Moving a service from `full_open` to `internal`:

- `aws_security_group.services["<name>"]`: updated in place (ingress rule
  replaced).
- `aws_lb_listener_rule.services["<name>"]`: destroyed.
- `aws_lb_target_group.services["<name>"]`: no change. It stays while
  `enable_alb` is on. A service on an EC2 pool in `bridge` network mode uses
  `aws_lb_target_group.services_instance["<name>"]` (target type `instance`)
  instead, and it stays the same way.
- `aws_ecs_service.services["<name>"]`: `load_balancer` removed. Under the
  pinned provider (`~> 6.47`) this is an in-place `UpdateService`, which
  triggers a rolling deployment. Check the plan says `update in-place` and not
  `must be replaced` before applying.
- `aws_apigatewayv2_route`, `_integration` and `_vpc_link` for the service:
  destroyed.

After the apply, ECS starts the new task, then deregisters the old one from the
target group and stops it by itself, about 1-2 minutes after the new task is
running. The target group has no listener rule, so the old target's state is
`unused` and deregistration does not wait the 300 s deregistration delay.

Listener rule priorities are computed over all service names, so removing one
service from the ALB leaves a gap and does not renumber the others.

### Why the target group stays

meroku v4.10.0 to v4.10.3 deleted the target group in the same apply that
moved a service to `internal` or `none`. Terraform deleted it before the
`UpdateService` that removes `load_balancer`, because the service's stored
state lists the target group as a dependency, and Terraform orders the update
of a resource after the destroy of its dependencies. ECS then could not
deregister the old task from a target group that no longer existed, and never
stopped it: the old deployment stayed at `desired 0, running 1`, the old task
at `desiredStatus RUNNING`, and ECS logged no event (MTL-359).

The module now keeps the target group for every service while `enable_alb` is
on. Only the listener rule and the `load_balancer` block follow
`network_access`.

An environment that already moved a service to `internal` or `none` on
v4.10.0 to v4.10.3 gets a one-time plan that creates an empty target group for
that service. It is a create only: nothing is destroyed or replaced, and the
new group has no listener rule, so nothing is exposed.

If you are still on v4.10.0 to v4.10.3 modules and the old task is stuck,
stop it. The new task is already serving:

```bash
aws ecs list-tasks --cluster <project>_cluster_<env> --service-name <project>_service_<name>_<env>
aws ecs stop-task  --cluster <project>_cluster_<env> --task <old-task-arn> --reason "drain after leaving ALB"
```

ECS then logs `deregistered 1 targets`, and the deployment reaches a steady
state about 2.5 minutes later. The old task stops with `stopCode
UserInitiated`.

Remaining limitation: turning `enable_alb` off while services are running
deletes every target group, the listener rule and every `load_balancer` block
in one apply. That is expected to strand the old tasks in the same way. It has
not been verified.

## Limitations

- Services on an EC2 pool in `bridge` network mode have no task-level security
  group; their traffic is governed by the pool's instance security group. For
  them, `network_access` only controls the ALB and API Gateway wiring. The
  instance group admits the whole VPC range on the dynamic host ports whatever the
  value, so there `public` and `public_internal` give the same access.
- The VPC rule of `internal` and `public_internal` holds the VPC's primary CIDR.
  Callers in a secondary range of the VPC are not admitted.
- The backend (`workload`) is not covered. It keeps its own security group
  (VPC CIDR plus the ALB).
- There is no field for extra CIDRs (an office IP, a partner network). If that
  is needed, add a separate optional list and keep `network_access` a single
  choice.
- Reaching an `internal` service from another VPC needs routing (peering,
  Transit Gateway, VPC Lattice) that meroku does not create.

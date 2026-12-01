# CloudWatch log retention

An env YAML can set how many days CloudWatch Logs keeps the logs of the log groups meroku
creates. Every key is optional. An environment that sets none generates the same `main.tf` as
before and plans no change. No schema migration.

```yaml
# Every log group meroku creates in this env.
log_retention_days: 90

workload:
  backend_log_retention_days: 365      # backend log group only

services:
  - name: api
    log_retention_days: 30             # this service's log group only
  - name: worker                       # no override: 90

scheduled_tasks:
  - name: cleanup
    schedule: rate(1 day)
    log_retention_days: 14             # this task's log group only

event_processor_tasks:
  - name: orders
    log_retention_days: 180            # this task's log group only
```

## Keys

| Key | Sets |
|---|---|
| `log_retention_days` (top level) | all nine log groups in the table below |
| `workload.backend_log_retention_days` | the backend log group |
| `services[].log_retention_days` | that service's log group |
| `scheduled_tasks[].log_retention_days` | that task's log group |
| `event_processor_tasks[].log_retention_days` | that task's log group |

An override works without the top-level key: `services[].log_retention_days: 30` alone
gives that service 30 days and leaves every other log group on its built-in value.

## Precedence

For each log group, the first value that is set wins:

1. the workload's own override (backend, services, scheduled tasks and event tasks only);
2. the top-level `log_retention_days`;
3. the log group's built-in value.

The rule is applied in Terraform, at each log group, as
`coalesce(override, log_retention_days, built-in)`.

| Log group | Module and resource | Override key | Built-in |
|---|---|---|---|
| Backend | `modules/workloads` `aws_cloudwatch_log_group.backend` | `workload.backend_log_retention_days` | 7 |
| Service | `modules/workloads` `aws_cloudwatch_log_group.services` | `services[].log_retention_days` | 7 |
| Scheduled task | `modules/ecs_task` `aws_cloudwatch_log_group.task` | `scheduled_tasks[].log_retention_days` | 7 |
| Event task | `modules/event_bridge_task` `aws_cloudwatch_log_group.task` | `event_processor_tasks[].log_retention_days` | 7 |
| CI Lambda | `modules/workloads` `aws_cloudwatch_log_group.lambda_deploy` | none | 7 |
| ADOT collector (X-Ray) | `modules/workloads` `aws_cloudwatch_log_group.adot_collector` | none | 7 |
| pgAdmin | `modules/workloads` `aws_cloudwatch_log_group.pgadmin` | none | 1 |
| API Gateway | `modules/workloads` `aws_cloudwatch_log_group.api_gateway_logs` | none | 30 |
| GitHub runner | `modules/github_runners` `aws_cloudwatch_log_group.runner` | none | 7 |

The top-level key can also lower a value: `log_retention_days: 7` takes the API Gateway
group from 30 days to 7.

Not covered: log groups that AWS creates by itself, such as the AppSync authorizer
Lambda's group (`modules/appsync/auth_lambda.tf`) and the `aws/spans` group of X-Ray
Transaction Search.

## Allowed values

A YAML integer, one of the periods CloudWatch Logs accepts, in days:

```
1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653
```

`0` is refused. The AWS provider uses `0` for "no retention policy", which keeps logs
forever and makes the storage bill grow without limit. 3653 days (10 years) is the
longest period offered.

A float (`90.0`), a quoted number (`"90"`), a boolean, a list or a map is refused. Write
the number unquoted.

`workload.log_retention_days` is refused. The backend's key is
`workload.backend_log_retention_days`.

## Errors

`meroku generate` checks every key before it writes anything (`validateLogRetentionMap` in
`app/log_retention.go`) and exits 1 on the first wrong value. Disabled services and tasks
are checked too. The web UI shows the same message as a configuration error.

```
invalid configuration in dev.yaml:

services["api"].log_retention_days is 91; it must be one of the retention periods CloudWatch Logs accepts, in days: 1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653.

See ai_docs/LOG_RETENTION.md.
```

```
log_retention_days must be a whole number of days, got "90" (string); write it unquoted. ...
```

The Terraform modules repeat the same set as variable validations, so a module used
directly refuses a wrong value at plan.

## What a change does

- Changing a value updates the log group in place. Nothing is replaced.
- Lowering a value makes CloudWatch delete log events older than the new period.
- A longer period stores more logs and costs more: CloudWatch Logs bills stored data per GB-month.

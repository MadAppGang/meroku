# Removing the deploy function

**With `remove_deploy_function: true` an apply rolls nothing out to a service that already
runs.** ECS services ignore a new task definition in Terraform. The deploy function is what
rolls it out. Without the function an apply registers the new revision, and the running
service keeps the old one, with its old image, variables and secrets. The project's own
pipeline has to roll it out.

A service that the apply creates does start, with its configured number of tasks.

```yaml
remove_deploy_function: true   # default false
```

An absent key renders nothing, and the function is created as before. The key needs no
schema migration.

It differs from `auto_deploy: false`, which keeps the function for manual deploys and
notifications.

## What it removes

- the function (`<project>_ci_lambda_<env>`) and its build. The apply then needs no Go toolchain
- its role, policies and log group
- its EventBridge rules: image pushes, SSM parameters, S3 env files, ECS state changes
  and manual deploy events
- the call that rolls out a new revision at the end of an apply

A `DEPLOY` or `SERVICE_DEPLOY` event sent by a workflow then has no receiver.

**Turning it on in a deployed environment deletes the function and its logs.** Turning it
off again creates a new function with an empty log group.

Forwarding this registry's image pushes to other environments
(`ecr_trusted_accounts[].forward_image_events`) is not part of the function and stays.

Selecting another environment's registry in the web UI leaves out `ecr_image_events` here and
`forward_image_events` there while this key is on, because nothing would read the events.
Only new flags are left out. A `forward_image_events: true` that is already in the other
environment's YAML stays: remove it there by hand, unless another environment in the same
account and region still needs it.

## What generate refuses

These settings only have an effect through the function. `meroku generate` refuses each
one while `remove_deploy_function` is true, and names all of them in one message:

| Setting | Fix |
|---|---|
| `auto_deploy: true` | Set it to `false` |
| `workload.backend_auto_deploy: true` | Set it to `false` |
| `services[<name>].auto_deploy: true` | Set it to `false` |
| `scheduled_tasks[<name>].auto_deploy: true` | Set it to `false` |
| `workload.slack_webhook` is not empty | Remove it |
| `ecr_image_events: true` | Set it to `false` |

Services and tasks with `enabled: false` are not checked. A value of
`remove_deploy_function` that is not `true` or `false` is refused. The rules are in
`app/deploy_function.go` (`validateDeployFunctionConfigMap`).

## Rolling out from the pipeline

Run this after an apply, and after pushing an image under the tag the task definition
uses. It starts the newest revision of the backend of a project `myapp` in `dev`:

```bash
aws ecs update-service \
  --cluster myapp_cluster_dev \
  --service myapp_service_dev \
  --task-definition myapp_service_dev \
  --force-new-deployment

aws ecs wait services-stable --cluster myapp_cluster_dev --services myapp_service_dev
```

For a service named `api`, the service and the task definition are both
`myapp_service_api_dev`. `--task-definition` without a revision number means the newest
one; without that option the service keeps the revision it has. A pipeline that gives
every image its own tag registers a revision with that tag first
(`aws ecs register-task-definition`), then runs the same command.

The GitHub Actions role meroku creates (`workload.enable_github_oidc: true`) allows these
calls.

Scheduled tasks need no rollout after an apply: each run starts the newest revision.

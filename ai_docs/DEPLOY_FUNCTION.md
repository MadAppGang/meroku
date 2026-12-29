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

The examples use the backend of a project `myapp` in `dev`. For a service named `api`, the
service, its task definition and its container are all named `myapp_service_api_dev`.

### A new image

Put the image into a copy of the revision that runs now, and roll out exactly that copy. The
workflow examples in the web UI do the same. `IMAGE` is the image with its tag:

```bash
RUNNING=$(aws ecs describe-services \
  --cluster myapp_cluster_dev \
  --services myapp_service_dev \
  --region us-east-1 \
  --query 'services[0].taskDefinition' --output text)
# A copy of the revision that runs now, with the new image
aws ecs describe-task-definition \
  --task-definition "$RUNNING" \
  --region us-east-1 \
  --query taskDefinition --output json > running.json
jq --arg image "$IMAGE" '
  def repository: split("@")[0] | sub(":[^/:]*$"; "");
  def outdated: select((.image | repository) == ($image | repository));
  if any(.containerDefinitions[]; outdated) then
    (.containerDefinitions[] | outdated).image = $image
  else
    error("no container uses the repository of " + $image)
  end
  | del(.taskDefinitionArn, .revision, .status, .requiresAttributes,
        .compatibilities, .registeredAt, .registeredBy, .deregisteredAt,
        .deleteRequestedAt)
' running.json > next.json
NEXT=$(aws ecs register-task-definition \
  --cli-input-json file://next.json \
  --region us-east-1 \
  --query taskDefinition.taskDefinitionArn --output text)
aws ecs update-service \
  --cluster myapp_cluster_dev \
  --service myapp_service_dev \
  --task-definition "$NEXT" \
  --region us-east-1

aws ecs wait services-stable \
  --cluster myapp_cluster_dev \
  --services myapp_service_dev \
  --region us-east-1
```

Each command needs the result of the one before, so stop at the first error (`set -e` in a
script; GitHub Actions does that itself). The commands also stop when no container of the
service uses the repository of `IMAGE`: they replace the version of an image, not its source.

After a manual rollback this keeps the revision you rolled back to and changes only its image.
Do not pass the bare name `myapp_service_dev` here: it means the newest revision, which can be
the one you rolled back from.

A copy does not have the settings of an apply that was not rolled out yet, and it has no tags.

### After an apply

Run this right after an apply that changed the task definition:

```bash
aws ecs update-service \
  --cluster myapp_cluster_dev \
  --service myapp_service_dev \
  --task-definition myapp_service_dev \
  --force-new-deployment \
  --region us-east-1
```

**It starts the newest revision, even one you rolled back from.** Right after such an apply the
newest revision is the one the apply registered. After a later image push it is the copy from
above, without the new settings. To choose a revision yourself, add its number:
`myapp_service_dev:18`.

The GitHub Actions role meroku creates (`workload.enable_github_oidc: true`) allows these
calls. The exception is a service whose role name `<project>_service_<name>_task_execution_<env>`
is over 64 characters: meroku shortens it, and `iam:PassRole` does not cover the short name.
Registering a revision for such a service needs a role of your own.

Scheduled tasks need no rollout after an apply: each run starts the newest revision.

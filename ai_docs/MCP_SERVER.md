# MCP server

`meroku mcp` lets an AI agent work with one meroku project over the Model Context Protocol (MCP). The agent
reads and changes settings, creates environments, plans, deploys and destroys. Inputs are typed and answers are JSON.

Last updated: 2026-12-29. Your meroku has the server when `meroku help` lists `mcp`; if it does not,
update with `brew upgrade meroku`.

## Install

Before an agent can deploy, a person does this once per machine:

- [ ] Install meroku and check that `meroku --version` runs in a new shell.
- [ ] Set up an AWS profile for each environment, for example with the AWS SSO wizard in the meroku menu.
- [ ] Log in to AWS. The server has no terminal to ask you anything.
- [ ] For an environment with a `neon:` block, log in to Neon with `neon login`, or set `NEON_API_KEY` for the server.
- [ ] Check that the project has `infrastructure/`, meroku's modules. `meroku update` fetches them.

Log in with the profile that the environment's YAML names:

```bash
aws sso login --profile example-dev
```

Then add the server to the project. Put this in `.mcp.json` in the project directory, the one that holds
`dev.yaml` or `project/dev.yaml`:

```json
{
  "mcpServers": {
    "meroku": {
      "command": "meroku",
      "args": ["mcp"]
    }
  }
}
```

Claude Code can write the same file for you when you run this in the project directory:

```bash
claude mcp add --scope project meroku -- meroku mcp
# Added stdio MCP server meroku with command: meroku mcp to project config
```

One server serves one project directory: the directory it starts in. If your client starts servers somewhere
else, name the directory:

```json
{
  "mcpServers": {
    "meroku": {
      "command": "meroku",
      "args": ["mcp", "--project-dir", "/path/to/project"]
    }
  }
}
```

The server talks to the client on stdin and stdout, works until stdin closes and writes messages for people to
stderr. AWS credentials come from the profile that each environment's YAML names.

A profile with `credential_source = Environment` takes them from the shell. Terraform then uses the keys of the shell
as they are, without the role of the profile. For an agent, meroku starts it only if those keys belong to the same role
or user as the profile. The name of the session does not matter. Otherwise the answer is `aws_account_mismatch`: use a
profile with SSO, or with a `source_profile` that has keys of its own. The terminal UI goes on when the account is the
same, and prints that Terraform uses the keys of the shell.

To check the installation, ask the agent to call `env_list`:

```json
{
  "project_dir": "/path/to/project",
  "environments": [
    {
      "name": "dev",
      "project": "shop",
      "is_prod": false,
      "region": "us-east-1",
      "aws_profile": "example-dev",
      "file": "dev.yaml",
      "schema_version": 33,
      "migration_pending": false,
      "problem": null
    }
  ]
}
```

## Tools

There are 21 tools, and the first table has those for environments and settings.

| Task | Tool | Inputs | Answer |
|---|---|---|---|
| See the environments | `env_list` | none | Name, project, region, profile and file of each, and a `problem` if a file cannot be read |
| See the state of one | `env_status` | `env` | Digest and warnings of the YAML, what is deployed, the Terraform state lock, the current and last run, who is `busy` |
| Create one | `env_create` | `name`, `aws_profile`; optional `region`, `account_id`, `project`, `vpc_cidr` | The new file, its settings, warnings |
| Read settings | `config_get` | `env`; optional `sections` | The settings with secrets masked, the digest, unknown keys |
| Change settings | `config_set_<group>`, 11 tools | `env`; `set`, `unset`, `rename`, `dry_run`, `allow_comment_loss` | The changes, a diff, warnings, known replacements |

Of the tools in the second table, only `deploy` and `destroy` change anything in AWS, in Neon or in the Terraform
state.

| Task | Tool | Inputs | Answer |
|---|---|---|---|
| Plan | `plan` | `env`; optional `destroy`, `allow_comment_loss`, `wait_seconds` | A `plan_id`, counts, addresses, `data_lost`, `needs_confirm`, `more_stages` |
| Read a plan in detail | `plan_show` | `plan_id`; optional `address` or `offset` | 200 resources per page, or each attribute of one resource |
| Deploy | `deploy` | `plan_id`; optional `confirm`, `wait_seconds` | The run, with counts of what was created, updated and deleted |
| Destroy | `destroy` | `plan_id`, `confirm`; optional `wait_seconds` | The run, as for `deploy` |
| Follow a run | `run_status` | `run_id` or `env`; optional `wait_seconds` | The run; for a finished plan, the whole plan |
| Stop a run | `run_cancel` | `run_id` | Whether a stop was requested |

Leave out an argument that you do not need. A `null`, an unknown argument or a wrong type is refused with
`invalid_arguments`.

### Create an environment

`env_create` writes `<name>.yaml` into the project directory and calls nothing in AWS. It takes the account id from
the profile's `sso_account_id` or `role_arn`, and the region from the profile. If one is missing, it
answers `aws_identity_missing`.

```json
{"name": "dev", "aws_profile": "example-dev", "project": "shop"}
```

`project` is required for the first environment, and later ones must use the same name. The `name` needs two or more
letters, a to z in lower case. Unless you send `vpc_cidr`, the server picks a `/16` range that no other environment of
the project uses. It has not asked AWS, so it warns `profile_not_checked`.

## Change settings

Each group of settings has its own tool. Send only what changes, below the same keys as in the YAML.

| Tool | Top-level keys |
|---|---|
| `config_set_environment` | `is_prod`, `auto_deploy`, `remove_deploy_function`, `aws_profile`, `ecr_*`, `log_retention_days`, `manage_dns_records`, `xray` |
| `config_set_network` | `use_default_vpc`, `vpc_cidr`, `allow_vpc_cidr_override`, `egress_strategy`, `alb`, `domain` |
| `config_set_backend` | `workload` |
| `config_set_services` | `services` |
| `config_set_scheduled_tasks` | `scheduled_tasks` |
| `config_set_event_tasks` | `event_processor_tasks` |
| `config_set_database` | `postgres`, `neon`, `valkey` |
| `config_set_storage` | `buckets`, `efs`, `data_bucket`, `vaults`, `kms_keys` |
| `config_set_messaging` | `sqs`, `ses`, `extensions`, `event_bus` |
| `config_set_web` | `cognito`, `pubsub_appsync`, `amplify_apps`, `cloudfront_distributions` |
| `config_set_compute` | `compute`, `github_runners` |

This call to `config_set_services` raises the memory of one service and shows the result without writing it:

```json
{
  "env": "dev",
  "set": {"services": [{"name": "api", "memory": 1024}]},
  "dry_run": true
}
```

The answer, shortened:

```json
{
  "written": false,
  "changes": [{"path": "services[api].memory", "before": 512, "after": 1024}],
  "diff": "@@ -104,5 +104,5 @@\n - name: api\n   container_port: 8080\n   cpu: 256\n-  memory: 512\n+  memory: 1024\n   desired_count: 1\n",
  "warnings": [],
  "replacements": [],
  "replacements_note": "No known replacement. This list is what meroku knows from its modules. The plan is the authority."
}
```

### How a change is applied

- Objects merge. A key you do not send keeps its value.
- Entries of a named list, such as `services`, are matched by name. A new name adds an entry at the end.
- A list without names, such as `cors_rules` or a list of strings, is replaced as a whole.
- An object or a list that was not there before is one entry in `changes`. Its `after` holds the whole content, with
  secrets masked.
- `unset` removes a key or an entry, and `rename` gives an entry a new name.
- In one call, renames come first, then `unset`, then `set`. Use the new name in the last two.

```json
{
  "env": "dev",
  "rename": [{"path": "services[api]", "to": "gateway"}],
  "unset": ["services[gateway].desired_count"],
  "set": {"services": [{"name": "gateway", "cpu": 512}]}
}
```

One call writes the file once, or not at all. Before it writes, the server runs the checks of `meroku generate` and
renders the Terraform, so a refused change leaves the file as it was. Comments, key order and untouched lines stay.
When a change would drop a comment, the call fails with `comments_would_be_lost` and lists what would go.

`replacements` names the changes that are known to replace or delete something in AWS. The rename above is one of
them, and its answer says what is lost:

```json
{
  "replacements": [
    {
      "path": "services[gateway]",
      "effect": "replaces",
      "loses": "the images in the service's own repository, and its logs",
      "text": "Every resource of the service is created anew under the new name and the old ones are deleted. The new repository is empty."
    }
  ]
}
```

This list is a hint. Only the plan shows everything that a deploy replaces.

A feature can be turned on with `enabled: true` alone when its other settings have a default. `postgres` alone gives
an encrypted `db.t4g.micro` with 20 GB, one zone and no public address. When a setting has no default, the change is
refused with `invalid_config` and the message names it, for example `domain.domain_name is missing`.

### What these tools refuse

These keys answer `field_refused`:

```text
project   env   region   account_id   schema_version
state_bucket   state_file   state_lock_table
workload.policies   workload.backend_policies
events.subscribes and events.queue of a scheduled or event task
```

A person edits the identity and state keys in the file.

A schema migration that is due is written together with the first real change. The server makes a backup in that case
and returns its path in `backup`; without a migration there is no backup.

## Plan and deploy

1. Call `plan`. It returns a `plan_id`, and changes nothing in AWS, in Neon or in the Terraform state.
2. Show the person what changes, with `data_lost` first.
3. Call `deploy` with the `plan_id`. Add `confirm: true` when `needs_confirm` was true and the person agreed.
4. If the plan had `more_stages: true`, call `plan` again and repeat until it is false.
5. Call `plan` one last time. `empty: true` means that AWS matches the YAML.

```text
plan {env}  ──►  deploy {plan_id}  ──►  more_stages?  ──yes──►  plan {env} again
                                            │
                                            no  ──►  plan {env}: empty is true
```

`plan` does write local files: `env/<env>/` and a schema migration that is due. An answer of `plan`, shortened:

```json
{
  "run_id": "dev-20261229-053608-4b82ef",
  "status": "succeeded",
  "stage": "main",
  "plan_id": "plan-e09d9d4d8604ae5cf8ea014fe9fb1ddf",
  "expires_at": "2026-12-30T05:36:09Z",
  "more_stages": false,
  "counts": {"create": 2, "update": 0, "replace": 0, "delete": 0},
  "details": [
    {"address": "module.workloads.aws_ecs_cluster.main", "action": "create"},
    {"address": "module.workloads.aws_s3_bucket.backend", "action": "create"}
  ],
  "data_lost": [],
  "needs_confirm": false,
  "empty": false
}
```

### Stages

Some things must exist before Terraform can plan the rest, such as the bucket that holds its state. The server plans
such a part alone, as a stage. Most deploys have only `main`.

| Stage | What it does | When |
|---|---|---|
| `state_backend` | Creates the S3 state bucket, and the DynamoDB lock table if the YAML names one | They do not exist |
| `dns_zone_import`, `dns_zone` | Imports the Route 53 zone if the account has it, or creates it. If the account has it and the state cannot be read, `plan` answers `needs_person` | The zone is not in the state |
| `neon_release` | Removes Neon objects from the state. Nothing is deleted in Neon | A Neon object left the YAML |
| `neon_projects` | Creates the Neon project and databases | They changed |
| `main` | Everything else | On every deploy, last |

### Confirmation

`needs_confirm` is true when a plan replaces or deletes something, or releases it from the state. A destroy and the
stage `neon_release` always need it. This plan replaces a bucket, and the objects in it are lost:

```json
{
  "counts": {"create": 0, "update": 0, "replace": 1, "delete": 0},
  "details": [
    {
      "address": "module.workloads.aws_s3_bucket.backend",
      "action": "replace",
      "changed": ["bucket", "id"],
      "replace_because": ["bucket"]
    }
  ],
  "data_lost": [
    {
      "address": "module.workloads.aws_s3_bucket.backend",
      "action": "replace",
      "data": "the objects in the bucket"
    }
  ],
  "needs_confirm": true
}
```

An object that the plan takes over instead of creating has its id in `import_id`, also in `plan_show`. Check it before
you agree: the address does not tell which hosted zone it is.

```json
{"address": "module.domain.aws_route53_zone.domain[0]", "action": "import", "import_id": "ZEXAMPLEZONE"}
```

To see the old and new value of each attribute, call `plan_show` with the `plan_id` and the address:

```json
{
  "address": "module.workloads.aws_s3_bucket.backend",
  "action": "replace",
  "attributes": [
    {"name": "bucket", "before": "shop-backend-dev-zz99z", "after": "shop-backend-dev-abc12"},
    {"name": "id", "before": "fake-id", "after_unknown": true}
  ]
}
```

The value of `container_definitions` is masked as a whole. Beside it, `containers` says why a task definition is
replaced: the containers that are added, removed or changed, the names of their environment variables and secrets, and
in `fields` the names of the other settings that changed. It has no values and no `valueFrom`:

```json
{
  "name": "container_definitions",
  "before": "[REDACTED]",
  "after": "[REDACTED]",
  "containers": [
    {
      "name": "shop_service_dev",
      "action": "changed",
      "environment": {"added": ["LOG_LEVEL"], "changed": ["PG_DATABASE_HOST"]},
      "secrets": {"added": ["PG_DATABASE_PASSWORD"]},
      "fields": ["image"]
    }
  ]
}
```

Containers, variables and secrets are compared by name, and a default that ECS fills in, such as the protocol of a port
mapping, is no change. So `containers` is empty, without `containers_total`, when only the order or such defaults
differ. A list over 20,000 characters is cut, and `containers_total` counts all: `containers` that is empty beside
`containers_total` means that not even the first container fits. When there is nothing to compare,
`containers_not_compared` is there instead: `after_unknown` when only the apply knows the new value, `not_readable`
when a side is not a JSON list of containers with a name each.

Without `confirm: true`, `deploy` and `destroy` start nothing and answer:

```json
{
  "error": {
    "code": "confirmation_required",
    "message": "this plan replaces, deletes or releases something, so it needs confirm: true",
    "details": {
      "resources": [{"action": "delete", "address": "module.workloads.aws_s3_bucket.backend"}],
      "total": 1
    }
  }
}
```

The server cannot know whether a person agreed. It trusts the `confirm` that the agent sends, so tell your agent to
show the list and ask first.

Production environments (`is_prod: true`) follow the same rules, with no extra question. To keep an agent out of
production, run it on a machine or user without an AWS login for that account.

### When a plan can no longer be deployed

A plan can be deployed once, within 24 hours. It becomes stale earlier when something it was made from changes,
as the YAML did here:

```json
{
  "error": {
    "code": "plan_stale",
    "details": {
      "changed": ["yaml"],
      "files": ["dev.yaml"]
    }
  }
}
```

| `changed` | Meaning |
|---|---|
| `yaml` | The environment's YAML |
| `generated`, `lock_file` | A Terraform file in `env/<env>/`, or its provider lock file |
| `archives` | An archive such as `.zip`, `.jar` or `.tar.gz` in `env/<env>/`, `infrastructure/` or `custom/`, or another file that the plan uploads to Lambda or S3 |
| `infrastructure`, `custom` | A file in `infrastructure/` or `custom/` |
| `state`, `stage` | The Terraform state, or the stage that is due |
| `target` | The account, region, workspace, state location or AWS endpoint |
| `terraform_version`, `meroku_version` | One of the programs |
| `plan_file` | The saved plan itself |

The YAML is checked for the last time right before the first change, and nothing of meroku can save it until Terraform
has started. A setting saved after that belongs to the next plan. If Terraform does not start, or AWS refuses to create
the first part of the state backend, nothing was changed and the plan can be used again. An answer that this part exists
already or is being made is no such refusal: it can come from a repeated request, so the plan stays used.

A file to upload must be there when the plan is made, unless the plan itself builds it. A missing one makes `plan`
fail with `validation_failed`, and `details` names the resource and the attribute. A file that was replaced while the
plan ran makes it `plan_stale`, unless something in the plan names this path as its own. When only the apply knows the path, the plan has the
warning `not_checked` with the name of the resource, because meroku cannot check that file. Where Terraform marks the
path as sensitive, answers name the attribute instead of the path. A path that starts with `~/` is in your home
directory, as for the AWS provider.

Call `plan` again and show the person the new plan, because it can differ from the one they agreed to.

### Destroy

Call `plan` with `destroy: true` and show the person `data_lost`:

```json
{"env": "dev", "destroy": true}
```

When they agree, call `destroy` with the new `plan_id`:

```json
{"plan_id": "plan-f35b837a811a0b6236d44720536b92c6", "confirm": true}
```

The YAML stays, and so do the state bucket, the Neon projects and their databases: see [Neon Postgres](./NEON.md).
The destroy works from the files in `env/<env>/` as they are, so settings you changed since the last plan or deploy do
not matter.

## Runs

Each plan, deploy and destroy is a run in a process of its own. It goes on when the call ends, when the agent stops
and when the server closes. A new server finds it again.

A call waits for its run up to `wait_seconds`: 100 by default, 110 at most. With 0 it returns at once. If the run is
not finished when the wait ends, the answer looks like this:

```json
{
  "run_id": "dev-20261229-053756-9d9ba9",
  "status": "running",
  "phase": "",
  "progress": {"done": 0, "total": 0},
  "next_step": "Call run_status with run_id \"dev-20261229-053756-9d9ba9\"."
}
```

Call `run_status` until the status is `succeeded`, `failed`, `cancelled` or `interrupted`. For a deploy that has
ended it answers:

```json
{
  "run_id": "dev-20261229-053609-dcef37",
  "env": "dev",
  "kind": "deploy",
  "stage": "main",
  "status": "succeeded",
  "phase": "applying",
  "progress": {"done": 2, "total": 2, "current": "module.workloads.aws_s3_bucket.backend"},
  "applied": {"created": 2, "updated": 0, "deleted": 0},
  "error": null,
  "next_step": null
}
```

When a run fails, `run_status` itself still succeeds and the reason is in `error`. After `run_cancel`, Terraform
finishes the resource it is working on and saves the state.

`interrupted` means that the run's process died. If `terraform_running` is true, Terraform is still working and the
environment stays busy until it ends. Then call `plan` to see what is left to do.

### Files of a run

```text
.meroku/
├── yaml.lock                            held for a moment while an environment file is written
├── locks/dev.lock                       held while something plans or deploys dev
├── unmasked/dev-20261229-053609-dcef37.log   what Terraform said, only when it could not be masked
└── runs/dev-20261229-053609-dcef37/
    ├── run.json                         what run_status reads
    ├── events.jsonl                     progress
    ├── worker.log                       output, with secrets masked
    ├── summary.json                     the plan that plan_show reads
    └── plan.tfplan                      Terraform's plan file, only until it is used or expires
```

`plan.tfplan` contains secrets in plain text, so only your user can read the directory, and a `.gitignore` keeps it
out of Git. The server refuses to start a run with `runs_dir_tracked` if Git already tracks files there. Of each
environment the last 20 runs are kept.

`worker.log` gets the output of `terraform init` and `plan` when they have ended, because a secret can go over several
lines. An error of an apply can quote a new secret that meroku does not know, because the state does not have it: the
password of a database that could not be created, for example. Answers and `worker.log` then say `(left out)` for the
errors of that resource, and for those that name no resource. The errors of other resources stay, such as an
`AccessDenied` for a bucket. The message names the file in `unmasked/` with the whole output. It is for a person: it can
hold secrets, only your user can read it, and a `.gitignore` keeps it out of Git. If Git already tracks files there, the
output is not kept, and the message says so. meroku deletes the file once it is a day old, but only when the next plan,
deploy or destroy of the environment or the MCP server starts. Delete it yourself if you want it gone earlier.

### Locks

One environment has one plan, deploy or destroy at a time, whether an agent, the terminal UI or the command line
started it. A second one gets `operation_running` after about two seconds, with the `run_id` or the process that holds
the lock. Other environments are free.

That lock covers one copy of the project. Terraform's own state lock also covers other machines, and the server never
removes it. When the state is locked, the answer says who holds it and which command a person can remove it with:

```json
{
  "error": {
    "code": "state_locked",
    "details": {
      "id": "00000000-0000-0000-0000-000000000000",
      "who": "sam@build-host",
      "created": "2026-12-29 05:36:09 UTC",
      "operation": "OperationTypeApply",
      "holder_alive": null,
      "unlock_command": "cd /path/to/project/env/dev && terraform force-unlock 00000000-0000-0000-0000-000000000000"
    }
  }
}
```

`holder_alive` is `null` when the server cannot know it, as for a lock from another machine. A lock that meroku itself
took, for a Terraform upgrade or a Neon release, is also `null` after that meroku ended: a Terraform it started can still
be writing the state.

## Errors

A failed call has `isError: true` and one `error` object, which often says in `next_step` what to do:

```json
{
  "error": {
    "code": "aws_login_required",
    "message": "...",
    "details": {},
    "next_step": "..."
  }
}
```

The agent can solve these by itself:

| Code | What to do |
|---|---|
| `invalid_arguments`, `missing_required`, `unknown_path`, `ambiguous_entry` | Correct the argument that `details` names |
| `validation_failed` | Correct the setting. The message is the one `meroku generate` prints |
| `env_not_found`, `env_exists` | Call `env_list` and use a name from it, or another new name |
| `aws_identity_missing` | Send the fields in `details.fields`, or name another profile |
| `result_too_large` | Call `config_get` with `sections` |
| `file_busy`, `file_changed` | Send the call again |
| `comments_would_be_lost` | Send it again with `allow_comment_loss: true` if the person accepts that. The answer lists the comments |
| `config_change_needed` | Call `config_set_backend` with `details.input`, then `plan` |
| `plan_stale`, `plan_expired`, `plan_used`, `plan_not_found` | Call `plan` again |
| `wrong_plan_kind` | Use `destroy` for a destroy plan and `deploy` for any other |
| `confirmation_required` | Ask the person, then send `confirm: true` |
| `operation_running` | Follow `details.run_id` with `run_status`, or wait |
| `run_not_found`, `unknown_address` | Use an id or address from an earlier answer |
| `terraform_failed` | Read the diagnostics in `details`, change the settings, plan again |
| `not_deployed` | Nothing to destroy |

These need a person, for example to log in to AWS or to edit a file by hand:

| Code | What the person does |
|---|---|
| `aws_login_required` | `aws sso login --profile <profile>` |
| `aws_account_mismatch` | Corrects the profile, or `account_id` in the YAML. If the message names the keys of the shell: uses a profile with SSO, or with a `source_profile` that has keys of its own |
| `aws_error` | Reads the message from AWS, often a missing permission, or corrects the profile's `credential_process` |
| `field_refused` | Edits the YAML, if the change is really wanted |
| `yaml_ambiguous` | Corrects the YAML, for example a key that stands in it twice |
| `yaml_unsupported` | Edits the YAML in a text editor. The server cannot make this change without losing formatting |
| `schema_too_new` | Updates meroku |
| `infrastructure_missing`, `infrastructure_outdated` | `meroku update` |
| `dns_delegation_required` | Sets the name servers in `details` at the parent domain, or runs `meroku dns delegate <env>` |
| `needs_person` | Decides what the message describes, in the terminal UI |
| `state_locked` | Waits, or removes the lock when its holder is gone |
| `state_not_saved` | Runs the `terraform state push` command in `details` before anything else |
| `workspace_not_supported` | Unsets `TF_WORKSPACE` or selects the default workspace |
| `plan_too_large` | Deploys in the terminal UI. The plan is too long to review in a chat |
| `runs_dir_tracked` | `git rm -r --cached .meroku/runs` and commits |
| `server_outdated` | Restarts the MCP server, because meroku was updated under it |
| `unsupported_platform` | Deploys from macOS or Linux |
| `internal_error` | Reports a bug in meroku |

## Secrets

An agent sees that a secret exists, not its value. Answers, diffs, errors and logs show `[REDACTED]` for:

- environment variables of the backend, services, tasks, Amplify apps and GitHub runners;
- `workload.slack_webhook`, `amplify_apps[].github_oauth_token`, CloudFront `custom_headers` and a pool's
  `user_data_extra`;
- everything below a key that meroku does not know;
- values that Terraform marks as sensitive, and secrets and environment variables in the state and the plan.

An agent can still set a secret: it sends the new value, and the answer shows it masked, as below. A value that
contains `[REDACTED]` is refused, so an agent cannot write a masked answer back over the real secret.

```json
{
  "changes": [{"path": "workload.backend_env_variables[API_KEY]", "after": "[REDACTED]"}],
  "diff": "@@ -21,6 +21,7 @@\n   backend_env_variables:\n     TEST: [REDACTED]\n+    API_KEY: [REDACTED]\n"
}
```

Masking has limits:

- A secret that also stands in a field that is not secret stays visible there.
- A value of 1 to 3 characters, also one from a provider, is masked in running text only next to its name, in
  quotes or alone on a line.
- A value that equals the project, environment, region, account id or a workload's name is not masked in running
  text.
- An environment variable that is only in the state or the plan, and repeats another attribute there, such as a port or
  a bucket name, is not masked in running text. One whose name says that it is secret, such as `DB_PASSWORD`, always is.
- An encoded, hashed or split secret is not found.

Keep real secrets in SSM Parameter Store, where the YAML does not hold them:
[Container Env and SSM](./CONTAINER_ENV_AND_SSM.md).

## Limits

- **The visual web editor and an agent can change the same setting.** The page tells the server which version of the
  file it read. When the file has changed since, it loads the file again and saves its own change on top. If both
  changed the same value or the same list, the agent's change stays, and the page says that its own was not saved. A
  save there that removes settings with comments makes a backup. The page then shows a notice with the comments and the
  path of the backup until it is closed.
- **Windows:** `deploy` and `destroy` answer `unsupported_platform`. The other tools work, `plan` included.
- **Without `infrastructure/`:** settings can be changed, with the warning `render_not_checked`. `unset` and `plan`
  are refused.
- **Custom modules:** a file that a module reads from outside `infrastructure/`, `custom/` and `env/<env>/` can
  change without making a plan stale, unless the plan names it as an upload of a Lambda function, a Lambda layer or an
  S3 object.
- **Files to upload:** a file that is replaced between the last check of a deploy and the moment when Terraform's
  provider reads it is uploaded as it is then, and meroku cannot prevent that.
- **File names:** an environment is a `.yaml` file in the project directory or in `project/`. A `.yml` file is
  listed with a problem and not read.

## Change the server

The tool schemas are built from the Go structs of the env YAML, so a new setting needs no new tool. To add one:

1. Add the field with its `yaml` tag in `app/model.go`.
2. Describe it in `app/config_annotations.go`: text, allowed values, limits.
3. If it holds a secret, add its path to `configSecretRules` in `app/run_mask.go`.
4. If a change replaces or deletes something in AWS, add a row to `app/config_replacements.go`.
5. For a new list, name the field that tells its entries apart in `envListKeys` in `app/env_write.go`.
6. For a new top-level key, add it to a group in `configGroups` in `app/config_schema.go`.

```go
// app/config_annotations.go
"postgres.engine_version": text("Postgres version, for example \"17.5\". Aurora ignores a change on an existing cluster."),

// app/config_replacements.go
{Path: "postgres.username", When: Changed, Effect: Replaces, Default: "postgres", Loses: "the database and its data",
	Text: "The master user is fixed when the database is created, so the database is replaced by an empty one."},
```

A tool is an `mcpTool` in one of the sets `envTools`, `configTools` and `runTools`, and a new set goes into
`mcpToolSets` in `app/mcp_server.go`. All 21 definitions together are about 90 KB, which a client can load into the
agent's context. Keep descriptions short.

```go
var mcpToolSets = []func() ([]mcpTool, error){envTools, configTools, runTools}
```

Where the code is:

| Files in `app/` | What they do |
|---|---|
| `mcp_server.go`, `mcp_tools_*.go` | Protocol, arguments, the tools |
| `config_*.go`, `yamledit/` | Schemas and typed changes, edits that keep the text |
| `deploy_prepare.go`, `run_fingerprint.go` | Stages, and what makes a plan stale |
| `run_*.go`, `env_lock.go` | Runs, their files and worker process, masking, the lock |

And the tests:

| Tests in `app/` | What they cover |
|---|---|
| `mcp_e2e_test.go` | The real `meroku mcp` over stdio, from `env_create` to `destroy`: untouched lines of the YAML, stages, confirmation, a stale plan, a cancelled deploy, and that no secret reaches a message, stderr or a run's files |
| `testdata/mcp/` | What that test runs against: a local stand-in for AWS and a synthetic project. It needs no account and no network |
| `testdata/faketerraform/` | The Terraform stand-in of the tests of plan, apply and destroy |
| `yamledit/`, `filelock/` | Edits that change only their place, also random ones with a fixed seed; a lock that ends with its process |
| `config_schema_test.go` | Every setting has a description, every secret one a rule, and the tool definitions stay below their size limit |
| `run_mask_test.go` | Secret values in every place and spelling |
| `plan_containers_test.go` | What `plan_show` says about a task definition's containers, and that no value of theirs reaches the answer, `summary.json` or the log |
| `browser_yaml_test.go`, `api_env_files_test.go` | Saves of the web editor, and that reading, saving and listing stay in the project |
| `web_env_routes_test.go` | That no route of the web server reads an environment outside the project, and that a new route is listed as taking an environment or not |
| `env_unchanged_test.go` | Opening, planning and cancelling write no environment file |

```bash
cd app && go test . -run TestMCP
```

## Related documents

- [Config Warnings](./CONFIG_WARNINGS.md): what `warnings` contains.
- [Migrations](./MIGRATIONS.md) and [Backup System](./BACKUP_SYSTEM.md): what happens to the YAML.
- [Terraform Version](./TERRAFORM_VERSION.md): which Terraform a run uses.
- [Neon Postgres](./NEON.md) and [VPC CIDR Allocation](./VPC_CIDR_ALLOCATION.md): the settings behind some stages.

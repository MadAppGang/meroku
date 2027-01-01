# Changelog

## Unreleased

### Added
- `services[].network_access: public_internal`: the service is public through the project's front
  door (the load balancer, or API Gateway when the load balancer is off) and other workloads in
  the VPC reach it directly at its internal name and container port. The container port is never
  open to the internet. **Everything in the VPC can connect directly, without passing the front
  door**, so the service has to check its callers itself. Moving a service from `internal` updates
  it in place; with the load balancer on it must answer `200` on `/health/live`. Services with
  the other values do not change. See `ai_docs/SERVICE_NETWORK_ACCESS.md`.

### Fixed
- `ai_docs/amplify.md` said that the load balancer removes `/<service>` from the path. Only API
  Gateway does; the load balancer forwards the path unchanged.

## v6.19.0

### Added
- `remove_deploy_function: true` leaves out the deploy function with its role, logs, event
  rules and Go build. **An apply then rolls nothing out to a service that already runs**; the
  project's own pipeline has to, for example with `aws ecs update-service`. A service the apply
  creates does start. `meroku generate` refuses it together with
  `auto_deploy: true`, `workload.slack_webhook` or `ecr_image_events: true`. Turning it on
  deletes the function and its logs. See `ai_docs/DEPLOY_FUNCTION.md`.
- The configuration warning `api_no_public_address`, for an environment with neither an API
  Gateway nor a load balancer.

### Changed
- `alb.remove_api_gateway: true` also works with the load balancer off, for a project with a
  gateway of its own. The API then has no public address from meroku. **An environment that has
  the key and turns `alb.enabled` off loses its API address with the next deploy**; before,
  `meroku generate` refused this. It refuses a `public` or `full_open` service, SNS webhooks,
  `domain.api_domain_prefix` and Amplify workload rules in such an environment. See
  `ai_docs/ALB_SETTINGS.md`.

## v6.18.1

### Added
- `plan_show` names the variables, secrets and settings that change in a task definition's
  containers. The values stay masked.

### Changed
- `meroku generate` and the settings tools refuse `PG_DATABASE_PASSWORD` in
  `workload.backend_env_variables` when Postgres is on. meroku gives the backend a secret with
  that name, and ECS refuses both. The apply stopped halfway before.

### Fixed
- The backend gets `PG_DATABASE_PASSWORD` in the deploy that creates the database. Until now the
  secret was missing from its task definition until the next deploy, and the app could not log in.

## v6.18.0

### Added
- `meroku mcp [--project-dir <path>]`: an MCP server over stdio that lets an AI agent work with
  one project through 21 typed tools: read and change settings, create environments, plan,
  deploy, destroy, and follow a run. The tools use the same validators and the same deploy
  steps as the terminal UI. A deploy takes the id of a plan, which works once and is refused
  when the YAML, the modules, the generated files, an uploaded file or the state has changed.
  Whatever is deleted or replaced has to be confirmed by name, in every environment. Secrets
  are masked in answers and logs. Install steps and a `.mcp.json` example:
  `ai_docs/MCP_SERVER.md`.
- A configuration warning for a standard Postgres without storage encryption.
- One operation per environment at a time, for the terminal UI, the command line and agents
  (`.meroku/locks/`).

### Changed
- Migrations, the web UI, the wizards and every other writer of an environment's YAML keep its
  comments and key order and change only the lines that differ. A save that has to drop a
  comment shows it and makes a backup first.
- Opening the terminal UI, planning or cancelling no longer writes the YAML, unless a schema
  migration is due.
- `meroku generate` refuses a feature that is turned on without a setting it needs, and a
  reference to something that does not exist, and names the setting. Terraform failed on
  these before.
- The web UI takes over a change that an agent, the terminal UI or another tab has made
  meanwhile, instead of undoing it with its next save, and says why a save was refused.
- An empty `ecr_strategy` renders as `local`.

### Fixed
- A new environment with Postgres turned on asked AWS for an unencrypted database of size 0.
  It now gets 20 GB, storage encryption and engine version 16. `allocated_storage: 0` in an
  existing file renders as 20.
- The default database name of a project with a hyphen has underscores, because AWS refuses
  the hyphen. The web UI shows the same name.
- Creating an environment never overwrites an existing file.
- An environment with `domain.root_zone_id` can be deployed again when its first deploy
  stopped before the delegation of its zone.
- A missing `domain.create_domain_zone` counts as `true` everywhere, as in the generated
  Terraform.
- An S3 bucket that a CloudFront origin creates is named after its distribution.
- Notices in the web UI have a background.

## v6.17.0

### Added
- meroku installs the Terraform version each environment needs. It reads
  `terraform_version` from the environment's S3 state (or uses its pinned version, 1.17.3,
  when there is no state), takes that exact binary from its cache
  (`<user cache dir>/meroku/terraform/<version>/<os>_<arch>/`) or from PATH when the PATH
  binary reports exactly that version, and otherwise downloads it from
  releases.hashicorp.com, checking HashiCorp's signature on `SHA256SUMS` and the zip's
  SHA-256. A fresh machine needs no Terraform installed. See
  `ai_docs/TERRAFORM_VERSION.md`.
- `meroku terraform version <env> [--json]`, `meroku terraform install <env>` and
  `meroku terraform upgrade <env> [version] [--yes]`. Only `upgrade` raises a state's
  Terraform version; it asks first, holds the state lock, keeps a backup under
  `.meroku/terraform-upgrade/`, and exits 0, 1 or 3.
- `MEROKU_TERRAFORM_PGP_KEY_FILE` replaces the built-in HashiCorp key with the key in a file,
  with a warning on every run.

### Changed
- The YAML's `aws_profile` and `region` win over the shell's `AWS_PROFILE` and
  `AWS_REGION` (and over `--profile`), with one line naming both.
- `TF_DATA_DIR`, `TF_CLI_ARGS`, `TF_CLI_ARGS_<name>`, `AWS_S3_ENDPOINT`,
  `AWS_DYNAMODB_ENDPOINT`, `AWS_IAM_ENDPOINT` and `AWS_STS_ENDPOINT` are not passed to
  Terraform. Every Terraform child gets `TF_WORKSPACE` set (`default` when unset).
- A backend block in `env/<env>/main.tf` with settings meroku does not generate
  (`endpoints`, `assume_role`, `dynamodb_table`, `profile`, ...) is refused.
- `MEROKU_SKIP_STATE_RECONNECT` no longer skips the read of the state's Terraform version.
- On Windows meroku uses a `terraform` on PATH only when its version is exactly the needed
  one; it never downloads there.
- The minimum Terraform is 1.10.0 (1.14.0 with Neon); the old 1.13.4 check is gone. A state
  below the minimum stops with a text naming `meroku terraform upgrade <env>`.
- A stale state lock is removed only when its holder is confirmed gone on this machine, and
  only by a delete conditional on the object that was inspected. The destroy screen's `[u]`
  no longer runs `terraform force-unlock`.
- Homebrew: `terraform` stays optional and the formula explains that meroku installs it;
  `opentofu` is no longer listed. The Linux packages suggest `terraform` instead of
  recommending it.
- The Fix with AI briefing names the Terraform binary from `meroku terraform version <env>
  --json` instead of a bare `terraform`.

## v6.16.1

### Fixed
- The CI Lambda no longer fails to deploy in an environment with many services. Its six
  per-target maps (`ECS_SERVICE_MAP`, `SCHEDULED_TASK_MAP`, `S3_SERVICE_MAP`,
  `AUTO_DEPLOY_MAP`, `ECR_REPO_MAP`, `SSM_SERVICE_MAP`) were environment variables, and at
  about 13 services they passed Lambda's 4 KB environment limit, so the apply failed with
  `InvalidParameterValueException`. They now travel as `targets.json` inside the function's
  zip, and the environment holds only fixed-size settings.

### Changed
- Upgrading rebuilds and re-uploads the CI Lambda once and drops the six variables from its
  configuration. No YAML change or schema migration is needed. To read the maps, use
  `terraform state show module.workloads.null_resource.build_ci_lambda` (the `targets`
  trigger) or the `targets.json` in the deployed code; `aws lambda
  get-function-configuration` no longer shows them.
- During that one upgrade apply, the function's configuration (without the six variables) and
  its new code are updated by separate calls, so for a few seconds the old code runs without its
  maps and ignores ECR, SSM and S3 events. Push again anything pushed during the apply. If the
  apply fails between the two calls, run it again: the Lambda ignores events until it succeeds.

## v6.16.0

### Added
- Every workload with `events.subscribes` can read event payloads that publishers offload to
  the data bucket. Its task role's data bucket policy (`<project>_data_bucket_<name>_<env>`)
  gets one statement, `EventPayloadRead`: `s3:GetObject` on `<data bucket>/*/events/*`, the
  `events/` folder of every workload, read only. A publisher whose event is too large for
  PutEvents writes the data to `${DATA_BUCKET_PATH}events/<event id>.json` with the grant it
  already has, and consumers fetch it from there. Workloads without subscriptions get nothing
  new. See `ai_docs/DATA_BUCKET.md`.
- `modules/events` output `consumer_names`.

### Changed
- Upgrading changes each consumer's data bucket inline policy in place. No resource is replaced,
  no task definition changes, and no YAML change or schema migration is needed.

## v6.15.0

### Added
- `log_retention_days` (top level of the env YAML) sets the CloudWatch retention of every log
  group meroku creates in the environment: backend, services, scheduled tasks, event tasks, the
  CI Lambda, the ADOT collector, pgAdmin, the API Gateway group and GitHub runners.
- Per-workload overrides: `workload.backend_log_retention_days`,
  `services[].log_retention_days`, `scheduled_tasks[].log_retention_days` and
  `event_processor_tasks[].log_retention_days`. For each log group the override wins, then the
  env value, then the group's built-in value.
- Allowed values are the periods CloudWatch Logs accepts (1, 3, 5, 7, 14, 30, 60, 90, 120, 150,
  180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653). `meroku generate` refuses
  any other value, `0`, a non-integer and `workload.log_retention_days`, naming the key. The
  module variables repeat the check. See `ai_docs/LOG_RETENTION.md`.

### Changed
- Envs that set none of the keys render the same Terraform as before and plan no change: 7 days,
  pgAdmin 1 day, API Gateway 30 days. No schema migration.
- README no longer says every log is kept 30 days.

## v6.14.0

### Added
- `pubsub_appsync.iam_auth_enabled` (default `false`) adds an `AWS_IAM` additional
  authentication provider to the AppSync pub/sub API, beside the optional API key. Callers
  that sign with SigV4 (an ECS task role, a Lambda) reach a field only when it carries
  `@aws_iam` in the custom schema and their role has `appsync:GraphQL` on it; users keep
  authenticating with `auth_mode`. A non-boolean value is refused at generate.
- Warning `appsync_iam_bundled_schema`: IAM is on with the bundled schema, which marks no
  field `@aws_iam`, so every SigV4 request is refused.
- `modules/appsync/README.md`: how to build the API and field ARN for a grant from the
  `api_id` output, examples for IAM publishers with OIDC or Lambda-authorized subscribers,
  the OIDC issuer check that starts with the first additional provider, the Cognito
  `@aws_auth` incompatibility, and why a subscription field must not carry `@aws_iam`.
- CI runs the `modules/appsync` module test.

### Changed
- Envs without `iam_auth_enabled`, or with `false`, render the same Terraform as before and
  plan no change.

## v6.13.0

### Added
- `workload.xray_spans` and `services[].xray_spans` give the task role the `XRaySpans`
  statement (`xray:PutSpans`, `xray:PutSpansForIndexing`, `xray:PutTraceSegments`) with no
  sidecar, for an app that sends OTLP traces signed with SigV4 straight to the X-Ray endpoint.
  They also turn on X-Ray Transaction Search in the account and region, as `xray_enabled` does,
  because the endpoint rejects spans without it.
- `xray.transaction_search`: `true` turns Transaction Search on when no workload asks for it;
  `false` leaves it to another owner (a sibling env or the console) for an env whose only X-Ray
  use is `xray_spans`, and removes this env's log resource policy. `false` is refused while any
  workload has `xray_enabled`.
- Warning `xray_indexing_unused`: `xray.indexing_percentage` is set but Transaction Search is
  off, so the percentage has no effect.

### Changed
- `xray.indexing_percentage` applies whenever Transaction Search is on, not only with
  `xray_enabled`. `xray_indexing_conflict` counts every env with Transaction Search on.
- Envs without the new keys render the same `main.tf` as before.

## v6.12.1

### Fixed
- `meroku generate` refuses a `use_default_vpc` that is not a boolean. A quoted `"false"`
  generated without an error and rendered the default VPC. A quoted `"true"` is refused too:
  write `true` or `false` without quotes.
- `_bridge.tf` exposes the custom VPC outputs when `use_default_vpc` is absent or null. The
  generated Terraform already builds the custom VPC in that case.

### Removed
- The postgres module's temporary `debug_username_*` outputs. Custom Terraform that reads them
  must drop the reference.

## v6.12.0

### Added
- Optional `postgres.private_subnets: true` puts a database that does not exist yet (standard
  RDS or Aurora) in the VPC's private subnets. It needs `use_default_vpc: false`, a NAT
  `egress_strategy` and `public_access: false`; `meroku generate` refuses it otherwise. There
  is no web UI control yet: set it in the YAML. Without the key, placement does not depend on
  `egress_strategy`.

### Fixed
- A standard (non-Aurora) RDS instance in an environment with its own VPC
  (`use_default_vpc: false`) is created in that VPC, through the DB subnet group
  `<project>-postgres-subnet-<env>`. Before, it had no subnet group, AWS placed it in the
  account's default VPC, and the create failed because its security group is in the
  environment's VPC.

### Changed
- A database's placement is fixed when it is created. The plan refuses a change of
  `postgres.private_subnets` on an existing database, and a switch of an existing own-VPC
  standard instance to `use_default_vpc: true`. A standard instance in the default VPC and an
  Aurora cluster in the public subnets plan no change.
- The postgres module's `password` output is now sensitive. Custom Terraform that re-exports
  `module.postgres.password` as an output must mark that output `sensitive = true`.

## v6.11.0

### Added
- X-Ray Transaction Search is on for every environment that uses X-Ray
  (`workload.xray_enabled` or any `services[].xray_enabled`). meroku creates a per-env
  CloudWatch Logs resource policy for `xray.amazonaws.com` on `aws/spans` and
  `/aws/application-signals/data`, sets the account and region's trace segment destination
  to `CloudWatchLogs` and sets the `Default` indexing rule. The X-Ray OTLP endpoint
  (`https://xray.<region>.amazonaws.com/v1/traces`) accepts spans only with it on.
- Every task role with X-Ray on gets `xray:PutSpans`, `xray:PutSpansForIndexing` and
  `xray:PutTraceSegments` (statement `XRaySpans`). The daemon and ADOT sidecars are unchanged.
- Optional top-level `xray.indexing_percentage` (0–100, default 1, the share X-Ray indexes
  free). `meroku generate` refuses an out-of-range value or an unknown key, and the
  `xray_indexing_conflict` warning names another env in the same account and region that
  sets a different value.

### Changed
- hashicorp/aws is now `~> 6.47`, the first release with `aws_xray_trace_segment_destination`
  and `aws_xray_indexing_rule`. meroku runs `terraform init -upgrade` when an env's lock is
  behind the constraint's minor, not only its major.
- On the first apply with X-Ray on, the account and region store spans in CloudWatch Logs
  (`aws/spans`) and bill them as log ingestion. Destroying the env does not switch it back;
  see `ai_docs/XRAY_TRANSACTION_SEARCH.md`.

## v6.10.0

### Changed
- Tasks on an EC2 compute pool now spread across Availability Zones before they are
  bin-packed. The backend and every pool service place tasks with
  `spread` on `attribute:ecs.availability-zone` first, then `binpack` on `memory` within
  each zone. Before, `binpack` alone could put two tasks of one service on one instance in
  one AZ while the other AZ stood empty. This is the default for every project.
- AZ rebalancing is now `ENABLED` on pool workloads (was `DISABLED`). ECS allows it once AZ
  spread is the first placement strategy; on EC2 it is best effort and never launches
  instances.
- On a deployed pool workload the plan shows an in-place update of `aws_ecs_service`, not a
  replacement, and no new deployment starts: running tasks move at the next deployment or
  through rebalancing. Fargate workloads are unchanged.

## v6.9.1

### Fixed
- An apply no longer resets an autoscaled backend's running task count. With backend
  autoscaling on, `backend_desired_count` is now only the size the service starts at:
  Application Auto Scaling owns the count after that, and an untargeted apply plans no
  change to it. Before, an apply put a scaled-up service back to the YAML count, and it
  dropped requests until autoscaling caught up.
- With autoscaling off, a changed `backend_desired_count` is still applied, now by
  `aws ecs update-service` during apply, so the AWS CLI must be available where
  terraform runs. A count changed by hand outside meroku is no longer set back until the
  YAML count changes. Turning autoscaling on or off never replaces the ECS service.

### Scheduled tasks: `dlq: true` creates the dead-letter queue
- `dlq: true` on a scheduled task creates `<project>-task-<name>-dlq-<env>` (SSE, 14-day
  retention), makes it the schedule's dead-letter target and lets the scheduler role send to
  that queue only. A launch the scheduler gives up on lands there with its error code.
- `dlq_arn` still works and now prints the `scheduled_task_dlq_arn` warning at generate.
  Setting both, or a blank `dlq_arn`, is refused. Configs without either render unchanged.

### Fixed
- An event task with `container_command` no longer fails with `Unsupported argument`:
  `modules/event_bridge_task` now accepts it and sets the container's `command`.
- A Go test now fails when `env/main.hbs` passes an argument its module does not declare.

### Also
- `task ci` runs every Terraform check `ci.yml` runs.

## v6.8.0

### Optional enhanced EventBridge bus: ordering, deduplication and sharing
- New `event_bus.type: classic | enhanced`. Without the key, or with `classic`, nothing changes:
  existing environments render the same Terraform and plan with no changes.
- `enhanced` creates an EventBridge V2 bus `<project>-<env>` (awscc provider) with one subscriber
  per subscription. A changed subscription is created before the old one is deleted, so a
  replacement has no gap; a consumer may see an event twice and dedups on the event `id`.
- `ordered: true` on a subscription delivers into a FIFO queue set. Events with the same
  `EventGroupId` arrive in order, and the dedup id is the event id. Removing a consumer's last
  ordered subscription takes two deploys: set `queue.fifo_retired: true` first. Standard queues
  are always kept.
- `share` gives other accounts, an OU or the organization publish and/or subscribe access through
  RAM. Removing or downgrading an entry revokes that account's subscribers in the same apply.
- Wildcard `detail_type` patterns become `prefix` (`job.*`) or `suffix` (`*.created`) on the
  enhanced bus; other `*` forms are refused at generate, because AWS subscriber filters have no
  wildcard.
- `meroku generate` decides from the deployed Terraform state. On a fresh checkout with a state
  bucket, the first generate of any env, classic included, reads the remote state and refuses if it
  cannot (log in once per machine).
- Web UI: choose the bus type, ordering and sharing per subscription, and send a Test Event with an
  event group.
- Org sharing has not been tested against a real organization (RAM sharing with the organization
  must be enabled). Details: `ai_docs/EVENTS.md`.

### Also
- CI takes each job's Go version from its module's `go.mod`.

## v6.7.2

### The local web server is hardened
- `meroku --web` and the main menu's web server now listen on `127.0.0.1` only. Every route
  (API, WebSocket and the page) goes through one access guard, and no route sends CORS headers.
- New `--listen <address>` flag to serve the UI on another interface, e.g. `--listen 0.0.0.0`.
  In that mode every request needs the per-run token in the URL printed at start. The mode is
  plain HTTP, so use it only on a trusted network, or use an SSH tunnel instead
  (`ssh -L 8080:localhost:8080 <host>`).
- The Vite dev server (`task web`) listens on localhost only.
- Details: `ai_docs/WEB_SERVER_ACCESS.md`.

## v6.7.1

### A hand-written YAML that leaves out optional workload or cognito keys now generates
- Ten values had no fallback, so a YAML at the current schema version that omitted one rendered
  `name = ` and `meroku generate` refused it. Each now falls back to its module's default:
  - `workload.bucket_public` → `false` (private bucket). The web S3 panel now shows a missing key
    as private too.
  - `workload.backend_image_port` → `8080`.
  - `workload.setup_fcnsns`, `enable_github_oidc`, `xray_enabled`, `install_pg_admin` → `false`.
  - `cognito.enable_dashboard_client`, `enable_user_pool_domain`, `backend_confirm_signup` → `false`.
- `cognito.enable_web_client` is now rendered as a bool, with `true` as the fallback. It used to
  be quoted, so a missing key rendered `""`, which passed generate and then failed `terraform plan`.
- YAML that sets these keys renders the same Terraform as before, so existing environments plan
  with no changes. One exception: `enable_web_client` loses its quotes.

## v6.7.0

### Backend IAM statements from every documented key reach the task role
- `workload.policy` is the one key for the backend's IAM statements. `workload.backend_policies`,
  documented before but never rendered, is moved into `workload.policy` by schema v33 (existing
  statements first) when the file is loaded, with a backup. The moved statements were never
  granted before; the next plan shows them as new grants. `meroku generate` refuses a
  `backend_policies` that is still present.
- `meroku generate` refuses a non-empty `workload.policies` (managed policy ARNs), which was
  also never rendered. Write the permissions as `workload.policy` statements, or attach a managed
  policy to the backend task role from `custom/post`.
- A `custom/pre` module that declares `output "backend_policies"` now has its statements added to
  the backend task role's policy. Its `resources` may name resources custom/pre creates in the
  same apply: the first plan works while those ARNs are still unknown. The list must have a fixed
  length with literal `actions`.
- Every backend statement, from the YAML or from custom/pre, is checked at plan: `actions` and
  `resources` must be non-empty, and a statement may not repeat a condition's test and variable.

## v6.6.1

### EC2 pool prices are cached on disk and refresh in the background
- The region's live on-demand prices are saved per AWS profile under the user cache directory
  (`meroku/ec2-on-demand-prices`). A restart of meroku prices a pool from that file at once
  instead of loading the Price List API again.
- Pool costs, `/api/pricing/rates` and the instance picker never wait for AWS. Prices missing
  or older than a day start one load in the background; the first request of a region with
  nothing cached answers from the dated table, where a type it lacks (`t3.small`) is unknown
  until the load ends. A load that fails is not retried for 5 minutes.
- `GET /api/pricing` reports `pricesRefreshing`, and each pool level reports `price_source`
  (`aws_api`, `cached` or `fallback`). The web UI asks again quietly while a load runs and
  shows the region's prices when it ends, without a reload.

## v6.6.0

### Configuration warnings in the web UI and before a deploy
- The warnings `meroku generate` prints (a service with no health check, an unused compute pool,
  a policy with a wildcard action, an overlapping VPC range and the rest) are now shown where the
  problem is. Generate still prints them in the same text and carries on.
- Web UI: the item with a warning is painted orange with a count badge, its sidebar lists the
  warnings with a "How to fix this" link, warnings that belong to no node are listed over the
  canvas, and the status line counts them. They refresh after each save.
- TUI: main-menu Deploy shows the warnings first, with "Cancel and fix" (the default) and
  "Proceed anyway", before anything is migrated or generated. Without a terminal, or with `CI`
  set, the warnings are printed and the deploy runs as before.
- New endpoint `GET /api/config-warnings?env=`. Docs: `ai_docs/CONFIG_WARNINGS.md`.

## v6.5.0

### HMAC keys in KMS
- `kms_keys` accepts `key_spec` `HMAC_224`, `HMAC_256`, `HMAC_384` and `HMAC_512`, which create
  an HMAC key (`GENERATE_VERIFY_MAC`) for machine-to-machine requests, such as HS256 tokens or
  signed requests between workloads. The secret never leaves KMS.
- Connections keep `sign`, `verify` and `both`: on an HMAC key `sign` grants `kms:GenerateMac`
  and `verify` grants `kms:VerifyMac`. A connected workload gets `KMS_<NAME>_KEY_ARN` only; an
  HMAC key has no public key, so `KMS_<NAME>_PUBLIC_KEY` is not set or reserved for it.
- A key's type, and so whether it is a signing or an HMAC key, cannot change once created; a
  changed `key_spec` is ignored and the plan warns, as before.
- The KMS keys node lists the HMAC types in their own group; the workload tab says
  "Create MAC" and "Check MAC" for an HMAC key.
- An environment with only signing keys plans no change.

## v6.4.0

### Event consumers can send to their own queue and dead-letter queue
- A workload with `events.subscribes` now gets `sqs:SendMessage` on its own main queue, so it can
  put a message back with `DelaySeconds` to retry it later, and `sqs:SendMessage`,
  `GetQueueAttributes` and `GetQueueUrl` on its own application DLQ, so it can dead-letter a
  message it can never process at once instead of failing it `max_receive_count` times. The
  delivery DLQ stays EventBridge's alone.
- Consumers get a new container variable, `EVENT_DLQ_URL`, the application DLQ's URL.
  `meroku generate` refuses `EVENT_DLQ_URL` in a consumer's YAML env vars, as it does
  `EVENT_QUEUE_URL`.
- A `policy` entry that granted these actions on a meroku queue ARN is no longer needed and can
  be removed once this version is applied.
- Rolling it out updates each consumer's inline events policy in place and gives each
  consumer one new task definition revision (the new variable). No schema migration.

## v6.3.1

### CI Lambda: untagged ECR pushes no longer deploy
- One `docker build` + `docker push` (buildx) pushes a tagged image index plus untagged child
  manifests (the platform image and an attestation manifest with no layers), and ECR emits a
  PUSH event for each. The untagged ones arrive with `image-tag: ""`, which the `ci_ecr_push`
  rule let through, and the Lambda deployed each by digest. The last event decided the task
  definition, so a service or scheduled task could end up pinned to the attestation manifest and
  fail with `CannotPullContainerError: ... mismatched image rootfs and manifest layers`.
- The rule now excludes `""` as well as `latest` (`anything-but = ["latest", ""]`), and the
  Lambda ignores any ECR push without a tag, so one build deploys once, from its tag.
- Rolling it out changes the CI Lambda's code and the `ci_ecr_push` rule pattern in place. No
  YAML change, no schema migration.

## v6.3.0

### Event subscriptions: wildcards and filters
- A `subscribes` entry's `detail_type` may contain `*`, a wildcard for any run of characters:
  `detail_type: "job.*"` renders EventBridge's `{"wildcard": "job.*"}` matcher. Without a `*`
  it stays an exact match. `detail_type_prefix` still works and refuses a `*`.
- Optional `filters: [{ field: detail.status, values: [done, failed] }]` (at most 5) match
  fields of the event's detail; a dotted path such as `detail.order.type` nests. A filter
  matches when the field equals one of its values.
- `meroku generate` refuses a filter field outside `detail`, empty or more than 10 values, the
  same field twice, a field inside another, and a `*` in a prefix. A `detail_type` of only `*`
  is allowed with a warning that the workload receives every event on that bus.
- An existing entry renders the same `main.tf` and the same rule pattern, so upgrading changes
  no rule. No schema migration. See `ai_docs/EVENTS.md`.

### Event publishing: wildcards
- A `produces` entry's `detail_types` may contain `*`: `order.*` lets the workload publish every
  `order.` event. Such an entry's policy matches with `StringLike`; an entry without `*` keeps
  `StringEquals`, so its policy is unchanged. A type of only `*` is refused; use `any: true`.
- The web UI edits an entry's event types in place, and a new entry starts with "Source
  required" off (`own_source_only: false`). An entry without the key still requires the
  workload's own source, as before.

## v6.2.0

### KMS signing keys
- `kms_keys` declares asymmetric KMS signing keys (`key_spec`, default `ECC_NIST_P256`), each
  with the alias `alias/<project>-<env>-<name>`. The backend, services, scheduled tasks and
  event tasks connect with `kms_keys: [{ name, access }]`, access `sign`, `verify` or `both`,
  which grants `kms:Sign` and/or `kms:Verify` (plus `kms:GetPublicKey` and `kms:DescribeKey`)
  on the task role, and sets `KMS_<NAME>_KEY_ARN` and `KMS_<NAME>_PUBLIC_KEY` (the PEM).
- A key is removed in two applies: `retired: true` takes away its connections, variables and
  grants and keeps the key; deleting the entry schedules the key's deletion with a 7-day
  window, cancellable with `aws kms cancel-key-deletion`.
- `meroku generate` refuses a malformed or duplicate key name, an unknown `key_spec`, a
  connection to an unknown or retired key, a bad `access`, a key connected twice to one
  workload, and a YAML variable or vault secret named like a variable a key gives that
  workload. A custom `.tf` that declares `module "kms_keys"` is refused too.
- `local.bridge.kms_key_arns` lists every key's ARN by name. No schema migration: an absent
  block creates nothing. See `ai_docs/KMS_KEYS.md`.
- AWS cannot change a key's type, so a changed `key_spec` on a created key is ignored and
  the plan warns; to change the type, add a new key, move the workloads, retire the old one.
- Web UI: a "KMS keys" node (add with a default name `key<n>`, choose the type, retire,
  restore, delete) and a "KMS keys" tab on every workload (connect with sign, verify or
  both, showing the variables it gives). Every workload's env editor warns about a variable
  that a connected key already sets.

## v6.1.0

### Breaking
- Every vault needs a `secrets` list: `vaults: [{ name: shared, secrets: [api_key] }]`.
  `meroku generate` refuses a vault without one, which is every vault v6.0.0 wrote. Open the
  Vaults tab and use "Import names from AWS" to fill the list from the parameters already
  under the vault's path, then apply. Each connected workload gets one new task definition
  revision (`valueFrom` is now the parameter's ARN). No migration writes the list, because
  only SSM knows the names. A vault secret name is lower case: `^[a-z][a-z0-9_]{0,62}$`.

### Vaults
- A vault's secret names are declared in the YAML, and only those reach the connected
  workloads; their values are set, replaced and deleted from the Vaults tab and never read
  back. Terraform no longer discovers a vault's secrets from SSM, so the names are known on every
  plan, and a declared secret with no value yet is a plan warning naming the vault and the
  secret. `meroku destroy` keeps the values.
- `meroku generate` now refuses the vault name collisions it can see in the YAML: an `env`
  secret on a connection without a prefix, two vaults giving one workload the same
  variable, and a vault secret with the name of the workload's YAML variable or of one
  meroku sets for it.

## v6.0.3

### Pricing
- The console no longer prints a line for every cost meroku works out (EC2 pool, ECS, RDS,
  Aurora, S3), which filled it each time the web UI loaded. Failures, such as an instance
  type with no price, are still reported, once.

## v6.0.2

### Web UI
- The service Database tab and the Neon panel write each change to the YAML as you make
  it, like every other tab. The "Save database access", "Save Neon settings" and "Discard
  changes" buttons are gone. A name that is not valid yet is shown with its error and not
  written.
- A change that replaces something asks first, at the moment you make it: moving a service
  to another database (its login role is replaced), switching the Neon project or mode,
  and Disconnect Neon. Cancel puts the control back.

## v6.0.1

### Pricing
- The first price request of a region waits up to 15 seconds for the region's live EC2
  prices instead of answering from the table. In v5.7.1 that first answer had no price for
  types the table lacks (`t3.small`), and the canvas kept showing it until the next request.
  Later requests read the cache, which lasts a day.

## v6.0.0

Six things projects wrote by hand in `custom/` Terraform are now YAML settings, each with
an editor in the web UI. All of them deploy in one apply.

### Breaking changes

These affect event-driven services, and anything that relied on the broad permissions
task roles used to have.

- **PutEvents is strict.** A workload may publish only what it declares in
  `events.produces` (detail-types, `own_source_only`, or `any: true`). Anything else gets
  `AccessDenied`. There is no migration: add `events.produces` before upgrading.
- **Task roles no longer get the AWS managed `CloudWatchFullAccess`.** It also granted
  `events:*`, `sns:*`, `logs:*` and CloudWatch reads. Task roles now get an inline
  `cloudwatch` policy: `cloudwatch:PutMetricData` and log writes to the workload's own log
  group (with `xray_enabled`, also the Container Insights and `/aws/ecs/application/metrics`
  log groups). meroku-managed SNS keeps working: FCM push on the platform application ARN,
  and `sns:Publish` on extension topics with `add_to_backend_env`. Application code that
  reads logs or alarms, writes other log groups or publishes to other SNS topics needs a
  `policy` block. On the first apply the managed policy is detached and the inline one
  created; logs and metrics a container ships itself may drop for a few seconds.
  Execution roles are unchanged.
- **Turning `event_bus.enabled` on replaces event-task rules** and moves `EVENT_BUS_NAME`
  to the project bus `<project>-<env>`.

### Generate now refuses

Each error names the YAML field and the fix.

- A workload named `backend`, `vault`, `task` or `shared`, or two workloads of any kind
  with the same name.
- `AWS_S3_BUCKET` in `workload.backend_env_variables` (meroku already sets it, so the
  container got it twice). On a service or task your value is kept, with a warning.
- A YAML env var named `DATA_BUCKET_NAME`, `DATA_BUCKET_PATH` or `DATA_BUCKET_SHARED_*`;
  `EVENT_QUEUE_URL` on an event consumer; `VALKEY_*` on a workload in `valkey.access`.
- Two event tasks whose rules have the same name on the same bus.
- An `extensions.sns_topics` entry named `alerts` in an env with event consumers.
- A custom `.tf` file declaring `module "data_bucket"`, `"vaults"`, `"events"` or
  `"valkey"`, or a local `workload_roles`, `workload_extra_env` or `workload_extra_secrets`.
- A `policy` statement with empty actions or resources.
- An Amplify rule that targets the backend with a path starting with a public service's
  name (`/api/<*>` → backend while a public service `api` exists): the service's route
  wins, so the rule never reached the backend. Target the service, or set `path`.

### Amplify rewrites
`amplify_apps[].custom_rules`: a `target`, or a `workload` (backend or a public service)
resolved to the API host for the env's ingress mode. App-level `environment_variables`
now render; before, they were dropped.

### Private data bucket
Every env gets a versioned, TLS-only private bucket `<project>-data-<env>-<account>`.
Each workload reads and writes its own folder `<name>/`; `data_bucket.shared` adds
`shared/<name>/` folders with `read_write` and `read` lists. Containers get
`DATA_BUCKET_NAME`, `DATA_BUCKET_PATH` and `DATA_BUCKET_SHARED_<NAME>`. Services and tasks
also get object read-write on the backend bucket on their task role, and `AWS_S3_BUCKET`;
the bucket grant on service execution roles is removed.

### IAM policy on services and tasks
`policy` on `services[]`, `scheduled_tasks[]` and `event_processor_tasks[]`, the same
statement shape as `workload.policy` (`effect`, `actions`, `resources`, `conditions`).
A backend statement with `effect: Deny` or `conditions` now deploys as written; before, it
deployed as an unconditional Allow.

### Vaults
`vaults: [{name}]` are shared SSM paths `/<env>/<project>/vault/<name>/`. A workload's
`vaults` entry connects one with `read` or `read_write` (Put, no Delete) and an optional
variable prefix. Name collisions with env vars, `ENV` or other vaults fail at plan.

### Events
`event_bus.enabled` creates the project bus. `events.subscribes` on the backend or a
service gives it its own SQS queue (`EVENT_QUEUE_URL`, SSE-SQS), an app DLQ, a delivery
DLQ and alarms to the `<project>-<env>-alerts` topic. Event-task rules take a `bus`.

### Valkey
`valkey.enabled` creates a serverless Valkey cache (`engine_version` 7, 8 or 9,
`max_storage_gb`). Workloads in `valkey.access` reach it by security group and get
`VALKEY_URL`, `VALKEY_HOST` and `VALKEY_PORT`.

### Fixes
- Services' SES grant is on the task role, where the container can use it.
- Event tasks read their own secrets and the EventBridge target can start them.
- A service's env-file grant covers its own files only.
- Saving from the web UI keeps `policy`, `efs`, autoscaling targets and task env vars.
- Scheduled and event tasks get `SQS_QUEUE_URL`, and in a `cross_account` ECR env they pull
  their image from the source account (before, the image was empty).
- A new scheduled or event task has its `ENV` secret on the first apply.
- Task modules and `env_secret_check` require Terraform 1.10 or newer, as every env
  already did. CI runs Terraform 1.10.5.

## v5.7.1

### Neon
- An existing database whose name has hyphens or upper case (`chekku-bridge-dev`) can be
  used. A database meroku creates still takes lower-case letters, digits and underscores.
- The Database tab lists the database's existing schemas to pick from, and still lets you
  add a new one. It also shows the login role meroku creates for the service.
- "Remove Neon" is now "Disconnect Neon": the project and its data stay in Neon.

### Pricing
- EC2 capacity pools are costed at the region's live on-demand prices, which meroku already
  reads from AWS for the instance-type list. Before, only a dozen types had a price, at
  us-east-1 rates, and any other type (`t3.small`) showed as unknown.

### Web UI
- Removed the per-service "API Gateway Custom Domain" switches. They wrote a setting
  nothing reads, so they never changed anything.

## v5.7.0

### Neon Postgres

An environment can create or reuse a [Neon](https://neon.com) project and its
databases, and give each service its own database login.

```yaml
neon:
  mode: create              # or reuse, with project_id and pg_version (14-18)
  project:
    name: myapp-dev
    org_id: "org-placeholder-000"
    region_id: aws-us-east-1
    pg_version: 17          # 15-18, default 17
  databases:
    - name: app
      create: true
workload:
  backend_neon:
    database: app
    access: readwrite     # or readonly
    schemas: [public]
```

- Each service with `neon` (`workload.backend_neon`, `services[].neon`) gets its own
  role with the access it asks for on its schemas, and a `DATABASE_URL` SecureString
  in SSM at `/<env>/<project>/<service>/database_url`, on the pooled host with
  `sslmode=require`.
- Login is `NEON_API_KEY` or the Neon CLI login (`neon auth`). The token is never
  written to disk.
- meroku never deletes a Neon project or database. What it stops managing is listed by
  `meroku neon kept <env>`, with the command to delete it by hand.
- The deploy runs in two Terraform steps and needs Terraform 1.14 or later.
- Web UI: a Neon node, a Database tab on each service, lines from services to Neon, and
  `DATABASE_URL` shown on the Parameters tab.
- Schema v32. Full guide: `ai_docs/NEON.md`.

## v5.6.0

### ALB settings

Four optional keys tune the ALB. Each defaults to what meroku did before, so an
environment that sets none of them plans no change.

```yaml
alb:
  enabled: true
  ssl_policy: ELBSecurityPolicy-TLS13-1-2-2021-06   # default ELBSecurityPolicy-2016-08
  deregistration_delay: 30                          # 0-3600, default 300
  remove_api_gateway: true                          # default false
workload:
  backend_health_check_grace_period: 120            # used only with the ALB on
```

- `ssl_policy` sets the HTTPS listener's TLS policy.
- `deregistration_delay` sets the draining time of every ALB target group.
- `backend_health_check_grace_period` sets the backend service's health check grace
  period, so a slow-starting backend is not stopped by its first ALB health checks.
- `remove_api_gateway` stops creating the API Gateway API, stage, access-log group and
  VPC Link while the ALB serves the API. `meroku generate` refuses it with the ALB off,
  with a `network_access: full_open` service, or with SNS webhooks. The
  `api_gateway_endpoint` and `api_gateway_id` outputs become `""`. Turning it back off
  creates a new API with a new execute-api URL.

### api_domain no longer stops resolving when the ALB is switched

`api_domain` is now one Route 53 record in both ingress modes. Turning `alb.enabled` on
or off updates its alias in place, where it used to delete one record and create
another. Existing ALB environments see `aws_route53_record.alb_alias has moved to
aws_route53_record.backend` and no change. The API Gateway API, stage, log group and
backend VPC Link likewise move to `[0]` addresses with no change.

See `ai_docs/ALB_SETTINGS.md`.

## v5.5.0

### GitHub Actions runners on CodeBuild

A new optional `github_runners` block gives an environment its own GitHub
Actions runners. Each job runs in a fresh CodeBuild container in the
environment's AWS account, and nothing runs or is billed between jobs.

```yaml
github_runners:
  enabled: true
  token_secret: meroku/github-runners/myapp-dev   # Secrets Manager secret with the GitHub token
  vpc_access: false
  runners:
    - name: default
      repository: example-org/some-repo           # or organization: example-org
      compute_type: BUILD_GENERAL1_SMALL
      docker: true
      env_variables:
        - name: FOO
          value: bar
      secrets:
        - name: DB_PASSWORD
          ssm: /myapp/dev/db_password
        - name: API_KEY
          secrets_manager: myapp/dev/api:key
```

A workflow job selects a runner with the label the environment outputs as
`github_runner_labels`:

```yaml
runs-on: codebuild-myapp-gh-default-dev-${{ github.run_id }}-${{ github.run_attempt }}
```

- Each runner is a CodeBuild project with a webhook on queued workflow jobs.
  Terraform creates the GitHub webhook with the `integrations/github` provider.
  The token is read from `token_secret` through an ephemeral resource, so it is
  in neither the plan nor the state.
- A repository runner needs a token with `repo`; an organization runner also
  needs `admin:org_hook`. All runners in an environment belong to one GitHub
  owner.
- `secrets` resolve from Parameter Store or Secrets Manager when the build
  starts, and their values never reach Terraform state.
- `vpc_access: true` runs builds in the private subnets, for jobs that must
  reach RDS or internal services. CodeBuild gives a build in a VPC no public IP,
  so `meroku generate` refuses it unless `egress_strategy` is `nat_gateway` or
  `nat_gateway_ha`.
- The runner's IAM role cannot deploy. Deploys keep using the GitHub OIDC role.
- To remove runners, set `enabled: false` and apply before deleting the block.

No schema migration: the block is optional. See
[ai_docs/GITHUB_RUNNERS.md](./ai_docs/GITHUB_RUNNERS.md).

## v5.4.3

### Moving a service onto an EC2 pool no longer fails at UpdateService

ECS now turns Availability Zone rebalancing on for new services by default, and
refuses it with any placement strategy but spread by availability zone. Pool
workloads bin-pack on memory, so moving a deployed Fargate service onto a pool
failed mid-apply with `InvalidParameterException: ... Availability Zone
Rebalancing only supports availability zone spread as task placement strategy`.

The backend and every service on a pool now set
`availability_zone_rebalancing = "DISABLED"`. Fargate workloads are unchanged.
See [ai_docs/EC2_COMPUTE_POOLS.md](./ai_docs/EC2_COMPUTE_POOLS.md#az-rebalancing-is-off-on-pool-workloads).

## v5.4.2

### A temporary EC2 launch failure no longer fails the deploy

Creating a compute pool no longer fails the apply when the ASG's first launch
fails and its retry succeeds. The common case is the first pool in an AWS
account: AWS creates the Auto Scaling service-linked role as the ASG is
created, and the launch a few seconds later fails with `Authentication Failure.
Launching EC2 instance failed.` while that role propagates. The provider's
capacity wait ended the apply on that first failure and tainted the ASG.

The provider's wait is now off (`wait_for_capacity_timeout = "0"`), and
`terraform_data.pool_capacity` runs `modules/workloads/scripts/asg-capacity-wait.sh`
instead. It polls until `min_size` instances are InService, prints each failed
launch and waits it out, and fails only if the ASG is still short after 15
minutes, with the last reason AWS gave. It needs `/bin/sh` and AWS CLI v2, as
the SES merge script does.

An environment that already hit the failure has a tainted ASG: once it has an
InService instance, run `terraform untaint` on it before the next apply. See
[ai_docs/EC2_COMPUTE_POOLS.md](./ai_docs/EC2_COMPUTE_POOLS.md#waiting-for-capacity).

## v5.4.1

### `ENV` is reserved for the SSM parameter meroku creates

meroku creates the SSM parameter `/<env>/<project>/<service>/env` for every
service (and `.../backend/env`, `.../task/<task>/env`). It reaches the container
as the secret `ENV`, and its value is set at runtime with `aws ssm put-parameter`
and picked up when the tasks restart, without a new task definition.

Setting `ENV` in `env_vars` as well puts the name in both the container's
environment and its secrets, which ECS refuses. Until now that surfaced as a
plan failure whose advice, to delete the parameter, could not work: Terraform
recreates it. `meroku generate` now refuses `ENV` in `env_vars`,
`backend_env_variables` and task `environment_variables`, and names the
parameter to set instead. The plan-time message says the same for `ENV`.

`ai_docs/YAML_SPECIFICATION.md` showed `env_vars` as a list of `name`/`value`
entries. That form renders as variables literally called `name` and `value`;
the spec now shows the map form. See
[ai_docs/CONTAINER_ENV_AND_SSM.md](./ai_docs/CONTAINER_ENV_AND_SSM.md).

## v5.4.0

### Fix with AI opens Claude Code in herdr as well as tmux, with the meroku skills

"Fix with AI" now opens Claude Code in a pane to the right inside
herdr as well as tmux. When one runs inside the other,
`TERM_PROGRAM` picks the inner one. In herdr, meroku waits for the new shell's
prompt before it types the command and checks that Claude Code started; if it
did not, it says so and leaves the command typed in that pane.

Claude Code starts with the `meroku@magus` plugin enabled for that session, so
the `meroku:troubleshoot`, `meroku:yaml` and `meroku:meroku` skills load when the
plugin is installed. Without it, Claude tells you once how to install it:

```
claude plugin marketplace add MadAppGang/magus
claude plugin install meroku@magus
```

The briefing still holds the full rules, so nothing changes when the plugin is
missing. Outside herdr and tmux, meroku prints the briefing path and the
`claude` command to run, as before. See
[ai_docs/CLAUDE_CODE_HANDOFF.md](./ai_docs/CLAUDE_CODE_HANDOFF.md).

## v4.13.0

### Backend container health check and deployment circuit breaker

Two optional keys under `workload:`:

```yaml
workload:
  backend_health_check:
    command: "curl -fsS http://localhost:8080/health/live || exit 1"  # or ["CMD", "/app/healthcheck"]
    interval: 30       # optional, default 30
    timeout: 5         # optional, default 5
    retries: 3         # optional, default 3
    start_period: 60   # optional, default 60
  backend_circuit_breaker:
    enable: true       # optional, default true
    rollback: true     # optional, default true
```

`backend_health_check` becomes the `healthCheck` of the backend container, so ECS
replaces a task whose container stops answering. `backend_circuit_breaker` becomes
the `deployment_circuit_breaker` of the backend ECS service, so a deployment whose
tasks keep failing stops and rolls back. To turn a breaker off, set `enable: false`;
removing the key leaves AWS as it was. The web app's backend panel has a health
check command field and a "Roll back failed deployments" switch.

An environment without the keys generates the same `main.tf` as v4.12.1 and plans
no change. See [ai_docs/BACKEND_HEALTH_CHECK.md](./ai_docs/BACKEND_HEALTH_CHECK.md).

## v4.12.1

### Fixed: SES global settings edited in the web app now reach Terraform

The web app saved the SES global settings as `global_enable_mail_from`,
`global_mail_from_subdomain`, `global_dmarc_policy` and `global_dmarc_rua_email`,
which nothing reads, so a MAIL FROM or DMARC choice made there never applied.
It now saves `enable_mail_from`, `mail_from_subdomain`, `dmarc_policy` and
`dmarc_rua_email`, the keys generate reads. The panel shows the value in force,
lists any old `global_*` values as never applied, and its "Apply these settings"
button moves them to the real keys. Nothing changes for an environment until a
setting is saved.

## v4.12.0

### SES DNS records in zones meroku did not create keep other people's values

Until now, meroku replaced the whole TXT record set at the domain, at
`_amazonses.<domain>` and at `_dmarc.<domain>` for every SES domain with a
zone. In a zone it did not create, that removed values other services had put
there. Destroying the domain deleted those sets, including the other values.

meroku now decides, per SES domain, whether it created the zone:

- **Zone meroku created** (an additional domain with `create_zone: true`, the
  main domain with `create_domain_zone: true`, or a delegated `<env>.` zone).
  Nothing changes: the YAML is the whole truth, and the generated Terraform
  is byte-identical to v4.11.1.
- **Zone meroku did not create** (`ses.domains[].zone_id`, an additional domain
  with `zone_id`, or the main domain without `create_domain_zone`). meroku adds
  and removes only its own values: the SPF value, `apex_txt_values`, the
  verification token, the DMARC value and the new `txt_records`. Every other
  value in the zone stays, on apply and on destroy.

A domain can publish only one SPF and one DMARC record. If one that meroku did
not write already exists, plan refuses until the YAML says what to publish:
`spf_record` (the error suggests the live value with `include:amazonses.com`
added) or `dmarc_policy` / `dmarc_rua_email`. meroku does not restore a
replaced value on destroy.

**First plan after upgrading**, for envs with a zone meroku did not create:
the old record resources show as **forget (kept in AWS)**, not delete. They
leave Terraform state and stay in Route53, and the new resources take the
values over in place. Nothing is deleted from DNS.

**New requirement** where Terraform runs for those envs: a POSIX `/bin/sh` and
AWS CLI v2. meroku edits the shared record sets with
`modules/ses/scripts/route53-txt.sh`, using the same credentials as the
provider.

### Extra TXT records under an SES domain

`ses.domains[].txt_records` lists TXT records at names under the domain, for
example Google Workspace's `google._domainkey`:

```yaml
ses:
  domains:
    - domain: example.com
      txt_records:
        - name: google._domainkey
          values: ["v=DKIM1; k=rsa; p=FAKEKEYDONOTUSE"]
          ttl: 3600   # optional, default 600
```

`name` is relative to the domain. Generate refuses `@`, the domain itself,
`_amazonses`, `_dmarc`, the MAIL FROM subdomain, a name used twice, an SPF
value, and values that break the `apex_txt_values` rules.

### Web app

The SES panel gains an "Email sender records" section per domain: a note
saying who owns the zone's records, a "Who sends email from this domain?"
choice (only this app; this app and the services the domain already uses;
Google Workspace; Microsoft 365; or a record you write), the TTL, and
editors for the other text values at the domain and extra text records, with
a Google Workspace DKIM preset. It reads the live records through the new
read-only `GET /api/ses-dns`. Values reach the YAML only once they are valid.

### AWS provider 6.x

Generated envs and all modules now use `hashicorp/aws ~> 6.0`, and generated
envs require Terraform `>= 1.10.0`. `data.aws_region.current.name` became
`.region` throughout. When an env's lock file pins provider 5.x, meroku runs
`terraform init -upgrade` before plan, and a lock mismatch error now suggests
the same command.

### Plan viewer

Instances in `removed { lifecycle { destroy = false } }` blocks show as
`⊘ FORGET (kept in AWS)` and are no longer counted as deletions.

### Known limitation

In a zone meroku did not create, removing `spf_record` after meroku published
a custom value is refused at plan, because the live value looks foreign. Set
`spf_record: v=spf1 include:amazonses.com ~all` once to return to the default,
then the key can be removed. Nothing is changed when plan refuses.

See [SES DNS ownership](./ai_docs/SES_DNS_OWNERSHIP.md).

## v4.11.1

### Choose what the SES domain's apex TXT record holds

For every SES domain with a `zone_id`, meroku writes the TXT record at the
domain itself as `v=spf1 include:amazonses.com ~all`, TTL 600, and replaces
whatever TXT values were there. On a domain that also sends mail through
another provider, such as Google, applying that removed the other provider
from SPF.

Three optional keys under `ses.domains[]` set that record:

- `spf_record`: the full SPF value, for example
  `v=spf1 include:_spf.google.com include:amazonses.com ~all`.
- `spf_ttl`: the TTL of the record set. `0` is accepted as a value.
- `apex_txt_values`: other TXT values to keep at the domain, such as
  `google-site-verification=...`. They go into the same record set, with the
  same TTL.

A YAML without these keys generates exactly the same Terraform as before.

Route53 keeps one TXT record set per name, and meroku replaces it whole, so
**list every TXT value at the domain that you need kept**. An unlisted one is
still removed on apply. Records at other names, such as
`google._domainkey.<domain>`, are never touched.

A value longer than 255 characters is split into 255-character strings
automatically. A value you have already split with the delimiter `" "` is
kept as written. Plan refuses:

- an `spf_record` that does not start with `v=spf1`;
- an `apex_txt_values` entry that is empty, or is itself an SPF record, because
  two SPF records at one name break SPF for the domain;
- a value holding a character outside printable ASCII (write it as an octal
  escape such as `\344`), or a `"` that is not part of a `" "` delimiter;
- a split that would land inside a `\` escape;
- an `spf_ttl` that is negative or not a whole number.

The MAIL FROM subdomain's SPF record stays `v=spf1 include:amazonses.com ~all`,
because only SES sends from it.

## v4.11.0

### New environments get their own network range

Every custom-VPC environment used to get `10.0.0.0/16`. Two environments with
the same range can never be connected by VPC peering or a Transit Gateway, and
a VPC's range cannot be changed without rebuilding the VPC and everything in
it.

- A new environment now gets a random free `/16` from `10.0.0.0/8`, written
  into its YAML. It never takes a range another environment of the project
  uses. Existing environments keep their `vpc_cidr`; an environment without
  the key still builds `10.0.0.0/16`.
- `meroku generate` refuses a `vpc_cidr` that is not a private IPv4 network
  address, is outside `/16` to `/19`, or lies in `172.16.0.0/12`,
  `169.254.0.0/16` or `198.19.0.0/16`. A range shared with another environment
  is a warning. `allow_vpc_cidr_override: true` turns the checks off for an
  environment already deployed with a range the rules now refuse.
- `meroku vpc-cidr check|suggest|assign <env> [--aws] [--force]` checks a
  range, suggests a free one, or writes one. `--aws` also avoids every VPC in
  the environment's AWS account and in each other environment's account.
  `assign` writes only to an environment that is not deployed yet, unless
  `--force` is given.
- The web UI has a "Network range" card: five ready ranges to pick from, and a
  manual field that shows what is wrong as you type.

## v4.10.4

### Fixed: the old task is stopped after a service leaves the ALB (MTL-359)

Moving a service from `public` or `full_open` to `internal` or `none` in an
ALB project deleted its target group in the same apply. Terraform deleted it
before the ECS service update, and ECS then never stopped the old task: it
kept running until someone ran `aws ecs stop-task`.

The target group now exists for every service while `enable_alb` is on,
whatever `network_access` says. Only the listener rule and the service's
`load_balancer` block follow `network_access`. ECS now deregisters and stops
the old task by itself, about 1-2 minutes after the new task is running.

An environment that already moved a service to `internal` or `none` on
v4.10.0 to v4.10.3 gets a one-time plan that creates an empty target group for
that service. Nothing is destroyed or exposed.

## v4.10.3

### `meroku update-infra` is now `meroku update`

The command that brings a project's `infrastructure/` up to the binary's
version is now called `meroku update`. The upgrade steps are:

```bash
brew upgrade meroku
meroku update
meroku generate dev
```

`meroku update-infra` still works, but it is no longer listed in `meroku help`.
The message meroku prints when `infrastructure/` is older than the binary now
names `meroku update`.

## v4.10.2

### meroku refuses to generate against an older `infrastructure/`

Homebrew upgrades the meroku binary, but a project's `infrastructure/` folder
(meroku's Terraform modules) changes only when you update it. A newer binary
used with older modules wrote settings the modules did not know, and Terraform
dropped them without a message. Setting `network_access` on a project still at
v4.9.0 modules gave a plan with "No changes".

Generation now stops when `infrastructure/version.txt` is older than the binary:

```
infrastructure/ is v4.9.0, meroku is v4.10.2.
...
Update it to match this binary:

    meroku update-infra
```

Set `MEROKU_ALLOW_INFRA_MISMATCH=1` to generate against older modules on
purpose. If `infrastructure/` is newer than the binary, meroku only warns.

### `meroku update-infra`

Replaces `infrastructure/` without the interactive "Check for updates" screen,
so scripts, CI and agents can use it. With no argument it installs the release
that matches the binary (tag `v<version>`), so the binary and the modules always
match. `meroku update-infra main` or any tag or branch also works.

The old copy stays in place until the new one is fully downloaded. Before, the
update deleted `infrastructure/` first, so a failed download (no network, or a
tag that does not exist) left the project with no modules. A symlinked
`infrastructure/` (a developer's meroku checkout) is refused rather than
replaced. The same safer update is used by the TUI.

## v4.10.1

### Health check examples that work on slim images

The v4.10.0 example for `health_check_command` used `wget`. Slim and
distroless images (`oven/bun:*-slim`, `node:*-slim`, `python:*-slim`,
`gcr.io/distroless/*`) usually have neither `wget` nor `curl`, so that check
fails on every probe and ECS restarts the task in a loop.

`ai_docs/SERVICE_NETWORK_ACCESS.md` now shows how to check an image for these
tools, and gives probes that use the runtime already in the image (Bun, Node,
Python), with no shell needed:

```yaml
health_check_command: ["CMD", "bun", "--eval", "await fetch('http://127.0.0.1:8080/health/live').then(r => process.exit(r.ok ? 0 : 1))"]
```

If the Dockerfile has a `HEALTHCHECK`, copy its command. ECS ignores that line,
but the command is known to work in the image. The warning meroku prints for an
`internal` or `none` service without a health check no longer suggests `wget`.

## v4.10.0

### Choose who can reach each service: `network_access`

Each service in `services:` takes a new `network_access` field:

```yaml
services:
  - name: magento-bridge
    network_access: internal
    health_check_command: "wget -qO- http://localhost:8080/health/live || exit 1"
```

| Value | Reachable from |
|---|---|
| `public` (default) | Only the project's front door: the ALB when `enable_alb` is on, otherwise API Gateway |
| `internal` | Only inside the VPC. No ALB rule, no API Gateway route |
| `full_open` | The front door, and the container port on the task's public IP from anywhere (the old behaviour) |
| `none` | Nobody. For workers |

No value changes outbound traffic or the task's public IP, so image pulls from
ECR, SSM and CloudWatch Logs work as before.

**Upgrading changes nothing.** Schema v30 writes `network_access: full_open`
onto every existing service, so your next plan for an untouched environment
shows no change. Change the value to tighten a service. New services default to
`public`. Before you apply a change from `full_open` to `internal`, check that
the plan updates the ECS service in place.

Two holes are closed for services that are not `full_open`:

- Every service used to get a route on API Gateway's public `execute-api` URL,
  even in ALB projects. `internal` and `none` services no longer get one.
- Moving a service to `none` now really removes its ingress rule. Before, a
  security group left with no rules kept the old ones.

### Container health check: `health_check_command`

Optional, per service. A string runs through the container's shell:
`"curl -f http://localhost:3000/health/live || exit 1"`. For an image with no
shell, give a list: `["CMD", "/app/healthcheck"]`. `internal` and `none`
services are no longer behind the ALB, whose health check was the only one
meroku set up, so meroku warns when they have none. meroku does not make one up,
because the command has to exist in the image.

The web UI's service panel has a Network Access selector.

### Custom Terraform is additive only

`docs/CUSTOM_EXTENSIONS.md` now says so: custom Terraform can add resources but
cannot change or remove what meroku's modules create.

## v4.9.0

### "Fix with AI" opens Claude Code instead of meroku's own AI

meroku no longer calls the Anthropic API and no longer asks for
`ANTHROPIC_API_KEY`. Its built-in AI features are gone: the troubleshooting
agent, the one-shot AI Help, the plan "explain" page, the AWS SSO AI agent and
the API-key startup screen. Their instructions had gone stale; the agent was told
to run a `--generate` flag that does not exist.

In their place, `[a] Fix with AI (Claude Code)` on the failed apply, plan and
destroy screens, "🤖 Fix with AI (Claude Code)" in the main menu, and the AWS SSO
checks all do the same thing. meroku writes a briefing to
`<project>/.meroku/claude/<time>-<operation>.md` and starts Claude Code beside
itself:

- inside tmux, in a new pane split to the right, in the project root;
- otherwise it prints the briefing's full path and the command to run.

The briefing is built into the meroku binary, so it matches the version you run.
It says what meroku is and how it runs, where it ran (env, AWS profile, region and
account from your env YAML), and what failed, including provider errors that are
not tied to a resource and Terraform's stderr. It tells Claude not to fix the
problem directly in AWS and not to edit the generated Terraform in `env/<env>/`.
The fix is one of: a bug fix in meroku, a manual step agreed with you for an edge
case meroku cannot migrate, or a change to the env YAML followed by a rerun.

The `.meroku/` folder ignores itself in git, and briefings are readable only by
you, because they can contain raw error output.

### Deploy failures no longer end meroku

Generation, migration, pre-flight, OIDC and DNS failures in a deploy used to exit
the process. They now print the failing step and offer `[a] Fix with AI` or
`[Enter]` to go back to the menu. Cancelling the DNS setup screen returns to the
menu. `meroku generate`, `meroku migrate` and `meroku dns` still exit with status 1
on failure.

### Other changes

- After you hand a failed plan to Claude, meroku no longer runs its automatic
  `terraform init` recovery on the same directory.
- `a` pressed while an apply is still running no longer starts a second apply.
- The custom Terraform panel in the web UI no longer has the "Copy AI Prompt"
  button.
- Project setup and update checks use `github.com/MadAppGang/meroku` directly
  instead of the repository's old name.

## v4.8.5

### Enter on the Apply Complete screen returns to the main menu

After an apply finished, the footer offered `[Enter] Continue`, but the apply
view had no Enter handler, so the key did nothing. `Esc` switched to the plan
dashboard instead of the menu, and only `q` or `Ctrl+C` left the viewer.

Enter now leaves the viewer once terraform has exited, after a successful apply
and after a failed one, and meroku prints "Returning to main menu...". While an
apply is still running, Enter does nothing. After a failed apply, `s` still
launches the AI agent.

## v4.8.4

### CI can push to an external backend image repository, when you say so

The GitHub Actions role's ECR grant covered only this project's
`<project>_backend`, `<project>_service_*` and `<project>_task_*` repositories.
`workload.backend_external_docker_image` never reached the policy, so a project
whose CI pushes to that repository failed at the push step with AccessDenied,
and meroku applied the setting without a word.

A new workload setting, `github_push_external_image` (default `false`), adds
that one repository, by exact name, to the existing grant. It applies only when
the image is an ECR repository in this account and this region. An image in
another account or region, or outside ECR, gets nothing: an IAM grant here
cannot reach it. The grant is not automatic because the image may be another
team's, and an automatic grant would let this project's CI overwrite it.

When the image is an ECR repository in this account and region, GitHub OIDC is
on and the flag is off, generation prints:

    workload.backend_external_docker_image: CI cannot push to <repo>; set github_push_external_image if CI builds this image

An image that names one of this project's own prefixed repositories does not
warn; the existing grant already covers it.

The grant also gains `ecr:GetDownloadUrlForLayer`. A plain push does not use it,
but a build that pulls layers from ECR does: `cache-from type=registry`, or a
Dockerfile `FROM <ecr image>`.

No schema migration. Existing projects render the flag as `false`, and their
policy changes only by the added action.

## v4.8.3

### A deploy no longer reports its own old GitHub Actions role as another project's

Until December 2025 `modules/workloads` named the GitHub Actions role
`GithubActionsRole` in every project. Environments deployed then still hold a
role with that name, untagged, until an apply renames it to
`<project>-<env>-github-actions-role`. The subject overlap scan recognised its
own roles only by the name the current module computes, so it reported that role
as "another project in this account" and the deploy that would rename it stopped
at the overlap prompt.

The scan now also reads this environment's Terraform state, and every
`aws_iam_role` in it counts as its own, whatever it is called. The read uses the
environment's `aws_profile`, as the IAM listing does. A role the state does not
hold is still reported, so a different project that kept the old name is not
hidden. If the state cannot be read, the scan says so (`state_unreadable`)
instead of quietly falling back.

That role usually still trusts meroku's old default, `repo:MadAppGang/*`. An
org-wide subject that only the deployed role carries, and that
`workload.github_oidc_subjects` no longer lists, is now a warning saying the
deploy removes it, not a prompt: stopping the deploy would keep the org-wide
trust policy live. An org-wide subject still in the configured list asks as
before.

The apply replaces the old role, so a workflow that assumes
`role/GithubActionsRole` has to point at the new name once it has run.

## v4.8.2

### Upgrading a pre-v17 SES setup no longer recreates it

Before Schema v17 the `ses` module held one domain, so its resources sat at
unkeyed addresses such as `module.ses.aws_ses_domain_identity.domain`. v17 keyed
every resource by domain name, and nothing told Terraform the old and new
addresses were the same object. The first plan after upgrading destroyed the
live SES identity, its DKIM tokens and its DNS records and created them again for
the same domain. Mail stopped until SES re-verified the domain. The DNS records
carry `allow_overwrite`, so a create could upsert the record and the unordered
destroy of the old address could then delete it.

`env/main.hbs` now renders `moved` blocks for all 11 addresses the module has
ever had without a key: the identity, DKIM, the verification and DKIM records,
SPF, DMARC and the three MAIL FROM resources. A move whose source is not in state
does nothing, so projects created on v17 or later plan exactly as before.

The key is the domain the module receives, resolved once in Go
(`assignSESPrimaryDomain`) and read by both the module's legacy `domain =` line
and the moves. That covers `ses.domains`, a legacy `ses.domain_name`, and the
derived `mail.<env>.<domain>` a config with an empty `domain_name` still uses.

Checked against a real pre-v17 state: the identity and DKIM only move. States
created before the SPF/DMARC rework stored the DKIM CNAME names relative to the
zone (`<token>._domainkey`), and the module now writes the full name, so those
three records are still deleted and re-created with the same tokens.

Generation used to report success and write the wrong Terraform. Five separate
sites did it, and they are one defect: raymond resolves an unknown name to the
empty string, so a typo, a helper that was never registered and a path read from
the wrong scope are all indistinguishable from a field the user chose to leave
unset. Every one of them rendered without an error.

### The generated file is parsed before it is written

`env/main.hbs` has around seventy assignments of the bare form
`setup_FCM_SNS = {{workload.setup_fcnsns}}`, and generation reads the YAML into a
plain map, so it never picks up the zero values the `Env` struct would supply. A
config missing any one of those keys rendered the right-hand side as nothing,
leaving `setup_FCM_SNS =` with no expression after it. The first thing to notice
was `terraform init`, several steps later, blaming a file users are told never to
edit by hand.

The rendered output is now parsed with HCL's own parser before anything is
written, and a syntax error is reported against the line that caused it, with the
source quoted back. Nothing is written when it fails, so a bad render can no
longer replace a working `main.tf`. The custom Terraform appended from `custom/`
is checked along with it, since it lands in the same file.

The `os.WriteFile` error was also being discarded. A full disk or a missing
`env/<env>/` directory produced the same success message and no file.

### Certificates now cover every domain alias

`{{#if (gt (len domain_aliases) 1)}}` called a helper that was never registered.
The subexpression rendered nothing, the `{{#if}}` saw a falsy value, and
`subject_alternative_names` was never emitted at all. The Terraform was valid and
applied cleanly; the certificate simply covered the first alias, and every other
alias failed TLS at request time.

`gt` is now registered, and is numeric rather than lexicographic — the `compare`
helper beside it takes its operands as strings, where `"10" < "9"`.

### `backend_container_command` works at all

It never has. Terraform declares it `list(string)`, the model declared it a
string, and the template guarded on `workload.backend_container_command` while
reading the bare name — which, with no `{{#with}}` anywhere in the file, resolved
against the config root and found nothing. Whatever was written rendered as
`backend_container_command = []`, which Terraform accepted, so the container ran
its image's own `CMD` and nothing reported a problem.

Schema **v29** converts the scalar form on load, the same conversion v25 applied
to scheduled tasks. A bare command becomes one argument, a hand-written JSON
array is decoded into several, and an empty value is dropped. The web editor now
shares the scheduled-task parser, so it accepts the JSON array form too, and the
config type is `string[]` rather than a union that admits both.

### Two more silent renders

An event processor's `container_command` was a raw stache over a list, which
raymond renders by running the elements together: `["npm","run","cron"]` became
`npmruncron`. That is a valid HCL identifier, so the file parsed and Terraform
reported a reference to an undeclared resource. The sibling site on scheduled
tasks was fixed when the field became a list; this one was missed.

SNS subscription filter policies called `{{{json filter_policy}}}`, and no `json`
helper existed, so the call site produced `jsonencode()` — well-formed HCL that
fails on argument count, and only for configs that set a filter policy. The
helper now exists and preserves nesting, which `mmap` does not.

CloudFront logging prefixes called a `concat` helper that was never registered
and never could have been: raymond has no variadic helper support, and that call
passed six arguments. Distributions wrote their logs to the bucket root instead
of under `project/env/name/`. The template now expresses the fallback directly.

### The class is now checked, not just the instances

`TestMainHBSLint` reads `env/main.hbs` and holds three properties: every
triple-stache is a helper call, every helper invoked is registered, and every
bare path outside an `{{#each}}` is a top-level config key. The helper list is
read out of `raymond.go`, so registering one is all it takes to allow it.

Each rule was verified by reintroducing the defect it was written for and
watching it fail. The scope rule reports the fix in the message: *reads
"backend_container_command", which is not a top-level config key. Did you mean
workload.backend_container_command?*

`TestV25IsRegisteredAtTheCurrentVersion` asserted `CurrentSchemaVersion == 25`
outright, which is a pin rather than an invariant — it fails on the next
migration anyone writes and the only fix is to edit the number. The same
assertion had already been removed from the v24 test and came back with v25. It
now checks the properties worth holding: v25 is still reachable, the constant
names the head of the chain, versions ascend without gaps or repeats, and every
migration has a description and an implementation.

## v4.8.1

### Action required: every ECR repository this tool created was world-writable

The repository policy meroku attaches to each ECR repository granted
`ecr:PutImage`, `ecr:DeleteRepository`, `ecr:BatchDeleteImage`,
`ecr:SetRepositoryPolicy` and `ecr:DeleteRepositoryPolicy` to
`Principal: "*"` with **no condition attached**.

On an identity policy a wildcard principal is meaningless. On a **resource**
policy it is publication. Any principal in any AWS account could replace the
image behind a tag your infrastructure pulls — which is code execution in your
account at the next task start — or delete the repository outright.

This was confirmed deployed, not merely present in the source.

**Apply this release, then check your own account.** Upgrading fixes the policy
meroku writes from now on; it does not tell you whether anything was already
done to a repository. Worth reviewing:

- CloudTrail for `PutImage`, `BatchDeleteImage`, `DeleteRepository` and
  `SetRepositoryPolicy` calls on your ECR repositories whose principal is not
  yours;
- image digests against the ones your pipeline actually built;
- `aws ecr get-repository-policy --repository-name <name>` on every repository,
  before and after the apply.

The four affected attachment sites, all of which this release fixes:

| Repository | Written by |
|---|---|
| `${project}_backend` | `modules/workloads/ecr.tf` |
| `${project}_service_*` | `modules/workloads/ecr.tf` |
| `${project}_task_*` | `modules/ecs_task` |
| event-bridge task repositories | `modules/event_bridge_task` |

The statement's principal is now the account root:

```hcl
principals {
  type        = "AWS"
  identifiers = ["arn:aws:iam::${data.aws_caller_identity.current.account_id}:root"]
}
```

The action list is unchanged. The document's *second* statement is unchanged and
keeps its wildcard deliberately — it is read-only and carries
`aws:PrincipalOrgID`, which is precisely the confinement the first statement
lacked. The two sitting side by side is what made the omission visible.

**One behaviour change worth knowing before you apply.** A wildcard principal is
a direct grant: it was sufficient on its own, even for a caller with no ECR
permissions of its own. An account-root principal is a *delegation* — a
same-account caller must now also be allowed by its own identity policy. Every
path meroku generates already is: each ECS execution role attaches
`AmazonECSTaskExecutionRolePolicy`, which carries the pull actions, and the
GitHub Actions role gets its push actions from `modules/github_policy` as of
v4.8.0. A **hand-written role, or a person, pushing with no ECR permissions of
their own worked before and will now get `AccessDenied`.** That is the fix doing
its job, and it is the one way this surfaces as a broken pipeline.

### The same document existed three times

`default_ecr_policy` was defined byte-for-byte identically in
`modules/workloads/ecr.tf`, `modules/ecs_task/variable.tf` and
`modules/event_bridge_task/variables.tf`. One defect, three deployments, and
fixing any one of them would have left the other two live.

A new guard in `modules/workloads/ci_lambda/internal/boundary/` reads all three
and fails if any regains an unconditioned wildcard principal, or if the three
drift out of step with each other. Reverting a single copy trips three separate
assertions.

These three should be one shared module, as `modules/github_policy` now is for
the deploy role's document. That extraction is deliberately not in this release —
a security fix should be the smallest change that closes the hole. The drift
guard's failure message says so, and tells the next person to extract rather than
diverge.


## v4.8.0

### The CI role could push images into another project's repositories

The GitHub Actions deploy role granted nine ECR actions on `Resource: "*"`. In an
account hosting one project that reads as broad but contained. In an account
hosting two — the configuration `github_oidc_create_provider` exists to support —
it was cross-project: **project A's workflow token could replace project B's
container images**, and vice versa.

Nothing was failing, which is why it survived. The extra reach was never
exercised, so no deploy broke and no log recorded it. It was found by comparing a
hand-made role, deliberately scoped to two repositories, against the one meroku
generates: adopting meroku's version *widened* the role and changed no behaviour
at all.

The ECR actions are now scoped to this project's own repository namespace:

| | |
|---|---|
| `ecr:GetAuthorizationToken` | Stays on `"*"`, alone in its own statement. It is evaluated at the registry and has no resource; scoping it denies it, and `docker login` fails in every workflow. The wildcard is the only form AWS accepts, and the token it returns is worthless without a repository-level grant. |
| The other eight | Scoped to `${project}_backend`, `${project}_service_*` and `${project}_task_*`, in this account and this region. |
| `ecs:*`, `events:PutEvents`, `iam:PassRole` | Unchanged. |

Prefixes rather than a list of repository names, for two reasons. The generated
workflows create their own repository when it is missing
(`describe-repositories || create-repository`), and `ecr:CreateRepository` cannot
be authorised against a list that by definition does not contain the repository
being created. And a prefix keeps the policy a constant three ARNs against the
10,240-character inline-policy cap, where an enumeration grows with the service
count.

**What to expect on upgrade.** The next `terraform apply` shows one changed IAM
policy. Every push path the generated pipelines use is unaffected — verified
against AWS's own policy engine, action by action, before and after. A
*hand-written* workflow that pushes to a repository outside the documented naming
convention will start failing, loudly, with `AccessDeniedException` naming the
ARN.

One residual case, narrower than the wildcard it replaces but worth stating: two
projects in one account named such that one name plus `_service` or `_task`
prefixes the other still overlap.

### The policy document moved so it could be tested

`modules/workloads` reads eight remote data sources, so it can never be planned
without AWS credentials, and its tests must mock `aws_iam_policy_document` — a
generated mock string is not a policy document and the provider rejects it
client-side. The effect is that no test in `modules/workloads/tests/` can read a
rendered policy. A test asserting on the locals that feed a statement passes
while the statement itself grants `"*"`; that was reproduced, with the whole
suite green.

`data.aws_iam_policy_document.github` now lives in `modules/github_policy`, which
takes account and region as inputs and reads nothing remote. It plans with no
credentials, so its tests assert on the **actual rendered JSON** — asking whether
a given repository ARN is reachable, rather than whether a string looks right.
That distinction is what catches a prefix one character too loose.

The rendered policy is byte-identical before and after the move.

`ai_docs/IAM_POLICY_TESTING.md` records the constraint and the pattern, including
how to check a policy change against a real account read-only with
`iam:SimulateCustomPolicy`.

### Also

- `task lambda:test` now passes `-count=1`. The boundary guards read `.tf` files
  three directories above the Go module, so Go cannot hash them: the suite
  returned `ok (cached)` after a guarded file changed. CI was already safe.


## v4.7.0

### Action required: every pipeline must push an immutable image tag

The ECR rule that triggers deployments now ignores `latest`. A pipeline that
pushes only `:latest` **stops deploying — silently, with no error anywhere**.
Pushes carrying no tag at all (buildx child manifests, for instance) stop
matching too, because EventBridge requires a field named in a pattern to be
present in the event.

The generated pipelines already push `$GITHUB_SHA` alongside `latest` and need no
change. Hand-written ones do. The "Push to ECR" panel in the web UI was itself
generating a `latest`-only push; it now derives an immutable tag from the short
commit SHA, falling back to a UTC timestamp outside a git repository, and pushes
both.

Two further behaviour changes, both deliberate:

- **The first `terraform apply` after upgrading deploys every auto-deployable
  service at once.** Each is currently stranded on whatever revision it last
  received, and advancing them is the repair — but it is a fleet-wide rolling
  restart triggered by an apply, so schedule it rather than discover it.
- **An apply can now fail where it used to pass.** A new precondition rejects a
  configuration ECS would reject later, and a deployment refused for want of an
  IAM permission fails the apply instead of reporting success.

### A configuration change never reached a running service

Adding an SSM parameter produced a task-definition revision that was never
deployed. The service kept running the previous revision, so the new
configuration reached no container. Nothing logged an error: Terraform applied
cleanly and showed a new revision, ECS accepted the deployment, and the Lambda
logged nothing because it was never invoked. The only symptom was the container
still emitting its pre-change error — which reads as "the parameter did not
save", so the natural next action is to save it again.

No component owned advancing a service to the revision carrying the current
configuration. Adding a parameter changes the `secrets` **list**, which lives in
the task definition and is rendered by Terraform from
`data.aws_ssm_parameters_by_path`. Only Terraform can produce that revision — the
Lambda's one revision-producing call clones the latest ACTIVE revision and copies
the container definitions wholesale, carrying the old list forward. But
`ignore_changes = [task_definition]` forbids Terraform from deploying it. Neither
actor could finish the job alone, and nothing connected them.

Two changes close it:

| | |
|---|---|
| The missing edge | An `aws_lambda_invocation` keyed on the task definition's `revision` tells the CI Lambda that Terraform registered one. "Terraform registered a revision" is the only event meaning a configuration change is deployable. Gated on `auto_deploy`, so a service whose operator opted out is not deployed by an apply. |
| Routing | Parameter Store emits `Create` when a parameter is **added** and `Update` only when an existing one changes value, so the rule listened for the case needing least help and ignored the one needing most. Both now deploy. |

`Delete` stays excluded, and that absence is load-bearing: a deployment cannot
restore a deleted parameter, it makes the loss fatal. The revision still lists
the parameter in `secrets`, so every task launched after the delete fails on
`ResourceInitializationError`, and redeploying replaces working tasks with ones
that cannot start.

Routing `Create` alone would not have fixed this. `PutParameter` emits `Create`
before the apply that registers the revision listing the parameter, so the deploy
it triggers lands on the revision already running. It earns its place for the
delete-then-recreate case, which the notification edge cannot cover because no
apply need follow.

### A revision is now a rollback point

An ECR push to a service registers a revision naming the image that was pushed,
and deploys that exact revision. Previously a push handed ECS the bare family,
ECS resolved the latest ACTIVE revision, and that revision's image was the
`:latest` literal Terraform renders — so the deployed revision recorded no build
at all, and rolling back to it later pulled whatever `:latest` pointed at then.

This is why `latest` had to be filtered out of the trigger: the pipelines push two
tags per build, and two registrations are not idempotent where two force-deploys
were. If the `:latest` event landed second, the service would end pinned to a
mutable tag.

A configuration deploy is unchanged and still hands ECS the bare family. The task
definition Terraform renders still pins `:latest` as a bootstrap value, so ECS
re-resolves it at pull time. The consequence, accepted deliberately: a
configuration change moves a service onto Terraform's revision, so the pin does
not survive it. Older pinned revisions persist and remain rollback targets —
Terraform only deregisters revisions it created.

### `env_vars` and SSM auto-discovery no longer collide at apply time

Two mechanisms write into the same container namespace and neither knew about the
other: YAML `env_vars` becomes `environment`, SSM auto-discovery becomes
`secrets`. ECS rejects a task definition where one name appears in both, with
`ClientException: The secret name must be unique and not shared with any new or
existing environment variables set on the container`. It failed during
`RegisterTaskDefinition` in the middle of an apply, so it took down far more than
the one service; the parameter need not be new, so anyone adding a colliding one
broke a workload that previously applied cleanly; and the error named a variable
they had not touched.

A precondition now names the collision at plan time, for the backend, for
services, for scheduled tasks and for event processor tasks. The comparison is on
the upper-cased leaf segment, matching what ECS sees, so a lower-case parameter
colliding with an upper-case variable is caught.

### An IAM race no longer skips the repair silently

On the first apply of a new environment the policy attachment completes a few
seconds before the Lambda is invoked, and IAM has not propagated. The refusal is
an authorization error, which was classified permanent, answered with "ignored"
and a nil error — so the apply went green while the repair deployment did not
happen and nothing said so.

Rather than a fixed delay, the deployment now polls until the permission works,
bounded by the invocation deadline. There is no added latency when IAM is already
propagated, which is every apply on an existing environment. If the poll gives
up, the apply fails carrying the real reason.

The poll is scoped to deployments Terraform itself requested — identified by an
event source no EventBridge rule accepts, so it can only have arrived by a direct
synchronous invoke. Pushes, parameter changes and the deploy button all still
report an authorization failure immediately.

### Also

`CLAUDE.md` no longer transcribes the YAML schema version. It said "Version 8"
for twenty versions, because a number copied into prose has no way to be loudly
wrong. It now points at `CurrentSchemaVersion` in `app/migrations.go`, and
`ai_docs/MIGRATIONS.md` is brought up to date with a note that the constant wins
on disagreement.

## v4.6.2

Two guards that only worked because a recent Terraform short-circuits `&&` and
`||`. Both failed on the version CI pins and on the floor this project claims to
support, and both were on a default path rather than an exotic one.

### Where this came from

v4.6.1 hit the same thing in new code: `w.pool == null || contains(list, w.pool)`
passed locally on 1.16 and failed in CI on 1.9.8, because 1.9.8 evaluates both
operands and `contains(list, null)` is an error. That prompted a sweep of every
`&&` and `||` in `modules/` and `env/main.hbs` — 50 sites, each checked against
a 1.9.8 binary rather than by reading.

Forty-seven are safe. Comparing null with `==` or `!=` is legal, `bool && bool`
cannot fail, `can()` swallows its own errors, `nullable = false` rules the case
out, and the strings from `fileset` are never null. Three needed a decision and
two were broken:

| Site | Guarded expression | 1.9.8 | 1.16 |
|---|---|---|---|
| `modules/ecs_task/variable.tf` | `floor(var.max_retry_attempts)` | `argument must not be null` | passes |
| `modules/workloads/backend.tf` (×2) | `var.backend_policy[0].actions` | `Invalid index` | passes |
| `modules/amplify/main.tf` | `app.custom_domain != ""` | passes | passes |

### Why both were on the default path

`max_retry_attempts` defaults to null, and its own description calls null the
normal state: it omits the `retry_policy` block so AWS keeps its own default of
185. So on 1.9.8 every scheduled task that left the variable alone failed at
plan. `terraform validate` does not run a variable validation at all, which is
why CI has been green on it.

`backend_policy` is worse, because it is generated. `env/main.hbs` renders

```handlebars
backend_policy = [
{{#each workload.policy}}
```

which emits `backend_policy = []` for any project without a `workload.policy`,
and `backend.tf` then indexed `[0]` behind a `length() > 0` guard that did not
stop it.

### The fixes

A conditional for the first, since Terraform evaluates only the branch a
conditional takes, and `try()` for the second:

```hcl
condition = var.max_retry_attempts == null ? true : (...)
count     = length(try(var.backend_policy[0].actions, [])) > 0 ? 1 : 0
```

Both were checked on 1.9.8 and 1.16 against a truth table covering null, valid
and invalid retry values, and empty, actionless and populated policies. Every
cell matches what the old expressions returned on 1.16, so nothing that plans
today changes.

### No test covers these

Neither module can be planned in CI: they need providers and credentials, which
is the same wall v4.6.1 described. The shape alone cannot be linted either — the
amplify row above has the identical shape and is correct. What is repeatable is
the method: grep every `&&` and `||`, then run each candidate through the pinned
Terraform.

## v4.6.1

The compute pool preconditions now have a test that can fail. Their messages
moved into `modules/compute_pool_check`, a module with no provider, so
`terraform test` plans them in CI with no credentials and no network. Closes #24
and #25.

### Why the messages had no test

v4.4.1 fixed a null interpolated into the compute pool error message. That bug
shipped in v4.2.0 and survived v4.3.0, v4.3.1, v4.3.2 and v4.4.0 before a user
hit it, and CI passed on every one of those releases.

CI gives `modules/workloads` three steps: `fmt`, `init`, `validate`. Validate
does not evaluate a precondition's `error_message` at all, so it reported
success on the exact configuration `plan` rejected. Nothing else in the
repository plans that module, and nothing can: it reads eight remote data
sources (`aws_caller_identity`, `aws_region`, `aws_vpc`, `aws_lb`,
`aws_ssm_parameter`, `aws_ssm_parameters_by_path` twice,
`aws_organizations_organization`, `aws_iam_openid_connect_provider`). No
provider stub gets a plan past those, so a CI plan needs real credentials.

### What changed

`modules/compute_pool_check` decides whether a workload's pool is usable and
renders the sentence shown when it is not. It creates nothing and declares no
provider, the same property that makes `modules/naming` testable.

`aws_ecs_service.services` and `aws_ecs_service.backend` now read their
precondition from it:

```hcl
precondition {
  condition     = module.service_pool_check.valid[each.key]
  error_message = module.service_pool_check.message[each.key]
}
```

The message is rendered for every workload, the valid ones included, because
that is what Terraform does with an `error_message` and therefore what the test
has to exercise. Reintroducing the v4.2.0 bug in the module now fails
`terraform test` with the same diagnostic that reached the user:

```
Error: Invalid template interpolation value
  on main.tf line 28, in locals:
    │ w.pool is null
The expression result is null. Cannot include a null value in a string template.
```

Verified by making that edit and watching the suite fail, then reverting it.

### What the new gate caught immediately

The first CI run on this change failed, on a bug the local machine could not
see:

```
Error: Invalid function argument
  on main.tf line 12, in locals:
  12:   valid = { ... k => w.pool == null || contains(var.pool_names, w.pool) }
    │ w.pool is null
Invalid value for "value" parameter: argument must not be null.
```

CI pins Terraform 1.9.8, which evaluates both operands of `||`. Terraform 1.16
short-circuits and never calls `contains` with the null, so the same expression
passes locally and fails on the version the project actually supports
(`required_version = ">= 1.2.6"`).

The preconditions this module replaces carried that identical shape, so a
Fargate service on an older Terraform failed on `contains` rather than on the
message. Both forms are gone: `valid` is now a conditional, and Terraform
evaluates only the branch a conditional takes.

### The bare period

With no pools defined, the message used to offer an empty list and stop:

```
... or point the service at one of these: .
```

That is the likeliest state for anyone reading it, because they set
`runtime: ec2` and never wrote a `compute` block. It now says what is true:

```
... This project defines no compute pools, so a service can only use runtime
"fargate" until one is added under compute.pools.
```

The text for a project that does have pools is byte-identical to before, asserted
whole in the test rather than by substring.

## v4.6.0

Two meroku projects in one AWS account could claim the same GitHub OIDC subjects,
and nothing said so. Both applies succeed, AWS raises nothing, and a workflow in
one repository can assume both projects' roles. This release detects that, and
fixes the default that was causing it.

### The default granted your account to somebody else

`workload.github_oidc_subjects` becomes the `sub` condition on a project's GitHub
Actions role. It is the only thing deciding which repositories can assume that
role, and that role carries `iam:PassRole` over the project's task roles, ECR push
and `ecs:UpdateService`.

IAM's `StringLike` `*` is not delimiter-anchored — it crosses `:` and `/` freely.
So the shipped default was not merely broad:

```
repo:MadAppGang/*
```

A GitHub OIDC subject reads `repo:<org>/<repo>:<ref>`, so that pattern matches every
token issued to a workflow in **MadAppGang's own repositories**. For anyone who is
not MadAppGang, the default granted a third-party organisation the ability to assume
their deploy role in their own AWS account. The same value sat in
`modules/workloads/variables.tf` as a variable default, reachable by any direct
consumer of the module who omitted it.

New projects are now seeded with an obvious placeholder:

```
repo:YOUR-GITHUB-ORG/YOUR-REPO:ref:refs/heads/main
```

It must be a valid policy — an empty list renders `"sub": []`, which AWS rejects at
apply with `MalformedPolicyDocument` — while matching no real token and plainly
needing an edit. `enable_github_oidc` is off by default, so nobody meets it
unintentionally.

### Detecting an overlap that only AWS can see

A YAML-only check cannot find this. Overlap between one project's `dev.yaml` and
`prod.yaml` is the normal, correct case, and the conflicting project lives in a
separate checkout meroku never reads. So the scan reads IAM.

It lists every role in the account, identifies GitHub Actions roles by their trust
policy rather than by name, and tests whether any foreign role's subjects
*intersect* this project's — `repo:acme/api:*` and
`repo:acme/api:ref:refs/heads/main` do overlap, and exact matching would say
nothing. A confirmed conflict is reported with a **witness**: a concrete `sub` both
patterns accept, which turns "these might overlap" into "a token with this exact
claim assumes both roles".

Roles belonging to this project's own environments are excluded, because dev and
prod sharing a repository is normal — and the response says which roles it excluded
and that it deliberately did not look there.

### Three tiers, ranked by how much room there is for intent

| State | CLI |
|---|---|
| Your role has no `sub` condition, so it trusts all of GitHub | hard block, no prompt |
| Your subject grants an entire organisation | confirm; abort when non-interactive |
| Another project claims an overlapping subject | confirm; abort when non-interactive |

Only the first admits no legitimate reading, so only the first refuses outright. A
cross-project overlap can be deliberate and meroku cannot know whose intent is
right, so it asks. Non-interactive runs always abort: a CI job that auto-continues
past a confirmed conflict is the same as having no check.

### "No conflicts" never means "the read failed"

The worst defect this feature could ship is an empty conflicts array rendered as
reassurance. So `checked` is *derived*, not set by hand: it is true only when the
asserted account was scanned to completion with every candidate role evaluated or
safely excluded, and a test asserts it cannot be true while any scan-incomplete
condition is recorded.

AccessDenied, a throttle, a timeout, an unparseable trust policy, a truncated
pagination walk that returns no marker, and a role restricted by GitHub claims other
than `sub` all produce "could not verify" rather than silence. The scan also asserts
via `sts:GetCallerIdentity` that it read the account the environment names, and
refuses outright when `account_id` is unset — because an empty AWS profile is a
no-op, and without the assertion the answer would be confident and about the wrong
account.

### Breaking, for direct module consumers only

`modules/workloads` no longer defaults `github_subjects`. Terraform now asks with
"No value for required variable" instead of answering with a grant.

Configs generated by meroku are unaffected: `env/main.hbs` has emitted the key since
2024-08-29, and that is now pinned by a test, because a required variable with no
default would turn any future conditional into an unplannable config.

### Existing configs are refused, not rewritten

A config still carrying `repo:MadAppGang/*` is detected and blocked at deploy, with
no migration. Rewriting it would silently change a deployed IAM trust boundary and
could break a working pipeline at the next apply. meroku reports and refuses; the
narrowing is yours to make.

### Also

`.gitignore` excluded AI session artifacts as `ai_docs/sessions/` while the
directory in use is `ai-docs/sessions/`, so the rule never matched and session
scratch has been committed to this public repo before. Both spellings are now
listed.

## v4.5.0

A second meroku project in one AWS account can finally enable GitHub Actions.
Until now the first project into an account took the GitHub OIDC provider and
every later one failed its apply, with no setting to do anything about it.

### Why one project locked out the rest

AWS keys an IAM OIDC provider on its issuer URL, and the ARN embeds that URL as
its resource path:

```
arn:aws:iam::000000000000:oidc-provider/token.actions.githubusercontent.com
```

Nothing in that name varies per project, and the API reference is explicit:
"You cannot register the same provider multiple times in a single AWS account."

`modules/workloads/github.tf` created it whenever `enable_github_oidc` was set,
so the second project's apply stopped at:

```
Error: creating IAM OIDC Provider: EntityAlreadyExists: Provider with url
https://token.actions.githubusercontent.com already exists.
```

The IAM *role* was never part of the problem. It is already named per project,
and both its trust policy and its `iam:PassRole` scope are per project. The
provider is only a trust anchor — it says the account accepts tokens signed by
GitHub, and carries no authorization of its own. Two projects sharing one give
up nothing.

### The setting

`workload.github_oidc_create_provider`, schema v28, default `true`. Existing
projects see no plan diff. Set it to `false` and the project builds its role
against the provider another project already owns.

### The part that needed care

The obvious rule — *if the provider exists, do not create it* — is destructive.
Applied to the project that owns the provider, `count` falls from 1 to 0, and a
`count` of 1→0 destroys the real resource. The owner would delete the provider
every project in the account depends on.

So the question is not whether the provider exists. It is whether **this
environment's state owns it**:

| State owns it | Exists in account | `create_provider` |
|---|---|---|
| yes | yes | `true` — keep owning it |
| no | yes | `false` — federate against it |
| no | no | `true` — first project in the account |
| yes | no | `true` — drift, recreate it |

Terraform cannot answer that. HCL has no way to ask what is in its own state,
and the AWS provider offers no list data source for OIDC providers — only the
singular one, which fails outright when the provider is absent. meroku therefore
resolves it once, from the state and IAM together, and writes the answer into
`<env>.yaml`.

### Where you will see it

In the web UI, on the GitHub node, the moment you enable OIDC. That is where the
constraint is worth learning, rather than half an hour later in a failed apply.
It names the project that owns the provider, records the setting, and says which
backup it wrote.

The deploy path resolves it too, after the pre-flight, regenerating the terraform
when the config changed — so CLI runs and hand-edited configs are covered.

Both write through one editor that flips the key or inserts it, scoped to the
`workload` block and backing the file up first. As with `domain.enabled`, the
edit is deliberately a line rewrite rather than a marshal round-trip: re-encoding
the document would drop every key the Go type does not model, and `<env>.yaml`
is the one file in a project that cannot be regenerated.

Neither AWS read is trusted blindly, and the two ways they fail are kept apart.
`NoSuchEntity` is an answer — there is no provider — and resolves to "create it".
`AccessDenied` is a refusal to answer, and writes nothing at all. Treating the
second like the first would either create a duplicate or tell the owning project
to stop creating a provider it owns.

### `thumbprint_list` is gone

Two SHA-1 thumbprints were pinned in `github.tf`. AWS validates this issuer's
JWKS endpoint against its own trusted root certificate authorities and falls
back to thumbprints only when the identity provider's certificate is signed by
some other CA — which GitHub's is not. They were read by nothing, and would have
rotted the next time GitHub rotated certificates.

The attribute is `Optional` and `Computed`, so removing it registers no change;
the terraform-provider-aws source says so in as many words. To be precise about
what that means: providers already deployed keep the thumbprints stored in AWS.
This removes the pins from configuration, not from your account.

### Known gap

Two projects can each claim the same repository in `github_oidc_subjects`. AWS
allows it, so one repository's workflows could assume roles in both. meroku
cannot see it today: overlap between `dev.yaml` and `prod.yaml` is the ordinary
case, and a genuinely conflicting project lives in a checkout meroku never
reads. Detecting it means reading the account's IAM roles, which is its own
change.

## v4.4.1

A Fargate service in `services:` no longer breaks `terraform plan`. The
precondition added in v4.2.0 rendered a `null` into its own error message, so
the check written to explain a bad `compute_pool` became the thing that failed,
on configurations that had nothing wrong with them.

### The error

```
Error: Invalid template interpolation value
  on modules/workloads/services.tf line 282, in resource "aws_ecs_service" "services":
 282:       error_message = "Service \"${each.key}\" sets runtime \"ec2\" with compute pool
    ├────────────────
    │ each.key is "magento-bridge"
    │ local.service_pools is object with 1 attribute "magento-bridge"

The expression result is null. Cannot include a null value in a string template.
```

The condition on that precondition **passes**. `local.service_pools` maps every
non-EC2 service to `null` on purpose, because `null` is what `launch_type`,
`assign_public_ip` and the placement strategy read to mean "Fargate". So
`local.service_pools[each.key] == null` is true and the rule holds.

Terraform renders `error_message` before it tests the condition, and for every
instance of the resource. A rule that passes therefore still fails the plan if
its message interpolates a value that is legally null on the happy path.

### Who it hit

Every project with at least one service in `services:` on Fargate, from v4.2.0
(2026-08-19) onwards. Fargate is the default runtime, so the plan died before it
reached the first resource.

### The fix

The pool name reaches the message through a map that has no nulls in it:

```hcl
service_pool_names = { for k, v in local.service_pools : k => v == null ? "" : v }
```

The condition is untouched. An `ec2` service naming a pool that is missing or
disabled still fails with the same sentence, verified on a reduced case that
plans clean for a null pool and fails as intended for a bad one.

`terraform validate` does not catch this class of bug. It reported success on
the case `plan` rejected, and `modules/workloads` cannot be planned in CI
without AWS credentials, so there is no test to add here. The map is total by
construction instead, which is the same treatment every other pool read in
`ec2_capacity.tf` already had.

`modules/workloads/backend.tf` carries the same precondition and was never
affected: `var.backend_compute_pool` is `optional(string, "")` and cannot be
null.

## v4.4.0

Every AWS resource name with a length cap now goes through one algorithm
instead of being interpolated at the resource. Nothing already deployed is
renamed: a name that fits today comes back byte-identical.

### The failure, and what was actually behind it

A deploy failed on:

```
Error: "name" cannot be longer than 32 characters
  with module.workloads.aws_lb_target_group.services["..."],
  on modules/workloads/services.tf line 15
  15:  name = "${var.project}-service-${each.key}-tg-${var.env}"
```

The words `service` and `tg` spend 13 of the 32 characters AWS allows. With a
nine-character project and `dev`, seven were left for the service name.

That template was not unusual. A sweep of the module tree found 141 name sites
across 18 modules, every one of them assembling
`"${var.project}-<decoration>-${var.env}"` by hand with no length guard and no
code in common. Two break with a nine-character project; eleven break with a
nineteen-character project, `production` and a twenty-three character service
name; seventeen at thirty. The target group was simply the first to cross a
line, because 32 is the tightest cap AWS has — and the error names a line of
Terraform rather than the service that is too long.

### One cascade, first form that fits

`modules/naming` takes a map of requests and returns names:

| # | Form | Example |
|---|------|---------|
| 1 | `legacy`, verbatim | `myapp-service-api-tg-dev` |
| 2 | `project` + `parts` + `env` | `myapp-orders-sync-dev` |
| 3 | `parts` + `md5:8` | `payments-4f2a9c1e` |

The ordering is the whole design. The identity is the only field that tells two
of these apart in a console listing — project and env are the same for every
resource in the environment and are already on the tags — so it is the last
thing given up, never the first. Form 2 drops `service` and `tg`, which identify
nothing, and buys back eleven characters at no cost.

Form 1 exists only to protect what is already running. Most AWS names are
ForceNew, and a target group a listener rule still references cannot be deleted
at all, so a rename is a destroy-and-recreate whose destroy blocks. Passing a
resource's current name as `legacy` is what keeps this release from moving any
plan. `legacy_names_are_untouched` in the module's test suite asserts exactly
that: every request with a legacy name that fits must come back on form 1.

Applied to the 41 sites capped at 80 characters or less, across ten modules.
Names capped at 128 or above — IAM policies, security groups, log groups, task
definitions, SSM parameters — stay as literal templates. The cutoff is 80, and
routing a name with two hundred characters of headroom through the registry
would be churn on ForceNew resources for nothing.

It also absorbs `lambda.tf`'s own truncate-and-hash for EventBridge rule names,
which was this same idea implemented a second time.

### Why it exists twice

Terraform has no user-defined functions — 1.15.8 rejects a top-level
`functions` block outright — so the only way to write the rule once for
`modules/**.tf` is a module. But `env/main.hbs` builds SQS and SNS names from
the environment YAML, and that is rendered by meroku before Terraform is ever
invoked; no Terraform module can reach it. That half lives in `app/aws_name.go`
behind an `awsName` Handlebars helper.

The two are pinned together by `app/testdata/aws_name_vectors.json`, read by the
Go tests and mirrored by `modules/naming/tests/cascade.tftest.hcl`. Change one
half without the other and a test fails.

`legacy` is supplied by the caller in both halves rather than derived, because
there is no single historical template to derive from: `env/main.hbs` renders
`project-env-identity`, every Terraform module renders `project-identity-env`,
and several put env in the middle.

### Details that are load-bearing

`suffix` — `.fifo`, an S3 bucket postfix — is counted against the budget and is
never truncated. A FIFO queue whose name loses `.fifo` is rejected by AWS.

The digest covers project, env and the full parts list, so a truncated head
never decides uniqueness and two environments sharing one AWS account cannot
collide.

`modules/workloads` asserts the module's `collisions` output in a precondition.
The cascade lets forms mix — a short resource keeps form 1 while a long one
moves to form 2 — so a service named `service-<x>-tg` can land on the name a
service named `<x>` already has. It takes a deliberately perverse name to hit,
but without the check it arrives as a `DuplicateTargetGroupName` from the AWS
API partway through an apply, naming neither service.

### CI

`terraform test` now runs against `modules/naming`, and every module that
consumes it is initialised and validated. Previously only `modules/workloads`
was validated and no Terraform test ran at all.

## v4.3.2

`terraform fmt` is now enforced across the whole repository instead of
`modules/workloads` alone, with no exemptions. Formatting only: `git diff -w`
over `modules/` is empty, so nothing semantic moved.

### What was actually blocking it

The gate's own comment said widening the scope was a separate change, and named
two blockers. Twelve files across the other modules were unformatted, which was
the expected half.

The other half was not formatting at all. `project/env/dev/main.tf` is
generated output — `meroku generate <env>` renders `env/main.hbs` into
`env/<env>/*.tf` — that had been committed by accident and then left untouched
for two major versions. By the end it was syntactically invalid:

```hcl
  backend_remote_access = 
  docker_image = ""
```

An empty boolean render, so `terraform fmt -recursive .` failed to *parse* the
repository rather than reporting formatting on it. That is what made a
repository-wide gate impossible.

Nothing referenced the file, so it is deleted, and env renders are gitignored
in both layouts (`project/env/` and `/env/*/`) so it cannot come back.
`env/main.hbs` and `env/outputs.tf` are source and stay tracked.

With the parse failure gone, one more file surfaced outside `modules/` —
`examples/custom-extensions/post/main.tf` — and is formatted here too.

## v4.3.1

Every module now declares which AWS provider major it is built for. Nothing
about a deployed environment changes: the constraint added is the one those
environments were already resolving.

### CI was validating a provider nothing runs

Only `modules/workloads` declared a provider constraint. The other seventeen
declared none, so `terraform init -backend=false` — in CI, and in any standalone
validation of a module — resolved the newest `hashicorp/aws`, currently 6.60.0,
while every generated environment pins `~> 5.0` and gets 5.100.0.

`modules/workloads/versions.tf` already named this when EC2 compute pools
landed. This applies the same fix to the rest of the repository.

### The deprecation warnings were an artifact of that

`data.aws_region.current.name` appeared deprecated in 36 places. It is not
deprecated in the provider this repository runs: `.name` is correct in 5.x and
deprecated in 6.x, and 5.x exposes no `.region` to move to. The warning came
from validating the wrong major, so the fix is the pin rather than a rewrite —
**no `aws_region` usage changed.**

`try(data.aws_region.current.region, data.aws_region.current.name)` does not
bridge the two majors. An attribute the provider schema does not define fails
at validate time rather than at evaluation, so `try()` never reaches its
fallback. Checked against 5.100.0 rather than assumed.

Every module now resolves 5.100.0 and validates with no warnings, and a
generated environment still initialises and validates end to end.

### Two modules are deliberately untouched

- `modules/workloads` keeps its narrower floor (`>= 5.34.0, < 6.0.0`), which
  exists for `aws_ecs_capacity_provider`'s `managed_draining`.
- `modules/dns-delegation` already pins `~> 5.0` inside `main.tf`, alongside the
  `configuration_aliases` its cross-account provider needs. A module may carry
  only one `required_providers` block.

Moving to provider 6.x stays open — every module validates cleanly under 6.60.0
today — but it is deliberately not this change, because `validate` passing says
nothing about whether an existing stack plans clean across a provider major.

## v4.3.0

ECS tasks can now reach the internet through a NAT Gateway instead of each
carrying its own public IPv4 address. Existing environments are unchanged: the
schema migration stamps `egress_strategy: public_ip` everywhere, which is
exactly what meroku generated before the field existed, so the next plan after
upgrading is empty.

### Why there is a choice at all

Every task in `awsvpc` mode needs outbound access to pull its image, ship logs
and call third-party APIs. The two ways of providing it are priced on different
axes, and neither one wins everywhere:

- a **public IPv4 address** costs $3.65/task/month and nothing per GB
- a **NAT Gateway** costs $32.85/month flat and nothing per task

So the cost of public IPs grows with every service you add while ignoring
traffic entirely, and the cost of a NAT ignores service count while growing
with traffic. They cross at roughly **5 services**, or **10 in production**,
which runs one NAT per Availability Zone.

| Services | Tasks | Public IPv4 | NAT (single) | NAT (per AZ) |
|---|---|---|---|---|
| 3 | 6 | **$21.90** | $35.60 | $67.95 |
| 5 | 10 | **$36.50** | $37.25 | $69.30 |
| 8 | 16 | $58.40 | **$39.45** | $71.10 |
| 20 | 40 | $146.00 | **$49.35** | $79.20 |

The crossing is gentle rather than a cliff — at 5 services the two options are
under a dollar apart — so switching late costs very little.

### egress_strategy

```yaml
egress_strategy: public_ip       # default; a public IPv4 per task
egress_strategy: nat_gateway     # private subnets behind one NAT
egress_strategy: nat_gateway_ha  # private subnets behind one NAT per AZ
```

`modules/vpc` gains private subnets, NAT Gateways and private route tables, all
count-gated so a `public_ip` environment's plan stays exactly as it is today.
Under `nat_gateway_ha` each private route table points at the NAT in its own
zone, which avoids the $0.01/GB-each-way cross-AZ transfer charge.

Switching also improves the security posture rather than trading against it:
under either NAT strategy the tasks have no public address at all.

### The free S3 gateway endpoint is now always created

Gateway endpoints, unlike interface endpoints, have no hourly charge and no
per-GB charge. Under `public_ip` it changes nothing measurable. Under a NAT it
keeps ECR image layers — the largest single component of task egress — off the
NAT entirely, avoiding $0.045/GB for no cost.

### Networking is no longer reported as free

`calculateVPCPricing` returned `$0` and `"cost": "Free"` while every task
quietly accrued $3.65/month, including tasks an autoscaler adds without anyone
deciding to. It now prices the public IPv4 addresses an environment actually
uses. The pricing endpoint also carries an `egress` advisory saying where the
environment sits relative to the switch threshold; it never blocks anything.

### Composing with EC2 compute pools

`assign_public_ip` is a variable now rather than a hardcoded `true`, and it is
composed with the capacity-pool condition from v4.2.0: a task gets an address
only if it is on Fargate **and** the strategy asks for one. ECS rejects
`ENABLED` for EC2, so both conditions have to hold.

### Switching an existing environment

- `public_ip` → `nat_gateway` **is disruptive**. The API Gateway VPC link is
  replaced rather than updated, because its subnets cannot be changed in place
  (about two minutes), and the tasks cycle. Treat it as a maintenance action.
- `nat_gateway` → `nat_gateway_ha` **is not**. It adds a NAT and repoints one
  route table; no ECS service is touched.

A NAT strategy on the default VPC is rejected at generation time — the default
VPC has only public subnets, so it would otherwise plan clean and fail
part-way through the apply.

The full cost model, its sources and the growth curves are in
`ai_docs/EGRESS_COST_MODEL.md`.

## v4.2.0

ECS can now run on EC2 as well as Fargate, chosen per service. Everything that
already exists keeps running on Fargate and plans byte-identically — the schema
migration stamps `runtime: fargate` everywhere, and the property was verified by
diffing planned values across 68 attributes rather than argued for.

### Compute pools

A pool is a launch template, an Auto Scaling group and an ECS capacity provider
under one name. Set `runtime: ec2` on a service and, with no other configuration,
meroku synthesizes a pool for you; define `compute.pools` when you need specific
instance types, a spot mix, a floor and a ceiling, an AMI family, or your own
user data.

```yaml
compute:
  pools:
    - name: general
      instance_types: [m7i-flex.large]
      capacity_type: spot_with_base
      on_demand_base: 1
      min_size: 1
      max_size: 6

workload:
  backend_runtime: ec2
  backend_compute_pool: general
```

### Why pools use `bridge` networking, not `awsvpc`

This is the decision the rest of the feature is shaped around, and it is not the
obvious one.

Under `awsvpc` on EC2, ECS attaches a *secondary* ENI for each task. AWS
auto-assign-public-IP applies only to a *primary* interface at launch, so that
task ENI has a private address and nothing else — and this VPC has no NAT
gateway and no VPC endpoints, both removed deliberately for cost.

The failure that produces is asymmetric, which is what makes it dangerous. Image
pulls, `awslogs` shipping and secret injection all travel over the *instance's*
ENI and keep working. The ALB reaches the task, the task reaches RDS, service
discovery resolves. The task starts, registers healthy and serves traffic. Only
the application's own outbound calls — S3, SES, EventBridge, SSM at runtime, any
third-party API — time out. A deploy broken in the way that matters most reports
green in every signal an operator watches.

`bridge` egresses through the instance's existing public IP, costs nothing, and
removes the ENI density ceiling that is the economic reason to run EC2 at all: an
`m7i-flex.large` reports `maxEni: 3`, so `awsvpc` caps it at two tasks while
`bridge` fills it by CPU and memory. `awsvpc` remains available per pool, gated
on an explicit `assume_egress: true`.

The cost is stated rather than hidden: bridge-mode tasks share the instance's
security group, their target groups are `target_type = "instance"`, and Cloud Map
registers SRV records because a dynamic host port cannot live in an A record.

### Instance recommendations

The compute node reads the live instance catalog, on-demand and spot prices, and
CloudWatch utilisation for the environment's running services, then suggests
instance types for a pool under one of three postures.

It is presented as a suggested starting point, not an answer, and the UI shows
what it is based on — including saying plainly when there is no CloudWatch
history, which is the case where the advice is weakest and used to look identical
to the case where it is strongest.

Two things were wrong in the first cut and are worth recording. Suitability was
never filtered, only capability: on the real 903-type catalog, `cost-first`
returned `inf1.24xlarge` — an Inferentia ML instance — for a web workload,
because AWS reports Inferentia in neither `GpuInfo` nor `AcceleratorInfo`, so no
attribute filter can see it. Eligible families are now allowlisted, so a family
AWS ships tomorrow is excluded until someone opts in rather than silently
recommended. And two of the five sub-scores turned out to be near-inverses of one
axis weighted in opposite directions — with `headroom` identically 1.0 for every
candidate when there is no CloudWatch history, meaning the single largest weight
in the default posture ranked nothing at all. They are now one term.

The weights still have not been calibrated against a production workload. What
changed is that their consequences are pinned by a behaviour matrix, so altering
one shows up as a reviewable diff instead of a silent shift.

### Tearing a pool down

`managed_draining` makes ECS install an ASG lifecycle hook with a **3600-second**
timeout. On teardown the instance parks in `Terminating:Wait` for up to an hour
while Terraform's ECS service deletion gives up at twenty minutes, and you get:

```
Error: waiting for ECS Service delete: timeout waiting for 'INACTIVE' (last state: 'DRAINING')
Error: deleting Internet Gateway: DependencyViolation: ... has some mapped public address(es)
```

Neither message names the cause. `ai_docs/EC2_COMPUTE_POOLS.md` carries the
procedure, which was executed rather than designed — scaling to zero and removing
scale-in protection are **not** sufficient on their own; completing the lifecycle
action is what releases the instance.

### Fixed along the way

- **Postgres was reachable from the internet.** The sample config shipped
  `public_access: true` against a security group allowing 5432 from `0.0.0.0/0`,
  so every environment generated from it had a database whose credentials were
  the only control. The ingress is now VPC-scoped unless public access is an
  explicit choice.

- **`.gitignore` covered `app/dev.yaml` but not the repository root.** meroku
  writes `<env>.yaml` into whatever directory it runs from, and that file carries
  an account ID, a profile name, state bucket names and notification emails — so
  running the binary from the root dropped all of it into an unignored path in a
  public repository.

- **A named service could not use a tagged image.** `services.tf` appended
  `:latest` outside the ternary, so `docker_image: nginx:stable` became
  `nginx:stable:latest` and the task died on `CannotPullImageManifestError`. The
  three sibling modules already did it correctly; only this one did not, which is
  why it survived — it fires only when a service pins a tag, and the common case
  of leaving `docker_image` empty is unaffected.

- **`backend_autoscaling_target_cpu` and `_target_memory` did nothing.** Both
  were declared, passed through the template, and never referenced; the policies
  hardcoded 70 and 75.

- **CI validated a provider nobody runs.** `modules/workloads` had no
  `versions.tf`, so `terraform init` resolved the newest `hashicorp/aws` — 6.x —
  while every generated environment pins `~> 5.0`.

- **`meroku generate` could not find `project/dev.yaml`.** The generate path
  checked only the working-directory root while the loader searched four
  locations, so the layout this repository itself uses worked in the UI and
  failed on the command line.

### Not exercised

Two behaviours are implemented and unproven: ECS managed scale-in removing an
instance as demand falls, and renaming a pool behaving as an in-place update
rather than a service replacement. Everything else described here was observed on
a live deploy and teardown against a real AWS account.

## v4.1.0

An adaptive light/dark theme across every CLI and TUI screen (#16). Released
without a changelog entry at the time; recorded here so the history does not
appear to skip a version.

## v4.0.1

Two things that were only discoverable by hitting them, and the release that
hit one of them.

### A CloudFront distribution in front of the ALB now plans

`env/main.hbs` has always emitted `domain_name = module.workloads.alb_dns_name`
for a CloudFront origin of type `"alb"`, and `modules/workloads` has never had
that output. Any config combining the two failed at plan time on "Unsupported
attribute" — invisible until someone wrote that exact pairing, which is why it
survived this long. `alb_dns_name` and `alb_zone_id` are now exported, empty when
the ALB is off since the data source they read is not created then.

### The web app is compiled in CI

Until now it was compiled nowhere until a tag was pushed: CI covered the two Go
modules and Terraform, and the release workflow ran `pnpm build`. The first
signal that the frontend no longer compiled was therefore a failed release, which
is what happened to v4.0.0 — a type error merged green and broke the release
build, so the tag had to be moved after the fix.

The check runs `pnpm build` itself rather than an equivalent, because the
equivalent is what missed it: `pnpm build` is `tsc -b && vite build`, and the
error passes `tsc --noEmit -p tsconfig.json` while failing `tsc -b`.

That type error is also fixed. A component's fallback object literal still
described `container_command` as a string after the config type became a list, so
TypeScript widened the value to a union of the two shapes and every field present
on only one side stopped resolving — reported hundreds of lines from the change
that caused it. The literal now carries the config's own element type, so a
mismatch fails on the literal rather than at each use.

## v4.0.0

The ALB was a setting that did nothing. Turning it on created a load balancer,
never told the workloads module about it, and left every request going to API
Gateway — which cannot stream, so anything long-lived was cut off mid-response
and the one documented way out was the toggle that did not work.

This release makes that toggle real, and pins the region while it is in there.
All of it was verified against a live AWS account rather than a plan: an ALB
serving HTTPS on a real hostname, a stream held open past API Gateway's ceiling,
two projects deployed side by side in one account, and each environment torn
down afterwards.

### The ALB is an ingress toggle that works in both directions

`alb.enabled: true` was only honoured when `workload.backend_alb_domain_name`
was also set, because the template emitted `enable_alb` inside a nested
conditional on both. The extra hostname is optional and always was; requiring it
as the switch is what made the flag inert. The ALB now serves `api_domain` — the
same hostname API Gateway serves — so switching ingress does not change the
public URL, and `backend_alb_domain_name` is what it claims to be, an extra host.

`alb.idle_timeout` (default 60) is the reason to switch at all. API Gateway's
30-second integration timeout is fixed and cannot be raised, so server-sent
events and other long-lived responses are truncated. Verified end to end: a
90-second stream is cut at 30.3s with a 503 on API Gateway and completes on the
ALB with the timeout raised.

Three defects stopped the ALB path from applying at all, each hidden behind the
one before it. The API Gateway integration indexed a Cloud Map service that was
only created when the ALB was off, so the ALB path died at plan time on `Invalid
index`. `modules/workloads` referenced an `aws_security_group.alb` that does not
exist in it — the ALB's group lives in `modules/alb` — and it is now passed in.
Hostnames were hand-derived as `"${env}.${domain}"`, which ignores
`add_env_domain_prefix` and puts records outside the zone and its wildcard
certificate; `modules/domain` now exports the resolved name.

Cloud Map registration is no longer conditional, and that one is subtle. AWS
silently ignores removal of `serviceRegistries` in `UpdateService`: the call
succeeds, the task stays registered, and deleting the Cloud Map service then
fails with `ResourceInUse`. Gating it on `enable_alb` therefore made the switch a
dead end in the direction people would actually take it. A task can sit in Cloud
Map and an ALB target group at once — confirmed on a live service holding both —
so the registration stays and `enable_alb` decides only who routes.

### Two ordering bugs the plan could not see

Both surfaced only once the path could reach AWS, and both were measured rather
than reasoned about.

The first apply of an ALB environment always failed. ECS rejects a service whose
target group has no listener attached, and the listener waits on certificate
validation for minutes while the service starts immediately. The service
referenced the target group but nothing referenced the listener, so it lost the
race every time and a second apply always succeeded — the signature of a missing
edge rather than a broken config.

Disabling the ALB hung for around fourteen minutes and then failed. The backend's
security group carries a rule referencing the ALB's, so disabling it is an update
of one resource and a destroy of another, and Terraform does not reliably order
an update of a dependent before the destroy of its dependency. It destroyed the
group first and AWS refused with `DependencyViolation` while the rule still
pointed at it. Measured at 13m45s and 9m49s, each unstuck only by revoking the
rule by hand. The ALB's security group is now kept in both modes so nothing is
destroyed on a toggle and there is no ordering to get wrong; an empty group is
free and admits nothing. The same toggle now completes in 1m01s.

### An ALB with no certificate is refused before anything is built

`alb.enabled: true` with `domain.enabled: false` planned perfectly and then
failed part-way through the apply with "A certificate must be specified for HTTPS
listeners", after the VPC, the cluster, the load balancer and roughly 130 other
resources already existed. It plans because `certificate_arn` is an empty string,
which is valid HCL; only AWS knows it is not a valid listener. Generation now
refuses, naming both keys and both ways out. An HTTP-only fallback is
deliberately not offered — the module's port 80 listener is a redirect to 443, so
that path terminates TLS by design.

### The region in the config is the region you get

`region` was authoritative for the S3 backend and nothing else. The default
provider pinned no region, so resources took theirs from `AWS_REGION` or the
active profile: one value with two sources, and a shell pointed elsewhere put the
state in one region and the infrastructure in another with nothing to say so.

The provider is now pinned from the config. That does not create the split, it
reveals it — a stack already running mismatched will plan a move — so generation
warns when the shell disagrees, naming both regions and stating that the move is
a destroy and recreate rather than a migration. A warning and not an error,
because on a stack that does not exist yet there is nothing to relocate.

### Scheduled tasks

`container_command` is a `list(string)` in Terraform and was a scalar string in
the model, rendered raw into HCL. A scalar therefore reached `main.tf` unquoted,
so the only way to get a valid list was to type the HCL yourself, and real
configs hold a mix of bare commands and hand-written JSON arrays. Migration v25
converts both. The same defect on event-processor tasks rendered a `[]string` as
`npmruncron` — Terraform's own concatenation of a slice, silently unparseable.

Also adds `timezone`, so a cron set for 09:00 stays at 09:00 local across
daylight saving; an optional `dlq_arn` with the `sqs:SendMessage` grant scoped to
that one queue; and `max_retry_attempts`. Retries are opt-in through a `dynamic`
block rather than a variable with a default, because AWS's own default is 185 and
any default of ours would rewrite that number for every existing task on the next
apply. Absent leaves 185, `0` means never retry, and both survive to the live
schedule.

### Amplify cross-account DNS

`modules/amplify` already had `manage_dns_records` and the Route53 records it
gates; nothing set it. Amplify writes its own records when the zone is in the
same account, so this is for the cross-account and externally-managed case only.

### Breaking

`alb.enabled` now takes effect on its own. An environment that set it while
relying on `backend_alb_domain_name` being absent to keep API Gateway will move
to the ALB on the next apply. The public URL does not change, and the switch is a
normal ECS rolling deployment.

`scheduled_tasks[].container_command` becomes a list. Migration v25 rewrites
existing configs on load; a config written by hand after this release must use
list syntax.

Adding `count` to the ALB module moves two resources to `[0]`. Terraform
migrates that itself — the plan reports "has moved to" with nothing to add,
change or destroy — so no `state mv` is needed. Confirmed live in both
directions.

## v3.27.0

Two things the UI told you that were not true: a delete on the map that deleted
nothing, and an apply progress bar that counted past its own total.

### Deleting a node on the map deletes the resource

Selecting a service, scheduled task, event task, Amplify app or CloudFront
distribution on the canvas and pressing Delete removed it from the map and left
the YAML untouched, so the resource came back on the next reload. Deleting the
same resource from the properties panel's trash button always worked, which is
what made this hard to see: two delete affordances, one of them a no-op.

There were two delete paths and only one of them reached the config. The trash
button called `handleDeleteNode`, which rewrites the config and saves it.
React Flow's own delete key produced a `remove` node change that
`handleNodesChange` forwarded straight to `applyNodeChanges`; that handler only
ever inspected changes for position updates, so the node left React Flow's
internal list and nothing was written.

The nodes on this canvas are a projection of the config — `allNodes` is a memo
over it — so applying a removal to local node state makes the canvas disagree
with its own source of truth. Removals now go to the same handler the trash
button uses and are *not* applied locally: the node leaves the map when the save
lands and the memo re-derives it, and it stays put if you cancel. The
confirmation moved into `handleDeleteNode`, so both entry points ask the same
question exactly once.

### Apply progress no longer overruns its total

A deploy of 68 planned resources finished reporting `100% 102/68`. Terraform's
own summary for the same run was `52 added, 13 changed, 37 destroyed` — 102
operations, of which 34 were replacements counted once in the denominator and
twice in the numerator.

`calculateStatistics` already counted a replacement as two operations. Nothing
ever reached that code: `groupResourceChanges` classified changes with
`switch Actions[0]` and looked for a literal `"replace"` action, which terraform
never emits. A replacement arrives as a two-action pair — `["delete","create"]`,
or `["create","delete"]` under `create_before_destroy` — so every one of them
was filed as a plain delete or create and counted once, while the apply reported
a completion hook for each half.

Classification now matches on the pair, both orders. The plan header folds
replacements into both columns the way terraform's summary does, so what it
predicts before the run matches the `Apply complete!` line after it, and the
three columns sum to the progress denominator.

The existing tests hand-built the grouped structs, which is how the dead branch
survived — they exercised the counting and never the classification that fills
it. The new ones start from raw plan actions.

## v3.26.0

Two defects that between them made a fresh environment undeployable: one that
stopped the plan outright, and one that made a recreated hosted zone unusable
for up to two days without saying so.

### A first deploy with services can be planned again

Any environment with at least one service could not be planned from scratch:

```
Error: Invalid count argument
  on modules/workloads/lambda.tf line 511, in resource "aws_cloudwatch_event_rule" "ci_ecr_push":
  511:   count = length(local.ci_ecr_repos) > 0 ? 1 : 0
```

The line named is not the problem. `ecr.tf` resolved each service's repository
from `aws_ecr_repository.services[...].repository_url`, and that attribute is
Computed — unknown on the plan that first creates the repository. The unknown
travelled through a `for` expression whose `if` clause filtered on it, which
makes the resulting list's *length* unknown, and that length is what the ECR
event rule counts on. Terraform refuses a count it cannot resolve, so the plan
failed before anything was created. Once the repositories existed the URL was
known and the error disappeared, which is why it only ever hit new environments.

`ecr.tf` now resolves the bare repository names alongside the URLs, from the
same per-mode branching, and the CI Lambda's repository set reads those. A name
is set from configuration, so it is known on the same plan — and a bare name is
what an ECR event carries anyway. A boundary test fails if either half of that
path goes back to reading the URL.

### A recreated hosted zone no longer strands resolvers for two days

Route53 assigns a fresh, random nameserver set to every hosted zone it creates,
and publishes the zone's own apex NS records with a TTL of 172800 — two days. A
resolver caches that RRset from the child's authoritative answer rather than
from the parent's referral, so the 300s TTL on the delegation record meroku
writes into the parent governs only resolvers that have nothing cached.

Destroy an environment and apply it again — which any dev cycle does — and every
resolver that looked the name up beforehand keeps querying the previous zone's
nameservers. Those servers no longer host the zone, so they answer REFUSED and
the name returns SERVFAIL rather than merely resolving to something stale. It
stays that way for up to two days regardless of how correct the new delegation
is, and certificate validation asks through exactly such a resolver.

`modules/domain` and `modules/dns-delegation` now republish each zone's apex NS
records at a 300s TTL, matching the delegation written into the parent, so both
halves of the referral expire together. The values are unchanged — only the TTL.
The record is created in phase 1 alongside the zone, because the propagate step
consults public resolvers minutes before phase 2 exists and would otherwise be
seeding them with the two-day copy.

### The propagate screen distinguishes a stale delegation from a slow one

The DNS-over-HTTPS check reduced every response to "does this resolver see our
nameservers", which folded three different situations into one. A resolver with
a cold cache, one holding a negative answer, and one still serving a previous
incarnation of the zone all rendered identically as `checking…`. Only the first
two clear in minutes.

The rcode was already being parsed and then discarded. It is now kept, and a
resolver reports one of three states: resolved, not yet, or **STALE** — either
SERVFAIL, or an answer naming nameservers that are not ours. Stale resolvers get
a red badge that persists through re-checks instead of a spinner implying
progress, and the panel says what is actually happening rather than describing a
cache that is about to expire.

Stale resolvers do not count as agreement and do not shorten the settle window;
the existing three-minute cap still releases the deploy. The done panel now
names the condition, because a resolver on an older delegation is the likeliest
explanation if the apply then stalls on certificate validation.

### The settle window shows its deadline

Partial agreement holds for up to three minutes so the certificate request does
not race a resolver with a stale negative cache. The only timer on screen was
"next check in 10s", which resets forever, so a bounded wait doing exactly its
job was indistinguishable from a hang — and was reported as one. The screen now
shows how long is left before it continues without the remaining resolvers.

## v3.25.0

Same code as v3.24.0, released from `main`.

v3.24.0 was tagged on the feature branch before it merged. The binaries it
published are correct and identical to these; this release exists so the
published version is one anybody can reach from `main`.

Everything below applies to both.

## v3.24.0

The CI/CD Lambda is rewritten. Its main path — redeploy the backend when a new
image is pushed — had never worked, and two authentication bypasses in the
AppSync authorizer are closed. A fresh checkout of a deployed project now
connects itself instead of reporting that nothing is deployed.

### Choosing how AppSync authenticates

The API hardcoded a Lambda authorizer and attached an API key beside it,
unconditionally. Anyone with that key skipped JWT verification altogether, which
made the authorizer decorative. Authorization is now chosen per environment:

```yaml
pubsub_appsync:
  enabled: true
  auth_mode: cognito        # or: oidc, lambda
  api_key_enabled: false
```

- **`cognito`** — validated by AppSync against the user pool meroku already
  creates. `modules/cognito` gained the `outputs.tf` it never had, which is why
  the pool could not be wired before.
- **`oidc`** — validated by AppSync against a configured issuer. `oidc_client_id`
  is matched against the token's `aud` (or `azp`) claim, and accepts several
  client ids separated by `|`.
- **`lambda`** — the bundled authorizer. Needed only when you must check claims
  beyond issuer and audience; it now supports required-claim policies, failing
  closed with a denial reason distinct from a bad signature or a JWKS outage.

The first two are verified by AWS, so no Lambda is built, deployed or invoked.

Cognito mode previously had **no audience check at all** — it accepted a token
minted for any app client in the pool, and meroku creates three.
`cognito_app_id_client_regex` now filters them; leaving it unset still accepts
all of them, and the docs say so.

The API key defaults off. Existing AppSync environments keep theirs — the
migration writes `api_key_enabled: true` where AppSync is already enabled, since
withdrawing a live credential on upgrade would break its clients.

Note for single-mode OIDC APIs: AppSync skips comparing the `iss` claim against
the configured issuer unless a second authorization mode is present. Signature
verification against that issuer's JWKS still applies. Use `lambda` mode if you
need `iss` asserted.

### Two defects found by rendering a config with Cognito enabled

- `dashboard_callback_urls` was tagged `dashboard_callback_ur_ls` in the Go
  struct — an acronym split by a camelCase conversion. Because the struct both
  reads and writes the file, every load dropped configured URLs and every save
  wrote them back misspelt. Fixed at the tag, with a migration repairing configs
  on disk.
- The `array` template helper panicked on a missing key. All twenty of its call
  sites read optional fields, so any config omitting one crashed generation with
  a Go stack trace. An absent list now renders `[]`.

### Syncing a checkout to what is deployed

`env/` is generated and gitignored, so a fresh clone never has one. meroku used
to read that absence as "nothing is deployed" — while the resources sat in the
S3 state, untouched — and every terraform command then failed with `Backend
initialization required`.

It now asks the only thing that knows. When `env/<env>/.terraform` is missing,
meroku reads the state backend named in `<env>.yaml`: resources there mean the
environment is deployed, and it offers to regenerate `env/<env>/`, connect it,
and run a plan so you can see whether your checkout matches what is running. No
state means a genuinely new project, and it stays quiet.

    meroku sync [env]

does the same on demand and reports whatever it finds. The automatic path asks
before writing anything, and a refusal is not remembered — it asks again next
time. `meroku sync` never asks, since running it is the consent, and neither
does a non-interactive shell.

Nothing on this path applies, destroys, or migrates state.

Also fixed: `meroku generate` rendered Terraform through a loader that never ran
migrations, so a config two schema versions behind produced output with defaults
silently substituted for every missing field. And environment discovery matched
any root YAML by filename, offering `Taskfile` as a deployable environment; an
environment is now identified by declaring both `project` and `env`.

### Upgrade actions

Do these before deploying.

1. **Install Go 1.22+ on whatever machine runs `terraform apply`.** The Lambda is
   now built at apply time instead of shipping a prebuilt binary. The apply fails
   with an actionable message if `go` is missing; nothing is substituted for it.

2. **State how AppSync authenticates, on every environment with it enabled.**
   There is no default, and generation refuses to proceed without it. Pick the
   mode that matches your identity provider:

   ```yaml
   # Cognito issues the tokens — AWS verifies them, no Lambda runs
   pubsub_appsync:
     enabled: true
     auth_mode: cognito
     cognito_app_id_client_regex: "1F4G9H|1J6L4B"   # which app clients; unset accepts all

   # An OIDC provider issues them — AWS verifies them, no Lambda runs
   pubsub_appsync:
     enabled: true
     auth_mode: oidc
     oidc_issuer: https://your-idp.example.com
     oidc_client_id: "your-client-id"               # matched against aud / azp

   # Anything else, or you need to check custom claims
   pubsub_appsync:
     enabled: true
     auth_mode: lambda
     jwks_uri: https://your-idp.example.com/.well-known/jwks.json
     jwt_issuer: https://your-idp.example.com/      # optional, enforced when set
     jwt_audience: your-api                          # optional, enforced when set
   ```

3. **Run `meroku migrate all`.** Schema v24. v22 adds `auto_deploy` (production
   environments get `false`; everything else keeps auto-deploying). v23 adds the
   AppSync `auth_mode` and `api_key_enabled`. v24 repairs the misspelt
   `dashboard_callback_urls` key.

4. **Expect one apply to replace the EventBridge rules.** The single CI rule
   becomes four. There is a brief window during the apply where no rule is
   attached, so deploy triggers fired in that window are lost. Apply during a
   quiet period if that matters.

### Fixed

- **Backend auto-deploy never worked.** Terraform emitted the service key
  `"backend"` while the Lambda looked up the empty string, so every backend ECR
  push failed with `service '' not found in ECS_SERVICE_MAP`. All six test files
  passed throughout, because each side tested its own assumption.

- **Two projects sharing an AWS account cross-deployed each other.** The event
  rule filtered only source and detail-type, and the repository regex ignored the
  project name, so a push to `projectA_service_api` could redeploy project B's
  `api`. Identifier resolution is now pure lookup against Terraform-emitted maps,
  so another project's repository is simply absent and no code path can act on it.

- **The wrong task-definition revision was deployed past `:9`.** ARNs were
  re-sorted as strings after AWS had already sorted them newest-first, so `:9`
  ranked above `:11`.

- **A failed Lambda build deployed a 97-byte text file.** The build error was
  discarded, and a placeholder was written so `archive_file` would not complain.
  The result deployed green and failed every invocation with
  `Runtime.InvalidEntrypoint`.

- **`terraform apply` silently rolled back CI deployments.** ECS services now
  carry `ignore_changes = [task_definition]`: Terraform owns the service's shape,
  CI owns the revision running in it.

- **Slack failures could fail a deployment**, causing EventBridge to retry and
  post duplicates. Notification can no longer fail an invocation, and permanent
  errors are no longer classified as retryable.

- **`context.Context` was accepted by every handler and then discarded** at the
  deployer boundary. It now reaches every AWS SDK call, and retries respect
  cancellation instead of sleeping past the Lambda deadline.

- **Two template conditions never resolved** — `appsync.resolvers` and
  `pubsub_appsync.appsync.auth_lambda` — so `vtl_templates_yaml` and
  `auth_lambda_path` had never reached the module. A false `{{#if}}` is
  indistinguishable from a disabled feature.

- **The AppSync authorizer had no `aws_lambda_permission`**, so AppSync could not
  invoke it at all.

### AppSync authorizer

`JWKS_URI` fell back to a hardcoded third-party endpoint when unset, and
Terraform set only `EXAMPLE_VAR` — so the fallback was always the path taken, and
whoever controlled that tenant could mint tokens every deployment accepted.
Verification was also skipped entirely when `NODE_ENV=development`, trusting a
base64-decoded payload.

Both are removed. `JWKS_URI` is required and fails closed, issuer and audience
are enforced when set, `resolverContext` values are strings as AppSync requires,
and denials carry reason codes with TTLs that distinguish an invalid token from a
JWKS outage.

### Added

- **`auto_deploy` per target** (backend, services, scheduled tasks). CI policy,
  distinct from `enabled`: whether an ECR push, SSM change or S3 env-file write
  may redeploy without anyone asking. Manual deploys ignore it. Absent means
  `true`, so projects predating the field are unaffected.

- **A boundary test spanning Terraform and Go.** A golden fixture of the
  identifiers Terraform emits, asserted against the real resolver, covering
  environment variable names as well as their contents. This is the mechanism
  that keeps the backend bug fixed; corrupting either side fails the build.

- **CI that actually runs it** (`.github/workflows/ci.yml`): build, vet, gofmt
  and `go test -race` for both Go modules, plus `terraform fmt` and `validate`.
  There was previously no workflow running any test.

### Changed

- AWS SDK v1 (end of support July 2025) → v2; Go 1.20 → 1.22.
- Hand-rolled logging → `log/slog`. Attributes are top-level rather than nested
  under `fields`, so CloudWatch Logs Insights queries need updating.
- The Lambda is built for **arm64** and packaged by Terraform.
- Manual-deploy snippets emit `project` so deploys can be scoped per project.
- Removed: `SERVICE_CONFIG` (passed but never read) and the CLI's separate amd64
  Lambda build (produced an artifact nothing deployed).

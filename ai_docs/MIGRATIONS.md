# YAML Schema Migration System

## Overview

The meroku application includes a comprehensive YAML schema migration system that automatically upgrades configuration files to the latest format. This ensures backward compatibility when the schema evolves over time.

## Key Features

- **Automatic Migration**: YAML files are automatically migrated when loaded
- **Version Detection**: Intelligently detects the current schema version
- **Backup Creation**: Creates timestamped backups before migration
- **Manual Migration**: CLI commands for manual migration
- **Extensible**: Easy to add new migrations for future changes

## Schema Version History

| Version | Description | Key Changes |
|---------|-------------|-------------|
| 1 | Initial version | Base schema with no version field |
| 2 | Aurora Serverless v2 | Added `aurora`, `min_capacity`, `max_capacity` to postgres; Added ALB configuration |
| 3 | DNS Management | Added DNS fields: `zone_id`, `root_zone_id`, `is_dns_root`, `delegation_role_arn`, etc. |
| 4 | Backend Scaling | Added backend scaling config: `backend_desired_count`, `backend_autoscaling_*`, `backend_cpu`, `backend_memory` |
| 5 | Account Tracking | Added `account_id` and `aws_profile` for better AWS account management |
| 6 | Custom VPC | Added `use_default_vpc` and `vpc_cidr`; Removed deprecated VPC fields |
| 7 | ECR Strategy | Added `ecr_strategy`, `ecr_account_id`, `ecr_account_region` for flexible ECR configuration |
| 8 | ECR Trusted Accounts | Added `ecr_trusted_accounts` array for cross-account ECR pull access |
| 9 | Amplify Domains | `subdomain_prefix` replaces `custom_domain` + `enable_root_domain` |
| 10 | Per-service ECR | Added `ecr_config` to services, event_processor_tasks and scheduled_tasks |
| 11 | awsvpc Ports | `host_port` forced to match `container_port` |
| 12 | Postgres Booleans | All postgres boolean fields written explicitly |
| 13 | Multi-rule EventBridge | `rules[]` array in event_processor_tasks |
| 14 | CloudFront | CloudFront CDN configuration |
| 15 | Multiple CloudFront | `cloudfront_distributions[]` array |
| 16 | State Locking | `state_lock_table` for DynamoDB state locking |
| 17 | Multi-domain SES | `domains[]` array with optional per-domain `zone_id` |
| 18 | Global test_emails | `test_emails` moved to global SES level |
| 19 | Service enable/disable | `enabled` on services |
| 20 | Task enable/disable | `enabled` on scheduled_tasks and event_processor_tasks |
| 21 | AppSync authorizer | `jwks_uri`, `jwt_issuer`, `jwt_audience` — written **empty**, never guessed |
| 22 | CI/CD auto-deploy | `backend_auto_deploy` and per-target `auto_deploy` |
| 23 | AppSync auth modes | `auth_mode` and `api_key_enabled` on `pubsub_appsync` |
| 24 | Cognito key repair | `cognito.dashboard_callback_ur_ls` → `dashboard_callback_urls` |
| 25 | container_command list | `scheduled_tasks[].container_command` normalized from a scalar to `list(string)` |
| 26 | EC2 capacity pools | `runtime` (`fargate`\|`ec2`) and `compute_pool` on the backend and services |
| 27 | Egress strategy | `egress_strategy` (`public_ip`\|`nat_gateway`\|`nat_gateway_ha`), defaulting to `public_ip` |
| 28 | Shared GitHub OIDC | `workload.github_oidc_create_provider`, defaulting to `true` |
| 29 | backend_container_command list | `workload.backend_container_command` normalized from a scalar to `list(string)` |
| 30 | Service network access | `services[].network_access` (`public`\|`internal`\|`full_open`\|`none`); existing services pinned to `full_open`. These are the values v30 added; the current list is in [Service network access](./SERVICE_NETWORK_ACCESS.md) |
| 31 | Name-based policy as flags | Environment `auto_deploy` (`true` only in `dev`), every non-dev target turned off, `is_prod` for `prod` and `production`, and `prod`'s domain settings. See [Environment Policy](./ENVIRONMENT_POLICY.md) |
| 32 | Neon Postgres (opt-in) | Top-level `neon` block and per-service `workload.backend_neon` / `services[].neon`. Only an env that already has `neon:` changes: `owner_role: neondb_owner`, `create: false` on every `databases[]` entry, and in create mode `project.pg_version: 17`, each written only where absent. A file with a `schema_version` newer than the binary is refused by every loader and left unchanged |
| 33 | Backend statements under `policy` | Appends `workload.backend_policies` entries (never rendered) to `workload.policy`, after the statements already there, and removes the key; an empty one is just removed. They are granted from the next apply. A `backend_policies` that is not a list, or a `policy` that is not a list, is left with a warning and refused by `meroku generate`. `workload.policies` (managed policy ARNs) is not migrated; generate refuses it when non-empty |

Current version: **v33**

### A note on v30 — the default and the migration disagree on purpose

An absent `network_access` renders as `public` (front door only), because that
is the right choice for a service someone is adding today. Every service that
existed before v30 behaved like `full_open` (the container port open to the
internet as well), so the migration writes `full_open` onto each of them. Both
choices are needed: without the migration, every existing service would be
narrowed on its next apply; without the `public` default, new services would
copy a setting nobody chose. See
[SERVICE_NETWORK_ACCESS.md](./SERVICE_NETWORK_ACCESS.md).

This table is a transcription, and a transcription rots. The authority is
`CurrentSchemaVersion` in `app/migrations.go`, with the per-version history in
the comment block above it and `AllMigrations` below it. If the number here and
the constant there disagree, the constant is right and this table is behind —
which is what happened to CLAUDE.md, where the same number sat at "Version 8"
for twenty versions.

### Optional blocks that need no migration

A new top-level block that is absent on every existing file, and whose absence
renders nothing, needs no migration and no version bump: there is no value to
write that would change what the next apply deploys. `github_runners`
([GITHUB_RUNNERS.md](./GITHUB_RUNNERS.md)) is one. Its struct field is a
pointer with `omitempty`, so a save of a file without the block writes none.

`amplify_apps[].custom_rules` ([amplify.md](./amplify.md#rewrites-and-the-api-proxy))
is another: an app without rules renders no rule and no `workload_urls`.

The same holds for `policy` on `services[]`, `scheduled_tasks[]` and
`event_processor_tasks[]` ([WORKLOAD_IAM.md](./WORKLOAD_IAM.md)): absent renders
no policy, and the struct fields use `omitempty`. `workload.policy` gained
optional `effect` and `conditions`; a statement without them renders the
document it always did.

`data_bucket` ([DATA_BUCKET.md](./DATA_BUCKET.md)) is another, with one
difference: the bucket it configures exists in every environment whether or not
the block is present. The block only lists shared folders, so absent means "no
shared folders" and there is still nothing to write. Its struct field is a
pointer with `omitempty` too.

`vaults` ([VAULTS.md](./VAULTS.md)) is another: the top-level list and each
workload's `vaults` connections are optional. Absent means no vaults and no
connections, which renders a `vaults` module that checks nothing and grants
nothing, so there is nothing to write. The struct fields (`Env.Vaults` and
`Vaults` on the backend workload, services, scheduled tasks and event tasks)
use `omitempty`.

`vaults[].secrets`, the list of each vault's secret names, has no migration on
purpose, although a vault without it is refused by `meroku generate`. The names
are the parameters already under the vault's path in SSM, and a migration reads
only the YAML: it cannot know them. Writing `secrets: []` instead would let the
next apply drop every vault secret from every connected task definition. So the
key stays absent until the user fills it, and the refusal says how: the web UI's
Vaults tab lists the names in SSM and imports them. `Vault.MarshalYAML` writes
`secrets` only when the key was there, so a struct save keeps a missing list
missing and `[]` as `[]`.

`event_bus`, and `events` on `workload`, `services[]`, `scheduled_tasks[]` and
`event_processor_tasks[]`, with `event_processor_tasks[].rules[].bus`
([EVENTS.md](./EVENTS.md)), need no migration either: absent renders the default
bus, no queue and no PutEvents grant, and the struct fields are pointers or use
`omitempty`. One change has no migration on purpose: `events:PutEvents` is no
longer granted by default, so a workload that publishes needs an
`events.produces` entry. That is a change of permissions, not of the YAML, and no
migration could write the entry, because only the project knows which
detail-types each workload publishes.

`valkey` ([VALKEY.md](./VALKEY.md)) is another: absent, or `enabled: false`,
renders no cache, no security group and no variables. Its defaults
(`engine_version: "8"`, `max_storage_gb: 1`) apply only to an enabled block and
live in `app/valkey.go`, so nothing is written to existing files. Its struct
field is a pointer with `omitempty`.

`kms_keys` ([KMS_KEYS.md](./KMS_KEYS.md)) is another: the top-level list and each
workload's `kms_keys` connections are optional. Absent means no keys, which
renders a `kms_keys` module that creates nothing, grants nothing and gives no
workload a variable. `key_spec` and `retired` default in `app/kms_keys.go`
(`ECC_NIST_P256`, `false`), never in the YAML. The struct fields (`Env.KMSKeys`
and `KMSKeys` on the backend workload, services, scheduled tasks and event tasks)
use `omitempty`.

### A note on v23's two defaults

v23 is the one migration that does **not** write the safer of two values
everywhere, and the reasoning is worth knowing before you copy the pattern.

- `auth_mode` is inferred as `lambda` for every existing config. Not because
  `lambda` is preferred — the two native modes are cheaper and run no Lambda —
  but because `authentication_type` was hardcoded to `AWS_LAMBDA` before the
  setting existed. Writing anything else would change what the next apply
  deploys. Note this holds even where `auth_lambda: false`: that flag only ever
  chose whose authorizer *source* was packaged.
- `api_key_enabled` is written `false` where AppSync is disabled and **`true`
  where it is enabled**. An enabled environment has a live API key in AWS right
  now, because the module created one unconditionally. Writing `false` would
  delete that key on the next apply and break any client holding it. Breaking a
  working API to close a weakness nobody reported that day is the worse failure,
  so the migration preserves the credential and prints a loud notice explaining
  what it is and how to remove it. "Default off" holds for every **new**
  environment and for every environment with nothing to lose.

### A note on v24 — repairing a key rather than adding one

v24 is the only migration so far that **renames** an existing key instead of
adding a new one, so it is worth saying why that is a migration at all.

`Cognito.DashboardCallbackURLs` was tagged `yaml:"dashboard_callback_ur_ls"` — an
acronym-splitting snake_case conversion of the Go field name. Everything else in
the system used `dashboard_callback_urls`: `env/main.hbs`, `modules/cognito`, the
web UI's TypeScript types, and the documentation. The struct was the only thing
that disagreed, and it is the thing that reads and writes the file.

So every load silently dropped whatever URLs the user had configured, and every
save wrote the empty result back under the misspelt name. Fixing the tag alone
would not help anyone: their file still holds the wrong key, and the template
would keep reading a key that is not there. The repair has to happen on disk.

Where both keys exist, the correctly spelled one wins — it is the one the
template reads, so it is what is deployed today, and a migration must not change
what the next apply produces. The discarded value is printed rather than dropped
in silence.

Mode-specific optional fields (`oidc_issuer`, `oidc_client_id`,
`cognito_app_id_client_regex`, `required_claims`) are deliberately **not**
written by the migration. Per CLAUDE.md, optional fields with sensible fallbacks
belong to the `default` helper in the template; a migration writes the core
policy fields that should always be explicit. Writing an empty `oidc_issuer` into
every lambda-mode config would be noise nothing reads.

## How It Works

### Automatic Migration

When you load a YAML file (e.g., `dev.yaml`, `prod.yaml`), the system:

1. Reads the file and detects its current schema version
2. If the version is older than the current version, it:
   - Applies all necessary migrations in sequence, in memory
   - Updates the `schema_version` field
   - Creates a timestamped backup (e.g., `backup/dev.yaml.backup_20251015_211246`)
   - Prints the comments that the migration cannot keep
   - Changes the file, and only the lines that differ

Example output:
```
═══════════════════════════════════════════════════════════
  YAML Schema Migration Required
═══════════════════════════════════════════════════════════
File: project/dev.yaml
Schema version detected: v2 (current: v5)
Applying migrations...
  → Migrating to v3: Adding DNS management fields
  → Migrating to v4: Adding backend scaling configuration
  → Migrating to v5: Adding Account ID and AWS Profile fields
✓ Successfully migrated to v5
  ✓ Backup created: project/backup/dev.yaml.backup_20251015_211246
  ✓ Migrated file saved: project/dev.yaml
═══════════════════════════════════════════════════════════
```

### Manual Migration

You can manually migrate files using the CLI:

```bash
# Migrate a specific file
./meroku migrate dev.yaml

# Migrate all YAML files in the project directory
./meroku migrate all

# Show migration help
./meroku migrate
```

`migrate all` works on the environment files in `project/`, or in the current directory when there is
no `project/`. It leaves other YAML files, such as `dns.yaml`, alone. If a file cannot be migrated, it
goes on with the rest and then ends with an error that names the file.

## Version Detection Logic

The system uses intelligent detection to determine the schema version:

1. **Explicit version**: If `schema_version` field exists, use it
2. **Field presence detection**: Otherwise, detect based on fields present:
   - v5: Has `account_id` or `aws_profile`
   - v4: Has `backend_desired_count` in workload
   - v3: Has `zone_id` in domain
   - v2: Has `aurora` in postgres
   - v1: Default (no version indicators)

## Migration Safety

### Backups

Every migration that changes a file creates a timestamped backup first, in `backup/` beside the file:
- Format: `backup/<original-filename>.backup_YYYYMMDD_HHMMSS`
- Example: `backup/dev.yaml.backup_20251015_211246`

### Comments and formatting

A migration changes only the lines that differ (`app/env_migrate.go`, `app/yamledit`). Comments, key
order and all other lines stay as they were.

- **A comment goes with its setting.** When a migration removes or rewrites a setting, the comments on
  it go too. meroku lists them before it writes, and the backup keeps them:

  ```text
    ⚠️  1 comment(s) go with the settings this migration removes or rewrites. The backup keeps them:
       line 10: # not yet
  ```

- **Some files cannot be edited in place**, for example one with a YAML alias. meroku says so, makes the
  backup, and writes the whole file again without its comments, key order and formatting.
- **An ambiguous file is refused** and not changed: one with a key that stands twice in the same block,
  or with a second YAML document. Correct it and run meroku again.

Over MCP, a migration that would drop comments stops with `comments_would_be_lost` until the call allows
it, and a file that cannot be edited in place is refused. See [MCP Server](./MCP_SERVER.md).

### Idempotent Migrations

Running a migration a second time changes nothing. Most migrations only add missing fields with default
values. Some rename, move or remove a field: the version table above says which.

## Adding New Migrations

To add a new migration for schema changes:

1. **Update CurrentSchemaVersion** in `migrations.go`, and the line for the new
   version in the history comment directly above it:
   ```go
   const CurrentSchemaVersion = 6  // Increment
   ```

2. **Add migration to AllMigrations**:
   ```go
   {
       Version:     6,
       Description: "Add new feature X",
       Apply:       migrateToV6,
   }
   ```

3. **Implement migration function**. It takes the writer `applyMigrations` passes it and
   prints only to that writer, never with `fmt.Print*` or to `os.Stdout`:
   ```go
   func migrateToV6(data map[string]interface{}, out io.Writer) error {
       fmt.Fprintln(out, "  → Migrating to v6: Add new feature X")

       // Add new fields with defaults
       if _, exists := data["new_field"]; !exists {
           data["new_field"] = "default_value"
       }

       return nil
   }
   ```

4. **Update detection logic** in `detectSchemaVersion()`:
   ```go
   // Check for v6 fields
   if _, hasNewField := data["new_field"]; hasNewField {
       return 6
   }
   ```

   The writer is `os.Stdout` when the file is rewritten (`loadEnvWithMigration`,
   `meroku migrate`) and `io.Discard` for the read-only loads (`loadWebEnv`, `loadWebEnvMap`,
   `loadEnvMapReadOnly`). The read-only loads run on every `GET /api/config-warnings` and before
   a TUI deploy, so a migration that prints to stdout puts its text on the web server's console
   and over the deploy warnings screen. See
   [Configuration warnings](./CONFIG_WARNINGS.md#migrations-write-to-the-writer-they-are-given).

5. **Name the blocks that move.** If the migration renames a key or moves a block, add a function to
   `migrationMoves` in `app/env_migrate.go`. The editor then takes the comments along. Without it, the
   old block is removed with its comments and a new one is written.

6. **Add a row to the Schema Version History table above** and bump the
   "Current version" line under it. Nothing enforces this, which is exactly why
   the table had been four versions behind — it is the step to do in the same
   commit as step 1 or not at all.

## Migration Examples

### Example: Adding Aurora Support (v1 → v2)

Before (v1):
```yaml
postgres:
  enabled: true
  dbname: mydb
  username: admin
  engine_version: "14"
```

After (v2):
```yaml
postgres:
  enabled: true
  dbname: mydb
  username: admin
  engine_version: "14"
  aurora: false           # Added
  min_capacity: 0.5       # Added
  max_capacity: 1.0       # Added
schema_version: 2         # Added
```

### Example: Adding Account Tracking (v4 → v5)

Before (v4):
```yaml
project: myproject
env: dev
region: us-east-1
```

After (v5):
```yaml
project: myproject
env: dev
region: us-east-1
account_id: ""          # Added
aws_profile: ""         # Added
schema_version: 5       # Updated
```

### Example: Adding ECR Trusted Accounts (v7 → v8)

Before (v7):
```yaml
project: myproject
env: dev
ecr_strategy: local
ecr_account_id: ""
ecr_account_region: ""
schema_version: 7
```

After (v8):
```yaml
project: myproject
env: dev
ecr_strategy: local
ecr_account_id: ""
ecr_account_region: ""
ecr_trusted_accounts: []    # Added - empty array for new field
schema_version: 8           # Updated
```

**Note**: The `ecr_trusted_accounts` field enables bidirectional YAML updates when configuring cross-account ECR access. When a target environment is configured to pull from a source environment, both YAML files are automatically updated:
- **Target**: Gets `ecr_strategy: cross_account` with source account details
- **Source**: Adds target to `ecr_trusted_accounts` array for trust policy generation

## Troubleshooting

### Migration Failed

If a migration fails:
1. Check the error message for details
2. Restore from the backup file if needed
3. Fix any issues in the YAML file
4. Run the migration again

### Backup Not Created

If no backup is created, the file is already at the current version. No migration is needed.

### Manual Restoration

To restore from a backup:
```bash
cp backup/dev.yaml.backup_20251015_211246 dev.yaml
```

## Best Practices

1. **Test in dev first**: Always test migrations on development environments before production
2. **Keep backups**: Don't delete backup files until you've verified the migration
3. **Version control**: Commit YAML files to git before and after migration
4. **Review changes**: Check the migrated file to ensure all fields are correct
5. **Manual migration**: Use `./meroku migrate all` when updating multiple environments

## Testing

The migration system has comprehensive test coverage with 8 test suites:

```bash
# Run all migration tests
cd app && go test -v

# Run specific test
go test -v -run TestApplyMigrationsChain
```

**Test Coverage:**
- ✅ Version detection (5 sub-tests for v1-v5)
- ✅ Individual migrations (v2, v3, v4, v5)
- ✅ Full migration chain (v1 → v5)
- ✅ Idempotency (safe to run multiple times)
- ✅ File I/O with backup creation
- ✅ Value preservation (existing data not modified)

All tests pass in < 1 second.

For detailed test documentation, see [Migration Tests](./MIGRATION_TESTS.md)

## Files

- `app/migrations.go` - Migration system implementation
- `app/env_migrate.go` - Migrated data to edits of the file, with comments kept
- `app/yamledit/` - The YAML editor
- `app/migrations_test.go` - Comprehensive test suite
- `app/model.go` - YAML structure definitions and loading
- `app/main.go` - CLI command handling

## Technical Details

### Migration Flow

```
loadEnv()
  → loadEnvWithMigration()
    → Read YAML file
    → Unmarshal to map[string]interface{}
    → detectSchemaVersion()
    → applyMigrations(data, version, os.Stdout) if needed
      → Apply each migration in sequence
      → Set schema_version
    → Compute the edits of the text, with comments kept
    → Create backup
    → Write the file, if it is still the one that was read
    → Unmarshal to Env struct
    → Return Env
```

### Read-only loads

`loadWebEnv` and `loadWebEnvMap` (used by the web API, for the served project only) and
`loadEnvMapReadOnly` (used by the configuration warnings of the TUI) migrate in memory and never
write the file:

```
loadEnvMapReadOnly(env)
  → Read YAML file
  → checkSchemaNotNewer()             (a newer schema_version is an error)
  → applyMigrations(raw, version, io.Discard)
  → yaml.Marshal + yaml.Unmarshal     (values get the types generate sees)
  → convertToJSONCompatible()
```

No backup is created and nothing is printed.

### Data Structure

Migrations work on `map[string]interface{}` to handle:
- Missing fields
- Different types
- Nested structures
- Array elements

After migration, the data is unmarshaled to the typed `Env` struct for use in the application.

## Future Enhancements

Potential improvements for the migration system:

1. **Rollback support**: Ability to downgrade to previous versions
2. **Dry-run mode**: Preview changes without applying
3. **Migration validation**: Verify migrated data is valid
4. **Custom migration hooks**: Allow projects to define custom migrations
5. **Migration history**: Track which migrations have been applied

---

**Note**: This migration system ensures that legacy YAML configuration files continue to work as the schema evolves, providing a smooth upgrade path for users.

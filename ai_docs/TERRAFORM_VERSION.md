# Terraform version

meroku runs the Terraform version that each environment's state needs. It reads that
version from the state, gets the exact binary (from its own cache, from PATH, or by a
verified download), and starts that binary by its absolute path. It never runs the bare
name `terraform`, and it never raises the version stamped in a state unless the user runs
`meroku terraform upgrade`.

Code: `app/terraform_version.go` (rules), `app/terraform_backend.go` (which state
object), `app/terraform_state_version.go` (the read), `app/terraform_resolve.go`
(resolution per operation), `app/terraform_guard.go` (the check before a write),
`app/child_env.go` (`newTerraformCmd`), `app/terraform_upgrade.go`,
`app/terraform_cli.go`, `app/terraform_messages.go` (every printed text), and the
installer package `app/tfinstall/`.

## Which version

Terraform writes its own version into the state (`terraform_version` in the state JSON),
and every write stamps the running version. So the state names the version that must run.

| The state object | Version meroku uses |
|---|---|
| exists and has content | its `terraform_version`, exactly |
| does not exist | `pinnedTerraformVersion` in `app/terraform_version.go` (1.17.3) |
| exists with zero bytes | the pinned version |
| cannot be read (access, network) | none: meroku stops with "Terraform version unknown" |
| is not a Terraform state (not JSON, not format 4, no `terraform_version`) | none: meroku stops |

A state may exist when the read fails, so meroku never guesses. The read is one S3
`GetObject` with the YAML's `aws_profile` and `region`, before any Terraform runs.
`MEROKU_SKIP_STATE_RECONNECT` does not skip it.

Version identity is string equality after one leading `v` is removed: `1.17.3+ent` is not
`1.17.3`, and `1.17.0-rc1` is not `1.17.0`.

A state version newer than the pinned one is used as it is, with the line
`ℹ️  Terraform 1.18.0 is newer than 1.17.3, the version this meroku was tested with.`
meroku never lowers a state's version.

### The floor

The generated configuration requires Terraform `>= 1.10.0` (`terraformFloor`), and
`>= 1.14.0` (`terraformFloorNeon`) for an environment with `neon:` in its YAML or with a
Neon or Postgres provider in `env/<env>/.terraform.lock.hcl`. The floor compares major,
minor and patch only, as Terraform does, so `1.14.0-rc1` meets `>= 1.14.0`.

A state below the floor stops a deploy, destroy, sync and `meroku terraform install` before
anything is downloaded, with a text that names `meroku terraform upgrade <env>`.
`meroku terraform version` reports it (`meets_floor: false`) and exits 0.

### A state stamped with a pre-release or build metadata

meroku reads such a state with the exact matching binary (`version`, `install`, a plan
and `sync` work). Every command that can write the state (`apply`, `destroy`,
`import`, `state rm`, ...) is refused before it starts, because Terraform stamps the
plain version and the write would change the stored version without being asked. The
refusal names `meroku terraform upgrade <env>`.

## Which state object

The state is always an S3 object: meroku renders an S3 backend only (`env/main.hbs`).
The object meroku reads the version from, the lock it checks or takes, and the object the
Terraform child uses are the same object:

- Bucket, key and region are the YAML's `state_bucket`, `state_file` and `region`. In a
  named workspace (`TF_WORKSPACE`) the key is `env:/<workspace>/<state_file>`, built with
  `path.Join` as Terraform's S3 backend builds it. The lock object is `<key>.tflock`.
- The YAML's `aws_profile` and `region` win over the shell's `AWS_PROFILE` and
  `AWS_REGION`. When they differ, meroku prints one line naming both and uses the YAML's
  for the pre-flight and for every Terraform child.
- These variables are removed from every Terraform child, with one line saying so:
  `TF_DATA_DIR`, `TF_CLI_ARGS`, every `TF_CLI_ARGS_<name>`, `AWS_S3_ENDPOINT`,
  `AWS_DYNAMODB_ENDPOINT`, `AWS_IAM_ENDPOINT`, `AWS_STS_ENDPOINT`. `AWS_ENDPOINT_URL` and
  `AWS_ENDPOINT_URL_<SERVICE>` pass through.
- Every child gets `TF_WORKSPACE` set to the workspace meroku resolved (`default` when the
  variable is unset), so a later `terraform workspace select` cannot move it. A directory
  whose `.terraform/environment` names another workspace is refused.
- Backend agreement: before any version is read or any binary obtained, meroku compares
  `env/<env>/main.tf` (for `init`) or `env/<env>/.terraform/terraform.tfstate` (for
  every other command) with the YAML: type `s3`, the same bucket, key and region,
  `workspace_key_prefix` unset or `env:`, and no setting other than `encrypt` and
  `use_lockfile` (an `endpoints`, `assume_role`, `dynamodb_table` or `profile` setting is
  refused). A `.terraform` initialised for another backend while `main.tf` agrees is
  repaired by the deploy with `init -reconfigure`, as before. A wrong `main.tf` stops with
  a text that says to run `meroku generate <env>`.

## One resolution per operation

An operation is one deploy, destroy, sync, generate, `meroku terraform` subcommand, main
menu action or web request. It resolves an environment once (one state read, one installer
call) and runs the same binary for every Terraform child: init, plan, show and apply.
Nothing expires on a timer. A web request has an operation of its own, so it never changes
the binary a running deploy holds. A failed resolution is not kept; the next call tries
again.

Every deploy, destroy, sync and `install` resolves before any full-screen view starts, so
a download prints as plain lines. A Terraform child started from a path that did not
resolve first (for example the events state read inside `generate`) resolves by itself
and prints its lines to stderr.

## The check before every write (the guard)

Directly before meroku starts a Terraform command that can write the state, it reads the
state's version again (one `GetObject`). The command starts only when the version is still
the one this operation resolved, or when the state is still absent or empty and the
operation chose the pinned version. Otherwise it stops with "`<env>`'s state is now at
Terraform `<now>`; this run started with `<before>`" and nothing is written. A PATH
binary is asked for its version again at the same moment.

Read-only verbs (`plan`, `show`, `output`, `validate`, `state list`, `state show`,
`state pull`, a plain `init`) are not checked. Anything not known to be read-only counts
as a write.

Residual: an upgrade from another machine that lands in the seconds between this check and
Terraform taking its own lock is stamped back by the write. That window is accepted.

## Where the binary comes from

Order, the first that has the exact version wins:

1. **meroku's cache.** Used only when the files and directories pass the trust check below
   and the binary's SHA-256 and size match its install record. The cached binary is not
   run to decide this, and its hash is computed once per process.
2. **PATH.** `terraform` on PATH, after symlinks are resolved, is used only when it is a
   regular file named `terraform`, does not start with `#!`, and `terraform version -json`
   (run in `env/<env>`, or in the project root when that directory does not exist yet)
   reports exactly the needed version and this platform. A wrapper script (tfenv, asdf
   shims) is never run. A symlink to a file named `terraform_1.14.3` is not used. A PATH
   binary of another version is asked for its version and nothing else.
3. **Download** from `https://releases.hashicorp.com/terraform`, verified, into the cache.

Each candidate not used is printed with the reason, for example
`ℹ️  terraform on PATH (/opt/homebrew/bin/terraform) is 1.17.3; dev needs 1.14.3, so it is not used.`

### Download and verification

Files, for version `V` and platform `P` (`darwin_arm64`, `linux_amd64`, ...):
`V/terraform_V_SHA256SUMS`, `V/terraform_V_SHA256SUMS.sig`, `V/terraform_V_P.zip`.

1. `SHA256SUMS` and its signature are downloaded into memory.
2. The signature must be a valid OpenPGP signature over those exact bytes by HashiCorp's
   release key (primary key or a signing subkey). An expired key is refused with its own
   text.
3. The line for `terraform_V_P.zip` is taken from the signed file. No line: this version
   has no build for this platform.
4. The zip is streamed into a temporary directory in the cache and its SHA-256 compared
   with the signed line.
5. Only then is the zip opened. Only the regular entry named exactly `terraform` is
   written; everything else is ignored.
6. The new binary is run once, `version -json`, and must report `V` and `P`.
7. The binary and its `install.json` are moved into place by rename, the binary first.

HTTPS only, TLS 1.2 or later, proxy from the environment, at most 3 redirects to the same
host and port over HTTPS, size limits (64 KiB, 16 KiB, 256 MiB for the zip, 768 MiB for the
binary), no retries. There is no variable or flag that changes the download source, and no
switch that turns verification off. Every check runs in Go; meroku does not call curl,
unzip or gpg. A check that fails deletes the download and runs nothing.

Concurrent requests for one version in one meroku process share one download. Several
meroku processes may install the same version at once; each succeeds and the files are
byte-identical.

### The cache

```
<user cache dir>/meroku/terraform/<version>/<os>_<arch>/terraform      0700
<user cache dir>/meroku/terraform/<version>/<os>_<arch>/install.json   0600
```

`<user cache dir>` is Go's `os.UserCacheDir()`: `$HOME/Library/Caches` on macOS,
`$XDG_CACHE_HOME` or `$HOME/.cache` on Linux. Directories are created 0700. Nothing is
written inside the project (except the upgrade's backup, below).

Trust check (Unix): the cache root, the version directory and the platform directory must
be real directories (not symlinks), owned by the current user, and not writable by group
or others; `terraform` and `install.json` must be regular files with the same properties.
A violation stops with a text naming the path; meroku changes nothing there. It protects
against network tampering and against other local users. A process already running as the
same user is out of scope: it could replace meroku or PATH itself.

`install.json` records the version, platform, the binary's SHA-256 and size, the zip URL
and SHA-256, the `SHA256SUMS` URL, the fingerprint of the key that verified the download,
and the install time.

meroku never deletes a published `terraform` or `install.json`; a broken entry is
replaced by a fresh verified download, by rename. Deleting any part of the cache by hand is
safe while no meroku runs; it is rebuilt on the next run. Versions already in the cache keep
working without network access to the release server (the state is still read from S3).

## The signing key, and the key file override

HashiCorp's public key is built into meroku (`app/tfinstall/hashicorp.asc`, primary
fingerprint `C874011F0AB405110D02105534365D9472D7468F`).

`MEROKU_TERRAFORM_PGP_KEY_FILE=<file>` makes meroku check downloads against the armored
public key in that file instead. It exists for the day HashiCorp replaces or re-dates its
key before a meroku release carries the new one. It changes who is trusted: with the
variable set, whoever controls that file, not HashiCorp, decides which bytes meroku accepts
as Terraform. Therefore:

- every run that resolves a Terraform version while the variable is set prints
  `⚠️  MEROKU_TERRAFORM_PGP_KEY_FILE is set: Terraform downloads are checked against the key in <file> (fingerprint <40 hex>), not against HashiCorp's key built into meroku. Whoever controls that file decides which Terraform meroku accepts.`
- the fingerprint that verified a download is written into `install.json`, and a cached
  binary verified by another key than the built-in one prints a warning when it is used;
- a file that cannot be read or holds no public key is an error. meroku does not fall back
  to its built-in key.

## Commands

Run from the project root (or from `env/<env>`). The YAML is `<env>.yaml` or
`project/<env>.yaml` (also `.yml`); it is read as it is, without migration. None of these
commands creates `env/<env>`.

### `meroku terraform version <env> [--json]`

Checks both backend documents and the workspace, reads the state, and reports the needed
version, why, the pinned version, the floor, and whether the binary is already in the cache
or on PATH. It downloads nothing and creates nothing, the cache directory included. It
runs no Terraform except the `version -json` question to a PATH binary.

With `--json`, stdout holds exactly one JSON object and the other lines go to stderr:

```json
{"env":"dev","needed":"1.14.3","reason":"state","state_version":"1.14.3","state_serial":42,
 "state_url":"s3://example-terraform-state/dev.tfstate","pinned":"1.17.3","floor":"1.10.0",
 "meets_floor":true,"installed":true,"binary":"/Users/me/Library/Caches/meroku/terraform/1.14.3/darwin_arm64/terraform","source":"cache"}
```

`reason` is `state`, `no-state` or `empty-state`. `binary` and `source` (`cache` or
`path`) are empty when `installed` is false. Exit 1 on a backend mismatch, a state that
cannot be read, or a workspace mismatch; 0 otherwise, also below the floor.

### `meroku terraform install <env>`

Resolves as every Terraform path does (floor included) and makes sure the binary is there,
downloading it when needed. With the version already cached it makes no request to the
release server. Exit 0, or 1 on any error.

### `meroku terraform upgrade <env> [version] [--yes]`

Raises the version stamped in the environment's state to `version` (default: the pinned
version). This is the only way meroku changes a state's version, and only upward.

The target must be a stable release: `1.18.0-rc1` and `1.17.3+ent` are refused. A state
stamped `X+meta` or `X-rc1` may be moved to `X` or higher.

What it does, in order:

1. Checks the target (stable, at least the floor), loads the YAML, checks the workspace,
   checks that `env/<env>/main.tf` exists (otherwise it names `meroku generate <env>`), and
   checks backend agreement.
2. Reads the state once, without a lock. No state, a zero-byte state, or a state already at
   the target ends here with exit 0; a target lower than the state, or a state that cannot
   be read, ends here with exit 1. Nothing is downloaded, locked or written in these cases.
3. Prints `Upgrade <env>'s state (<s3 url>) from Terraform <current> to <target> (serial <n>).`
   and that every machine and CI job that runs Terraform on the environment will need the
   target version afterwards, then asks (default No). Without a terminal, or with `CI` set,
   it needs `--yes`. `--yes` skips only the question. No lock is held while it waits.
4. Creates `.meroku/terraform-upgrade/` (0700) and a `.gitignore` holding `*` when there
   is none. Inside a git work tree it asks `git check-ignore` whether the backup file is
   ignored; if not, it stops (exit 1) and says to add `*` to
   `.meroku/terraform-upgrade/.gitignore`.
5. Gets the target binary (cache, PATH or download) and runs `init -input=false` with it
   in `env/<env>`.
6. Takes the state lock itself: it creates `<state key>.tflock` only if none exists, with
   the seven fields Terraform writes (`ID`, `Operation` = `meroku terraform upgrade`,
   `Info` = `meroku pid <pid> host <hostname> exe <executable name>`, `Who`, `Version`,
   `Created`, `Path`). An existing lock stops it (exit 1) and is left as it was. While the
   lock is held, every other Terraform that locks is refused.
7. Reads the state again under the lock. If the version or the serial is not what the
   question showed, or the object is gone, empty or unreadable, it stops (exit 1):
   "changed after you were asked ... Nothing was written."
8. Writes a backup of the state as read under the lock to
   `.meroku/terraform-upgrade/<env>-<YYYYMMDD-HHMMSS>.tfstate` (mode 0600, `-2`, `-3`
   when the name is taken; never overwritten). It holds the full state, secrets included.
9. Runs `terraform state push -lock=false -` with the target binary, feeding the same
   state with only `serial` raised by one. Terraform stores it stamped with its own
   version (serial old + 2 with Terraform 1.10 to 1.17).
10. Reads the state again and checks: the target version, the same lineage, a greater
    serial.
11. Removes its lock with a delete that is conditional on the object it wrote, so a lock
    someone else wrote in the meantime is never deleted. This runs after every outcome,
    also after an error or Ctrl-C (SIGINT, SIGTERM, SIGHUP). If the removal fails it prints
    the lock's URL and ID and the `force-unlock` command to remove it.

| Exit | Meaning |
|---|---|
| 0 | upgraded and verified; or no state; or already at the target |
| 1 | refused before the push started; the state object is as it was |
| 3 | the push was started and the result is not confirmed (Terraform failed, a signal, the read failed, or it shows something else). The text names the backup and says to check `meroku terraform version <env>` |

A killed upgrade (SIGKILL, power loss) leaves its lock, and no meroku command removes that
lock. They judge it by its `Info` only to say what they found:

- On the same host, `ps -o comm= -p <pid>` reports the recorded executable name (first 15
  bytes): the upgrade still runs. The deploy and the destroy screen say `meroku PID <n>` and
  offer no key to stop it or release the lock.
- The lookup ran and found no such process: the upgrade has ended. The lock still stays,
  because the `terraform state push -lock=false` it started can outlive it and still write the
  state. The text says so and names the `force-unlock` command, for a person to run when no
  terraform of the upgrade is left.
- Anything else (another host, no `ps`, a `ps` that fails or writes to stderr, a pid that
  exists under another name, an `Info` that does not parse): the text says that meroku could
  not check, and names who holds the lock and the `force-unlock` command.

This holds for every lock that meroku itself wrote. A lock written by a `terraform` process is
stale when it was taken on this host and the process search ran and found no terraform; a
`pgrep` or `lsof` that is missing or fails means "cannot check", not "gone".

Every in-product lock removal (the deploy's stale-lock cleanup, the destroy screen's `[u]`,
the upgrade's own release) is an S3 delete conditional on the ETag of the object that was
inspected. None runs `terraform force-unlock`.

## What the user sees

A resolution prints once per operation:

```
🔧 Terraform 1.14.3 for dev: the version in its state (s3://example-terraform-state/dev.tfstate)
   using /Users/me/Library/Caches/meroku/terraform/1.14.3/darwin_arm64/terraform (meroku's cache)
```

The reason is one of `the version in its state (<s3 url>)`, `this meroku's pinned version;
<env> has no state yet`, `this meroku's pinned version; the state object at <s3 url> is
empty`. The second line is `using <path> (meroku's cache)`, `using <path> (found on PATH,
same version)`, or for a download:

```
⬇️  Downloading Terraform 1.14.3 (darwin_arm64) from https://releases.hashicorp.com/terraform/1.14.3/terraform_1.14.3_darwin_arm64.zip
   12.3 / 34.1 MB
✅ Verified: HashiCorp signature on SHA256SUMS, SHA-256 of the zip (34.1 MB)
   installed to /Users/me/Library/Caches/meroku/terraform/1.14.3/darwin_arm64/terraform
```

The `12.3 / 34.1 MB` line is rewritten in place every 250 ms on a terminal. Without a
terminal, with `CI` set, and for a resolution printed to stderr there is no progress line.

Each error has one fixed text, produced in `app/terraform_messages.go`
(`describeTerraformError`): state unreadable (access, config, invalid, workspace), below
the floor, backend mismatch, no release, no build for the platform, download failed (with
the version, the reason, the URL and how to supply the binary by hand), checksum, signature,
key expired, key file invalid, archive, version mismatch, unsupported platform, cache not
safe, not an environment directory, no YAML, version changed, state version not a plain
release, PATH binary changed its answer, downgrade refused, and the upgrade's own refusals.
Errors carry versions, public URLs, S3 URLs, profile names and paths; never credentials.

Printed import hints in the plan viewer (when meroku could not find a resource's ID itself)
name the resolved binary with the environment's directory, profile and region, and say
which version it is:

```
You'll need to find the security group ID manually and run (this is Terraform 1.14.3, the version dev's state needs):
  cd /path/to/project/env/dev && AWS_PROFILE=example-dev AWS_REGION=eu-west-1 /Users/me/Library/Caches/meroku/terraform/1.14.3/darwin_arm64/terraform import <address> <sg-xxxxx>
```

Other printed hints still name a bare `terraform -chdir=env/<env> ...` for `init`, `plan`
or `force-unlock`; none of those writes the state object.

The Claude Code briefing tells Claude to run `meroku terraform version <env> --json` and use
its `binary` path for read-only commands, and `meroku terraform install <env>` first when
`installed` is false.

## Windows

Everything compiles on Windows, but meroku downloads Terraform only on darwin and linux, on
amd64 and arm64. On Windows (and any other platform) the cache is not used: a `terraform`
on PATH is used when its version is exactly the needed one, and otherwise meroku stops and
says to install that exact version. meroku releases up to v6.16.1 used any `terraform` on
PATH on Windows. `ps` does not exist there, so no lock is ever judged stale on Windows; none is
removed.

## Outside this mechanism

- `Taskfile.yml` `infra-*` tasks and the README's `make infra-*` lines call a bare
  `terraform` and do not go through meroku. Use `meroku terraform version <env> --json` to
  find the right binary for them.
- The GitHub workflows and `modules/workloads/ci_lambda` pin their own Terraform.
- Homebrew lists `terraform` as an optional dependency, and the Linux packages only
  suggest it; meroku does not need it.

## Bumping the pinned version

1. Change `pinnedTerraformVersion` in `app/terraform_version.go`.
2. Change `PINNED_TERRAFORM_VERSION` in `.github/workflows/ci.yml` to the same version
   (a test compares them, and the `terraform-pinned` job runs the module suites on it).
3. The release workflow runs `go test -tags terraform_network -run '^TestPinnedTerraformRelease$' -v .` in `app/`, and fails unless the test reports PASS,
   before it builds: the version must be published, signed by the built-in key, and have a
   build for every platform meroku downloads on.
4. Note in `CHANGELOG.md` that new environments now start on the new version. Existing
   states keep their version until someone runs `meroku terraform upgrade`.

## Refreshing the built-in key

1. Fetch HashiCorp's public key from `https://www.hashicorp.com/.well-known/pgp-key.txt`
   and check it with `gpg --show-keys`: the primary fingerprint, the signing subkey, and the
   expiry.
2. Replace `app/tfinstall/hashicorp.asc` with it (every armored block in the file is read).
3. Update the fingerprint and expiry pins in the tests; a test fails when the key expires
   within 180 days.

## Licence

Terraform is under the Business Source License 1.1 from version 1.6. meroku downloads it at
run time from HashiCorp's release server and does not redistribute it. The question is to
be looked at again if meroku is ever offered on a paid basis.

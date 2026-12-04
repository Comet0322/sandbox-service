# Changelog

All notable changes to this service. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html): before 1.0.0 a
minor version may change the API, the configuration or the deployment, and
says so here.

Every version lists what it is built from, what deploying it takes, and
which client SDKs it was checked with:

- **Pins**: `OPENSANDBOX_COMMIT` in `Dockerfile.execd` (the execd it runs)
  and the Go toolchain (`go.mod` and `Dockerfile`).
- **Migration**: whether the service's database migrations change. The
  service applies them itself at start; a version with a migration cannot
  be rolled back by redeploying the older image alone.
- **Rollout**: how to roll this version out, from each earlier one:
  a rolling update, or `Recreate` (ADR 0004).
- **Compatibility**: the OpenSandbox spec its responses are checked against
  and the SDK versions `test/sdk` ran against it.

Images are tagged with the version: `sandbox-service:vX.Y.Z` and
`sandbox-execd:vX.Y.Z` (docs/DEPLOYMENT.md).

## [Unreleased]

## [v0.3.0] - 2026-12-04

Control rolls out with a rolling update by default. Upgrading from v0.1.0
still needs `Recreate` for that one rollout; a rolling update from v0.1.0
by mistake is caught by the upgrade guard.

### Changed

- `deploy/service/control.yaml`: `RollingUpdate`, `maxSurge: 1`,
  `maxUnavailable: 0` (was `Recreate`): one new replica at a time, never
  fewer ready than replicas (ADR 0005, "Rolling by default").
- Every database connection sets `application_name` `sandbox-service`,
  whatever the database URL says.
- `deploy/dev/up.sh` rolls control by default; `CONTROL_RECREATE=1`
  deploys it with `Recreate` (`deploy/dev-recreate`). `CONTROL_ROLLING` is
  gone.

### Added

- The upgrade guard: on a database that came from v0.1.0 (migration 0004
  marks one in which no runtime set was ever stored), warm pools are left
  alone while any other client is connected as the service's database
  user with another `application_name`, that is while a v0.1.0 replica may
  run; logged (`warm pools held`, every 30 s, with the clients), in the
  inventory (`upgradeGuard`) and in `sandbox_upgrade_guard_held`. Cleared
  for good when they are gone (`warm pools resumed`).

### Pins

- `OPENSANDBOX_COMMIT`: `2a87a12db283083b8a07a405c6f8ce3315f504de`
  (unchanged).
- Go: `go 1.26.10`, toolchain `go1.27.4` (unchanged).

### Deploying

- Migration: **0004** (`upgrade_guard`), applied at start. v0.1.0 and
  v0.2.0 still open the database (they ignore the table).
- Config: no change from v0.2.0 (`runtimes_version` is required since
  v0.2.0).

### Rollout

- **From v0.2.0**: upgrade directly with the default rolling update.
- **From v0.1.0**: with `Recreate` for that rollout, either by deploying
  v0.2.0 first (its manifests use `Recreate`) and then v0.3.0, or by
  deploying v0.3.0 with a `Recreate` override in the overlay
  (docs/DEPLOYMENT.md "Upgrading from v0.1.0") and removing the override
  afterwards. Add `runtimes_version: 1` to `config.yaml` first. Every warm
  pod is replaced once, `max_unavailable` at a time.
- A rolling update from v0.1.0 by mistake does not storm: the guard holds
  the warm pools until the v0.1.0 replicas (control and gateway) are gone,
  then the pools move once.
- Rolling back to v0.2.0: directly. To v0.1.0: with `Recreate`.

### Compatibility

- API unchanged: OpenSandbox lifecycle spec 0.1.0, Python SDK
  `opensandbox==1.3.0`, Go SDK v1.3.0 (`test/sdk`), OMA `b51ca89`.

## [v0.2.0] - 2026-12-04

Warm pools no longer storm when control replicas of two configurations run
together (ADR 0005: A+D+F). **Deploy this version with `Recreate`** (the
default in `deploy/service`): the version it replaces does not have the
fix. Once every control replica runs v0.2.0, control may use a rolling
update for later rollouts and config changes (docs/DEPLOYMENT.md "4.
Deploy").

### Added

- Runtime settings live in Postgres, as the one source every replica runs
  on (`runtime_sets`). `config.yaml` gets `runtimes_version` (required):
  control stores its runtimes and execd at start when the number is higher
  than the stored one; all replicas, old ones during a rollout too, run the
  newest stored set within 5 seconds. The same number with other content
  stops the replica. A rollback is the old content at a new number.
- A runtime set carries a format number: unknown fields within a format
  are ignored; a newer format leaves a replica on the set it runs and out
  of the warm pools, reported in its log, `GET :9090/v1/admin/runtimes`
  (also in the inventory's `runtimes`) and `sandbox_runtime_set_behind`.
  `sandbox_runtime_set_version` is the version a replica runs.
- `max_unavailable` (runtime): warm pods replaced at once when the pod
  changes; default 25% of `warm`, at least 1.
- `max_creates_per_minute` (runtime): warm pods created per minute across
  replicas, default `max(warm, 5)`; when it holds pods back the log says
  `warm pods held back` and `sandbox_warm_creates_throttled_total` counts.
- `CONTROL_ROLLING=1 deploy/dev/up.sh` deploys the kind environment with
  control on a rolling update.
- Tests with Postgres (`SANDBOX_TEST_POSTGRES`; CI runs a postgres:16
  service container): rollouts with old and new replicas together, a
  template change, a rollback, the per-minute bound, a newer format, and
  the version rules.

### Changed

- The pod hash covers only what goes into the pod (template, execd, start,
  workload container, credential, snapshot volume and size). A change to
  `warm`, `max`, ports, lifetimes or what a snapshot keeps keeps the warm
  pods. **The first start of v0.2.0 replaces every warm pod once**, in
  batches of `max_unavailable`.
- A template change replaces warm pods in batches, oldest first, not all at
  once.
- Warm pods of a runtime that the stored set no longer has are deleted
  (they were left behind).
- A gateway replica waits up to 2 minutes at start for a stored runtime set.

### Fixed

- Warm pool storm during a rolling update with changed runtime settings:
  105 to 231 pods created in 60 s for `max: 10` (ADR 0004,
  docs/evidence/warm-pool-storm-repro.md). Causes removed: the hash covered
  every setting; warm top-up did not count pods being deleted; a pod
  deleted by another replica counted as a start failure and tripped the
  namespace's breaker; two sets of settings acted at once.

### Pins

- `OPENSANDBOX_COMMIT`: `2a87a12db283083b8a07a405c6f8ce3315f504de`
  (unchanged).
- Go: `go 1.26.10`, toolchain `go1.27.4` (unchanged).

### Deploying

- Migration: **0003** (`runtime_sets`, `warm_creations`), applied at start.
  v0.1.0 still opens a database migrated to 0003 (it ignores the new
  tables), so rolling the image back works; use `Recreate` for that too.
- Config: add `runtimes_version: 1` to `config.yaml` (required).
- Rollout: **Recreate for this upgrade**; afterwards a rolling update may
  be used.

### Compatibility

- API unchanged from v0.1.0: OpenSandbox lifecycle spec 0.1.0, Python SDK
  `opensandbox==1.3.0`, Go SDK v1.3.0 (`test/sdk`), OMA `b51ca89`
  (`test/oma`).

## [v0.1.0] - 2026-12-04

The first versioned release: the sandbox service v1 as it runs today, with
its decisions recorded and execd on the latest security fork.

### Added

- The lifecycle API (OpenSandbox's spec 0.1.0, what v1 implements): create,
  get, list, delete, pause, resume, renew, endpoints, snapshots; warm pools,
  several namespaces with soft caps and health, idle pause and wake on
  access, a gateway with route tokens, and `GET /v1/resolve` for gateways
  that identify sandboxes by pod address.
- Runtimes in YAML, with `execd: sidecar | workload`, `start: on_bind`, a
  per-pod credential, snapshot paths, and `model_egress`.
- Egress per runtime: `render.sh` `RUNTIME_EGRESS` and `INSTANCE`; the
  service refuses a namespace holding runtimes with and without
  `model_egress` (ADR 0003).
- Contract checks: `internal/api/schema_test.go` validates every response
  against OpenSandbox's lifecycle spec (`api/opensandbox`, extracted from
  upstream `4ecb90c0a`); `test/sdk` runs OpenSandbox's Python and Go SDKs
  through every lifecycle call, against rendered responses in CI
  (`test/sdk/fake.sh`) and against kind (`test/sdk/run.sh`).
- `CHANGELOG.md`, `docs/RELEASE.md` (release checklist), ADRs 0002 to 0005,
  `docs/evidence/warm-pool-storm-repro.md`,
  and the project's verification skill (`.claude/skills/verify-sandbox-service`).

### Changed

- execd is built from the security fork `security/main-4ecb90c-r3`
  (`2a87a12db283083b8a07a405c6f8ce3315f504de`), which also clears the
  company scanner's hard-coded-credential findings; it was r1
  (`475b999d7e30f1ea2b7bb3937140fcb6eb06c455`). `OPENSANDBOX_REPO` stays a
  build arg for the company's internal mirror (ADR 0002).
- The control Deployment uses `strategy: Recreate`: two versions of control
  at once storm the warm pools (ADR 0004). A rollout stops control for 10
  to 40 seconds.
- Image tags are `vX.Y.Z` (`deploy/service` now names
  `sandbox-service:v0.1.0`).

### Fixed

- **Responses broke OpenSandbox's Python SDK.** `extensions.generation` of
  a sandbox and `extensions.sizeBytes` of a snapshot were JSON numbers; the
  spec makes `extensions` a map of strings. With the Python SDK
  (`opensandbox` 1.3.0) a create failed validation after the sandbox had
  been created, so the client never learnt its id and the sandbox was left
  until it expired. Clients using Python SDK 1.3.0 are affected by every
  earlier build; the Go SDK 1.3.0 fails the same way. Both are now decimal
  strings, and the response types are `map[string]string`, so a number
  cannot come back. Clients that read either field as a number must parse
  the string (sandbox-manager and OMA read neither).
- Creating a snapshot of a runtime that keeps none answers 409 `CONFLICT`
  (was 501, which the spec does not list).
- `deploy/dev/down.sh` also deletes `sandbox-dev-llm`, the model gateway's
  stand-in that `up.sh` deploys.

### Known issues

- Warm pool storm when two control versions with different runtime settings
  run together (ADR 0004); avoided by `Recreate`, fixed by ADR 0005 in a
  later version.

### Pins

- `OPENSANDBOX_COMMIT`: `2a87a12db283083b8a07a405c6f8ce3315f504de`
  (`Comet0322/OpenSandbox` `security/main-4ecb90c-r3`, upstream `4ecb90c0a`).
- Go: `go 1.26.10`, toolchain `go1.27.4`; images built with `golang:1.27.4`.

### Deploying

- Migration: none to run by hand; the schema is migrations 0001 and 0002,
  applied at start.
- Rollout: **Recreate** for control (now the default in `deploy/service`).

### Compatibility

- OpenSandbox lifecycle spec 0.1.0 (upstream `4ecb90c0a`), with the
  deviations in docs/DEPLOYMENT.md "API compatibility".
- OpenSandbox Python SDK `opensandbox==1.3.0` and Go SDK
  `github.com/alibaba/OpenSandbox/sdks/sandbox/go v1.3.0`: every lifecycle
  call (`test/sdk`).
- OMA's OpenSandbox adapter at OMA `b51ca89` (`test/oma`).

[Unreleased]: https://github.com/Comet0322/sandbox-service/compare/v0.3.0...HEAD
[v0.3.0]: https://github.com/Comet0322/sandbox-service/compare/v0.2.0...v0.3.0
[v0.2.0]: https://github.com/Comet0322/sandbox-service/compare/v0.1.0...v0.2.0
[v0.1.0]: https://github.com/Comet0322/sandbox-service/releases/tag/v0.1.0

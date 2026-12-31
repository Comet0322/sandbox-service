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

## [v0.9.0] - 2026-12-31

### Pod placement

- Keep terminating Pods in namespace and runtime counts. Coordinate
  creates across control replicas and retry quota refusals on confirmed
  release or a bounded probe. See [measurements](docs/evidence/quota-recovery.md).
- Keep slots for uncertain Create outcomes. Verify the attempt and
  Pod UID before retiring them. The 120-second hold on unseen Pods
  cannot bound arbitrarily late commits. Keep Kubernetes quotas.
- Retire lost warm claims. After a durable fenced pause, stop waiting
  for the full grace period when a verified frozen workload entrypoint
  already has TERM pending. Continue to wait for actual Pod removal.
- Migrations 0008 and 0009 add a table and nullable Pod columns.
  From all earlier releases use `Recreate` for control or an
  equivalent non-overlapping cutover to preserve admission guarantees.
  Leave both migrations on rollback.
  See [deployment](docs/DEPLOYMENT.md#pod-admission-upgrade).
  No API, client or RBAC changes.
- Go 1.27.5 and execd `720eb5f959644e3358737d42894a72d1737850c0`
  unchanged. OpenSandbox lifecycle spec 0.1.0, Python and Go SDKs 1.3.0.

## [v0.8.0] - 2026-12-29

### Fenced lifecycle

- Opt clients into scoped term barriers, conditional pause and resume,
  revision invalidation and durable create replay. Sandbox responses add
  `extensions.revision`. Gateway wake is disabled for opted-in clients.
- Wait for assigned Pod disappearance before returning fenced capacity.
  Recheck idle and expiry decisions and preserve concurrent renewals.
  See [verification](docs/evidence/v0.8.0-lifecycle.md).
- Migration 0007 is additive. No RBAC changes. Roll all three images from
  v0.5.1 or later with a higher runtime version. Use `Recreate` for control
  from v0.5.0 or earlier. Follow [activation and rollback](docs/DEPLOYMENT.md#upgrading-to-v080)
  before enabling fenced clients. Keep migration 0007 on rollback.
- Go 1.27.5 and execd `720eb5f959644e3358737d42894a72d1737850c0`
  unchanged. OpenSandbox lifecycle spec 0.1.0, Python and Go SDKs 1.3.0.

## [v0.7.0] - 2026-12-22

### Snapshot failures

- Count failed attempts in `sandbox_snapshot_failures_total{kind,reason}`
  on the control replicas. Oversized snapshots report `SNAPSHOT_TOO_LARGE`
  even when execd appends a command error. A failed pause leaves the
  sandbox running.
- Automatic cleanup keeps failed pause and client snapshot records for
  168 hours from the failure, even after sandbox termination. This applies
  to records still present at upgrade. Explicit deletion of a failed client
  snapshot still takes effect immediately. Ready snapshot expiry is unchanged.
  See the [kind verification](docs/evidence/v0.7.0-snapshots.md).

### Deployment and compatibility

- Go 1.27.5 and execd `720eb5f959644e3358737d42894a72d1737850c0`
  are unchanged. No migration, RBAC or API change.
- Roll from v0.6.0 or v0.5.1 with all three images at v0.7.0 and a higher
  `runtimes_version`. From v0.5.0 or earlier use `Recreate` for control
  and follow the [upgrade requirements](docs/DEPLOYMENT.md#upgrading-to-v060).
  Older controllers can still remove failures early during rollout or rollback.
- OpenSandbox lifecycle spec 0.1.0, Python SDK `opensandbox==1.3.0` and
  Go SDK `github.com/alibaba/OpenSandbox/sdks/sandbox/go v1.3.0`.

## [v0.6.0] - 2026-12-22

### Added

- `GET /v1/live-pods` lists the authenticated client's live Pod UIDs by
  sandbox ID and generation. No migration, RBAC or configuration change.
  A rolling update from v0.5.1 is supported.

### Security

- Build the service, egress proxy and execd with Go 1.27.5. CI and the
  Go SDK contract tests use the same toolchain. Both modules still require
  Go 1.26.10.
- Update the service module to golang.org/x/net v0.64.0 and its required
  golang.org/x/crypto v0.60.0.
- Pin execd to security/main-4ecb90c-r4 at
  `720eb5f959644e3358737d42894a72d1737850c0` (ADR 0002). Its separate
  module now uses x/net v0.64.0, x/crypto v0.60.0, x/sys v0.50.0 and
  x/text v0.44.0. No migration or API change is required.
- Use distroless static Debian 13 nonroot for the service and proxy to pick
  up certificate and time zone updates. Apply Alpine 3.22 package upgrades
  when building execd to include BusyBox, OpenSSL and zlib fixes.

### Deployment and compatibility

- No migration. From v0.5.1 use the default rolling update. Set all three
  images to v0.6.0 and increment `runtimes_version` for the new execd image.
  From v0.5.0 or earlier, use `Recreate` for control and follow the
  [upgrade steps](docs/DEPLOYMENT.md#upgrading-to-v060).
- OpenSandbox lifecycle spec 0.1.0, Python SDK `opensandbox==1.3.0` and
  Go SDK `github.com/alibaba/OpenSandbox/sdks/sandbox/go v1.3.0`.
  The inventory is a service extension. Existing clients need no changes.
  Upgrade the service before relying on inventory reads.

## [v0.5.1] - 2026-12-10

A sandbox pod never connects to the object store, and no presigned URL
reaches one: the service moves every snapshot byte itself, through execd.
Strict sandboxes get no DNS either. Roll out with `Recreate`.

### Changed

- **Snapshot:** the pod still archives into execd's `/tmp` (size limit,
  sha256, a pause's strict tar), then the service downloads the archive
  through execd's `/files/download` and streams it to the object store,
  checking its size and sha256 on the way (a mismatched object is
  deleted), and deletes the staged file. Nothing is held whole in memory.
- **Restore:** the `restore` init container fetches nothing. It runs execd
  on the service execd's port, with the bootstrap verifier only, and waits.
  The service binds it, streams the object into it (`/files/upload`),
  checks the sha256 against the snapshot's, unpacks it and writes a status
  file that ends the container; a failed restore fails the pod, which the
  resume replaces as before (up to 3 attempts, then the sandbox goes back
  to `Paused`). execd's `/tmp` emptyDir limit is now `2 × max_size +
  512Mi` (an upload is briefly held twice).
- **Breaking (deployment):** `deploy/namespace/render.sh` no longer gives
  sandbox pods a rule to the object store and refuses `OBJECT_STORE_*`.
  It takes `DNS_EGRESS=none` to leave DNS out (with `EGRESS_PROXY=none`
  too, `egress: []`). The `network_policy` check no longer allows the
  object store; a namespace without DNS passes it.
- `deploy/strict`: no DNS (`DNS_EGRESS=none`; the template sets
  `dnsPolicy: None` with `127.0.0.1` as its only nameserver) and no object
  store: a strict sandbox reaches only its gateway, by `hostAliases`. The
  README's DNS and object store limits are gone.
- `object_store.presign_endpoint`, `object_store.presign_ttl` and
  `network_policy.object_store_*` are ignored; still accepted, so an older
  config loads.
- The execd image no longer has curl.
- Known: a sandbox still reaches the Kubernetes API and kubelet on its own
  node (NetworkPolicy always allows pod-to-own-node traffic); see the strict
  README.

### Pins

- `OPENSANDBOX_COMMIT`: `2a87a12db283083b8a07a405c6f8ce3315f504de`
  (unchanged).
- Go: `go 1.26.10` (unchanged).

### Deploying

- No migration.
- Deploy control and the new execd image together, then render each
  sandbox namespace again (without `OBJECT_STORE_*`): the old rule to the
  object store goes. A resume started by an old replica, after the old
  rule is gone, cannot fetch its snapshot.

### Rollout

- **From v0.5.0 and earlier: `Recreate`.** An old replica restores through
  a presigned URL, a new one through the restore container's execd: a
  resume that moves between them waits for a restore that never comes
  until the pod's start timeout.

## [v0.5.0] - 2026-12-10

A pause stops the sandbox's processes before its snapshot, so the snapshot
is a consistent cut; a failed snapshot continues them and keeps the pod, as
OpenSandbox's KeepFS. execd now defaults to `workload` (**breaking**), and
`deploy/strict` is the setup to use inside the company. Roll out with
`Recreate`.

### Added

- `deploy/strict`: the setup to use inside the company. No egress proxy and
  no internet; a sandbox reaches one named gateway, cluster DNS and the
  object store, and takes traffic only from the service's pods on execd's
  port. render.sh takes `EGRESS_PROXY=none` and `INGRESS_PORTS`;
  `network_policy` no longer needs `egress_proxy` (without it, a policy
  that lets pods reach the proxy makes the runtime unhealthy). Defaults
  render as before. No migration.

### Changed

- **Breaking:** a runtime's `execd` defaults to `workload`, as
  OpenSandbox's Kubernetes provider: execd runs as the workload
  container's init and clients' commands run in the workload's image. A
  runtime without an `execd` value now gets workload mode, and its
  template must give the workload container's `command`, or the runtime
  set is refused at load. Set `execd: sidecar` to keep the old behaviour
  (`deploy/examples` does for its Multica runtimes, `deploy/dev` for
  `generic` and `generic-cold`).
  - **Pod hash:** it covers the mode as written, so a runtime that had no
    `execd` value gets a new hash: its warm pods are replaced (with
    workload-mode pods, or, once `execd: sidecar` is added, with pods
    like the old ones). Bound pods stay until their sandbox ends or
    pauses; a resume renders the runtime's current mode. Runtimes that
    already set `execd` keep their hash.
  - The service reaches a pod's execd on the ports the pod was rendered
    with, so a bound pod rendered in sidecar mode keeps working (and
    pausing) after its runtime changes mode.

- A pause stops (`SIGSTOP`) the sandbox's processes, every execd but
  excepted, before its snapshot, through the execd clients use, so
  nothing writes while tar runs; a file that changes anyway fails the
  pause. A snapshot that fails after the stop continues (`SIGCONT`) what
  that attempt stopped, keeps the pod and returns the sandbox to
  `Running` with `PAUSE_FAILED`, as OpenSandbox's KeepFS failure handling
  (OSEP-0015). Only when the continue fails, or a retry after a replica
  crashed past the stop (its pause snapshot row marks it, timed by
  Postgres) cannot know what was stopped, does the pause delete the pod
  and leave the sandbox `Failed` (`PAUSE_FAILED`). Activity no longer
  cancels a pause once it has stopped the processes. In
  sidecar mode the template's own container is out of execd's reach and
  is not stopped. While a sandbox is `Pausing`, the gateway no longer
  forwards: it holds the request as for a paused sandbox (an auto-pause
  still gives way, before the stop, and the request is then served).
  Client snapshots are unchanged. No migration.

### Pins

- `OPENSANDBOX_COMMIT`: `2a87a12db283083b8a07a405c6f8ce3315f504de`
  (unchanged).
- Go: `go 1.26.10` (unchanged).

### Deploying

- No migration.
- Before the rollout, set `execd` on every runtime (`execd: sidecar` keeps
  the old behaviour; `workload` needs the template's `command`) and raise
  `runtimes_version`.

### Rollout

- **From v0.4.0 and earlier: `Recreate`** (no old and new control
  replicas at once). An old replica does not know the pause marker and
  could return a stopped sandbox to `Running`, and while the stored runtime
  set has a runtime without `execd` the two versions read it as different
  modes and hashes and replace each other's warm pods (ADR 0004).

### Compatibility

- OpenSandbox lifecycle spec 0.1.0; Python SDK `opensandbox==1.3.0` and Go
  SDK v1.3.0 (`test/sdk`), OMA `9b9801d2` (`test/oma`).

## [v0.4.0] - 2026-12-09

A sandbox reaches the internet only through a new egress proxy, and only
the domains its create's `networkPolicy` names. A client with
`image_override` may run its own image and entrypoint. Upgrading from
v0.3.0 needs the namespaces re-rendered and the config extended **before**
the rollout (docs/DEPLOYMENT.md "Upgrading from v0.3.0").

### Added

- A create may carry OpenSandbox's `networkPolicy` with domain rules
  (`defaultAction` `deny` or omitted; exact names and `*.` wildcards).
  A runtime accepts it only with `egress: {max_domains, allow_wildcard}`;
  `GET /sandboxes/{id}` returns it. `allow`, IPs, CIDRs, `ports` and more
  domains than `max_domains` are refused (400).
- The egress proxy (`cmd/egress-proxy`, `Dockerfile.egress-proxy`,
  `deploy/service/egress-proxy.yaml`): an HTTP and CONNECT forward proxy
  that resolves a pod's token with the service, allows the sandbox's
  domains on ports 80 and 443, refuses private and cluster addresses, and
  logs sandbox, host and decision, never the token.
- `POST /v1/resolve` with `{"proxyToken", "sourceIp"}` for a resolver
  client: the sandbox and its domains, or 404 for an unknown, forged,
  warm, paused or other-address token.
- `config.yaml`: `egress_proxy` (`url`, `no_proxy`); per runtime `egress`,
  `no_proxy` and `infra_egress`; `network_policy` (render.sh's inputs) for
  the egress check; `registries`; per client `image_override`.
- The egress check: control watches the NetworkPolicies of its
  namespaces. A policy that gives a runtime's pods more than DNS, the
  object store, the proxy and the runtime's `infra_egress` makes the
  runtime unhealthy: creates and resumes get 503 `RUNTIME_UNHEALTHY`;
  `GET :9090/v1/admin/health` and the inventory's `runtimeHealth` name
  the policy.
- Image and entrypoint override for clients with `image_override`: an
  image from an allowed registry runs as a fresh workload container with
  only the service's layer (execd, the snapshot volume, credential and
  proxy env), never from the warm pool; a resume runs the recorded image
  and checks the allowlist again.

### Changed

- Every sandbox pod's workload gets `HTTP_PROXY`, `HTTPS_PROXY` (and lower
  case) with its own token, and `NO_PROXY`, whenever `egress_proxy` is set.
  They replace the template's values of the same names.
- `render.sh`: every sandbox pod may reach the egress proxy (`PROXY_PORT`,
  default 3128) besides DNS and the object store. Each `RUNTIME_EGRESS`
  file is that runtime's infra only; the dev and example files no longer
  open the internet.
- The Role in each sandbox namespace gains `get`, `list`, `watch` on
  `networking.k8s.io` NetworkPolicies (read only).
- The runtime set is stored in format 2.
- `object_store_port` and the egress proxy URL's port are refused outside
  1 to 65535.

### Breaking

- `render.sh` refuses `EXTRA_EGRESS_FILE`: give each runtime its infra in
  `RUNTIME_EGRESS` and `infra_egress`.
- A create whose `entrypoint` is not the runtime's gets 400 (it was
  ignored). Absent, `[]` and the SDKs' default `["tail","-f","/dev/null"]`
  still mean the runtime's own. Another `image.uri` without
  `image_override` gets 403.
- A create whose `resourceLimits` or `resourceRequests` ask for more than
  the runtime workload container's gets 400 naming what the runtime
  provides (they were ignored); asking for no more is accepted. Absent, `{}`
  and the SDKs' default limits `{"cpu":"1","memory":"2Gi"}` still mean
  the runtime's own; an unknown key gets 400.
- With `egress_proxy` set, every pod has proxy env: a workload host that
  is not in `no_proxy` goes to the proxy and is refused unless the sandbox
  names it. List each runtime's infra hosts (the manager, the OMA control
  plane, the git gateway, the model gateway) in its `no_proxy`.
- If an earlier build of the egress proxy ran (before this release),
  delete `deployment/egress-proxy` once before applying: its selector
  changed.

### Pins

- `OPENSANDBOX_COMMIT`: `2a87a12db283083b8a07a405c6f8ce3315f504de`
  (unchanged).
- Go: `go 1.26.10`, toolchain `go1.27.4` (unchanged); the egress proxy is
  built with `golang:1.27.4` on `distroless/static-debian12:nonroot`.

### Deploying

- Migrations: **0005** (`sandboxes.egress_domains`, default `[]`) and
  **0006** (`sandboxes.image`, null), applied at start; existing rows get
  no domains and the runtime's image.
- No rollback by redeploying the older image alone: v0.3.0 cannot read the
  format 2 runtime set (it stays out of the warm pools), and sandboxes with
  a `networkPolicy` or an image of their own would resume without them.
  Restore the database from before the upgrade, or fix forward.
- A third image, `egress-proxy:vX.Y.Z`, and the Secret
  `egress-proxy-secrets` (`resolver-key`, the key of a resolver client).

### Rollout

- **From v0.3.0**: re-render the sandbox namespaces, extend `config.yaml`
  and raise `runtimes_version`, then the default rolling update. The v0.3.0
  replicas report `behind` and leave the warm pools from the moment the
  first v0.4.0 replica stores the set; every warm pod is replaced once,
  `max_unavailable` at a time. Running sandboxes keep their pods (without
  proxy env) until their next pause and resume. A create or resume served
  by a v0.3.0 replica during the rollout gets a pod without proxy env,
  which fails closed until its next resume; `Recreate` avoids that window
  (docs/evidence/kind-upgrade-v0.3.0-to-v0.4.0.md).
- **From v0.2.0**: the same, after v0.3.0's rules (a rolling update).
- **From v0.1.0**: with `Recreate`, as for v0.3.0, plus the steps above.
- Keep `image_override` off until the egress NetworkPolicies are in place.

### Compatibility

- OpenSandbox lifecycle spec 0.1.0 (now with `networkPolicy` domain rules
  and `image`/`entrypoint` as described in docs/DEPLOYMENT.md "API
  compatibility"); Python SDK `opensandbox==1.3.0` and Go SDK v1.3.0
  (`test/sdk`), OMA `9b9801d2` (`test/oma`).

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

[Unreleased]: https://github.com/Comet0322/sandbox-service/compare/v0.9.0...HEAD
[v0.9.0]: https://github.com/Comet0322/sandbox-service/compare/v0.8.0...v0.9.0
[v0.8.0]: https://github.com/Comet0322/sandbox-service/compare/v0.7.0...v0.8.0
[v0.7.0]: https://github.com/Comet0322/sandbox-service/compare/v0.6.0...v0.7.0
[v0.6.0]: https://github.com/Comet0322/sandbox-service/compare/v0.5.1...v0.6.0
[v0.5.1]: https://github.com/Comet0322/sandbox-service/compare/v0.5.0...v0.5.1
[v0.5.0]: https://github.com/Comet0322/sandbox-service/compare/v0.4.0...v0.5.0
[v0.4.0]: https://github.com/Comet0322/sandbox-service/compare/v0.3.0...v0.4.0
[v0.3.0]: https://github.com/Comet0322/sandbox-service/compare/v0.2.0...v0.3.0
[v0.2.0]: https://github.com/Comet0322/sandbox-service/compare/v0.1.0...v0.2.0
[v0.1.0]: https://github.com/Comet0322/sandbox-service/releases/tag/v0.1.0

# Warm pools: a pod hash of the pod only, a bound that counts every pod, and runtime settings in Postgres

Status: Accepted (2026-12-04); implemented in v0.2.0 (commits under
"Implementation" below).

The warm pool storms when two versions of control run together
(ADR 0004 has the mechanism, the code and the reproduction). ADR 0004 stops
it by never running two versions at once, at the cost of the control API
during every rollout. This ADR removes the causes.

Upstream OpenSandbox does not have the problem: a pool's settings are data
in a `Pool` custom resource, apart from the controller's Deployment, so a
controller rollout never brings a second set of settings. Its
`pool_controller.go` hashes only the pool's `Spec.Template`
(`calculateRevision`) and replaces pods of an old revision in batches
bounded by the pool's `maxUnavailable`. We have no CRDs (ADR 0001); our
runtime settings arrive with each replica's ConfigMap.

## Considered options

- **A. The pod hash covers only what goes into the pod**: the template,
  execd (image, pull policy, port, mode, start), ports, credential,
  snapshot. A change to `warm`, `max`, expiry and the like keeps the warm
  pods.
- **B. Each live configuration keeps its own warm pool**: replicas
  heartbeat the hashes they make into a table, and a pod is replaced only
  when no live replica makes its hash. Prototyped (local branch
  `warm-storm-fix`, b3ecddf). It lets old and new settings coexist; during
  a rollout both pools are kept, up to twice the pods, and the old settings
  still act. It hides the cause instead of removing it.
- **D. `max` counts pods being deleted**, and reconcile re-reads a pod's
  row before counting a terminating pod as a start failure. Optionally a
  per-minute bound on warm pods created.
- **F. Runtime settings live in Postgres, as the one source**: each set of
  settings carries an explicit version; a control replica writes its YAML's
  settings at start when their version is newer than the stored one, and
  every replica runs on the newest stored settings, never on its own file.
  One replica at a time reconciles the warm pools (the existing advisory
  lock, or a lease). A template change replaces warm pods in batches of
  `maxUnavailable`, like upstream, not all at once.
- **Keep Recreate for good** (ADR 0004). Simple, but every rollout costs
  the control API, and a rollback or an `apply` with a forgotten strategy
  brings the storm back.

## Decision

A + D + F; not B.

- **A.** The hash is computed over a declared set of pod-shaping settings.
  A reflection test over `config.Runtime` makes every field be classified
  as pod-shaping or not, so a new field cannot silently stay out of (or
  get into) the hash.
- **D.** The bound counts every pod row of the runtime, `deleting`
  included, until Kubernetes has the pod gone. Reconcile re-reads the row
  of a pod it sees terminating while its row says otherwise, and counts a
  failure only if the row still does not say `deleting`.
- **F.** Runtime settings are a versioned document in Postgres
  (`runtime_sets`), decided with the user on 2026-12-04:
  - **What is stored**: the runtimes, each with its template inline, and
    `execd` (image, pull policy, port): both shape pods. Namespaces,
    clients and their keys, the database, the object store and the gateway
    host stay in each replica's own `config.yaml`.
  - **Version**: `runtimes_version: N` in `config.yaml`, raised by one by
    the operator with every change to runtimes or execd. At start, control
    stores its file's set when N is higher than every stored version. If N
    is stored with other content (a digest of the YAML's `execd` and
    `runtimes` sections and the templates, as written, so it does not
    depend on the build), the replica refuses to start and says so.
  - **One source**: every replica, control and gateway, of any build, runs
    on the newest stored set it can read, never on its own file, and looks
    for a newer one every 5 seconds.
  - **Format**: a set carries a format number (`config.RuntimeSetFormat`,
    1). Within a format a reader ignores fields it does not know; the
    format is raised only when ignoring a new field would make a replica
    act wrongly. A replica that meets a newer format (or a set that does
    not check out against its own namespaces) keeps running the newest set
    it can read, takes no warm pool lock, and says why in its log, in
    `GET :9090/v1/admin/runtimes` (`behind`) and in the metric
    `sandbox_runtime_set_behind`.
  - **Checks**: a set is stored only if it passes the checks a file does at
    start and reads back; every reader checks it again.
  - **Rollback**: only through the YAML: the old content with the version
    raised by one. Versions never go down. No tool.
  - **Single reconciler**: the existing per-runtime advisory lock: once
    every replica runs the same set, one at a time is enough.
  - **Replacement**: a template change replaces warm pods oldest first
    while fewer than `max_unavailable` (default 25% of `warm`, at least 1)
    are starting or being deleted.
  - **Brake (D)**: at most `max_creates_per_minute` warm pods per runtime
    per minute across replicas (default `max(warm, 5)`); when it holds
    pods back the log says so and `sandbox_warm_creates_throttled_total`
    counts it.

Why F and not B: the storm comes from two sources of runtime settings
existing at once. B keeps both and arbitrates between them; F leaves only
one, as upstream's CRD does.

## Implementation (v0.2.0)

- 9190177: A, the pod hash and its classification tests; `max_unavailable`.
- 60abc1f: D, the bound counts deleting pods, re-read before counting a
  failure, batched replacement; the warm-storm tests in CI.
- 917baf0: F, runtime sets in Postgres (`internal/runtimes`), the format
  and version rules, `max_creates_per_minute`; their tests.
- 64c3cd1: the warm reconciler acts only with the newest stored set
  (found in kind: a replica that had not polled it yet acted on the old
  one for a round).
- Evidence: `docs/evidence/kind-warm-pool-single-source.md`.

## Consequences

- After the version that ships this is deployed (with Recreate, once,
  since the version before it does not have the fix), control may use a
  rolling update again.
- A runtime change takes effect when the first replica of the new version
  starts and stores it, not when the last old replica stops; old replicas
  act on it too.
- The ConfigMap's runtime section stops being what runs: Postgres is.
  `GET :9090/v1/admin/runtimes` and `sandbox_runtime_set_version` say which
  version a replica runs; the log says when it switches.
- A change to runtimes or execd without raising `runtimes_version` stops
  the new replicas from starting (the old ones keep running): the rollout
  fails safe and visibly.
- Rolling back the image to v0.1.0 (which reads its own file) needs
  Recreate again; v0.1.0 opens a database migrated by v0.2.0 (it ignores
  the new tables). Going forward again, the file's version must be higher
  than every stored one, or equal with the same content.
- A gateway replica waits up to 2 minutes at start for a stored set (a
  control replica stores one); a fresh install starts control first or
  together.
- Warm pods of an old template are replaced in batches. A create binds
  only a pod of the current template, so while the batches run a create
  may start cold. Running sandboxes keep their pods, as before.
- Tests need Postgres: the warm-storm test runs in CI against a service
  container.

## Rolling by default (v0.3.0)

With every replica on the stored runtime set, the control Deployment rolls
by default from v0.3.0: `RollingUpdate`, `maxSurge: 1`,
`maxUnavailable: 0`.

- `maxUnavailable: 0` keeps both replicas serving through a rollout: the
  API, the op leases and the pod watch never drop below two. The cost is a
  third pod for the length of one replica's start, which the control pod's
  requests (100m CPU, 128Mi) make cheap.
- `maxSurge: 1`, not more: one new replica at a time, so a version that
  fails to start (a bad config, "same version, other content") stops the
  rollout after one pod, with both old replicas still serving.
- Old and new replicas side by side is what F makes safe; nothing else in
  control is per-version (the API, leases and migrations already were).

**Upgrading from v0.1.0** keeps `Recreate` (ADR 0004): v0.1.0 reads its own
file. Either go through v0.2.0 (its manifests use `Recreate`) or put a
`Recreate` override in the overlay for the one rollout and remove it after.

**The upgrade guard** catches the mistake of rolling v0.1.0 straight to
v0.3.0. Considered:

- *Detect v0.1.0 by a missing migration 0003 at start.* The first new
  replica runs the migration itself, so this is seen once, by one replica,
  and says nothing about when v0.1.0 is gone.
- *Look at the control Deployment's pods.* The service has no permission
  in its own namespace, by design.
- *Pods of an unknown hash.* Only seen after v0.1.0 has already started
  replacing pods; a symptom, not a guard.
- *Sessions in Postgres.* Chosen. Migration 0004 marks a database in which
  no runtime set was ever stored: v0.1.0's (a v0.2.0 database always has
  one). v0.3.0 connects with `application_name` `sandbox-service`, always;
  v0.1.0 (and v0.2.0) set none. While the mark is there and any other
  client is connected as the service's user to its database, v0.3.0 takes
  no warm pool action and says why (log every 30 s with the clients,
  `upgradeGuard` in the inventory, `sandbox_upgrade_guard_held`). Once
  none is, a replica clears the mark for every replica and for good.
  Cheap: one query per warm round while marked, an indexed single-row
  read after.

Its limits: any other client connected as the service's user to its
database (a `psql` session, a backup job without an `application_name`)
holds the pools too, until it disconnects; that errs on the safe side and
the log names it. A v0.1.0 replica that stays up after the guard cleared
(it cannot: the guard clears only with no such client connected) would not
be caught again. It does not replace `Recreate`; it keeps the mistake from
storming.

Implementation (v0.3.0): ccf044b (the guard, migration 0004,
`application_name`), 8c4c022 (the rolling default, `CONTROL_RECREATE`).
Evidence: `docs/evidence/kind-rolling-default.md`: v0.2.0 -> v0.3.0 rolled
touches no pod; v0.1.0 -> v0.3.0 with `Recreate` replaces each warm pod
once; v0.1.0 rolled to v0.3.0 by mistake holds the pools for the 25 s the
v0.1.0 replicas ran, then replaces each warm pod once.

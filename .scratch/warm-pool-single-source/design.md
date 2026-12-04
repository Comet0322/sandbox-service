# Warm pool: single source of runtime settings (ADR 0005, A+D+F)

Status: done in v0.2.0 (A, D, batched replacement, F). The open questions
at the end were answered by the user on 2026-12-04; the answers are in
ADR 0005 and below.

## What the change touches

- `internal/config`: parses YAML, validates runtimes, computes the pod hash
  (`loadRuntime`). Today `Config.Runtimes` is the only source of runtime
  settings, read by `internal/engine` (warm pools, create, resume, pause,
  snapshots), `internal/api` (create checks, endpoints' ports, pause,
  snapshot, renew limits) and `internal/gateway` (ports).
- `internal/kube.Render`: what of a runtime goes into a pod (the template,
  `execd`, `start`, the workload container and its user, the credential's
  container and env, the snapshot volume and size, `cfg.Execd`).
- `internal/engine/pods.go`: `topUpWarm` (under a per-runtime advisory
  lock), `newPod` (the `max` bound), `reconcilePod` (health breaker).
- `internal/store`: pods rows, advisory locks, migrations.

## A: the pod hash

`config.podShape` lists exactly what `kube.Render` reads: the raw template,
`execd` (image, pull policy, port), the execd mode, `start`, the workload
container, the credential (container, env), the snapshot volume and
`max_size`. Not in it: `namespaces`, `warm`, `max`, `max_unavailable`,
`start_timeout`, `warm_max_age`, `ports` (the gateway's, not the pod's),
`expiry`, `paused_ttl`, snapshot `include`/`exclude`/`retain` (used when a
snapshot is taken, not in the pod), `idle_policy`, `model_egress`.

`TestRuntimeFieldsClassified` walks `config.Runtime` (and `Snapshot`,
`Credential`) by reflection: every field is in exactly one of "pod",
"not pod" or "derived" (`json:"-"`, computed from the others), so a new
field fails the test until someone decides. `TestPodHash` changes one
setting at a time and checks the hash and `kube.Render`'s output move
together.

Upgrade note: the hash function changes, so v0.2.0 replaces every warm pod
once on its first start (in batches, below).

## D: the bound and the breaker

- `topUpWarm` counts every pod row of the runtime, `deleting` included,
  against `max`: a deleted pod holds its place until Kubernetes has it
  gone and `reconcilePod` drops the row.
- A sandbox's own pod (create without a warm pod, resume) still counts
  live rows only: it may make a warm pod deleting to take its place, and
  must not wait for the grace period. So pods that exist can exceed `max`
  by the warm pods given up for sandboxes; warm top-up alone never does.
- `reconcilePod`: a pod Kubernetes shows terminating while its row is not
  `deleting` is read again before anything is counted; only if the fresh
  row still is not `deleting` is it a failure.

## Batched replacement

`topUpWarm`, per runtime, under its lock:

- stale = unbound pods of another hash, or ready and older than
  `warm_max_age`; fresh = unbound pods of the current hash that are not
  stale.
- unavailable = fresh pods still starting + unbound pods `deleting`.
- delete stale pods, oldest first, while unavailable < `max_unavailable`.
- create while fresh < `warm` and all rows (deleting included) < `max`.

`max_unavailable` is a runtime setting, an integer or a percentage of
`warm`, default `25%`, rounded up, at least 1: upstream's
`UpdateStrategy.MaxUnavailable`.

## F: runtime settings in Postgres (design; open questions below)

Two shapes were sketched.

1. **A catalog the replicas share.** A table `runtime_sets(version bigint
   primary key, document jsonb, written_by, written_at)`, append-only; the
   newest row is what runs. `config` parses and validates a document into
   a `RuntimeSet{Version, Execd, Runtimes}` (templates inline: other
   replicas cannot read this replica's ConfigMap). A new package
   `internal/runtimes` owns the current set behind an atomic pointer and
   refreshes it from Postgres; engine, api and gateway take a
   `runtimes.Source` (`Get(name)`, `All()`, `Version()`) instead of
   `cfg.Runtimes`. At start, control stores its YAML's set when its
   `version` is newer than the newest row.
2. **A mutable `config.Config`** whose `Runtimes` map is swapped in place
   when Postgres has a newer version. Fewer signatures change, but the
   map has many readers and no owner, and a request could see half of a
   swap.

Shape 1: one owner (`internal/runtimes`) for the state "which settings
run", one way to read it, and callers know only `Get`/`All`.

Unchanged: namespaces, clients and keys, the database, object store and
gateway host stay in each replica's YAML (they carry secrets or need RBAC
and informers set up at start). The warm pool's single reconciler is the
existing per-runtime advisory lock (`WithRuntimeLock`): once every replica
runs the same set, it is enough.

### Answers (2026-12-04)

1. (b): a format number; unknown fields ignored within it; a newer format
   is handled as (a).
2. `runtimes_version: N`, raised by hand; the same N with other content
   refuses to start.
3. Runtimes (templates inline) and execd only.
4. Poll every 5 seconds.
5. Rollback only through the YAML (old content, higher N); documented.
6. Yes: `max_creates_per_minute`, default `max(warm, 5)`, with a metric
   and a log line.

Found in kind afterwards: a replica that had not polled the new set yet
acted on the old one for a round. topUpWarm now checks the newest stored
version before acting and under each lock.

### Open questions (as asked)

1. **What an older binary does with a set it cannot fully read** (fields it
   does not know):
   - a. Refuse it: keep running the newest set it can read, never take the
     warm pool lock while the newest set is one it cannot read, and say so
     in logs and the admin API. Safe; a mixed rollout leaves warm pools to
     new replicas.
   - b. A format number (`schema`) in the document, bumped only when a new
     field changes behaviour; unknown fields under the same `schema` are
     ignored, a higher `schema` is handled as in (a).
   - c. Ignore unknown fields. An old replica could then make pods without
     a new pod field, labelled with the new hash.
2. **Where the version comes from.** An explicit integer
   (`runtimes_version: N`) in the YAML that the operator raises with every
   change, and a YAML whose version equals the stored one but whose
   content differs refuses to start? Or derived (for example the deploy's
   own number)?
3. **What goes into the stored set.** Runtimes with their templates inline,
   and `execd` (image, pull policy, port), since both shape pods. Also
   namespaces (soft caps, start failures) and clients' runtime grants, or
   do those stay per replica?
4. **How replicas learn of a new set.** Poll Postgres (every 5 s?) or
   `LISTEN/NOTIFY` plus a slower poll.
5. **Rollback.** A rollback is a new, higher version with the old content.
   Rolling back to v0.1.0 (no F) must use Recreate. Is a tool or admin
   endpoint wanted to re-store an older set under a new version, or is
   editing the YAML enough?
6. **A per-minute bound on warm pods created** (D, optional): wanted, and
   at what default?

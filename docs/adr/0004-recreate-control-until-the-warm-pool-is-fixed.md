# Recreate the control Deployment until the warm pool is fixed

Status: Superseded by ADR 0005 for v0.2.0 and later. From v0.3.0 control
rolls by default; `Recreate` remains the way to upgrade from v0.1.0
(below).

Every control replica keeps every runtime's warm pool, from its own
`config.yaml`. A Deployment's rolling update runs old and new replicas
together for as long as the rollout takes. When the runtime settings
differ between the two versions, the warm pools storm:

- The pod hash covers every runtime setting, `warm` and `max` included
  (`internal/config/config.go:574-581`), so even a change to the pool's
  size gives the new replicas a different hash.
- Each replica deletes the warm pods whose hash differs from its own
  (`internal/engine/pods.go:289-292`) and creates its own: the two
  versions delete and refill each other's pods on every 2-second tick.
- The bound on pods (`max`) does not count pods being deleted
  (`pods.go:136-144`, `187-194`), so each refill starts while the deleted
  pods still exist.
- A replica that reads a pod row before another replica marks it deleting
  sees the pod terminate and counts a start failure for the namespace
  (`pods.go:317`, `346`, `77-81`, with `internal/kube/failure.go:157`);
  three in a row trip the namespace's health breaker, and placement stops
  for 30 seconds.

Reproduced with replicas of two configurations against one Postgres and a
fake API server that keeps deleted pods terminating for 10 seconds
(`internal/engine/warmstorm_test.go`, local branch `warm-storm-repro`,
770ca00): 105 to 231 pods created in 60 seconds, and up to 157 existing at
once, for a pool of `warm: 3`, `max: 10`
(`docs/evidence/warm-pool-storm-repro.md`; an earlier run gave 117 to 227).
With one configuration the same test creates 3.

## Considered options

- **Recreate**: stop every old replica before starting a new one. Two
  versions never run together. Costs the control API for the rollout.
- **`maxSurge: 0`, `maxUnavailable: 1`.** Still two versions at once for
  most of the rollout; fewer pods per tick, same storm.
- **Fix the warm pool first** (ADR 0005). The right fix, but it takes a
  release; deployments need a safe rollout now.
- **Change runtime settings only with a full stop by hand.** An operator
  step that is easy to forget, and an `apply` of the overlay is enough to
  start a rolling update.

## Decision

The control Deployment (`deploy/service/control.yaml`) uses
`strategy: {type: Recreate}` from v0.1.0. The gateway Deployment keeps its
rolling update: it holds no warm pool.

## Consequences

- A rollout leaves the API without control for 10 to 40 seconds (old pods
  stop within the 30-second grace, new ones pass `/readyz`). Creates,
  pauses and resumes fail or wait; running sandboxes keep working through
  the gateway; leases that run out meanwhile are taken over by the new
  replicas.
- Deployment overlays must not override the strategy back to a rolling
  update while running a version without ADR 0005.
- Rolling back is a rollout too: it also recreates.
- The version that ships ADR 0005 must still be deployed with Recreate
  once, because the old version it replaces does not have the fix; after
  that, control may roll again. The CHANGELOG says so for that version.

## Update (v0.3.0)

v0.3.0 makes a rolling update the default (ADR 0005, "Rolling by default").
What this ADR guards against is still true of v0.1.0 itself, which is why
the upgrade from it keeps `Recreate`:

- From v0.1.0: deploy v0.2.0 (whose manifests use `Recreate`) and then
  v0.3.0, or deploy v0.3.0 with a `Recreate` override in the overlay for
  that rollout and remove the override afterwards.
- From v0.2.0: roll directly.
- A rolling update from v0.1.0 by mistake is caught by v0.3.0's upgrade
  guard, which leaves the warm pools to the v0.1.0 replicas until they are
  gone (ADR 0005).

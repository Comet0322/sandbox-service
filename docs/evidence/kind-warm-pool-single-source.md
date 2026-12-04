# Kind proof: warm pools under rolling updates with one runtime set (v0.2.0)

Date: 2026-12-04, local kind cluster `sandbox-dev`, driven with the
verification skill (`features/warm-pool-and-rollout.md`). Pods were sampled
once a second with `watch-pods.sh` (pods of the service per runtime,
terminating ones included). Output kept in
`/tmp/verify-sandbox-service/20261204T155655-v020`.

## Versions

- Start: v0.1.0 (126a607), `sandbox-service:dev` cc7d5a2712b3.
- Upgrade and the first two rolling updates: branch
  `feat/warm-pool-single-source` at 917baf0 (A, D, F).
- The rest: 64c3cd1 (917baf0 plus the fix found below),
  `sandbox-service:dev` 3b302c1200ae. Same execd as v0.1.0, ef52d25fdd59.
- Dev config: `generic` warm 2, max 10 (`max_unavailable` default 25%: 1);
  `multica` and `oma` warm 1.

## 1. v0.1.0 -> v0.2.0 with Recreate (once)

`deploy/dev/up.sh` (control `Recreate`) over a running v0.1.0. The pod hash
changed, so every warm pod was replaced once, one at a time:

```
generic=2(term 0) x45 -> generic=4(term 1) x28 -> generic=3(term 1) x28 -> generic=2(term 0)
summary: generic peak 4, distinct 4; multica peak 2, distinct 2; oma peak 2, distinct 2
log: runtime set stored version 1; runtime set in use version 1 (both replicas);
     pod deleted "warm pod replaced" 07:58:17 (generic, multica, oma), 07:58:49 (generic)
```

## 2. Rolling update, warm 2 -> 3 (`runtimes_version` 2)

`CONTROL_ROLLING=1 deploy/dev/up.sh` (control `RollingUpdate`):

```
generic=2(term 0) x5 -> generic=3(term 0) x145
summary: generic peak 3, distinct 3 (one created); multica 1/1; oma 1/1
```

No pod deleted. Before v0.2.0 this change replaced every warm pod and, with
two versions running, stormed (docs/evidence/warm-pool-storm-repro.md).

## 3. Rolling update, template changed (`runtimes_version` 3)

`generic-pod.yaml` gained an env var. The old replicas' logs, followed
during the rollout, show them switching to the new set within 3 seconds of
it being stored, and one of them doing the first replacement:

```
08:04:26.81 runtime set stored, version 3 (a new replica)
08:04:27.74 old replica r2sf7: runtime set in use, version 3
08:04:27.77 old replica r2sf7: pod deleted dev-96851aafc3 "warm pod replaced"
08:04:29.77 old replica jcsfl: runtime set in use, version 3
```

Generic pods never had more than one terminating (`max_unavailable` 1),
peak 7 (max 10). But 4 pods were created for a pool of 3: old replica
jcsfl, which had not polled version 3 yet, saw a version 2 pod deleted
and made another version 2 pod at 08:04:28.87, which was replaced at
08:06:00. That is the window between a set being stored and a replica's
next poll (up to 5 s). Fixed in 64c3cd1: the warm reconciler checks the
newest stored version before it acts and again under the runtime's lock.
`TestWarmStormRollout` "a runtime added" fails without the check (3 created,
2 deleted) and passes with it (1 created, 0 deleted).

## 4. Rolling update, image only (64c3cd1, `runtimes_version` 3 unchanged)

```
generic=3(term 0) x120; summary: generic 3/3, multica 1/1, oma 1/1
```

A new build with the same set touches no pod.

## 5. Same version, other content

`warm: 4` without raising `runtimes_version` (3), applied with a rolling
update:

```
sandbox-service-664678d5f6-plt8x 0/1 CrashLoopBackOff 2
sandbox-service-f595d955b-bxvsg 1/1 Running 0
sandbox-service-f595d955b-vqmtj 1/1 Running 0
"sandbox-service stopped","error":"runtimes_version is already stored with other content: version 3 was
stored by sandbox-service-5657cd7cbd-zcq6r at 2026-12-04T08:04:26Z with digest 201064dfc489, this
config.yaml has 6520b3e08623; raise runtimes_version to store this content (a rollback is the old
content with a new version)"
```

The old replicas kept serving (`doctor.sh`: both Deployments available,
API 200).

## 6. Rollback, rolling (`runtimes_version` 4 = the committed warm 2 and template)

```
08:16:02.49 runtime set stored, version 4; every replica in use version 4 by 08:16:03.05
08:16:03.05 pod deleted dev-8ee8f5e5ae "warm pod replaced"
08:16:03.08 pod created dev-fd30f39d33 (generic); 08:16:03.10 pod created dev-4e888bfa8a (generic)
08:16:34.52 pod deleted dev-887e52a301; 08:17:05.31 pod deleted dev-a57f957a09
generic=3(term 0) -> 5(term 1) -> 4(term 1) -> 3(term 1) -> 2(term 0)
summary: generic peak 5, distinct 5 (3 old, 2 new); multica 1/1; oma 1/1
```

Exactly the 2 pods version 4 needs, the 3 old ones replaced one at a time.

## 7. The committed config (version 1) against stored version 4

`CONTROL_ROLLING=1 deploy/dev/up.sh` with the committed file: nothing
stored (1 < 4), nothing changed (generic 2/2), and every replica reports:

```
sandbox-gateway-...-qrrfv {"version":4,"format":1,"digest":"5f0d55ed7eb6...","newest":4}
sandbox-gateway-...-wj5fs {"version":4,...,"newest":4}
sandbox-service-...-br9f6 {"version":4,...,"newest":4}
sandbox-service-...-jgf88 {"version":4,...,"newest":4}
```

## 8. Suites on the final deployment (64c3cd1)

- `test/e2e/run.sh`: 13/13 PASS (278 s).
- `test/sdk/run.sh`: `PASS python SDK contract (kind)`, `--- PASS: TestGoSDKContract`.
- `test/oma/run.sh` (committed `node:22-slim` template): `Test Files 2 passed (2)`,
  `Tests 2 passed | 2 skipped (4)`; the OMA checkout left clean.
- `doctor.sh`: all ok.

## Rolling back the image

Not run in kind; proved on Postgres: v0.1.0's `store.Open` opens and
migrates a database already at migration 0003 (applied versions 0-3) and
reads pods; it ignores the new tables.

## Cleanup

`deploy/dev/down.sh`; afterwards only `multica-sandbox` (someone else's),
kube-system and local-path-storage have pods.

# Kind proof: control rolls by default (v0.3.0); the upgrade paths from v0.2.0 and v0.1.0

Date: 2026-12-04, local kind cluster `sandbox-dev`, with the verification
skill. Pods sampled once a second with `watch-pods.sh` (the service's pods
per runtime, terminating ones included). Output kept in
`/tmp/verify-sandbox-service/20261204T170025-v030`.

## Versions

- v0.1.0: tag `v0.1.0` (126a607); v0.2.0: tag `v0.2.0` (58fe1c4); each
  deployed with its own `deploy/dev/up.sh` from a checkout at the tag.
- v0.3.0: branch `feat/rolling-default` at 8c4c022 (the guard ccf044b and
  the rolling default 8c4c022), `sandbox-service:dev` 6ee4c4fbf2d2.
- Dev config: `generic` warm 2 (`max_unavailable` 1), `multica` and `oma`
  warm 1. Each scenario starts from `deploy/dev/down.sh` (a new database).

## (a) v0.2.0 -> v0.3.0, the default rolling update

v0.2.0 deployed and its pools full (runtime set version 1). Then v0.3.0's
`deploy/dev/up.sh`; the strategy became
`{"rollingUpdate":{"maxSurge":1,"maxUnavailable":0},"type":"RollingUpdate"}`.

```
generic=2(term 0) x150; multica=1(term 0) x150; oma=1(term 0) x150
summary: generic peak 2, distinct 2; multica 1/1; oma 1/1
```

The same four pods before and after (`dev-0f51ff1ddc`, `dev-aa5914967b`,
`dev-e670fbecd1`, `dev-1067ddea53`); no `pod deleted` and no
`warm pools held` in the new replicas' logs; `upgradeGuard` `{"held":false}`;
`upgrade_guard` empty (migration 0004 found a runtime set and set no mark).

## (b) v0.1.0 -> v0.3.0, the documented path (`Recreate`)

v0.1.0 deployed and its pools full. Then `CONTROL_RECREATE=1
deploy/dev/up.sh` (strategy `{"type":"Recreate"}`):

```
generic: 2(term 0) x28 -> 4(term 1) x29 -> 3(term 1) x29 -> 2(term 0) x114
multica: 1 -> 2(term 1) x1 -> 1;  oma: 1 -> 2(term 1) x1 -> 1
summary: generic peak 4, distinct 4; multica peak 2, distinct 2; oma peak 2, distinct 2
09:07:09 runtime set stored, in use (both replicas)
09:07:19 pod deleted dev-4872e4fa7e, dev-ad002d709b, dev-dad5fe161f "warm pod replaced"; created 2 generic, 1 multica, 1 oma
09:07:51 pod deleted dev-f7e8d20eee "warm pod replaced"
```

Each warm pod replaced once (the pod hash changed in v0.2.0), one
`generic` pod at a time. The guard's mark was cleared at once (no v0.1.0
client left): `upgrade_guard` empty afterwards.

## (c) v0.1.0 -> v0.3.0 by mistake (the default rolling update)

v0.1.0 deployed and its pools full. Then plain `deploy/dev/up.sh`: v0.1.0
and v0.3.0 replicas, control and gateway, ran together. Postgres sampled
every 2 s (`upgrade_guard` rows; sessions on the service's database by
`application_name`):

```
guard=-  sessions=<none>:14                       (v0.1.0 only, before migration 0004)
guard=1  sessions=<none>:14,sandbox-service:2     (first v0.3.0 replica, 09:14:29)
guard=1  sessions=<none>:12,sandbox-service:3..7
guard=1  sessions=<none>:6,sandbox-service:7..8
guard=1  sessions=sandbox-service:12
guard=0  sessions=sandbox-service:14              (09:14:55, cleared for good)
```

The new control replicas' log:

```
09:14:28 runtime set stored, runtime set in use
09:14:38 warm pools held: this database was used by a version before v0.2.0, and other clients are
         still connected ... others: 10.244.0.48 (application_name "", since 09:13:29Z); 10.244.0.47 ...
09:14:51 warm pools held: ... (the second replica)
09:14:53 warm pools resumed: no client of an older version is connected
09:14:53 pod deleted dev-d789d90b80, dev-36acc3b891, dev-9247e94642 "warm pod replaced"; created 2 generic, 1 multica, 1 oma
09:15:24 pod deleted dev-118f185c1f "warm pod replaced"
```

Pods:

```
generic: 2(term 0) x41 -> 4(term 1) x28 -> 3(term 1) x28 -> 2(term 0) x202
multica: 1 x41 -> 2(term 1) x1 -> 1;  oma: 1(term 0) x300
summary: generic peak 4, distinct 4; multica peak 2, distinct 2; oma peak 1, distinct 2
```

While v0.1.0 replicas ran (25 s), v0.3.0 touched no warm pod and v0.1.0's
pool stayed as it was; when they were gone the pools moved once, exactly
as in (b). Without the guard this is the storm of
`docs/evidence/warm-pool-storm-repro.md` (v0.1.0 deletes pods of the new
hash and the new version deletes v0.1.0's).

Note: the sampler itself was `psql` as the service's user, a client the
guard counts (`application_name` `psql`); its sessions last a fraction of
a second, so they could only have held the pools a moment longer.

## Suites on (c)'s final deployment

- `doctor.sh`: all ok.
- `test/e2e/run.sh`: 13/13 PASS (206 s).
- `test/sdk/run.sh`: `PASS python SDK contract (kind)`, `--- PASS: TestGoSDKContract`.

## Cleanup

`deploy/dev/down.sh`; the v0.1.0 checkout removed; afterwards only
`multica-sandbox` (someone else's), kube-system and local-path-storage have
pods.

# Warm pools and rollouts

Each runtime keeps `warm` ready pods for creates, never more than `max` pods
in all, and refills after a create. Runtime settings run from the newest
runtime set stored in Postgres: when the operator raises
`runtimes_version` and rolls control out, every replica (old ones too)
moves to the new set within 5 seconds, so the pools move once. A pod change
replaces warm pods `max_unavailable` at a time; pool changes (`warm`,
`max`) keep them.

## Sub-features

- `refill` an unbound pod taken by a create is replaced.
- `max-bound` pods of a runtime (terminating included) never exceed `max` through warm top-up.
- `set-version` every replica reports the same `version` and no `behind` at `GET :9090/v1/admin/runtimes`.
- `rolling-warm` a rolling update that changes only `warm` creates only the difference.
- `rolling-template` a rolling update that changes the template replaces warm pods in batches of `max_unavailable`.
- `same-version-refused` changed settings without a raised `runtimes_version` stop the new replica; old ones keep serving.
- `rollback` the old content at a higher version is a rollback.
- `throttle` `max_creates_per_minute` holds warm pods back, with a log line and `sandbox_warm_creates_throttled_total`.
- `upgrade-from-v010` v0.1.0 upgraded with `Recreate` replaces each warm pod once, `max_unavailable` at a time.
- `upgrade-guard` v0.1.0 rolled to v0.3.0 by mistake: v0.3.0 holds the warm pools (`warm pools held`, `upgradeGuard.held`) until the v0.1.0 replicas are gone, then resumes.

## How to get to it (user POV)

- The operator edits `deploy/dev/config.yaml` (or a template), raises `runtimes_version`, and reruns `deploy/dev/up.sh` (a rolling update; `CONTROL_RECREATE=1` for `Recreate`). Pods show in `kubectl get pods -A -l app.kubernetes.io/managed-by=sandbox-service`.
- The upgrade from v0.1.0: `deploy/dev/up.sh` from a v0.1.0 checkout (`git worktree add <dir> v0.1.0`, with this checkout's `deploy/dev/.state` copied in), then from this one.

## Driving it with api.sh and the suites

Preconditions: baseline; pools full; control at v0.2.0 or later (except the upgrade recipes).

- **Version everywhere.** For each control and gateway pod (the images have no shell tools): `kubectl -n sandbox-system port-forward pod/<pod> 19555:9090 &` then `curl -s 127.0.0.1:19555/v1/admin/runtimes`: `{"version":N,...,"newest":N}` and no `behind`; stop the port-forward. `$V/admin.sh /v1/admin/runtimes` asks one control replica.
- **Rolling, warm only.** `$V/watch-pods.sh 150 | tee "$OUT/pods-warm.txt" &`; set `generic` `warm: 3` and raise `runtimes_version`; `deploy/dev/up.sh`. The summary shows `generic` distinct pods = the pods before + 1 and peak at most `max` (10); `multica` and `oma` unchanged. Control logs (`kubectl -n sandbox-system logs deploy/sandbox-service | grep 'runtime set'`) show `runtime set stored` once and `runtime set in use` on every replica.
- **Rolling, template.** Same watch; change `generic-pod.yaml` (an env value), raise the version, `deploy/dev/up.sh`. The watch shows at most `max_unavailable` (1 for warm 2 or 3) `generic` pods terminating in any sample, new pods coming in one at a time, peak at most `max`.
- **Same version, other content.** Change a setting without raising the version and run `deploy/dev/up.sh`: it times out; the new control pod's log says `runtimes_version is already stored with other content`, and the old pods keep serving (`doctor.sh`). Undo with a raised version.
- **Rollback.** Put the committed content back with the version raised again: the pool moves back the same way. The committed dev config (version 1) then stores nothing and runs the stored set, which has the same content.
- **Upgrade from v0.1.0, documented.** With v0.1.0 deployed and its pools full: `$V/watch-pods.sh 200 | tee "$OUT/pods-upgrade.txt" &` and `CONTROL_RECREATE=1 deploy/dev/up.sh`. Each runtime's warm pods are replaced once, never more than one terminating per runtime with warm up to 4; the log says `runtime set stored` and, if it was held at all, `warm pools resumed`.
- **Upgrade guard.** With v0.1.0 deployed: the same watch and plain `deploy/dev/up.sh` (a rolling update, the mistake). While a v0.1.0 control or gateway pod runs, the new control log says `warm pools held` (with the clients) and `$V/admin.sh /v1/admin/inventory | jq .upgradeGuard` shows `held: true`; the watch shows the pools unchanged. After the rollout, `warm pools resumed` and the pods are replaced once, as above.
- **Refill.** Create one sandbox: `generic` unbound pods drop by one and come back within about 30 s.

## Gotchas

- `up.sh` restarts both Deployments even with no change: a "no change" run still shows the control rollout (and nothing in the pools).
- `up.sh` rolls control; `CONTROL_RECREATE=1` uses `Recreate` (needed when replacing v0.1.0). v0.2.0's own `up.sh` used `Recreate` by default and `CONTROL_ROLLING=1` for a rolling update.
- A `psql` session as the service's user on its database holds the guard on a database that came from v0.1.0; check `upgradeGuard.others`.
- Deploying v0.2.0 over v0.1.0 replaces every warm pod once (the pod hash changed), in batches.
- Versions only rise. After a demo, the stored set keeps its higher version: leave the content equal to the committed config (a rollback) so the e2e runs on the committed settings; `down.sh` drops the database with the namespace.
- The ready check on `up.sh` waits 240 s for a rollout: a refused new replica makes it fail, which is the point of the same-version check.

# Warm pools and rollouts

Each runtime keeps `warm` ready pods for creates, never more than `max` pods
in all, and refills after a create. When the operator changes runtime
settings and rolls the control Deployment out, the pools move to the new
settings without a storm: the pods that exist at any moment stay at or
under `max`.

## Sub-features

- `refill` an unbound pod taken by a create is replaced.
- `max-bound` pods of a runtime (terminating included) never exceed `max`.
- `settings-change` a change to `warm` changes the pool's size; a change to the template replaces warm pods.
- `rollout` a control rollout with changed settings does not storm (v0.1.0: the Deployment is `Recreate`, ADR 0004).

## How to get to it (user POV)

- The operator edits `deploy/dev/config.yaml` (or a template) and reruns `deploy/dev/up.sh`, which regenerates the ConfigMap and restarts the Deployments; the pods show in `kubectl get pods -A -l app.kubernetes.io/managed-by=sandbox-service`.

## Driving it with api.sh and the suites

Preconditions: baseline; pools full.

- **Strategy.** `kubectl -n sandbox-system get deploy sandbox-service -o jsonpath='{.spec.strategy.type}'`: `Recreate` (until a version says control may roll).
- **Settings change under watch.** Start `$V/watch-pods.sh 150 | tee "$OUT/pods.txt" &`, change `generic`'s `warm: 2` to `warm: 3` in `deploy/dev/config.yaml`, run `deploy/dev/up.sh`. The summary's `generic: peak` is at most `max` (10) and its distinct pods are the pods that existed plus the ones the change needs (here 1, plus the ones recreated if the hash changed). Revert the config and rerun `up.sh`.
- **Template change.** Same watch, change the `generic` template's image tag or an env value, rerun `up.sh`: the old warm pods are replaced, peak at most `max`.
- **Refill.** Create one sandbox: `generic` unbound pods drop to 1 and are back at 2 within about 30 s.

## Gotchas

- `up.sh` always restarts both Deployments, even with no change: a "no change" run still shows the control rollout.
- Up to v0.1.0 any change to a runtime setting (also `warm`, `max`) changes the pod hash and replaces every warm pod of the runtime.
- Revert every config change and rerun `up.sh` before other recipes: the e2e expects the committed dev config.

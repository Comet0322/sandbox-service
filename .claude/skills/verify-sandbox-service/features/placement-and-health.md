# Placement and namespace health

Pods go to a runtime's namespaces in order, skipping one that is unhealthy
or at its soft cap. `sbx-c` has no RoleBinding, so it is unhealthy and
skipped; `sbx-a` takes at most 4 of this instance's pods, then `sbx-b`
takes the rest. A sandbox whose pod is deleted from under it fails with
`POD_LOST`.

## Sub-features

- `skip-unhealthy` never places in `sbx-c`.
- `soft-cap-spill` spills from `sbx-a` to `sbx-b` at 4 pods.
- `pod-lost` fails a sandbox whose pod disappears.
- `inventory` reports each namespace's health and every pod.

## How to get to it (user POV)

- Creates (lifecycle.md); `GET :9090/v1/admin/inventory` for the operator.

## Driving it with api.sh and the suites

Preconditions: baseline.

- **Health.** `$V/admin.sh /v1/admin/inventory | jq .namespaces`: `sbx-a` and `sbx-b` `healthy: true`, `sbx-c` `healthy: false` with a reason about RBAC or forbidden.
- **Suites.** `test/e2e/run.sh -run 'TestSoftCapSpill|TestPodLost'`: two `--- PASS`; the log line `PASS-INFO: placement map[sbx-a:.. sbx-b:..]` shows the spill.

## Gotchas

- `TestSoftCapSpill` creates 6 sandboxes; with leftovers from an earlier failed run the numbers shift. List and delete leftovers first (`$V/api.sh e2e GET /v1/sandboxes`).

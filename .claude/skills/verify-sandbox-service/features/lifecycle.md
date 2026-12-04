# Sandbox lifecycle

A client creates a sandbox of one of its runtimes, gets it `Running` (at
once from a warm pod, or after a cold start), reads and lists it, extends
its expiry and deletes it. Bad requests are refused with a reason; a retried
create with the same idempotency key returns the same sandbox.

## Sub-features

- `create-warm` binds a warm pod: `Running` within a second or two.
- `create-cold` starts a pod for a runtime with `warm: 0` (`generic-cold`).
- `get-list` returns the sandbox with `extensions.namespace` and, for a runtime with one, `extensions.credential` once.
- `validation` refuses unknown runtimes, a runtime the client lacks, bad expiry.
- `idempotency` returns the same sandbox for a repeated `Idempotency-Key`.
- `expiry-renew` ends a sandbox at its expiry; `renew-expiration` moves it.
- `delete` removes the sandbox and its pod.

## How to get to it (user POV)

- `POST /v1/sandboxes`, `GET /v1/sandboxes[/{id}]`, `POST /v1/sandboxes/{id}/renew-expiration`, `DELETE /v1/sandboxes/{id}`.

## Driving it with api.sh and the suites

Preconditions: baseline; `generic` has 2 warm pods.

- **Create warm.** `$V/api.sh e2e POST /v1/sandboxes '{"metadata":{"probe":"verify"}}'`: HTTP 202 and an `id`. `$V/api.sh e2e GET /v1/sandboxes/<id>` within 5 s: `status.state` `Running`, `extensions.namespace` `sbx-a` (not `sbx-c`), `metadata.probe` `verify`.
- **Pod bound.** `kubectl get pods -A -l sandbox-service/runtime=generic -o wide`: the pool is refilled to 2 unbound pods within about 30 s; `$V/admin.sh /v1/admin/inventory | jq '.pods[] | select(.SandboxID=="<id>")'` names the pod.
- **Delete.** `$V/api.sh e2e DELETE /v1/sandboxes/<id>`: HTTP 204; the GET then says `Terminated` or 404, and the pod is gone or terminating.
- **Suites.** `test/e2e/run.sh -run 'TestCreateFromWarmPool|TestColdRuntime|TestCreateValidation|TestIdempotency|TestExpiryAndRenew'`: five `--- PASS`.

## Gotchas

- Right after `up.sh` the pools may still be filling: a create then starts cold and takes 10-30 s; check the inventory first.
- `TestExpiryAndRenew` waits about a minute for real expiry; do not shorten it.
- The credential is returned on the create's first read only; a later GET has none.

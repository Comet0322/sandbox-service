# Resolve and egress per runtime

A gateway in front of git or other services asks which sandbox a pod
address belongs to (`GET /v1/resolve`) with a resolver key, and gets the
sandbox, its client, runtime, service account and metadata, or 404 for a
warm, paused or unknown pod. Each runtime's pods get only their own egress:
an `oma` pod cannot reach the model gateway's stand-in, a `multica` pod in
the same namespace can.

## Sub-features

- `resolve-running` answers 200 for a running sandbox's pod, 404 for a warm pod, a paused sandbox, another namespace.
- `resolve-scope` answers 403 to a resolver on any other endpoint, and to a runtime client on resolve; `resolve_runtimes` limits what it resolves.
- `egress-oma-blocked` an oma pod times out fetching `http://llm.sandbox-dev-llm.svc:8080/`.
- `egress-multica-open` a multica pod gets `llm-ok` from it.

## How to get to it (user POV)

- `GET /v1/resolve?namespace=<ns>&ip=<pod ip>` with the `resolver` client; NetworkPolicies `sandbox-service-egress-<runtime>` in `sbx-a`/`sbx-b`.

## Driving it with api.sh and the suites

Preconditions: baseline; `sandbox-dev-llm/llm` running.

- **Suite.** `test/e2e/run.sh -run TestResolve`: `--- PASS` (resolve, and both egress checks).
- **Policies.** `kubectl -n sbx-b get networkpolicy -o custom-columns=NAME:.metadata.name,SELECTOR:.spec.podSelector.matchLabels`: `sandbox-service-egress-multica` and `-oma`, each selecting `sandbox-service/runtime=<runtime>` and `sandbox-service/instance=dev`.
- **Resolve by hand.** Create a generic sandbox, read its pod's IP (`kubectl -n <ns> get pod <pod> -o jsonpath='{.status.podIP}'`), then `$V/api.sh resolver GET "/v1/resolve?namespace=<ns>&ip=<ip>"`: HTTP 200 with `sandboxId`; `$V/api.sh resolver GET /v1/sandboxes`: HTTP 403.

## Gotchas

- The egress check needs a multica pod; warm `multica` pods are created by the pool (`start: on_bind`, so the daemon does not run, but the pod's network does).
- `multica` is deliberately not `model_egress` in dev so it can share `sbx-b` with `oma`; a real config must mark it (docs/DEPLOYMENT.md).

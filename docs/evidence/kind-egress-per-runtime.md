# Kind proof: egress per runtime; an OMA pod cannot reach the model gateway, a Multica pod beside it can

Date: 2026-12-04, local kind cluster `sandbox-dev` (kindnet enforces
NetworkPolicy).

## Versions

- sandbox-service 81e71c1 (branch `egress-per-runtime`): render.sh
  `RUNTIME_EGRESS`, config `model_egress`, examples and docs. Then 457807e,
  the review fixes, which add `INSTANCE` to the per-runtime selector; the
  last check below ran on it.
- `deploy/dev/up.sh` from that commit:
  - It runs a model-gateway stand-in, `llm` (busybox httpd answering
    `llm-ok`), in namespace `sandbox-dev-llm`.
  - It renders sbx-a and sbx-b with
    `RUNTIME_EGRESS="multica=<host 8796 + sandbox-dev-llm:8080> oma=<host 8792>"`.
  - The oma template's image was switched to `oma-sandbox-claude:fix`
    (it has node).

For this run only, the dev `multica` runtime was placed in `sbx-b` alone,
so that a multica pod and an oma pod share one namespace. In the shipped dev
config it is in sbx-a and sbx-b, and placement fills sbx-a first. The config
was restored afterwards.

## Policies in sbx-b

```
NAME                             POD-SELECTOR
sandbox-service-egress-multica   app.kubernetes.io/managed-by=sandbox-service,sandbox-service/runtime=multica
sandbox-service-egress-oma       app.kubernetes.io/managed-by=sandbox-service,sandbox-service/runtime=oma
sandbox-service-sandboxes        app.kubernetes.io/managed-by=sandbox-service
```

Pods: `sbx-b/dev-0d2c90361b` (runtime oma) and `sbx-b/dev-7c1ad4f413`
(runtime multica).

## Checks (2026-12-04, UTC)

```
01:52:13 oma pod sbx-b/dev-0d2c90361b -> http://llm.sandbox-dev-llm.svc:8080/: blocked TimeoutError (5 s)
01:52:23 multica pod sbx-b/dev-7c1ad4f413 -> same URL: llm-ok
01:52:23 generic pod sbx-a/dev-7ad844bd05 (no runtime egress) -> same URL: wget: download timed out
01:52:29 oma pod -> OMA on the host :8792 (its own egress; OMA was stopped): ECONNREFUSED
```

ECONNREFUSED on the last line means the policy let the packet through and
nothing was listening. A blocked connection would time out instead.

Earlier, with the shipped dev config (multica in sbx-a), the multica pod
`sbx-a/dev-be110da31d` got `llm-ok`, and the oma pod in sbx-b was blocked.

## Repeatable check

`test/e2e/run.sh` with the shipped dev config: 13/13 pass (283 s). In
`TestResolve`, an oma sandbox's pod must fail to fetch the stand-in. A
multica pod must get `llm-ok`: one in the oma pod's namespace when there is
one, else one in the other sandbox namespace (both are rendered alike).

After the review fixes (457807e), the policies select the instance too, and
`TestResolve` passes again (18 s):

```
sandbox-service-egress-multica   app.kubernetes.io/managed-by=sandbox-service,sandbox-service/instance=dev,sandbox-service/runtime=multica
sandbox-service-egress-oma       app.kubernetes.io/managed-by=sandbox-service,sandbox-service/instance=dev,sandbox-service/runtime=oma
```

## What the validation does not see

`model_egress` is what the operator declares. The service refuses a
namespace with runtimes both with and without it, but it cannot read the
NetworkPolicies `render.sh` produced. Dev itself gives `multica` the
stand-in's egress without marking it, on purpose, so that the per-runtime
policy can be shown in one namespace. DEPLOYMENT.md says to check the OMA
namespace's rendered bundle.

## Validation (unit tests)

`internal/config` `TestModelEgress` refuses a namespace that holds runtimes
with `model_egress` and runtimes without it. `TestExamples` checks the
examples' `oma` runtime has no model egress and shares no namespace with
another runtime. `deploy/namespace` `TestRuntimeEgress` checks
`render.sh`'s policies, selectors and the examples' egress, with nothing
that selects an oma pod reaching `ai-gateways`. `TestRuntimeEgressInstance`
checks the instance selector, and that a rules file without a final newline
still renders. `TestRuntimeEgressRefuses` checks that malformed input, a
runtime named twice and a bad instance are refused.

## Cleanup

The e2e deleted its sandboxes. The dev config is restored and `up.sh` was
re-run. The committed oma template keeps `node:22-slim`; the deployment
still runs `oma-sandbox-claude:fix` for the next OMA runs. Left running: the
dev deployment and its warm pools, and the `llm` stand-in, which up.sh now
deploys.

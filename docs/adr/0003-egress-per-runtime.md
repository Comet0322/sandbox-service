# Egress per runtime; OMA sandboxes never reach the model gateway

Status: Accepted (2026-12-04)

OMA calls the model (LLM) gateway on a sandbox's behalf and adds a task id
header (`x-oma-*`) that the gateway bills and audits by. That header means
something only if an OMA sandbox cannot call the gateway itself with any
header it likes. Multica's sandboxes, on the other hand, run their agent in
the pod and must reach the gateway. Before this decision a namespace's
egress (`EXTRA_EGRESS_FILE`) applied to every sandbox pod in it, so an OMA
pod placed beside a Multica pod could reach the gateway.

## Considered options

- **Namespace-wide egress, OMA in namespaces of its own by convention.**
  One misplaced runtime or one extra egress file opens the gateway, and
  nothing checks it.
- **An egress proxy that strips or signs the header.** A new component on
  the request path of every model call; the service would know about a
  caller's header (ADR 0001 forbids that).
- **Egress per runtime, plus a declared `model_egress` the service checks,
  plus the gateway accepting only OMA's identity.**

## Decision

- `deploy/namespace/render.sh` takes `RUNTIME_EGRESS="runtime=file ..."`
  and renders one NetworkPolicy per runtime that selects only that
  runtime's pods (`sandbox-service/runtime`, and with `INSTANCE` the
  instance label), with the egress rules in the file.
- A runtime whose pods call the gateway says `model_egress: true` in
  `config.yaml`. The service refuses to start when a namespace holds
  runtimes with and without it, so OMA's runtime always has namespaces of
  its own.
- The model gateway accepts requests carrying the task id header only from
  OMA's identity (an Istio `AuthorizationPolicy` allowing OMA's service
  account and refusing `oma-sandbox`, or mTLS certificates only OMA holds).
  NetworkPolicy alone is one mistake away from open.

Implemented in 81e71c1 and 457807e (review: the instance selector);
`docs/DEPLOYMENT.md` "Required: OMA sandboxes never reach the model
gateway".

## Consequences

- Proved in kind: an OMA pod cannot reach the gateway's stand-in while a
  Multica pod in the same namespace can
  (`docs/evidence/kind-egress-per-runtime.md`, a8200b3); `TestResolve` in
  the e2e checks it on every run.
- The service cannot read NetworkPolicies: a namespace rendered with the
  wrong egress file is not caught. DEPLOYMENT.md tells the operator to
  check the rendered bundle; the gateway's identity check is the backstop.
- A runtime cannot be moved into a namespace of the other kind without
  changing `model_egress` or the namespaces of both.

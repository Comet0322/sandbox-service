feat: caller egress networkPolicy through an egress proxy, image/entrypoint override (v0.4.0)

## Why

Callers want a sandbox to reach some internet domains and nothing else,
and some callers want to run their own image. Before this, a create's
`networkPolicy` was refused, sandbox egress was whatever each runtime's
NetworkPolicy file allowed, and a create's `entrypoint` was silently
ignored. This is v0.4.0 (plan: `.scratch/egress-and-image/plan.md`).

## What changed

- PR0 `02f2cec`: a create whose `entrypoint` is not the runtime's gets 400 (the SDK default is exempt).
- PR1a `98dcd3c`: the API accepts and stores a domain `networkPolicy` (migration 0005).
- PR1b `e14b857`: per-pod proxy token, proxy env at render, `POST /v1/resolve` by token.
- PR1c `3f6ff90`: the egress proxy (`cmd/egress-proxy`, `deploy/service/egress-proxy.yaml`).
- PR1d `beb5ec1`: NetworkPolicies allow only DNS, the object store, the proxy and infra; the service watches them and marks a runtime unhealthy (503) when a policy allows more.
- PR2b `f5b9c95`: image and entrypoint override for `image_override` clients (migration 0006).
- Dev and deploy: `7141a72`, `fe0f300`, `acff1a0`, `92c512b` (the proxy is its own app), plans and evidence.
- `resourceLimits`/`resourceRequests` above the runtime's get 400 naming the runtime's values; at or below are accepted (the SDKs' default limits are exempt).
- Release prep: credscan renames (`26880d5`), gosec fixes and port range checks (`5da8bc4`), CHANGELOG, DEPLOYMENT, RELEASE, upgrade evidence.

## Scope

Review-gated, operator review before merge: **PR1d** (changes what every
sandbox can reach) and **PR2b** (callers run their own code). Keep
`image_override` off in every deployment until PR1d's policies are live.

## Blast Radius

Breaking: `render.sh` refuses `EXTRA_EGRESS_FILE`; another entrypoint is
400; `resourceLimits`/`resourceRequests` above the runtime's are 400; every pod gets proxy env, so each runtime's infra hosts must be in its
`no_proxy`; the Role gains NetworkPolicy `get/list/watch`. Migrations 0005
and 0006: no rollback by image alone (CHANGELOG "Deploying").

Upgrade from v0.3.0 (DEPLOYMENT.md "Upgrading from v0.3.0"):
1. Re-render every sandbox namespace with the new `render.sh` and apply.
2. Extend `config.yaml` (`egress_proxy`, per-runtime `no_proxy` and `infra_egress`, a resolver client for the proxy, optional `network_policy`), raise `runtimes_version`, create `egress-proxy-secrets`.
3. Apply the overlay (rolling update). Old replicas report `behind` and leave the warm pools; warm pods are replaced once. A create served by an old replica during the roll has no proxy env and fails closed until its next resume (`Recreate` avoids it).
4. If an earlier build of the proxy ran, delete `deployment/egress-proxy` once first.

## Verification

All on kind cluster `sandbox-egress`:
- `docs/evidence/kind-egress-proxy.md`: PR0 to PR1d.
- `docs/evidence/kind-image-override.md`: PR2b.
- `docs/evidence/kind-upgrade-v0.3.0-to-v0.4.0.md`: upgrade with existing data, warm pools and rollout, the final suites (e2e, SDK, OMA, sandbox-manager smoke), the security scan.

🤖 Generated with [Claude Code](https://claude.com/claude-code)

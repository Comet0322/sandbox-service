# Plan: caller egress policy through a proxy, and image/entrypoint override

Status: draft, waiting for the operator's go. Base: v0.3.0 (`387d994`).

## What changes

1. A create may carry OpenSandbox's `networkPolicy` with domain rules. A new
   egress proxy enforces it. Every sandbox pod gets proxy env at render, and
   the namespace's NetworkPolicies let pods reach only the proxy, DNS and
   infra. The service reads those NetworkPolicies and marks a runtime
   unhealthy if any of them allows more.
2. A client with a flag may create with `image.uri` and `entrypoint`. The
   registry must be on an allowlist. The pod gets a fresh workload container
   with only the service's layer, never a warm pod. Resume uses the
   recorded image.

Tokens. The proxy token is new and belongs to the service. It is not
Multica's task token and not the manager's pod token
(`SANDBOX_POD_TOKEN`). Neither of those passes through the service or
the proxy: infra hosts are in `NO_PROXY`.

## Decisions taken in discussion

- The domain list is capped per runtime. A create over the cap gets 400.
- `defaultAction` must be `deny` or omitted. `allow` gets 400.
- A target that is an IP, a CIDR, or has `ports` gets 400. Wildcards follow
  OpenSandbox. `*.a.com` matches any depth of subdomain, not `a.com` itself.
  Matching ignores case and a trailing dot.
- No runtime policy update. `/sandboxes/{id}/networkpolicy` stays absent.
- `image.auth` gets 400. Allowlisted registries are pulled with the
  template's `imagePullSecrets`.
- Override never uses the warm pool. networkPolicy works with warm pods,
  because the policy hangs on the sandbox, not the pod.
- A runtime the NetworkPolicy check marks unhealthy refuses creates with 503.
  Running sandboxes are left alone.
- DNS stays open (a known exfiltration path), documented, not fixed here.

## The proxy token (data shape)

`sbe_<pod>.<mac>`, with `mac = HMAC(master, "egress", pod)`. This follows
`Keys.Route`/`ParseRoute` (`internal/secret/secret.go:76-83`). The
service checks the MAC and finds the pod name in the token itself, so it
stores nothing. A pod serves one generation at most (resume always starts
a new pod), so a pod-scoped token is per generation. A warm pod's token
resolves to 404 until a sandbox binds it.

Render puts it in the workload container:
`HTTP_PROXY=HTTPS_PROXY=http://sandbox:<token>@<proxy host>:<port>` (also the
lower-case forms), plus `NO_PROXY` from the runtime's config.

`GET /v1/resolve` today takes `namespace` + `ip` (`internal/api/api.go:439`).
It gets a second form for a resolver client: `POST /v1/resolve` with
`{"proxyToken": "..."}` in the body, so the token never appears in a URL or
an access log. The answer adds `egress: {"domains": [...]}`. The resolve
also requires the proxy's view of the source address to match the
pod IP, so a leaked token does not work from another pod. The IP is a
second check, not the identity.

## PRs, in landing order

```
PR0 ──► PR2b ──────────────┐
PR1a ─► PR1b ─► PR1c ─► PR1d ─► (enable PR2b's flag)
```

| PR | Depends on | Files it may touch |
|----|------------|--------------------|
| PR0 | trunk | `internal/api/api.go`, its test |
| PR1a | trunk | `internal/api`, `internal/config`, `internal/store` (+ migration 0005) |
| PR1b | PR1a | `internal/secret`, `internal/kube/kube.go`, `internal/api` (resolve), `internal/config` |
| PR1c | PR1b | new `cmd/egress-proxy`, `internal/egressproxy`, `deploy/service`, `Dockerfile.egress-proxy` |
| PR1d | PR1c | `deploy/namespace/render.sh`, `deploy/examples`, `internal/kube` (NP watch), `internal/engine` (runtime health), `docs/DEPLOYMENT.md` |
| PR2b | PR0 | `internal/api`, `internal/config`, `internal/store` (+ migration), `internal/kube/kube.go`, `internal/engine` |

PR1a and PR0 are independent. PR2b can be built beside PR1. Its client
flag stays off in every deployment until PR1d is live.

### PR0: an ignored entrypoint is refused

- [ ] Depends on: trunk.
- [ ] Change: a create whose `entrypoint` differs from the runtime's gets 400.
  Today it is parsed (`api.go:257`) and dropped without a word.
- [ ] Result: callers learn that the entrypoint was not used.
- [ ] Unit: API test, a different entrypoint gets 400 and the runtime's own entrypoint gets 201.
- [ ] Live: in kind, `curl` a create with `entrypoint: ["sleep","1"]` gets 400.
- [ ] Perf: none (a validation only).

### PR1a: the API accepts and stores a domain policy

- [ ] Depends on: trunk.
- [ ] Data shape: `config.Runtime.Egress *EgressPolicy {MaxDomains int, AllowWildcard bool}`.
  nil means the runtime accepts no networkPolicy (400, as today).
  `store.Sandbox.EgressDomains []string`, normalised (lower case, no
  trailing dot), in column `egress_domains jsonb`.
- [ ] Change: parse `networkPolicy` at the API boundary into that type. The 400
  cases are the ones listed under decisions, plus count > `MaxDomains`. A
  sandbox without a policy gets an empty list: deny all through the proxy.
  `GET /sandboxes/{id}` echoes the policy.
- [ ] Result: a create with domains returns 201 and the get shows them. A
  create over the cap returns 400.
- [ ] Unit: table test of the parser (each 400 case, wildcard, case and
  dot normalisation). Store round trip.
- [ ] Live: kind, create with 2 domains on a runtime capped at 1 gets 400.
  Capped at 2 gets 201 and `GET` shows them.
- [ ] Perf: none.

### PR1b: proxy token, proxy env at render, resolve by token

- [ ] Depends on: PR1a.
- [ ] Data shape: `Keys.Egress(pod) string` and `Keys.ParseEgress(token)
  (pod string, err error)`. Config `egress_proxy {url, no_proxy []string}`
  globally, and per runtime `no_proxy` additions (the manager, the OMA
  control plane, the git gateway).
- [ ] Change: `Render` (`internal/kube/kube.go:222`) adds the proxy env to the
  workload container for every runtime, override or not, next to execd's
  injection. It replaces any template env of the same names. Add `POST
  /v1/resolve` with a token, checking the MAC, then the pod's bound sandbox
  (Running), then the source IP against the pod IP. Return the domains.
- [ ] Result: a pod's env shows the proxy. Resolve with its token returns its
  sandbox and domains. A warm pod's token, a forged token, a paused
  sandbox's token or a wrong IP each get 404.
- [ ] Unit: render test (env present, template value overridden, NO_PROXY
  merged), resolve test per 404 case, token parse fuzz.
- [ ] Live: kind, `kubectl exec` env shows `HTTPS_PROXY` with a token. Then
  `curl` resolve with that token and the pod IP returns the sandbox.
- [ ] Perf: resolve p99 on the kind stack. Baseline is today's IP resolve.
  It fails above 2x the baseline.

### PR1c: the egress proxy

- [ ] Depends on: PR1b.
- [ ] Data shape: cache `token -> {sandbox, generation, domains, podIP}`, TTL
  5 s, negative entries 1 s.
- [ ] Change: new binary, an HTTP forward proxy. It supports CONNECT for HTTPS
  and absolute-URI requests for HTTP. It requires `Proxy-Authorization`,
  resolves the token via the service with a resolver key, and matches the
  CONNECT host or URL host against the domains. Denied requests get 403
  with a reason. It resolves the target's DNS itself and refuses private
  and cluster addresses (no SSRF into the cluster). It logs sandbox ID,
  host and decision, never the token. Deployed with its Service in the
  service namespace.
- [ ] Result: from a sandbox, `curl https://allowed.example` works and
  `curl https://other.example` gets 403.
- [ ] Unit: matcher table, auth failures, private-address refusal.
- [ ] Live: kind, the e2e scenario above, plus a denied request after pause and
  resume with the old token.
- [ ] Perf: CONNECT setup latency added. The baseline is a direct connection
  from the same pod, before PR1d. It fails above 20 ms p50 added on kind.

### PR1d: NetworkPolicy allows only proxy, DNS and infra, and the service checks it

- [ ] Depends on: PR1c.
- [ ] Data shape: runtime config `egress.infra`, a list of NetworkPolicy
  egress peers + ports that the runtime may reach directly. These are
  today's `RUNTIME_EGRESS` files. The allowed set is proxy ∪ DNS ∪ object
  store ∪ infra.
- [ ] Change:
  - `render.sh` adds the proxy to every pod's base egress.
  - The examples remove internet egress from `RUNTIME_EGRESS` files.
  - Role gains `networkpolicies: get, list, watch` (read only).
  - The kube client watches NetworkPolicies. A policy that selects a
    runtime's pods and allows a peer outside the allowed set makes that
    runtime unhealthy. Today health is per namespace
    (`internal/engine/pods.go:60`), so this adds per-runtime health.
  - A create on an unhealthy runtime gets 503. `GET /health` names the
    runtime and the policy.
- [ ] Result: a direct connection from a sandbox to the internet fails. Applying
  a wider policy turns the runtime unhealthy within the watch delay.
- [ ] Unit: the subset check (equal rule, narrower rule, a namespace-wide
  `podSelector: {}` rule, a `0.0.0.0/0` rule, a policy that selects other pods
  only).
- [ ] Live: kind with kindnet:
  - `curl` to an internet IP times out, while `curl` through the proxy
    works.
  - `kubectl apply` an allow-all egress policy, and create gets 503
    within 10 s.
  - Delete it, and create gets 201.
  - Record the result as `docs/evidence/kind-egress-proxy.md`.
- [ ] Perf: none beyond PR1c.
- [ ] Review gate: operator review before merge (changes what sandboxes can reach).

### PR2b: image and entrypoint override

- [ ] Depends on: PR0. Its flag is enabled only after PR1d is live.
- [ ] Data shape: `config.Client.ImageOverride bool`. Config
  `registries []string`, matched against the image's registry host
  (`docker.io` normalised). `store.Sandbox.Image *WorkloadImage {URI string,
  Entrypoint []string}`, in column `image jsonb`. nil means the runtime's
  image.
- [ ] Change:
  - API: `image.uri` different from the runtime's, or any `entrypoint`, needs the flag (else 403).
  - A registry outside the list, or `image.auth`, gets 400.
  - `Render` with an override builds a new workload container from scratch: the image, `command` = entrypoint, `args` cleared (no image CMD leak).
  - The service layer stays: execd (sidecar or injected, as the runtime says), the snapshot volume mount, labels, credential env, proxy env.
  - Template env, mounts and the template's other containers (sidecars) are dropped.
  - The engine skips the warm pool for such a sandbox. Resume renders from `sb.Image` and rechecks the allowlist. If the image is no longer allowed, the resume fails with a clear reason.
- [ ] Result: a flagged client runs `python:3.12` with `python -m http.server`. A
  pause and resume run the same image.
- [ ] Unit: render golden test (only service layer kept, args empty),
  registry matcher, flag and 400 cases, warm pool not used.
- [ ] Live: kind, an override create, `execd` command works, pause, resume, the
  image is unchanged, and the snapshot files are back.
- [ ] Perf: create latency for an override is a cold start. Report the
  number against a cold create of the runtime's image. It fails if it is
  slower by more than the image pull.
- [ ] Review gate: operator review before merge.

## Callers

- sandbox-manager: its runtime's `no_proxy` must list the manager. Otherwise the
  daemon's calls go to the proxy and are denied. Check this in kind with
  `test/e2e` plus the multica pod before PR1d merges.
- OMA: the same for the OMA control plane and git gateway (`test/oma/run.sh`).
- Neither caller's code changes.

## Unproven

- That every tool in the workload honours `HTTPS_PROXY`. Tools that ignore it
  just fail closed under PR1d, which is safe but may surprise callers.
- The NetworkPolicy subset check covers the shapes listed in PR1d's unit test,
  not every NetworkPolicy shape. Unknown shapes count as "allows more"
  (fail closed).

## Dev cluster

This work has its own kind cluster, `sandbox-egress` (node image
`kindest/node:v1.34.0`, as `sandbox-dev`; default kindnet, which enforces
NetworkPolicy, checked with a deny-all probe). Never touch `sandbox-dev`.
Its kubeconfig is a separate file, so the shared default context is never
switched: run every command with
`export PATH=$HOME/go/bin:$PATH KUBECONFIG=$HOME/.kube/kind-sandbox-egress.yaml KIND_CLUSTER=sandbox-egress`.
With `KIND_CLUSTER` set, `deploy/dev/up.sh`, `doctor.sh`, `api.sh`,
`test/e2e/run.sh`, `test/sdk/run.sh` and `test/oma/run.sh` use the secrets
in `deploy/dev/.state-sandbox-egress` (sandbox-dev keeps `.state`). The API
is the node's port 30890 (`kubectl get nodes -o wide`). The suites still
port-forward the gateway to host port 18091, the port sandbox-dev's suites
also use, so do not run them while another session runs its suites. `up.sh` also
retags the shared local images `sandbox-service:dev` and `sandbox-execd:dev`.
Recreate it with `kind create cluster --name sandbox-egress --image kindest/node:v1.34.0 --kubeconfig $KUBECONFIG`
and then `deploy/dev/up.sh`. `TestResolve` in `test/e2e` needs the multica
sandbox image in the cluster: `kind load docker-image multica-sandbox-pod:kube-fake --name sandbox-egress`.

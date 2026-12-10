# Kind proof: the strict bundle's NetworkPolicies (deploy/strict)

Date: 2026-12-10, local kind cluster `sandbox-dev`, Kubernetes v1.34.0,
CNI kindnetd `docker.io/kindest/kindnetd:v20250512-df8de77b`, which
enforces NetworkPolicy (the control run below shows it).

## What ran

The NetworkPolicies alone, without the service: throwaway namespaces with
busybox pods standing in for each party, deleted afterwards.

- `sc-svc/fake-service` (label `app.kubernetes.io/name: sandbox-service`):
  the service's pods. `sc-svc/not-service`: another pod there.
- `sc-gw/gateway` (label `app.kubernetes.io/name: llm-gateway`, httpd :8080):
  the designated gateway, in-cluster variant of `egress-gateway.yaml`.
- `sc-store/store` (httpd :9000): the object store.
- `sc-other/other` (httpd :8080): any other cluster service.
- `sc-sbx/sandbox` (labels managed-by, `runtime: strict`, `instance: check`;
  httpd on :44772 and :8000): a strict sandbox pod.

The bundle, applied to `sc-sbx`:

```sh
EGRESS_PROXY=none INGRESS_PORTS=44772 OBJECT_STORE_NAMESPACE=sc-store \
RUNTIME_EGRESS=strict=gw.yaml INSTANCE=check \
  sh deploy/namespace/render.sh sc-sbx sc-svc | kubectl apply -f -
```

with `gw.yaml`:

```yaml
- to:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: sc-gw}}
      podSelector: {matchLabels: {app.kubernetes.io/name: llm-gateway}}
  ports: [{port: 8080, protocol: TCP}]
```

`kubectl apply --dry-run=server` accepted it (Role, RoleBinding, anchor
Deployment, `sandbox-service-sandboxes`, `sandbox-service-egress-strict`).
Each check is `wget -q -T 3` from the pod named, by pod IP (names for the
internet).

## Results

```
== egress from the sandbox pod (sc-sbx/sandbox)
gateway sc-gw/gateway:8080 (infra_egress): REACHED
object store sc-store/store:9000: REACHED
other cluster service sc-other/other:8080: BLOCKED
gateway on another port :8081: BLOCKED
Kubernetes API 10.96.0.1:443: BLOCKED (false: wget failed on the certificate, not the connection; it is reachable through the own-node exception, see kind-strict-full.md)
internet 1.1.1.1:80: BLOCKED
internet example.com:80: BLOCKED
cluster DNS (nslookup kubernetes.default): ANSWERED
DNS for an internet name (nslookup example.com): ANSWERED (the DNS limit)
== ingress to the sandbox pod
service pod -> execd port 44772: REACHED
service pod -> undeclared port 8000: BLOCKED
non-service pod in the service namespace -> 44772: BLOCKED
pod in another namespace -> 44772: BLOCKED
== control: the same pods with the NetworkPolicies deleted
other cluster service sc-other/other:8080: REACHED
service pod -> port 8000: REACHED
non-service pod -> 44772: REACHED
```

The control run deletes the two NetworkPolicies and repeats three of the
blocked checks: they now reach, so the blocks above are the policies', not
the network's. `gateway on another port :8081` has no listener behind it and
proves nothing on its own; the port restriction is shown by
`undeclared port 8000` on the ingress side.

DNS answers for an internet name: the known DNS limit
(deploy/strict/README.md).

## Not covered here

- The service itself with the strict config (no `egress_proxy`,
  `network_policy` on): covered by unit tests (`internal/config`
  `TestInfraEgressAndNetworkPolicy`, `TestExamples`; `internal/netpol`
  `TestBaseWithoutProxy`; `deploy/namespace` `TestStrictPassesTheCheck`), not
  by a kind run.
- An external gateway by `ipBlock`.

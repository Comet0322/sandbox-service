# Kind proof: sandboxes reach the internet only through the egress proxy

Date: 2026-12-09, local kind cluster `sandbox-egress` (kindnet enforces
NetworkPolicy). `sandbox-dev` was not touched.

## Versions

- sandbox-service beb5ec1 (branch `egress-and-image`, on v0.3.0): PR0
  02f2cec, PR1a 98dcd3c, PR1b e14b857, PR1c 3f6ff90, dev wiring acff1a0,
  PR1d beb5ec1.
- Images built by `deploy/dev/up.sh` from beb5ec1: `sandbox-service:dev`
  228ce73bbd83, `egress-proxy:dev` d3b250e243b0, `sandbox-execd:dev`
  f43fb7038efd.
- kind v0.30.0, node `kindest/node:v1.34.0`, Go 1.27.4.
- Every command ran with
  `KUBECONFIG=$HOME/.kube/kind-sandbox-egress.yaml KIND_CLUSTER=sandbox-egress`.

The policy `sandbox-service-egress-generic` (acff1a0's temporary direct
internet for generic pods) was deleted from sbx-a and sbx-b by hand first,
because `kubectl apply` does not prune. Then `deploy/dev/up.sh` re-rendered
sbx-a and sbx-b and rolled out the build.

## Policies after the render

```
sbx-a/sandbox-service-egress-multica
sbx-a/sandbox-service-egress-oma
sbx-a/sandbox-service-sandboxes
sbx-b/sandbox-service-egress-multica
sbx-b/sandbox-service-egress-oma
sbx-b/sandbox-service-sandboxes
```

`GET :9090/v1/admin/health` afterwards:

```
{"namespaces":[{"namespace":"sbx-a","healthy":true},{"namespace":"sbx-b","healthy":true},{"namespace":"sbx-c","healthy":false,"reason":"the service cannot list pods in sbx-c: check its RoleBinding there"}],"runtimes":[{"runtime":"generic","healthy":true},{"runtime":"generic-cold","healthy":true},{"runtime":"multica","healthy":true},{"runtime":"oma","healthy":true}]}
```

sbx-c has no RoleBinding on purpose. The first deploy marked `generic`
unhealthy because sbx-c's NetworkPolicies could not be listed. The check
now skips a namespace whose pods are not watched, since no pod goes there.
That fix is part of beb5ec1.

## PR1d: direct egress closed, the proxy open

A generic sandbox with `networkPolicy` allowing `example.com`, pod
`sbx-a/dev-b0c6d7a5f2`. busybox has no curl, so an ephemeral container
(`kubectl debug --profile=restricted --image=curlimages/curl:8.11.1`) ran
it. That container shares the pod's network namespace and labels, so the
same NetworkPolicies apply. The proxy URL with the pod's token was piped
from the workload container's `HTTPS_PROXY`, never on a command line.

```
== 08:06:35 direct https://example.com (--noproxy '*')
000
curl: (28) Connection timed out after 10002 milliseconds
== 08:06:45 direct to an internet IP (1.1.1.1:443)
000
curl: (28) Connection timed out after 10002 milliseconds
== 08:06:55 via proxy https://example.com (allowed)
200
== 08:06:55 via proxy https://www.iana.org (not allowed)
curl: (56) CONNECT tunnel failed, response 403
== 08:06:55 DNS still answers (the documented exfiltration path)
Address:	10.96.0.10:53
Address: 2606:4700:10::6814:179a
== 08:06:55 object store (MinIO) direct, in NO_PROXY
200
```

Infra stays direct: `TestResolve` in `test/e2e` (below) passes. In it, a
multica pod fetches the model gateway's stand-in and an oma pod cannot.

## PR1d: a wider policy makes the runtime unhealthy, and deleting it heals

The script applies an allow-all egress policy in sbx-a and creates every
0.5 s as client e2e (runtime generic, namespaces sbx-c, sbx-a, sbx-b).
Then it deletes the policy and creates again (UTC):

```
08:07:08.449 create -> 202 {"id":"sbx62ad055c565bb2508dc4d579"}
08:07:08.456 networkpolicy.networking.k8s.io/test-allow-all-egress created
08:07:08.626 create -> 503 {"code":"RUNTIME_UNHEALTHY","message":"runtime generic is unhealthy: NetworkPolicy sbx-a/test-allow-all-egress: egress rule 1 reaches more than DNS, the object store, the egress proxy and the runtime's infra_egress"}
503 after .132 s
08:07:08.649 health:
[{"runtime":"generic","healthy":false,"reason":"NetworkPolicy sbx-a/test-allow-all-egress: egress rule 1 reaches more than DNS, the object store, the egress proxy and the runtime's infra_egress"},{"runtime":"generic-cold","healthy":true},{"runtime":"multica","healthy":false,"reason":"NetworkPolicy sbx-a/test-allow-all-egress: egress rule 1 reaches more than DNS, the object store, the egress proxy and the runtime's infra_egress"},{"runtime":"oma","healthy":true}]
08:07:08.833 networkpolicy.networking.k8s.io "test-allow-all-egress" deleted from sbx-a namespace
08:07:08.947 create -> 202 {"id":"sbxbcaa664ecc7482fb54bcc483"}
202 after .078 s
08:07:08.963 health:
[{"runtime":"generic","healthy":true},{"runtime":"generic-cold","healthy":true},{"runtime":"multica","healthy":true},{"runtime":"oma","healthy":true}]
```

`generic-cold` and `oma` run only in sbx-b and stay healthy. A create is
202, as for every create of this API (the sandbox starts asynchronously).
Both test sandboxes were deleted (204).

## PR0 to PR1c, rerun on the same build

```
== PR0 08:16:16 create with entrypoint [sleep,1]
{"code":"INVALID_REQUEST","message":"entrypoint [\"sleep\" \"1\"] is not the entrypoint of runtime generic ([\"sh\" \"-c\" \"mkdir -p /home/work/www && exec httpd -f -p 8000 -h /home/work/www\"])"}  HTTP 400
== PR1a 08:16:16 generic-cold (max_domains 1), two domains
{"code":"INVALID_REQUEST","message":"networkPolicy names 2 domains; this runtime allows 1"}  HTTP 400
== PR1a 08:16:16 generic (max_domains 2), two domains: HTTP 202, then GET
{"id":"sbx84b6ac9a375f439506da69da","state":"Running","networkPolicy":{"defaultAction":"deny","egress":[{"action":"allow","target":"example.com"},{"action":"allow","target":"*.iana.org"}]}}
== PR1b 08:16:17 env of sbx-a/dev-8580e2305e (token redacted)
http://sandbox:sbe_<redacted>@egress-proxy.sandbox-system.svc:3128
localhost,127.0.0.1,::1,.svc,.cluster.local,10.96.0.0/12,10.244.0.0/16,minio.sandbox-system.svc
== PR1b 08:16:17 resolve by token, from the pod's address 10.244.0.6
{"sandboxId":"sbx84b6ac9a375f439506da69da","client":"e2e","runtime":"generic","serviceAccount":"default","namespace":"sbx-a","pod":"dev-8580e2305e","metadata":{},"generation":1,"state":"Running","egress":{"domains":["example.com","*.iana.org"]}}  HTTP 200
== PR1b 08:16:17 the same token from another address
{"code":"NOT_FOUND","message":"no running sandbox has this token and address"}  HTTP 404
== PR1b 08:16:17 a forged token
{"code":"NOT_FOUND","message":"no running sandbox has this token and address"}  HTTP 404
== PR1c 08:16:17 pause, resume; the old token
paused 08:16:19
running 08:16:22
new pod sbx-a/dev-b93f1f74d1
{"code":"NOT_FOUND","message":"no running sandbox has this token and address"}  HTTP 404
== PR1c 08:16:22 the new pod's token
{"sandboxId":"sbx84b6ac9a375f439506da69da", ... "pod":"dev-b93f1f74d1", ... "generation":2,"state":"Running","egress":{"domains":["example.com","*.iana.org"]}}  HTTP 200
```

Resolve ran as the egress proxy's own client (`egress-proxy`), with
`POST /v1/resolve {"proxyToken","sourceIp"}`. The PR1c proxy decisions
(200 for an allowed domain, 403 for another) are in the PR1d section above.

## Suites

- `test/e2e/run.sh`: 12 of 13 pass (4 m 53 s), `TestResolve` included.
  `TestDeleteDuringOperations` failed once in the full run and once in 3
  runs alone. A delete sent 6 ms after the create terminates the sandbox
  while its warm pod is already claimed. The pod is then left to the
  orphan sweep, 2 minutes after the pod's own creation (`orphanGrace`).
  The test waits 90 s, so it passes only when the claimed warm pod is old
  enough. Earlier evidence shows the same slow path: it passed at 80 to 81
  s (`kind-v0.1.0.md`, `kind-execd-security-fork.md`). The egress change
  does not touch it (inferred, not bisected).
- `test/sdk/run.sh`: Python SDK contract (kind) PASS, `TestGoSDKContract`
  PASS.
- Unit: `gofmt -l .` empty, `go vet ./...`, `go test -race -count=1 ./...`
  with a throwaway Postgres (164 passed), `test/sdk/fake.sh` PASS.

## Not proven here

- The PR1b resolve p99 and PR1c CONNECT latency budgets: not measured in
  this run.
- `test/oma/run.sh` (OMA's adapter): not run. oma's infra host is now in its
  `no_proxy`.
- A Multica task end to end (manager to daemon through `no_proxy`): only
  `TestResolve`'s multica-to-model-gateway fetch covers infra.

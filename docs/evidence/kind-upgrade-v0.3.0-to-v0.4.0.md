# Kind proof: upgrade from v0.3.0 to v0.4.0 with existing data

Date: 2026-12-09, local kind cluster **`sandbox-egress`** (kindnet enforces
NetworkPolicy). Every command ran with
`KUBECONFIG=$HOME/.kube/kind-sandbox-egress.yaml KIND_CLUSTER=sandbox-egress`.
`sandbox-dev` was not touched; `down.sh` ran only on `sandbox-egress`.

## Versions

- From: v0.3.0 (`387d994`), built from the tag in a scratch worktree by its
  own `deploy/dev/up.sh`: `sandbox-service:dev` 4e410155808a,
  `sandbox-execd:dev` f43fb7038efd.
- To: branch `egress-and-image` at `5da8bc4` (the code of v0.4.0; later
  commits are docs only), by its `deploy/dev/up.sh`: `sandbox-service:dev`
  a3db577c1f1c, `sandbox-execd:dev` f43fb7038efd, `egress-proxy:dev`
  7b2058a1214b.
- kind node `kindest/node:v1.34.0`, Go 1.27.4.

## Before: v0.3.0 with data

`deploy/dev/down.sh` (sandbox-egress), then v0.3.0's `up.sh`: migrations
up to 0004, runtime set version 1 in format 1, no egress proxy, the v0.3.0
Role (pods, the anchor Deployment). As client `e2e`, runtime `generic`:

```
RUN=sbxb71750d343d3ae3d4aedfdf4 PAU=sbx710c7536ff705b8d3ede7fe3
states Running Running
RUN: run-proof-1796816111 written to /home/work/proof.txt, www/index.html
PAU: paused-proof-1796816112 and www/index.html written, then pause -> Paused (its snapshot in MinIO)
list: [{"id":"sbx710c7536ff705b8d3ede7fe3","state":"Paused"},{"id":"sbxb71750d343d3ae3d4aedfdf4","state":"Running"}]
RUN port 8000 through the gateway: run-www-ok  HTTP 200
db: goose version 4; runtime_sets (version|format): 1|1
```

## The rollout

HEAD's `deploy/dev/up.sh`, the documented path: it re-renders sbx-a and
sbx-b with v0.4.0's `render.sh` first (the Role gains NetworkPolicies, the
sandboxes policy gains the proxy), applies the overlay (the egress proxy's
first install, runtimes_version 4, format 2) and rolls control and the
gateway (RollingUpdate, maxSurge 1, maxUnavailable 0). The policy names
are the same at both versions, so the render replaced them in place.

During it, the v0.3.0 replicas' `GET :9090/v1/admin/runtimes`, polled every
second (first and last change per pod):

```
11:35:36.937 sandbox-service-654dfbddc9-5t8gk {"version":1,"format":1,"digest":"5f0d55ed...","newest":1}
11:35:36.994 sandbox-service-654dfbddc9-92hn7 {"version":1,"format":1,"digest":"5f0d55ed...","newest":1}
11:36:21.807 sandbox-service-654dfbddc9-5t8gk {"version":1,"format":1,...,"behind":"version 4 is in format 2; this build reads format 1 at most","newest":4}
11:36:21.852 sandbox-service-654dfbddc9-92hn7 {"version":1,"format":1,...,"behind":"version 4 is in format 2; this build reads format 1 at most","newest":4}
```

Their logs:

```
5t8gk 11:36:21.598 WARN runtime set behind: this replica leaves warm pools to others  reason="version 4 is in format 2; this build reads format 1 at most"
92hn7 11:36:21.395 WARN runtime set behind: this replica leaves warm pools to others  (same reason)
gateway 4xl79 11:36:23.336 WARN runtime set behind ... (same reason)
```

Every pod the v0.3.0 replicas logged as created (audit) was created before
the rollout began (last one 11:35:12; the rollout started 11:35:38).
Managed pods afterwards, with whether the workload has `HTTPS_PROXY`:

```
11:34:41  sbx-a/dev-677039b3b5  generic  NO-proxy-env  Running   <- RUN's pod, from v0.3.0, left alone
11:36:31  sbx-a/dev-2f7640d9e0  generic  proxy-env     Running
11:36:31  sbx-a/dev-96c4da9ff1  multica  proxy-env     Running
11:36:31  sbx-a/dev-f98619419d  generic  proxy-env     Running
11:36:31  sbx-b/dev-768198372e  oma      proxy-env     Running
```

`watch-pods.sh` over the rollout: generic peak 5 (max 10), multica and oma
peak 2, distinct 2 each: every warm pod replaced once.

**Not shown, inferred from v0.3.0's code**: a v0.3.0 replica that is
`behind` "keeps serving on the set it runs" (`internal/runtimes` at
v0.3.0). A create or resume it serves during the rollout gets a pod
without proxy env. This run sent none during the window. Such a pod fails
closed: the re-rendered policies give it DNS, the object store, the proxy
and its runtime's infra only, so it reaches no internet until its next
resume. CHANGELOG and DEPLOYMENT.md say so; `Recreate` avoids the window.

## After: v0.4.0 on the same data

```
deployments: egress-proxy 2/2, sandbox-gateway 2/2, sandbox-service 2/2
db: goose version 6; runtime_sets 1|1, 4|2
sandboxes (id|state|egress_domains|image):
  sbx710c7536ff705b8d3ede7fe3|Paused|[]|
  sbxb71750d343d3ae3d4aedfdf4|Running|[]|
Role sbx-a: pods [create delete get list watch]; deployments [get]; networking.k8s.io networkpolicies [get list watch]
health: sbx-a, sbx-b healthy (sbx-c has no RoleBinding on purpose); runtimes generic, generic-cold, multica, oma healthy
every control and gateway replica: {"version":4,"format":2,"digest":"05cdb557...","newest":4}
list: [{"id":"sbx710c7536ff705b8d3ede7fe3","state":"Paused"},{"id":"sbxb71750d343d3ae3d4aedfdf4","state":"Running"}]
```

The running sandbox, through the new gateway:

```
command: cat /home/work/proof.txt -> run-proof-1796816111   (GATEWAY HTTP 200)
port 8000: run-www-ok  HTTP 200
```

The paused one resumed:

```
resume HTTP 202; Running after 4s; generation 2; networkPolicy null
cat proof.txt www/index.html -> paused-proof-1796816112, www-ok
pod sbx-b/dev-2dd79e535b workload env: [SANDBOX_CREDENTIAL, HTTP_PROXY, HTTPS_PROXY, http_proxy, https_proxy, NO_PROXY, no_proxy]
RUN's pod sbx-a/dev-677039b3b5 workload env: [SANDBOX_CREDENTIAL]  (until its next resume)
```

Both were deleted afterwards (204, 204).

## Warm pools and rollout (features/warm-pool-and-rollout.md)

On the upgraded environment, RUN and PAU still bound (2 generic pods).
`watch-pods.sh` per step; every replica's `/v1/admin/runtimes` after it.

| Step | Change | Result |
|------|--------|--------|
| warm | generic `warm: 3`, version 5 | generic distinct 5 = 4 before + 1, peak 5, 0 terminating; multica, oma 1 distinct; all 4 replicas version 5; `runtime set stored` once (zxqvv), `in use` on each |
| template | env `DRILL=template-1` in generic-pod.yaml, version 6 | generic distinct 8 (the 3 warm replaced), peak 8 (max 10), at most 1 terminating in any sample; all on 6 |
| same version | `warm: 3` with version 7 already stored with other content | `up.sh` timed out (exit 1); the new control pod CrashLoopBackOff, log below; the two old pods kept serving, `doctor.sh` ok (API 200, sbx-a and sbx-b healthy) |
| rollback | committed content, version 7 | generic distinct 7, at most 1 terminating; all on 7, digest 05cdb557 (the same as version 4) |
| refill | one create | a new generic pod 4 s later (11:51:19); peak 5 |

```
{"level":"ERROR","msg":"sandbox-service stopped","error":"runtimes_version is already stored with other content: version 7 was stored by sandbox-service-5dfdb77496-jsqd4 at 2026-12-09T11:48:42Z with digest 05cdb5570283, this config.yaml has e51b9d523d16; raise runtimes_version to store this content (a rollback is the old content with a new version)"}
```

The committed config (version 4 < stored 7, same content) then rolled
cleanly: every replica on version 7, digest 05cdb557. The upgrade-from-
v0.1.0 and upgrade-guard recipes were not rerun: v0.4.0 changes neither
the strategy nor migration 0004's guard.

## Final suites

RELEASE.md step 2 at `a38c0bd` (code of v0.4.0; the commit after it adds
this file only), on **`sandbox-egress`**, after `deploy/dev/up.sh` (exit 0;
`doctor.sh` right after it got `000` from the node port once, then passed,
11 checks ok):

```
test/e2e/run.sh   13 of 13 --- PASS, ok .../test/e2e 202.233s (TestDeleteDuringOperations 2.90s, TestResolve 15.45s)
test/sdk/run.sh   PASS python SDK contract (kind); --- PASS: TestGoSDKContract; ok .../test/sdk/go 7.061s
OMA_REPO=.../open-managed-agents (9b9801d2) test/oma/run.sh
                  Test Files 2 passed (2); Tests 2 passed | 2 skipped (4)
```

sandbox-manager's smoke, its worktree on branch `v0.2.0-sandbox-service`
(`80f67f8`, unchanged), as the previous run did: `E2E_SANDBOX_SERVICE_URL`
the node port 30890 with the `manager` client's key, the Multica backend
on the node's 30080, `E2E_ADMIN_KUBECONFIG` the sandbox-egress kubeconfig
and `E2E_ADMIN_CONTEXT=kind-sandbox-egress` (so it never falls back to
sandbox-dev):

```
PASS: tasks: pool task ran on sbx3e5d11734b1da72d68f5ab1a, clean task on sbxf9f290fd41a57ce3644397a0; both completed
PASS: privacy: none of 5 pod names or 4 pod IPs appear in 7090 bytes of Multica's runtimes, issues, comments, task runs and messages; agents saw the hostname 'sandbox'
== smoke passed
teardown: deleted 4 sandboxes in the sandbox service, archived 2 agents, dropped database, no pods left
```

## Code checks and security scan (RELEASE.md steps 1 and 3)

At `5da8bc4`: `gofmt -l .` empty; `go vet ./...` and
`go vet -tags e2e ./test/...` clean; `go test -race -v ./...` with
postgres:16 exit 0, 182 `--- PASS`, 0 `--- FAIL`, 0 lines
`SANDBOX_TEST_POSTGRES not set`; `test/sdk/fake.sh` PASS (Python and Go).

`scan.sh . --branch egress-and-image`: OSV, Gitleaks (tree and history),
YARA, ClamAV, Semgrep clean; credscan clean after `26880d5` (13 names
like `token` in the proxy token code, renamed); Trivy LOW misconfig 7 (the
new one is `egress-proxy.yaml` KSV-0110, no namespace in the manifest, as
control and gateway: the overlay sets it). govulncheck: no vulnerabilities
(root and `test/sdk/go`). gosec: 9, the six of v0.1.0 plus three for
triage: G704 (2) in `internal/egressproxy/resolve.go` (the request goes to
`-resolve-url`, an operator's flag, not to anything a sandbox sends) and
G304 in `cmd/egress-proxy/main.go` (`-resolver-key-file`, an operator's
flag; the same as config.go's two). `5da8bc4` fixed G115 (2) and G104 (9).

## Cleanup

Test sandboxes deleted (204), port-forwards and log streams stopped, the
v0.3.0 scratch worktree removed. The environment stays up on sandbox-egress
with no sandboxes.

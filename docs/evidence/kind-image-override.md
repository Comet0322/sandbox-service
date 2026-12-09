# Kind proof: image and entrypoint override (PR2b)

Date: 2026-12-09, local kind cluster `sandbox-egress` (kindnet enforces
NetworkPolicy, PR1d's egress policies in place). `sandbox-dev` was not
touched.

## Versions

- sandbox-service f5b9c95 (branch `egress-and-image`, PR2b on PR1d's
  da7c08b).
- Images from `deploy/dev/up.sh` at f5b9c95: `sandbox-service:dev`
  f639df0b4922, `sandbox-execd:dev` f43fb7038efd. `python:3.12-alpine`
  12ac3d9505bf, put on the node with `kind load docker-image` (the pod's
  `imagePullPolicy` is unset, so Kubernetes defaults a tag that is not
  `latest` to `IfNotPresent`: the loaded image is used, no pull).
- Dev config: `registries: [docker.io]`, client `e2e-other` has
  `image_override: true`, client `e2e` does not.
- Every command ran with
  `KUBECONFIG=$HOME/.kube/kind-sandbox-egress.yaml KIND_CLUSTER=sandbox-egress`,
  API at the node's port 30890, gateway port-forwarded to 18091. The
  script: `curl` and `jq` against the API, execd's `/command` through the
  gateway as `test/e2e` does.

## Refusals

```
== non-flagged (e2e)
{"code":"FORBIDDEN","message":"image python:3.12-alpine is not the image of runtime generic (busybox:1.37.0), and this client may not override it"}
 HTTP 403
== registry not allowed (e2e-other)
{"code":"INVALID_REQUEST","message":"image quay.io/x/y:1: registry quay.io is not allowed (registries: docker.io)"}
 HTTP 400
```

## Create, run, pause, resume

Runtime `generic` (warm 2, ports `8000`, execd as a sidecar). Body:
`{"image":{"uri":"python:3.12-alpine"},"entrypoint":["python","-m","http.server","8000"]}`.

```
{"id":"sbx9b7dfa314062bf10ce8e5cf4","image":{"uri":"python:3.12-alpine"},"entrypoint":["python","-m","http.server","8000"],"status":"Pending"}
running after 1.631361402s
{"image":{"uri":"python:3.12-alpine"},"entrypoint":["python","-m","http.server","8000"],"state":"Running","ns":"sbx-a"}
```

The two warm pods (`dev-1acd209f79`, `dev-3d6814b46c`) stayed warm; the
sandbox got a new pod `dev-46e3968046`:

```
{"containers":[{"name":"work","image":"python:3.12-alpine","command":["python","-m","http.server","8000"],"args":null,
  "env":["SANDBOX_CREDENTIAL","HTTP_PROXY","HTTPS_PROXY","http_proxy","https_proxy","NO_PROXY","no_proxy"],
  "mounts":["/tmp","/home/work"],"imagePullPolicy":"IfNotPresent"},
 {"name":"execd","image":"sandbox-execd:dev","command":null,"args":["--init-auth","--port","44772"],"env":["EXECD_ACCESS_TOKEN"],
  "mounts":["/tmp","/home/work"],"imagePullPolicy":"Never"}],
 "init":[],"volumes":["home","workload-tmp","sandbox-execd-tmp"]}
```

The template's workload (busybox, `workingDir`, its own command) is gone;
only the credential and proxy env remain.

A command through execd (the sidecar: `generic` runs clients' commands in
execd's container, which shares the snapshot volume), writing the file:

```
"text":"uid=1001 gid=1001 groups=1001\n"
"text":"proof-1796805768\n"
```

The workload itself, through the gateway's port 8000 and in the container:

```
HTTP/1.1 200 OK
Server: SimpleHTTP/0.6 Python/3.12.16
$ kubectl exec ... -c work -- python -V
Python 3.12.16
HTTPS_PROXY=http://sandbox:<token>@egress-proxy.sandbox-system.svc:3128
NO_PROXY=localhost,127.0.0.1,::1,.svc,.cluster.local,10.96.0.0/12,10.244.0.0/16,minio.sandbox-system.svc
```

Pause and resume:

```
pause HTTP 202
Paused
resume HTTP 202
Running
{"image":{"uri":"python:3.12-alpine"},"entrypoint":["python","-m","http.server","8000"],"state":"Running","gen":"2"}
== file back
"text":"proof-1796805768\n"
```

The new pod `dev-434485ae04`: same image and command, the restore init
container only, no template sidecar or env:

```
{"containers":[{"name":"work","image":"python:3.12-alpine","command":["python","-m","http.server","8000"],"args":null,
  "env":["SANDBOX_CREDENTIAL","HTTP_PROXY","HTTPS_PROXY","http_proxy","https_proxy","NO_PROXY","no_proxy"]},
 {"name":"execd","image":"sandbox-execd:dev","command":null,"args":["--init-auth","--port","44772"],"env":["EXECD_ACCESS_TOKEN"]}],
 "init":["restore"],"volumes":["home","workload-tmp","sandbox-execd-tmp"]}
```

The sandbox was deleted (204).

## Create-to-Running latency

Method: `POST /sandboxes`, then `GET` every 200 ms until Running, wall
clock from before the POST; delete, 4 s pause, alternate. Override: client
`e2e-other`, runtime `generic`, `python:3.12-alpine` on the node. Cold:
client `e2e`, runtime `generic-cold` (warm 0), `busybox:1.37.0` on the
node. Both make a new pod every time.

| run | override ms | cold ms |
|-----|-------------|---------|
| 1 | 1581 | 2222 |
| 2 | 3180 | 3129 |
| 3 | 1599 | 2241 |
| 4 | 2239 | 1621 |
| 5 | 2182 | 2200 |
| p50 | **2182** | **2200** |

The override is not slower (bar: 2 s). Both are the same work: schedule a
pod, start two containers from images already on the node, wait for
execd's readiness probe (period 2 s, which makes the 1.6 / 2.2 / 3.1 s
steps), bind. The poll adds up to 200 ms. Neither pulls, so this does not
measure a pull: a registry pull adds its own time on top of an override.

## Suites at f5b9c95

- `test/e2e/run.sh`: `ok .../test/e2e 278.869s`, `TestCreateValidation`
  included (an unflagged client's other image is now 403),
  `TestDeleteDuringOperations` passed (79.85s) this run.
- `test/sdk/run.sh`: `PASS python SDK contract (kind)`,
  `ok .../test/sdk/go 6.074s`.

## Not shown live

- A resume refused because the registry left the allowlist (needs a
  config change and a restart of control): proven by
  `TestOverrideSkipsTheWarmPool` (engine, Postgres), which ends Paused with
  `IMAGE_NOT_ALLOWED`.
- An override on a runtime with `execd: workload`: proven by the render
  test `TestRenderOverrideInjectedExecd` only.

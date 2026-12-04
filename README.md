# sandbox-service

Lends sandboxes on Kubernetes to any caller, with only namespace-level
permissions on pods: no CRDs, no RuntimeClass, nothing cluster-wide, and
Pod Security `restricted`.

- **OpenSandbox-compatible API.** The lifecycle API follows OpenSandbox's
  spec (create, get, list, delete, pause, resume, renew, endpoints,
  snapshots), and every sandbox runs OpenSandbox's execd, built from a
  security fork that only carries scanner fixes. OMA's OpenSandbox adapter
  works against it as is for harnesses that run on the
  OMA host (the default `pi`); a harness inside the sandbox (Claude Code
  through `acp-sandbox`) needs the adapter's managed launch, which upstream
  lacks (see the spec's open questions).
- **Runtimes in YAML.** The operator defines each kind of sandbox: a pod
  template, the namespaces it may use, its warm pool, ports, which files a
  snapshot keeps, and where execd runs (beside the workload, or as its init).
- **Pause and resume.** A pause archives the declared files to S3-compatible
  storage (MinIO) and deletes the pod; a resume starts a new pod that
  unpacks them, with the same sandbox ID. Snapshots can also be taken on
  request and new sandboxes created from them.
- **Idle auto-pause and wake on access**, for plain pods.
- **Several namespaces**, filled in order, each with its own health.
- **Identity by address.** A gateway in front of git or other services can
  ask which sandbox a caller's pod address belongs to (`GET /v1/resolve`),
  so sandboxes need no credential of their own.
- **Highly available**: control and gateway roles, two replicas each, all
  state in Postgres.

Versions and what each one changes: [CHANGELOG.md](CHANGELOG.md). Deploy
with [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md); the design is
[.scratch/v1/spec.md](.scratch/v1/spec.md), and the decisions since are in
[docs/adr/](docs/adr/).

## Try it in kind

```bash
deploy/dev/up.sh          # images, Postgres, MinIO, the service, three sandbox namespaces
test/e2e/run.sh           # end-to-end tests against it
OMA_REPO=/path/to/open-managed-agents test/oma/run.sh   # OMA's adapter against it
deploy/dev/down.sh
```

`up.sh` needs `docker`, `kubectl` and `kind` (or `KIND` naming a stand-in
that can load images) and a kind cluster (`KIND_CLUSTER`, default
`sandbox-dev`).

## Layout

| Path | What |
| --- | --- |
| `cmd/sandbox-service` | the binary; `-role control`, `gateway` or `all` |
| `internal/api` | the lifecycle API (OpenSandbox's `/v1`) |
| `internal/gateway` | forwarding into sandboxes, route tokens, activity, wake |
| `internal/engine` | warm pools, create, pause, resume, stop, snapshots, sweeps |
| `internal/kube` | pods: rendering, watch, failure classification |
| `internal/store` | Postgres record and migrations |
| `internal/config` | configuration and runtime template checks |
| `deploy/` | manifests, namespace bundle, examples, kind environment |
| `test/e2e`, `test/oma` | end-to-end tests, OMA acceptance |

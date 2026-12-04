---
name: verify-sandbox-service
description: Prove a sandbox-service change on the real thing, the service with Postgres, MinIO and real sandbox pods in the local kind cluster sandbox-dev, driven through its lifecycle API, its gateway and OMA's OpenSandbox adapter. Use before calling a change done, before a release (docs/RELEASE.md step 2), to pick which check a change needs, or when the kind deployment looks wrong.
---

# Verify sandbox-service in kind

The surface is an HTTP API (OpenSandbox's lifecycle `/v1`, on the control
Deployment), a gateway into sandboxes (execd and declared ports), an admin
listener (`:9090`: inventory, metrics) and the pods it creates. Everything
runs in the kind cluster `sandbox-dev`: namespace `sandbox-system` (the
service, Postgres, MinIO), `sbx-a`, `sbx-b`, `sbx-c` (sandbox pods; `sbx-c`
has no RoleBinding on purpose) and `sandbox-dev-llm` (the model gateway's
stand-in).

Commands below run from the repository root. Helpers live in
`.claude/skills/verify-sandbox-service/scripts/` (`$V` below).

```bash
V=.claude/skills/verify-sandbox-service/scripts
OUT=/tmp/verify-sandbox-service/$(date +%Y%m%dT%H%M%S)-$(git rev-parse --short HEAD); mkdir -p "$OUT"
```

## Before anything: the cluster is shared

```bash
kubectl config current-context        # kind-sandbox-dev
kubectl get pods -A
```

Namespace `multica-sandbox` belongs to someone else's Multica environment:
never touch it. If pods of anyone else run in `sandbox-system`, `sbx-*` or
`sandbox-dev-llm` (another checkout's `up.sh`: `doctor.sh` says "cluster
secrets are not this checkout's"), stop and ask; one environment at a time,
and it cannot run twice side by side (fixed namespaces and node port 30890).

## Launch

```bash
deploy/dev/up.sh 2>&1 | tee "$OUT/up.txt"
```

It builds `sandbox-service:dev` and `sandbox-execd:dev` from this checkout,
loads them into kind, creates the namespaces, renders the namespace bundles
(`RUNTIME_EGRESS`, `INSTANCE=dev`), the LLM stand-in, secrets in
`deploy/dev/.state` (kept across runs, gitignored), Postgres and MinIO, and
restarts both Deployments (control with a rolling update;
`CONTROL_RECREATE=1` for `Recreate`, the way to upgrade an environment
running v0.1.0). Ready is its last line, `ready: API on
svc/sandbox-service:8080 ...`, and then `doctor.sh` passing: warm pools
fill within about a minute after that.

The OMA acceptance needs an OMA sandbox image with node (`node:22-slim`,
the committed one, is enough for `test/oma/run.sh`). Runs with Claude Code
in the sandbox switch `deploy/dev/oma-pod.yaml`'s image to
`oma-sandbox-claude:fix` for the run and back afterwards; never commit
that change.

## Doctor

```bash
$V/doctor.sh
```

Read-only. Checks the kube context, both Deployments available, that every
service and execd container runs the image this checkout built last, that
the cluster's secrets are this checkout's `.state`, the API on the node
port (401 without a key, 200 with one), and `sbx-a`/`sbx-b` healthy in the
inventory. Run it before the first drive, after anything surprising, and
after any failed drive.

## Drive

- **API**: `$V/api.sh <client> <METHOD> <path> [json]`, clients `e2e`,
  `e2e-other`, `oma`, `manager`, `resolver` (deploy/dev/config.yaml). The
  body goes to stdout, `HTTP <code>` to stderr.
- **Admin**: `$V/admin.sh /v1/admin/inventory`, `$V/admin.sh /metrics`,
  `$V/admin.sh /v1/admin/runtimes` (the runtime set a replica runs, and
  `behind` if it cannot run the newest).
- **Pods over time**: `$V/watch-pods.sh <seconds>` (counts per runtime,
  terminating included, peak and distinct pods).
- **The suites**:
  - `test/e2e/run.sh 2>&1 | tee "$OUT/e2e.txt"`: 13 tests, about 5
    minutes; `-run TestName` for one.
  - `test/sdk/run.sh 2>&1 | tee "$OUT/sdk.txt"`: OpenSandbox's Python SDK
    (`opensandbox==1.3.0`, through `uv`, or `PYTHON=<interpreter>`) and Go
    SDK (1.3.0) through every lifecycle call on a real sandbox; expect
    `PASS python SDK contract (kind)` and `--- PASS: TestGoSDKContract`.
    `test/sdk/fake.sh` is the same without kind (CI runs it).
  - `OMA_REPO=/path/to/open-managed-agents test/oma/run.sh 2>&1 | tee "$OUT/oma.txt"`:
    OMA's certification test 1 and `files-only-pause`; expect
    `2 passed | 2 skipped`. OMA_REPO needs its adapter's dependencies
    installed (run.sh says how); a checkout at OMA `b51ca89` is in
    `../refs/open-managed-agents` on the maintainer's machine.

Which checks a change needs:

| Change | Checks |
| --- | --- |
| docs only | none in kind |
| API responses or requests | `go test ./internal/api`, `test/sdk/fake.sh`, then e2e and `test/sdk/run.sh` |
| engine, store, gateway | e2e |
| pod rendering, execd, templates, `Dockerfile.execd` | e2e and OMA |
| egress, `render.sh`, namespaces | e2e (`TestResolve` checks egress) and the policies (features/resolve-and-egress.md) |
| warm pools, runtime settings, rollout, `deploy/service` | features/warm-pool-and-rollout.md (a rolling update with changed warm and template, watched; the upgrade from v0.1.0 when migrations or the strategy change), then e2e |
| a release | everything, the SDK contract included (docs/RELEASE.md) |

## Evidence

Everything goes under `$OUT` (`/tmp/verify-sandbox-service/<time>-<commit>`),
which cleanup never removes. A proof records the commit, the image IDs
(`doctor.sh` prints them), the commands and their full output, and the
resulting state, not only "PASS": for a mutation, a second read
(`api.sh ... GET`, `kubectl get pods`, the inventory). Drive the real path:
the API on the node port, the gateway, the pods; no direct database writes,
no test-only endpoints. Evidence a release or an ADR relies on is
summarised in `docs/evidence/<name>.md` and committed (dates, versions,
commands, output, cleanup), like the files already there.

## Cleanup

```bash
deploy/dev/down.sh
kubectl get ns | grep -E 'sandbox-system|sbx-|sandbox-dev-llm'   # nothing
```

`down.sh` deletes the namespaces it created (`sbx-a`, `sbx-b`, `sbx-c`,
`sandbox-system`, `sandbox-dev-llm`) with every pod in them; `.state` and
`$OUT` stay. Kill only the port-forwards and processes your run started
(the suites close theirs). If a drive failed midway, delete the sandboxes
it created (`api.sh e2e DELETE /v1/sandboxes/<id>`) or run `down.sh`;
never delete namespaces of others. Leave nothing running after a manual
run unless the user asked for the environment to stay.

## Features

The feature map is `features/README.md`; each file says how to reach a
feature, how to drive it and what proves it.

## Upkeep

Keep this skill honest with pstack's `maintain-verification-skill`
(`/maintain-verification-skill`): after a change to the API, the dev
environment (`deploy/dev`), the suites, or when a run here disagrees with
what the map says, and before each minor release.

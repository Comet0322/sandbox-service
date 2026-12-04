# Sandbox Service Instructions

This repository is the sandbox service: it lends sandboxes on Kubernetes to any caller. A sandbox is created from an operator-defined runtime, paused to a snapshot in object storage, resumed in a new pod with the same ID, expired and deleted; callers reach into it (OpenSandbox's execd, declared ports) through the service's gateway. It runs with per-namespace RBAC on pods only, under Pod Security `restricted`, with no CRDs.

Its first callers live elsewhere: the sandbox manager (`../sandbox-manager`, Multica tasks) and OMA. Do not change them for this service's sake; they adapt through the API.

## Where the work stands

- v1 is implemented: `.scratch/v1/spec.md` (with its build notes at the end), deployment in `docs/DEPLOYMENT.md`.
- `.scratch/execd-lab/report.md`: what the design rests on.
- sandbox-manager uses it through its `internal/sandbox/remote.go` (branch `sandbox-service-client` there). Not done there yet: a key's sandbox paused at the end of its hold and resumed for the key's next task.

## Boundaries

- The service knows no caller. No Multica, task, issue, session or OMA concept appears in its code, API or configuration; caller-specific knowledge (which paths to snapshot, which env var carries a credential) lives in the operator's runtime YAML.
- The API follows OpenSandbox's lifecycle spec (0.1.0) for what v1 implements; the spec's API section and DEPLOYMENT.md "API compatibility" list what differs. Do not add an endpoint OpenSandbox has under another shape. Response bodies are typed structs, `extensions` a `map[string]string`; a new response goes into `internal/api/schema_test.go`.
- execd is OpenSandbox's, built from the security fork (`Comet0322/OpenSandbox`, `security/main-<upstream sha>`) at a pinned commit in `Dockerfile.execd`. The fork carries only fixes for the company's scanners (its `SECURITY-FORK.md`); any other change we need goes upstream or around execd, never into the fork.
- Runtime settings (and execd) come from `internal/runtimes`, the runtime set stored in Postgres; never read `config.Config.Runtimes` outside `internal/config` and the publish at start (ADR 0005). A new `Runtime` field must be classified in `internal/config/podhash_test.go`.
- No caller metadata on pods: anyone who reads pods in a shared namespace would see it.
- No token, credential or presigned URL in logs, audit lines or errors.

## Checks

- `gofmt -l .` empty, `go vet ./...`, `go test -race ./...`, `test/sdk/fake.sh` (OpenSandbox's Python and Go SDKs parse every response; `internal/api/schema_test.go` checks them against the spec in `api/opensandbox`).
- In the kind cluster `sandbox-dev`: `deploy/dev/up.sh`, then `test/e2e/run.sh` (generic workloads, no Multica, about 5 minutes), `test/sdk/run.sh` (OpenSandbox's SDKs) and `OMA_REPO=... test/oma/run.sh` (OMA's adapter).
- Before pushing: the `security-scan` skill (user-level) with its findings triaged.
- The project's verification skill, `.claude/skills/verify-sandbox-service`, drives the kind checks above and maps each feature to its proof.

## Releases

- `CHANGELOG.md` records every version: what changed, the execd and Go pins, migrations, and whether control must be deployed with `Recreate`.
- `docs/RELEASE.md` is the checklist for a release: checks, kind runs, the security scan, records, the tag and the images. Tags are `vX.Y.Z`; never move or force-push one.
- Leave no pod, sandbox, service or port-forward running after a manual run (`deploy/dev/down.sh` removes the environment).

## Agent skills

### Issue tracker

Issues and specs live as markdown under `.scratch/`, committed with the code (see `docs/agents/issue-tracker.md`).

### Triage labels

Default five roles: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.

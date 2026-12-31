# Releasing a version

A release is an annotated git tag `vX.Y.Z` on `main` and three images with
the same tag. Do every step, in order, on the commit you will tag; a step that
fails stops the release. Versions follow semver as `CHANGELOG.md` describes.

## v0.9.0 release checks

Follow the [admission upgrade](DEPLOYMENT.md#pod-admission-upgrade).
Repeat the [two-namespace tests](evidence/quota-recovery.md), including
migration from v0.8.0, pending Create recovery across replica loss,
quota release and fenced pause with restored data. Keep Kubernetes
hard quotas and drain pending Creates before rollback.

## v0.8.0 release checks

Follow the [rollout](DEPLOYMENT.md#upgrading-to-v080) and repeat the
[fencing checks](evidence/v0.8.0-lifecycle.md). Verify legacy access before
activation, every replica after activation, barrier and replay across
takeover, and held Pod deletion across a control restart. Check rollback
with strict callers quiescent and migration 0007 retained.

## v0.6.0 release checks

Follow the [upgrade instructions](DEPLOYMENT.md#upgrading-to-v060) and
[release notes](../CHANGELOG.md#v060---2026-12-22). Verify the rolling
upgrade from v0.5.1 separately from the `Recreate` requirement for
v0.5.0 and earlier. Check the inventory against stable Kubernetes samples
in two namespaces, including unassigned Pods, replacement and a failed
list. Record the service and client commits used for the check.

The execd pin and build images change in this release. Scan all three
candidate images with Trivy before tagging. Use scratch image names for
the checks. Recheck the images built from the tag before pushing them.

## 1. Code checks

As a non-root user, from the repository root:

```bash
test -z "$(gofmt -l .)"
go vet ./... && go vet -tags e2e ./test/...
docker run -d --name ss-release-pg -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1:55440:5432 postgres:16
SANDBOX_TEST_POSTGRES='postgres://postgres@127.0.0.1:55440/postgres?sslmode=disable' go test -race -v ./... >/tmp/test.txt
grep -c 'SANDBOX_TEST_POSTGRES not set' /tmp/test.txt    # 0: the database tests ran
docker rm -f ss-release-pg
test/sdk/fake.sh
```

The tests that need Postgres (`internal/engine` `TestWarmStorm*`,
`internal/runtimes`) skip without `SANDBOX_TEST_POSTGRES`; CI runs them
against a service container and fails if they skipped.

`go test ./internal/api` validates every response body against
OpenSandbox's lifecycle spec (`api/opensandbox`); `test/sdk/fake.sh` has
OpenSandbox's Python SDK (`opensandbox==1.3.0`) and Go SDK (1.3.0) parse
the same responses. Both run in CI.

## 2. Kind: end to end and OMA

In the kind cluster `sandbox-dev`, with the verification skill
(`.claude/skills/verify-sandbox-service`) or by hand:

```bash
kubectl get pods -A          # nothing of anyone else's in sbx-*, sandbox-system, sandbox-dev-llm
deploy/dev/up.sh
test/e2e/run.sh              # 13/13 PASS (about 5 minutes)
test/sdk/run.sh              # PASS python SDK contract (kind), --- PASS: TestGoSDKContract
OMA_REPO=/path/to/open-managed-agents test/oma/run.sh   # 2 passed, 2 skipped by its filter
deploy/dev/down.sh
```

A change to the pod, execd, the egress or the deployment needs both runs.
A change to warm pools, runtime settings or the rollout also needs the
skill's `features/warm-pool-and-rollout.md` (a rolling update with changed
settings, watched).
A change the e2e does not exercise (a rollout, a migration on existing
data) needs its own kind run, recorded as evidence.

## 3. Security scan

The full SOP of the user-level `security-scan` skill, on what will be
tagged:

```bash
~/.claude/skills/security-scan/scripts/scan.sh . --branch main
```

It runs credscan, Gitleaks (working tree; the company does not scan git
history, so a history-only hit is reported, not blocking), Semgrep,
OSV-Scanner, Trivy, ClamAV and YARA. Its gosec and govulncheck steps look
for a `server/` module and skip this repository, so run them here, with
binaries built by this repository's Go toolchain (an older gosec cannot
type-check and silently scans less):

```bash
GOBIN=/tmp/sec go install github.com/securego/gosec/v2/cmd/gosec@latest
GOBIN=/tmp/sec go install golang.org/x/vuln/cmd/govulncheck@latest
/tmp/sec/gosec -quiet ./...
/tmp/sec/govulncheck ./... && (cd test/sdk/go && /tmp/sec/govulncheck ./...)
```

Read `report.md` in the run directory scan.sh prints:

- **credscan and hard-coded secrets are CRITICAL** for the company: any
  variable, constant or field named like `token`, `secret`, `password`,
  `key` and given a string constant, tests included. Zero findings. Fix by
  renaming or computing the value at run time, never with a suppression
  comment.
- Gitleaks working tree: zero findings.
- Semgrep, gosec: no rule fired that the previous release did not have, or
  each new one fixed or triaged with the user. At v0.1.0 gosec reports six,
  all from before it: G115 in `internal/kube/kube.go` (3) and
  `internal/engine/ops.go` (1), G304 in `internal/config/config.go` (2).
  v0.4.0 accepted three more, suppressed with `#nosec` and a reason: G704
  in `internal/egressproxy/resolve.go` (2, the URL is the operator's
  `-resolve-url` flag) and G304 in `cmd/egress-proxy/main.go` (1, the
  operator's `-resolver-key-file` flag).
- govulncheck, OSV, Trivy: no known-fixable vulnerability; a fixed Go
  standard library vulnerability means bumping the toolchain in both
  `go.mod` and `test/sdk/go/go.mod`, the Go version in
  `.github/workflows/ci.yml`, and the builders in `Dockerfile`,
  `Dockerfile.egress-proxy` and `Dockerfile.execd`.
- Scan the three images built in step 6 with Trivy as well when execd's pin
  or a base image changed.

## 4. Records

- `CHANGELOG.md`: the `[Unreleased]` section becomes `[vX.Y.Z] - date`,
  with what changed, the pins (`OPENSANDBOX_COMMIT`, Go), whether there is
  a migration, and how to roll it out from each earlier version (`Recreate`
  from v0.1.0). Update
  the compare links at the bottom.
- `docs/adr/`: a decision made for this version has an ADR; an ADR this
  version implements lists its commits and its status is up to date.
- `docs/evidence/`: the kind runs this version relies on are committed,
  each with the commit it ran on, what was run and what it printed.
- `docs/DEPLOYMENT.md` matches the configuration and the rollout this
  version needs.
- The CHANGELOG's compatibility lines name the SDK versions `test/sdk`
  ran (`test/sdk/python/requirements.txt`, `test/sdk/go/go.mod`).

## 5. Tag

```bash
git switch main && git pull --ff-only
git merge --ff-only <release branch>       # never a force push
git push origin main
git tag -a vX.Y.Z -m "$(summary from the CHANGELOG)"
git push origin vX.Y.Z
```

Never move, delete or rewrite a tag that was pushed; a fix is the next
patch version.

## 6. Images

From the tag:

```bash
git checkout vX.Y.Z
docker build -t <registry>/sandbox-service:vX.Y.Z .
docker build -f Dockerfile.execd -t <registry>/sandbox-execd:vX.Y.Z .
docker build -f Dockerfile.egress-proxy -t <registry>/egress-proxy:vX.Y.Z .
```

Inside the company add `--build-arg OPENSANDBOX_REPO=<internal mirror of
the fork>` to the execd build (same commit). Push all three, and set the
deployment overlay to the same tag for each.

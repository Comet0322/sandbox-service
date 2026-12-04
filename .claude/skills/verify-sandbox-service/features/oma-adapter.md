# OMA adapter

OMA's OpenSandbox adapter, unmodified, uses the service as its sandbox
provider: it creates a sandbox of the `oma` runtime (execd in the workload
container), runs commands, reads and writes files, attaches, relays stdio,
pauses keeping `/workspace` only, resumes, and destroys it.

## Sub-features

- `oma-cert-1` OMA's certification test 1: create, exec, files, lease, attach, stdio relay, destroy.
- `oma-files-pause` a pause keeps the workspace files and the resumed sandbox is the same one (`files-only-pause.cert.test.ts`).

## How to get to it (user POV)

- OMA with `SANDBOX_PROVIDER=opensandbox` and the settings in docs/DEPLOYMENT.md section 5; here, its adapter's test suite.

## Driving it with api.sh and the suites

Preconditions: baseline; an open-managed-agents checkout with `pnpm install --ignore-scripts --filter "@open-managed-agents/sandbox-adapter-opensandbox..."` done.

- **Suite.** `OMA_REPO=<checkout> test/oma/run.sh 2>&1 | tee "$OUT/oma.txt"`: `Test Files  2 passed (2)` and `Tests  2 passed | 2 skipped (4)`.
- **Clean end.** `$V/api.sh oma GET /v1/sandboxes`: no sandbox left by the run.

## Gotchas

- run.sh copies `files-only-pause.cert.test.ts` into the OMA checkout and removes it on exit; a killed run may leave it there.
- OMA's test 3 is excluded on purpose (run.sh explains why); 2 skipped is expected.
- A run with Claude Code in the sandbox needs `oma-sandbox-claude:fix` in `deploy/dev/oma-pod.yaml`: switch for the run only, never commit it.

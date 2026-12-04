# Kind proof: execd from the OpenSandbox security fork

Date: 2026-12-04, local kind cluster `sandbox-dev`.

## Versions

- sandbox-service bc3b734 (branch `execd-security-fork`). `Dockerfile.execd`
  builds from `https://github.com/Comet0322/OpenSandbox.git` at
  `475b999d7e30f1ea2b7bb3937140fcb6eb06c455` (`security/main-4ecb90c`):
  upstream `4ecb90c0a`, six scanner-fix commits and `SECURITY-FORK.md`.
- execd image `sandbox-execd:dev`
  sha256:e2501076388634c3ecf25649aeffca2fdc8eb9437a6bd0f2a4bf2ee7854eac2d,
  built by `deploy/dev/up.sh` at 11:26 (+08:00).
- Every sandbox pod was deleted after the deploy, and the warm pools refilled
  on the new execd:

```
sbx-a/dev-05fbd89575 execd=e25010763886 work=30ecbe150909
sbx-a/dev-c575968b7c daemon=97338b36372a execd=e25010763886
sbx-a/dev-ece9403caf execd=e25010763886 work=30ecbe150909
sbx-b/dev-76f4dd7705 execd=e25010763886 workspace=0fbc5fc6c56e
```

## Upstream delta

The previous pin `cc347f369d` is 18 upstream commits behind `4ecb90c0a`.
`git log cc347f369d..4ecb90c0a -- components/execd` is empty. The fork's
own commits change 25 files under `components/execd`: Go identifiers are
renamed, the native launcher uses `execve`, and wire strings are pinned by a
test.

## e2e: 13/13

`test/e2e/run.sh -v` (the oma template's image switched to
`oma-sandbox-claude:fix` for this run, as in earlier runs):

```
--- PASS: TestCreateFromWarmPool (0.52s)
--- PASS: TestGatewayAndIsolation (0.74s)
--- PASS: TestCreateValidation (0.02s)
--- PASS: TestIdempotency (0.02s)
--- PASS: TestSnapshotPauseResume (11.92s)
--- PASS: TestIdlePauseAndWake (66.22s)
--- PASS: TestExpiryAndRenew (63.10s)
--- PASS: TestPodLost (0.63s)
--- PASS: TestSoftCapSpill (4.06s)
--- PASS: TestColdRuntime (2.02s)
--- PASS: TestReplicaKilledDuringPause (36.52s)
--- PASS: TestDeleteDuringOperations (81.36s)
--- PASS: TestResolve (17.08s)
ok  github.com/Comet0322/sandbox-service/test/e2e  284.217s
```

## OMA acceptance (`test/oma`)

Run with the committed oma template (`node:22-slim`) against OMA upstream
`b51ca89` (`refs/open-managed-agents`), as `test/oma/run.sh` documents. The
tests are OMA's certification test 1 (create, exec, files, lease, attach,
stdio relay, destroy) and `files-only-pause.cert.test.ts`:

```
Test Files  2 passed (2)
     Tests  2 passed | 2 skipped (4)     (the two skipped are excluded by run.sh's filter)
  Duration  16.53s
```

## Cleanup

The tests deleted their own sandboxes. The deployment runs the committed
templates and the new execd.

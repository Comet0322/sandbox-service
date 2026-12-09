# kind runs for v0.5.0

Cluster `sandbox-dev`, 2026-12-10, on commit `6cbb8f5` (the content of v0.5.0
before the records commit).

| Run | Command | Result |
|---|---|---|
| Code checks | `gofmt -l .`, `go vet ./...`, `go test -race ./...` (with `SANDBOX_TEST_POSTGRES` by the workers on 25c6855/2ebd6a0, without on 6cbb8f5), `test/sdk/fake.sh` | all pass |
| End to end | `deploy/dev/up.sh && test/e2e/run.sh` | `ok github.com/Comet0322/sandbox-service/test/e2e 280.642s`, no FAIL or SKIP; includes `TestSnapshotPauseResume` with a background writer and `TestReplicaKilledDuringPause` |
| SDKs | `test/sdk/run.sh` | `PASS python SDK contract (kind)`, `--- PASS: TestGoSDKContract` |
| OMA | `OMA_REPO=<checkout at 9b9801d2> test/oma/run.sh` | `Test Files 2 passed (2)`, `Tests 2 passed \| 2 skipped (4)` |
| Strict NetworkPolicies | see `kind-strict-netpol.md` | gateway and object store reached; other services, the kube API and the internet blocked; ingress only from the service on 44772 |
| Security scan | `security-scan` `scan.sh`, gosec, govulncheck | Semgrep, credscan, Gitleaks (tree and history), OSV, YARA, ClamAV clean; gosec the six accepted since v0.1.0; govulncheck no called vulnerability; Trivy only the existing LOW deploy misconfigs |

Earlier e2e runs on `25c6855` and `2ebd6a0` also passed (203 s, 205 s).
Not run: the full service with `deploy/strict/config.yaml` on kind (only its
NetworkPolicies), and the `Recreate` rollout from v0.4.0.

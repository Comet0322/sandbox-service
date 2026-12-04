# OpenSandbox SDKs

A client using OpenSandbox's official SDKs, unmodified, drives the service:
the Python SDK (`opensandbox==1.3.0`) and the Go SDK
(`github.com/alibaba/OpenSandbox/sdks/sandbox/go v1.3.0`) create a sandbox
and get its id, read, list, patch its metadata, get an endpoint, renew,
snapshot, pause, resume and delete it, each response decoded by the SDK's
own models. Every response also validates against OpenSandbox's lifecycle
spec.

## Sub-features

- `sdk-create-id` a create returns an id the SDK can parse (the 1.3.0 Python SDK refused numbers in `extensions`).
- `sdk-lifecycle` get, list, patch metadata, endpoint, renew, pause, resume, delete parse and act.
- `sdk-snapshots` create, get until Ready, list, delete.
- `spec-schema` every rendered response validates against `api/opensandbox/lifecycle-schemas.json`, with the deviations `internal/api/schema_test.go` lists.

## How to get to it (user POV)

- A program using either SDK with the API's address as its domain and a client key (DEPLOYMENT.md section 5 for OMA's settings; the SDKs take the same).

## Driving it with api.sh and the suites

Preconditions: baseline; `uv` on PATH (or `PYTHON` naming an interpreter with `test/sdk/python/requirements.txt`); Go.

- **Kind.** `test/sdk/run.sh 2>&1 | tee "$OUT/sdk.txt"`: each step prints `ok   <call>: ...`, then `PASS python SDK contract (kind)`; the Go part ends `--- PASS: TestGoSDKContract` and `ok`. The Python create waits for execd through the gateway, so it also proves the endpoint works.
- **Without kind.** `test/sdk/fake.sh`: the same calls against the responses `internal/api` renders; `PASS python SDK contract (fake)` and `--- PASS: TestGoSDKContract`.
- **Schema.** `go test -run 'TestResponsesMatchTheSpec|TestSchemaCatchesNumbersInExtensions|TestDeviationsStillNeeded' -v ./internal/api`: every subtest PASS.
- **Clean end.** `$V/api.sh e2e GET '/v1/sandboxes?metadata=sdk%3Dpython'` and `...sdk%3Dgo`: no items left in a non-terminal state.

## Gotchas

- The Python SDK posts `POST /v1/metrics/events` (its telemetry); the service answers 501, like every endpoint it does not implement, and the SDK carries on.
- `fake.sh` serves fixed responses: in fake mode states never change, so it proves parsing, not behaviour. The kind run proves behaviour.
- A new SDK version goes into `test/sdk/python/requirements.txt` or `test/sdk/go/go.mod` and the CHANGELOG's compatibility lines, in the same change.

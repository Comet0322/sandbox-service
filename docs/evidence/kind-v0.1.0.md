# Kind proof: v0.1.0 (execd r3, strings in extensions, the SDK contract)

Date: 2026-12-04, local kind cluster `sandbox-dev`, run through the new
verification skill (`.claude/skills/verify-sandbox-service`).

## Versions

- sandbox-service 89d75b9 (branch `release/v0.1.0`): 682c872 (extensions
  are strings; schema and SDK contract tests) and 89d75b9 (execd from the
  security fork r3, control `Recreate`, `down.sh` deletes the LLM
  stand-in). The docs and the skill committed after it change no code.
- Images built by `deploy/dev/up.sh` from that tree:
  `sandbox-service:dev` cc7d5a2712b3, `sandbox-execd:dev` ef52d25fdd59
  (`Comet0322/OpenSandbox` `security/main-4ecb90c-r3`,
  `2a87a12db283083b8a07a405c6f8ce3315f504de`).
- OpenSandbox Python SDK `opensandbox==1.3.0`, Go SDK v1.3.0; OMA
  `b51ca89`.

## Doctor

```
ok   kube context kind-sandbox-dev
ok   deployment sandbox-service 2/2 available
ok   deployment sandbox-gateway 2/2 available
ok   sandbox-service:dev cc7d5a2712b3 in all 4 containers
ok   sandbox-execd:dev ef52d25fdd59 in all 4 containers
ok   cluster secrets are .../deploy/dev/.state
ok   API on 172.21.0.2:30890 refuses no key (401)
ok   API answers client e2e (200)
ok   namespace sbx-a healthy
ok   namespace sbx-b healthy
ok   no unexpected pods elsewhere
```

## SDK contract (`test/sdk/run.sh`)

```
== Python SDK
ok   create: sbxbaf3b25de9ab282fd071ea11
ok   get: Running extensions=['credential', 'generation', 'namespace', 'runtime']
ok   list: 1 item(s)
ok   patch metadata: {'phase': 'contract', 'sdk': 'python'}
ok   endpoint: 127.0.0.1:18091/sandboxes/sbxbaf3b25de9ab282fd071ea11/port/44772 headers=['Sandbox-Route-Token']
ok   renew: 2026-12-04 07:34:22.102636+00:00
ok   snapshot create: snap23a3d2a28a7c891d90e04380 Creating
ok   snapshot get: Ready
ok   snapshot list: 1 item(s)
ok   pause: Paused
ok   resume: Running
ok   snapshot delete: snap23a3d2a28a7c891d90e04380
ok   delete: sbxbaf3b25de9ab282fd071ea11
PASS python SDK contract (kind)
== Go SDK
    contract_test.go:117: create: sbxef01c719811ff29fdfef5d07 Pending
    contract_test.go:130: get: Running extensions=[credential generation namespace runtime]
    contract_test.go:166: snapshot get: Ready
    contract_test.go:187: pause, resume: ok
--- PASS: TestGoSDKContract (6.06s)
```

The Python create waited for execd through the gateway (`/ping`, one 503
retry while the route warmed) before returning: the id came back and the
sandbox worked.

Before the fix, the same SDK against the old response shape (the fixture
with `"generation": 0`):

```
[INVALID_ARGUMENT] 1 validation error for SandboxCreateResponse
extensions.generation
  Input should be a valid string [type=string_type, input_value=0, input_type=int]
```

and the Go SDK: `json: cannot unmarshal number into Go struct field
SandboxInfo.extensions.generation of type string`.

## e2e: 13/13 (`test/e2e/run.sh`)

```
--- PASS: TestCreateFromWarmPool (0.53s)
--- PASS: TestGatewayAndIsolation (0.74s)
--- PASS: TestCreateValidation (0.02s)
--- PASS: TestIdempotency (0.03s)
--- PASS: TestSnapshotPauseResume (10.89s)
--- PASS: TestIdlePauseAndWake (68.51s)
--- PASS: TestExpiryAndRenew (63.08s)
--- PASS: TestPodLost (0.60s)
--- PASS: TestSoftCapSpill (3.08s)
--- PASS: TestColdRuntime (2.52s)
--- PASS: TestReplicaKilledDuringPause (37.57s)
--- PASS: TestDeleteDuringOperations (80.10s)
--- PASS: TestResolve (16.15s)
ok  	github.com/Comet0322/sandbox-service/test/e2e	283.819s
```

The e2e client now decodes `extensions` as `map[string]string`, so a number
there would fail it too.

## OMA acceptance (`test/oma/run.sh`, committed `node:22-slim` template)

```
 Test Files  2 passed (2)
      Tests  2 passed | 2 skipped (4)
   Duration  18.23s (tests 99%)
```

The OMA checkout was left clean (`git status` empty after the run).

## The skill, driven by hand (lifecycle feature)

```
$V/api.sh e2e POST /v1/sandboxes '{"metadata":{"probe":"verify"}}'   -> HTTP 202, sbx715167a60ea85f1981aa6cdd
$V/api.sh e2e GET /v1/sandboxes/<id>   -> HTTP 200 {"state":"Running","ns":"sbx-a","gen":"1","probe":"verify"}
inventory: {"Name":"dev-6dd40b5269","Namespace":"sbx-a","Phase":"bound"}; unbound {"generic":2,"multica":1,"oma":1}
$V/api.sh e2e POST /v1/metrics/events '{}'   -> HTTP 501 NOT_IMPLEMENTED
$V/api.sh e2e DELETE /v1/sandboxes/<id>   -> HTTP 204; GET -> HTTP 404
watch-pods.sh 40: generic peak 3, distinct pods 3 (the bound pod and its refill)
```

## Cleanup

`deploy/dev/down.sh` removed `sbx-a`, `sbx-b`, `sbx-c`, `sandbox-system`
and `sandbox-dev-llm`; only `multica-sandbox` (someone else's), kube-system
and local-path-storage remained. The run's output stayed in
`/tmp/verify-sandbox-service/20261204T144055-v010pre`.

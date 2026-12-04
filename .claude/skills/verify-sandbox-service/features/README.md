# sandbox-service verification map

The maintained source for proving what the service does for its callers.
Read the index, then use the feature's file as the recipe.

## Baseline preconditions

- `deploy/dev/up.sh` ran from this checkout and `scripts/doctor.sh` passes.
- `V=.claude/skills/verify-sandbox-service/scripts` and `OUT` set as in
  SKILL.md; every artifact goes under `$OUT`.
- Warm pools full: `$V/admin.sh /v1/admin/inventory | jq '[.pods[] | select(.SandboxID=="")] | group_by(.Runtime) | map({(.[0].Runtime): length}) | add'`
  shows `generic` 2, `oma` 1, `multica` 1.
- Never drive an environment another checkout deployed (doctor says so).

## Driving conventions

- The caller's path only: the API on the node port (`api.sh`), the gateway
  through the endpoints the API returns, `kubectl` to read pods. No writes
  to Postgres, no `kubectl exec` to change state (reading is fine).
- Delete every sandbox a recipe creates unless the recipe proves its end
  state needs it kept.
- `api.sh` prints the body on stdout and `HTTP <code>` on stderr: assert
  the code.

## Proof and skip reporting

- Record the commit and `doctor.sh`'s output first.
- An API proof is the request, the code and the body, then a second read
  (`GET` the sandbox, `kubectl get pods`, the inventory) of the state.
- A suite proof is the full `-v` output with each `--- PASS` line.
- Report a feature that could not be reached with the command tried and
  the missing precondition; never count it as verified through another
  path.

## Feature entry contract

Each feature file starts with an H1 and one paragraph of what the caller
sees, then four H2s: `Sub-features`, `How to get to it (user POV)`,
`Driving it with api.sh and the suites`, `Gotchas`.

## Features

- [Sandbox lifecycle](./lifecycle.md): create from the warm pool or cold, get, list, delete, validation, idempotency, expiry and renew.
- [Gateway](./gateway.md): execd and declared ports through the gateway, route tokens, isolation between clients.
- [Pause, resume and snapshots](./pause-resume-snapshots.md): pause to object storage, resume in a new pod, client snapshots, idle pause and wake, failover mid-pause.
- [Placement and namespace health](./placement-and-health.md): namespaces in order, soft caps, an unhealthy namespace skipped, a lost pod.
- [Resolve and egress per runtime](./resolve-and-egress.md): `GET /v1/resolve`, and OMA pods never reaching the model gateway.
- [Warm pools and rollouts](./warm-pool-and-rollout.md): pools refill, runtime setting changes, control rollouts without a storm.
- [OMA adapter](./oma-adapter.md): OMA's OpenSandbox adapter against the service.
- [OpenSandbox SDKs](./opensandbox-sdks.md): the official Python and Go SDKs parse every response; responses match the spec.

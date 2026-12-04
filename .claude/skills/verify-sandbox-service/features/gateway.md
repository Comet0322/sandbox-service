# Gateway

A client reaches a running sandbox only through the gateway: the API's
`endpoints/{port}` returns the gateway address and headers (a route token)
for execd (44772) or a declared port. The gateway adds execd's own token,
records activity and refuses another client's sandbox.

## Sub-features

- `execd-command` runs a command in the sandbox through the gateway.
- `declared-port` forwards to a port the runtime declares (`generic`: 8000); undeclared ports are refused.
- `isolation` refuses a route token of another client, and a client cannot get another client's endpoints.

## How to get to it (user POV)

- `GET /v1/sandboxes/{id}/endpoints/44772`, then `POST http://<endpoint>/command` with the returned headers. The gateway is `127.0.0.1:18091` through the port-forward `test/e2e/run.sh` opens.

## Driving it with api.sh and the suites

Preconditions: baseline.

- **Suite.** `test/e2e/run.sh -run TestGatewayAndIsolation`: `--- PASS`.
- **By hand.** Create a sandbox (lifecycle.md), then `kubectl -n sandbox-system port-forward svc/sandbox-gateway 18091:8081 &` (note its PID) and `$V/api.sh e2e GET /v1/sandboxes/<id>/endpoints/44772`: HTTP 200 with `endpoint` `127.0.0.1:18091/...` and `headers`. `curl -s -X POST http://<endpoint>/command -H '<each header>' -H 'content-type: application/json' -d '{"command":"id -u","timeout":10000}'` streams events whose stdout is `1001`. `$V/api.sh e2e-other GET /v1/sandboxes/<id>/endpoints/44772`: HTTP 404. Kill the port-forward you started; delete the sandbox.

## Gotchas

- `gateway_host` in deploy/dev/config.yaml is `127.0.0.1:18091`: the endpoint only works with that port-forward open.
- The route token is in the returned headers; never log it in evidence files that get committed (write `<route token>`).

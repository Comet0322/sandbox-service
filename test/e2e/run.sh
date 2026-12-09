#!/usr/bin/env bash
# Runs the end-to-end tests against the kind deployment (deploy/dev/up.sh
# first): opens port-forwards to the API and the gateway, runs the Go tests,
# and closes the port-forwards. Extra arguments go to go test (-run ...).
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
state=$root/deploy/dev/.state; [ "${KIND_CLUSTER:-sandbox-dev}" = sandbox-dev ] || state=$state-$KIND_CLUSTER
pids=()
cleanup() { for p in "${pids[@]}"; do pkill -P "$p" 2>/dev/null || true; kill "$p" 2>/dev/null || true; done; }
trap cleanup EXIT
# A port-forward ends when its pod goes (the failover tests kill pods): keep
# reopening it.
forward() { while :; do kubectl -n sandbox-system port-forward "$1" "$2" >/dev/null 2>&1; sleep 0.5; done; }
# The API through the node port (a port-forward would stay tied to a killed
# replica); the gateway through a port-forward, as config.yaml says.
node=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
api=$node:30890
forward svc/sandbox-gateway 18091:8081 & pids+=($!)
for _ in $(seq 30); do curl -s -o /dev/null http://$api/v1/sandboxes && curl -s -o /dev/null http://127.0.0.1:18091/healthz && break; sleep 1; done
export E2E_API=http://$api E2E_KEY=$(cat "$state/client-e2e") E2E_KEY_OTHER=$(cat "$state/client-e2e-other") \
	E2E_KEY_RESOLVER=$(cat "$state/client-resolver") E2E_KEY_OMA=$(cat "$state/client-oma")
cd "$root"
go test -tags e2e -count=1 -timeout 40m -v ./test/e2e/ "$@"

#!/usr/bin/env bash
# The SDK contract against the kind deployment (deploy/dev/up.sh first):
# OpenSandbox's Python SDK (test/sdk/python/requirements.txt) and Go SDK
# (test/sdk/go/go.mod) create, read, list, patch, renew, snapshot, pause,
# resume and delete a real sandbox of the generic runtime, each response
# decoded by the SDK. The Python run also has the SDK wait for the sandbox's
# execd through the gateway.
#
#   test/sdk/run.sh
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
state=$root/deploy/dev/.state; [ "${KIND_CLUSTER:-sandbox-dev}" = sandbox-dev ] || state=$state-$KIND_CLUSTER
pids=()
cleanup() { for p in "${pids[@]}"; do pkill -P "$p" 2>/dev/null || true; kill "$p" 2>/dev/null || true; done; }
trap cleanup EXIT
forward() { while :; do kubectl -n sandbox-system port-forward "$1" "$2" >/dev/null 2>&1; sleep 0.5; done; }
node=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
api=$node:30890
# The endpoints point at 127.0.0.1:18091 (deploy/dev/config.yaml gateway_host).
forward svc/sandbox-gateway 18091:8081 & pids+=($!)
for _ in $(seq 30); do curl -s -o /dev/null "http://$api/v1/sandboxes" && curl -s -o /dev/null http://127.0.0.1:18091/healthz && break; sleep 1; done
image=$(kubectl -n sandbox-system get configmap -o json | jq -r '[.items[] | select(.metadata.name | startswith("sandbox-service-config")) | .data["generic-pod.yaml"] // empty][0]' | awk '/image:/{print $2; exit}')
export SDK_MODE=kind SDK_DOMAIN=$api SDK_ACCESS=$state/client-e2e SDK_RUNTIME=generic SDK_IMAGE=${image:-busybox:1.37.0}

echo "== Python SDK"
if [ -n "${PYTHON:-}" ]; then
	py=("$PYTHON")
else
	py=(uv run --quiet --no-project --with-requirements "$here/python/requirements.txt" python)
fi
"${py[@]}" "$here/python/contract.py"

echo "== Go SDK"
cd "$here/go"
go test -count=1 -v -timeout 15m ./...

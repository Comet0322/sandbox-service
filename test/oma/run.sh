#!/usr/bin/env bash
# Runs OMA's OpenSandbox adapter against the kind deployment: OMA's own
# certification test 1 (create, exec, files, lease, attach, stdio relay,
# destroy), plus files-only-pause.cert.test.ts in place of OMA's test 2, which
# needs a pause that keeps processes. OMA's test 3 is left out: at commit
# b51ca89 it expects suspend to renew the expiry to 300s, while the adapter
# it tests says "Never renew here" and does not; it cannot pass on any server.
#
#   OMA_REPO=/path/to/open-managed-agents test/oma/run.sh
#
# OMA_REPO is a checkout with its dependencies installed:
#   pnpm install --ignore-scripts --filter "@open-managed-agents/sandbox-adapter-opensandbox..."
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
state=$root/deploy/dev/.state; [ "${KIND_CLUSTER:-sandbox-dev}" = sandbox-dev ] || state=$state-$KIND_CLUSTER
oma=${OMA_REPO:?set OMA_REPO to an open-managed-agents checkout}
pkg=$oma/packages/sandbox-adapter-opensandbox
pids=()
cleanup() {
	for p in "${pids[@]}"; do pkill -P "$p" 2>/dev/null || true; kill "$p" 2>/dev/null || true; done
	rm -f "$pkg/test/files-only-pause.cert.test.ts"
}
trap cleanup EXIT
forward() { while :; do kubectl -n sandbox-system port-forward "$1" "$2" >/dev/null 2>&1; sleep 0.5; done; }
# The API through the node port (a port-forward would stay tied to a killed
# replica); the gateway through a port-forward, as config.yaml says.
node=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
api=$node:30890
forward svc/sandbox-gateway 18091:8081 & pids+=($!)
for _ in $(seq 30); do curl -s -o /dev/null http://$api/v1/sandboxes && curl -s -o /dev/null http://127.0.0.1:18091/healthz && break; sleep 1; done
cp "$here/files-only-pause.cert.test.ts" "$pkg/test/"
export OMA_OPENSANDBOX_CERTIFICATION=1 OPENSANDBOX_DOMAIN=$api OPENSANDBOX_RUNTIME=kubernetes \
	OPENSANDBOX_API_KEY=$(cat "$state/client-oma") SANDBOX_IMAGE=node:22-slim \
	OPENSANDBOX_READY_TIMEOUT_MS=180000
cd "$pkg"
npx vitest run --config vitest.config.ts test/opensandbox-certification.e2e.test.ts test/files-only-pause.cert.test.ts \
	-t "${OMA_TESTS:-runs the SDK-backed adapter|pauses keeping files}" "$@"

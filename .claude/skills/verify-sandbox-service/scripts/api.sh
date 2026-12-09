#!/usr/bin/env bash
# Calls the lifecycle API on the node port as one of the dev clients
# (deploy/dev/config.yaml: e2e, e2e-other, oma, manager, resolver), with its
# key from deploy/dev/.state (.state-$KIND_CLUSTER for another cluster). Prints the body, then "HTTP <code>" on stderr.
#
#   .claude/skills/verify-sandbox-service/scripts/api.sh e2e POST /v1/sandboxes '{}'
#   .claude/skills/verify-sandbox-service/scripts/api.sh e2e GET /v1/sandboxes/<id>
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
client=${1:?client}; method=${2:?method}; path=${3:?path}; body=${4:-}
state=$root/deploy/dev/.state; [ "${KIND_CLUSTER:-sandbox-dev}" = sandbox-dev ] || state=$state-$KIND_CLUSTER
keyfile=$state/client-$client
[ -s "$keyfile" ] || { echo "no key for client $client in $state" >&2; exit 2; }
node=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
# The key goes to curl in a header file, never on its command line.
hdr=$(mktemp)
trap 'rm -f "$hdr"' EXIT
printf 'OPEN-SANDBOX-API-KEY: %s\n' "$(cat "$keyfile")" >"$hdr"
args=(-sS --max-time 120 -X "$method" -H "@$hdr" -H 'content-type: application/json' -w '\n%{http_code}')
[ -n "$body" ] && args+=(--data "$body")
out=$(curl "${args[@]}" "http://$node:30890$path")
printf '%s\n' "${out%$'\n'*}"
echo "HTTP ${out##*$'\n'}" >&2

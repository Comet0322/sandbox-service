#!/usr/bin/env bash
# Read-only: is the kind deployment of this checkout worth driving?
# Prints one line per check and exits 1 if any failed.
#
#   .claude/skills/verify-sandbox-service/scripts/doctor.sh
set -uo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
state=$root/deploy/dev/.state; [ "${KIND_CLUSTER:-sandbox-dev}" = sandbox-dev ] || state=$state-$KIND_CLUSTER
cluster=${KIND_CLUSTER:-sandbox-dev}
fail=0
ok() { echo "ok   $*"; }
bad() { echo "FAIL $*"; fail=1; }

ctx=$(kubectl config current-context 2>/dev/null)
[ "$ctx" = "kind-$cluster" ] && ok "kube context $ctx" || bad "kube context is '$ctx', want kind-$cluster"

for d in sandbox-service sandbox-gateway; do
	want=$(kubectl -n sandbox-system get deploy "$d" -o jsonpath='{.spec.replicas}' 2>/dev/null)
	have=$(kubectl -n sandbox-system get deploy "$d" -o jsonpath='{.status.availableReplicas}' 2>/dev/null)
	[ -n "$want" ] && [ "$want" = "${have:-0}" ] && ok "deployment $d $have/$want available" || bad "deployment $d ${have:-0}/${want:-missing} available"
done

# The pods run the images this checkout built last (up.sh tags them :dev).
for img in sandbox-service:dev sandbox-execd:dev; do
	id=$(docker image inspect "$img" -f '{{.Id}}' 2>/dev/null | sed 's/^sha256://')
	[ -n "$id" ] || { bad "no local image $img (run deploy/dev/up.sh)"; continue; }
	case $img in
	sandbox-service:dev) running=$(kubectl -n sandbox-system get pods -l app.kubernetes.io/name=sandbox-service -o jsonpath='{range .items[*]}{.status.containerStatuses[*].imageID}{"\n"}{end}' 2>/dev/null) ;;
	sandbox-execd:dev) running=$(kubectl get pods -A -l app.kubernetes.io/managed-by=sandbox-service -o jsonpath='{range .items[*]}{range .status.containerStatuses[?(@.name=="execd")]}{.imageID}{"\n"}{end}{end}' 2>/dev/null) ;;
	esac
	n=$(printf '%s\n' "$running" | grep -c . || true)
	m=$(printf '%s\n' "$running" | grep -c "$id" || true)
	if [ "$n" -gt 0 ] && [ "$n" = "$m" ]; then ok "$img ${id:0:12} in all $n containers"; else bad "$img ${id:0:12} in $m of $n containers"; fi
done

# The secrets in the cluster are this checkout's .state (compared by hash).
if [ -s "$state/client-e2e" ]; then
	# Both sides base64, as the Secret stores it: nothing is decoded.
	a=$(kubectl -n sandbox-system get secret sandbox-service-secrets -o jsonpath='{.data.client-e2e}' 2>/dev/null | sha256sum | cut -c1-16)
	b=$(base64 -w0 <"$state/client-e2e" | sha256sum | cut -c1-16)
	[ "$a" = "$b" ] && ok "cluster secrets are $state" || bad "cluster secrets are not this checkout's $state (another checkout ran up.sh)"
else
	bad "no $state/client-e2e (run deploy/dev/up.sh from this checkout)"
fi

node=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null)
code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "http://$node:30890/v1/sandboxes")
[ "$code" = 401 ] && ok "API on $node:30890 refuses no key (401)" || bad "API on $node:30890 without a key: $code, want 401"
if [ -s "$state/client-e2e" ]; then
	code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 -H @<(printf 'OPEN-SANDBOX-API-KEY: %s\n' "$(cat "$state/client-e2e")") "http://$node:30890/v1/sandboxes")
	[ "$code" = 200 ] && ok "API answers client e2e (200)" || bad "API with client e2e: $code"
fi

# Namespace health as the control replicas see it: sbx-a and sbx-b healthy,
# sbx-c unhealthy on purpose (no RoleBinding).
inv=$("$(dirname "$0")/admin.sh" /v1/admin/inventory 2>/dev/null)
for ns in sbx-a sbx-b; do
	printf '%s' "$inv" | jq -e --arg n "$ns" '.namespaces[] | select(.namespace==$n) | .healthy' >/dev/null 2>&1 &&
		ok "namespace $ns healthy" || bad "namespace $ns not healthy: $(printf '%s' "$inv" | jq -c --arg n "$ns" '.namespaces[]? | select(.namespace==$n)' 2>/dev/null)"
done

others=$(kubectl get pods -A --no-headers 2>/dev/null | awk '$1!~/^(kube-system|local-path-storage|sandbox-system|sbx-a|sbx-b|sbx-c|sandbox-dev-llm|multica-sandbox)$/{print $1"/"$2}')
[ -z "$others" ] && ok "no unexpected pods elsewhere" || echo "note pods outside this environment: $others"
exit $fail

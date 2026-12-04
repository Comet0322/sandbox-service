#!/usr/bin/env bash
# Samples the service's pods once a second for SECONDS and prints, per
# sample, how many exist per runtime (terminating ones included) and how
# many are terminating; at the end, per runtime, the peak and how many
# distinct pods were seen (= pods created during the watch, plus those that
# existed at its start). For warm pool and rollout proofs.
#
#   .claude/skills/verify-sandbox-service/scripts/watch-pods.sh 120 | tee "$OUT/pods.txt"
set -euo pipefail
secs=${1:?seconds}
seen=$(mktemp)
trap 'rm -f "$seen"' EXIT
declare -A peak
for ((i = 0; i < secs; i++)); do
	rows=$(kubectl get pods -A -l app.kubernetes.io/managed-by=sandbox-service \
		-o jsonpath='{range .items[*]}{.metadata.name} {.metadata.labels.sandbox-service/runtime} {.metadata.deletionTimestamp}{"\n"}{end}')
	printf '%s\n' "$rows" | awk 'NF{print $1" "$2}' >>"$seen"
	line=$(printf '%s\n' "$rows" | awk 'NF{n[$2]++; if($3!="")t[$2]++} END{for(r in n) printf "%s=%d(term %d) ", r, n[r], t[r]+0}')
	echo "$(date +%T) $line"
	while read -r rt c; do
		[ -n "$rt" ] || continue
		[ "${peak[$rt]:-0}" -ge "$c" ] || peak[$rt]=$c
	done < <(printf '%s\n' "$rows" | awk 'NF{n[$2]++} END{for(r in n) print r, n[r]}')
	sleep 1
done
echo "== summary over ${secs}s"
for rt in $(sort -u "$seen" | awk '{print $2}' | sort -u); do
	echo "$rt: peak ${peak[$rt]:-0}, distinct pods $(sort -u "$seen" | awk -v r="$rt" '$2==r' | wc -l)"
done

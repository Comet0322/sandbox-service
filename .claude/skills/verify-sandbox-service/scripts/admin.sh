#!/usr/bin/env bash
# GETs a path of a control replica's admin listener (:9090) through a
# short-lived port-forward, and prints the body.
#
#   .claude/skills/verify-sandbox-service/scripts/admin.sh /v1/admin/inventory
#   .claude/skills/verify-sandbox-service/scripts/admin.sh /metrics
set -euo pipefail
path=${1:?path, e.g. /v1/admin/inventory}
pod=$(kubectl -n sandbox-system get pods -l app.kubernetes.io/component=control --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')
port=$((19000 + RANDOM % 900))
kubectl -n sandbox-system port-forward "pod/$pod" "$port:9090" >/dev/null 2>&1 &
pf=$!
trap 'kill $pf 2>/dev/null || true' EXIT
for _ in $(seq 50); do curl -s -o /dev/null "http://127.0.0.1:$port/healthz" && break; sleep 0.1; done
curl -sS --max-time 10 "http://127.0.0.1:$port$path"

#!/usr/bin/env bash
# Removes everything up.sh deployed (the namespaces and their pods, and the
# model gateway's stand-in). The secrets in .state stay.
set -euo pipefail
for ns in sbx-a sbx-b sbx-c sbx-snapshot sandbox-system sandbox-dev-llm; do
	kubectl delete namespace "$ns" --ignore-not-found --wait=true --timeout=180s
done

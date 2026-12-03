#!/usr/bin/env bash
# Removes everything up.sh deployed (the namespaces and their pods). The
# secrets in .state stay.
set -euo pipefail
for ns in sbx-a sbx-b sbx-c sandbox-system; do
	kubectl delete namespace "$ns" --ignore-not-found --wait=true --timeout=180s
done

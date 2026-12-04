#!/usr/bin/env bash
# The SDK contract without kind: renders every response with the service's
# own code (internal/api TestWriteSDKFixtures) and has OpenSandbox's Go SDK
# and Python SDK parse them from a fake server. CI runs this.
#
#   test/sdk/fake.sh
#
# PYTHON names an interpreter that has test/sdk/python/requirements.txt
# installed; without it, uv provides one.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
pid=
cleanup() { [ -n "$pid" ] && kill "$pid" 2>/dev/null; rm -rf "$work"; }
trap cleanup EXIT
fixtures=$work/fixtures.json

(cd "$root" && SDK_FIXTURES=$fixtures go test -count=1 -run TestWriteSDKFixtures ./internal/api >/dev/null)
echo "== Go SDK"
(cd "$here/go" && SDK_MODE=fake SDK_FIXTURES=$fixtures go test -count=1 -v ./... | grep -E '^(---|ok|FAIL|PASS)|contract_test')

echo "== Python SDK"
if [ -n "${PYTHON:-}" ]; then
	py=("$PYTHON")
else
	py=(uv run --quiet --no-project --with-requirements "$here/python/requirements.txt" python)
fi
port=$((18200 + RANDOM % 500))
python3 "$here/python/fake_server.py" "$fixtures" "$port" & pid=$!
for _ in $(seq 50); do (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null && break; sleep 0.1; done
printf 'fake-%s' "$RANDOM" >"$work/access"
SDK_MODE=fake SDK_DOMAIN=127.0.0.1:$port SDK_ACCESS=$work/access "${py[@]}" "$here/python/contract.py"

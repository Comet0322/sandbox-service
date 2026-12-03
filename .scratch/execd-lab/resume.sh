#!/usr/bin/env bash
# Lab: a task's workspace snapshotted through execd and restored into a new pod;
# does the next task of the same issue continue there?
set -euo pipefail
# Runs on the sandbox-manager e2e harness (its deploy/k8s/e2e/lib.sh and kind namespace).
R=${SANDBOX_MANAGER_REPO:-$(cd "$(dirname "$0")/../../../sandbox-manager" && pwd)}
L=${LAB_OUT:-${TMPDIR:-/tmp}/execd-lab}; mkdir -p "$L"
. "$R/deploy/k8s/e2e/lib.sh"
SNAP=http://store.execd-lab.svc.cluster.local:8080/snap/resume-$run.tar.zst
BOOT=$(openssl rand -hex 32); BH=$(printf %s "$BOOT" | sha256sum | cut -d' ' -f1)
preflight
trap teardown EXIT
trap 'exit 130' INT TERM
bot_account a
ws=${workspaces[0]}
template "$image" | python3 -c '
import sys
y=sys.stdin.read()
snap, bh = sys.argv[1], sys.argv[2]
init = """  initContainers:
    - name: restore
      image: execd-lab:dev
      imagePullPolicy: Never
      command: ["sh", "-c", "if curl -sfS -o /tmp/s.tar.zst %s; then tar --zstd -xpf /tmp/s.tar.zst -C /home/pod && rm /tmp/s.tar.zst && echo restored; else echo no snapshot; fi"]
      securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
      volumeMounts: [{name: home, mountPath: /home/pod}, {name: execd-tmp, mountPath: /tmp}]
  containers:
""" % snap
execd = """    - name: execd
      image: execd-lab:dev
      imagePullPolicy: Never
      args: ["--init-auth"]
      env: [{name: EXECD_ACCESS_TOKEN, value: "sha256:%s"}]
      resources: {requests: {cpu: 50m, memory: 32Mi}, limits: {memory: 256Mi}}
      securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
      volumeMounts: [{name: home, mountPath: /home/pod}, {name: execd-tmp, mountPath: /tmp}]
  volumes:
    - {name: execd-tmp, emptyDir: {sizeLimit: 2Gi}}
""" % bh
y = y.replace("  containers:\n", init, 1).replace("  volumes:\n", execd, 1)
print(y)' "$SNAP" "$BH" >"$state/pod.yaml"
: >"$state/overrides.yaml"
start_manager SANDBOX_RUNTIMES=clean SANDBOX_HOLD_TIMEOUT=45s
watch_pods & watcher=$!
agent=$(make_agent resume "$(runtime clean)")

step "task 1 on a fresh pod"
issue=$(new_issue "resume lab" "$agent")
t1=$(wait_tasks "$issue" 1 completed 180)
p1=$(lease_pod "$t1")
c1=$(last_comment "$issue"); echo "task 1 on $p1: $c1"
adminctl -n "$NS" exec "$p1" -c daemon -- cat /home/pod/.multica/daemon.log > "$L/daemon-p1.log" || true

step "snapshot $p1 through execd"
adminctl -n "$NS" port-forward "pod/$p1" 44774:44772 >"$state/pf.log" 2>&1 & pf=$!; wait_for "execd through port-forward" 30 curl -fsS http://127.0.0.1:44774/ping
TOK=$(openssl rand -hex 32); H=sha256:$(printf %s "$TOK" | sha256sum | cut -d' ' -f1)
curl -fsS -X POST http://127.0.0.1:44774/internal/init -H "X-EXECD-ACCESS-TOKEN: $BOOT" -H 'content-type: application/json' \
	-d "{\"sandboxId\":\"$p1\",\"generation\":1,\"accessTokenHash\":\"$H\"}"; echo
CMD="set -e; cd /home/pod; ls -A | grep -vxE 'tmp|\.multica' > /tmp/list; echo entries: \$(cat /tmp/list | tr '\n' ' '); f=/tmp/s.tar.zst; tar --zstd -cpf \$f -T /tmp/list; ls -l \$f; curl -sfS -T \$f -H \"Content-Length: \$(stat -c %s \$f)\" $SNAP; echo uploaded"
curl -sS -X POST http://127.0.0.1:44774/command -H "X-EXECD-ACCESS-TOKEN: $TOK" -H 'content-type: application/json' \
	-d "$(jq -n --arg c "$CMD" '{command:$c, timeout:120000}')" | grep -oE '"(text|exit_code)":[^}]*' | grep -v pong
kill $pf
adminctl -n "$NS" exec "$p1" -c daemon -- sh -c 'cd /home/pod && find . -path ./tmp -prune -o -name "sandbox-fake-left-*" -print; ls workspaces 2>/dev/null; find . -maxdepth 4 -type d -name workdir' || true

step "replace the warm pod made before the snapshot; wait for $p1's hold to end"
for p in $(managed_pods); do [ "$p" = "$p1" ] || { echo "deleting warm $p"; k delete pod "$p" --wait=false; }; done
wait_for "$p1 deleted after its hold" 120 pod_gone "$p1"
restored_warm() { for p in $(managed_pods); do adminctl -n "$NS" logs "$p" -c restore 2>/dev/null | grep -q restored && [ "$(k get pod "$p" -o jsonpath='{.status.containerStatuses[?(@.name=="daemon")].ready}')" = true ] && echo "$p" && return 0; done; return 1; }
wait_for "a warm pod restored from the snapshot" 120 restored_warm
w=$(restored_warm); echo "restored warm pod: $w"

step "task 2 on the same issue"
comment "$issue" "continue"
t2=$(wait_tasks "$issue" 2 completed 180)
p2=$(lease_pod "$t2")
c2=$(last_comment "$issue"); echo "task 2 on $p2: $c2"
adminctl -n "$NS" exec "$p2" -c daemon -- cat /home/pod/.multica/daemon.log > "$L/daemon-p2.log" || true
adminctl -n "$NS" logs "$p1" -c daemon > "$L/daemon-p1.log" 2>/dev/null || true
adminctl -n "$NS" logs "$p2" -c restore || true
echo "RESULT p1=$p1 p2=$p2 restored=$w"

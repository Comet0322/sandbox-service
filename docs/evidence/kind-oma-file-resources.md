# Kind proof: a Session's file resource is placed under /data/attachments; one that cannot be placed is reported

Date: 2026-12-04, local kind cluster `sandbox-dev`.

## Versions

- OMA fork 26567da (branch `wip/opensandbox-work-idle-exit`): Environment Work
  places Session file resources and reports each one it cannot place.
- sandbox-service d2bd0b0 (branch `oma-file-resources`): the `oma` pod
  template gains emptyDir volumes at `/data` and `/mnt/session/uploads`. The
  run used the dev template with only its image switched to the one below.
- Sandbox image `oma-sandbox-claude:fix`
  (sha256:c58ee6378b878a7d80b63e5d6fea0229d1200b869997196b2a3b6f633ad8ee7b):
  node:22-slim, git, procps, `@agentclientprotocol/claude-agent-acp@0.94.0`,
  the trusted launcher and the runner bundle. The file placement runs on the
  host, so this image's runner needed no change.
- OMA main-node on the host, `SANDBOX_PROVIDER=opensandbox`, acp-sandbox
  agent (Claude Code over ACP); the pod runs as uid 1000.

## Run

1. Upload a 69-byte PNG through `POST /v1/files`:
   `file_8jdJlzJ-BEn-qWagPhrN7`, md5 `ee76702403cd15dbc71587365494cbe5`.
2. Create a Session with two file resources for that file:
   - mount path `/data/attachments/e2e-probe.png`, the path the Multica bridge uses;
   - mount path `/etc/oma-unwritable/e2e-probe.png`, which a non-root user
     cannot create.
3. Ask the agent to run `ls -l /data/attachments && md5sum ...`.

Session `session_b7F-9TU8DA20s7Ejjusl_`, sandbox
`sbx5a08e9cba1f5a1344156c600`, pod `sbx-b/dev-ff627dedac`.

Events:

```
session.warning   session_resources  2026-12-04T01:43:41.603Z
  File resource file_8jdJlzJ-BEn-qWagPhrN7 could not be placed at
  /etc/oma-unwritable/e2e-probe.png: OpenSandbox request failed (HTTP 500)
user.message
session.status_running
agent.tool_use {"command": "ls -l /data/attachments && md5sum /data/attachments/e2e-probe.png"}
agent.tool_result
agent.message
  total 4
  -rw-r--r-- 1 node node 69 Dec  4 01:43 e2e-probe.png
  ee76702403cd15dbc71587365494cbe5  /data/attachments/e2e-probe.png
session.status_idle {"type": "end_turn"}
```

Host log (Work dispatch): `operation":"session-files","status":"completed","durationMs":64`.

In the pod (`kubectl exec`):

```
1000
-rw-r--r-- 1 node node 69 Dec  4 01:43 e2e-probe.png
ee76702403cd15dbc71587365494cbe5  /data/attachments/e2e-probe.png
ls: cannot access '/etc/oma-unwritable': No such file or directory
```

## Result

- The attachment is in the pod at `/data/attachments/e2e-probe.png`, written
  as the pod's non-root user, byte for byte the upload (same md5).
- The agent read it with a plain `ls` and `md5sum`, with no fallback tool.
- The resource OMA could not place produced exactly one `session.warning`
  (source `session_resources`), naming the file, the path and the reason,
  and the run went on.
- An earlier run on the first version of the fix showed the warning twice:
  the host's warn hook publishes one too. The version above publishes one.

Before the fix, with the same resources, the pod had no `/data` and no
warning was emitted (the Multica e2e, `docs/evidence/e2e-kind.md` in the
Multica fork).

## Cleanup

The Session was archived: its sandbox was released and the sandbox-service
list was empty. OMA was stopped. Left in `sbx-b`: only the `oma` warm-pool pod.

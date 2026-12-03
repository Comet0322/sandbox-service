Type: lab report
Status: done (2026-12-03, run from sandbox-manager; moved here with the sandbox service)

# OpenSandbox execd in a sandbox pod: auth, snapshot, restore, resume

Question: can the sandbox service use OpenSandbox's execd, unmodified, as the in-pod agent through which it snapshots a pod's workspace, under Pod Security `restricted` (no CRD, no RuntimeClass); and does a task restored onto a new pod continue its issue's work and session?

Answer: yes, with four rules found below. Everything ran in the kind cluster `sandbox-dev`.

## Setup

- execd built from source, OpenSandbox commit `cc347f369d2161f7e7cdd88447ef179014a4046f` (Apache-2.0), `components/execd` only (`CGO_ENABLED=0 go build`), no bubblewrap or eBPF variant. Image: `Dockerfile.execd` (alpine with `curl`, GNU `tar`, `zstd`), user `1001:2000`.
- Steps 1 and 2: a namespace `execd-lab` with `pod-security.kubernetes.io/enforce: restricted`. The kind namespace `multica-sandbox` itself only enforces `baseline`.
- Object store stand-in: `nginx:1.27.5-alpine` accepting HTTP PUT (`dav_methods PUT`). MinIO's presigned URLs were not tested.
- Step 3: `resume.sh` (this directory), on sandbox-manager's e2e harness (`deploy/k8s/e2e/lib.sh` in that repository): the manager, Multica v0.11.0 and the fake-claude pod image, with execd as a second container in the pod template and a restore init container.

## Results

### 1. execd under `restricted`

Admitted with no warning. The pod: `runAsNonRoot`, uid 1001, `readOnlyRootFilesystem`, `capabilities: drop ALL`, `RuntimeDefault` seccomp, no service account token. execd needs a writable `/tmp` (an emptyDir). Its isolation probe finds no bubblewrap and reports isolation unavailable; commands, files and metrics work.

### 2. Authentication

| Case | Started with `--init-auth` only | Started with `--init-auth` and `EXECD_ACCESS_TOKEN=sha256:<sha256(bootstrap)>` |
| --- | --- | --- |
| `POST /command` before `/internal/init`, no token | **200, ran `id`** | 401 |
| `POST /internal/init` without the bootstrap token | 200 (first caller binds) | 401 |
| `POST /internal/init` with the bootstrap token | n/a | 200, bound |
| Bootstrap token after the bind | n/a | 401 |
| Bound token | 200 | 200 |
| Wrong or no token after the bind | 401 | 401 |
| Rebind with no token after the bind | 401 | 401 |
| The other container of the pod, via localhost, no token | 401 | 401 |

**Rule 1.** Start execd with a hashed verifier in `EXECD_ACCESS_TOKEN` and `--init-auth`. Without it, anyone who reaches port 44772 runs commands until the first `/internal/init`, and the first caller binds the pod. The environment holds only the hash, so whoever can read the pod spec (other teams in a shared namespace) learns nothing usable. The sandbox service needs the bootstrap token per pod; deriving it as HMAC(master secret, pod name) saves storing it.

### 3. Snapshot and restore

A workspace laid out like the daemon's (`.repos/app.git` bare cache, a worktree under `workspaces/<ws>/<task>/workdir` with an unpushed commit, untracked and dirty files, a symlink, `.claude/projects/*.jsonl`, 50 MiB of random data, `umask 077`) was snapshotted through execd's `/command` (tar, zstd, PUT) and restored by an init container in a new pod.

- Snapshot of 50 MiB: 0.3 s. Restore: the new pod was Ready 2.65 s after `kubectl apply`.
- Preserved: owner `1001:2000`, mode `600`/`700`, setgid directories, the symlink, the worktree's link to the bare repo, the branch, the unpushed commit, untracked files. A further commit works.
- Excluded and absent after restore: `tmp` and `.multica` (the daemon config holding the pod token).

**Rule 2.** Do not archive the volume's root `.`. An emptyDir's root is owned by root; a non-root restore cannot change its mode or times (`tar: .: Cannot change mode`, also with `--no-overwrite-dir`). Archive the top-level entries instead.

**Rule 3.** S3 and MinIO presigned PUTs need a `Content-Length`: stage the archive to a file first (the execd container's emptyDir must hold a whole snapshot), or upload in parts. The lab staged it.

**Rule 4.** Leave `.claude/skills` out of the snapshot, or copy the skills with `cp -R "$skills"/. "$dest"` in `deploy/pod/entrypoint-kube.sh`: today a restored `.claude/skills` makes the entrypoint's `cp -R` nest a second `skills` inside it (the restored agent listed a skill named `skills`).

### 4. A Multica task continues on a restored pod

Run 4 of `resume.sh` (exit 0, no pods left): clean runtime, hold 45 s.

1. Task 1 of an issue on `sandbox-c96e42e6ae`: the fake agent saw `earlier task files 0`.
2. Snapshot through execd (top-level entries `.cache .claude workspaces`, 87 KB).
3. The warm pods made before the snapshot deleted; the manager made a new one, which restored the snapshot. `sandbox-c96e42e6ae` deleted when its hold ended.
4. A comment queued task 2, which ran on the restored `sandbox-2cb315786f`. The agent saw `earlier task files 3` (the files task 1 left in its workdir, `~/.cache` and `~/.claude/projects`). The daemon's log on the new pod:

```
task context ... resume_session=true reuse_workdir=true
starting agent ... workdir=/home/pod/workspaces/e2e-2248342-5c35e3563ec4/e2e2-1-a085a5c12c4b/workdir resume_reachable=true
resuming session ... session_id=sandbox-fake-50
agent command ... args="[-p ... --resume <redacted>]"
```

Multica sent the prior work directory and session (same runtime, same agent, same issue), the daemon found the restored directory at the same path, kept the session and started the agent with `--resume`. Nothing in Multica or the manager changed. The fake agent ignores `--resume`; a real Claude Code reads the session from `~/.claude/projects/<encoded cwd>/`, which the snapshot carries at the same path.

## Not tested

- MinIO presigned URLs (signature, expiry, `Content-Length`), the 12-hour retention.
- NetworkPolicy: execd's ingress limited to the sandbox service.
- Large workspaces (GB): snapshot time, the staging space, the restore's share of pod start.
- A snapshot taken while a task runs (consistency), and concurrent snapshots.
- execd's memory under load; the upstream prebuilt image instead of our build.
- A security scan of execd and its dependencies (about 35,000 lines of Go: gin, client-go, and more).
- A real Claude Code or opencode resuming from a restored session.

## Reproduce

Run from a checkout of both repositories side by side (or set `SANDBOX_MANAGER_REPO`). `resume.sh` expects the `execd-lab` namespace with the store (a PUT-capable HTTP server at `store.execd-lab.svc.cluster.local:8080/snap/`) and the image `execd-lab:dev` loaded into kind (built from `Dockerfile.execd` with an `execd` binary next to it). It cleans up its own pods, agents, workspace and database; delete `execd-lab` afterwards.

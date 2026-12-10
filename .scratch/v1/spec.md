Status: implemented (2026-12-04); see the notes at the end for where the build differs from the first draft

# Sandbox service v1

A service that lends sandboxes on Kubernetes to any caller: create, pause to a snapshot, resume, expire and delete them, and reach into them through a gateway. The first two callers are the sandbox manager (Multica tasks) and OMA (open managed agents).

## Problem

Agents need disposable, isolated environments; their work must survive the environment being reclaimed; and the deployer has only partial Kubernetes permissions: pods in a few namespaces, nothing cluster-wide.

The sandbox manager creates one pod per Multica task through the Kubernetes API (its ADR 0009). That works, but:

- the code that creates and watches pods lives inside the manager, shaped by Multica;
- a pod's work is lost when its hold ends unless the agent pushed it;
- it uses one namespace's quota;
- OMA, whose harness runs outside the sandbox and only calls into it, cannot use it.

## Constraints

- Partial Kubernetes permissions: no CRDs, no RuntimeClass, no cluster-scoped objects or controllers; RBAC per namespace, on pods (and reading one Deployment). A ServiceAccount in one namespace may be bound in others.
- Capacity comes from several namespaces of one cluster.
- Pod Security `restricted`.
- NetworkPolicy may be used; Istio `Sidecar`, `AuthorizationPolicy` and `ServiceEntry` where the cluster runs Istio.
- Postgres and an S3-compatible object store (MinIO) are available.
- Nothing inside a sandbox holds a long-lived git or model credential; those stay with services outside it.

## Goals

1. One service for both callers, knowing neither: it has sandboxes, runtimes, activity and snapshots, never tasks, issues or sessions.
2. Work survives reclaiming: pause writes the sandbox's declared files to object storage and deletes its pod; resume brings them back in a new pod with the same sandbox ID.
3. Idle sandboxes pause on their own and wake on the next request, for pods (OpenSandbox supports this only for its microVM backend).
4. Capacity from several namespaces, each with its own health.
5. Runs under Pod Security `restricted` with per-namespace RBAC on pods only.
6. Highly available: any replica may die without losing a sandbox or its work.
7. OMA's existing OpenSandbox adapter (`packages/sandbox-adapter-opensandbox`, official JS SDK `@alibaba-group/opensandbox` 1.2.1) works against the service unchanged, with `OPENSANDBOX_RUNTIME=kubernetes`. Its certification test is v1's acceptance test for the API.

## Non-goals (v1)

- Memory or process state across pause and resume. A server running in a sandbox is gone after resume; the caller starts it again.
- Warm restore (writing a snapshot into an already-running warm pod). Resume always starts a new pod. Measure first (see Metrics).
- OpenSandbox's templates (`/templates`, Fast Sandbox only), credential vault, per-sandbox network policy API, egress sidecar, lifecycle hooks (`preStart`, `periodic`), `image` or `entrypoint` chosen per request.
- `env` for a workload's own entrypoint when execd runs beside it (see Create); execd as the workload's init process, which would allow it, is left for later.
- Browser access to sandbox ports (signed route tokens, previews). The gateway is built so it can be added.
- Activity from CPU use inside the sandbox.

## Prior art

- **OpenSandbox** (Apache-2.0, read at commit `cc347f3`). Its Kubernetes backend needs three CRDs and an operator with a ClusterRole, pauses by committing the container's root filesystem with a root Job on the node's containerd socket, and filters egress with a `NET_ADMIN` sidecar: none of that fits our constraints. We take its in-sandbox daemon **execd** unmodified, its **lifecycle API** shape (spec `specs/sandbox-lifecycle.yml`, version 0.1.0), its **ingress gateway** model, and the auto-pause rules of **OSEP-0024**.
- **kubernetes-sigs/agent-sandbox**: CRDs; its late binding of warm pods carries over.
- **sandbox-manager `internal/sandbox`**: pod creation from a template, watch, failure classification, owner references, adoption. It imports nothing else of that module and moves here as the starting point.
- **execd lab** (`.scratch/execd-lab/report.md`): execd under `restricted`, its bootstrap authentication, snapshot and cold restore of a Multica workspace, and a Multica task continuing on a restored pod with its work directory and session.

## Concepts

- **Sandbox**: what a caller creates and holds. It has a stable ID, a runtime, a state, an expiry, and at most one pod at a time. It outlives its pods.
- **Runtime**: an operator-defined kind of sandbox, in YAML: pod template, namespaces, warm pool, ports, snapshot paths, defaults. Callers choose a runtime by name; they cannot change its pod.
- **Incarnation**: one pod of a sandbox. Each resume makes a new one; its **generation** counts from 1.
- **Warm pod**: a pod of a runtime that belongs to no sandbox yet. A create binds one.
- **Snapshot**: the declared files of a sandbox, archived when it pauses.
- **Gateway**: the reverse proxy through which callers reach a sandbox's execd and ports. It records activity and wakes paused sandboxes.
- **Client**: a caller with an API key (the sandbox manager, OMA). A sandbox belongs to the client that created it.

## Architecture

```
 sandbox-manager ─┐                    ┌── Postgres (sandboxes, incarnations, snapshots)
 OMA ─────────────┤── control API ─────┤── MinIO (snapshot objects)
                  │   (lifecycle)      └── Kubernetes API (pods in namespaces A, B, C)
                  └── gateway ─────────────► sandbox pod ─ execd :44772, declared ports
```

One binary, two roles, deployed as two Deployments:

- **control** (`sandbox-service`): the lifecycle API, the warm pools, placement across namespaces, pause, resume, expiry and idle sweeps, the pod watch.
- **gateway** (`sandbox-gateway`): forwards requests to a sandbox's execd and declared ports, injects execd's token, records activity, wakes paused sandboxes. No Kubernetes rights.

Both are stateless beside Postgres; every replica serves every request.

### The sandbox pod

The runtime's template describes only the workload. The service adds:

| Added | Why |
| --- | --- |
| Name, labels `app.kubernetes.io/managed-by=sandbox-service`, `sandbox-service/instance`, `sandbox-service/runtime`, `sandbox-service/template` | Watch, placement, NetworkPolicy selection. Which sandbox a pod serves is in Postgres only (the service has no `patch` on pods). No caller metadata goes on the pod: anyone who can read pods in a shared namespace would see it. |
| `restartPolicy: Never`, owner reference to the namespace's anchor Deployment | As in sandbox-manager (issue 07 there) |
| Container `execd`: the pinned execd image, `--init-auth`, `EXECD_ACCESS_TOKEN=sha256:<sha256(bootstrap token)>`, the snapshot volume and its own `/tmp` emptyDir sized for one snapshot | Snapshot, exec, files, proxy. Lab rule 1: without the verifier, anyone reaching port 44772 runs commands before the first bind. |
| Init container `restore` (resumed incarnations only): runs execd, through which the service streams the snapshot in and unpacks it; it fetches nothing | Cold restore |
| The runtime's **credential**, when declared: a per-incarnation random value in the named env var of the named container | A value the workload uses to prove itself to its caller (the Multica daemon's pod token). Returned to the client once. |

The service refuses a template, at startup, that sets `hostNetwork`, `hostPID`, `hostIPC`, `hostPath` volumes, `privileged`, added capabilities, `automountServiceAccountToken: true`, or a container named `execd` or `restore`, or whose snapshot volume is not an emptyDir mounted in the workload container. Admission then checks the rest (`restricted`).

## Runtime configuration

```yaml
instance: prod                       # label value; two deployments sharing a namespace never touch each other's pods
namespaces:                          # placement order (fill the first, then the next)
  - name: sbx-a
    soft_cap: 40                     # our pods there at most; ResourceQuota is the hard limit
    owner: deployment/sandbox-pods   # anchor for owner references, in that namespace
  - name: sbx-b
    soft_cap: 20
    owner: deployment/sandbox-pods
clients:
  sandbox-manager: {key_file: /secrets/keys/manager, runtimes: [multica-pool, multica-clean]}
  oma:             {key_file: /secrets/keys/oma,     runtimes: [oma-workspace], default_runtime: oma-workspace}
runtimes:
  multica-clean:
    template: templates/multica.yaml
    namespaces: [sbx-a, sbx-b]       # a subset of the above, in order
    warm: 2
    max: 40                          # pods of this runtime, warm ones included, across namespaces
    start_timeout: 3m
    ports: []                        # ports the gateway forwards besides execd's
    credential: {container: daemon, env: SANDBOX_POD_TOKEN}
    expiry: {default: 24h, max: 168h}
    paused_ttl: 12h                  # a sandbox paused this long ends, snapshot and all
    snapshot:
      volume: home                   # an emptyDir of the template, mounted in the workload container
      include: [workspaces, .claude, .cache]
      exclude: [.claude/skills, .multica, tmp]   # the caller's knowledge: the daemon's token lives in .multica
      max_size: 2Gi
  oma-workspace:
    template: templates/oma.yaml     # image with Node.js, sh and tail; command tail -f /dev/null; workingDir on a writable volume (/workspace)
    namespaces: [sbx-b]
    warm: 1
    max: 20
    ports: [3000]                    # ranges allowed: OMA's harness-in-sandbox relays use 45000-64999
    snapshot: {volume: work, include: [.], max_size: 2Gi, retain: 12h}   # "." means every top-level entry, never the volume root itself
    expiry: {default: 8h, max: 72h}
    paused_ttl: 12h
    idle_policy:                     # default for creates that send none; see Idle
      idle_timeout: 15m
      on_idle: pause
      wake_on_access: true
```

Changing a runtime applies to pods created afterwards. Warm pods of an old template are replaced as they are used or reach `warm_max_age` (default 24h).

## API

HTTP/JSON under `/v1`, following OpenSandbox's lifecycle spec 0.1.0 where v1 implements it. The spec's response schemas live in `api/opensandbox` (extracted from upstream), every response is checked against them, and OpenSandbox's SDKs are run against the service (`test/sdk`); clients pin a version.

Authentication: `OPEN-SANDBOX-API-KEY: <key>` as in OpenSandbox. A key identifies a client; a client sees only its own sandboxes and snapshots and creates only its runtimes.

Choosing the runtime: `extensions.runtime`, else the client's `default_runtime`. OpenSandbox's fields that describe the pod are accepted only where they agree with the runtime, so an unchanged OpenSandbox client works while the operator keeps the pod:

| Field | Accepted when | Otherwise |
| --- | --- | --- |
| `image.uri` | equal to the image of the runtime's workload container | `400` naming the runtime's image |
| `entrypoint`, `resourceLimits`, `resourceRequests` | always, and ignored: the template's values are used (OpenSandbox's SDK sends its defaults on every create) | |
| `snapshotId` | a `Ready` snapshot of the same client and runtime: the new sandbox starts from it (cold restore) | `404` / `409` |
| `env` | always (see Create) | |
| `volumes`, `networkPolicy`, `credentialProxy`, `templateId`, `platform`, `secureAccess`, hooks | never | `400` naming the field |

| Endpoint | v1 |
| --- | --- |
| `POST /sandboxes` | Yes, fields as above; `timeout`, `metadata`, `lifecycle.idlePolicy`, `lifecycle.renewalPolicy` honoured. Returns `202` with the sandbox `Pending`. When the runtime declares a credential, `extensions.credential` on the create response and on `GET` carries the current pod's value. Header `Idempotency-Key` (extension): the same key from the same client within 24h returns the same sandbox, credential included. |
| `GET /sandboxes`, `GET /sandboxes/{id}` | Yes. Filter by state and metadata. `extensions.namespace`, `extensions.generation`, `extensions.runtime` added, all strings (`extensions` is a map of strings in the spec). |
| `DELETE /sandboxes/{id}` | Yes. `204`; `Stopping`, then `404` once the pod and snapshot are gone. |
| `PATCH /sandboxes/{id}/metadata` | Yes |
| `POST /sandboxes/{id}/pause` | Yes. `202`; `Pausing` → `Paused`. |
| `POST /sandboxes/{id}/resume` | Yes. `202`; `Resuming` → `Running` in a new pod. The response carries the new incarnation's `extensions.credential`. |
| `POST /sandboxes/{id}/snapshots` | Yes: archive the sandbox's declared files now, without pausing. `202` with the snapshot's `id`; the sandbox stays `Running`. The snapshot is the client's, kept until `snapshot.retain` or deleted, even after its sandbox is gone. Files only: no image, no memory. |
| `GET /snapshots`, `GET /snapshots/{id}`, `DELETE /snapshots/{id}` | Yes, for the client's own snapshots: state (`Creating`, `Ready`, `Failed`), size, source sandbox, expiry. |
| `POST /sandboxes/{id}/renew-expiration` | Yes |
| `GET /sandboxes/{id}/endpoints/{port}` | Yes, for execd's port and the runtime's ports: the gateway URL and, in `headers`, the routing header and a route token (see Gateway). The SDK sends the returned headers on every call to the endpoint. `use_server_proxy` and `expires`: `400`. |
| `/templates*`, `/networkpolicy`, `/credential-vault*`, `/diagnostics/*`, `/metrics/events` | `501` |

States are OpenSandbox's: `Pending`, `Running`, `Pausing`, `Paused`, `Resuming`, `Stopping`, `Terminated`, `Failed`, each with a machine `reason` and a message in words.

Operator endpoints on a separate loopback listener (as the manager's admin API): runtimes and namespaces with their health, warm pools, sandboxes by state, recent failures.

## Lifecycle

### Create

1. Check the client, the runtime, the budget (`max`, namespace soft caps). Over budget: `429` with the reason.
2. Record the sandbox `Pending` (Postgres) with its expiry.
3. Take a ready warm pod of the runtime, or create a pod (placement below).
4. Bind: `POST /internal/init` on the pod's execd with the bootstrap token, the sandbox ID, the generation and the hash of a fresh execd token. The pod gets the label `sandbox-service/sandbox=<id>`.
5. `Running` once the pod is Ready (every container's readiness probe, so a workload probe in the template counts) and execd answers.

A pod that does not become Ready within `start_timeout` is deleted and the next one tried; after `start_failures` in a row (or one permanent failure, classified as in sandbox-manager's `failure.go`) the namespace is unhealthy and placement skips it. The sandbox fails only when no namespace can take it.

Readiness here is the pod's. A caller that needs more (the manager waits for the daemon to register with it) waits for that itself.

`env` from the create goes into the bind (`/internal/init` `envs`), so it reaches every process execd starts (OMA's commands) but not the template's own entrypoint, which started with the pod. Per-command `envs` on execd's `/command` stay available on top. The service keeps the create's `env` encrypted in Postgres (payload key, as the manager's dispatch record) to bind it again after a resume, and deletes it with the sandbox. Values are never logged or returned. Secrets put here are readable by everything in the sandbox, the agent included; the runtimes' git and model access stays with the git MCP and the LLM gateway.

### Snapshot (checkpoint)

The same archive as a pause's step 1 and 2 below, while the sandbox keeps running: files being written meanwhile may be caught half-written, so a client checkpoints at a quiet moment (the manager: when a task has ended). One snapshot at a time per sandbox; a second request while one runs returns the running one. A client snapshot lives until `snapshot.retain` (runtime, default 12h) or `DELETE /snapshots/{id}`, independent of its sandbox, so a client may delete the sandbox and later create a new one from the snapshot (`snapshotId`), as OMA's `checkpoint_restore` does. The snapshot a pause takes belongs to the sandbox: resume restores it, and it goes with the sandbox.

### Pause

1. `Pausing`. Stop (`SIGSTOP`) every process execd's PID namespace holds but the execds (a template's `shareProcessNamespace` shows the service's own), through the execd clients use (the workload container's in workload mode, the sidecar's in sidecar mode, where the template's own container stays out of reach), so nothing writes while tar runs; tar's "file changed" (exit 1) then fails the pause. Stopped, not killed: in workload mode execd ends the container when its entrypoint exits. Snapshot through execd: list the included top-level entries minus the excluded ones (lab rule 2: never the volume root), `tar --zstd` into execd's `/tmp`, refuse above `max_size`; the service downloads it through execd's file API and streams it to MinIO, checking its size and sha256, then deletes the staged file. The pod never reaches MinIO (v0.5.1; before, it `PUT` to a presigned URL).
2. Record the snapshot (object key, size, digest, generation).
3. Delete the pod. `Paused`.

A failure before the stop leaves the sandbox `Running` with the reason (as OpenSandbox); a failure in 1 or 2 after the stop continues (`SIGCONT`) the processes that attempt stopped, keeps the pod and leaves the sandbox `Running` with `PAUSE_FAILED`, as OpenSandbox's KeepFS failure handling (OSEP-0015). Only when the continue fails, or a retry after a replica crashed finds an earlier attempt's pause snapshot (it may have stopped them), does the pause delete the pod and leave the sandbox `Failed` (`PAUSE_FAILED`); activity no longer cancels it once stopped. While `Pausing`, the gateway forwards nothing: a request waits as for a paused sandbox (served when the sandbox is `Running` again, woken after the pause if its policy allows). An auto-pause is cancelled when a request arrives before the stop.

### Resume

1. `Resuming`. Create a pod (never a warm one) whose `restore` init container runs execd on the service port and waits. The service binds it (bootstrap token, this incarnation's ticket), streams the object from MinIO into it (execd's upload), checks its sha256, unpacks it with `--no-overwrite-dir`, and writes a status file that ends the container: `ok`, or `failed`, which fails the pod as any pod that fails to start.
2. Bind as in create, generation + 1. `Running`.

A restore that fails leaves the sandbox `Paused` with the reason; resume may be retried. Endpoints must be resolved again after a resume (the pod changed).

### Expiry and deletion

- `expiresAt` from `timeout` or the runtime default, capped by `expiry.max`; `renew-expiration` moves it.
- The clock runs while paused. A sandbox paused longer than `paused_ttl`, or past `expiresAt`, ends: `Stopping`, pod and snapshot deleted, `Terminated`.
- Terminated records are kept 30 days for the operator, then deleted.

## Idle: auto-pause, renew and wake

Follows OSEP-0024 and OSEP-0009, for pods.

- **Opt-in.** A sandbox pauses on its own only with an `idlePolicy` from the create or its runtime. No policy, or an unreadable one, is never auto-paused.
- **Activity** is what the gateway forwards to the sandbox, recorded per sandbox at most every 10 s (`last_activity_at`). Calls to the control API about the sandbox do not count. A workload that talks to its caller directly (the Multica daemon talks to the manager) produces no activity: such callers pause explicitly instead.
- **Sweep.** Any control replica: `Running` sandboxes with a policy whose last activity is older than `idleTimeoutSeconds`, not expired, taken with `FOR UPDATE SKIP LOCKED`, verified again, then the `activeProbe` if declared (an HTTP GET to that port and path through the pod; anything but a clear "idle" answer keeps it running), then pause.
- **Renew on access.** With a `renewalPolicy`, forwarded traffic moves `expiresAt` to `max(now + extendSeconds, expiresAt)`, at most once a minute per sandbox.
- **Wake on access.** A request for a `Paused` sandbox whose policy allows wake starts a resume, or joins one already running (one flight per sandbox per gateway replica), and is parked until `Running` or its budget ends. Parked requests are bounded per sandbox and per replica; beyond that, or on timeout, `503` with `Retry-After` and the header `OpenSandbox-Wake: expired`, which proves the request never reached the sandbox so the client may retry it, even a command. A sandbox past expiry answers `404`.

## Gateway

- Routing as OpenSandbox's ingress: header `OpenSandbox-Ingress-To: <sandbox-id>-<port>`, or path `/<sandbox-id>/<port>/<path>`.
- Authentication by **route token**, not the API key: `GET /endpoints/{port}` returns it in `headers` (`Sandbox-Route-Token`), HMAC(master, client, sandbox ID, port). It has no expiry of its own (the SDK caches endpoints); it stops working when the sandbox ends. OpenSandbox's SDK sends an endpoint's headers on every call, and the API key never leaves the control plane's callers. A token opens one port of one sandbox: execd's, or one of the runtime's `ports`.
- The gateway adds `X-EXECD-ACCESS-TOKEN` for execd, so clients never hold execd tokens. It derives the token (below), stores nothing.
- HTTP, server-sent events and WebSocket stream both ways without buffering; execd's `/command` output and PTY sessions pass through.
- Resolution: sandbox → incarnation → pod IP from Postgres, cached a few seconds and dropped on a connection error or a generation change.

## Secrets and tokens

| Value | Who holds it | How |
| --- | --- | --- |
| Client API keys | the client; the service holds their hashes | Secret files |
| Master secret | control and gateway replicas | Secret |
| Bootstrap token of a pod | derived: HMAC(master, "bootstrap", pod name); the pod only has its SHA-256 | lab: binds once, then stops working |
| execd token of an incarnation | derived: HMAC(master, "execd", sandbox ID, generation); execd only has its hash | the gateway and control compute it, never store it |
| Credential of an incarnation | the workload (env) and the client (create or resume response); the service keeps nothing | derived: HMAC(master, "credential", pod name), so any replica can return it when it binds a warm pod or finishes a resume |
| MinIO keys | control only | no URL or route to MinIO reaches a pod: control moves every snapshot byte through execd |
| Snapshot objects | MinIO bucket, keys `<instance>/<sandbox-id>/<snapshot-id>.tar.zst` | server-side encryption if MinIO offers it; a bucket lifecycle rule (14 days) as a backstop to the service's deletion |
| A create's `env` | Postgres, encrypted with the payload key | bound again after each resume; deleted with the sandbox |

## Placement across namespaces

As sandbox-manager issues 06 and 07, moved here:

- Namespaces in configured order; skip unhealthy ones and those at their soft cap (counted from the watch); create in the first; a capacity refusal from Kubernetes (quota, forbidden) marks it and tries the next in the same call.
- Health per namespace: a permanent failure or `start_failures` failures in a row make it unhealthy; then one probe pod at a time until one starts. Kept in each replica's memory, relearnt by a new replica.
- Each namespace's prerequisites, checked at startup and shown as its health: the RoleBinding, the anchor Deployment, the image pull secret the template names.
- A runtime's warm pods are spread over its namespaces in the same order.

## High availability

- Control replicas share Postgres and take no leader. A change to one sandbox locks its row; its generation fences pod operations (a pod of an older generation is deleted, never adopted).
- Sweeps (warm top-up, idle, expiry, start timeouts, orphans) run on every replica over rows taken with `FOR UPDATE SKIP LOCKED`, so each row is handled once.
- Every replica watches the pods of its instance in its namespaces. A pod with no live row is deleted; a row whose pod is gone fails that incarnation: a `Running` sandbox becomes `Failed` (reason: lost pod), or `Paused` again if it was resuming.
- Kubernetes calls are idempotent: names are chosen before the call and recorded; a retry after a timeout finds the pod.
- Gateway replicas are stateless; wake flights are per replica, and a resume started by another replica is joined through the row's state.

## Network

Rendered from the runtime configuration by the deployment tooling (the service has no rights on these objects):

- **NetworkPolicy** per namespace: sandbox pods accept ingress only from gateway and control pods (execd's port, the runtime's ports); egress to DNS (none in the strict setup) and what each runtime declares, never MinIO (the manager for Multica pods, git MCP, LLM gateway).
- **Istio** per namespace: a `Sidecar` with `outboundTrafficPolicy: REGISTRY_ONLY`, and a `ServiceEntry` per external host a runtime may reach. Under `restricted`, the mesh must use the Istio CNI plugin (`istio-init` needs `NET_ADMIN`); to confirm with the platform team.
- The control API and the gateway are reachable from the callers' namespaces only.

## Observability

- Metrics: sandboxes by runtime and state; warm pods ready and wanted; namespace health; create, pause and resume durations by stage (accepted, scheduled, running, execd ready; for resume also image cached or not, and snapshot size); snapshot size and duration; pause failures by reason; wake requests parked, served and rejected.
- Audit log (JSONL): every Kubernetes action and state transition with sandbox, generation, client, reason.
- Logs never contain tokens or credentials.

## Deployment

- Deployments `sandbox-service` (control) and `sandbox-gateway`, two replicas each, one image.
- Postgres database; MinIO bucket; Secrets: master secret, payload key, client key hashes, MinIO keys, database URL.
- Per sandbox namespace, one bundle: Role (`pods`: create, delete, get, list, watch; `deployments`: get, on the anchor only), RoleBinding to the service's ServiceAccount, the anchor Deployment (`replicas: 0`), NetworkPolicies, Istio objects.
- execd image built here from a pinned OpenSandbox commit (execd only, no bubblewrap or eBPF variant), scanned before each bump.

## How the callers use it

### sandbox-manager

| Today | With the service |
| --- | --- |
| `internal/sandbox` creates and watches pods | a client of this API, pinned to its version |
| a pod per task; held for its key, then deleted | a sandbox per key (issue or chat session) of the runtime, recorded in the manager's Postgres; a task without a key gets a sandbox deleted after it |
| hold timeout | when a task ends, the manager snapshots the sandbox (`POST /sandboxes/{id}/snapshots`); when the hold ends, it pauses it. A sandbox whose pod was lost (`Failed`) is replaced by a new one created from that snapshot (`snapshotId`), so the work survives |
| a new task of a key whose pod is gone starts afresh | the manager resumes the key's sandbox and waits for its daemon to register |
| pod token set by the manager at create | the runtime's credential, returned on create and resume; the manager authenticates the daemon with it |
| `SANDBOX_MAX_PODS`, warm pods | the runtime's `max` and `warm`; the manager's fair share still decides which workspace claims |

No idle policy: the daemon's traffic never passes the gateway.

### OMA

Read at OMA commit `b51ca89` (`refs/open-managed-agents`). OMA keeps its harness (default `pi`) on its own host and calls into a sandbox per session: `exec` (execd `/command`), `readFile` / `writeFile` (execd files), lease renewal, `suspend` / `resume`, `checkpoint` / `restore`. It already has an OpenSandbox adapter on the official JS SDK, so it needs no code of ours:

```
SANDBOX_PROVIDER=opensandbox
OPENSANDBOX_DOMAIN=<control API host:port>
OPENSANDBOX_API_KEY=<OMA's client key>
OPENSANDBOX_RUNTIME=kubernetes        # pause keeps files only, as ours
SANDBOX_IMAGE=<the oma runtime's image>
```

What the adapter sends and needs, and where the spec meets it:

| Adapter | Here |
| --- | --- |
| `Sandbox.create` with `image`, `entrypoint: [tail, -f, /dev/null]`, `resource` {cpu, memory}, `metadata` (session label), `timeout` | accepted when they agree with the runtime (API) |
| execd at `getEndpoint(44772)`, endpoint `headers` honoured; `/ping` before use | route token in `headers` |
| `renew` on active use; `suspend` = renew, then `pause`; `resume` = `resume`, then renew | as OpenSandbox; the clock runs while paused |
| `checkpoint` = `createSnapshot` polled to `Ready`; `restore` = `Sandbox.create({snapshotId})` | client snapshots and `snapshotId` |
| commands in the image's `WORKDIR` or `/workspace`, probed with `pwd` | the template's `workingDir`, on a writable volume |
| stdio relays (`spawnDuplexProcess`): a Node relay on a random port 45000-64999 | the runtime's `ports` range |
| env via per-command `envs`; git credentials scoped to `git` commands; vault placeholders substituted by OMA's own gateway | nothing of ours |

OMA's own idle pause calls `pause` after its `idleMs`; our idle policy is not needed for it but may back it up. Acceptance: OMA's `test/opensandbox-certification.e2e.test.ts` against the kind deployment.

## Testing

- Unit tests with fakes of Kubernetes, Postgres-backed store tests, and an import test keeping the API, the store and Kubernetes code apart.
- kind, with a generic workload (busybox) and the built execd image, no Multica: create from warm pool; exec, files and SSE through the gateway; pause and resume keep files, owners, modes, symlinks and a git worktree; auto-pause after idle and wake on a parked request; renew on access; expiry while paused; a namespace with a broken pull secret skipped; a second namespace taking over at the first's cap; killing a control replica during a create and during a pause, and a gateway replica during a parked wake; no pod or snapshot left after delete.
- The manager's end-to-end scenarios move onto the service in the manager's repository.

## Delivery

Each milestone ends with its kind scenarios green.

1. **Pods.** Runtime config, templates and checks, multi-namespace placement and health, warm pools, create, delete, expiry, the watch, Postgres, the control API without pause. Moves `internal/sandbox` from sandbox-manager.
2. **Gateway.** Routing, route tokens, execd token injection, streaming, client isolation. OMA's adapter creates, runs commands, reads and writes files.
3. **Pause and resume.** Client snapshots, pause to MinIO, cold restore, create from `snapshotId`, credentials per incarnation, `env` bound again after resume. OMA's certification test passes.
4. **Idle.** Activity, auto-pause, renew on access, wake on access.
5. **HA.** Two replicas of each role under the kill scenarios.
6. **sandbox-manager on the service** (in that repository): its client, keys mapped to sandboxes, hold ending in pause.

## Open questions

1. Does the target cluster run Istio with the CNI plugin, and at which Pod Security level are its namespaces? Designed for `restricted`; the Istio objects are optional.
2. Resume latency in the target cluster, with and without the image cached on the node; decides whether warm restore is needed.
3. **A harness inside the sandbox (Claude Code through OMA's `acp-sandbox`) does not run through OMA's OpenSandbox adapter** (found by a spike at OMA b51ca89, 2026-12-04). OMA places an in-sandbox harness on Environment Work, which launches a runner through `SandboxPort.startManagedProcess` and refuses a sandbox without it ("Sandbox lacks safe native management launch", `packages/control-plane-node/src/lib/node-session-sandbox.ts`). Only OMA's E2B adapter implements it, with a trusted launcher under `/opt/oma-managed` in the template. Two ways, not chosen: (a) the OpenSandbox adapter gains the managed launch (OMA issue #582, open, no PR; it could be contributed); (b) OMA reaches this service through its E2B adapter, which needs an E2B-compatible API (`E2B_API_URL`, `E2B_SANDBOX_URL`). Either way the runtime's image needs more than execd: Node, OMA's `openma-acp-work-item` runner and the harness inventory (`OPENMA_ACP_HARNESSES`); and `PUBLIC_BASE_URL` of OMA must be reachable from the sandbox. The default `pi` harness (loop on the OMA host, tools in the sandbox) works today and is what `test/oma` proves.

Settled: the manager checkpoints at a task's end through the API (`POST /sandboxes/{id}/snapshots`); no data classification applies to snapshots, retention is `paused_ttl` (12h first figure); `env` per create is honoured for what execd starts.

## Notes from the build (2026-12-04)

- **execd modes.** `execd: sidecar` runs clients' commands in execd's own container; `execd: workload` (the default, as OpenSandbox's Kubernetes provider) copies execd into the workload container (an init container) and starts it beside the workload's command, so commands run in the workload's image, as OMA needs. A sidecar execd on port 44773 always serves the service's snapshots, since a workload image may lack GNU tar, zstd and curl.
- **Credential** is derived from the pod's name, so any replica returns it; it changes with every incarnation.
- **Leases**: a replica holds a sandbox in flight for 30 seconds, extended while it works; a replica that dies leaves the work to another when the lease runs out.
- **Snapshots** list the include paths' top-level entries (never the volume root), stage the archive under execd's `/tmp` (sized for `max_size`), and upload with its length; `**/x` excludes `x` at any depth, as in `.gitignore`.
- **Namespaces** the service cannot list pods in are unhealthy from the start and probed again at most every 30 seconds.
- **MinIO** no longer publishes server images; the kind environment builds one from source (`deploy/dev/Dockerfile.minio`).
- **OMA certification**: its test 2 expects a pause to keep processes (Docker, Fast Sandbox); `test/oma/files-only-pause.cert.test.ts` is the same flow for a pause that keeps files.

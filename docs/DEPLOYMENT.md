# Deploying the sandbox service

What you need, in order, to run the service in a cluster where you have only
namespace-level permissions. Every file named here is in `deploy/`.

## What you need

| Thing | Notes |
| --- | --- |
| A namespace for the service | Two Deployments (control, gateway) and their Services |
| One or more namespaces for sandbox pods | You (or an administrator) apply one bundle per namespace: Role, RoleBinding, an anchor Deployment, NetworkPolicies |
| Postgres | A database the service may create tables in; it migrates itself at start |
| An S3-compatible bucket | MinIO or any S3 API; keys that may read, write and delete objects in it (and create it, if it does not exist) |
| A registry | For three images: the service, execd and the egress proxy |
| Istio, or another way to check callers | For the sandboxes themselves NetworkPolicy is enough; with Istio, see [Istio](#istio). The model gateway must accept only OMA's identity: see [Required: OMA sandboxes never reach the model gateway](#required-oma-sandboxes-never-reach-the-model-gateway) |

The service never needs cluster-scoped objects, CRDs or RuntimeClasses. In
each sandbox namespace its ServiceAccount may only `create`, `delete`, `get`,
`list` and `watch` pods, `get` the anchor Deployment, and `get`, `list` and
`watch` NetworkPolicies (read only, for the [egress check](#egress)). Every pod it creates
passes Pod Security `restricted` if the template does.

## 1. Build the images

Build from a release tag (see [CHANGELOG.md](../CHANGELOG.md)); all three
images carry the release's version as their tag:

```bash
git checkout v0.9.0
docker build -t registry.example.internal/sandbox-service:v0.9.0 .
docker build -f Dockerfile.execd -t registry.example.internal/sandbox-execd:v0.9.0 .
docker build -f Dockerfile.egress-proxy -t registry.example.internal/egress-proxy:v0.9.0 .
docker push registry.example.internal/sandbox-service:v0.9.0
docker push registry.example.internal/sandbox-execd:v0.9.0
docker push registry.example.internal/egress-proxy:v0.9.0
```

Image tags:

| Image | Tag | Built from |
| --- | --- | --- |
| `sandbox-service` | `vX.Y.Z`, the git tag | `Dockerfile` at that tag |
| `sandbox-execd` | `vX.Y.Z`, the same git tag | `Dockerfile.execd` at that tag, so the execd commit is the `OPENSANDBOX_COMMIT` the CHANGELOG names for that version |
| `egress-proxy` | `vX.Y.Z`, the same git tag | `Dockerfile.egress-proxy` at that tag (from v0.4.0) |

A tag is never rebuilt or moved: a fix is a new version. Set the overlay's
`images:` to the service and egress-proxy tags and `execd.image` in `config.yaml` to the execd
tag of the same version. Builds that are not releases (kind, branches) use
another tag (`dev`, the commit), never a `v` one.

`Dockerfile.execd` builds OpenSandbox's execd from the security fork
(`Comet0322/OpenSandbox`, branch `security/main-<upstream sha>[-rN]`), at the
commit pinned in its `OPENSANDBOX_COMMIT`. The fork is upstream plus fixes
for the company's scanners only (renamed Go identifiers, a hardened native
launcher, no hard-coded credentials; env names, headers and wire strings
unchanged); its `SECURITY-FORK.md` lists them and how to replay them on a
newer upstream. Inside the company, point the build at the internal mirror
of the fork, at the same commit:

```bash
docker build -f Dockerfile.execd \
  --build-arg OPENSANDBOX_REPO=https://git.example.internal/mirrors/OpenSandbox.git \
  -t registry.example.internal/sandbox-execd:v0.4.0 .
```

Scan both images before use, and again after bumping the commit
([ADR 0002](adr/0002-execd-from-the-security-fork.md)).

## 2. Prepare each sandbox namespace

The Multica namespaces (the example's `team-a-sandboxes`, `team-b-sandboxes`):

```bash
INSTANCE=prod \
RUNTIME_EGRESS="multica-clean=deploy/examples/egress-multica.yaml multica-pool=deploy/examples/egress-multica.yaml" \
  deploy/namespace/render.sh team-a-sandboxes sandbox-system | kubectl apply -f -
```

OMA's namespace (`team-b-oma-sandboxes`), with no model egress:

```bash
INSTANCE=prod \
RUNTIME_EGRESS="oma=deploy/examples/egress-oma.yaml" \
SANDBOX_SERVICE_ACCOUNTS=oma-sandbox \
  deploy/namespace/render.sh team-b-oma-sandboxes sandbox-system | kubectl apply -f -
```

`SANDBOX_SERVICE_ACCOUNTS` creates the service accounts runtime templates
name (`serviceAccountName`; the OMA example uses `oma-sandbox`), with no
token and no permissions. They must exist before the service can create
those pods.

The bundle allows sandbox pods to receive traffic only from the service's
pods, and to reach only DNS and the egress proxy (its pods in the service
namespace, the second argument, on `PROXY_PORT`, default 3128). Never the
object store: the service moves every snapshot byte itself, through execd.
`EGRESS_PROXY=none` leaves the proxy out, `DNS_EGRESS=none` leaves DNS out,
and `INGRESS_PORTS` (space
separated ports or `lo-hi` ranges) limits the traffic received to those
ports: the strict setup, `deploy/strict/README.md`. Each `runtime=file` pair of `RUNTIME_EGRESS` adds a NetworkPolicy that
gives that runtime's pods, and only those (selected by their
`sandbox-service/runtime` label), the egress rules in the file: its infra,
for Multica pods the sandbox manager, the git MCP and the model gateway; for
OMA pods the OMA control plane and the git gateway. The same file is the
runtime's `infra_egress` in `config.yaml`, so the service checks against
what was rendered. No file opens the internet: that goes through the proxy.
`INSTANCE` (the config's `instance`) narrows those policies to this
deployment's pods; set it whenever another deployment shares the namespace.
`EXTRA_EGRESS_FILE` is gone (render.sh refuses it): egress for every pod in
a namespace is what the [egress check](#egress) refuses. So are
`OBJECT_STORE_NAMESPACE`, `OBJECT_STORE_CIDR` and `OBJECT_STORE_PORT`
(v0.5.1). The Role also reads NetworkPolicies (`get`, `list`, `watch`).

### Required: OMA sandboxes never reach the model gateway

OMA calls the model gateway on a sandbox's behalf and adds the task id
header (`x-oma-*`) the gateway bills and audits by. The header can be
trusted only if a sandbox cannot call the gateway itself, with any header
it likes. Both of these are required, not optional:

1. **OMA sandboxes cannot reach the model gateway.** Give the `oma` runtime
   namespaces of its own, rendered with `egress-oma.yaml` and nothing that
   opens the gateway: no `EXTRA_EGRESS_FILE` that does, no other runtime's
   egress file. Mark every runtime whose pods call the gateway with
   `model_egress: true` in `config.yaml`. The service refuses to start when a
   namespace holds runtimes with `model_egress` and without it, which keeps
   OMA out of the namespaces the Multica runtimes are rendered for. With
   `network_policy` set, a policy that gives OMA's pods more than
   `egress-oma.yaml` (its `infra_egress`) makes `oma` unhealthy. It cannot
   tell a wrong `infra_egress`: OMA's namespace rendered with the gateway in
   both the file and the config is not caught. Check the rendered bundle
   (`kubectl get networkpolicy -n <oma namespace> -o yaml`) when you change it.
2. **The model gateway accepts only OMA's identity** for requests that carry
   the task id header: an Istio `AuthorizationPolicy` on the gateway that
   allows OMA's service account (and refuses `oma-sandbox`), or an equivalent
   such as mTLS client certificates only OMA holds. NetworkPolicy alone is
   one mistake away from open.

If you cannot create Roles in a namespace, give the rendered YAML to whoever
can. A namespace the service cannot list pods in is reported unhealthy at
start (log line `namespace unhealthy`) and skipped; the others keep working.

## 3. Configure

Copy `deploy/examples/` into your deployment repository:

- `config.yaml`: namespaces in placement order, clients, runtimes, and
  `runtimes_version` (see [Changing runtimes](#changing-runtimes-and-rolling-out)).
  Every `PLACEHOLDER` needs a value.
- one pod template per runtime (`multica-pod.yaml`, `oma-pod.yaml`): the
  workload only. The service adds labels, owner, execd and its volumes. It
  refuses a template with `hostPath`, `privileged`, added capabilities, host
  namespaces, a service account token, or no `runAsUser`.
- `kustomization.yaml`: the overlay.

Create the Secret the service reads:

```bash
openssl rand -hex 32 > master-key
openssl rand -hex 32 > payload-key
openssl rand -hex 32 > client-manager   # give this to the sandbox manager
openssl rand -hex 32 > client-oma       # give this to OMA
openssl rand -hex 32 > client-git-gateway   # give this to the git gateway
kubectl -n sandbox-system create secret generic sandbox-service-secrets \
  --from-file=database-url --from-file=master-key --from-file=payload-key \
  --from-file=s3-access-key --from-file=s3-secret-key \
  --from-file=client-manager --from-file=client-oma --from-file=client-git-gateway
```

`master-key` derives every token the service hands out; all replicas share
it, and changing it invalidates every route token and cuts the gateway off
from running sandboxes until they are resumed. `payload-key` encrypts the `env` of creates at rest.

## 4. Deploy

```bash
kubectl apply -k path/to/your/overlay
kubectl -n sandbox-system rollout status deployment/sandbox-service deployment/sandbox-gateway
```

The control Deployment (`sandbox-service`) rolls out one new replica at a
time and never has fewer ready replicas than it should (`RollingUpdate`,
`maxSurge: 1`, `maxUnavailable: 0`): the API stays up, and every replica,
old or new, runs the runtime set stored in Postgres, so warm pools move
once ([ADR 0005](adr/0005-warm-pool-runtime-settings-in-postgres.md)).
Use this strategy only when the versions can run together.

### Pod admission upgrade

Keep Kubernetes ResourceQuota in force. Migration 0008 creates
`pod_admission`. Migration 0009 adds nullable `create_attempt`,
`observed_uid` and `confirm_after` columns to `pods`. The first new
process applies both under the migration lock. v0.8.0 can still read
the schema. Old control replicas bypass reservations, can forget
uncertain creates and can retain local 30-second quota blocks. A
mixed rollout can exceed a runtime limit even if ordinary requests work.

1. For admission protection throughout the transition use `Recreate`
   for control or an equivalent cutover. Stop traffic, drain in-flight
   operations and stop all old control workers, including warm pool
   workers. Confirm terminating replicas have exited. Check for
   outstanding Pods and resolve any unmatched creates before proceeding.
2. Start the new control replicas and gateway. Check migrations through
   version 9, both control images, ready service endpoints and a test
   create in each namespace before restoring traffic. A completed
   Deployment rollout alone can precede working NodePort routes.
   No new permissions, templates or caller settings are required.
3. Monitor quota refusals and investigate unresolved reservations with
   `SELECT namespace,name,phase,confirm_after FROM pods WHERE create_attempt IS NOT NULL`.
   A conflicting identity, unavailable GET or stuck deletion can hold a slot
   indefinitely. Preserve service labels and the attempt annotation.
   Check the API and workload identity before intervening.

The 120-second hold starts at reservation and restarts on recording
an ambiguous response. A late POST after expiry and a confirmed 404
can temporarily exceed the runtime max or namespace soft cap.
The orphan sweep uses managed-by and instance labels, requires no
database row and waits for `orphanGrace` (two minutes from Pod creation)
before deleting the UID seen by the informer. Missing labels or an
unavailable watch can delay cleanup indefinitely. Service limits cannot
replace Kubernetes hard quotas.

To roll back, drain demand and warm creation, let the new workers
resolve all uncertain creates and verify zero rows in the query above.
Stop the new workers and recheck before starting v0.8.0. Keep both
migrations installed. Downgrading the schema discards recovery state.
Wait for endpoints again. Older controls resume their previous
placement behavior. Gateway versions do not coordinate admission.
For older upgrades follow the steps below as well. Existing fencing
requirements still apply. See [ADR 0007](adr/0007-namespace-quota-recovery.md).

### Upgrading to v0.8.0

Roll all three images from v0.7.0 with a higher `runtimes_version`.
For earlier versions also follow the requirements below, including
`Recreate` for control from v0.5.0 or earlier. Migration 0007 adds a
revision column, trigger and two tables. Leave them installed on rollback.
Existing clients need no configuration change. No new RBAC is required.

To enable [fenced lifecycle](#fenced-lifecycle) for a client:

1. Upgrade every control and gateway replica first. Keep the new setting
   absent during this roll. Stop all writers for that client, including
   queued deliveries and gateway traffic. Reconcile all legacy create
   reservations, transitions and terminating assignments. Legacy keys
   do not transfer to the fenced ledger. If delivery history is uncertain,
   keep admission stopped and retire the old credential before proceeding.
2. Choose one immutable metadata key, for example
   `lifecycle_scope_key: fleet` under `clients.<name>`. Check that every
   existing sandbox carries the correct value and runtime. Configure
   every control and gateway identically. Wait for all earlier processes
   and their in-flight requests to finish before starting strict writers.
   Disable independent idle policies if only the leader should pause.
3. Use one persistent leadership database per client and scope across
   all its runtimes. Terms must increase on every takeover. Retry the same
   term only for the same leader. Require a successful barrier on every
   replica, then take inventory and reconcile before spending capacity.
   A single success behind a load balancer cannot prove rollout completion.

To disable fencing or roll back, stop admission, advance the barrier
with a fresh term, settle outstanding reservations and drain all writers
and gateway traffic. Remove the setting everywhere before using legacy
writers. Restore previous image tags with a higher runtime version.
Keep both ledgers and never reuse a create key or reset a scope term.
Do not run migration 0007 down.

After a restore, isolate the old writers and revoke old credentials.
Restore the service and leadership records consistently. Reconcile actual
Pods, sandbox rows and outstanding requests offline, including any keys
or terms lost since backup. Advance beyond every term ever issued before
adoption. If that history cannot be established, drain the old identity
and use a new client and scope. Stay closed while any outcome is unknown.

### Upgrading to v0.7.0

From v0.6.0 or v0.5.1, roll all three images to v0.7.0 and increase
`runtimes_version` for the execd image tag. For earlier versions follow
the requirements below, including `Recreate` for control. No new migration,
permissions or configuration fields are required. To roll back to v0.6.0,
restore its image tags with another increase in `runtimes_version`.

Wait for all control replicas to update before relying on the new
`sandbox_snapshot_failures_total{kind,reason}` counter or seven-day retention
of failed pause and client snapshot records. Older controllers may clean
them up sooner. Explicit client snapshot deletion still overrides retention.

### Upgrading to v0.6.0

Set the service, egress proxy and execd image tags to v0.6.0. Changing
`execd.image` requires a higher `runtimes_version` (see
[Changing runtimes](#changing-runtimes-and-rolling-out)). There is no new
migration or RBAC requirement for the inventory.

- **From v0.5.1**, use the default rolling update.
- **From v0.5.0 or earlier**, use `Recreate` for control. Preserve the
  earlier [upgrade requirements](../CHANGELOG.md), including namespace
  and proxy changes for v0.4.0 and an explicit `execd` mode on every
  runtime for v0.5.0. Old and new control replicas cannot safely share a
  restore across the v0.5.1 boundary. Upgrade control and execd together,
  then render and apply the sandbox namespaces without `OBJECT_STORE_*`.
  Keep the old object-store egress until the old control replicas stop.

Wait for the rollout and verify that the runtime set is current on every
replica before enabling clients that depend on [live Pod inventory](#live-pod-inventory).
During a mixed rollout, older replicas return 501 for this extension.

### Upgrading from v0.3.0

v0.4.0 adds the egress proxy and changes what the sandbox namespaces must
grant. In this order:

1. **Namespaces first.** Re-render every sandbox namespace with v0.4.0's
   `render.sh` and apply it: the Role gains `get`, `list`, `watch` on
   NetworkPolicies, and every sandbox pod may reach the egress proxy.
   `EXTRA_EGRESS_FILE` is refused now: move its rules into each runtime's
   `RUNTIME_EGRESS` file (the internet goes through the proxy, never a
   file). The policy names are unchanged, so `kubectl apply` updates them in
   place; delete any policy of your own that gives sandbox pods more, or
   the [egress check](#egress) marks its runtimes unhealthy.
2. **Config.** Add `egress_proxy` (URL and `no_proxy`), each runtime's
   `no_proxy` and `infra_egress` (the same file as its `RUNTIME_EGRESS`),
   a resolver client for the proxy, and `network_policy` if you want the
   check. Raise `runtimes_version`: v0.4.0 stores the set in format 2.
   Create the Secret `egress-proxy-secrets` (`resolver-key`: that client's
   key).
3. **Deploy** with the default rolling update. The proxy Deployment starts
   for the first time. Each v0.3.0 replica reads format 1 at most: once the
   first v0.4.0 replica stores the set, the old ones log `runtime set
   behind` and leave the warm pools alone until they are gone. Every warm
   pod is replaced once (the proxy env is in the pod), `max_unavailable` at
   a time.

Migrations 0005 (`egress_domains`) and 0006 (`image`) add columns with
defaults; existing sandboxes get no domains and the runtime's image.
Running sandboxes keep their pods, without proxy env, until they are
paused and resumed. A create or resume served by a v0.3.0 replica during
the rollout also gets a pod without proxy env: it fails closed (the new
NetworkPolicies give it no internet) until its next resume. To avoid that
window, use `Recreate` for this rollout as for v0.1.0 below.

If you ran an earlier build of the egress proxy (from this branch, before
the release), delete `deployment/egress-proxy` once before applying: its
selector changed, and a Deployment's selector cannot.

### Upgrading from v0.2.0

Upgrade directly; the default rolling update is right.

### Upgrading from v0.1.0

v0.1.0 reads runtimes from its own `config.yaml` and must never run beside
a later version: the two delete and refill each other's warm pods without
bound ([ADR 0004](adr/0004-recreate-control-until-the-warm-pool-is-fixed.md)).
Stop it before the new version starts, with `Recreate`, either way:

- **Through v0.2.0**: deploy v0.2.0 (its manifests use `Recreate`), then
  v0.3.0 with the default rolling update.
- **Straight to v0.3.0**, with `Recreate` in your overlay for that one
  rollout, then remove the override:

  ```yaml
  patches:
    - target: {kind: Deployment, name: sandbox-service}
      patch: |-
        - op: replace
          path: /spec/strategy
          value: {type: Recreate}
  ```

Either way add `runtimes_version: 1` to `config.yaml` first. A `Recreate`
rollout leaves the API without control for 10 to 40 seconds; the gateway
keeps forwarding. Every warm pod is replaced once afterwards (the pod hash
changed in v0.2.0), `max_unavailable` at a time.

**The upgrade guard.** If v0.1.0 is rolled to v0.3.0 by mistake (a rolling
update), v0.3.0 does not fight it. Migration 0004 marks a database in which
no runtime set was ever stored (v0.1.0's); while it is marked and any other
client is connected to it as the service's database user with an
`application_name` other than `sandbox-service` (v0.1.0 sets none; v0.3.0
always sets that one), v0.3.0 leaves the warm pools to the old replicas,
logs `warm pools held` every 30 seconds with the clients it waits for, and
reports it in the inventory (`upgradeGuard`) and
`sandbox_upgrade_guard_held`. When those clients are gone (the rollout
finished) it clears the mark for good and the pools move once. Creates
still work meanwhile (cold, on v0.3.0's settings). Any other tool connected
as the service's user to its database (a `psql`, a backup job) holds the
pools too until it disconnects: give such tools an `application_name` and
a user of their own. The guard is a net, not the path: use `Recreate`.

### Rolling back

From v0.4.0, not by the image alone: v0.3.0 replicas cannot read the
format 2 runtime set and stay out of the warm pools, and sandboxes created
with a `networkPolicy` or an image of their own would resume without it.
Restore the database from before the upgrade, or stay on v0.4.0 and fix
forward.

To v0.2.0 (from v0.3.0): roll back directly. To v0.1.0: use `Recreate` (v0.1.0 opens the
newer database and ignores its new tables); going forward again from v0.1.0
is an upgrade from v0.1.0 again.

Check:

```bash
kubectl -n sandbox-system port-forward svc/sandbox-service 18090:8080 &
curl -s -X POST http://127.0.0.1:18090/v1/sandboxes \
  -H "OPEN-SANDBOX-API-KEY: $(cat client-oma)" -H 'content-type: application/json' -d '{}'
kubectl -n sandbox-system port-forward svc/sandbox-service 19090:9090 &
curl -s http://127.0.0.1:19090/v1/admin/inventory | jq .namespaces
```

## 5. Connect the clients

**OMA**, with its OpenSandbox adapter:

```
SANDBOX_PROVIDER=opensandbox
OPENSANDBOX_DOMAIN=sandbox-service.sandbox-system.svc.cluster.local:8080
OPENSANDBOX_API_KEY=<client-oma>
OPENSANDBOX_RUNTIME=kubernetes
OPENSANDBOX_PAUSE_KEEPS=workspace
SANDBOX_IMAGE=<the image in oma-pod.yaml>
```

`OPENSANDBOX_PAUSE_KEEPS=workspace` tells OMA that a pause here keeps only the
runtime's snapshot volume (`/workspace` for `oma`) and deletes the pod. A
sandbox it resumes has lost everything else, OMA's generation marker in
`/tmp` included, and OMA keeps it as the same sandbox instead of discarding
it. Without the setting OMA expects the whole filesystem back and replaces a
resumed sandbox. OMA builds with idle exit also take
`OPENMA_WORK_IDLE_EXIT_MS` (unset: off; empty: 5 minutes). A Session idle that
long ends its runner, and its sandbox is paused here, which frees the pod; the
next message resumes it.

OMA must reach the gateway at `gateway_host` (the endpoints point there) on
port 8081, including the stdio relay ports.

This works for harnesses that run on the OMA host (the default `pi`). A
harness inside the sandbox (Claude Code through `acp-sandbox`) needs OMA to
launch it through a managed-process port that upstream's OpenSandbox adapter
does not implement (OMA issue #582); the fork branch
`Comet0322/open-managed-agents` `feat/582-opensandbox-managed-launch` does.
See the spec's open questions.

**A gateway that identifies sandboxes by address** (for example a git
gateway, so that sandboxes hold no git credential): give it a client with
`resolver: true`, no runtimes, and `resolve_runtimes` naming the runtimes it
fronts (empty: all; an address of another runtime is 404). Its key opens
only

```
GET /v1/resolve?namespace=<ns>&ip=<pod address>
→ 200 {sandboxId, client, runtime, serviceAccount, namespace, pod, metadata, generation, state}
```

and every other endpoint answers it 403. Each call reads Postgres and the
pod watch afresh (do not cache answers: pod addresses are reused). Only a
`Running` sandbox whose bound pod is, live, the only pod of the service with
that address resolves; a warm pod, a paused or pausing sandbox, a pod being
deleted, or an address two pods claim, is 404. The caller should:

- take the namespace and service account from the peer's mTLS identity and
  the address from the connection, and require the account to equal
  `serviceAccount` in the answer; a template's named service account
  belongs to that runtime alone (the service refuses two runtimes sharing
  one), so give OMA's runtime its own (`oma-sandbox`) and accept only it;
- map the sandbox to its caller's work through `metadata`, which only the
  owning client sets (OMA's adapter sends `oma-session-id`) and which never
  reaches the pod.

A resume keeps the sandbox ID and metadata with a new pod and address and
a higher `generation`; a restore from a snapshot is a new sandbox. Any
process in the sandbox shares its address, so scope what the gateway
allows per sandbox tightly.

What an answer proves, and its limits:

- The mTLS identity proves "a pod of this runtime's service account"; the
  address picks the sandbox. That holds only while no one else can create
  pods in a sandbox namespace: the service watches its own pods only, and
  any pod given the runtime's service account carries its mesh identity.
  Keep pod creation in sandbox namespaces to the service.
- A pod that dies frees its address before the watch (and so the store)
  learns of it. A new pod on the same node can receive the address and
  connect in that window, and resolve to the old sandbox until the watch
  catches up (seconds; longer across a watch reconnect). Only a per-pod
  credential would close it; treat an answer as best-effort for the
  sandbox, firm for the runtime.
- Only a pod's primary address is recorded: on a dual-stack cluster, ask
  with the address family the pod reports first.
- The answer carries the owning client and the sandbox's metadata: give a
  resolver key only to a gateway trusted with that, scoped with
  `resolve_runtimes`.

**sandbox-manager**: its client of this API (sandbox-manager repository).

## Live Pod inventory

`GET /v1/live-pods` is a read-only service extension for display. Use a
normal lifecycle key. There are no filters or pagination. The response
covers that client's current assignments in its allowed runtimes and
their configured namespaces. Resolver keys receive 403.

```json
{"observedAt":"2026-12-22T03:00:00Z","pods":[{"sandboxId":"sbx123","generation":2,"uid":"586d3335-2f58-4e46-b1db-8b3ef051469d"}]}
```

Join on sandbox ID and generation (an integer here, a decimal string in
sandbox extensions). Count distinct Kubernetes UIDs. Pending and other
nonterminal phases count even before readiness. A deletion timestamp,
Failed or Succeeded excludes a Pod. A spare or a snapshot alone contributes
nothing. Both database rows must agree on the current assignment, so an
old Pod left over during replacement cannot count for a new generation.
A claim becomes visible only once the sandbox records it.

`observedAt` is the UTC start of the read. One database query precedes a
fresh Kubernetes list per namespace with assignments. Each list has its
own observation time. An assignment that changes after
the database query can leave the previous UID visible or the replacement
absent until the next poll. A start retry can reuse a generation. Count
UIDs within one response and never combine successive samples.
The service matches namespace, generated name, instance, role, runtime and
template hash. It reads the UID from Kubernetes and stores no historical
UID to detect external recreation with identical name and labels.

A successful empty read has `"pods":[]`. A failed database or Kubernetes
read returns 503 without partial results. Treat errors, including 501 from
older replicas, as unavailable. Keep the last good sample marked stale
or show unknown until the next successful read.

## Fenced lifecycle

This optional extension uses the same authentication, bodies and success
codes as the corresponding lifecycle operations. Reads stay on their
original paths. Sandbox responses include a positive decimal string in
`extensions.revision`. Scope is a routing constraint within an authenticated
client. Keep separate credentials for separate trust domains.

For a client with `lifecycle_scope_key`, ordinary create, pause, resume,
delete, metadata patch and renew return 403 `FENCE_REQUIRED`. Gateway
traffic cannot wake its paused sandboxes. Clients without that setting
retain ordinary behavior and get 403 `FENCE_DISABLED` on fenced routes.
Earlier servers return 501. Never fall back after an unsuccessful barrier.

Send `X-Sandbox-Scope` (the exact nonempty metadata value, at most 1024
bytes) and `X-Sandbox-Term` (positive decimal int64) on every fenced
request. Use header-safe values. Send `X-Sandbox-Runtime` on every mutation
except the barrier. It must match the allowed runtime and the sandbox.
The scope metadata key cannot be patched.

| Request under `/v1/fenced` | Additional requirements and outcome |
| --- | --- |
| `POST /barrier` | Empty body. A higher or equal term returns 204. A lower term returns 412 `STALE_TERM`. |
| `POST /sandboxes` | Matching scope metadata and `Idempotency-Key` (1–256 bytes). Returns 202 for the original ID, or 410 `CREATE_GONE` after termination or purge. |
| `POST /sandboxes/{id}/pause` | `X-Sandbox-Revision` from Running. Returns 202. |
| `POST /sandboxes/{id}/resume` | `X-Sandbox-Revision` from Paused. Returns 202. |
| `POST /sandboxes/{id}/invalidate` | Empty body and `X-Sandbox-Revision`. Advances only the revision and returns 204. |
| `DELETE /sandboxes/{id}` | Returns 204 when stopping is requested. Continue counting the sandbox. |
| `PATCH /sandboxes/{id}/metadata` | Returns 200. Serialize patches within a term. |
| `POST /sandboxes/{id}/renew-expiration` | Returns 200 with the resulting expiry. Fenced renewals only extend it. |

A write needs the exact current term through commit. On 412 `STALE_TERM`,
stop writing. On 412 `STALE_REVISION`, refetch and reconcile the intended
operation. Never substitute a new revision into an old decision. Every
state or generation change advances revision, including failed work.

Reserve capacity before sending create or resume. Keep the reservation on
timeouts and ambiguous responses. Replay the identical create with the same
key until resolved. A key is permanent per client, scope and runtime.
The ledger stores IDs and keys, grows with distinct creates and survives
the ordinary one-day cleanup. Use random, non-secret keys. The first
request wins even if a later body differs. Before abandoning a same-term
pause or resume, invalidate its original revision and refetch. A higher
term barrier revokes all older terms before inventory. An equal term
retry cannot revoke another same-term request.

Count Pending, Resuming, Running, Pausing and Stopping. Only release after
reconciling uncertainty and confirming Paused, Failed or termination for
the same identity. Control retains the assigned namespace and Pod name
until a current Kubernetes GET confirms absence, including on retry or
restart. Finalizers and read failures delay release. The display inventory
excludes terminating Pods. This guarantee covers assigned workloads.
Unassigned warm Pods, orphan objects from ambiguous Kubernetes creates
before assignment and processes on nodes after forced deletion are outside
it. See [ADR 0006](adr/0006-fenced-lifecycle.md).

## API compatibility

The API follows OpenSandbox's lifecycle spec (0.1.0) for what it
implements; `api/opensandbox` holds the spec's response schemas, and every
response is checked against them (`internal/api/schema_test.go`) and parsed
by OpenSandbox's Python and Go SDKs (`test/sdk`; the versions are in the
CHANGELOG). Where it differs:

- **Responses are strict.** `extensions` and `metadata` are maps of strings,
  as the spec says: `extensions.generation` is a decimal string (`"2"`), a
  snapshot's `extensions.sizeBytes` too. Before v0.1.0 both were numbers,
  which OpenSandbox's Python SDK 1.3.0 rejects.
- **Requests are lenient.** The spec makes a create's `extensions` a map of
  strings; the service accepts any JSON values there and reads only
  `extensions.runtime`, a string. Send strings: a stricter version may
  refuse anything else.
- A snapshot carries `extensions` (`runtime`, `sizeBytes`, `expiresAt`),
  though the spec's Snapshot has no such property. The SDKs ignore it.
- A create's `image.uri` and `entrypoint` must be the runtime's, unless
  the client has `image_override` (see [Image override](#image-override)).
  Absent, `[]` and the SDKs' default `["tail","-f","/dev/null"]` count as
  no entrypoint, and the runtime's runs; another entrypoint gets 400,
  another image 403. `image.auth` is refused (400): pulls use the
  template's `imagePullSecrets`.
- With an image of its own, `entrypoint` is required (OpenSandbox's rule)
  and taken literally, the SDKs' default included. `GET` returns the image
  and entrypoint the sandbox runs.
- A create's `resourceLimits` and `resourceRequests` are capped by the
  runtime workload container's: each value given must be at most (as a
  Kubernetes quantity) the template's limit or request for that resource,
  else 400 naming what the runtime provides; a sandbox always gets its
  runtime's resources. A limit the template leaves unset is unlimited, so
  any value is accepted; a request it leaves unset guarantees nothing, so
  any value is 400. Keys: `cpu`, `memory`,
  `gpu` (`nvidia.com/gpu`), `disk`/`storage`/`ephemeral-storage`
  (`ephemeral-storage`); any other key gets 400. Absent, `{}` and the
  SDKs' default limits `{"cpu":"1","memory":"2Gi"}` count as none.
- What the service does not implement (templates, volumes, network policy,
  credential vault, platform, lifecycle hooks) is refused with 400, never
  ignored; `use_server_proxy` and signed endpoints too.


| Setting | Meaning |
| --- | --- |
| `template` | The workload pod. |
| `execd` | `workload` (default, as OpenSandbox's Kubernetes provider): execd is copied into the workload container and becomes its init process, running the workload's `command` as its entrypoint, so clients' commands run in the workload's image (OMA). The template must give the container's `command`. `sidecar`: clients' commands run in execd's own container, beside the workload (for a template without a command, or a workload image execd cannot run in). |
| `start` | With `execd: workload`, `on_bind` starts the workload's command only when a sandbox takes the pod, with the create's `env`: a warm pod waits with its image pulled and execd up, but without the workload running (Multica: the daemon's token comes with the create). A liveness probe in the template must pass before the workload starts. |
| `namespaces` | Where its pods go, in order. |
| `warm`, `max` | Ready pods kept for creates; most pods at once, warm ones included. Warm top-up counts pods still being deleted. |
| `max_unavailable` | When the pod changes, how many warm pods are replaced at once (starting or being deleted): a count or a percentage of `warm`; default `25%`, at least 1. |
| `max_creates_per_minute` | Most warm pods created for the runtime in any minute, across replicas; default `max(warm, 5)`. When it holds pods back the log says `warm pods held back` and `sandbox_warm_creates_throttled_total` counts it. |
| `start_timeout` | A pod not ready by then is deleted and another tried. |
| `ports` | Ports (or ranges) the gateway forwards besides execd's 44772. |
| `credential` | An env var a container gets: a per-pod value the client reads from the sandbox's `extensions.credential`. |
| `expiry` | Default and maximum lifetime; `renew-expiration` moves it. |
| `paused_ttl` | A sandbox paused this long ends, snapshot and all. |
| `snapshot` | What a pause or snapshot keeps: `include` and `exclude` are paths relative to the `volume` (an emptyDir mounted in the workload container); `.` means every top-level entry; `**/x` excludes `x` at any depth. `max_size` bounds the archive; `retain` is how long a client snapshot lives. |
| `idle_policy` | Default auto-pause for creates that send none. |
| `no_proxy` | Hosts this runtime's workload reaches directly, added to `egress_proxy.no_proxy`: every host of its `infra_egress`. |
| `infra_egress` | A file of NetworkPolicy egress rules: the runtime's infra, reached directly. The same file render.sh's `RUNTIME_EGRESS` gives the runtime. See [Egress](#egress). |

A change to what goes into the pod (the template, `execd`, `start`, the
workload container, the credential, the snapshot volume or `max_size`)
replaces the runtime's warm pods, `max_unavailable` at a time; other
settings (`warm`, `max`, ports, lifetimes, what a snapshot keeps) keep
them. Running sandboxes keep their pods. The first start of v0.2.0
replaces every warm pod once (the pod hash changed).

## Changing runtimes and rolling out

The `runtimes` and `execd` sections of `config.yaml` are a proposal, not
what runs. What runs is the newest **runtime set** stored in Postgres:

1. Edit `runtimes` or `execd` and raise `runtimes_version` by one.
2. Roll out (`kubectl apply -k`). The first new control replica stores the
   set (log line `runtime set stored`), and within 5 seconds every replica,
   the old ones too, runs on it (`runtime set in use`). Warm pools move
   once.
3. Check: `curl :9090/v1/admin/runtimes` on any replica shows
   `{"version": N, "newest": N}` and no `behind`;
   `sandbox_runtime_set_version` is N everywhere.

Rules:

- **Same number, other content**: a replica whose file has a stored
  version with different content refuses to start, with
  `runtimes_version is already stored with other content`; old replicas
  keep running. Raise the number.
- **Lower number**: a file older than the stored set stores nothing and
  runs the stored set (normal for old replicas during a rollout).
- **Rollback**: put the old content back and raise the number again. A
  version is never reused or lowered; there is no other rollback tool.
- **Invalid settings** stop the replica at start, as before, and are never
  stored. A stored set that does not apply to a replica (a namespace that
  replica does not have) is not run there: that replica keeps its set and
  reports `behind`.
- **Newer format**: a set written by a newer build in a format this build
  cannot read is not run; replicas of this build keep the newest set they
  can read, stay out of the warm pools and report `behind`
  (`sandbox_runtime_set_behind` 1). Finish the rollout.
- Namespaces, clients, keys, the database, the object store and the gateway
  host are read from each replica's own file, as before.
- A gateway replica waits up to 2 minutes at start for a stored set; start
  control first on a new install (`kubectl apply` starts both; control
  stores the set within seconds).

## Egress

A sandbox reaches the internet only through the egress proxy
(`deploy/service/egress-proxy.yaml`), and only the domains its create's
`networkPolicy` names. The parts:

**Inside the company, use the strict setup instead:
[`deploy/strict/README.md`](../deploy/strict/README.md).** No egress proxy
and no internet: a sandbox reaches one gateway the operator names (its
runtime's `infra_egress`, by a `hostAliases` address) and nothing else, no
DNS and no object store, and takes traffic only from the service's pods on
execd's port. render.sh takes `EGRESS_PROXY=none` (no proxy rule),
`DNS_EGRESS=none` (no DNS rule) and `INGRESS_PORTS` (ingress on those ports
only) for it, and `network_policy` works without `egress_proxy`.

- **The proxy.** `egress_proxy.url` in `config.yaml`. Every workload gets
  `HTTP_PROXY`, `HTTPS_PROXY` (and lower case) with a token of its own pod.
  The proxy resolves the token with the service, allows the sandbox's
  domains and refuses private and cluster addresses.
- **NO_PROXY: infra stays direct.** `egress_proxy.no_proxy` and each
  runtime's `no_proxy` list what the workload reaches without the proxy:
  the cluster's names and ranges, and every host of the
  runtime's `infra_egress` (the manager, the OMA control plane, the git
  gateway, the model gateway). The callers' tokens (a Multica task's token,
  the manager's `SANDBOX_POD_TOKEN`, OMA's) go only to those hosts, so they
  never pass the proxy. A host missing from `no_proxy` goes to the proxy
  and is refused (403), never leaked.
- **NetworkPolicies.** render.sh lets every sandbox pod reach DNS and the
  proxy, plus its runtime's `infra_egress`. A direct
  connection anywhere else fails. Tools that ignore `HTTPS_PROXY` fail
  closed.
- **The check.** With `network_policy` in `config.yaml` (it repeats
  render.sh's input `service_namespace`; without `egress_proxy` no pod may
  reach a proxy, as render.sh's `EGRESS_PROXY=none` renders; the
  `object_store_*` keys of older configs are ignored), control
  watches every NetworkPolicy in its namespaces. NetworkPolicies add up per
  pod, so one policy is enough to widen a pod's egress. A runtime is
  **unhealthy** when any policy that selects its pods (its `podSelector`,
  `matchLabels` and `matchExpressions`, against the pods' labels, instance
  included; and `policyTypes` with Egress) has an egress rule that is not
  within one allowed rule: DNS (kube-dns, port 53), the proxy, or the
  runtime's `infra_egress`. Fewer rules are never a violation, so a
  namespace rendered with `DNS_EGRESS=none` passes. A shape it cannot read (a named
  port, an unknown operator, a selector it cannot prove narrower) counts as
  wider. A runtime is also unhealthy while the NetworkPolicies of one of its
  namespaces cannot be listed (the Role lacks the rule).
- **What unhealthy does.** A create, or a resume, of that runtime gets 503
  `RUNTIME_UNHEALTHY` naming the runtime and `namespace/policy`. Running
  sandboxes are left alone. `GET :9090/v1/admin/health` (and the
  inventory's `runtimeHealth`) lists each runtime with the reason. It reads
  the watch on every request, so the runtime is healthy again within the
  watch delay (about a second) of the policy being deleted or fixed.

**DNS is open outside the strict setup.** A pod that may query cluster DNS
can leak data in DNS queries for a domain whose nameserver someone watches
(CoreDNS forwards them to the internet). The strict setup has no DNS
(`DNS_EGRESS=none`, `dnsPolicy: None`); elsewhere, restrict DNS forwarding
(a CoreDNS policy, an egress DNS filter) if that matters to you.

## Image override

A client with `image_override: true` may create with its own `image.uri`
and `entrypoint`. Keep it off until the [egress](#egress) NetworkPolicies
are in place: the image is the caller's code.

- **Allowlist.** `registries` in `config.yaml` lists the registry hosts an
  image may come from (`docker.io`, `ghcr.io`, `registry.example:5000`). An
  image with no host, `index.docker.io` or `registry-1.docker.io` is
  `docker.io`. Tags and digests are both accepted. Another registry gets
  400. A client with `image_override` needs `registries`.
- **Refusals.** Another image or entrypoint without the flag: 403 (an
  entrypoint alone: 400, as before). With the flag: an image off the list,
  `image.auth`, or an image of its own without an entrypoint: 400. An
  entrypoint alone, with the flag, runs the runtime's image as the same
  fresh container described below.
- **What the pod keeps.** A new workload container, under the template
  workload's name: the image, `command` = the entrypoint, no `args` (the
  image's `CMD` would follow it otherwise), the template workload's
  `resources`, the service's restricted `securityContext` (the runtime's
  UID, read-only root), `/tmp` as a 1 GiB emptyDir, the snapshot volume at
  its usual path, the credential env, the egress proxy env, and execd (as
  a sidecar, or wrapping the entrypoint with `execd: workload`). The pod's
  own settings stay: labels, owner, `securityContext`, `imagePullSecrets`,
  service account, scheduling.
- **What it drops.** The template workload's env, mounts, ports, probes and
  args; every other template container (sidecars); the template's init
  containers; every template volume but the snapshot's. Gateway ports still
  follow the runtime's `ports`.
- **No warm pool.** Such a sandbox always starts a new pod (pull included,
  unless the image is on the node) and its pod never counts as warm.
- **Resume.** A resume runs the recorded image and entrypoint and checks
  the allowlist again. An image whose registry has left it does not start:
  the sandbox goes back to Paused with reason `IMAGE_NOT_ALLOWED`, as any
  failed resume does.

## Istio

Sandbox pods need no mesh. If the namespace injects sidecars, either label
the template's pods `sidecar.istio.io/inject: "false"`, or keep the sidecar
and use `deploy/examples/istio.yaml`: a `Sidecar` with `REGISTRY_ONLY` and a
`ServiceEntry` per external host. Under Pod Security `restricted` the mesh
must run the Istio CNI plugin, since `istio-init` needs `NET_ADMIN`.

## Measure after the first deployment

From `GET :9090/metrics` on the control pods:

- `sandbox_start_seconds{kind="resume"}`: request to Running for a resume,
  a cold start with the snapshot restored. If its p95 is too high, check
  `sandbox_pod_ready_seconds` (scheduling and image pull) against
  `sandbox_snapshot_bytes`.
- `sandbox_start_seconds{kind="create"}`: near zero while warm pods last;
  raise `warm` if it is not.
- `sandbox_pod_failures_total` by kind; `sandbox_sandboxes` by state.

## Operations

- Logs are JSON on stderr; lines with `"audit":true` record every pod
  created or deleted and every state change.
- `GET :9090/v1/admin/inventory` lists the namespaces' health, the
  runtimes' health (`runtimeHealth`) and every pod; `GET
  :9090/v1/admin/health` the health alone.
- Postgres holds everything; back it up like any other service database.
  Losing it loses the sandboxes' records (pods without a record are deleted
  after two minutes) and the snapshot index.
- Add a lifecycle rule on the bucket (for example 14 days) as a backstop to
  the service deleting snapshots itself.
- Two replicas of each role tolerate one failure. Work a replica was doing
  is taken over when its 30-second lease runs out.

## Known limits

- Pause keeps files only, not memory or processes.
- Resume always starts a new pod (cold): its time is scheduling, image pull,
  the snapshot's stream from the service into the restore container and the
  workload's start.
- Clients reach ports only through the gateway with a route token; there is
  no browser access yet.

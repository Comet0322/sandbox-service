# Recover Pod capacity across control replicas

Status: implemented. See [measurements and reproduction](../evidence/quota-recovery.md).

The service watches its own Pods. A delete request can leave a workload
running, and a quota controller may account for a Pod on a different
schedule. Other users of a namespace may have no service Pod rows at all.

Previously a demand create counted only non-deleting rows. It could
therefore try a replacement while Kubernetes still charged the old Pod.
One quota refusal blocked that namespace on the observing control replica
for 30 seconds. A deletion watch event woke the engine loops but neither
cleared the block nor interrupted the 2-second sleep of a leased start.
Other replicas could independently hit the same limit.

## Decision

Count all reserved Pod rows, including terminating Pods, against both
runtime max and namespace soft cap. An unbound spare can be retired for
a demand create. Its slot remains occupied through retirement. Recheck
both counts in the same Postgres transaction that inserts the starting
row. A runtime advisory lock covers placement across namespaces and a
namespace row coordinates different runtimes. Commit before contacting
Kubernetes so reconciliation can see the Pod and the API call holds no
database connection.

One named Pod at a time attempts creation per namespace. Its admission
lease expires after 35 seconds, beyond the 30-second API timeout, in
case its creator dies. Completion matches the holder. Only a Kubernetes
Forbidden response with the ResourceQuota exceeded diagnostic converts
the reservation into a shared two-second cooldown for that namespace and runtime.
Even a Pod-count quota can be scoped to a priority class. We cannot
determine that another runtime is blocked without more permissions.
During saturation each demanding runtime can therefore cause one
refusal every two seconds per namespace, plus retries on actual releases. Other namespace and
template faults keep their existing health handling, including the local
throttle for HTTP 429. The configured alternatives are still tried on
capacity refusal. All control replicas must participate for these
coordination guarantees to apply.

A watch miss triggers a direct namespaced GET for a deleting row. For a
known Pod, NotFound retires the row and clears the namespace's quota
cooldowns in one statement.
The row can be consumed once. A duplicate event cannot clear a later
refusal, and a release cannot revoke an in-flight Create. No operation
lease, lifecycle fence or assignment is released by this notification.

Wake local capacity waiters on that committed release. Other replicas
and missed events fall back to checking placement every 500 ms. External
workloads are invisible to the service watch, so while demand persists
one real attempt is allowed after each cooldown. A confirmed release
may allow an earlier attempt. Kubernetes always enforces hard quotas.
No ResourceQuota read permission or cluster-wide access is required.

## Consequences

This trades some parallelism on initial fills and more refusals during
prolonged external saturation for bounded, shared probes. A stalled API
call can delay other creates in that namespace. An abandoned reservation
can still need the normal starting-Pod reconciliation timeout. A Pod
held by a finalizer continues to count even if quota usage drops first.
The service cannot infer availability from an API failure. It cannot
promise a readiness deadline or fairness between callers. The probes
use the waiting runtime's actual Pod, so different resource requests
can have different outcomes. Monitor the quota failure counter and
creation events. The per-replica health cache no longer carries quota
cooldowns.

## Uncertain Create outcomes

A lost response can precede persistence in Kubernetes. Even a DELETE
and GET both returning 404 cannot rule out a subsequent commit.
Persist an attempt nonce before POST and add it to the Pod as an
annotation. An acknowledgement clears the pending state. On ambiguous
failure, keep the slot, skip binding and start retirement. Require a
current GET matching managed labels, instance, role, runtime, hash and
nonce. Pin the first verified nonempty UID in Postgres and require it
on DELETE. Only a fresh NotFound after that observation permits early
release. This assumes other writers do not forge the service's labels
and attempt before the first observation. A mismatch or read failure
leaves the reservation in place.

For an unseen Pod choose a finite quarantine of 120 seconds, four
client timeouts and the same duration as the orphan grace. This
bounds the recovery delay for a request that never reached the server
when reads succeed. It is a policy choice, with no corresponding
guarantee about server processing time. The database clock starts at
reservation and resets on recording an ambiguous response. A crash
before that update keeps the initial deadline. The 35-second admission
holder can expire independently. After the deadline the reconciler
moves abandoned starts to deleting, then requires a current NotFound.
An unseen absence does not clear unrelated quota cooldowns.

A commit after that last 404 can transiently exceed service limits.
An unrecorded managed Pod is eligible for orphan cleanup two minutes
after its creation timestamp. The sweep requires a database miss and
deletes with the observed UID. A broken watch, missing labels or failed
delete can delay cleanup further. Keep Kubernetes hard quotas and use
a non-overlapping control upgrade. See [deployment](../DEPLOYMENT.md#pod-admission-upgrade).

## Paused writers

A stopped entrypoint cannot handle TERM. In the pinned workload execd
init mode the supervisor can wait ten seconds before killing it. After
snapshot commit, lease-protected address removal and accepted Pod
deletion, a fenced pause can end the frozen entrypoint without
resuming writes. Require a private PID namespace, no preStop, an
unambiguous entrypoint with matching start ticks across STOP, and
a running, deleting Pod at the original UID and address. Recheck the
Pod and operation lease on every attempt for up to two seconds.
Inside the workload require execd PID 1, the same stopped child and
process group leader, matching start ticks and pending TERM before
sending KILL to that PID. Any uncertainty falls back to normal
retirement. This does not change Pod grace, mark a sandbox Paused or
release capacity. Failed snapshots retain the existing thaw path.

The checks and signal are separate operations. They cannot rule out a
last-instant identity change or prove the source of a pending signal.
No acceleration runs on replay of an already committed snapshot.

## Implementation

- `86b4b46`, `561097a`, `4354e6e`, `d078258` coordinate placement,
  recover lost claims and separate runtime cooldowns.
- `4276a3c`, `05892d5`, `b561f3b`, `1b9788c` quarantine uncertain
  outcomes and guard retirement and orphan cleanup.
- `e4556a3`, `1edafbb`, `76c48a7` verify frozen entrypoints during pause.
- `226811d` and `080a8b2` handle interruption of the check itself.
  While forwarding TERM to the entrypoint, execd also signals active
  command groups. Retry once only for its exact SIGTERM command failure
  without extra output. The retry shares the WAIT deadline and repeats
  every check. A closed stream alone cannot establish interruption.
- `b3aaebf` requires one consistent terminal event for a retry.
  The WAIT branch needs the script's exact stdout and exit status 2.
  The interrupted branch needs empty stdout and SIGTERM. Separate
  stderr or a conflicting exit code rules out both. The stricter
  decision is local to pause retirement. Normal command handling
  retains the original output and exit code behavior.

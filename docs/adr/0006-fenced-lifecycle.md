# Fencing sandbox mutations across leadership changes

Status: implemented for v0.8.0. Commits 2f7e94b, e821bc7 and d2c9e5d
cover fencing and retirement. Commits 1b797b9 and 480ff10 preserve Pod
loss diagnoses, retry failed writes and guard gateway routing. See the
[verification results](../evidence/v0.8.0-lifecycle.md).

A caller that budgets running sandboxes needs to know when a delayed
request can no longer consume capacity. An HTTP error leaves the outcome
unknown. An inventory read alone cannot exclude a later commit. A generation
can stay unchanged after failure, and a sandbox can return to the same
state. A legacy create key can expire before a delayed delivery.

## Decision

Opt a whole authenticated client into distinct mutation routes. Its
operator names the metadata key that identifies an independently led
scope within the client. The scope spans runtimes so one barrier precedes
the entire inventory. Runtime remains part of each write's identity.
Authentication still grants access at the client boundary. Use separate
clients for mutually untrusted callers.

The barrier advances a durable term under an exclusive row lock. Each
mutation takes a shared lock on that row in its write transaction and
requires equality. A prior holder must commit or roll back before the new
barrier returns. A late arrival observes the new term and cannot mutate.
Replaying an equal term is safe for the same leader. It cannot revoke
another delivery with that same term.

Within a term, pause and resume consume the source revision under a
sandbox row lock. The database advances it for every state or generation
change, including failed work and autonomous changes. Invalidation consumes
a revision without changing state. A caller can therefore revoke an
uncertain operation before returning its reservation. Delete is terminal,
renew only extends expiry, and metadata cannot move a sandbox across scopes.
Metadata patches in one term remain last-commit-wins.

The create ledger is independent of sandbox retention. It permanently
reserves each scoped runtime key, without storing the request body or
credentials. A server-enforced delivery deadline could bound storage but
would require clients to durably preserve that deadline and handle expiry
during recovery. This version accepts linear key storage instead.

Before binding a workload, control persists its Pod name, namespace and
generation under an operation lease. A stale worker cannot publish a new
assignment after losing that lease. Fenced clients keep the assignment
through retirement until a direct namespace GET establishes absence,
even across retries and restarts. The display inventory excludes terminating
Pods, so it cannot provide that evidence. The service does not set a
caller budget or count unassigned warm or orphan Pod objects.

See [activation and recovery](../DEPLOYMENT.md#upgrading-to-v080) and
[the wire contract](../DEPLOYMENT.md#fenced-lifecycle).

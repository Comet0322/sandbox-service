# Pod placement and retirement, 2026-12-31

The remote main and peeled v0.8.0 tag both resolved to
`15e675d69476de54798649fe249581ef73abbb56`. The first acceptance build
tested was `1b9788c1fec666e14a652ea5a7a7a3896aa94227`, built with
Go 1.27.5, CGO disabled and unchanged Pod RBAC. The initial kind
runs used a cached execd. The pinned image is identified below.
The additional test commit was `1903638`. The private kind cluster
ran Kubernetes v1.34.0, Postgres 16, two controls and two gateways.
All times below are observer seconds. An ADDED event approximates
successful creation and the Ready condition refers to the Pod.

## Reproduce the refusal

Use the disposable Postgres in [the release checks](../RELEASE.md).
The following needs a dedicated database server and an empty temporary
directory. Run the first test against the old code and expect failure.

```sh
: "${SANDBOX_TEST_POSTGRES:?isolated PostgreSQL 16 required}"
d=$(mktemp -d)
git archive 15e675d | tar -xC "$d"
cp internal/engine/quota_test.go "$d/internal/engine/"
(cd "$d" && go test -race ./internal/engine -run '^TestQuotaRecovery$' -count=1)
go test -race ./internal/engine ./internal/store ./internal/kube -count=1 \
  -run 'Test(Quota|Admission|Capacity|ExpiredAdmission|FrozenEntry|DeleteOvertakes|AmbiguousCreate|RecoveryRejects|FencedRetirement)'
```

With 16 concurrent attempts across two replicas the old run printed
`concurrent attempts across replicas: 12, want 1` and
`after 5s: external quota release`. The count depends on scheduling.
The new test passed with one attempt, then succeeded within five
seconds of clearing the simulated refusal. A quota refusal used to
populate a local 30-second block. A deletion wake did not clear it.
A separate 2-second start sleep could also delay progress.

## External occupancy and delayed deletion

Start the dev deployment in an isolated cluster. Set all warm counts
to zero, generic max to 20, its namespaces to sbx-a and sbx-b and
their soft caps and ResourceQuota hard Pod counts to 15 and 5.
Increment the runtime set version when changing settings. Watch Pods
and quota usage in both namespaces and collect both control logs.

1. Start an unlabelled BusyBox Pod in each namespace with a TERM trap
   sleeping three seconds and five seconds of grace. Submit 20 parallel
   generic creates. Wait for 18 Running, hold seven seconds and request
   deletion of both external Pods. Wait for 20 Running.
2. On the new service delete four managed sandboxes, immediately submit
   four concurrent replacements and wait for 20 Running again. Delete
   the remaining sandboxes. Allow all workloads to exit normally.
3. Count quota refusals per namespace and check usage and observed
   live Pod names at every event. Measure the first drop below the hard
   quota following external deletion through replacement ADDED and Ready.

| Service | Namespace | Peak | Refusals | Min gap | Drop to ADDED | ADDED to Ready | Drop to Ready |
|---|---|---:|---:|---:|---:|---:|---:|
| 15e675d | a | 15 | 3 | 0.001 | 10.452 | 2.366 | 12.818 |
| 15e675d | b | 5 | 2 | 0.008 | 10.542 | 2.287 | 12.829 |
| 86b4b46 | a | 15 | 9 | 2.076 | 0.941 | 1.417 | 2.358 |
| 86b4b46 | b | 5 | 10 | 2.073 | 1.547 | 1.878 | 3.425 |
| 1b9788c | a | 15 | 7 | 2.036 | 1.135 | 1.085 | 2.220 |
| 1b9788c | b | 5 | 8 | 2.033 | 1.132 | 1.057 | 2.189 |

Probing increases refusal totals under sustained saturation while
spacing attempts apart. A first setup attempt tried external Pods
before the previous run had drained and both were refused. That setup
failure is excluded from the table. These are individual runs with
different fill times. They do not establish caller fairness or a tail
latency bound.

On the final run the four managed retirements began at 22.49.
The quota first dropped at 52.678. The last old Pod disappeared at
53.080. The four replacement ADDED events were 53.047, 53.554,
54.062 and 54.574, following confirmed disappearances. No further
quota refusals occurred. The last replacement was Ready at 57.001
and all 20 were Running at 57.793. A separate kind fault injection
on `86b4b46` removed create permission in sbx-a, observed a single
`refused` and a successful create in sbx-b, then restored the role.

## Safety cases

- Repeated CPU and priority-scoped Pod quota refusals on one runtime
  blocked a fitting runtime with `86b4b46`. Postgres and client-go
  tests with rendered templates reached the second runtime with
  per-runtime cooldowns. A namespace still has one admission holder.
- A simulated reset after commit originally produced two Pods for max
  one with one database row. Early 404s on `d078258` also released a
  slot before a commit delayed by 700 ms, and a namesake could be
  deleted. The revised tests kept one POST across two GETs and
  rejected unmanaged namesakes, empty UIDs and replacement UIDs.
- On `1b9788c` two runs of an independent Postgres and fake API
  test stopped the creator, expired the 35-second admission lease
  and retained the starting row. Advancing the database deadline
  required another lookup. GET failure retained the slot. Confirmed
  absence allowed progress. Verified late Pods were retired.
- After a simulated deadline and confirmed absence, a later commit
  printed `synthetic post-deadline pods 2` for max one. The test
  advanced the orphan age and confirmed cleanup. This is a simulated
  limit of the guarantee. The real kind runs retained hard quotas.
  See [ADR 0007](../adr/0007-namespace-quota-recovery.md).

## Database upgrades

The original migration 0008 experiment used
`86b4b469d23141a95975482ccb7bcdb76bb19d9a` with v0.8.0. A NodePort
request immediately after rollout timed out. Waiting for the route to
settle allowed five phases of eight requests to finish.

For migrations 0008 and 0009 start with a fresh v0.8.0 database at
version 7. Use two single-replica control deployments behind the same
service. Replace one at a time, wait for ready endpoints and verify
the images. In each phase issue eight concurrent legacy creates, check
eight distinct IDs, eight more sandbox rows and eight Running states,
then delete them. The new binary was
`05892d5daff7b2fdf7b073badf283cfbb70cf447`. The migration files
and admission SQL are unchanged on `1b9788c`.

| Control images | Running | Applied versions checked |
|---|---:|---|
| old and old | 8 | 7 |
| new and old | 8 | 7, 8, 9 |
| new and new | 8 | 7, 8, 9 |
| old and new | 8 | 7, 8, 9 |
| old and old after rollback | 8 | 7, 8, 9 |

Each version appeared once. Both controls were then upgraded again.
This proves schema and ordinary client compatibility only. A direct
mixed-binary test found an older release path can remove an unexpired
reservation. Follow the [cutover instructions](../DEPLOYMENT.md#pod-admission-upgrade).

A further test waited through the real quarantine on `1b9788c` with a
fake API and Postgres 16. The first replica stopped with 119.99 seconds
remaining. After 121 seconds, a failing GET still blocked reuse.
Restoring reads returned 404 and allowed the next create. The result
was `PASS: TestQuarantineReview/absent (121.49s)`.

## Entry point and data recovery

The initial kind deployment reused the local `sandbox-execd:dev`.
Reading the binary with `go version -m` revealed a different revision
from the source pin examined during diagnosis. The placement table,
initial acceptance and BusyBox figures used that local build.

| Execd | Toolchain and revision | Image ID and executable SHA-256 |
|---|---|---|
| Cached | 1.27.4, `2a87a12db283083b8a07a405c6f8ce3315f504de` | `bafff83c0371d6468578e1a28851d2719d9a2d33ddc806459d58cc49b4f3f536`, `528804dda85cb0b882f0444f9f1d1f657eb7fa3c5dc28eecb262ab11cefb72cb` |
| Pinned | 1.27.5, `720eb5f959644e3358737d42894a72d1737850c0` | `26f096b3899dcd4cea266bc6b15e3e2cbfb82a82e59a4bdef6f9ce11e8b4a57f`, `6f8fc090e4e3cd34447ac14177d4040075dcd33d4db4a5b59bde798ce6062691` |

With a private workload PID namespace, on-bind entrypoint, ten-second
Pod grace, fencing and quota one, write a marker to the snapshotted
volume. Pause, poll the database snapshot transition, watch Pods and
quota, then resume at the next revision and compare the marker.
Sample the direct child of PID 1 every 50 ms for state and pending
signals. Use the database transition timestamp for persistence.

With BusyBox sleep and the cached execd, `86b4b46` persisted at 0.681,
showed a stopped writer with TERM pending at 1.566, lost the process
at 11.568, released quota at 11.780 and reached Paused at 13.430.
Two early attempts failed to identify the frozen entrypoint and used
normal retirement, with successful restore. On `1b9788c`, persistence
was 0.657, process exit 0.728, quota release 0.844, DELETED 1.405,
Paused 2.050, replacement ADDED 2.077 and Ready 9.430. The marker
survived. This diagnosis alone cannot predict a different image.

For the pinned run use the dev daemon template with image ID
`ebd1f565508b00675572817918b6d16eb50fe200ad5a0afa38d7607645ed435e`,
its original tini entrypoint and a local empty workspace responder.
The daemon ran without external tasks. PID 1 was execd, its direct
child was tini and the daemon was in a separate group under tini.
Both were stopped. In a diagnostic build of `1b9788c` with logging
only, seven pauses restored seven markers. Six tini exits took
1.082–1.908 seconds from the request. One took 10.668 seconds.
In the slow case the check began at 00:30:56.860 UTC. Pending TERM
was sampled at 56.896 and an empty-output command failure returned at
57.065. The process survived until 00:31:06.874. The old polling
query could return a previous snapshot in successive cycles, so
those stale timestamps were excluded.

A separate isolated Docker experiment used the same daemon and pin.
Signalling execd while the check was active reproduced a failure
without WAIT. Delaying the check by 80 ms forced the overlap three
times. All three streams carried `CommandExecError`, nested exit code
and value -1 and traceback `signal: terminated`. The revised Go
parser recognized all three. Both frozen processes remained stopped
and a subsequent verified command ended the container in each trial.
This demonstrates one race, without proving every long pause had
that cause. The pinned supervisor's `terminateInit` calls
`stopChildrenExcept` while the command may still be running.
The test `TestFrozenEntryRechecksIdentity/interrupted` failed with
one call on the prior code and passed with exactly two after the fix.
Cancellation, lease handoff, a changed UID, an authentication error,
unexpected output or another signal do not qualify for that retry.

The final code `080a8b2e94d6b618766eaea08989d9abc625d0b3` used the
same pinned daemon and template, along with the latest snapshot
transition ordered by database timestamp. All 12 cycles restored the
marker. Every replacement followed both quota release and observed
Pod disappearance. No entrypoint took ten seconds to exit.
One real check logged `retrying frozen entrypoint check interrupted by TERM`.
Round 9 is that retry. Round 7 illustrates the separate wait for
other containers. The sidecar exited four seconds after the workload.
Times are relative to sending pause. A dash means the 50 ms sampler
did not capture pending TERM.

| Round | Durable | TERM | Entry gone | Quota free | Pod deleted | Paused | Next ADDED | Ready |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 0.639 | 1.542 | 1.905 | 2.006 | 2.563 | 3.177 | 3.201 | 10.606 |
| 2 | 0.635 | 1.235 | 1.505 | 1.664 | 2.227 | 2.732 | 2.758 | 10.261 |
| 3 | 0.636 | 1.268 | 1.541 | 1.65 | 2.301 | 2.835 | 2.853 | 10.314 |
| 4 | 0.631 | - | 0.71 | 0.832 | 1.202 | 2.295 | 2.336 | 8.255 |
| 5 | 0.654 | 1.246 | 1.505 | 1.623 | 2.269 | 2.612 | 2.641 | 10.276 |
| 6 | 0.649 | - | 0.675 | 0.856 | 1.62 | 1.977 | 1.995 | 9.661 |
| 7 | 0.667 | 1.472 | 1.524 | 5.359 | 5.786 | 6.782 | 6.829 | 14.508 |
| 8 | 0.636 | 1.651 | 1.912 | 2.005 | 2.665 | 3.493 | 3.513 | 9.69 |
| 9 | 0.638 | 0.665 | 1.081 | 1.181 | 1.548 | 2.351 | 2.373 | 9.561 |
| 10 | 0.64 | - | 0.705 | 0.776 | 1.547 | 2.278 | 2.302 | 9.6 |
| 11 | 0.631 | 1.551 | 1.916 | 2.026 | 2.567 | 3.208 | 3.232 | 10.604 |
| 12 | 0.633 | - | 0.696 | 0.77 | 1.184 | 1.816 | 1.833 | 9.205 |

## Existing checks

The first run on `86b4b46` passed 11 of 13 end-to-end tests.
`TestDeleteDuringOperations` timed out after 90.48 seconds. A
separate deterministic lost-lease test failed with
`unpublished claim still holds a Pod`. Commit `4354e6e` retires
the exclusive claim if Delete revoked its lease. `TestResolve`
failed after 20.18 seconds with a missing workload image. Loading the
dev image corrected the fixture.

On `1b9788c`, the cached-execd run printed 13 passes in 220.576
seconds including replica loss, Delete during operations and resolve.
Both kind SDKs passed. The adapter suite reported
`2 passed | 2 skipped (4)` with its existing filter.
A watched runtime set change from version 12 to 13 raised generic
warm from two to three, with `generic: peak 3, distinct pods 3` over
45 seconds. All four control and gateway admin endpoints returned
version and newest 13 without a behind flag.

## Contradictory command results

On `080a8b2` four synthetic SSE cases caused two calls instead of
one. These combined an error with success, conflicting inner and
outer exit codes, WAIT with SIGKILL and WAIT with separate stderr.
The pinned foreground runner returns immediately on success, or sends
an error with a nested exit code. Its stream controller avoids sending
a second terminal result on a subsequent run error. We have no evidence
that it generates the two contradictory terminal forms. Output can
precede an unrelated command failure.

On `b3aaebfb4c3e8eaa238353b994d278c18fbe7427` the independent fake
HTTP and Postgres race suite passed all 29 retry cases, including
these four and the two-second shared deadline. Two real WAIT and
two real interrupted streams from the pinned execd were captured in
the isolated Docker experiment. All four were classified correctly.
Run `go test -race ./internal/execd ./internal/engine -run 'Test(ConfirmedCommandFailure|FrozenEntry|ParseEvents)'`
with the test database to repeat the in-tree checks. The earlier load
measurements used identical placement, admission SQL and migrations.

## Pinned acceptance

Using the dev deployment in the isolated cluster with the pinned
execd image, unchanged test scripts and service `080a8b2`, the
[release checks](../RELEASE.md) produced the following results.

```text
go test -race -count=1 -v ./...
ok github.com/Comet0322/sandbox-service/internal/engine 285.881s
ok github.com/Comet0322/sandbox-service/internal/store 6.478s
test/e2e/run.sh
13 passes
ok github.com/Comet0322/sandbox-service/test/e2e 218.839s
test/sdk/run.sh
PASS python SDK contract (kind)
--- PASS: TestGoSDKContract (10.05s)
test/oma/run.sh
Tests 2 passed | 2 skipped (4)
```

The adapter was tested from an isolated copy at `b9e9645a`.
The service-side test suites and migrations are unchanged by the
strict response check except for tests of the affected internal packages.

On `b3aaebf`, formatting, both vet commands, fake SDKs and
`go test -race -count=1 -v ./...` passed with PostgreSQL 16.
The engine took 285.804 seconds and the store took 6.467 seconds.
No tests skipped for a missing database. The fenced, barrier and
sweep observation tests also ran three times under the race detector.

The only production differences from `080a8b2` were the command
stream check in `internal/execd/execd.go` and the retry decision in
`internal/engine/frozen.go`. The full kind SDK, adapter and 13-test
results above belong to `080a8b2`. For the strict check both control
and both gateway replicas ran `b3aaebf`, with the same 720eb5f pin.
Six further daemon cycles each restored the marker. One retry was
logged in round 4. All next ADDED events followed both the release
and DELETED observations.

| Round | Durable | TERM | Entry gone | Quota free | Pod deleted | Paused | Next ADDED | Ready |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 0.673 | 0.809 | 1.13 | 1.332 | 1.787 | 2.382 | 2.419 | 9.84 |
| 2 | 0.661 | 1.2 | 1.564 | 1.637 | 2.182 | 2.651 | 2.691 | 10.236 |
| 3 | 0.668 | 1.343 | 1.562 | 1.767 | 2.359 | 2.808 | 2.847 | 10.407 |
| 4 | 0.672 | 0.726 | 1.175 | 1.307 | 1.519 | 2.349 | 2.395 | 9.55 |
| 5 | 0.673 | 1.643 | 1.956 | 2.067 | 2.641 | 3.507 | 3.534 | 10.719 |
| 6 | 0.642 | 1.558 | 1.949 | 2.181 | 2.565 | 3.296 | 3.335 | 10.634 |

In another run on `b3aaebf`, address both controls directly with the
same fenced create and both gateways with an exec command. Advance
the barrier and try a stale delete. Add a test finalizer to the bound
Pod, request pause, wait for deletion to start and remove the service's
namespaced Pod GET permission. Restart both control replicas. Remove
the finalizer as the fixture owner, observe DELETED and inspect
Postgres before and after restoring GET. The final fields below
indicate a retained assignment and the count of matching Pod rows.

```text
0.283 control repeated create same ID
0.294 control repeated create same ID
4.104 gateway proof
4.336 gateway proof
4.349 stale delete 412
15.560 quota usage 0
29.660 after restart Pausing|t|1
29.861 Pod DELETED
34.029 GET denied, absent Pausing|t|1
37.338 after GET restored Paused|f|0
```

All service permissions were restored. No pending Create remained.
The independent caller load and security review are separate checks.

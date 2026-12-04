# Pause, resume and snapshots

A client pauses a sandbox: its declared files are archived to MinIO and the
pod deleted; the sandbox is `Paused` with the same ID. A resume starts a new
pod that restores the files first. A client can also take a snapshot
without pausing and create new sandboxes from it. With an idle policy a
sandbox pauses itself and wakes on the next request through the gateway.

## Sub-features

- `pause-resume` keeps files under the snapshot volume, not `exclude`d ones, across a new pod (generation + 1).
- `client-snapshot` creates, lists, restores from and deletes a snapshot.
- `idle-wake` pauses after the idle timeout and wakes on gateway access.
- `failover` finishes a pause whose control replica was killed midway.
- `delete-during` deletes a sandbox while a pause or resume is in flight.

## How to get to it (user POV)

- `POST /v1/sandboxes/{id}/pause`, `/resume`, `POST /v1/sandboxes/{id}/snapshots`, `GET|DELETE /v1/snapshots/{id}`, create with `extensions.snapshot`, create with `lifecycle.idlePolicy`.

## Driving it with api.sh and the suites

Preconditions: baseline; MinIO up (`kubectl -n sandbox-system get deploy minio`).

- **Suites.** `test/e2e/run.sh -run 'TestSnapshotPauseResume|TestIdlePauseAndWake|TestReplicaKilledDuringPause|TestDeleteDuringOperations'`: four `--- PASS` (about 3 minutes).
- **State proof.** During `TestSnapshotPauseResume`, `kubectl get pods -n sbx-a -w` shows the sandbox's pod deleted on pause and a new one, with a `restore` init container, on resume.

## Gotchas

- `TestReplicaKilledDuringPause` deletes a control pod: the API stays up through the node port, but a port-forward to that pod dies (run.sh reopens the gateway's).
- A pause keeps files only: processes and memory are gone after a resume, by design.

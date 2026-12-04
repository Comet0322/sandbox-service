# Glossary

**Sandbox**:
What a client creates and holds: a stable ID, a runtime, a state, an expiry, and at most one pod at a time. It outlives its pods.
_Avoid_: pod, container, workspace (as a synonym)

**Runtime**:
An operator-defined kind of sandbox, in YAML: pod template, namespaces, warm pool, ports, snapshot paths, credential, defaults. Clients choose one by name and cannot change its pod.
_Avoid_: template (the template is one part of a runtime), profile

**Runtime set**:
One version of all runtimes and the execd they run with, stored in Postgres (`runtimes_version` in `config.yaml` numbers it). Every replica runs the newest stored set it can read, not its own file.
_Avoid_: config version (the file has more than the runtime set)

**Incarnation**:
One pod of a sandbox. Every resume makes a new one; its generation counts from 1.

**Generation**:
The number of a sandbox's incarnation. It fences pod operations: a pod of an older generation is deleted, never adopted.

**Warm pod**:
A ready pod of a runtime that belongs to no sandbox yet. A create binds one; a resume never does.

**Bind**:
Giving a warm or new pod to a sandbox: execd's `/internal/init` with the sandbox ID, the generation and the hash of its execd token.

**Snapshot**:
The declared files of a sandbox (the runtime's `snapshot.include` minus `exclude`, top-level entries of one volume), archived to object storage. A pause takes one that belongs to the sandbox and that its resume restores; a client may take one without pausing, which it owns, keeps until it expires or is deleted, and may create new sandboxes from. Not memory, not processes.
_Avoid_: image, checkpoint (as a separate thing)

**Pause**:
Snapshot, then delete the pod; the sandbox is `Paused` and keeps its ID.

**Resume**:
A new pod whose `restore` init container unpacks the snapshot before the workload starts (cold restore); the sandbox is `Running` again with the next generation.

**Credential**:
A per-incarnation value the service puts in the workload's environment and returns to the client once, so the workload can prove itself to its client. The service keeps no copy.

**Client**:
A caller holding an API key. A sandbox belongs to the client that created it.

**Gateway**:
The reverse proxy through which clients reach a sandbox's execd and declared ports. It adds execd's token, records activity and wakes paused sandboxes.

**Activity**:
Requests the gateway forwards to a sandbox. Calls to the control API do not count.

**Idle policy**:
A sandbox's opt-in to pause after a period without activity and to wake on the next request (OpenSandbox's `lifecycle.idlePolicy`).

**Anchor**:
A Deployment with no replicas in each sandbox namespace, named as the owner of the service's pods there, so Argo CD shows them and pruning removes them.

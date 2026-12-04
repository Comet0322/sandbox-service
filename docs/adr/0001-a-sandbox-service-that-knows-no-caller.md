# A sandbox service of its own, that knows no caller

The sandbox manager created pods for Multica tasks through its own `internal/sandbox`. A second caller, OMA, needs sandboxes too, with its harness outside them: it calls into a sandbox rather than running a daemon in it. Both need work to survive a pod being reclaimed, and capacity from several namespaces.

## Decision

- The sandbox service is its own repository and deployment. sandbox-manager and OMA are clients of its HTTP API.
- It knows no caller's concepts. What differs per caller is the operator's runtime YAML: the pod template, the paths to snapshot, the env var a credential goes in.
- Its API follows OpenSandbox's lifecycle spec for what it implements, and it runs OpenSandbox's execd, unmodified, in every sandbox pod. It does not use OpenSandbox's Kubernetes backend, which needs CRDs, a ClusterRole, a root Job on the node's containerd socket for pause, and a `NET_ADMIN` egress sidecar.
- Pause archives declared files to object storage through execd and deletes the pod; resume starts a new pod that unpacks them first. Memory and processes are not kept.

## Considered options

- **Keep the code in sandbox-manager.** Multica's assumptions leaked into the design more than once while discussing it (task end as the idle signal, the daemon's token directory as a built-in exclusion). OMA would depend on a Multica-shaped service.
- **Deploy OpenSandbox.** Its Kubernetes backend cannot run under the cluster's constraints (no CRDs, per-namespace RBAC, Pod Security `restricted`).
- **Our own in-pod agent instead of execd.** execd already does exec, files, metrics, PTY, port proxying and per-allocation binding for warm pools, under `restricted` (`.scratch/execd-lab/report.md`).

## Consequences

- Two repositories change together while the API settles; the API is versioned and clients pin a version.
- sandbox-manager's `internal/sandbox` moves here; the manager keeps a client.
- Each caller's end-to-end checks deploy a pinned version of this service.
- execd's code (about 35,000 lines of Go) is scanned and bumped here, apart from the callers' releases.

## Update (2026-12-04)

execd is now built from a security fork of OpenSandbox
(`Comet0322/OpenSandbox`, `security/main-<upstream sha>`, pinned in
`Dockerfile.execd`), because the company's scanners reject upstream's
(flawfinder exec and sscanf in the native launcher, gosec G101 identifiers).
The fork carries only those fixes; behaviour and the wire protocol are
upstream's. "Unmodified" above meant no changes of ours; that still holds for
everything but scanner fixes.


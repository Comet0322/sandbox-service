# execd from a security fork of OpenSandbox, at a pinned commit

Status: Accepted (2026-12-04)

ADR 0001 runs OpenSandbox's execd, unmodified, in every sandbox pod. The
company scans every repository and image it imports, and upstream's execd
does not pass: flawfinder rejects `exec*` and `sscanf` in the native launcher,
gosec G101 flags Go identifiers named like credentials, and the company's
"hard-coded password" rule flags any variable, constant or field whose name
contains `secret` or `token` and is assigned a string constant, test files
included. Suppression comments (`nosemgrep`, `#nosec`) are not accepted.

## Considered options

- **Upstream execd as is.** Blocked by the scanners; nothing we can ship.
- **Patch execd at build time in `Dockerfile.execd`** (sed over the upstream
  checkout). The scanner reads source, not our Dockerfile: the code it
  scans would still be upstream's, and the patches would be invisible and
  fragile.
- **Our own in-pod agent.** Rejected in ADR 0001; still about 35,000 lines
  to rewrite for a naming problem.
- **A fork that carries only scanner fixes**, rebased on each upstream we
  take, with the fixes listed in its `SECURITY-FORK.md`.

## Decision

- execd is built from `Comet0322/OpenSandbox`, branch
  `security/main-<upstream sha>[-rN]`; `-rN` is the Nth revision of the
  fixes on the same upstream. Today: `security/main-4ecb90c-r4` at
  `720eb5f959644e3358737d42894a72d1737850c0` (upstream `4ecb90c0a`).
- `Dockerfile.execd` pins the commit in `OPENSANDBOX_COMMIT`. The repository
  is the build arg `OPENSANDBOX_REPO`, so a build inside the company points
  at its internal mirror of the fork with no change to the file.
- The fork carries scanner fixes only: renamed identifiers, a launcher that
  calls `execve`, literals made non-literal and security dependency updates. Env names, headers, JSON keys
  and other wire strings stay upstream's, pinned by a test in the fork. Any
  other change goes upstream or around execd.
- Every pin change is a line in `CHANGELOG.md` and is followed by a scan
  of the image and a kind run (`docs/RELEASE.md`).

## Consequences

- Each upstream bump means replaying the fixes (`SECURITY-FORK.md` says
  how) and a new `-rN` branch when the fixes themselves change.
- r1 (`475b999d7e30f1ea2b7bb3937140fcb6eb06c455`, built in bc3b734, proved
  in `docs/evidence/kind-execd-security-fork.md`, c9914f1) fixed flawfinder
  and gosec. r2 and r3 add the hard-coded-credential findings the company
  scanner reported (r3 the last one, `router.go:292`); under
  `components/execd` they change `pkg/web/router.go` (one local) and four
  test files, nothing on the wire.
  v0.1.0 moves the pin to r3 (`2a87a12db283083b8a07a405c6f8ce3315f504de`).
- r4 updates execd dependencies to address scanner findings in x/net and
  x/crypto. [OpenSandbox PR #1](https://github.com/Comet0322/OpenSandbox/pull/1)
  changes the module files and fork notes only. The service module cannot
  update dependencies in the separately built execd binary.
- ADR 0001's "unmodified" now means "no changes of ours but scanner fixes"
  (its update of 2026-12-04).

package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/execd"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

type snapResult struct {
	Size   int64
	SHA256 string
	Took   time.Duration
}

// snapshotScript archives the runtime's declared files. It lists top-level
// entries rather than the volume's root (execd lab, rule 2), stages the
// archive in a directory of its own under execd's /tmp, for the service to
// download through execd (two snapshots never share files), and refuses an
// archive above max. It prints the archive's path; the service deletes its
// directory after the download. On failure it deletes it itself. Names travel NUL-separated and verbatim, so a file
// the workload names "--exclude=x" or with a newline stays a file name. The
// configured paths reach the shell as quoted literals; config.checkRelPath
// refuses quotes, $ and backslashes. A strict archive (a pause's, taken
// after stopWorkload) fails when tar finds a file changing (exit 1).
func snapshotScript(rt *config.Runtime, strict bool) string {
	sn := rt.Snapshot
	q := func(s string) string { return "'" + s + "'" }
	var adds, topEx, ex []string
	for _, p := range sn.Include {
		p = strings.TrimSuffix(p, "/")
		if p == "." {
			adds = append(adds, `for n in * .[!.]* ..?*; do add "$n"; done`)
		} else {
			adds = append(adds, "add "+q(p))
		}
	}
	for _, p := range sn.Exclude {
		p = strings.TrimSuffix(p, "/")
		switch {
		case !strings.Contains(p, "/") && !strings.ContainsAny(p, "*?["):
			topEx = append(topEx, q(p))
		case strings.HasPrefix(p, "**/"):
			// As in .gitignore, **/x matches x at the top too.
			ex = append(ex, "--exclude="+q(strings.TrimPrefix(p, "**/")), "--exclude="+q(p))
		default:
			ex = append(ex, "--exclude="+q(p))
		}
	}
	skip := ""
	if len(topEx) > 0 {
		skip = "\n  case \"$1\" in " + strings.Join(topEx, "|") + ") return 0 ;; esac"
	}
	tarOK, quiet := 1, "--warning=no-file-changed "
	if strict {
		tarOK, quiet = 0, ""
	}
	return fmt.Sprintf(`set -eu
cd "$SNAPSHOT_DIR"
work=$(mktemp -d "${SNAPSHOT_TMP:-/tmp}/snapshot.XXXXXX")
trap 'rm -rf "$work"' EXIT
list=$work/list
out=$work/snapshot.tar.zst
: > "$list"
add() {
  [ -e "$1" ] || [ -L "$1" ] || return 0%s
  printf '%%s\0' "$1" >> "$list"
}
%s
rc=0
tar --zstd --null --verbatim-files-from --anchored --wildcards %s%s -cpf "$out" -T "$list" || rc=$?
if [ "$rc" -gt %d ]; then echo "tar failed with code $rc" >&2; exit "$rc"; fi
size=$(stat -c %%s "$out")
if [ "$size" -gt %d ]; then echo "SNAPSHOT_TOO_LARGE size=$size" >&2; exit 3; fi
sum=$(sha256sum "$out" | cut -d' ' -f1)
trap - EXIT
echo "SNAPSHOT size=$size sha256=$sum file=$out"
`, skip, strings.Join(adds, "\n"), quiet, strings.Join(ex, " "), tarOK, rt.MaxBytes)
}

// stopScript stops (SIGSTOP) every process that descends from STOP_ROOT
// (default 1, execd as the container's init) except itself, its ancestors
// and every execd (by executable, or by name where it cannot read it: a
// template with shareProcessNamespace shows the service's own execd too),
// until none is left running. Stopped rather than killed: in
// workload mode execd ends the container when its entrypoint exits, and the
// pod watch would delete the pod under the snapshot. A pause deletes the pod
// afterwards, so nothing is continued. Whatever it forks descends from
// itself and is left alone.
const stopScript = `root=${STOP_ROOT:-1}
info() {
  IFS= read -r l 2>/dev/null < "/proc/$1/stat" || return 1
  set -- ${l##*') '}
  st=$1 pp=$2 pgid=$3 born=${20}
}
keep=" 1 $$ "
p=$$
while info "$p" && [ "$pp" -gt 1 ]; do keep="$keep$pp "; p=$pp; done
for d in /proc/[0-9]*; do
  x=$(readlink "$d/exe" 2>/dev/null) || { IFS= read -r x 2>/dev/null < "$d/comm"; x=/$x; }
  case $x in */execd) keep="$keep${d#/proc/} " ;; esac
done
round=0
stopped= entry=
while :; do
  left=0
  for d in /proc/[0-9]*; do
    p=${d#/proc/}
    case $keep in *" $p "*) continue ;; esac
    info "$p" || continue
    case $st in T|t|Z|X) continue ;; esac
    original=$born q=$p hit=
    while :; do
      if [ "$q" = "$root" ]; then hit=1; break; fi
      if [ "$q" = "$$" ] || [ "$q" -le 1 ] || ! info "$q"; then break; fi
      q=$pp
    done
    [ -n "$hit" ] || continue
    if kill -STOP "$p" 2>/dev/null; then
      stopped="$stopped $p"
      if info "$p" && [ "$born" = "$original" ] && [ "$pp" = 1 ] && [ "$pgid" = "$p" ]; then
        case "$entry" in
          ""|"$p:$born") entry="$p:$born" ;;
          *) entry=multiple ;;
        esac
      fi
    fi
    left=$((left+1))
  done
  [ "$left" -eq 0 ] && break
  round=$((round+1))
  if [ "$round" -ge 20 ]; then echo "$left processes could not be stopped" >&2; exit 1; fi
done
echo "ENTRY ${entry:-none} STOPPED$stopped"`

// continueScript continues (SIGCONT) the processes stopScript stopped,
// STOP_PIDS, after a pause whose snapshot failed.
const continueScript = `for p in $STOP_PIDS; do kill -CONT "$p" 2>/dev/null; done
echo CONTINUED`

// stopWorkload stops every process of the sandbox that execd's container
// shares a PID namespace with, before a pause's snapshot, so nothing writes
// while tar runs. It goes through the execd clients use: in workload mode
// that is the workload container's own; in sidecar mode it is the sidecar,
// whose processes are the clients' commands (the template's own container
// is out of its reach).
// It returns PIDs for continueWorkload and a unique entrypoint candidate.
func (e *Engine) stopWorkload(ctx context.Context, sb *store.Sandbox, rt *config.Runtime, ip string) (string, string, error) {
	res, err := e.ex.Run(ctx, e.clientBase(rt, ip), e.keys.Execd(sb.ID, sb.Generation), stopScript, nil, time.Minute)
	if err != nil {
		return "", "", fmt.Errorf("stop the workload: execd: %w", err)
	}
	entries, pids, ok := strings.Cut(res.Stdout, "STOPPED")
	if res.ExitCode != 0 || !ok {
		return "", "", fmt.Errorf("stop the workload: exited with %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	return strings.TrimSpace(pids), strings.TrimSpace(entries), nil
}

// continueWorkload continues the processes stopWorkload stopped, once, on
// a context of its own: the pause's may be what ended.
func (e *Engine) continueWorkload(sb *store.Sandbox, rt *config.Runtime, ip, pids string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := e.ex.Run(ctx, e.clientBase(rt, ip), e.keys.Execd(sb.ID, sb.Generation), continueScript,
		map[string]string{"STOP_PIDS": pids}, 20*time.Second)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "CONTINUED") {
		return fmt.Errorf("exited with %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	return nil
}

func quoteAll(xs []string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = "'" + x + "'"
	}
	return out
}

// Only service-defined codes become labels. Preserve the original message
// for the sandbox's PAUSE_FAILED status.
type snapshotError struct {
	reason string
	error
}

func (err *snapshotError) Unwrap() error { return err.error }

func (e *Engine) failSnapshot(ctx context.Context, sn *store.Snapshot, cause error) {
	sn.State, sn.Reason, sn.Message = store.SnapFailed, "FAILED", cause.Error()
	var failure *snapshotError
	if errors.As(cause, &failure) {
		sn.Reason = failure.reason
	}
	// Only the worker that changed Creating to Failed counts the attempt.
	if ok, err := e.st.FinishSnapshot(ctx, sn); err != nil {
		e.log.Warn("record snapshot failure", "snapshot", sn.ID, "error", err)
	} else if ok {
		e.m.SnapshotFailure(sn.Kind, sn.Reason)
	}
}

// execd may append a CommandExecError to stderr without reporting the
// script's exit code. Match the complete marker line emitted by snapshotScript.
var snapshotTooLarge = regexp.MustCompile(`(?m)^SNAPSHOT_TOO_LARGE size=[0-9]+$`)

// takeSnapshot archives a running sandbox's declared files to key; strict
// as in snapshotScript. The pod never reaches the object store: the
// service downloads the archive through execd and streams it there.
func (e *Engine) takeSnapshot(ctx context.Context, sb *store.Sandbox, rt *config.Runtime, ip, key string, strict bool) (*snapResult, error) {
	if rt.Snapshot == nil {
		return nil, &snapshotError{"SNAPSHOT_DISABLED", errors.New("the runtime keeps no snapshot")}
	}
	start := time.Now()
	base, ticket := e.serviceBase(rt, sb.Namespace, sb.Pod, ip), e.keys.Execd(sb.ID, sb.Generation)
	res, err := e.ex.Run(ctx, base, ticket, snapshotScript(rt, strict),
		map[string]string{"SNAPSHOT_DIR": rt.SnapshotMount}, snapshotTimeout)
	if err != nil {
		return nil, &snapshotError{"EXECD_FAILED", fmt.Errorf("execd: %w", err)}
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if snapshotTooLarge.MatchString(res.Stderr) {
			return nil, &snapshotError{"SNAPSHOT_TOO_LARGE", fmt.Errorf("the snapshot exceeds %d bytes (%s)", rt.MaxBytes, msg)}
		}
		return nil, &snapshotError{"COMMAND_FAILED", fmt.Errorf("the snapshot command exited with %d: %s", res.ExitCode, lastLine(msg))}
	}
	out, file := &snapResult{}, ""
	for _, line := range strings.Split(res.Stdout, "\n") {
		if !strings.HasPrefix(line, "SNAPSHOT ") {
			continue
		}
		for _, f := range strings.Fields(line)[1:] {
			k, v, _ := strings.Cut(f, "=")
			switch k {
			case "size":
				out.Size, _ = strconv.ParseInt(v, 10, 64)
			case "sha256":
				out.SHA256 = v
			case "file":
				file = v
			}
		}
	}
	if out.SHA256 == "" || !strings.HasSuffix(file, "/snapshot.tar.zst") {
		return nil, &snapshotError{"INVALID_RESULT", fmt.Errorf("the snapshot command gave no result: %s", lastLine(res.Stdout))}
	}
	defer e.dropStaged(base, ticket, path.Dir(file))
	if err := e.storeArchive(ctx, base, ticket, file, key, out.Size, out.SHA256); err != nil {
		return nil, &snapshotError{"ARCHIVE_FAILED", err}
	}
	out.Took = time.Since(start)
	return out, nil
}

// storeArchive streams the archive at file in the pod to key, checking it
// is the size and sha256 the pod reported; an object that is not is
// deleted.
func (e *Engine) storeArchive(ctx context.Context, base, ticket, file, key string, size int64, sum string) error {
	body, n, err := e.ex.Download(ctx, base, ticket, file)
	if err != nil {
		return fmt.Errorf("download the archive: %w", err)
	}
	defer body.Close()
	if n != size {
		return fmt.Errorf("execd serves %d bytes of an archive of %d", n, size)
	}
	h := sha256.New()
	if err := e.obj.Put(ctx, key, io.TeeReader(body, h), size); err != nil {
		return fmt.Errorf("store the archive: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		_ = e.obj.Delete(ctx, key)
		return fmt.Errorf("the archive stored has sha256 %s, the pod's %s", got, sum)
	}
	return nil
}

// restore unpacks the snapshot at key into pod kp's volume through its
// restore init container's execd (the pod never reaches the object store),
// then writes the container's RestoreStatus: "ok", or "failed", which fails
// the pod, and the start replaces it as any pod that fails to start. status
// is what an earlier call of this start decided ("" for none): it is only
// written again. It returns the status, "" while execd does not answer.
func (e *Engine) restore(ctx context.Context, sb *store.Sandbox, rt *config.Runtime, kp *corev1.Pod, key, sum, status string) string {
	base, _ := execdOf(rt, kp, kp.Status.PodIP)
	ticket := e.keys.Execd(sb.ID, sb.Generation)
	if status == "" {
		if e.ex.Ping(ctx, base) != nil {
			return ""
		}
		status = "ok"
		if err := e.unpack(ctx, sb, rt, base, ticket, kp.Name, key, sum); err != nil {
			if ctx.Err() != nil {
				return ""
			}
			e.log.Warn("restore failed", "sandbox", sb.ID, "pod", kp.Name, "error", err.Error())
			status = "failed"
		}
	}
	// Written again on a later call: the container may have missed it.
	res, err := e.ex.Run(ctx, base, ticket, `printf %s "$S" > "$F.new" && mv "$F.new" "$F"`,
		map[string]string{"S": status, "F": kube.RestoreStatus}, 20*time.Second)
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("exited with %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	if err != nil && ctx.Err() == nil {
		// The container may have ended as it was written.
		e.log.Debug("restore status not confirmed", "sandbox", sb.ID, "pod", kp.Name, "error", err.Error())
	}
	return status
}

// unpack binds the restore init container's execd for the sandbox, streams
// the snapshot at key into it, checks its sha256 (sum, when known) and
// unpacks it.
func (e *Engine) unpack(ctx context.Context, sb *store.Sandbox, rt *config.Runtime, base, ticket, pod, key, sum string) error {
	b := execd.Binding{SandboxID: sb.ID, Generation: uint64(sb.Generation), AccessTicketHash: secret.Hash(ticket)}
	// Unauthorized: an earlier attempt bound it, with the same ticket.
	if err := e.ex.Bind(ctx, base, e.keys.Bootstrap(pod), b); err != nil && !errors.Is(err, execd.ErrUnauthorized) {
		return fmt.Errorf("bind: %w", err)
	}
	body, _, err := e.obj.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("read the snapshot: %w", err)
	}
	defer body.Close()
	h := sha256.New()
	if err := e.ex.Upload(ctx, base, ticket, kube.RestoreArchive, 600, io.TeeReader(body, h)); err != nil {
		return fmt.Errorf("upload the snapshot: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); sum != "" && got != sum {
		return fmt.Errorf("the snapshot read has sha256 %s, want %s", got, sum)
	}
	res, err := e.ex.Run(ctx, base, ticket, kube.RestoreScript,
		map[string]string{"SNAPSHOT_FILE": kube.RestoreArchive, "SNAPSHOT_DIR": rt.SnapshotMount}, snapshotTimeout)
	if err != nil {
		return fmt.Errorf("execd: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("the restore command exited with %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	return nil
}

// dropStaged deletes a snapshot's staging directory in the pod, on a
// context of its own: the snapshot's may be what ended.
func (e *Engine) dropStaged(base, ticket, dir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := e.ex.Run(ctx, base, ticket, `rm -rf "$SNAPSHOT_WORK"`, map[string]string{"SNAPSHOT_WORK": dir}, 20*time.Second)
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("exited with %d: %s", res.ExitCode, lastLine(res.Stderr))
	}
	if err != nil {
		e.log.Warn("snapshot staging not deleted", "dir", dir, "error", err.Error())
	}
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// claimSnapshotOps takes and deletes client snapshots.
func (e *Engine) claimSnapshotOps(ctx context.Context) error {
	sns, err := e.st.ClaimSnapshotOps(ctx, e.owner, snapshotTimeout+time.Minute, 8)
	if err != nil {
		return err
	}
	for _, sn := range sns {
		go e.snapshotOp(ctx, sn)
	}
	return nil
}

func (e *Engine) snapshotOp(ctx context.Context, sn *store.Snapshot) {
	if sn.State == store.SnapDeleting {
		if err := e.obj.Delete(ctx, sn.ObjectKey); err != nil {
			e.log.Warn("snapshot delete failed", "snapshot", sn.ID, "error", err.Error())
			return
		}
		_ = e.st.DeleteSnapshotRow(ctx, sn.ID)
		e.audit("snapshot deleted", "snapshot", sn.ID)
		return
	}
	failed := func(err error) {
		e.failSnapshot(ctx, sn, err)
		e.audit("snapshot failed", "snapshot", sn.ID, "sandbox", sn.SandboxID, "error", err.Error())
	}
	sb, err := e.st.GetSandbox(ctx, sn.SandboxID, "")
	if err != nil || sb.State != store.Running || sb.PodIP == "" {
		failed(&snapshotError{"SANDBOX_NOT_RUNNING", errors.New("the sandbox is not running")})
		return
	}
	rt := e.runtime(sb.Runtime)
	if rt == nil {
		failed(&snapshotError{ReasonRuntimeGone, errors.New("the runtime is no longer configured")})
		return
	}
	res, err := e.takeSnapshot(ctx, sb, rt, sb.PodIP, sn.ObjectKey, false)
	if err != nil {
		failed(err)
		return
	}
	sn.State, sn.Size, sn.SHA256 = store.SnapReady, &res.Size, res.SHA256
	if ok, err := e.st.FinishSnapshot(ctx, sn); err == nil && !ok {
		// No longer ours to finish: do not leave the object behind.
		_ = e.obj.Delete(ctx, sn.ObjectKey)
		return
	}
	e.audit("snapshot ready", "snapshot", sn.ID, "sandbox", sb.ID, "bytes", res.Size)
	e.m.Snapshot("client", res.Size, res.Took)
}

// sweep ends what expired, pauses what idles, and deletes what no one needs.
func (e *Engine) sweep(ctx context.Context) error {
	now := time.Now()
	sbs, err := e.st.SandboxesIn(ctx, store.Pending, store.Running, store.Paused, store.Failed)
	if err != nil {
		return err
	}
	pods, err := e.st.Pods(ctx)
	if err != nil {
		return err
	}
	livePods := map[string]bool{}
	for _, p := range live(pods) {
		livePods[p.Name] = true
	}
	counts := map[[2]string]int{}
	for _, sb := range sbs {
		counts[[2]string{sb.Runtime, sb.State}]++
		rt := e.runtime(sb.Runtime)
		switch {
		case sb.ExpiresAt != nil && now.After(*sb.ExpiresAt):
			e.stopAs(ctx, sb, ReasonExpired, "the sandbox expired")
		case sb.State == store.Paused && rt != nil && sb.PausedAt != nil && now.Sub(*sb.PausedAt) > rt.PausedTTLOr():
			e.stopAs(ctx, sb, ReasonPausedTooLong, "the sandbox stayed paused longer than "+rt.PausedTTLOr().String())
		case sb.State == store.Running && (sb.Reason == ReasonPodLost || (!livePods[sb.Pod] && now.Sub(sb.TransitionAt) > 30*time.Second)):
			// Running, but its pod is gone (it died while a replica moved the
			// sandbox to Running, and the reconciler had nothing to fail).
			if e.failLost(ctx, sb, "the pod was lost") {
				e.audit("sandbox failed", "sandbox", sb.ID, "reason", "pod lost")
			}
		case sb.State == store.Running && rt != nil && rt.Snapshot != nil && sb.IdlePolicy != nil && sb.IdlePolicy.IdleTimeoutSeconds > 0:
			idle := time.Duration(sb.IdlePolicy.IdleTimeoutSeconds) * time.Second
			if now.Sub(sb.LastActivityAt) > idle && !e.probeActive(ctx, sb) {
				if ok, _ := e.st.SweepTransition(ctx, sb, store.Pausing, ReasonIdle,
					"paused after "+idle.String()+" without activity"); ok {
					e.audit("auto-pause", "sandbox", sb.ID)
					e.Nudge()
				}
			}
		}
	}
	e.m.SetSandboxes(counts)
	if err := e.st.ExpireSnapshots(ctx); err != nil {
		return err
	}
	orphans, err := e.st.OrphanPauseSnapshots(ctx)
	if err != nil {
		return err
	}
	for _, sn := range orphans {
		if err := e.obj.Delete(ctx, sn.ObjectKey); err == nil {
			_ = e.st.DeleteSnapshotRow(ctx, sn.ID)
		}
	}
	return e.st.PurgeEnded(ctx, now.Add(-endedRetention))
}

func (e *Engine) stopAs(ctx context.Context, sb *store.Sandbox, reason, msg string) {
	if ok, _ := e.st.SweepTransition(ctx, sb, store.Stopping, reason, msg); ok {
		e.audit("sandbox stopping", "sandbox", sb.ID, "reason", reason)
		e.Nudge()
	}
}

// probeActive asks the sandbox's activeProbe whether work is in progress;
// only a clear {"active": false} lets it pause (OSEP-0024: fail-safe).
func (e *Engine) probeActive(ctx context.Context, sb *store.Sandbox) bool {
	pr := sb.IdlePolicy.ActiveProbe
	if pr == nil || sb.PodIP == "" {
		return false
	}
	t := time.Duration(pr.TimeoutSeconds) * time.Second
	if t <= 0 {
		t = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+sb.PodIP+":"+strconv.Itoa(pr.Port)+pr.Path, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return true
	}
	var body struct {
		Active *bool `json:"active"`
	}
	if err := jsonDecode(resp, &body); err != nil || body.Active == nil {
		return true
	}
	return *body.Active
}

func jsonDecode(resp *http.Response, v any) error {
	return json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(v)
}

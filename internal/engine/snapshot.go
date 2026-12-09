package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/store"
)

type snapResult struct {
	Size   int64
	SHA256 string
	Took   time.Duration
}

// snapshotScript archives the runtime's declared files. It lists top-level
// entries rather than the volume's root (execd lab, rule 2), stages the
// archive in a directory of its own under execd's /tmp so curl uploads it
// with its length (rule 3) and two snapshots never share files, and refuses
// an archive above max. Names travel NUL-separated and verbatim, so a file
// the workload names "--exclude=x" or with a newline stays a file name. The
// configured paths reach the shell as quoted literals; config.checkRelPath
// refuses quotes, $ and backslashes.
func snapshotScript(rt *config.Runtime) string {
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
	return fmt.Sprintf(`set -eu
cd "$SNAPSHOT_DIR"
work=$(mktemp -d "${SNAPSHOT_TMP:-/tmp}/snapshot.XXXXXX")
trap 'rm -rf "$work"' EXIT
list=$work/list
out=${SNAPSHOT_FILE:-$work/snapshot.tar.zst}
add() {
  [ -e "$1" ] || [ -L "$1" ] || return 0%s
  printf '%%s\0' "$1" >> "$list"
}
archive() {
  : > "$list"
  %s
  tar --zstd --null --verbatim-files-from --anchored --wildcards --warning=no-file-changed %s -cpf "$out" -T "$list"
}
rc=0
archive || rc=$?
if [ -n "${SNAPSHOT_FILE:-}" ]; then
  # GNU tar returns 1 when files change during creation.
  for retry in 1 2; do
    [ "$rc" -eq 1 ] || break
    sleep 0.2
    rc=0
    archive || rc=$?
  done
  if [ "$rc" -eq 1 ]; then echo SNAPSHOT_UNSTABLE >&2; exit 1; fi
fi
if [ "$rc" -gt 1 ]; then echo "tar failed with code $rc" >&2; exit "$rc"; fi
size=$(stat -c %%s "$out")
if [ "$size" -gt %d ]; then echo "SNAPSHOT_TOO_LARGE size=$size" >&2; exit 3; fi
sum=$(sha256sum "$out" | cut -d' ' -f1)
if [ -z "${SNAPSHOT_FILE:-}" ]; then
  curl -sfS --retry 2 -T "$out" "$SNAPSHOT_URL"
fi
echo "SNAPSHOT size=$size sha256=$sum"
`, skip, strings.Join(adds, "\n"), strings.Join(ex, " "), rt.MaxBytes)
}

func quoteAll(xs []string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = "'" + x + "'"
	}
	return out
}

// takeSnapshot archives a running sandbox's declared files to key.
func (e *Engine) takeSnapshot(ctx context.Context, sb *store.Sandbox, rt *config.Runtime, ip, key string) (*snapResult, error) {
	if rt.Snapshot == nil {
		return nil, errors.New("the runtime keeps no snapshot")
	}
	start := time.Now()
	env := map[string]string{"SNAPSHOT_DIR": rt.SnapshotMount}
	ticket := e.sidecarTicket(sb, sb.Namespace, sb.Pod)
	base := e.serviceBase(rt, ip)
	file := ""
	if rt.Snapshot.Transport == "execd" {
		if !e.PodLive(sb.Namespace, sb.Pod, ip) {
			return nil, errors.New("snapshot pod is not live at its recorded address")
		}
		var cancel context.CancelFunc
		var err error
		ctx, cancel, err = e.snapshotTransfer(ctx, snapshotTimeout)
		if err != nil {
			return nil, err
		}
		defer cancel()
		file = snapshotFile()
		env["SNAPSHOT_FILE"] = file
		defer e.removeSnapshotFile(ctx, base, ticket, file)
	} else {
		url, err := e.obj.PutURL(ctx, key)
		if err != nil {
			return nil, errors.New("could not sign snapshot upload")
		}
		env["SNAPSHOT_URL"] = url
	}
	res, err := e.ex.Run(ctx, base, ticket, snapshotScript(rt), env, snapshotTimeout)
	if err != nil {
		return nil, fmt.Errorf("execd: %w", err)
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if strings.Contains(msg, "SNAPSHOT_UNSTABLE") {
			return nil, errors.New("workspace files kept changing during snapshot capture")
		}
		if strings.Contains(msg, "SNAPSHOT_TOO_LARGE") {
			return nil, fmt.Errorf("the snapshot exceeds %d bytes (%s)", rt.MaxBytes, msg)
		}
		return nil, fmt.Errorf("the snapshot command exited with %d: %s", res.ExitCode, lastLine(msg))
	}
	out := &snapResult{}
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
			}
		}
	}
	if len(out.SHA256) != 64 || out.Size <= 0 || out.Size > rt.MaxBytes {
		return nil, errors.New("the snapshot command gave an invalid size or checksum")
	}
	if file != "" {
		if err := e.uploadSnapshot(ctx, base, ticket, file, key, out); err != nil {
			return nil, err
		}
	}
	out.Took = time.Since(start)
	return out, nil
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
	failed := func(msg string) {
		sn.State, sn.Reason, sn.Message = store.SnapFailed, "FAILED", msg
		_, _ = e.st.FinishSnapshot(ctx, sn, "")
		e.audit("snapshot failed", "snapshot", sn.ID, "sandbox", sn.SandboxID, "error", msg)
	}
	sb, err := e.st.GetSandbox(ctx, sn.SandboxID, "")
	if err != nil || sb.State != store.Running || sb.PodIP == "" {
		failed("the sandbox is not running")
		return
	}
	rt := e.runtime(sb.Runtime)
	if rt == nil {
		failed("the runtime is no longer configured")
		return
	}
	res, err := e.takeSnapshot(ctx, sb, rt, sb.PodIP, sn.ObjectKey)
	if err != nil {
		failed(err.Error())
		return
	}
	sn.State, sn.Size, sn.SHA256 = store.SnapReady, &res.Size, res.SHA256
	if ok, err := e.st.FinishSnapshot(ctx, sn, ""); err == nil && !ok {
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
		case sb.State == store.Running && !livePods[sb.Pod] && now.Sub(sb.TransitionAt) > 30*time.Second:
			// Running, but its pod is gone (it died while a replica moved the
			// sandbox to Running, and the reconciler had nothing to fail).
			if ok, _ := e.st.FailRunning(ctx, sb.ID, sb.Generation, ReasonPodLost, "the pod was lost"); ok {
				e.audit("sandbox failed", "sandbox", sb.ID, "reason", "pod lost")
			}
		case sb.State == store.Running && rt != nil && rt.Snapshot != nil && sb.IdlePolicy != nil && sb.IdlePolicy.IdleTimeoutSeconds > 0:
			idle := time.Duration(sb.IdlePolicy.IdleTimeoutSeconds) * time.Second
			if now.Sub(sb.LastActivityAt) > idle && !e.probeActive(ctx, sb) {
				if ok, _ := e.st.Transition(ctx, sb.ID, "", []string{store.Running}, store.Pausing, ReasonIdle,
					"paused after "+idle.String()+" without activity", true); ok {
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
	if ok, _ := e.st.Transition(ctx, sb.ID, "", []string{sb.State}, store.Stopping, reason, msg, false); ok {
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

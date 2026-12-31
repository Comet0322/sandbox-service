package engine

import (
	"context"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// Capture identity before stopping writers. The fast path is limited to
// execd as PID 1 in a private workload PID namespace.
func (e *Engine) pauseTarget(sb *store.Sandbox, rt *config.Runtime, p *store.Pod) *corev1.Pod {
	if !e.fenced(sb) || !rt.InWorkload() || p.Namespace != sb.Namespace || p.SandboxID != sb.ID || p.Generation != sb.Generation || p.IP != sb.PodIP {
		return nil
	}
	pd := e.kc.Get(p.Namespace, p.Name)
	if pd == nil || pd.UID == "" || pd.Spec.HostPID || pd.Spec.ShareProcessNamespace != nil && *pd.Spec.ShareProcessNamespace || !e.kc.OnlyHolder(p.Namespace, p.Name, p.IP) {
		return nil
	}
	_, workload, ok := kube.ExecdPorts(pd)
	if !ok || !workload {
		return nil
	}
	for _, c := range pd.Spec.Containers {
		if c.Lifecycle != nil && c.Lifecycle.PreStop != nil {
			return nil
		}
	}
	return pd
}

var frozenEntry = regexp.MustCompile(`^ENTRY ([1-9][0-9]*:[0-9]+)$`)

// A frozen entrypoint cannot handle the TERM forwarded by execd PID 1.
// Never thaw it after a committed snapshot. Only end the exact stopped
// process once its own process group has received TERM. Linux stat field
// 22 (start ticks) distinguishes PID reuse.
const endEntryScript = `p=${ENTRY%:*}
[ "$p" -gt 1 ] && [ "$(cat /proc/1/comm)" = execd ] || exit 1
while read -r k v rest; do
  if [ "$k" = ShdPnd: ]; then
    case "$v" in *[4567cdef]???) break ;; *) echo WAIT;exit 2 ;; esac
  fi
done < "/proc/$p/status"
[ "$k" = ShdPnd: ] || exit 1
IFS= read -r line < "/proc/$p/stat" || exit 1
set -- ${line##*') '}
[ "$1" = T ] && [ "$2" = 1 ] && [ "$3" = "$p" ] && [ "${20}" = "${ENTRY#*:}" ] || exit 1
kill -KILL "$p"`

// This runs only on the attempt that committed the snapshot and saw
// Kubernetes accept Delete. It confers no capacity or lifecycle progress.
// A retry, ambiguous identity or unreachable execd uses ordinary retirement.
func (e *Engine) endFrozenEntry(ctx context.Context, sb *store.Sandbox, rt *config.Runtime, pd *corev1.Pod, entry string) {
	if pd == nil || !frozenEntry.MatchString(entry) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	retriedTERM := false
	for e.kc.Retiring(ctx, pd) {
		if ok, err := e.st.OwnsPause(ctx, sb); err != nil || !ok || ctx.Err() != nil {
			return
		}
		res, err := e.ex.Run(ctx, e.clientBase(rt, pd.Status.PodIP), e.keys.Execd(sb.ID, sb.Generation), endEntryScript, map[string]string{"ENTRY": strings.TrimPrefix(entry, "ENTRY ")}, time.Second)
		if err != nil {
			return
		}
		// While forwarding TERM to the entrypoint, execd also signals
		// other active command groups. Retry that interruption once,
		// with the same lease, Pod and process checks as a WAIT.
		if res.CommandFailed(-1, "signal: terminated") {
			if retriedTERM || res.Stdout != "" {
				return
			}
			retriedTERM = true
			e.log.Info("retrying frozen entrypoint check interrupted by TERM", "pod", pd.Name)
		} else if !res.CommandFailed(2, "exit status 2") || res.Stdout != "WAIT\n" {
			return
		}
		if sleep(ctx, 200*time.Millisecond) != nil {
			return
		}
	}
}

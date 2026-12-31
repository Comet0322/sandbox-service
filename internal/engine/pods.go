package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/netpol"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

var errNoRoom = errors.New("no room for another pod")

// health is each namespace's health as this replica saw it: soft, relearnt
// by a new replica from one failed pod.
type health struct {
	mu  sync.Mutex
	cfg *config.Config
	ns  map[string]*nsHealth
}

type nsHealth struct {
	failures  int
	broken    string
	fullUntil time.Time
	full      string
}

// NamespaceHealth is one namespace's health for the admin API.
type NamespaceHealth struct {
	Namespace string `json:"namespace"`
	Healthy   bool   `json:"healthy"`
	Reason    string `json:"reason,omitempty"`
	Full      string `json:"full,omitempty"`
}

func newHealth(cfg *config.Config) *health {
	h := &health{cfg: cfg, ns: map[string]*nsHealth{}}
	for _, n := range cfg.Namespaces {
		h.ns[n.Name] = &nsHealth{}
	}
	return h
}

func (h *health) get(ns string) *nsHealth {
	if h.ns[ns] == nil {
		h.ns[ns] = &nsHealth{}
	}
	return h.ns[ns]
}

func (h *health) permanent(ns, why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.get(ns)
	n.broken, n.fullUntil = why, time.Now().Add(30*time.Second)
}

func (h *health) failed(ns string, f kube.Failure) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.get(ns)
	n.failures++
	limit := config.DefaultStartFailures
	name, _, _ := strings.Cut(ns, "/")
	if c := h.cfg.Namespace(name); c != nil {
		limit = c.StartFailures
	}
	if f.Kind.Permanent() || n.failures >= limit {
		n.broken = f.What
		// A broken namespace is probed again at most every 30 seconds.
		n.fullUntil = time.Now().Add(30 * time.Second)
	}
}

func (h *health) started(ns string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.get(ns)
	n.failures, n.broken = 0, ""
}

func (h *health) setFull(ns, why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.get(ns)
	n.fullUntil, n.full = time.Now().Add(30*time.Second), why
}

// usable reports whether a pod may be created in ns: a broken namespace
// gets one probe pod at a time.
func (h *health) usable(ns string, starting int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.get(ns)
	if time.Now().Before(n.fullUntil) {
		return false
	}
	return n.broken == "" || starting == 0
}

func (h *health) List() []NamespaceHealth {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []NamespaceHealth
	names := make([]string, 0, len(h.ns))
	for n := range h.ns {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s := h.ns[n]
		nh := NamespaceHealth{Namespace: n, Healthy: s.broken == "", Reason: s.broken}
		if time.Now().Before(s.fullUntil) {
			nh.Full = s.full
		}
		out = append(out, nh)
	}
	return out
}

// Unhealthy marks a namespace unusable until a pod starts there.
func (e *Engine) Unhealthy(ns, why string) { e.health.permanent(ns, why) }

// Health lists the namespaces' health.
func (e *Engine) Health() []NamespaceHealth { return e.health.List() }

func live(pods []*store.Pod) []*store.Pod {
	var out []*store.Pod
	for _, p := range pods {
		if p.Phase != store.PodDeleting {
			out = append(out, p)
		}
	}
	return out
}

// place picks the namespace for a new pod of the runtime.
func (e *Engine) place(rt *config.Runtime, pods []*store.Pod, skip map[string]bool) (string, error) {
	var why []string
	for _, ns := range rt.Namespaces {
		if skip[ns] {
			continue
		}
		count, starting := 0, 0
		for _, p := range pods {
			if p.Namespace == ns {
				count++
				if p.Phase == store.PodStarting {
					starting++
				}
			}
		}
		if c := e.cfg.Namespace(ns); c != nil && c.SoftCap > 0 && count >= c.SoftCap {
			why = append(why, ns+": at its soft cap")
			continue
		}
		rtStarting := 0
		for _, p := range pods {
			if p.Namespace == ns && p.Runtime == rt.Name && p.Phase == store.PodStarting {
				rtStarting++
			}
		}
		if !e.health.usable(ns, starting) || !e.health.usable(ns+"/"+rt.Name, rtStarting) {
			why = append(why, ns+": unhealthy or full")
			continue
		}
		return ns, nil
	}
	return "", fmt.Errorf("%w: %s", errNoRoom, strings.Join(why, "; "))
}

// newPod creates a pod of the runtime, for a sandbox or warm (sandbox ""),
// with the sandbox's own workload when override is set.
func (e *Engine) newPod(ctx context.Context, rt *config.Runtime, sandbox string, gen int, restoreSnap, restoreKey string, override *kube.Workload) (*store.Pod, error) {
	all, err := e.st.Pods(ctx)
	if err != nil {
		return nil, err
	}
	pods := live(all)
	n := 0
	for _, p := range pods {
		if p.Runtime == rt.Name {
			n++
		}
	}
	if n >= rt.Max {
		if sandbox == "" {
			return nil, errNoRoom
		}
		// Give a warm pod's place to the sandbox.
		var spare *store.Pod
		for _, p := range pods {
			if p.Runtime == rt.Name && p.SandboxID == "" && p.Attempt == "" {
				spare = p
				break
			}
		}
		if spare == nil {
			return nil, fmt.Errorf("%w: the runtime %s has its %d pods", errNoRoom, rt.Name, rt.Max)
		}
		if err := e.deleteSpare(ctx, spare, "room for a sandbox"); err != nil {
			return nil, err
		}
	}
	skip := map[string]bool{}
	for {
		ns, err := e.place(rt, all, skip)
		if err != nil {
			return nil, err
		}
		p := &store.Pod{Attempt: secret.RandomID(16), Name: e.cfg.Instance + "-" + secret.RandomID(5), Namespace: ns, Runtime: rt.Name, Hash: rt.Hash,
			SandboxID: sandbox, Generation: gen, RestoreSnapshot: restoreSnap, Phase: store.PodStarting, CreatedAt: time.Now()}
		cap := 0
		if c := e.cfg.Namespace(ns); c != nil {
			cap = c.SoftCap
		}
		ok, err := e.st.ReservePod(ctx, p, cap, rt.Max)
		if err != nil {
			return nil, err
		}
		if !ok {
			skip[ns] = true
			continue
		}
		pd := e.kc.Render(e.cfg, rt, e.keys, kube.PodSpec{Name: p.Name, Namespace: ns, Restore: restoreKey != "", Override: override})
		if pd.Annotations == nil {
			pd.Annotations = map[string]string{}
		}
		pd.Annotations[kube.AttemptAnnotation] = p.Attempt
		err = e.kc.Create(ctx, pd)
		if err == nil {
			if finishErr := e.st.FinishCreate(ctx, p, true, false); finishErr != nil {
				return nil, finishErr
			}
			e.audit("pod created", "pod", p.Name, "namespace", ns, "runtime", rt.Name, "sandbox", sandbox, "restore", restoreKey != "")
			e.m.PodCreated(rt.Name)
			return p, nil
		}
		f := kube.APIFailure("create pod in "+ns, err)
		e.m.PodFailure(string(f.Kind))
		e.log.Warn("pod create refused", "namespace", ns, "kind", f.Kind, "error", f.What)
		// A transport failure or server error can arrive after the
		// apiserver committed the Pod. Retire this unique name and
		// keep counting it until reconciliation confirms absence.
		uncertain := f.Kind == kube.FailAPI && !apierrors.IsTooManyRequests(err)
		if uncertain {
			p.Phase = store.PodDeleting
		}
		if finishErr := e.st.FinishCreate(ctx, p, uncertain, f.Kind == kube.FailQuota); finishErr != nil {
			return nil, finishErr
		}
		if f.Kind == kube.FailQuota {
			skip[ns] = true
			continue
		}
		if apierrors.IsTooManyRequests(err) {
			e.health.setFull(ns, f.What)
		} else {
			e.health.failed(ns, f)
		}
		if f.Kind == kube.FailAPI {
			return nil, errors.New(f.What)
		}
		skip[ns] = true
	}
}

// deleteSpare deletes a pod no sandbox holds; one a sandbox took
// meanwhile is left alone (errNoRoom).
func (e *Engine) deleteSpare(ctx context.Context, p *store.Pod, why string) error {
	ok, err := e.st.TakeSpare(ctx, p.Name, why)
	if err != nil {
		return err
	}
	if !ok {
		return errNoRoom
	}
	if err := e.kc.Delete(ctx, p.Namespace, p.Name); err != nil {
		return errors.New(kube.APIFailure("delete pod "+p.Name, err).What)
	}
	e.audit("pod deleted", "pod", p.Name, "namespace", p.Namespace, "why", why)
	return nil
}

// topUpWarm keeps each runtime's warm pool full and fresh, one replica at a
// time per runtime (an advisory lock). A replica that does not run the
// newest stored runtime set leaves the pools alone: it would make pods of
// settings that no longer hold.
func (e *Engine) topUpWarm(ctx context.Context) error {
	set := e.rts.Current()
	if set == nil || e.rts.Behind() != "" {
		return nil
	}
	if held, err := e.checkUpgradeGuard(ctx); err != nil || held {
		return err
	}
	// Act only on the newest stored set, checked again under each lock: a
	// replica that has not polled a new set yet (up to runtimes.PollEvery)
	// would otherwise act on the previous one for a round (refill with old
	// settings, or delete the pods of a runtime the new set added). It
	// reads the new set and acts next round instead.
	current := func() (bool, error) {
		newest, err := e.st.NewestRuntimeSetVersion(ctx)
		if err != nil || newest == set.Version {
			return err == nil, err
		}
		return false, e.rts.Refresh(ctx)
	}
	if ok, err := current(); !ok {
		return err
	}
	all, err := e.st.Pods(ctx)
	if err != nil {
		return err
	}
	gone := map[string]bool{}
	for _, p := range all {
		if set.Runtimes[p.Runtime] == nil {
			gone[p.Runtime] = true
		}
	}
	for name := range gone {
		// A runtime the set no longer has: its warm pods go; sandboxes keep
		// theirs until they end.
		if _, err := e.st.WithRuntimeLock(ctx, name, func() error {
			if ok, err := current(); !ok {
				return err
			}
			for _, p := range all {
				if p.Runtime == name && p.SandboxID == "" && p.Phase != store.PodDeleting {
					_ = e.deleteSpare(ctx, p, "runtime removed")
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, name := range set.Names() {
		rt := set.Runtimes[name]
		_, err := e.st.WithRuntimeLock(ctx, name, func() error {
			if ok, err := current(); !ok {
				return err
			}
			all, err := e.st.Pods(ctx)
			if err != nil {
				return err
			}
			plan := planWarm(rt, all, time.Now())
			for _, p := range plan.replace {
				_ = e.deleteSpare(ctx, p, "warm pod replaced")
			}
			if plan.create == 0 {
				return nil
			}
			made, err := e.st.WarmCreationsLastMinute(ctx, name)
			if err != nil {
				return err
			}
			if room := rt.CreatesPerMinute() - made; plan.create > room {
				e.m.WarmThrottled(name)
				e.log.Warn("warm pods held back: max_creates_per_minute reached", "runtime", name,
					"wanted", plan.create, "created_last_minute", made, "max_creates_per_minute", rt.CreatesPerMinute())
				plan.create = max(room, 0)
			}
			for range plan.create {
				if _, err := e.newPod(ctx, rt, "", 0, "", "", nil); err != nil {
					if !errors.Is(err, errNoRoom) {
						return err
					}
					break
				}
				if err := e.st.WarmCreated(ctx, name); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// warmPlan is what one round of topUpWarm does to a runtime's pool.
type warmPlan struct {
	replace []*store.Pod // unbound pods to delete, at most what maxUnavailable leaves room for
	create  int          // warm pods to create
}

// planWarm decides a round for the runtime from every pod row:
//
//   - A warm pod is stale when another pod hash made it or it is older than
//     warm_max_age; stale pods are replaced oldest first, while fewer than
//     max_unavailable warm pods are unavailable (starting, or deleting).
//   - Pods are created while the fresh ones are fewer than warm and the
//     runtime's pods, deleting ones included, fewer than max: a deleted pod
//     holds its place until Kubernetes has it gone.
func planWarm(rt *config.Runtime, all []*store.Pod, now time.Time) warmPlan {
	var stale []*store.Pod
	total, fresh, unavailable := 0, 0, 0
	for _, p := range all {
		if p.Runtime != rt.Name {
			continue
		}
		total++
		if p.SandboxID != "" {
			continue
		}
		switch {
		case p.Phase == store.PodDeleting:
			unavailable++
		case p.Hash != rt.Hash || (p.Phase == store.PodReady && now.Sub(p.CreatedAt) > rt.WarmMaxAgeOr()):
			stale = append(stale, p)
		default:
			fresh++
			if p.Phase == store.PodStarting {
				unavailable++
			}
		}
	}
	var plan warmPlan
	sort.Slice(stale, func(i, j int) bool { return stale[i].CreatedAt.Before(stale[j].CreatedAt) })
	for _, p := range stale {
		if unavailable >= rt.MaxUnavailableCount() {
			break
		}
		plan.replace = append(plan.replace, p)
		unavailable++
	}
	plan.create = max(0, min(rt.WarmCount()-fresh, rt.Max-total))
	return plan
}

// reconcilePods follows every pod against Kubernetes: starting pods become
// ready or fail, bound pods that are gone fail their sandbox, deleted pods
// are forgotten, and pods nobody records are deleted.
func (e *Engine) reconcilePods(ctx context.Context) error {
	rows, err := e.st.Pods(ctx)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, p := range rows {
		known[p.Name] = true
		e.reconcilePod(ctx, p)
	}
	for _, kp := range e.kc.List() {
		if known[kp.Name] || time.Since(kp.CreationTimestamp.Time) < orphanGrace || kp.DeletionTimestamp != nil {
			continue
		}
		if _, err := e.st.GetPod(ctx, kp.Name); !errors.Is(err, store.ErrNotFound) {
			continue
		}
		// A very late Create can outlive its reservation. Bind cleanup to
		// the UID observed by the managed-Pod informer even in that case.
		if err := e.kc.DeleteObserved(ctx, kp); err == nil {
			e.audit("orphan pod deleted", "pod", kp.Name, "namespace", kp.Namespace)
		}
	}
	return nil
}

func (e *Engine) reconcilePod(ctx context.Context, p *store.Pod) {
	if p.Attempt != "" {
		e.reconcileAttempt(ctx, p)
		return
	}
	kp := e.kc.Get(p.Namespace, p.Name)
	if kp != nil && kp.DeletionTimestamp != nil && p.Phase != store.PodDeleting {
		// The row was read before a replica (this one or another) chose to
		// delete the pod: read it again rather than count the deletion as
		// the pod failing.
		cur, err := e.st.GetPod(ctx, p.Name)
		if err != nil {
			return
		}
		p = cur
	}
	age := time.Since(p.CreatedAt)
	rt := e.runtime(p.Runtime)
	fail := func(f kube.Failure) {
		// A pod that does not start says more about its runtime's template
		// than about the namespace: count it for the pair.
		e.health.failed(p.Namespace+"/"+p.Runtime, f)
		e.m.PodFailure(string(f.Kind))
		e.log.Warn("pod failed to start", "pod", p.Name, "namespace", p.Namespace, "kind", f.Kind, "what", f.What)
		_ = e.deletePod(ctx, p.Namespace, p.Name, f.What)
		e.Nudge()
	}
	switch p.Phase {
	case store.PodDeleting:
		if kp == nil {
			// The informer may lag a Create or miss a label change. Only
			// a current NotFound releases capacity across replicas.
			absent, err := e.kc.PodAbsent(ctx, p.Namespace, p.Name)
			if err == nil && absent {
				if released, err := e.st.ReleasePod(ctx, p); err == nil && released {
					e.capacityReleased()
				}
			}
		} else if kp.DeletionTimestamp == nil {
			_ = e.kc.Delete(ctx, p.Namespace, p.Name)
		}
	case store.PodStarting:
		switch {
		case kp == nil:
			if age > 30*time.Second {
				fail(kube.Failure{Kind: kube.FailDeleted, What: "the pod disappeared before it started"})
			}
		default:
			if f, gone := kube.Gone(kp, false); gone {
				fail(f)
				return
			}
			if f, blocked := kube.StartBlocked(kp); blocked {
				fail(f)
				return
			}
			if kube.Ready(kp) && rt != nil {
				service, inWorkload := execdOf(rt, kp, kp.Status.PodIP)
				if e.ex.Ping(ctx, service) == nil &&
					(!inWorkload || e.ex.Ping(ctx, e.clientBase(rt, kp.Status.PodIP)) == nil) {
					_ = e.st.PodReady(ctx, p.Name, kp.Status.PodIP)
					e.health.started(p.Namespace)
					e.health.started(p.Namespace + "/" + p.Runtime)
					e.m.PodReady(p.Runtime, age)
					e.Nudge()
				}
				return
			}
			if rt != nil && age > rt.StartTimeoutOr() {
				fail(kube.StartTimedOut(kp, rt.StartTimeoutOr().String()))
			}
		}
	case store.PodReady, store.PodBound:
		var f kube.Failure
		gone := kp == nil
		if gone {
			f = kube.Failure{Kind: kube.FailDeleted, What: "the pod was deleted"}
		} else {
			f, gone = kube.Gone(kp, false)
		}
		if gone {
			e.m.PodFailure(string(f.Kind))
			e.reconcileLoss(ctx, p, f.What)
			return
		}
		if p.SandboxID != "" && age > orphanGrace {
			sb, err := e.st.GetSandbox(ctx, p.SandboxID, "")
			if errors.Is(err, store.ErrNotFound) || (err == nil && sb.Pod != p.Name && !inFlight(sb.State)) {
				_ = e.deletePod(ctx, p.Namespace, p.Name, "no sandbox uses it")
			}
		}
	}
}

// A fenced assignment owns its retirement. Leave the Pod and its
// diagnosis available for the next observation if the store is unavailable
// or a concurrent revision change prevents recording the loss.
func (e *Engine) reconcileLoss(ctx context.Context, p *store.Pod, msg string) {
	if p.SandboxID != "" {
		sb, err := e.st.GetSandbox(ctx, p.SandboxID, "")
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return
		}
		if err == nil && sb.State == store.Running && sb.Generation == p.Generation && sb.Pod == p.Name {
			if e.failLost(ctx, sb, msg) {
				e.audit("sandbox failed", "sandbox", sb.ID, "pod", p.Name, "reason", msg)
			}
			if e.fenced(sb) {
				return
			}
		}
	}
	_ = e.deletePod(ctx, p.Namespace, p.Name, msg)
	e.Nudge()
}

func (e *Engine) failLost(ctx context.Context, sb *store.Sandbox, msg string) bool {
	if e.fenced(sb) {
		if sb.Reason == ReasonPodLost {
			msg = sb.Message
		} else if ok, err := e.st.RecordPodLoss(ctx, sb, ReasonPodLost, msg); err != nil || !ok {
			return false
		}
		if e.retire(ctx, sb, msg) != nil {
			return false
		}
	}
	ok, _ := e.st.FailRunning(ctx, sb.ID, sb.Generation, ReasonPodLost, msg)
	return ok
}

func inFlight(state string) bool {
	for _, s := range store.Transitional {
		if s == state {
			return true
		}
	}
	return false
}

// checkUpgradeGuard reports whether the upgrade guard holds the warm pools:
// the database came from before v0.2.0 and a client other than this
// version (a v0.1.0 replica, most likely) is still connected as the
// service's user. v0.1.0 runs on its own config.yaml and would fight this
// version over every warm pod (ADR 0004), so this version leaves the pools
// to it until it is gone.
func (e *Engine) checkUpgradeGuard(ctx context.Context) (bool, error) {
	g, err := e.st.UpgradeGuard(ctx)
	if err != nil {
		return false, err
	}
	e.mu.Lock()
	was := e.guard.Held
	e.guard = g
	logNow := g.Held && time.Since(e.guardLogged) > 30*time.Second
	if logNow {
		e.guardLogged = time.Now()
	}
	e.mu.Unlock()
	e.m.UpgradeGuard(g.Held)
	if logNow {
		others := make([]string, 0, len(g.Others))
		for _, o := range g.Others {
			others = append(others, fmt.Sprintf("%s (application_name %q, since %s)", o.Client, o.ApplicationName, o.Since.UTC().Format(time.RFC3339)))
		}
		e.log.Error("warm pools held: this database was used by a version before v0.2.0, and other clients are still "+
			"connected as the service's database user; a v0.1.0 replica beside this version would fight it over every warm pod. "+
			"Warm pools resume when they disconnect. Upgrade from v0.1.0 with the Recreate strategy (docs/DEPLOYMENT.md)",
			"reason", g.Reason, "since", g.Since, "others", strings.Join(others, "; "))
	}
	if was && !g.Held {
		e.log.Info("warm pools resumed: no client of an older version is connected", "audit", true)
	}
	return g.Held, nil
}

// UpgradeGuard is the upgrade guard as this replica last saw it.
func (e *Engine) UpgradeGuard() store.GuardStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.guard
}

// RuntimeHealth is one runtime's health for the admin API.
type RuntimeHealth struct {
	Runtime string `json:"runtime"`
	Healthy bool   `json:"healthy"`
	Reason  string `json:"reason,omitempty"`
}

// RuntimeUnhealthy says why creates of the runtime are refused, "" when
// they are not: with network_policy, a NetworkPolicy in one of its
// namespaces lets its pods reach more than allowed, or the policies there
// cannot be read. A namespace whose pods are not watched is skipped: no
// pod goes there. It reads the watch on every call, so it clears as soon as
// the policy is gone or fixed.
func (e *Engine) RuntimeUnhealthy(rt *config.Runtime) string {
	np := e.cfg.NetworkPolicy
	if np == nil {
		return ""
	}
	allowed := append(netpol.Base(np), rt.Infra...)
	podLabels := kube.PodLabels(e.cfg.Instance, rt)
	for _, ns := range rt.Namespaces {
		if !e.kc.Watching(ns) {
			continue // unhealthy already: no pod goes there
		}
		policies, ok := e.kc.NetworkPolicies(ns)
		if !ok {
			return "the service cannot list NetworkPolicies in " + ns + ": check its Role there"
		}
		if v := netpol.Violation(policies, podLabels, allowed); v != "" {
			return "NetworkPolicy " + v
		}
	}
	return ""
}

// RuntimesHealth lists every runtime's health.
func (e *Engine) RuntimesHealth() []RuntimeHealth {
	var out []RuntimeHealth
	set := e.rts.Current()
	for _, name := range set.Names() {
		why := e.RuntimeUnhealthy(set.Runtimes[name])
		out = append(out, RuntimeHealth{Runtime: name, Healthy: why == "", Reason: why})
	}
	return out
}

// A reset does not cancel a POST already queued at the apiserver. Do
// not infer absence from an early 404. Keep the slot reserved across
// restarts until we retire a verified UID or the quarantine expires.
func (e *Engine) reconcileAttempt(ctx context.Context, p *store.Pod) {
	if p.Phase != store.PodDeleting {
		if p.ConfirmDue {
			_ = e.st.ExpireAttempt(ctx, p)
		}
		return
	}
	pd, err := e.kc.CurrentPod(ctx, p.Namespace, p.Name)
	if apierrors.IsNotFound(err) {
		if p.ConfirmDue || p.ObservedUID != "" {
			if released, err := e.st.ReleasePod(ctx, p); err == nil && released {
				e.capacityReleased()
			}
		}
		return
	}
	if err != nil || pd.UID == "" || pd.Annotations[kube.AttemptAnnotation] != p.Attempt ||
		pd.Labels[kube.ManagedBy] != kube.ManagedByValue || pd.Labels[kube.InstanceLabel] != e.cfg.Instance ||
		pd.Labels[kube.RuntimeLabel] != p.Runtime || pd.Labels[kube.HashLabel] != p.Hash || pd.Labels[kube.RoleLabel] != "sandbox" {
		return
	}
	if ok, err := e.st.PinAttempt(ctx, p, string(pd.UID)); err == nil && ok && pd.DeletionTimestamp == nil {
		_ = e.kc.DeleteObserved(ctx, pd)
	}
}

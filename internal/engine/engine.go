// Package engine carries out the lifecycle: it keeps the warm pools, takes
// sandboxes through create, pause, resume and stop, takes and deletes
// snapshots, and sweeps expiry, idleness and orphans. Every replica runs it;
// a sandbox in flight is worked on by the replica holding its lease.
package engine

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/execd"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/metrics"
	"github.com/Comet0322/sandbox-service/internal/objstore"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

const (
	opLease         = 30 * time.Second
	opConcurrency   = 64
	maxAttempts     = 3
	orphanGrace     = 2 * time.Minute
	endedRetention  = 30 * 24 * time.Hour
	snapshotTimeout = 30 * time.Minute
)

// objects is the object store as the engine uses it (*objstore.Store).
type objects interface {
	Key(instance, sandbox, snapshot string) string
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, int64, error)
	Delete(ctx context.Context, key string) error
}

type Engine struct {
	cfg   *config.Config
	rts   *runtimes.Source
	st    *store.Store
	kc    *kube.Client
	keys  *secret.Keys
	ex    *execd.Client
	obj   objects
	m     *metrics.Metrics
	log   *slog.Logger
	owner string

	health *health
	nudges []chan struct{}

	mu          sync.Mutex
	capacity    chan struct{}
	inflight    map[string]bool
	guard       store.GuardStatus
	guardLogged time.Time
	sem         chan struct{}
}

// New makes the engine. Runtime settings come from rts, never from cfg's
// runtimes (ADR 0005).
func New(cfg *config.Config, rts *runtimes.Source, st *store.Store, kc *kube.Client, keys *secret.Keys, obj *objstore.Store, m *metrics.Metrics, log *slog.Logger) *Engine {
	host, _ := os.Hostname()
	return &Engine{
		cfg: cfg, rts: rts, st: st, kc: kc, keys: keys, ex: execd.New(), obj: obj, m: m, log: log,
		owner:    host + "-" + secret.RandomID(4),
		health:   newHealth(cfg),
		nudges:   []chan struct{}{make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{}, 1)},
		capacity: make(chan struct{}),
		inflight: map[string]bool{},
		sem:      make(chan struct{}, opConcurrency),
	}
}

// Nudge makes the loops look for work now instead of at their next tick.
// PodLive reports whether the watch shows pod name as the only live pod of
// the service in ns with this IP.
func (e *Engine) PodLive(ns, name, ip string) bool { return e.kc.OnlyHolder(ns, name, ip) }

func (e *Engine) Nudge() {
	for _, ch := range e.nudges {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Subscribe before placement so a release during the attempt is not lost.
func (e *Engine) capacityChanged() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.capacity
}

func (e *Engine) capacityReleased() {
	e.mu.Lock()
	if e.capacity != nil {
		close(e.capacity)
	}
	e.capacity = make(chan struct{})
	e.mu.Unlock()
	e.Nudge()
}

// PodChanged is the watch's callback.
func (e *Engine) PodChanged(*corev1.Pod, bool) { e.Nudge() }

// Run works until ctx ends.
func (e *Engine) Run(ctx context.Context) {
	for _, ns := range e.cfg.Namespaces {
		if err := e.kc.ResolveOwner(ctx, ns.Name, ns.Owner); err != nil {
			e.health.permanent(ns.Name, err.Error())
			e.log.Error("namespace unhealthy", "namespace", ns.Name, "reason", err.Error())
		}
	}
	loops := []struct {
		name  string
		every time.Duration
		fn    func(context.Context) error
	}{
		{"ops", time.Second, e.claimOps},
		{"snapshots", 2 * time.Second, e.claimSnapshotOps},
		{"pods", 2 * time.Second, e.reconcilePods},
		{"warm", 2 * time.Second, e.topUpWarm},
		{"sweep", 5 * time.Second, e.sweep},
	}
	for i, l := range loops {
		go e.loop(ctx, l.name, l.every, e.nudges[i], l.fn)
	}
	<-ctx.Done()
}

func (e *Engine) loop(ctx context.Context, name string, every time.Duration, nudge chan struct{}, fn func(context.Context) error) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := fn(ctx); err != nil && ctx.Err() == nil {
			e.log.Warn("loop failed", "loop", name, "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-nudge:
		}
	}
}

// claimOps takes the leases of sandboxes in flight and works on each.
func (e *Engine) claimOps(ctx context.Context) error {
	free := cap(e.sem) - len(e.sem)
	if free <= 0 {
		return nil
	}
	sbs, err := e.st.ClaimOps(ctx, e.owner, opLease, free)
	if err != nil {
		return err
	}
	for _, sb := range sbs {
		e.mu.Lock()
		if e.inflight[sb.ID] {
			// An earlier lease of ours is still being worked (its request
			// was overtaken): give this one up for the next tick.
			e.mu.Unlock()
			_ = e.st.ReleaseOp(ctx, sb.ID, sb.Lease)
			continue
		}
		e.inflight[sb.ID] = true
		e.mu.Unlock()
		e.sem <- struct{}{}
		go func(sb *store.Sandbox) {
			defer func() {
				<-e.sem
				e.mu.Lock()
				delete(e.inflight, sb.ID)
				e.mu.Unlock()
				if r := recover(); r != nil {
					e.log.Error("operation panicked", "sandbox", sb.ID, "panic", fmt.Sprint(r))
				}
			}()
			e.work(ctx, sb)
		}(sb)
	}
	return nil
}

// keepLease extends the lease while work goes on; cancel stops it. The
// context returned ends when the lease is lost.
func (e *Engine) keepLease(ctx context.Context, id, lease string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(opLease / 4)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				ok, err := e.st.ExtendOp(ctx, id, lease, opLease)
				if err == nil && !ok {
					e.log.Warn("lease lost", "sandbox", id)
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

func (e *Engine) runtime(name string) *config.Runtime { return e.rts.Get(name) }

// serviceBase is the sidecar execd the service itself uses in pod ns/name.
func (e *Engine) serviceBase(rt *config.Runtime, ns, name, ip string) string {
	base, _ := execdOf(rt, e.kc.Get(ns, name), ip)
	return base
}

// execdOf is the service execd's base in pod kp and whether clients' execd
// is in its workload container, as the pod was rendered: a pod outlives a
// change of its runtime's execd mode. The runtime says when the pod is not
// in the watch.
func execdOf(rt *config.Runtime, kp *corev1.Pod, ip string) (string, bool) {
	port, inWorkload := rt.ServicePort(rt.ExecdSpec.Port), rt.InWorkload()
	if kp != nil {
		if p, w, ok := kube.ExecdPorts(kp); ok {
			port, inWorkload = p, w
		}
	}
	return "http://" + ip + ":" + strconv.Itoa(port), inWorkload
}

// clientBase is the execd clients reach (in the workload container in
// workload mode).
func (e *Engine) clientBase(rt *config.Runtime, ip string) string {
	return "http://" + ip + ":" + strconv.Itoa(rt.ExecdSpec.Port)
}

func (e *Engine) audit(event string, attrs ...any) {
	e.log.Info(event, append([]any{"audit", true}, attrs...)...)
}

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/execd"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// Machine-readable reasons, on the sandbox's status.
const (
	ReasonExpired       = "EXPIRED"
	ReasonPausedTooLong = "PAUSED_TTL"
	ReasonIdle          = "IDLE"
	ReasonPodLost       = "POD_LOST"
	ReasonStartFailed   = "START_FAILED"
	ReasonRestoreFailed = "RESTORE_FAILED"
	ReasonPauseFailed   = "PAUSE_FAILED"
	ReasonPauseAborted  = "PAUSE_CANCELLED"
	ReasonNoCapacity    = "NO_CAPACITY"
	ReasonDeleted       = "DELETED"
	ReasonRuntimeGone   = "RUNTIME_REMOVED"
	ReasonImageRefused  = "IMAGE_NOT_ALLOWED"
)

// work takes one sandbox in flight as far as it goes.
func (e *Engine) work(parent context.Context, sb *store.Sandbox) {
	ctx, cancel := e.keepLease(parent, sb.ID, sb.Lease)
	defer cancel()
	start := time.Now()
	rt := e.runtime(sb.Runtime)
	var err error
	switch {
	case rt == nil && sb.State != store.Stopping:
		if e.fenced(sb) && sb.Pod != "" {
			if err = e.retire(ctx, sb, "runtime removed"); err != nil {
				break
			}
			sb.Pod, sb.Namespace, sb.PodIP = "", "", ""
		}
		sb.State, sb.Reason, sb.Message = store.Failed, ReasonRuntimeGone, "the runtime "+sb.Runtime+" is no longer configured"
		err = e.st.SaveOp(ctx, sb, sb.Lease, true)
	case sb.State == store.Pending:
		err = e.start(ctx, sb, rt, false)
	case sb.State == store.Resuming:
		err = e.start(ctx, sb, rt, true)
	case sb.State == store.Pausing:
		err = e.pause(ctx, sb, rt)
	case sb.State == store.Stopping:
		err = e.stop(ctx, sb)
	}
	if errors.Is(err, errPodPresent) {
		// Leave the durable assignment for a later claim without occupying a worker.
		_, _ = e.st.ExtendOp(ctx, sb.ID, sb.Lease, time.Second)
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, store.ErrLostLease) {
		e.log.Warn("operation failed; another attempt follows", "sandbox", sb.ID, "state", sb.State, "error", err.Error())
	}
	e.m.ObserveOp(sb.State, time.Since(start))
}

// start brings a Pending or Resuming sandbox to Running in a pod: a warm
// one when it has nothing to restore, else a new one that unpacks the
// snapshot first.
func (e *Engine) start(ctx context.Context, sb *store.Sandbox, rt *config.Runtime, resume bool) error {
	gen := sb.Generation + 1
	if sb.Pod != "" {
		// A previous attempt chose a pod: carry on with it.
		gen = sb.Generation
	}
	// restored is the restore status written into restoredPod's restore
	// container (Engine.restore); a pod that replaces it starts again.
	restoreKey, restoreSum, restored, restoredPod := "", "", "", ""
	if sb.RestoreSnapshot != "" {
		sn, err := e.st.GetSnapshot(ctx, sb.RestoreSnapshot, "")
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err != nil || sn.State != store.SnapReady {
			return e.giveUp(ctx, sb, resume, ReasonRestoreFailed, "the snapshot to restore is not available")
		}
		restoreKey, restoreSum = sn.ObjectKey, sn.SHA256
	}
	var override *kube.Workload
	if sb.Image != nil {
		override = &kube.Workload{Image: sb.Image.URI, Command: sb.Image.Entrypoint}
		if override.Image == "" {
			override.Image = rt.Image()
		} else if sb.Pod == "" && !e.cfg.ImageAllowed(override.Image) {
			return e.giveUp(ctx, sb, resume, ReasonImageRefused,
				"the image "+override.Image+" is not from a registry in the service's registries")
		}
	}
	deadline := time.Now().Add(rt.StartTimeoutOr() + 30*time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if sb.Pod == "" {
			var p *store.Pod
			var err error
			// A warm pod runs the runtime's workload: a sandbox with its own
			// never takes one.
			if restoreKey == "" && override == nil {
				p, err = e.st.ClaimWarmPod(ctx, rt.Name, rt.Hash, sb.ID, gen)
				if err != nil {
					return err
				}
			}
			if p == nil {
				changed := e.capacityChanged()
				p, err = e.newPod(ctx, rt, sb.ID, gen, sb.RestoreSnapshot, restoreKey, override)
				if errors.Is(err, errNoRoom) {
					if time.Now().After(deadline) {
						return e.giveUp(ctx, sb, resume, ReasonNoCapacity, err.Error())
					}
					// Another replica may consume the deletion, or an external
					// workload may exit outside the service's watch.
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-changed:
					case <-time.After(500 * time.Millisecond):
					}
					continue
				}
				if err != nil {
					return err
				}
			}
			sb.Pod, sb.Namespace, sb.PodIP, sb.Generation = p.Name, p.Namespace, p.IP, gen
			if err := e.st.SaveOp(ctx, sb, sb.Lease, false); err != nil {
				// Delete may have overtaken this fresh, exclusive claim.
				// A lost lease proves the assignment was never published.
				// A transport error leaves that outcome unknown.
				if errors.Is(err, store.ErrLostLease) {
					_ = e.deletePod(ctx, p.Namespace, p.Name, "unpublished assignment")
				}
				return err
			}
			e.audit("pod assigned", "sandbox", sb.ID, "pod", p.Name, "namespace", p.Namespace, "generation", gen, "restore", restoreKey != "")
		}
		p, err := e.st.GetPod(ctx, sb.Pod)
		if errors.Is(err, store.ErrNotFound) || (err == nil && p.Phase == store.PodDeleting) {
			// The pod failed to start. The watch can lose the pod row
			// before a finalizer lets Kubernetes remove the Pod.
			if e.fenced(sb) {
				if err := e.retire(ctx, sb, "start failed"); err != nil {
					return err
				}
			}
			why := "the pod failed"
			if p != nil && p.Reason != "" {
				why = p.Reason
			}
			sb.Attempts++
			sb.Pod, sb.Namespace, sb.PodIP = "", "", ""
			if sb.Attempts >= maxAttempts {
				return e.giveUp(ctx, sb, resume, ReasonStartFailed, why)
			}
			if err := e.st.SaveOp(ctx, sb, sb.Lease, false); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if p.IP == "" || p.Phase == store.PodStarting {
			if kp := e.kc.Get(p.Namespace, p.Name); restoreKey != "" && kp != nil && kp.Status.PodIP != "" && kube.RestoreRunning(kp) {
				if restoredPod != p.Name {
					restored, restoredPod = "", p.Name
				}
				restored = e.restore(ctx, sb, rt, kp, restoreKey, restoreSum, restored)
			}
			if err := sleep(ctx, 500*time.Millisecond); err != nil {
				return err
			}
			continue
		}
		if err := e.bind(ctx, sb, p); err != nil {
			e.log.Warn("bind failed", "sandbox", sb.ID, "pod", p.Name, "error", err.Error())
			if time.Now().After(deadline) {
				if retireErr := e.retire(ctx, sb, "bind failed"); retireErr != nil && e.fenced(sb) {
					return retireErr
				}
				sb.Attempts++
				sb.Pod, sb.Namespace, sb.PodIP = "", "", ""
				if sb.Attempts >= maxAttempts {
					return e.giveUp(ctx, sb, resume, ReasonStartFailed, "execd could not be bound: "+err.Error())
				}
				deadline = time.Now().Add(rt.StartTimeoutOr())
			}
			if err := sleep(ctx, time.Second); err != nil {
				return err
			}
			continue
		}
		if err := e.st.BindPod(ctx, p.Name); err != nil {
			return err
		}
		sb.State, sb.Reason, sb.Message = store.Running, "", ""
		sb.PodIP, sb.Attempts, sb.PausedAt = p.IP, 0, nil
		// What was restored is no longer needed by this sandbox: a pause
		// snapshot goes (the orphan sweep deletes it), a client snapshot
		// stays the client's.
		sb.RestoreSnapshot = ""
		if err := e.st.SaveOp(ctx, sb, sb.Lease, true); err != nil {
			return err
		}
		e.audit("sandbox running", "sandbox", sb.ID, "pod", p.Name, "generation", sb.Generation, "resumed", resume)
		e.m.Started(rt.Name, resume, time.Since(sb.TransitionAt))
		return nil
	}
}

// giveUp ends a start that cannot succeed: a create fails, a resume goes
// back to Paused with the reason so it may be tried again.
func (e *Engine) giveUp(ctx context.Context, sb *store.Sandbox, resume bool, reason, msg string) error {
	if sb.Pod != "" {
		if err := e.retire(ctx, sb, msg); err != nil && e.fenced(sb) {
			return err
		}
	}
	sb.Pod, sb.Namespace, sb.PodIP, sb.Attempts = "", "", "", 0
	sb.Reason, sb.Message = reason, msg
	// Generations only grow: each pod a sandbox ever had has its own.
	if resume {
		sb.State = store.Paused
	} else {
		sb.State = store.Failed
	}
	e.audit("start given up", "sandbox", sb.ID, "reason", reason, "message", msg)
	return e.st.SaveOp(ctx, sb, sb.Lease, true)
}

// bind gives the pod's execd to the sandbox: its ID, generation, the hash
// of the incarnation's token, and the create's env.
func (e *Engine) bind(ctx context.Context, sb *store.Sandbox, p *store.Pod) error {
	env := map[string]string{}
	if len(sb.EnvSealed) > 0 {
		raw, err := e.keys.Open(sb.EnvSealed, sb.ID)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return err
		}
	}
	ticket := e.keys.Execd(sb.ID, sb.Generation)
	b := execd.Binding{SandboxID: sb.ID, Generation: uint64(sb.Generation), AccessTicketHash: secret.Hash(ticket), Envs: env}
	rt := e.runtime(sb.Runtime)
	service, inWorkload := execdOf(rt, e.kc.Get(p.Namespace, p.Name), p.IP)
	bases := []string{service}
	if inWorkload {
		bases = append(bases, e.clientBase(rt, p.IP))
	}
	for i, base := range bases {
		first := b
		if i == 1 && rt.Start == "on_bind" {
			// The workload's execd starts the workload now, with the env.
			first.EntrypointPolicy = "restart"
		}
		err := e.ex.Bind(ctx, base, e.keys.Bootstrap(p.Name), first)
		if errors.Is(err, execd.ErrUnauthorized) {
			// Bound by an earlier attempt, which started the workload: bind
			// again with its own token, leaving the workload running.
			err = e.ex.Bind(ctx, base, ticket, b)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// pause snapshots a running sandbox and deletes its pod. Every step may be
// repeated by another replica after a crash: a ready snapshot taken since
// the pause began is used as it is, and once an attempt has inserted its
// snapshot, a retry completes the pause or fails it, never returns to
// Running. The attempt that stopped the workload continues it when its
// snapshot fails, and returns the sandbox to Running.
func (e *Engine) pause(ctx context.Context, sb *store.Sandbox, rt *config.Runtime) error {
	back := func(reason, msg string) error {
		sb.State, sb.Reason, sb.Message = store.Running, reason, msg
		return e.st.SaveOp(ctx, sb, sb.Lease, true)
	}
	fail := func(reason, msg string) error {
		if err := e.retire(ctx, sb, msg); err != nil && e.fenced(sb) {
			return err
		}
		sb.State, sb.Reason, sb.Message = store.Failed, reason, msg
		sb.Pod, sb.Namespace, sb.PodIP = "", "", ""
		return e.st.SaveOp(ctx, sb, sb.Lease, true)
	}
	lostPod := func(msg string) error { return fail(ReasonPodLost, msg) }
	snaps, err := e.st.PauseSnapshotsOf(ctx, sb.ID)
	if err != nil {
		return err
	}
	ready, stopped := priorPause(snaps, sb.TransitionAt)
	if ready != nil {
		return e.finishPause(ctx, sb, ready.ID, *ready.Size, 0, nil)
	}
	if stopped {
		// An earlier attempt may have stopped its processes: it cannot go
		// back to Running, and activity no longer cancels it.
		back = func(_, msg string) error { return fail(ReasonPauseFailed, msg) }
	}
	if rt.Snapshot == nil {
		return back(ReasonPauseFailed, "the runtime keeps no snapshot")
	}
	alive := func() (*store.Pod, error) {
		if sb.Pod == "" {
			return nil, nil
		}
		p, err := e.st.GetPod(ctx, sb.Pod)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if p.IP == "" || p.Phase == store.PodDeleting {
			return nil, nil
		}
		return p, nil
	}
	p, err := alive()
	if err != nil {
		return err
	}
	if p == nil {
		return lostPod("the pod was lost while pausing")
	}
	if !stopped && e.activeSince(ctx, sb) {
		return back(ReasonPauseAborted, "activity arrived while pausing")
	}
	snapID := fmt.Sprintf("pause-%s-%d-%s", sb.ID, sb.Generation, secret.RandomID(3))
	sn := &store.Snapshot{ID: snapID, Kind: store.KindPause, Client: sb.Client, Runtime: sb.Runtime, SandboxID: sb.ID,
		ObjectKey: e.obj.Key(e.cfg.Instance, sb.ID, snapID)}
	if err := e.st.InsertPauseSnapshot(ctx, sn); err != nil {
		return err
	}
	// From here the workload's processes are stopped: activity no longer
	// cancels the pause, and only this attempt, which knows what it
	// stopped, can take the sandbox back to Running.
	target := e.pauseTarget(sb, rt, p)
	pids, entry, err := e.stopWorkload(ctx, sb, rt, p.IP)
	stoppedHere := err == nil
	var res *snapResult
	if err == nil {
		res, err = e.takeSnapshot(ctx, sb, rt, p.IP, sn.ObjectKey, true)
	} else {
		err = &snapshotError{"STOP_FAILED", err}
	}
	if err != nil {
		e.failSnapshot(ctx, sn, err)
		e.audit("pause failed", "sandbox", sb.ID, "error", err.Error())
		if p, perr := alive(); perr == nil && p == nil {
			return lostPod("the pod was lost while pausing")
		}
		// As OpenSandbox's KeepFS (OSEP-0015): the pod stays and the
		// sandbox runs on, once its processes are continued.
		if stoppedHere {
			cerr := e.continueWorkload(sb, rt, p.IP, pids)
			if cerr == nil {
				return back(ReasonPauseFailed, err.Error())
			}
			e.audit("pause continue failed", "sandbox", sb.ID, "error", cerr.Error())
		}
		return fail(ReasonPauseFailed, err.Error())
	}
	sn.State, sn.Size, sn.SHA256 = store.SnapReady, &res.Size, res.SHA256
	saved, err := e.st.FinishSnapshot(ctx, sn)
	if err != nil {
		return err
	}
	if !saved {
		return errors.New("pause snapshot was not committed")
	}
	return e.finishPause(ctx, sb, snapID, res.Size, res.Took, func() { e.endFrozenEntry(ctx, sb, rt, target, entry) })
}

// priorPause reads the pause snapshots of a pause that began at since:
// one ready to use, or whether an earlier attempt inserted one, which it
// does just before it stops the workload's processes.
func priorPause(snaps []*store.Snapshot, since time.Time) (ready *store.Snapshot, stopped bool) {
	for _, sn := range snaps {
		if sn.CreatedAt.Before(since) {
			continue
		}
		if sn.State == store.SnapReady {
			return sn, true
		}
		stopped = true
	}
	return nil, stopped
}

// finishPause deletes the pod of a sandbox whose pause snapshot is ready.
// The pod's address is cleared first, so the gateway stops forwarding.
func (e *Engine) finishPause(ctx context.Context, sb *store.Sandbox, snapID string, size int64, took time.Duration, afterDelete func()) error {
	sb.PodIP = ""
	if err := e.st.SaveOp(ctx, sb, sb.Lease, false); err != nil {
		return err
	}
	if err := e.retire(ctx, sb, "paused"); err != nil {
		if errors.Is(err, errPodPresent) && afterDelete != nil {
			afterDelete()
		}
		return err
	}
	now := time.Now()
	sb.State, sb.PausedAt, sb.RestoreSnapshot = store.Paused, &now, snapID
	sb.Pod, sb.Namespace = "", ""
	if !sb.AutoPause {
		sb.Reason, sb.Message = "", ""
	}
	e.audit("sandbox paused", "sandbox", sb.ID, "snapshot", snapID, "bytes", size, "auto", sb.AutoPause)
	if took > 0 {
		e.m.Snapshot("pause", size, took)
	}
	return e.st.SaveOp(ctx, sb, sb.Lease, true)
}

// activeSince reports whether an automatic pause should give way: traffic
// reached the sandbox after the pause began.
func (e *Engine) activeSince(ctx context.Context, sb *store.Sandbox) bool {
	if !sb.AutoPause {
		return false
	}
	cur, err := e.st.GetSandbox(ctx, sb.ID, "")
	return err == nil && cur.LastActivityAt.After(sb.TransitionAt)
}

// stop deletes a sandbox's pod and its non-failed pause snapshots.
func (e *Engine) stop(ctx context.Context, sb *store.Sandbox) error {
	if sb.Pod != "" {
		if err := e.retire(ctx, sb, "stopped"); err != nil {
			return err
		}
	}
	snaps, err := e.st.PauseSnapshotsOf(ctx, sb.ID)
	if err != nil {
		return err
	}
	for _, sn := range snaps {
		if sn.State == store.SnapFailed {
			continue // retained independently of the sandbox
		}
		if err := e.obj.Delete(ctx, sn.ObjectKey); err != nil {
			return err
		}
		if err := e.st.DeleteSnapshotRow(ctx, sn.ID); err != nil {
			return err
		}
	}
	now := time.Now()
	sb.State, sb.EndedAt = store.Terminated, &now
	sb.Pod, sb.Namespace, sb.PodIP, sb.RestoreSnapshot = "", "", "", ""
	e.audit("sandbox terminated", "sandbox", sb.ID, "reason", sb.Reason)
	return e.st.SaveOp(ctx, sb, sb.Lease, true)
}

var errPodPresent = errors.New("waiting for assigned pod deletion")

func (e *Engine) fenced(sb *store.Sandbox) bool {
	cl := e.cfg.Clients[sb.Client]
	return cl != nil && cl.LifecycleScopeKey != ""
}

// The assignment is durable before bind. Keep its namespace and unique
// name until a current GET rules out every UID under that name, even if
// another replica already forgot the pod row.
func (e *Engine) retire(ctx context.Context, sb *store.Sandbox, why string) error {
	if err := e.deletePod(ctx, sb.Namespace, sb.Pod, why); err != nil {
		return err
	}
	if sb.Pod != "" && e.fenced(sb) {
		absent, err := e.kc.PodAbsent(ctx, sb.Namespace, sb.Pod)
		if err != nil {
			return errors.New("cannot confirm assigned pod deletion")
		}
		if !absent {
			return errPodPresent
		}
	}
	return nil
}

// deletePod deletes a pod and marks its row; the reconciler forgets the row
// once Kubernetes has it gone.
func (e *Engine) deletePod(ctx context.Context, ns, name, why string) error {
	if name == "" {
		return nil
	}
	if err := e.st.SetPodPhase(ctx, name, store.PodDeleting, why); err != nil {
		return err
	}
	if err := e.kc.Delete(ctx, ns, name); err != nil {
		f := kube.APIFailure("delete pod "+name, err)
		return errors.New(f.What)
	}
	e.audit("pod deleted", "pod", name, "namespace", ns, "why", why)
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

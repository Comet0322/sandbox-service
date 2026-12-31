package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/metrics"
	"github.com/Comet0322/sandbox-service/internal/store"
	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func retirementEngine(st *store.Store, cs kubernetes.Interface) *Engine {
	cfg := &config.Config{Clients: map[string]*config.Client{"client": {LifecycleScopeKey: "owner"}}}
	return New(cfg, nil, st, kube.New(cs, "test", []string{"test"}, nil), nil, nil, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func retirementStore(t *testing.T, state string) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), storetest.DB(t, "retire"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if _, err := st.InsertSandbox(t.Context(), &store.Sandbox{ID: "box", Client: "client", Runtime: "r", State: state, CreatedAt: time.Now()}, ""); err != nil {
		t.Fatal(err)
	}
	sb := claimRetirement(t, st)
	sb.Pod, sb.Namespace, sb.Generation = "assigned", "test", 1
	if err := st.SaveOp(t.Context(), sb, sb.Lease, true); err != nil {
		t.Fatal(err)
	}
	return st
}

func claimRetirement(t *testing.T, st *store.Store) *store.Sandbox {
	t.Helper()
	ops, err := st.ClaimOps(t.Context(), "test", time.Minute, 1)
	if err != nil || len(ops) != 1 {
		t.Fatal(ops, err)
	}
	return ops[0]
}

// No pod row or watch entry survives. The sandbox assignment alone must
// keep a slot charged across a controller restart and an API outage.
func TestFencedRetirement(t *testing.T) {
	for _, state := range []string{store.Pausing, store.Stopping, store.Resuming, store.Pending} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			st := retirementStore(t, state)
			attempt := func(e *Engine, sb *store.Sandbox) error {
				switch state {
				case store.Pausing:
					return e.finishPause(ctx, sb, "snap", 1, 0, nil)
				case store.Stopping:
					return e.stop(ctx, sb)
				case store.Resuming:
					return e.giveUp(ctx, sb, true, "failed", "failure")
				default:
					return e.start(ctx, sb, &config.Runtime{}, false)
				}
			}
			cs := fake.NewClientset()
			cs.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("denied") })
			sb := claimRetirement(t, st)
			if err := attempt(retirementEngine(st, cs), sb); err == nil {
				t.Fatal("absence inferred from API error")
			}
			if err := st.ReleaseOp(ctx, sb.ID, sb.Lease); err != nil {
				t.Fatal(err)
			}
			recovered := claimRetirement(t, st)
			if recovered.Pod != "assigned" || recovered.Generation != 1 || recovered.State != state {
				t.Fatal(recovered)
			}
			if state == store.Pending {
				return
			}
			if err := attempt(retirementEngine(st, fake.NewClientset()), recovered); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetSandbox(ctx, sb.ID, "client")
			if err != nil || got.Pod != "" || got.State == state {
				t.Fatal(got, err)
			}
		})
	}
}

func TestFencedLossKeepsDiagnosis(t *testing.T) {
	ctx := t.Context()
	st := retirementStore(t, store.Pending)
	sb := claimRetirement(t, st)
	sb.State = store.Running
	if err := st.SaveOp(ctx, sb, sb.Lease, true); err != nil {
		t.Fatal(err)
	}
	cs := fake.NewClientset()
	cs.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("denied") })
	const cause = "the pod ran out of memory (limit 1Gi)"
	sb, err := st.GetSandbox(ctx, sb.ID, "client")
	if err != nil {
		t.Fatal(err)
	}
	if retirementEngine(st, cs).failLost(ctx, sb, cause) {
		t.Fatal("released before absence")
	}
	got, err := st.GetSandbox(ctx, sb.ID, "client")
	if err != nil || got.State != store.Running || got.Reason != ReasonPodLost || got.Message != cause || got.Pod != sb.Pod {
		t.Fatal(got, err)
	}
	if !retirementEngine(st, fake.NewClientset()).failLost(ctx, got, "the pod was lost") {
		t.Fatal("loss did not complete")
	}
	got, err = st.GetSandbox(ctx, sb.ID, "client")
	if err != nil || got.State != store.Failed || got.Message != cause || got.Pod != "" {
		t.Fatal(got, err)
	}
}

func TestReconcileLossRetriesBeforeDelete(t *testing.T) {
	for _, fault := range []string{"invalidation", "write-error"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			url := storetest.DB(t, "retry")
			st, err := store.Open(ctx, url)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			db, err := pgx.Connect(ctx, url)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close(ctx)
			sb := &store.Sandbox{ID: "box", Client: "client", Runtime: "r", State: store.Pending, CreatedAt: time.Now()}
			if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
				t.Fatal(err)
			}
			sb = claimRetirement(t, st)
			sb.State, sb.Generation, sb.Pod, sb.Namespace, sb.PodIP = store.Running, 1, "assigned", "test", "10.1.2.3"
			if err := st.SaveOp(ctx, sb, sb.Lease, true); err != nil {
				t.Fatal(err)
			}
			p := &store.Pod{Name: sb.Pod, Namespace: sb.Namespace, Runtime: sb.Runtime, Generation: sb.Generation, SandboxID: sb.ID, Phase: store.PodBound, CreatedAt: time.Now()}
			if err := st.InsertPod(ctx, p); err != nil {
				t.Fatal(err)
			}
			cs := fake.NewClientset()
			e := retirementEngine(st, cs)
			const cause = "the pod ran out of memory (limit 1Gi)"
			if fault == "invalidation" {
				// Hold the revision bump uncommitted until the loss recorder has
				// read the old revision and is waiting on this same sandbox row.
				tx, err := db.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				if _, err := tx.Exec(ctx, "UPDATE sandboxes SET revision=revision+1 WHERE id='box'"); err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				go func() { defer close(done); e.reconcileLoss(ctx, p, cause) }()
				for {
					var waiting bool
					if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
						t.Fatal(err)
					}
					if waiting {
						break
					}
					select {
					case <-done:
						t.Fatal("loss recording did not wait for invalidation")
					case <-time.After(10 * time.Millisecond):
					}
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				<-done
			} else {
				if _, err := db.Exec(ctx, "ALTER TABLE sandboxes ADD CONSTRAINT reject_loss CHECK(reason <> 'POD_LOST')"); err != nil {
					t.Fatal(err)
				}
				e.reconcileLoss(ctx, p, cause)
				if _, err := db.Exec(ctx, "ALTER TABLE sandboxes DROP CONSTRAINT reject_loss"); err != nil {
					t.Fatal(err)
				}
			}
			current, err := st.GetPod(ctx, p.Name)
			if err != nil || current.Phase != store.PodBound || len(cs.Actions()) != 0 {
				t.Fatal("premature deletion", current, cs.Actions(), err)
			}
			// Retry after restart. A missing confirmation must still retain
			// the diagnosis and assignment for the next sweep.
			cs.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("denied") })
			retirementEngine(st, cs).reconcileLoss(ctx, p, cause)
			held, err := st.GetSandbox(ctx, sb.ID, sb.Client)
			if err != nil || held.State != store.Running || held.Pod != p.Name || held.PodIP != "" || held.Message != cause {
				t.Fatal(held, err)
			}
			if !retirementEngine(st, fake.NewClientset()).failLost(ctx, held, "the pod was lost") {
				t.Fatal("loss did not complete")
			}
			got, err := st.GetSandbox(ctx, sb.ID, sb.Client)
			if err != nil || got.State != store.Failed || got.Message != cause || got.Pod != "" {
				t.Fatal(got, err)
			}
		})
	}
}

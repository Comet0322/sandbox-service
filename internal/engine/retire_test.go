package engine

import (
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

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
					return e.finishPause(ctx, sb, "snap", 1, 0)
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
	if retirementEngine(st, cs).failLost(ctx, sb.ID, sb.Pod, sb.Generation, cause) {
		t.Fatal("released before absence")
	}
	got, err := st.GetSandbox(ctx, sb.ID, "client")
	if err != nil || got.State != store.Running || got.Reason != ReasonPodLost || got.Message != cause || got.Pod != sb.Pod {
		t.Fatal(got, err)
	}
	if !retirementEngine(st, fake.NewClientset()).failLost(ctx, sb.ID, sb.Pod, sb.Generation, "the pod was lost") {
		t.Fatal("loss did not complete")
	}
	got, err = st.GetSandbox(ctx, sb.ID, "client")
	if err != nil || got.State != store.Failed || got.Message != cause || got.Pod != "" {
		t.Fatal(got, err)
	}
}

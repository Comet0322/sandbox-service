package engine

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"

	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestQuotaRecovery(t *testing.T) {
	ctx := t.Context()
	fc := newFakeCluster(time.Millisecond, time.Second)
	cfg := stormConfig(t, storetest.DB(t, "quota"), fakeExecd(t), stormRuntime{version: 1, image: "example/image:1", max: 10})
	cfg.Namespaces[0].SoftCap = 2
	var calls atomic.Int32
	var full atomic.Bool
	full.Store(true)
	fc.cs.PrependReactor("create", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		calls.Add(1)
		if full.Load() {
			return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "test", errors.New("exceeded quota: cap, requested: pods=1, used: pods=2, limited: pods=2"))
		}
		return false, nil, nil
	})
	a, b := startReplica(t, fc, cfg).eng, startReplica(t, fc, cfg).eng
	create := func(e *Engine) error {
		_, err := e.newPod(ctx, e.runtime("r1"), "box", 1, "", "", nil)
		return err
	}
	burst := func() {
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Go(func() {
				if err := create([]*Engine{a, b}[i%2]); !errors.Is(err, errNoRoom) {
					t.Errorf("expected capacity wait, got %v", err)
				}
			})
		}
		wg.Wait()
	}
	burst()
	if n := calls.Load(); n != 1 {
		t.Errorf("concurrent attempts across replicas: %d, want 1", n)
	}
	full.Store(false)
	waitFor(t, 5*time.Second, "external quota release", func() bool { return create(a) == nil })
}

package engine

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)

func TestAmbiguousCreate(t *testing.T) {
	for _, committed := range []bool{true, false} {
		name := "absent"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			fc := newFakeCluster(time.Millisecond, 300*time.Millisecond)
			cfg := stormConfig(t, stormDB(t), fakeExecd(t), stormRuntime{version: 1, image: "example/image:1", max: 1})
			var attempts atomic.Int32
			var unavailable atomic.Bool
			unavailable.Store(true)
			fc.cs.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
				if unavailable.Load() {
					return true, nil, errors.New("GET unavailable")
				}
				return false, nil, nil
			})
			fc.cs.PrependReactor("create", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
				if attempts.Add(1) != 1 {
					return false, nil, nil
				}
				if committed {
					pd := a.(ktesting.CreateAction).GetObject().(*corev1.Pod)
					pd.CreationTimestamp = metav1.Now()
					if err := fc.cs.Tracker().Create(corev1.SchemeGroupVersion.WithResource("pods"), pd, pd.Namespace); err != nil {
						t.Fatal(err)
					}
				}
				return true, nil, errors.New("connection reset by peer")
			})
			a, b := startReplica(t, fc, cfg).eng, startReplica(t, fc, cfg).eng
			create := func(e *Engine, id string) error {
				_, err := e.newPod(t.Context(), e.runtime("r1"), id, 1, "", "", nil)
				return err
			}
			if err := create(a, "one"); err == nil || errors.Is(err, errNoRoom) {
				t.Fatalf("expected API error: %v", err)
			}
			if err := create(b, "two"); !errors.Is(err, errNoRoom) || attempts.Load() != 1 {
				t.Fatalf("unsafe retry %v, attempts %d", err, attempts.Load())
			}
			unavailable.Store(false)
			waitFor(t, 6*time.Second, "confirmed retirement", func() bool { return create(b, "two") == nil })
			pods, err := fc.cs.CoreV1().Pods("sb").List(t.Context(), metav1.ListOptions{})
			if err != nil || len(pods.Items) != 1 {
				t.Fatalf("expected one Pod: %v %v", pods, err)
			}
		})
	}
}

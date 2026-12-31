package engine

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)

func TestAmbiguousCreate(t *testing.T) {
	for _, name := range []string{"absent", "committed", "late"} {
		t.Run(name, func(t *testing.T) {
			fc := newFakeCluster(time.Millisecond, 300*time.Millisecond)
			cfg := stormConfig(t, stormDB(t), fakeExecd(t), stormRuntime{version: 1, image: "example/image:1", max: 1})
			var attempts atomic.Int32
			var sent *corev1.Pod
			gvr := corev1.SchemeGroupVersion.WithResource("pods")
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
				sent = a.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
				sent.UID = "original"
				sent.CreationTimestamp = metav1.Now()
				if name == "committed" {
					if err := fc.cs.Tracker().Create(gvr, sent, sent.Namespace); err != nil {
						t.Fatal(err)
					}
				}
				return true, nil, errors.New("connection reset by peer")
			})
			a, b := startReplica(t, fc, cfg), startReplica(t, fc, cfg)
			create := func(e *Engine, id string) error {
				_, err := e.newPod(t.Context(), e.runtime("r1"), id, 1, "", "", nil)
				return err
			}
			if err := create(a.eng, "one"); err == nil || errors.Is(err, errNoRoom) {
				t.Fatalf("expected API error: %v", err)
			}
			if err := create(b.eng, "two"); !errors.Is(err, errNoRoom) || attempts.Load() != 1 {
				t.Fatalf("unsafe retry %v, attempts %d", err, attempts.Load())
			}
			a.stop()
			b.stop()
			unavailable.Store(false)
			b = startReplica(t, fc, cfg)
			if name != "committed" {
				if err := b.eng.reconcilePods(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := create(b.eng, "two"); !errors.Is(err, errNoRoom) {
					t.Fatalf("early 404 released reservation: %v", err)
				}
				if name == "late" {
					if err := fc.cs.Tracker().Create(gvr, sent, sent.Namespace); err != nil {
						t.Fatal(err)
					}
				} else {
					conn, err := pgx.Connect(t.Context(), cfg.Database.URL)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close(t.Context())
					// Advance the quarantine deadline without sleeping through it.
					if _, err := conn.Exec(t.Context(), `UPDATE pods SET confirm_after=now()-interval '1 second'`); err != nil {
						t.Fatal(err)
					}
				}
				b.eng.Nudge()
			}
			waitFor(t, 6*time.Second, "confirmed retirement", func() bool { return create(b.eng, "two") == nil })
			pods, err := fc.cs.CoreV1().Pods("sb").List(t.Context(), metav1.ListOptions{})
			if err != nil || len(pods.Items) != 1 {
				t.Fatalf("expected one Pod: %v %v", pods, err)
			}
		})
	}
}

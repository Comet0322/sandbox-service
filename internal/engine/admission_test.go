package engine

import (
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/store"
)

func TestCapacityNeedsConfirmedAbsence(t *testing.T) {
	ctx := t.Context()
	st := retirementStore(t, store.Stopping)
	p := &store.Pod{Name: "assigned", Runtime: "r", Namespace: "test", Phase: store.PodDeleting, CreatedAt: time.Now()}
	if err := st.InsertPod(ctx, p); err != nil {
		t.Fatal(err)
	}
	// No watch. The GET first fails, then sees a terminating Pod.
	now := metav1.Now()
	cs := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name, DeletionTimestamp: &now}})
	denied := true
	cs.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		if denied {
			return true, nil, errors.New("GET unavailable")
		}
		return false, nil, nil
	})
	e := retirementEngine(st, cs)
	e.rts = &runtimes.Source{}
	changed := e.capacityChanged()
	for _, denied = range []bool{true, false} {
		e.reconcilePod(ctx, p)
		if _, err := st.GetPod(ctx, p.Name); err != nil {
			t.Fatal(err)
		}
		select {
		case <-changed:
			t.Fatal("premature wake")
		default:
		}
	}
	if err := cs.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	e.reconcilePod(ctx, p)
	if _, err := st.GetPod(ctx, p.Name); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected row gone: %v", err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("missing release wake")
	}
}

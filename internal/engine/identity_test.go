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

	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/store"
	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestRecoveryRejectsNamesakes(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, storetest.DB(t, "recovery"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cs := fake.NewClientset()
	e := retirementEngine(st, cs)
	e.cfg.Instance = "test"
	p := &store.Pod{Namespace: "test", Name: "attempt", Runtime: "r", Hash: "h", Phase: store.PodStarting, Attempt: "nonce", CreatedAt: time.Now()}
	if ok, err := st.ReservePod(ctx, p, 1, 1); err != nil || !ok {
		t.Fatal(err)
	}
	p.Phase = store.PodDeleting
	if err := st.FinishCreate(ctx, p, true, false); err != nil {
		t.Fatal(err)
	}
	want := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name, UID: "one",
		Labels:      map[string]string{kube.ManagedBy: kube.ManagedByValue, kube.InstanceLabel: "test", kube.RuntimeLabel: "r", kube.HashLabel: "h", kube.RoleLabel: "sandbox"},
		Annotations: map[string]string{kube.AttemptAnnotation: p.Attempt}}}
	current := want.DeepCopy()
	cs.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) { return true, current.DeepCopy(), nil })
	deletes := 0
	cs.PrependReactor("delete", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		deletes++
		// A different Pod won the name after the GET. A real apiserver
		// rejects the UID precondition on that replacement.
		current.UID = "two"
		opts := a.(ktesting.DeleteAction).GetDeleteOptions()
		if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != "one" {
			t.Error("missing UID guard")
		}
		return true, nil, errors.New("UID conflict")
	})
	for _, replace := range []func(*corev1.Pod){
		func(p *corev1.Pod) { p.UID = "" },
		func(p *corev1.Pod) { p.Labels = nil },
		func(p *corev1.Pod) { p.Labels[kube.InstanceLabel] = "other" },
		func(p *corev1.Pod) { p.Labels[kube.RuntimeLabel] = "other" },
		func(p *corev1.Pod) { p.Annotations[kube.AttemptAnnotation] = "other" },
	} {
		current = want.DeepCopy()
		replace(current)
		e.reconcilePod(ctx, p)
		if deletes != 0 {
			t.Fatal("deleted an unverified target")
		}
	}
	current = want.DeepCopy()
	e.reconcilePod(ctx, p)
	row, err := st.GetPod(ctx, p.Name)
	if err != nil || row.ObservedUID != "one" {
		t.Fatalf("identity was not pinned: %v %v", row, err)
	}
	e.reconcilePod(ctx, row)
	if deletes != 1 {
		t.Fatalf("expected only the original deletion attempt, got %d", deletes)
	}
}

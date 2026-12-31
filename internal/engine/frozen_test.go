package engine

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

func TestFrozenEntryRechecksIdentity(t *testing.T) {
	for _, change := range []string{"UID", "lease"} {
		t.Run(change, func(t *testing.T) { checkFrozenRetry(t, change) })
	}
}

func checkFrozenRetry(t *testing.T, change string) {
	ctx := t.Context()
	now := metav1.Now()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "assigned", UID: "original", DeletionTimestamp: &now}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"}}
	cs := fake.NewClientset(p)
	st := retirementStore(t, store.Pausing)
	e := retirementEngine(st, cs)
	var err error
	e.keys, err = secret.New([]byte(strings.Repeat("m", 40)), []byte(strings.Repeat("p", 40)))
	if err != nil {
		t.Fatal(err)
	}
	sb := claimRetirement(t, st)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("sent to replacement")
			return
		}
		if change == "lease" {
			if err := st.ReleaseOp(ctx, sb.ID, sb.Lease); err != nil {
				t.Error(err)
			}
		} else {
			replacement := p.DeepCopy()
			replacement.UID = "other"
			replacement.DeletionTimestamp = nil
			gvr := corev1.SchemeGroupVersion.WithResource("pods")
			if err := cs.Tracker().Delete(gvr, p.Namespace, p.Name); err != nil {
				t.Error(err)
			}
			if err := cs.Tracker().Create(gvr, replacement, p.Namespace); err != nil {
				t.Error(err)
			}
		}
		fmt.Fprint(w, "data: {\"type\":\"stdout\",\"text\":\"WAIT\"}\n\ndata: {\"type\":\"execution_complete\",\"exit_code\":1}\n\n")
	}))
	defer srv.Close()
	rt := &config.Runtime{ExecdSpec: config.Execd{Port: srv.Listener.Addr().(*net.TCPAddr).Port}}

	for _, entry := range []string{"", "ENTRY multiple", "ENTRY 4:0;", "ENTRY 17:777"} {
		e.endFrozenEntry(ctx, sb, rt, p, entry)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

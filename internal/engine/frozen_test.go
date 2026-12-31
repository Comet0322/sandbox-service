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
	for _, change := range []string{"UID", "lease", "interrupted", "interrupted-lease", "rejected", "uncertain", "auth"} {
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
	const interrupted = `data: {"type":"error","error":{"ename":"CommandExecError","evalue":"-1","traceback":["signal: terminated"],"exit_code":-1}}

`
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if change == "interrupted" && n <= 2 {
			fmt.Fprint(w, interrupted)
			return
		}
		if change == "auth" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if change == "uncertain" {
			fmt.Fprint(w, `data: {"type":"stdout","text":"unexpected"}

`, interrupted)
			return
		}
		if change == "rejected" {
			fmt.Fprint(w, strings.Replace(interrupted, "signal: terminated", "signal: killed", 1))
			return
		}
		if n != 1 {
			t.Error("sent to replacement")
			return
		}
		if strings.HasSuffix(change, "lease") {
			if err := st.ReleaseOp(ctx, sb.ID, sb.Lease); err != nil {
				t.Error(err)
			}
			if change == "interrupted-lease" {
				fmt.Fprint(w, interrupted)
				return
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
		fmt.Fprint(w, `data: {"type":"stdout","text":"WAIT\n"}

data: {"type":"error","error":{"ename":"CommandExecError","evalue":"2","traceback":["exit status 2"],"exit_code":2}}

`)
	}))
	defer srv.Close()
	rt := &config.Runtime{ExecdSpec: config.Execd{Port: srv.Listener.Addr().(*net.TCPAddr).Port}}

	for _, entry := range []string{"", "ENTRY multiple", "ENTRY 4:0;", "ENTRY 17:777"} {
		e.endFrozenEntry(ctx, sb, rt, p, entry)
	}
	want := int32(1)
	if change == "interrupted" {
		want = 2
	}
	if calls.Load() != want {
		t.Fatalf("calls=%d", calls.Load())
	}
}

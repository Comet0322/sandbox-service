package api

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/store"
)

func TestLivePodsAuth(t *testing.T) {
	h := newServer(t, nil, "")
	for key, want := range map[string]int{"": 401, "bad": 401, resolverKey: 403} {
		if code, _ := doAs(t, h, key, "GET", "/v1/live-pods", nil); code != want {
			t.Errorf("HTTP %d, want %d", code, want)
		}
	}
	if code, _ := do(t, h, "GET", "/v1/resolve", nil); code != 403 {
		t.Errorf("resolve HTTP %d, want 403", code)
	}
}

func assignPod(t *testing.T, st *store.Store, client, name, ns, rt string, gen int) {
	t.Helper()
	ctx := t.Context()
	sb := &store.Sandbox{ID: "sbx-" + name, Client: client, Runtime: rt, State: store.Pending, CreatedAt: time.Now()}
	if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
		t.Fatal(err)
	}
	ops, err := st.ClaimOps(ctx, "test", time.Minute, 1)
	if err != nil || len(ops) != 1 || ops[0].ID != sb.ID {
		t.Fatalf("claim %s: %v", name, err)
	}
	sb.State, sb.Generation, sb.Namespace, sb.Pod = store.Running, 2, ns, name
	if gen == 0 {
		sb.State, sb.Namespace, sb.Pod, sb.RestoreSnapshot = store.Paused, "", "", "snapshot"
	} else if err := st.InsertPod(ctx, &store.Pod{Name: name, Namespace: ns, Runtime: rt, Hash: "h", SandboxID: sb.ID, Generation: gen, Phase: store.PodStarting, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveOp(ctx, sb, ops[0].Lease, true); err != nil {
		t.Fatal(err)
	}
}

func TestLivePods(t *testing.T) {
	st := testStore(t)
	cs := fake.NewClientset()
	h, _ := serverWithPods(t, st, "", engine{}, kube.New(cs, "test", []string{"a", "b"}, nil))
	read := func(key string, want ...livePod) {
		t.Helper()
		code, body := doAs(t, h, key, "GET", "/v1/live-pods?client=f&namespace=b&runtime=r2", nil)
		var got podInventory
		if code != 200 || json.Unmarshal(body, &got) != nil || got.Pods == nil || !slices.Equal(got.Pods, want) {
			t.Fatalf("HTTP %d %s", code, body)
		}
		if _, err := time.Parse(time.RFC3339Nano, got.ObservedAt); err != nil {
			t.Fatal(err)
		}
	}
	read(clientKey)
	for _, name := range []string{"live", "other", "gone", "snapshot", "spare", "old", "detached", "wronghash", "foreign", "outside", "failed", "succeeded", "terminating"} {
		client, ns, rt, gen := "a", "a", "r1", 2
		switch name {
		case "other":
			client = "f"
		case "old":
			gen = 1
		case "snapshot":
			gen = 0
		case "foreign":
			rt = "r2"
		case "outside":
			ns = "b"
		}
		if name == "spare" || name == "detached" {
			p := &store.Pod{Name: name, Namespace: ns, Runtime: rt, Hash: "h", Phase: store.PodReady, CreatedAt: time.Now()}
			if name == "detached" {
				p.SandboxID, p.Generation = "sbx-live", 1
			}
			if err := st.InsertPod(t.Context(), p); err != nil {
				t.Fatal(err)
			}
		} else {
			assignPod(t, st, client, name, ns, rt, gen)
		}
		if name == "gone" || name == "snapshot" {
			continue
		}
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name), Labels: map[string]string{
			kube.ManagedBy: kube.ManagedByValue, kube.InstanceLabel: "test", kube.RoleLabel: "sandbox", kube.RuntimeLabel: rt, kube.HashLabel: "h",
		}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		switch name {
		case "live":
			p.Status.Phase = corev1.PodPending
		case "wronghash":
			p.Labels[kube.HashLabel] = "other"
		case "failed":
			p.Status.Phase = corev1.PodFailed
		case "succeeded":
			p.Status.Phase = corev1.PodSucceeded
		case "terminating":
			now := metav1.Now()
			p.DeletionTimestamp = &now
		}
		if err := cs.Tracker().Add(p); err != nil {
			t.Fatal(err)
		}
	}
	read(clientKey, livePod{"sbx-live", 2, "uid-live"})
	read(overrideKey, livePod{"sbx-other", 2, "uid-other"})
	if len(cs.Actions()) != 2 {
		t.Fatalf("want one list per nonempty request, got %d actions", len(cs.Actions()))
	}
	cs.PrependReactor("list", "pods", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("private detail") })
	code, body := do(t, h, "GET", "/v1/live-pods", nil)
	if code != 503 || strings.Contains(string(body), "private detail") || strings.Contains(string(body), "uid-live") {
		t.Fatalf("HTTP %d %s", code, body)
	}
}

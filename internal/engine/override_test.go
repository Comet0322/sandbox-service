package engine

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Comet0322/sandbox-service/internal/store"
)

// TestOverrideSkipsTheWarmPool: a sandbox with its own image gets a new pod
// running that image while a ready warm pod waits; the warm pod stays warm.
// A resume whose image's registry left the allowlist goes back to Paused
// with the reason. Needs SANDBOX_TEST_POSTGRES, as the warm storm.
func TestOverrideSkipsTheWarmPool(t *testing.T) {
	db := stormDB(t)
	fc := newFakeCluster(200*time.Millisecond, time.Second)
	cfg := stormConfig(t, db, fakeExecd(t), stormRuntime{version: 1, image: "example/work:1", warm: 1, max: 3})
	cfg.Registries = []string{"docker.io"}
	r := startReplica(t, fc, cfg)
	hash := cfg.Runtimes["r1"].Hash
	waitFor(t, 10*time.Second, "the warm pod never got ready", func() bool { return readyRows(t, db, hash) == 1 })

	ctx := context.Background()
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	insert := func(state string, img *store.WorkloadImage) string {
		now := time.Now()
		sb := &store.Sandbox{ID: "sbxov" + now.Format("150405.000000"), Client: "a", Runtime: "r1", State: state,
			Metadata: map[string]string{}, Image: img, CreatedAt: now, TransitionAt: now, LastActivityAt: now}
		if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
			t.Fatal(err)
		}
		r.eng.Nudge()
		return sb.ID
	}
	get := func(id string) *store.Sandbox {
		sb, err := st.GetSandbox(ctx, id, "a")
		if err != nil {
			t.Fatal(err)
		}
		return sb
	}

	id := insert(store.Pending, &store.WorkloadImage{URI: "python:3.12-alpine", Entrypoint: []string{"python", "-m", "http.server"}})
	waitFor(t, 15*time.Second, "the override sandbox never ran", func() bool { return get(id).State == store.Running })
	sb := get(id)
	pd, err := fc.cs.CoreV1().Pods(sb.Namespace).Get(ctx, sb.Pod, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if w := pd.Spec.Containers[0]; w.Image != "python:3.12-alpine" || w.Command[0] != "python" {
		t.Errorf("the sandbox's pod runs %s %q", w.Image, w.Command)
	}
	if n := readyRows(t, db, hash); n != 1 {
		t.Errorf("%d ready warm pods after the override, want the 1 untouched", n)
	}

	id = insert(store.Resuming, &store.WorkloadImage{URI: "quay.io/x/y:1", Entrypoint: []string{"y"}})
	waitFor(t, 10*time.Second, "the refused resume never settled", func() bool { return get(id).State == store.Paused })
	if sb := get(id); sb.Reason != ReasonImageRefused || sb.Pod != "" {
		t.Errorf("resume ended %s %q pod %q", sb.State, sb.Reason, sb.Pod)
	}
}

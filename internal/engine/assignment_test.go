package engine

import (
	"errors"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/store"
	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestDeleteOvertakesWarmClaim(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, storetest.DB(t, "lost"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.InsertSandbox(ctx, &store.Sandbox{ID: "box", Runtime: "r", Client: "client", State: store.Terminated, CreatedAt: time.Now()}, ""); err != nil {
		t.Fatal(err)
	}
	e := retirementEngine(st, fake.NewClientset())
	p := &store.Pod{Name: "spare", Namespace: "test", Runtime: "r", Phase: store.PodReady, CreatedAt: time.Now()}
	if err := st.InsertPod(ctx, p); err != nil {
		t.Fatal(err)
	}
	// An earlier worker has not yet observed that Delete revoked its lease.
	stale := &store.Sandbox{ID: "box", Runtime: "r", Client: "client", State: store.Pending, Lease: "superseded"}
	if err := e.start(ctx, stale, &config.Runtime{Name: "r"}, false); !errors.Is(err, store.ErrLostLease) {
		t.Fatal(err)
	}
	if row, err := st.GetPod(ctx, p.Name); err != nil || row.Phase != store.PodDeleting {
		t.Fatalf("unpublished claim still holds a Pod: %+v %v", row, err)
	}
}

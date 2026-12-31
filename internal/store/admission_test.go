package store

import (
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestAdmissionAcrossReplicas(t *testing.T) {
	ctx := t.Context()
	url := storetest.DB(t, "admission")
	openReplica := func() *Store {
		s, err := Open(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	a, b := openReplica(), openReplica()
	reserve := func(s *Store, name, namespace, runtime string, cap, max int, want bool) *Pod {
		t.Helper()
		p := &Pod{Name: name, Namespace: namespace, Runtime: runtime, Phase: PodStarting, CreatedAt: time.Now()}
		ok, err := s.ReservePod(ctx, p, cap, max)
		if err != nil || ok != want {
			t.Fatalf("%s reserve=%v want %v: %v", name, ok, want, err)
		}
		return p
	}
	finish := func(p *Pod, ok bool) {
		t.Helper()
		if err := a.FinishCreate(ctx, p, ok, !ok); err != nil {
			t.Fatal(err)
		}
	}
	old := reserve(a, "old", "a", "r", 2, 1, true)
	reserve(b, "parallel", "a", "other", 2, 1, false)
	finish(old, true)
	if err := a.SetPodPhase(ctx, old.Name, PodDeleting, "done"); err != nil {
		t.Fatal(err)
	}
	reserve(b, "runtime-limit", "b", "r", 2, 1, false)
	reserve(b, "soft-cap", "a", "other", 1, 1, false)
	finish(reserve(a, "refused", "a", "other", 2, 1, true), false)
	finish(reserve(b, "different-runtime", "a", "third", 2, 1, true), true)
	reserve(b, "cooldown", "a", "other", 3, 1, false)
	finish(reserve(b, "alternate", "b", "other", 2, 2, true), true)
	if ok, err := b.ReleasePod(ctx, old); err != nil || !ok {
		t.Fatalf("release %v: %v", ok, err)
	}
	// A previously refused runtime can use the slot immediately on the first replica.
	finish(reserve(a, "probe", "a", "other", 2, 2, true), false)
	if ok, err := a.ReleasePod(ctx, old); err != nil || ok {
		t.Fatalf("duplicate release %v: %v", ok, err)
	}
	reserve(b, "duplicate-probe", "a", "other", 2, 2, false)
}

func TestExpiredAdmission(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, storetest.DB(t, "expired"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	reserve := func(name string, want bool) *Pod {
		p := &Pod{Name: name, Namespace: "a", Runtime: "r", Phase: PodStarting, CreatedAt: time.Now()}
		if ok, err := s.ReservePod(ctx, p, 0, 10); err != nil || ok != want {
			t.Fatalf("%s reserve=%v: %v", name, ok, err)
		}
		return p
	}
	old := reserve("old", true)
	if _, err := s.db.Exec(ctx, `UPDATE pod_admission SET until_at=now()-interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	reserve("new", true)
	if err := s.FinishCreate(ctx, old, true, false); err != nil {
		t.Fatal(err)
	}
	reserve("blocked", false)
}

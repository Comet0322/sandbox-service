package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestBarrierWaitsForCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	url := storetest.DB(t, "barrier")
	old, err := open(ctx, url, 6)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	// A row written by a pre-upgrade replica has a usable revision immediately.
	if _, err := old.db.Exec(ctx, `INSERT INTO sandboxes(id,client,runtime,state,created_at,transition_at,last_activity_at,metadata)
 VALUES ('old','a','r','Running',now(),now(),now(),'{"owner":"one"}')`); err != nil {
		t.Fatal(err)
	}
	st, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f := Fence{Client: "a", ScopeKey: "owner", Scope: "one", Runtime: "r", Term: 1, Revision: 1}
	if err := st.Barrier(ctx, f); err != nil {
		t.Fatal(err)
	}
	tx, err := old.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := f.lock(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE sandboxes SET state='Pausing' WHERE id='old'"); err != nil {
		t.Fatal(err)
	}
	next := f
	next.Term++
	done := make(chan error, 1)
	go func() { done <- st.Barrier(ctx, next) }()
	// Observe lock contention in Postgres rather than assuming a scheduling delay.
	for {
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks
 WHERE pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("barrier returned before commit: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	row, err := st.GetSandbox(ctx, "old", "a")
	if err != nil || row.State != Pausing || row.Revision != 2 {
		t.Fatal(row, err)
	}
	if err := old.Invalidate(ctx, f, row.ID); !errors.Is(err, ErrStaleTerm) {
		t.Fatal(err)
	}
	next.Runtime = "other"
	if err := st.FencedTransition(ctx, next, row.ID, Stopping); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestSweepObservation(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, storetest.DB(t, "sweep"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.InsertSandbox(ctx, &Sandbox{ID: "box", Client: "client", Runtime: "r", State: Running, CreatedAt: time.Now()}, ""); err != nil {
		t.Fatal(err)
	}
	old, err := st.GetSandbox(ctx, "box", "client")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.SweepTransition(ctx, old, Pausing, "idle", ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := st.Transition(ctx, old.ID, "", []string{Pausing}, Running, "failure", "", false); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := st.SweepTransition(ctx, old, Pausing, "idle", ""); ok || err != nil {
		t.Fatal(ok, err)
	}
	current, err := st.GetSandbox(ctx, "box", "client")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetExpiry(ctx, "box", "client", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.SweepTransition(ctx, current, Stopping, "expired", ""); ok || err != nil {
		t.Fatal(ok, err)
	}
}

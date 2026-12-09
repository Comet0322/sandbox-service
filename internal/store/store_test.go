package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestEgressDomainsRoundTrip(t *testing.T) {
	url := storetest.DB(t, "store")
	ctx := context.Background()
	st, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	for name, domains := range map[string][]string{"some": {"a.com", "*.b.org"}, "none": nil} {
		sb := &Sandbox{ID: "sbxtest" + name + now.Format("150405.000000"), Client: "c", Runtime: "r", State: Pending,
			Metadata: map[string]string{}, EgressDomains: domains, CreatedAt: now, TransitionAt: now, LastActivityAt: now}
		if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetSandbox(ctx, sb.ID, "c")
		if err != nil {
			t.Fatal(err)
		}
		if got.EgressDomains == nil || !slices.Equal(got.EgressDomains, domains) {
			t.Errorf("%s: got %#v, want %#v", name, got.EgressDomains, domains)
		}
	}
}

func TestImageRoundTrip(t *testing.T) {
	url := storetest.DB(t, "store")
	ctx := context.Background()
	st, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	for name, img := range map[string]*WorkloadImage{
		"override":        {URI: "python:3.12-alpine", Entrypoint: []string{"python", "-m", "http.server"}},
		"entrypoint only": {Entrypoint: []string{"sleep", "9"}},
		"runtime's":       nil,
	} {
		sb := &Sandbox{ID: "sbximg" + now.Format("150405.000000") + name, Client: "c", Runtime: "r", State: Pending,
			Metadata: map[string]string{}, Image: img, CreatedAt: now, TransitionAt: now, LastActivityAt: now}
		if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetSandbox(ctx, sb.ID, "c")
		if err != nil {
			t.Fatal(err)
		}
		if (got.Image == nil) != (img == nil) || img != nil && (got.Image.URI != img.URI || !slices.Equal(got.Image.Entrypoint, img.Entrypoint)) {
			t.Errorf("%s: got %#v, want %#v", name, got.Image, img)
		}
	}
}

// TestPauseSnapshotTimedByTheDatabase: a pause snapshot's created_at is
// Postgres's, as the sandbox's transition_at, whatever the replica's clock
// says, so a retried pause can compare the two.
func TestPauseSnapshotTimedByTheDatabase(t *testing.T) {
	url := storetest.DB(t, "store")
	ctx := context.Background()
	st, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	sb := &Sandbox{ID: "sbxpauseclock", Client: "c", Runtime: "r", State: Running,
		Metadata: map[string]string{}, CreatedAt: now, TransitionAt: now, LastActivityAt: now}
	if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.Transition(ctx, sb.ID, "", []string{Running}, Pausing, "", "", false); err != nil || !ok {
		t.Fatalf("transition: %v %v", ok, err)
	}
	cur, err := st.GetSandbox(ctx, sb.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	// A replica whose clock is an hour behind.
	sn := &Snapshot{ID: "pause-clock", Client: "c", Runtime: "r", SandboxID: sb.ID, ObjectKey: "k", CreatedAt: now.Add(-time.Hour)}
	if err := st.InsertPauseSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	snaps, err := st.PauseSnapshotsOf(ctx, sb.ID)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("pause snapshots %v, %v", snaps, err)
	}
	if snaps[0].CreatedAt.Before(cur.TransitionAt) || !sn.CreatedAt.Equal(snaps[0].CreatedAt) {
		t.Fatalf("created %v (returned %v), the pause began %v", snaps[0].CreatedAt, sn.CreatedAt, cur.TransitionAt)
	}
}

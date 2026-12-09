package store

import (
	"context"
	"strings"
	"testing"

	"github.com/Comet0322/sandbox-service/internal/store/storetest"
	"github.com/jackc/pgx/v5"
)

// legacy connects as v0.1.0 does: pgx with the URL as given, no
// application_name.
func legacy(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// TestUpgradeGuardFromV010: a database no runtime set was stored in (v0.1.0's,
// or a new one) gets the guard; it holds while another client is connected as
// the service's user and clears, for good, once none is.
func TestUpgradeGuardFromV010(t *testing.T) {
	ctx := context.Background()
	url := storetest.DB(t, "guard")
	old := legacy(t, url) // a v0.1.0 replica, before and after the upgrade
	st, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	g, err := st.UpgradeGuard(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Held || len(g.Others) != 1 || g.Others[0].ApplicationName != "" || !strings.Contains(g.Reason, "before v0.2.0") {
		t.Fatalf("with a v0.1.0 client connected: %+v", g)
	}
	// Our own other connections do not count.
	st2, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if g, _ := st2.UpgradeGuard(ctx); len(g.Others) != 1 {
		t.Fatalf("this version's connections counted: %+v", g)
	}
	_ = old.Close(ctx)
	if g, err := st.UpgradeGuard(ctx); err != nil || g.Held {
		t.Fatalf("after the v0.1.0 client left: %+v %v", g, err)
	}
	// Cleared for every replica, and for good.
	_ = legacy(t, url)
	if g, err := st2.UpgradeGuard(ctx); err != nil || g.Held {
		t.Fatalf("held again: %+v %v", g, err)
	}
}

// TestNoUpgradeGuardFromV020: a database v0.2.0 ran on (a runtime set is
// stored) never gets the guard, whoever else is connected.
func TestNoUpgradeGuardFromV020(t *testing.T) {
	ctx := context.Background()
	url := storetest.DB(t, "guard")
	v020, err := open(ctx, url, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := v020.PublishRuntimeSet(ctx, &RuntimeSetRow{Version: 1, Format: 1, Digest: "d", Document: []byte(`{}`), WrittenBy: "v0.2.0"}); err != nil {
		t.Fatal(err)
	}
	v020.Close()
	_ = legacy(t, url) // a v0.2.0 replica sets no application_name either
	st, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if g, err := st.UpgradeGuard(ctx); err != nil || g.Held {
		t.Fatalf("guard on a v0.2.0 database: %+v %v", g, err)
	}
}

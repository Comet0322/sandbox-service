package store

import (
	"sync"
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestAdmissionMigration(t *testing.T) {
	ctx := t.Context()
	url := storetest.DB(t, "upgrade")
	legacy, err := open(ctx, url, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	old := &Pod{Name: "held", Namespace: "a", Runtime: "r", Phase: PodDeleting, CreatedAt: time.Now()}
	if err := legacy.InsertPod(ctx, old); err != nil {
		t.Fatal(err)
	}
	// Both new control replicas race to migrate, with the old pool still live.
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			next, err := Open(ctx, url)
			if err != nil {
				t.Error(err)
				return
			}
			defer next.Close()
			if ok, err := next.ReservePod(ctx, &Pod{Name: "replacement", Namespace: "a", Runtime: "r", CreatedAt: time.Now(), Phase: PodStarting}, 1, 2); err != nil || ok {
				t.Errorf("lost pre-upgrade reservation: %v %v", ok, err)
			}
		})
	}
	wg.Wait()
	var applied int
	if err := legacy.db.QueryRow(ctx, `SELECT count(*) FROM goose_db_version WHERE version_id=8 AND is_applied`).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("migration count %d: %v", applied, err)
	}
	if err := legacy.DeletePodRow(ctx, old.Name); err != nil {
		t.Fatal(err)
	}
	if err := legacy.InsertPod(ctx, old); err != nil {
		t.Fatal(err)
	}
}

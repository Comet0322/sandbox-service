package runtimes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func testStore(t *testing.T) *store.Store {
	t.Helper()
	admin := os.Getenv("SANDBOX_TEST_POSTGRES")
	if admin == "" {
		t.Skip("SANDBOX_TEST_POSTGRES not set (a Postgres URL this test may create databases with)")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	name := "rts_" + strings.ToLower(secret.RandomID(6))
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	i := strings.LastIndex(admin, "/")
	q := ""
	if j := strings.Index(admin[i:], "?"); j >= 0 {
		q = admin[i+j:]
	}
	st, err := store.Open(ctx, admin[:i+1]+name+q)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

// file is a config.yaml with runtime r1 at version v, in namespaces ns.
func file(t *testing.T, v int64, image string, warm int, ns string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	w := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w("db", "postgres://unused")
	w("master", strings.Repeat("m", 40))
	w("payload", strings.Repeat("p", 40))
	w("ak", "access")
	w("sk", "sealed-x")
	w("key-a", "client-a-key-"+secret.RandomID(8))
	w("pod.yaml", `apiVersion: v1
kind: Pod
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1001}
  containers:
    - name: work
      image: `+image+`
`)
	w("config.yaml", fmt.Sprintf(`instance: t
gateway_host: gw:8081
database: {url_file: db}
secrets: {master_key_file: master, payload_key_file: payload}
object_store: {endpoint: minio:9000, bucket: b, access_key_file: ak, secret_key_file: sk}
execd: {image: example/execd:1}
namespaces: [{name: %s}]
clients:
  a: {key_file: key-a, runtimes: [r1]}
runtimes_version: %d
runtimes:
  r1: {template: pod.yaml, execd: sidecar, namespaces: [%s], warm: %d, max: 10}
`, ns, v, ns, warm))
	c, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func publish(t *testing.T, st *store.Store, c *config.Config) error {
	t.Helper()
	return Publish(context.Background(), st, c.RuntimeSet(), c.Namespaces, "test", quiet)
}

func TestVersions(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	src := New(st, []*config.Namespace{{Name: "a"}}, quiet, nil)
	if err := src.Refresh(ctx); err != nil || src.Current() != nil {
		t.Fatalf("nothing stored: %v %v", err, src.Current())
	}
	v1 := file(t, 1, "example/work:1", 2, "a")
	if err := publish(t, st, v1); err != nil {
		t.Fatal(err)
	}
	if err := src.Refresh(ctx); err != nil || src.Current().Version != 1 || src.Get("r1").WarmCount() != 2 {
		t.Fatalf("v1: %v %+v", err, src.Status())
	}

	// The same version and content again (another replica, a restart): fine.
	if err := publish(t, st, file(t, 1, "example/work:1", 2, "a")); err != nil {
		t.Fatalf("same version, same content: %v", err)
	}
	// The same version with other content: the service must not start.
	err := publish(t, st, file(t, 1, "example/work:1", 3, "a"))
	if !errors.Is(err, ErrSameVersionOtherContent) || !strings.Contains(err.Error(), "raise runtimes_version") {
		t.Fatalf("same version, other content: %v", err)
	}

	// A newer version is stored, and every source moves to it.
	if err := publish(t, st, file(t, 2, "example/work:1", 4, "a")); err != nil {
		t.Fatal(err)
	}
	if err := src.Refresh(ctx); err != nil || src.Current().Version != 2 || src.Get("r1").WarmCount() != 4 {
		t.Fatalf("v2: %v %+v", err, src.Status())
	}
	// An older file (an old replica of a rollout) stores nothing, and the
	// source stays on the newest.
	if err := publish(t, st, file(t, 1, "example/work:1", 2, "a")); err != nil {
		t.Fatalf("an older file: %v", err)
	}
	_ = src.Refresh(ctx)
	if src.Current().Version != 2 {
		t.Fatalf("went back to %d", src.Current().Version)
	}

	// A rollback is v1's content at version 3.
	v3 := file(t, 3, "example/work:1", 2, "a")
	if err := publish(t, st, v3); err != nil {
		t.Fatal(err)
	}
	_ = src.Refresh(ctx)
	if src.Current().Version != 3 || src.Get("r1").WarmCount() != 2 || src.Get("r1").Hash != v1.Runtimes["r1"].Hash {
		t.Fatalf("rollback: %+v", src.Status())
	}
	if s := src.Status(); s.Behind != "" || s.Newest != 3 {
		t.Fatalf("status %+v", s)
	}
}

// TestNotForThisReplica: a stored set that does not check out here (a
// namespace this replica has no access to) is not run; the replica stays on
// what it runs and says why.
func TestNotForThisReplica(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := publish(t, st, file(t, 1, "example/work:1", 2, "a")); err != nil {
		t.Fatal(err)
	}
	src := New(st, []*config.Namespace{{Name: "a"}}, quiet, nil)
	_ = src.Refresh(ctx)
	if err := publish(t, st, file(t, 2, "example/work:1", 2, "b")); err != nil {
		t.Fatal(err)
	}
	if err := src.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if s := src.Status(); s.Version != 1 || s.Newest != 2 || !strings.Contains(s.Behind, "does not apply here") {
		t.Fatalf("status %+v", s)
	}
}

// TestNewerFormat: a newer build's set is not read; the newest readable one
// is, and the source says it is behind.
func TestNewerFormat(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	c := file(t, 1, "example/work:1", 2, "a")
	if err := publish(t, st, c); err != nil {
		t.Fatal(err)
	}
	doc, _ := c.RuntimeSet().Document()
	newer := config.RuntimeSetFormat + 1
	future := strings.Replace(strings.Replace(string(doc), `"format":1`, fmt.Sprintf(`"format":%d`, newer), 1), `"version":1`, `"version":2`, 1)
	if _, _, err := st.PublishRuntimeSet(ctx, &store.RuntimeSetRow{Version: 2, Format: newer, Digest: "d", Document: []byte(future), WrittenBy: "newer"}); err != nil {
		t.Fatal(err)
	}
	src := New(st, c.Namespaces, quiet, nil)
	if err := src.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if s := src.Status(); s.Version != 1 || s.Newest != 2 || !strings.Contains(s.Behind, fmt.Sprintf("format %d", newer)) {
		t.Fatalf("status %+v", s)
	}
}

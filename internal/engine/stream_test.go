package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/execd"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/objstore"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// memObjects is an object store in memory. Put reads its stream as the
// real one does: exactly size bytes, or an error.
type memObjects struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (o *memObjects) Key(instance, sandbox, snapshot string) string {
	return instance + "/" + sandbox + "/" + snapshot
}

func (o *memObjects) Put(_ context.Context, key string, r io.Reader, size int64) error {
	b, err := io.ReadAll(io.LimitReader(r, size))
	if err != nil {
		return err
	}
	if int64(len(b)) != size {
		return io.ErrUnexpectedEOF
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.objs[key] = b
	return nil
}

func (o *memObjects) Get(_ context.Context, key string) (io.ReadCloser, int64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, ok := o.objs[key]
	if !ok {
		return nil, 0, objstore.ErrMissing
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}

func (o *memObjects) Delete(_ context.Context, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.objs, key)
	return nil
}

func (o *memObjects) get(key string) ([]byte, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, ok := o.objs[key]
	return b, ok
}

// streamEngine is an engine whose pods' execd is a shellExecd with the
// snapshot volume at vol and /tmp at tmp, and whose object store is in
// memory.
func streamEngine(t *testing.T, vol, tmp string) (*Engine, *config.Runtime, *store.Sandbox, *memObjects) {
	t.Helper()
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	port := shellExecd(t, vol, tmp, os.Getpid())
	keys, err := secret.New([]byte(strings.Repeat("m", 40)), []byte(strings.Repeat("p", 40)))
	if err != nil {
		t.Fatal(err)
	}
	obj := &memObjects{objs: map[string][]byte{}}
	e := &Engine{kc: kube.New(fake.NewClientset(), "t", nil, nil), keys: keys, ex: execd.New(), obj: obj,
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rt := &config.Runtime{Execd: "sidecar", ExecdSpec: config.Execd{Port: port}, SnapshotMount: "/home/pod",
		Snapshot: &config.Snapshot{Include: []string{"."}}, MaxBytes: 10 << 20}
	sb := &store.Sandbox{ID: "sbx1", Generation: 2, Pod: "p1", Namespace: "sb"}
	return e, rt, sb, obj
}

func restorePod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p2", Namespace: "sb"}, Status: corev1.PodStatus{PodIP: "127.0.0.1"}}
}

// TestSnapshotAndRestoreStreamThroughTheService: the archive goes from the
// pod's execd to the object store through the service (checked against
// the pod's size and sha256), the staging goes, and a restore streams it
// back through the restore container's execd, unpacks it and writes ok.
func TestSnapshotAndRestoreStreamThroughTheService(t *testing.T) {
	vol, tmp := t.TempDir(), t.TempDir()
	write(t, filepath.Join(vol, "w/notes.txt"), "work", 0o600)
	write(t, filepath.Join(vol, ".cache/x"), strings.Repeat("y", 1<<20), 0o600)
	e, rt, sb, obj := streamEngine(t, vol, tmp)
	ctx := context.Background()

	res, err := e.takeSnapshot(ctx, sb, rt, "127.0.0.1", "k", true)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := obj.get("k")
	sum := sha256.Sum256(got)
	if !ok || int64(len(got)) != res.Size || hex.EncodeToString(sum[:]) != res.SHA256 {
		t.Fatalf("stored %d bytes (%v), result %+v", len(got), ok, res)
	}
	if left := files(t, tmp); len(left) != 0 {
		t.Fatalf("staging left in the pod: %v", left)
	}

	dst, rtmp := t.TempDir(), t.TempDir()
	e2, rt2, _, _ := streamEngine(t, dst, rtmp)
	e2.obj = obj
	if status := e2.restore(ctx, sb, rt2, restorePod(), "k", res.SHA256, ""); status != "ok" {
		t.Fatalf("restore: %q", status)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "w/notes.txt")); string(b) != "work" {
		t.Fatalf("restored %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(rtmp, "restore.status")); string(b) != "ok" {
		t.Fatalf("status %q", b)
	}
	if _, err := os.Stat(filepath.Join(rtmp, "restore.tar.zst")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the archive stays in the pod: %v", err)
	}
	// A later call writes the status again, and restores nothing again.
	_ = os.Remove(filepath.Join(dst, "w/notes.txt"))
	if status := e2.restore(ctx, sb, rt2, restorePod(), "k", res.SHA256, "ok"); status != "ok" {
		t.Fatalf("again: %q", status)
	}
	if _, err := os.Stat(filepath.Join(dst, "w/notes.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("restored twice")
	}
}

// TestRestoreFails: a missing object, or one whose sha256 is not the
// snapshot's, writes failed (the container then fails the pod) and
// unpacks nothing.
func TestRestoreFails(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct{ key, sum string }{
		"missing":      {"nope", ""},
		"wrong sha256": {"k", strings.Repeat("0", 64)},
	} {
		t.Run(name, func(t *testing.T) {
			vol, tmp := t.TempDir(), t.TempDir()
			write(t, filepath.Join(vol, "a"), "a", 0o600)
			e, rt, sb, _ := streamEngine(t, vol, tmp)
			if _, err := e.takeSnapshot(ctx, sb, rt, "127.0.0.1", "k", false); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(filepath.Join(vol, "a"))
			if status := e.restore(ctx, sb, rt, restorePod(), c.key, c.sum, ""); status != "failed" {
				t.Fatalf("status %q", status)
			}
			if b, _ := os.ReadFile(filepath.Join(tmp, "restore.status")); string(b) != "failed" {
				t.Fatalf("status file %q", b)
			}
			if _, err := os.Stat(filepath.Join(vol, "a")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unpacked despite the failure")
			}
		})
	}
}

// TestStoreArchiveRefusesAMismatch: an archive whose stream is not what
// the pod reported is not kept.
func TestStoreArchiveRefusesAMismatch(t *testing.T) {
	vol, tmp := t.TempDir(), t.TempDir()
	e, rt, sb, obj := streamEngine(t, vol, tmp)
	write(t, filepath.Join(tmp, "a/snapshot.tar.zst"), "archive", 0o600)
	base, ticket := e.serviceBase(rt, sb.Namespace, sb.Pod, "127.0.0.1"), e.keys.Execd(sb.ID, sb.Generation)
	file := filepath.Join(tmp, "a/snapshot.tar.zst")
	if err := e.storeArchive(context.Background(), base, ticket, file, "k", 7, strings.Repeat("0", 64)); err == nil {
		t.Fatal("a wrong sha256 was stored")
	}
	if _, ok := obj.get("k"); ok {
		t.Fatal("the mismatched object is kept")
	}
	if err := e.storeArchive(context.Background(), base, ticket, file, "k", 8, ""); err == nil || !strings.Contains(err.Error(), "7 bytes") {
		t.Fatalf("a wrong size: %v", err)
	}
	sum := sha256.Sum256([]byte("archive"))
	if err := e.storeArchive(context.Background(), base, ticket, file, "k", 7, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	if b, _ := obj.get("k"); string(b) != "archive" {
		t.Fatalf("stored %q", b)
	}
}

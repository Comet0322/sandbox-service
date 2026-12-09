package engine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
)

// objectServer is a stand-in object store: PUT stores, GET returns.
func objectServer(t *testing.T) (*httptest.Server, func() []byte) {
	var mu sync.Mutex
	var obj []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			if r.ContentLength <= 0 {
				http.Error(w, "Content-Length required", http.StatusLengthRequired)
				return
			}
			obj, _ = io.ReadAll(r.Body)
		case http.MethodGet:
			_, _ = w.Write(obj)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []byte { mu.Lock(); defer mu.Unlock(); return obj }
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, script string, env ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), env...)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

func files(t *testing.T, root string) []string {
	var out []string
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		out = append(out, rel)
		return nil
	})
	sort.Strings(out)
	return out
}

// TestSnapshotRoundTrip runs the snapshot script and the restore script in a
// real shell: includes, top-level and nested excludes, modes, symlinks.
func TestSnapshotRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	src, dst, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "workspaces/w1/workdir/notes.txt"), "work", 0o600)
	write(t, filepath.Join(src, "workspaces/w1/workdir/node_modules/x/index.js"), "dep", 0o644)
	write(t, filepath.Join(src, ".claude/projects/p/s.jsonl"), "{}", 0o600)
	write(t, filepath.Join(src, ".claude/skills/a/SKILL.md"), "skill", 0o644)
	write(t, filepath.Join(src, ".multica/config.json"), "token", 0o600)
	write(t, filepath.Join(src, "tmp/scratch"), "x", 0o600)
	write(t, filepath.Join(src, "node_modules/top.js"), "x", 0o600)
	// Names a workload controls must stay names.
	write(t, filepath.Join(src, "workspaces/--exclude=notes.txt"), "x", 0o600)
	write(t, filepath.Join(src, "workspaces/odd\nname"), "x", 0o600)
	if err := os.Symlink("notes.txt", filepath.Join(src, "workspaces/w1/workdir/link")); err != nil {
		t.Fatal(err)
	}
	rt := &config.Runtime{Snapshot: &config.Snapshot{
		Include: []string{"workspaces", ".claude", ".cache", ".multica", "node_modules"},
		Exclude: []string{".multica", ".claude/skills", "**/node_modules"},
	}, MaxBytes: 10 << 20}
	srv, got := objectServer(t)
	out, errOut, err := run(t, snapshotScript(rt), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp, "SNAPSHOT_URL="+srv.URL+"/o")
	if err != nil {
		t.Fatalf("snapshot: %v\n%s\n%s", err, out, errOut)
	}
	if !strings.Contains(out, "SNAPSHOT size=") || len(got()) == 0 {
		t.Fatalf("no result: %q", out)
	}
	if left := files(t, tmp); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
	out, errOut, err = run(t, kube.RestoreScript, "SNAPSHOT_DIR="+dst, "SNAPSHOT_TMP="+tmp, "SNAPSHOT_URL="+srv.URL+"/o")
	if err != nil {
		t.Fatalf("restore: %v\n%s\n%s", err, out, errOut)
	}
	want := []string{".claude", ".claude/projects", ".claude/projects/p", ".claude/projects/p/s.jsonl",
		"workspaces", "workspaces/--exclude=notes.txt", "workspaces/odd\nname", "workspaces/w1", "workspaces/w1/workdir",
		"workspaces/w1/workdir/link", "workspaces/w1/workdir/notes.txt"}
	if g := files(t, dst); strings.Join(g, ",") != strings.Join(want, ",") {
		t.Fatalf("restored %v, want %v", g, want)
	}
	if fi, _ := os.Stat(filepath.Join(dst, "workspaces/w1/workdir/notes.txt")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	if l, _ := os.Readlink(filepath.Join(dst, "workspaces/w1/workdir/link")); l != "notes.txt" {
		t.Fatalf("symlink %q", l)
	}
}

func TestSnapshotDotAndTooLarge(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	src, tmp := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "a"), strings.Repeat("x", 4096), 0o600)
	write(t, filepath.Join(src, ".hidden/b"), "b", 0o600)
	srv, got := objectServer(t)
	rt := &config.Runtime{Snapshot: &config.Snapshot{Include: []string{"."}}, MaxBytes: 10 << 20}
	if out, e, err := run(t, snapshotScript(rt), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp, "SNAPSHOT_URL="+srv.URL+"/o"); err != nil {
		t.Fatalf("%v %s %s", err, out, e)
	}
	cmd := exec.Command("/bin/sh", "-c", "zstd -dc | tar -tf -")
	cmd.Stdin = strings.NewReader(string(got()))
	names, _ := cmd.Output()
	if strings.Contains(string(names), "./\n") || !strings.Contains(string(names), ".hidden/b") || !strings.Contains(string(names), "a\n") {
		t.Fatalf("archive lists %q", names)
	}
	rt.MaxBytes = 10
	_, errOut, err := run(t, snapshotScript(rt), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp, "SNAPSHOT_URL="+srv.URL+"/o")
	if err == nil || !strings.Contains(errOut, "SNAPSHOT_TOO_LARGE") {
		t.Fatalf("an oversized snapshot passed: %v %s", err, errOut)
	}
}

func TestSnapshotTopLevelOddNames(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	src, dst, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "-C"), "x", 0o600)
	write(t, filepath.Join(src, "--directory=.."), "x", 0o600)
	write(t, filepath.Join(src, "keep"), "x", 0o600)
	write(t, filepath.Join(src, "tmp/x"), "x", 0o600)
	srv, _ := objectServer(t)
	rt := &config.Runtime{Snapshot: &config.Snapshot{Include: []string{"."}, Exclude: []string{"tmp"}}, MaxBytes: 10 << 20}
	if out, e, err := run(t, snapshotScript(rt), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp, "SNAPSHOT_URL="+srv.URL+"/o"); err != nil {
		t.Fatalf("%v %s %s", err, out, e)
	}
	if out, e, err := run(t, kube.RestoreScript, "SNAPSHOT_DIR="+dst, "SNAPSHOT_TMP="+tmp, "SNAPSHOT_URL="+srv.URL+"/o"); err != nil {
		t.Fatalf("%v %s %s", err, out, e)
	}
	if g := strings.Join(files(t, dst), ","); g != "--directory=..,-C,keep" {
		t.Fatalf("restored %s", g)
	}
}

func TestExecdSnapshotRetriesChangingFiles(t *testing.T) {
	tar, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("tar not installed")
	}
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	src, tmp, bin := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "notes"), "stable on retry", 0o600)
	write(t, filepath.Join(bin, "tar"), `#!/bin/sh
if [ "$ALWAYS_UNSTABLE" = 1 ] || [ ! -f "$RETRY_MARKER" ]; then
  touch "$RETRY_MARKER"
  exit 1
fi
exec "$REAL_TAR" "$@"
`, 0o700)
	rt := &config.Runtime{
		Snapshot: &config.Snapshot{Include: []string{"."}, Transport: "execd"},
		MaxBytes: 1 << 20,
	}
	env := []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"), "REAL_TAR=" + tar,
		"SNAPSHOT_DIR=" + src, "SNAPSHOT_TMP=" + tmp,
		"SNAPSHOT_FILE=" + filepath.Join(tmp, "archive.tar.zst"),
		"RETRY_MARKER=" + filepath.Join(tmp, "retried"),
	}
	out, stderr, err := run(t, snapshotScript(rt), append(env, "ALWAYS_UNSTABLE=0")...)
	if err != nil || !strings.Contains(out, "SNAPSHOT size=") {
		t.Fatalf("stable retry: %v: %s %s", err, out, stderr)
	}
	out, stderr, err = run(t, snapshotScript(rt), append(env, "ALWAYS_UNSTABLE=1")...)
	if err == nil || !strings.Contains(stderr, "SNAPSHOT_UNSTABLE") || strings.Contains(out, "SNAPSHOT size=") {
		t.Fatalf("persistent change: %v: %s %s", err, out, stderr)
	}
}

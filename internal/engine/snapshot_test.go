package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// staged is the archive a snapshot script's output names, as the service
// downloads it.
func staged(t *testing.T, out string) string {
	t.Helper()
	_, f, ok := strings.Cut(out, " file=")
	if !ok {
		t.Fatalf("no file in %q", out)
	}
	return strings.TrimSpace(f)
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
	out, errOut, err := run(t, snapshotScript(rt, false), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp)
	if err != nil {
		t.Fatalf("snapshot: %v\n%s\n%s", err, out, errOut)
	}
	if !strings.Contains(out, "SNAPSHOT size=") {
		t.Fatalf("no result: %q", out)
	}
	// One staging directory, with the archive, until the service deletes it.
	if left := files(t, tmp); len(left) != 3 || filepath.Dir(staged(t, out)) != filepath.Join(tmp, left[0]) {
		t.Fatalf("staging %v", left)
	}
	out, errOut, err = run(t, kube.RestoreScript, "SNAPSHOT_DIR="+dst, "SNAPSHOT_FILE="+staged(t, out))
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
	rt := &config.Runtime{Snapshot: &config.Snapshot{Include: []string{"."}}, MaxBytes: 10 << 20}
	out, e, err := run(t, snapshotScript(rt, false), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp)
	if err != nil {
		t.Fatalf("%v %s %s", err, out, e)
	}
	cmd := exec.Command("/bin/sh", "-c", "zstd -dc | tar -tf -")
	cmd.Stdin = strings.NewReader(string(must(os.ReadFile(staged(t, out)))))
	names, _ := cmd.Output()
	if strings.Contains(string(names), "./\n") || !strings.Contains(string(names), ".hidden/b") || !strings.Contains(string(names), "a\n") {
		t.Fatalf("archive lists %q", names)
	}
	rt.MaxBytes = 10
	_ = os.RemoveAll(filepath.Dir(staged(t, out)))
	_, errOut, err := run(t, snapshotScript(rt, false), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp)
	if err == nil || !strings.Contains(errOut, "SNAPSHOT_TOO_LARGE") {
		t.Fatalf("an oversized snapshot passed: %v %s", err, errOut)
	}
	// A failed snapshot deletes its own staging.
	if left := files(t, tmp); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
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
	rt := &config.Runtime{Snapshot: &config.Snapshot{Include: []string{"."}, Exclude: []string{"tmp"}}, MaxBytes: 10 << 20}
	out, e, err := run(t, snapshotScript(rt, false), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp)
	if err != nil {
		t.Fatalf("%v %s %s", err, out, e)
	}
	if out, e, err := run(t, kube.RestoreScript, "SNAPSHOT_DIR="+dst, "SNAPSHOT_FILE="+staged(t, out)); err != nil {
		t.Fatalf("%v %s %s", err, out, e)
	}
	if g := strings.Join(files(t, dst), ","); g != "--directory=..,-C,keep" {
		t.Fatalf("restored %s", g)
	}
}

// TestPauseStopsWritersBeforeTar runs stopScript on writers under a parent
// shell (STOP_ROOT; in a pod it is execd, PID 1), then a pause's strict
// archive: the writers are stopped, the file holds still, and the restored
// copy is the file as it was, in whole lines.
func TestPauseStopsWritersBeforeTar(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	src, dst, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "w"), 0o700); err != nil {
		t.Fatal(err)
	}
	const line = "0123456789abcdef\n"
	w := `while :; do printf '0123456789abcdef\n' >> "$F"; done`
	// An execd beside them (the service's, under shareProcessNamespace)
	// must keep running.
	execd := filepath.Join(t.TempDir(), "execd")
	write(t, execd, string(must(os.ReadFile(must(os.Executable())))), 0o700)
	parent := exec.Command("/bin/sh", "-c", `"$X" -test.run=TestHelperExecd & `+w+" & "+w+" & wait")
	parent.Env = append(os.Environ(), "F="+filepath.Join(src, "w/log"), "X="+execd, "HELPER_EXECD=1")
	parent.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-parent.Process.Pid, syscall.SIGKILL); _ = parent.Wait() })
	for i := 0; ; i++ {
		if fi, err := os.Stat(filepath.Join(src, "w/log")); err == nil && fi.Size() > 4096 {
			break
		}
		if i > 200 {
			t.Fatal("the writers wrote nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}

	out, errOut, err := run(t, stopScript, "STOP_ROOT="+strconv.Itoa(parent.Process.Pid))
	if err != nil || !strings.Contains(out, "STOPPED") {
		t.Fatalf("stop: %v\n%s\n%s", err, out, errOut)
	}
	// The parent and both writers are stopped (T), none is left running;
	// the execd is not.
	stopped, execds := 0, 0
	for _, d := range must(filepath.Glob("/proc/[0-9]*")) {
		b, err := os.ReadFile(d + "/stat")
		if err != nil {
			continue
		}
		f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+2:]))
		if pgid, _ := strconv.Atoi(f[2]); pgid != parent.Process.Pid {
			continue
		}
		if exe, _ := os.Readlink(d + "/exe"); exe == execd {
			if f[0] == "T" {
				t.Fatalf("the execd %s was stopped", d)
			}
			execds++
			continue
		}
		if f[0] != "T" {
			t.Fatalf("%s is %s after the stop, want T", d, f[0])
		}
		stopped++
	}
	if execds != 1 {
		t.Fatalf("%d execds seen, want 1", execds)
	}
	if stopped < 3 {
		t.Fatalf("%d processes stopped, want the parent and two writers", stopped)
	}
	before, _ := os.ReadFile(filepath.Join(src, "w/log"))
	time.Sleep(100 * time.Millisecond)
	if after, _ := os.ReadFile(filepath.Join(src, "w/log")); len(after) != len(before) {
		t.Fatalf("the file still grows after the stop: %d → %d", len(before), len(after))
	}

	rt := &config.Runtime{Snapshot: &config.Snapshot{Include: []string{"w"}}, MaxBytes: 1 << 30}
	out, errOut, err = run(t, snapshotScript(rt, true), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp)
	if err != nil {
		t.Fatalf("snapshot: %v\n%s\n%s", err, out, errOut)
	}
	if out, errOut, err := run(t, kube.RestoreScript, "SNAPSHOT_DIR="+dst, "SNAPSHOT_FILE="+staged(t, out)); err != nil {
		t.Fatalf("restore: %v\n%s\n%s", err, out, errOut)
	}
	got, _ := os.ReadFile(filepath.Join(dst, "w/log"))
	if string(got) != string(before) {
		t.Fatalf("restored %d bytes, the stopped file has %d", len(got), len(before))
	}
	if len(got)%len(line) != 0 || strings.Count(string(got), line) != len(got)/len(line) {
		t.Fatalf("the restored file has a torn line")
	}
}

// TestHelperExecd is the stand-in execd TestPauseStopsWritersBeforeTar runs.
func TestHelperExecd(t *testing.T) {
	if os.Getenv("HELPER_EXECD") == "" {
		t.Skip("a helper process")
	}
	time.Sleep(10 * time.Minute)
}

// TestPauseArchiveRefusesChangingFiles: only a pause's archive treats tar's
// "file changed as we read it" (exit 1) as a failure.
func TestPauseArchiveRefusesChangingFiles(t *testing.T) {
	rt := &config.Runtime{Snapshot: &config.Snapshot{Include: []string{"w"}}, MaxBytes: 1}
	if s := snapshotScript(rt, false); !strings.Contains(s, "--warning=no-file-changed") || !strings.Contains(s, `if [ "$rc" -gt 1 ]`) {
		t.Fatalf("a client snapshot must tolerate changing files:\n%s", s)
	}
	if s := snapshotScript(rt, true); strings.Contains(s, "no-file-changed") || !strings.Contains(s, `if [ "$rc" -gt 0 ]`) {
		t.Fatalf("a pause's archive must refuse changing files:\n%s", s)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestPriorPause: a pause snapshot inserted since the pause began (just
// before the stop) means an earlier attempt may have stopped the
// workload; a ready one is used; those of earlier pauses do not count.
func TestPriorPause(t *testing.T) {
	since := time.Now()
	size := int64(1)
	old := &store.Snapshot{ID: "old", State: store.SnapReady, Size: &size, CreatedAt: since.Add(-time.Hour)}
	creating := &store.Snapshot{ID: "c", State: store.SnapCreating, CreatedAt: since.Add(time.Second)}
	failed := &store.Snapshot{ID: "f", State: store.SnapFailed, CreatedAt: since.Add(time.Second)}
	ready := &store.Snapshot{ID: "r", State: store.SnapReady, Size: &size, CreatedAt: since.Add(2 * time.Second)}
	for _, tc := range []struct {
		name      string
		snaps     []*store.Snapshot
		wantReady string
		stopped   bool
	}{
		{"none", nil, "", false},
		{"an earlier pause's", []*store.Snapshot{old}, "", false},
		{"a crashed attempt's", []*store.Snapshot{old, creating}, "", true},
		{"a failed attempt's", []*store.Snapshot{failed}, "", true},
		{"a ready one", []*store.Snapshot{creating, ready}, "r", true},
	} {
		r, stopped := priorPause(tc.snaps, since)
		got := ""
		if r != nil {
			got = r.ID
		}
		if got != tc.wantReady || stopped != tc.stopped {
			t.Errorf("%s: ready %q stopped %v, want %q %v", tc.name, got, stopped, tc.wantReady, tc.stopped)
		}
	}
}

// TestExecdOfFollowsThePod: a pod rendered in sidecar mode is reached on
// its own ports after its runtime turned to workload mode; a pod the watch
// does not have is reached by the runtime's mode.
func TestExecdOfFollowsThePod(t *testing.T) {
	rt := &config.Runtime{Execd: "workload", ExecdSpec: config.Execd{Port: 44772}}
	sidecar := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "work"},
		{Name: config.ExecdContainer, Ports: []corev1.ContainerPort{{Name: "execd-service", ContainerPort: 44772}}},
	}}}
	if base, w := execdOf(rt, sidecar, "10.0.0.1"); base != "http://10.0.0.1:44772" || w {
		t.Errorf("sidecar pod: %s, in workload %v", base, w)
	}
	if base, w := execdOf(rt, nil, "10.0.0.1"); base != "http://10.0.0.1:44773" || !w {
		t.Errorf("unknown pod: %s, in workload %v", base, w)
	}
}

// TestFailedPauseContinuesTheWorkload: a pause's snapshot that fails (here
// above max_size) after the stop continues what the stop stopped, as
// OpenSandbox's KeepFS: the writer runs again.
func TestFailedPauseContinuesTheWorkload(t *testing.T) {
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	src, tmp := t.TempDir(), t.TempDir()
	log := filepath.Join(src, "w/log")
	write(t, log, "", 0o600)
	parent := exec.Command("/bin/sh", "-c", `while :; do printf 'x\n' >> "$F"; sleep 0.01; done`)
	parent.Env = append(os.Environ(), "F="+log)
	parent.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-parent.Process.Pid, syscall.SIGKILL); _ = parent.Wait() })
	size := func() int64 { fi, _ := os.Stat(log); return fi.Size() }
	grows := func() bool {
		a := size()
		for i := 0; i < 100; i++ {
			time.Sleep(20 * time.Millisecond)
			if size() != a {
				return true
			}
		}
		return false
	}
	if !grows() {
		t.Fatal("the writer wrote nothing")
	}

	out, errOut, err := run(t, stopScript, "STOP_ROOT="+strconv.Itoa(parent.Process.Pid))
	_, pids, ok := strings.Cut(out, "STOPPED")
	if err != nil || !ok || strings.TrimSpace(pids) == "" {
		t.Fatalf("stop: %v\n%s\n%s", err, out, errOut)
	}
	if grows() {
		t.Fatal("the writer still writes after the stop")
	}
	rt := &config.Runtime{Snapshot: &config.Snapshot{Include: []string{"w"}}, MaxBytes: 1}
	if _, errOut, err := run(t, snapshotScript(rt, true), "SNAPSHOT_DIR="+src, "SNAPSHOT_TMP="+tmp); err == nil || !strings.Contains(errOut, "SNAPSHOT_TOO_LARGE") {
		t.Fatalf("the snapshot should fail above max_size: %v %s", err, errOut)
	}
	if out, errOut, err := run(t, continueScript, "STOP_PIDS="+strings.TrimSpace(pids)); err != nil || !strings.Contains(out, "CONTINUED") {
		t.Fatalf("continue: %v\n%s\n%s", err, out, errOut)
	}
	if !grows() {
		t.Fatal("the writer did not run again after the continue")
	}
}

func TestSnapshotTooLargeMarker(t *testing.T) {
	for _, stderr := range []string{
		"SNAPSHOT_TOO_LARGE size=65687\n",
		"warning\nSNAPSHOT_TOO_LARGE size=65687\nCommandExecError: 3",
	} {
		if !snapshotTooLarge.MatchString(stderr) {
			t.Errorf("missed marker in %q", stderr)
		}
	}
	for _, stderr := range []string{
		"CommandExecError: 3",
		"tar: SNAPSHOT_TOO_LARGE size=65687",
		"SNAPSHOT_TOO_LARGE size=unknown",
		"SNAPSHOT_TOO_LARGE size=65687: file changed",
	} {
		if snapshotTooLarge.MatchString(stderr) {
			t.Errorf("mistook command failure for marker in %q", stderr)
		}
	}
}

package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Comet0322/sandbox-service/internal/api"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/metrics"
	"github.com/Comet0322/sandbox-service/internal/objstore"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// shellExecd is an execd that runs each command in a local shell, with
// the snapshot volume at dir, the pod's /tmp at tmp, and the stop scoped to
// the processes under root (never this machine's PID 1). It serves files
// as execd's /files/download and /files/upload, and takes any bind.
func shellExecd(t *testing.T, dir, tmp string, root int) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// The restore container's files (kube.RestoreArchive, RestoreStatus)
	// are in tmp; test directories are under /tmp too, and stay.
	local := func(p string) string {
		if rest, ok := strings.CutPrefix(p, "/tmp/restore."); ok {
			return filepath.Join(tmp, "restore."+rest)
		}
		return p
	}
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ping", "/internal/init":
			return
		case "/files/download":
			http.ServeFile(w, r, local(r.URL.Query().Get("path")))
			return
		case "/files/upload":
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var meta struct{ Path string }
			for {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				switch part.FormName() {
				case "metadata":
					_ = json.NewDecoder(part).Decode(&meta)
				case "file":
					f, err := os.Create(local(meta.Path))
					if err == nil {
						_, err = io.Copy(f, part)
						_ = f.Close()
					}
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
				}
			}
			return
		case "/command":
		default:
			http.NotFound(w, r)
			return
		}
		var req struct {
			Command string            `json:"command"`
			Envs    map[string]string `json:"envs"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		cmd := exec.Command("/bin/sh", "-c", req.Command)
		cmd.Env = os.Environ()
		for k, v := range req.Envs {
			cmd.Env = append(cmd.Env, k+"="+local(v))
		}
		cmd.Env = append(cmd.Env, "SNAPSHOT_DIR="+dir, "SNAPSHOT_TMP="+tmp, "STOP_ROOT="+strconv.Itoa(root))
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		code := 0
		if err := cmd.Run(); err != nil {
			code = -1
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
		}
		end := map[string]any{"type": "execution_complete", "exit_code": code}
		if code != 0 {
			// The pinned execd reports a failed command as an error event
			// after stderr, with its exit status in evalue, not exit_code.
			end = map[string]any{"type": "error", "error": map[string]string{
				"ename": "CommandExecError", "evalue": strconv.Itoa(code),
			}}
		}
		for _, ev := range []map[string]any{{"type": "stdout", "text": out.String()}, {"type": "stderr", "text": errb.String()}, end} {
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// TestPauseSnapshotFailureKeepsRunning: a pause whose snapshot fails (above
// max_size) after its own stop continues the workload and leaves the
// sandbox Running with PAUSE_FAILED and its pod, as OpenSandbox's KeepFS.
func TestPauseSnapshotFailureKeepsRunning(t *testing.T) {
	admin := os.Getenv("SANDBOX_TEST_POSTGRES")
	if admin == "" {
		t.Skip("SANDBOX_TEST_POSTGRES not set")
	}
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("zstd not installed")
	}
	ctx := context.Background()
	vol, tmp := t.TempDir(), t.TempDir()
	noise := make([]byte, 64<<10)
	_, _ = rand.Read(noise)
	write(t, filepath.Join(vol, "noise"), string(noise), 0o600)
	logf := filepath.Join(vol, "log")
	writer := exec.Command("/bin/sh", "-c", `while :; do printf 'x\n' >> "$F"; sleep 0.01; done`)
	writer.Env = append(os.Environ(), "F="+logf)
	writer.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-writer.Process.Pid, syscall.SIGKILL); _ = writer.Wait() })
	port := shellExecd(t, vol, tmp, writer.Process.Pid)

	dir := t.TempDir()
	w := func(name, content string) { write(t, filepath.Join(dir, name), content, 0o600) }
	w("db", freshDB(t, admin))
	w("master", strings.Repeat("m", 40))
	w("payload", strings.Repeat("p", 40))
	w("ak", "access")
	w("sk", "secret")
	w("key-a", "client-a-key-0123456789")
	w("pod.yaml", `apiVersion: v1
kind: Pod
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1001, runAsGroup: 2000, fsGroup: 2000}
  containers:
    - name: work
      image: example/work:1
      command: ["tail", "-f", "/dev/null"]
      volumeMounts: [{name: home, mountPath: /home/pod}]
  volumes:
    - {name: home, emptyDir: {}}
`)
	w("config.yaml", fmt.Sprintf(`instance: pausefail
gateway_host: gw.example:8081
database: {url_file: db}
secrets: {master_key_file: master, payload_key_file: payload}
object_store: {endpoint: minio:9000, bucket: snaps, access_key_file: ak, secret_key_file: sk}
execd: {image: example/execd:1, port: %d}
namespaces: [{name: sb}]
clients:
  a: {key_file: key-a, runtimes: [r1]}
runtimes_version: 1
runtimes:
  r1:
    template: pod.yaml
    execd: sidecar
    namespaces: [sb]
    snapshot: {volume: home, include: [.], max_size: 1Ki}
`, port))
	cfg, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := runtimes.Publish(ctx, st, cfg.RuntimeSet(), cfg.Namespaces, "t", log); err != nil {
		t.Fatal(err)
	}
	rts := runtimes.New(st, cfg.Namespaces, log, nil)
	if err := rts.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	keys, err := secret.New(cfg.Secrets.Master, cfg.Secrets.Payload)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := objstore.New(objstore.Config{Endpoint: "127.0.0.1:9", Region: "us-east-1", Bucket: "snaps",
		AccessKey: "a", SealedKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	e := New(cfg, rts, st, kube.New(fake.NewClientset(), cfg.Instance, nil, nil), keys, obj, metrics.New(), log)
	e.obj = &memObjects{objs: map[string][]byte{}}
	rt := e.runtime("r1")
	samples := checkSnapshotSamples(t, e.m)
	samples("")

	now := time.Now()
	sb := &store.Sandbox{ID: "sbxpausefail", Client: "a", Runtime: "r1", State: store.Pending, Generation: 1,
		Metadata: map[string]string{}, CreatedAt: now, TransitionAt: now, LastActivityAt: now}
	if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertPod(ctx, &store.Pod{Name: "p1", Namespace: "sb", Runtime: "r1", Hash: rt.Hash, SandboxID: sb.ID,
		Generation: 1, Phase: store.PodStarting, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	_ = st.PodReady(ctx, "p1", "127.0.0.1")
	_ = st.BindPod(ctx, "p1")
	if ok, err := st.Transition(ctx, sb.ID, "", []string{store.Pending}, store.Pausing, "", "", false); err != nil || !ok {
		t.Fatalf("transition: %v %v", ok, err)
	}
	claimed, err := st.ClaimOps(ctx, "t", time.Minute, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	sb = claimed[0]
	sb.Pod, sb.Namespace, sb.PodIP = "p1", "sb", "127.0.0.1"
	if err := st.SaveOp(ctx, sb, sb.Lease, false); err != nil {
		t.Fatal(err)
	}

	if err := e.pause(ctx, sb, rt); err != nil {
		t.Fatalf("pause: %v", err)
	}
	got, err := st.GetSandbox(ctx, sb.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.Running || got.Reason != ReasonPauseFailed || got.Pod != "p1" {
		t.Fatalf("sandbox %s %s (%s), pod %q; want Running PAUSE_FAILED on p1", got.State, got.Reason, got.Message, got.Pod)
	}
	if p, err := st.GetPod(ctx, "p1"); err != nil || p.Phase == store.PodDeleting {
		t.Fatalf("the pod is gone: %v %v", p, err)
	}
	size := func() int64 { fi, _ := os.Stat(logf); return fi.Size() }
	a := size()
	for i := 0; size() == a; i++ {
		if i > 100 {
			t.Fatal("the writer does not run again")
		}
		time.Sleep(20 * time.Millisecond)
	}

	snaps, err := st.PauseSnapshotsOf(ctx, sb.ID)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("pause snapshots %v: %v", snaps, err)
	}
	pause := snaps[0]
	checkFailure := func(id string) {
		t.Helper()
		sn, err := st.GetSnapshot(ctx, id, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("snapshots %s %s %s %s %s", sn.ID, sn.Kind, sn.State, sn.Reason, sn.TransitionAt)
		if sn.State != store.SnapFailed || sn.Reason != "SNAPSHOT_TOO_LARGE" {
			t.Fatalf("unexpected snapshot %s %s", sn.State, sn.Reason)
		}
	}
	checkFailure(pause.ID)
	if !strings.HasPrefix(got.Message, "the snapshot exceeds 1024 bytes (SNAPSHOT_TOO_LARGE size=") ||
		!strings.HasSuffix(got.Message, "\nCommandExecError: 3)") {
		t.Fatalf("unexpected pause diagnostic: %q", got.Message)
	}
	const pauseSample = `sandbox_snapshot_failures_total{kind="pause",reason="SNAPSHOT_TOO_LARGE"} 1`
	samples(pauseSample)

	// A second worker finishing the same attempt must not count it again.
	e.failSnapshot(ctx, pause, errors.New("late result"))
	samples(pauseSample)
	clientSnapshot := func(id, want string) {
		t.Helper()
		sn, err := st.InsertSnapshot(ctx, &store.Snapshot{ID: id, SandboxID: sb.ID, Client: sb.Client, Runtime: sb.Runtime,
			Kind: store.KindClient, State: store.SnapCreating, CreatedAt: time.Now(), ObjectKey: id})
		if err != nil {
			t.Fatal(err)
		}
		e.snapshotOp(ctx, sn)
		stored, err := st.GetSnapshot(ctx, id, sb.Client)
		if err != nil || stored.State != want {
			t.Fatalf("%s: %v %v", id, stored, err)
		}
	}
	clientSnapshot("large", store.SnapFailed)
	const both = `sandbox_snapshot_failures_total{kind="client",reason="SNAPSHOT_TOO_LARGE"} 1` + "\n" + pauseSample
	samples(both)
	if err := os.Remove(filepath.Join(vol, "noise")); err != nil {
		t.Fatal(err)
	}
	clientSnapshot("small", store.SnapReady)
	t.Log("small client snapshot Ready")
	samples(both)

	req := httptest.NewRequest(http.MethodDelete, "/v1/sandboxes/"+sb.ID, nil)
	req.Header.Set("OPEN-SANDBOX-API-KEY", "client-a-key-0123456789")
	rec := httptest.NewRecorder()
	api.New(cfg, rts, st, keys, obj, e, nil, log).Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("terminate: %d %s", rec.Code, rec.Body)
	}
	claimed, err = st.ClaimOps(ctx, "t", time.Minute, 1)
	if err != nil || len(claimed) != 1 || claimed[0].State != store.Stopping {
		t.Fatalf("terminate claim: %v %v", claimed, err)
	}
	if err := e.stop(ctx, claimed[0]); err != nil {
		t.Fatal(err)
	}
	t.Logf("DELETE %s returned %d, sandbox %s", req.URL, rec.Code, claimed[0].State)
	checkFailure(pause.ID)
	if err := st.PurgeEnded(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSandbox(ctx, sb.ID, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purge: %v", err)
	}

	db, err := pgx.Connect(ctx, cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	sweep := func(age string) {
		t.Helper()
		// Client archive retention has already elapsed. Failure retention
		// uses the time of failure, even after the sandbox row is gone.
		tag, err := db.Exec(ctx, `UPDATE snapshots SET transition_at = now() - $1::interval, expires_at = now() - interval '1 hour' WHERE state = 'Failed'`, age)
		if err != nil || tag.RowsAffected() != 2 {
			t.Fatalf("age failures: %v %v", tag, err)
		}
		if err := e.sweep(ctx); err != nil {
			t.Fatal(err)
		}
		t.Logf("swept at %s", age)
	}
	sweep("167 hours 59 minutes")
	checkFailure(pause.ID)
	checkFailure("large")
	sweep("168 hours")
	ops, err := st.ClaimSnapshotOps(ctx, "t", time.Minute, 10)
	if err != nil || len(ops) != 1 || ops[0].ID != "large" || ops[0].State != store.SnapDeleting {
		t.Fatalf("expiry: %v %v", ops, err)
	}
	e.snapshotOp(ctx, ops[0])
	for _, id := range []string{pause.ID, "large"} {
		if _, err := st.GetSnapshot(ctx, id, ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s after expiry: %v", id, err)
		}
	}
	if sn, err := st.GetSnapshot(ctx, "small", sb.Client); err != nil || sn.State != store.SnapReady {
		t.Fatalf("successful snapshot after sweep: %v %v", sn, err)
	}
	samples(both)
}

func checkSnapshotSamples(t *testing.T, m *metrics.Metrics) func(string) {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return func(want string) {
		t.Helper()
		resp, err := http.Get(server.URL + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("metrics: %d %v", resp.StatusCode, err)
		}
		var lines []string
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "sandbox_snapshot_failures_total{") {
				lines = append(lines, line)
			}
		}
		t.Logf("%s/metrics %v", server.URL, lines)
		if strings.Join(lines, "\n") != want {
			t.Fatalf("failure samples %v, want %s", lines, want)
		}
	}
}

package engine

// Control replicas, each with its own configuration, informer and engine,
// against one Postgres and one (fake) Kubernetes API: what a rollout runs.
// The warm pools must stay within max, in pods created and in pods that
// exist at once. Needs a Postgres it may create databases in:
//
//	SANDBOX_TEST_POSTGRES='postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable' \
//	  go test -run TestWarmStorm -v ./internal/engine
//
// CI runs it against a service container. WARMSTORM_SECONDS (default 20)
// is how long each case runs.
import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/metrics"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// fakeCluster is one API server with a kubelet's timing: a created pod is
// Ready (at 127.0.0.1, where a fake execd answers) after ready; a deleted
// one stays Terminating for grace.
type fakeCluster struct {
	cs      *fake.Clientset
	creates atomic.Int64
	deletes atomic.Int64
	mu      sync.Mutex
	exist   int // pods in the API, terminating included
	term    int // terminating
	peak    int
	peakTrm int
}

func newFakeCluster(ready, grace time.Duration) *fakeCluster {
	fc := &fakeCluster{cs: fake.NewClientset()}
	tr := fc.cs.Tracker()
	gvr := corev1.SchemeGroupVersion.WithResource("pods")
	fc.cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pd := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		fc.creates.Add(1)
		fc.mu.Lock()
		fc.exist++
		fc.peak = max(fc.peak, fc.exist)
		fc.mu.Unlock()
		go func(ns, name string) {
			time.Sleep(ready)
			o, err := tr.Get(gvr, ns, name)
			if err != nil {
				return
			}
			p := o.(*corev1.Pod).DeepCopy()
			if p.DeletionTimestamp != nil {
				return
			}
			p.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			_ = tr.Update(gvr, p, ns)
		}(pd.Namespace, pd.Name)
		return false, nil, nil
	})
	fc.cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		d := a.(k8stesting.DeleteAction)
		o, err := tr.Get(gvr, d.GetNamespace(), d.GetName())
		if err != nil {
			return true, nil, err
		}
		pd := o.(*corev1.Pod).DeepCopy()
		if pd.DeletionTimestamp != nil {
			return true, nil, nil
		}
		fc.deletes.Add(1)
		now := metav1.Now()
		pd.DeletionTimestamp = &now
		if err := tr.Update(gvr, pd, pd.Namespace); err != nil {
			return true, nil, err
		}
		fc.mu.Lock()
		fc.term++
		fc.peakTrm = max(fc.peakTrm, fc.term)
		fc.mu.Unlock()
		go func() {
			time.Sleep(grace)
			if tr.Delete(gvr, pd.Namespace, pd.Name) == nil {
				fc.mu.Lock()
				fc.exist--
				fc.term--
				fc.mu.Unlock()
			}
		}()
		return true, nil, nil
	})
	return fc
}

func (fc *fakeCluster) counts() (exist, peak, peakTerm int) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.exist, fc.peak, fc.peakTrm
}

// fakeExecd answers /ping like execd, on a port the configurations name.
func fakeExecd(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
		ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

const stormTemplate = `apiVersion: v1
kind: Pod
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1001, runAsGroup: 2000, fsGroup: 2000}
  containers:
    - name: work
      image: %s
      command: ["tail", "-f", "/dev/null"]
`

// stormRuntime is one configuration file's runtime r1, at a version.
type stormRuntime struct {
	version        int64
	image          string // the template's image: a different one is another pod
	warm, max      int
	maxUnavailable string
	perMinute      int
	addR2          bool // a second runtime, r2 (warm 1)
}

func stormConfig(t *testing.T, dbURL string, execdPort int, r stormRuntime) *config.Config {
	t.Helper()
	dir := t.TempDir()
	w := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w("db", dbURL)
	w("master", strings.Repeat("m", 40))
	w("payload", strings.Repeat("p", 40))
	w("ak", "access")
	w("sk", "sealed-"+secret.RandomID(4))
	w("key-a", "client-a-key-"+secret.RandomID(8))
	w("pod.yaml", fmt.Sprintf(stormTemplate, r.image))
	extra := ""
	if r.maxUnavailable != "" {
		extra += "\n    max_unavailable: " + strconv.Quote(r.maxUnavailable)
	}
	if r.perMinute != 0 {
		extra += "\n    max_creates_per_minute: " + strconv.Itoa(r.perMinute)
	}
	if r.addR2 {
		extra += "\n  r2: {template: pod.yaml, execd: sidecar, namespaces: [sb], warm: 1, max: 2}"
	}
	w("config.yaml", fmt.Sprintf(`instance: storm
gateway_host: gw.example:8081
database: {url_file: db}
secrets: {master_key_file: master, payload_key_file: payload}
object_store: {endpoint: minio:9000, bucket: snaps, access_key_file: ak, secret_key_file: sk}
execd: {image: example/execd:1, port: %d}
namespaces: [{name: sb}]
clients:
  a: {key_file: key-a, runtimes: [r1]}
runtimes_version: %d
runtimes:
  r1:
    template: pod.yaml
    execd: sidecar
    namespaces: [sb]
    warm: %d
    max: %d%s
`, execdPort, r.version, r.warm, r.max, extra))
	c, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func freshDB(t *testing.T, admin string) string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	name := "storm_" + strings.ToLower(secret.RandomID(6))
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	i := strings.LastIndex(admin, "/")
	q := ""
	if j := strings.Index(admin[i:], "?"); j >= 0 {
		q = admin[i+j:]
	}
	return admin[:i+1] + name + q
}

// replica is one running control replica.
type replica struct {
	rts  *runtimes.Source
	eng  *Engine
	stop func()
}

// startReplica runs one control replica as main does: it stores its
// file's runtime set when that is newer, then runs on the stored one.
func startReplica(t *testing.T, fc *fakeCluster, cfg *config.Config) *replica {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st, err := store.Open(ctx, cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := runtimes.Publish(ctx, st, cfg.RuntimeSet(), cfg.Namespaces, "replica-"+secret.RandomID(3), log); err != nil {
		t.Fatal(err)
	}
	rts := runtimes.New(st, cfg.Namespaces, log, nil)
	if err := rts.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	go rts.Run(ctx)
	keys, err := secret.New(cfg.Secrets.Master, cfg.Secrets.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var eng atomic.Pointer[Engine]
	kc := kube.New(fc.cs, cfg.Instance, []string{"sb"}, func(*corev1.Pod, bool) {
		if e := eng.Load(); e != nil {
			e.Nudge()
		}
	})
	e := New(cfg, rts, st, kc, keys, nil, metrics.New(), log)
	eng.Store(e)
	if bad := kc.Start(ctx, 10*time.Second); len(bad) > 0 {
		t.Fatalf("informer not synced: %v", bad)
	}
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-done
			st.Close()
		})
	}
	t.Cleanup(stop)
	return &replica{rts: rts, eng: e, stop: stop}
}

func stormSeconds() time.Duration {
	secs := 20
	if s := os.Getenv("WARMSTORM_SECONDS"); s != "" {
		secs, _ = strconv.Atoi(s)
	}
	return time.Duration(secs) * time.Second
}

func stormDB(t *testing.T) string {
	admin := os.Getenv("SANDBOX_TEST_POSTGRES")
	if admin == "" {
		t.Skip("SANDBOX_TEST_POSTGRES not set (a Postgres URL this test may create databases with)")
	}
	return freshDB(t, admin)
}

// readyRows counts r1's unbound rows of hash h that are ready.
func readyRows(t *testing.T, url, hash string) int {
	st, err := store.Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.Pods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range rows {
		if p.Runtime == "r1" && p.SandboxID == "" && p.Hash == hash && p.Phase == store.PodReady {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("after %s: %s", within, what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestWarmStormRollout runs control replicas of one version, waits for
// their warm pool, then starts replicas of the next version, with the old
// ones still running (a rolling update) or stopped first (Recreate). Every
// replica runs on the newest stored set, so the pool moves once: the pods
// created for the new version are exactly what it needs, never more than
// max exist at once, and a template change replaces at most
// max_unavailable pods at a time.
func TestWarmStormRollout(t *testing.T) {
	v1 := stormRuntime{version: 1, image: "example/work:1", warm: 3, max: 10}
	tmpl1 := stormRuntime{version: 1, image: "example/work:1", warm: 4, max: 6, maxUnavailable: "25%", perMinute: 20}
	cases := []struct {
		name          string
		before, after []stormRuntime
		recreate      bool
		creates       int // pods created after the new version starts
		newHash       bool
	}{
		{"same settings, two replicas, no change", []stormRuntime{v1, v1}, nil, false, 0, false},
		{"rolling: warm 3 -> 5, old x2 + new x1",
			[]stormRuntime{v1, v1}, []stormRuntime{{version: 2, image: "example/work:1", warm: 5, max: 10}}, false, 2, false},
		{"rolling: warm 3 -> 5, old x1 + new x2", []stormRuntime{v1},
			[]stormRuntime{{version: 2, image: "example/work:1", warm: 5, max: 10}, {version: 2, image: "example/work:1", warm: 5, max: 10}}, false, 2, false},
		{"rolling: only max changed", []stormRuntime{v1, v1}, []stormRuntime{{version: 2, image: "example/work:1", warm: 3, max: 12}}, false, 0, false},
		{"rolling: template changed, old x2 + new x2", []stormRuntime{tmpl1, tmpl1},
			[]stormRuntime{{version: 2, image: "example/work:2", warm: 4, max: 6, maxUnavailable: "25%", perMinute: 20},
				{version: 2, image: "example/work:2", warm: 4, max: 6, maxUnavailable: "25%", perMinute: 20}}, false, 4, true},
		{"recreate: template changed", []stormRuntime{tmpl1, tmpl1},
			[]stormRuntime{{version: 2, image: "example/work:2", warm: 4, max: 6, maxUnavailable: "25%", perMinute: 20}}, true, 4, true},
		{"rolling: a runtime added, old x2 + new x1", []stormRuntime{v1, v1},
			[]stormRuntime{{version: 2, image: "example/work:1", warm: 3, max: 10, addR2: true}}, false, 1, false},
		{"rolling: rollback is the old template at a new version",
			[]stormRuntime{{version: 7, image: "example/work:2", warm: 4, max: 6, maxUnavailable: "25%", perMinute: 20}},
			[]stormRuntime{{version: 8, image: "example/work:1", warm: 4, max: 6, maxUnavailable: "25%", perMinute: 20}}, false, 4, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := stormDB(t)
			port := fakeExecd(t)
			fc := newFakeCluster(time.Second, 5*time.Second)
			var old []*replica
			for _, r := range tc.before {
				old = append(old, startReplica(t, fc, stormConfig(t, db, port, r)))
			}
			oldCfg := stormConfig(t, db, port, tc.before[0])
			waitFor(t, stormSeconds(), "the first pool never filled", func() bool {
				return readyRows(t, db, oldCfg.Runtimes["r1"].Hash) >= tc.before[0].warm
			})
			if tc.recreate {
				for _, r := range old {
					r.stop()
				}
			}
			before, deletesBefore := fc.creates.Load(), fc.deletes.Load()
			want, limit := tc.before[0], tc.before[0].max
			for _, r := range tc.after {
				startReplica(t, fc, stormConfig(t, db, port, r))
				want, limit = r, min(limit, r.max)
			}
			if len(tc.after) > 0 {
				newCfg := stormConfig(t, db, port, want)
				waitFor(t, 3*stormSeconds(), "the pool never moved to the new version", func() bool {
					return readyRows(t, db, newCfg.Runtimes["r1"].Hash) >= want.warm &&
						(!tc.newHash || readyRows(t, db, oldCfg.Runtimes["r1"].Hash) == 0)
				})
			}
			time.Sleep(stormSeconds()) // then nothing more may happen
			for _, r := range old {
				// Old replicas follow the stored set within a poll.
				if !tc.recreate && len(tc.after) > 0 && r.rts.Current().Version != want.version {
					t.Errorf("an old replica runs version %d, not %d", r.rts.Current().Version, want.version)
				}
			}
			exist, peak, peakTerm := fc.counts()
			created := int(fc.creates.Load() - before)
			t.Logf("after the new version: creates=%d; exist=%d peak=%d peak-terminating=%d", created, exist, peak, peakTerm)
			if created != tc.creates {
				t.Errorf("%d pods created for the new version, want %d", created, tc.creates)
			}
			// Only a pod change deletes pods, one per pod replaced.
			if deleted := int(fc.deletes.Load() - deletesBefore); !tc.newHash && deleted != 0 || tc.newHash && deleted != tc.creates {
				t.Errorf("%d pods deleted after the new version", deleted)
			}
			if peak > limit {
				t.Errorf("%d pods existed at once, max is %d", peak, limit)
			}
			if mu := oldCfg.Runtimes["r1"].MaxUnavailableCount(); tc.newHash && peakTerm > mu {
				t.Errorf("%d pods were being replaced at once, max_unavailable is %d", peakTerm, mu)
			}
		})
	}
}

// TestWarmStormThrottle: max_creates_per_minute holds a pool back.
func TestWarmStormThrottle(t *testing.T) {
	db := stormDB(t)
	fc := newFakeCluster(time.Second, 5*time.Second)
	startReplica(t, fc, stormConfig(t, db, fakeExecd(t), stormRuntime{version: 1, image: "example/work:1", warm: 6, max: 10, perMinute: 2}))
	time.Sleep(stormSeconds())
	if n := fc.creates.Load(); n != 2 {
		t.Fatalf("%d pods created in %s, max_creates_per_minute is 2", n, stormSeconds())
	}
}

// TestWarmStormBehind: a set stored in a format this build cannot read
// leaves its replicas on the set they run, and off the warm pools.
func TestWarmStormBehind(t *testing.T) {
	db := stormDB(t)
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fc := newFakeCluster(time.Second, 5*time.Second)
	port := fakeExecd(t)
	cfg := stormConfig(t, db, port, stormRuntime{version: 1, image: "example/work:1", warm: 3, max: 10})
	doc, _ := cfg.RuntimeSet().Document()
	if _, _, err := st.PublishRuntimeSet(context.Background(), &store.RuntimeSetRow{Version: 1, Format: config.RuntimeSetFormat,
		Digest: cfg.RuntimeSet().Digest, Document: doc, WrittenBy: "test"}); err != nil {
		t.Fatal(err)
	}
	future := strings.Replace(string(doc), `"format":1`, `"format":99`, 1)
	future = strings.Replace(future, `"version":1`, `"version":2`, 1)
	if _, _, err := st.PublishRuntimeSet(context.Background(), &store.RuntimeSetRow{Version: 2, Format: 99, Digest: "future",
		Document: []byte(future), WrittenBy: "a newer build"}); err != nil {
		t.Fatal(err)
	}
	r := startReplica(t, fc, cfg)
	time.Sleep(stormSeconds() / 2)
	s := r.rts.Status()
	t.Logf("status %+v, creates %d", s, fc.creates.Load())
	if s.Version != 1 || s.Newest != 2 || !strings.Contains(s.Behind, "format 99") {
		t.Fatalf("status %+v", s)
	}
	if n := fc.creates.Load(); n != 0 {
		t.Fatalf("a replica behind created %d warm pods", n)
	}
}

// TestWarmStormUpgradeGuard: v0.1.0 rolled straight to this version. While a
// client of the old version (no application_name) is connected to the
// database it used, this version leaves the warm pools alone; when it is
// gone, the pool fills.
func TestWarmStormUpgradeGuard(t *testing.T) {
	db := stormDB(t)
	old, err := pgx.Connect(context.Background(), db) // a v0.1.0 replica
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close(context.Background())
	fc := newFakeCluster(time.Second, 5*time.Second)
	cfg := stormConfig(t, db, fakeExecd(t), stormRuntime{version: 1, image: "example/work:1", warm: 3, max: 10})
	r := startReplica(t, fc, cfg)
	time.Sleep(stormSeconds() / 2)
	if n := fc.creates.Load(); n != 0 {
		t.Fatalf("%d warm pods created beside a v0.1.0 client", n)
	}
	if g := r.eng.UpgradeGuard(); !g.Held || len(g.Others) != 1 {
		t.Fatalf("guard %+v", g)
	}
	_ = old.Close(context.Background())
	waitFor(t, stormSeconds(), "the pool did not fill after the v0.1.0 client left", func() bool {
		return readyRows(t, db, cfg.Runtimes["r1"].Hash) == 3
	})
	if g := r.eng.UpgradeGuard(); g.Held {
		t.Fatalf("still held: %+v", g)
	}
}

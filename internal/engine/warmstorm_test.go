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
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// fakeCluster is one API server with a kubelet's timing: a created pod is
// Ready (at 127.0.0.1, where a fake execd answers) after ready; a deleted
// one stays Terminating for grace.
type fakeCluster struct {
	cs      *fake.Clientset
	creates atomic.Int64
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

// stormRuntime is one configuration of the runtime r1.
type stormRuntime struct {
	image          string // the template's image: a different one is another pod
	warm, max      int
	maxUnavailable string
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
	mu := ""
	if r.maxUnavailable != "" {
		mu = "\n    max_unavailable: " + strconv.Quote(r.maxUnavailable)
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
runtimes:
  r1:
    template: pod.yaml
    namespaces: [sb]
    warm: %d
    max: %d%s
`, execdPort, r.warm, r.max, mu))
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

// startReplica runs one control replica until the returned stop is called.
func startReplica(t *testing.T, fc *fakeCluster, cfg *config.Config) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st, err := store.Open(ctx, cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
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
	e := New(cfg, st, kc, keys, nil, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	eng.Store(e)
	if bad := kc.Start(ctx, 10*time.Second); len(bad) > 0 {
		t.Fatalf("informer not synced: %v", bad)
	}
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			<-done
			st.Close()
		})
	}
	t.Cleanup(stop)
	return stop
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

// TestWarmStormTogether: replicas of different configurations of the same
// pod run together for the whole case.
func TestWarmStormTogether(t *testing.T) {
	cases := []struct {
		name    string
		reps    []stormRuntime
		creates int // exactly this many pods are created
	}{
		{"same settings on two replicas", []stormRuntime{{"example/work:1", 3, 10, ""}, {"example/work:1", 3, 10, ""}}, 3},
		{"only warm changed, old x2 + new x1", []stormRuntime{{"example/work:1", 3, 10, ""}, {"example/work:1", 3, 10, ""}, {"example/work:1", 5, 10, ""}}, 5},
		{"only warm changed, old x1 + new x2", []stormRuntime{{"example/work:1", 3, 10, ""}, {"example/work:1", 5, 10, ""}, {"example/work:1", 5, 10, ""}}, 5},
		{"only max changed", []stormRuntime{{"example/work:1", 3, 10, ""}, {"example/work:1", 3, 12, ""}}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := stormDB(t)
			port := fakeExecd(t)
			fc := newFakeCluster(time.Second, 5*time.Second)
			lowest := tc.reps[0].max
			for _, r := range tc.reps {
				startReplica(t, fc, stormConfig(t, db, port, r))
				lowest = min(lowest, r.max)
			}
			time.Sleep(stormSeconds())
			exist, peak, _ := fc.counts()
			t.Logf("creates=%d exist=%d peak=%d", fc.creates.Load(), exist, peak)
			if n := int(fc.creates.Load()); n != tc.creates {
				t.Errorf("%d pods created, want %d", n, tc.creates)
			}
			if peak > lowest {
				t.Errorf("%d pods existed at once, max is %d", peak, lowest)
			}
		})
	}
}

// TestWarmStormTemplateChange: the template changes and control is
// replaced (old replicas stop, new ones start, as with Recreate). The warm
// pods move to the new template in batches of max_unavailable, never more
// than max at once.
func TestWarmStormTemplateChange(t *testing.T) {
	db := stormDB(t)
	port := fakeExecd(t)
	fc := newFakeCluster(time.Second, 5*time.Second)
	old := stormRuntime{"example/work:1", 4, 6, "25%"}
	stopOld := startReplica(t, fc, stormConfig(t, db, port, old))
	oldCfg := stormConfig(t, db, port, old)
	deadline := time.Now().Add(stormSeconds())
	for readyRows(t, db, oldCfg.Runtimes["r1"].Hash) < 4 {
		if time.Now().After(deadline) {
			t.Fatal("the old pool never filled")
		}
		time.Sleep(200 * time.Millisecond)
	}
	stopOld()
	before := fc.creates.Load()
	next := stormRuntime{"example/work:2", 4, 6, "25%"}
	newCfg := stormConfig(t, db, port, next)
	startReplica(t, fc, newCfg)
	startReplica(t, fc, stormConfig(t, db, port, next))
	deadline = time.Now().Add(3 * stormSeconds())
	for readyRows(t, db, newCfg.Runtimes["r1"].Hash) < 4 || readyRows(t, db, oldCfg.Runtimes["r1"].Hash) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("not replaced: %d new ready, %d old", readyRows(t, db, newCfg.Runtimes["r1"].Hash), readyRows(t, db, oldCfg.Runtimes["r1"].Hash))
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(6 * time.Second) // the last old pods finish terminating
	exist, peak, peakTerm := fc.counts()
	created := fc.creates.Load() - before
	t.Logf("replacement: creates=%d exist=%d peak=%d peak-terminating=%d", created, exist, peak, peakTerm)
	if created != 4 {
		t.Errorf("%d pods created for the new template, want 4", created)
	}
	if peak > next.max {
		t.Errorf("%d pods existed at once, max is %d", peak, next.max)
	}
	if want := newCfg.Runtimes["r1"].MaxUnavailableCount(); peakTerm > want {
		t.Errorf("%d pods were being replaced at once, max_unavailable is %d", peakTerm, want)
	}
}

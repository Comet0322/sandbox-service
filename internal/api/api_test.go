package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

const clientKey = "client-a-key-0123456789"

const template = `apiVersion: v1
kind: Pod
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1001, runAsGroup: 2000, fsGroup: 2000}
  containers:
    - name: work
      image: example/work:1
      command: ["tail", "-f", "/dev/null"]
      resources:
        limits: {cpu: 500m, memory: 1Gi, ephemeral-storage: 4Gi}
        requests: {cpu: 250m, memory: 512Mi}
      volumeMounts: [{name: home, mountPath: /home/pod}]
  volumes: [{name: home, emptyDir: {}}]
`

// engine is the engine as the API sees it: live says whether a pod is
// live, the only holder of its address; unhealthy why a runtime is.
type engine struct {
	live      bool
	unhealthy map[string]string
}

func (engine) Nudge()                        {}
func (e engine) PodLive(_, _, _ string) bool { return e.live }

func (e engine) RuntimeUnhealthy(rt *config.Runtime) string { return e.unhealthy[rt.Name] }

// testStore opens a fresh database (storetest.DB), or skips:
// a create that passes validation is recorded in Postgres.
func testStore(t *testing.T) *store.Store {
	t.Helper()
	url := storetest.DB(t, "api")
	st, err := store.Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

// newServer serves the API with one client, a, allowed runtime r1 whose
// settings are runtimeYAML (indented under r1).
func newServer(t *testing.T, st *store.Store, runtimeYAML string) http.Handler {
	t.Helper()
	h, _ := newServerWith(t, st, runtimeYAML, engine{})
	return h
}

const resolverKey = "resolver-key-0123456789"

// newServerWith is newServer with this engine, and a resolver client; it
// returns the keys too.
func newServerWith(t *testing.T, st *store.Store, runtimeYAML string, eng Engine) (http.Handler, *secret.Keys) {
	t.Helper()
	return serverWithPods(t, st, runtimeYAML, eng, nil)
}

func serverWithPods(t *testing.T, st *store.Store, runtimeYAML string, eng Engine, kc PodReader, configure ...func(*config.Config)) (http.Handler, *secret.Keys) {
	t.Helper()
	dir := t.TempDir()
	w := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w("db", "postgres://x")
	w("master", strings.Repeat("m", 40))
	w("payload", strings.Repeat("p", 40))
	w("ak", "access")
	w("sk", "secret")
	w("key-a", clientKey)
	w("key-r", resolverKey)
	w("key-f", overrideKey)
	w("pod.yaml", template)
	w("config.yaml", `instance: test
gateway_host: gw.example:8081
database: {url_file: db}
secrets: {master_key_file: master, payload_key_file: payload}
object_store: {endpoint: minio:9000, bucket: snaps, access_key_file: ak, secret_key_file: sk}
execd: {image: example/execd:1}
namespaces: [{name: a}]
registries: [docker.io]
clients:
  a: {key_file: key-a, runtimes: [r1], default_runtime: r1}
  f: {key_file: key-f, runtimes: [r1], default_runtime: r1, image_override: true}
  r: {key_file: key-r, resolver: true}
runtimes_version: 1
runtimes:
  r1:
    template: pod.yaml
    namespaces: [a]
`+runtimeYAML)
	cfg, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secret.New(cfg.Secrets.Master, cfg.Secrets.Payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, fn := range configure {
		fn(cfg)
	}
	return New(cfg, runtimes.Fixed(cfg.RuntimeSet()), st, keys, nil, eng, kc, slog.New(slog.NewTextHandler(io.Discard, nil))).Handler(), keys
}

func do(t *testing.T, h http.Handler, method, path string, body any) (int, []byte) {
	t.Helper()
	return doAs(t, h, clientKey, method, path, body)
}

const overrideKey = "client-f-key-0123456789"

func doAs(t *testing.T, h http.Handler, key, method, path string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("OPEN-SANDBOX-API-KEY", key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func TestCreateRefusesAnotherEntrypoint(t *testing.T) {
	h := newServer(t, nil, "")
	code, out := do(t, h, "POST", "/v1/sandboxes", map[string]any{"entrypoint": []string{"sleep", "1"}})
	if code != http.StatusBadRequest || !strings.Contains(string(out), "entrypoint") {
		t.Fatalf("HTTP %d %s, want 400 naming the entrypoint", code, out)
	}
}

func TestCreateAcceptsTheRuntimesEntrypoint(t *testing.T) {
	h := newServer(t, testStore(t), "")
	for _, ep := range [][]string{{"tail", "-f", "/dev/null"}, {}, nil} {
		code, out := do(t, h, "POST", "/v1/sandboxes", map[string]any{"entrypoint": ep})
		if code != http.StatusAccepted {
			t.Fatalf("entrypoint %q: HTTP %d %s, want 202", ep, code, out)
		}
	}
}

func TestOtherEntrypoint(t *testing.T) {
	rt := []string{"/bin/agent", "--serve"}
	cases := []struct {
		asked []string
		want  bool
	}{
		{nil, false},
		{[]string{}, false},
		{[]string{"tail", "-f", "/dev/null"}, false},
		{[]string{"/bin/agent", "--serve"}, false},
		{[]string{"sleep", "1"}, true},
		{[]string{"tail", "-f"}, true},
	}
	for _, c := range cases {
		if got := otherEntrypoint(c.asked, rt); got != c.want {
			t.Errorf("otherEntrypoint(%q, %q) = %v, want %v", c.asked, rt, got, c.want)
		}
	}
}

// TestCreateOnUnhealthyRuntime: a runtime the engine calls unhealthy
// refuses creates with 503 naming why, before anything is recorded.
func TestCreateOnUnhealthyRuntime(t *testing.T) {
	h, _ := newServerWith(t, nil, "", engine{unhealthy: map[string]string{"r1": "NetworkPolicy a/open: egress rule 1 reaches more"}})
	code, out := do(t, h, "POST", "/v1/sandboxes", map[string]any{})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(out), "r1") || !strings.Contains(string(out), "a/open") {
		t.Fatalf("HTTP %d %s, want 503 naming the runtime and the policy", code, out)
	}
}

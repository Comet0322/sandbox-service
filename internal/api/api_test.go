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
`

type engine struct{}

func (engine) Nudge()                      {}
func (engine) PodLive(_, _, _ string) bool { return false }

// testStore opens the database named by SANDBOX_TEST_DATABASE_URL, or skips:
// a create that passes validation is recorded in Postgres.
func testStore(t *testing.T) *store.Store {
	t.Helper()
	url := os.Getenv("SANDBOX_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SANDBOX_TEST_DATABASE_URL is not set")
	}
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
	w("pod.yaml", template)
	w("config.yaml", `instance: test
gateway_host: gw.example:8081
database: {url_file: db}
secrets: {master_key_file: master, payload_key_file: payload}
object_store: {endpoint: minio:9000, bucket: snaps, access_key_file: ak, secret_key_file: sk}
execd: {image: example/execd:1}
namespaces: [{name: a}]
clients:
  a: {key_file: key-a, runtimes: [r1], default_runtime: r1}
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
	return New(cfg, runtimes.Fixed(cfg.RuntimeSet()), st, keys, nil, engine{}, slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()
}

func do(t *testing.T, h http.Handler, method, path string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("OPEN-SANDBOX-API-KEY", clientKey)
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

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	corev1 "k8s.io/api/core/v1"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// The OpenSandbox lifecycle spec's response schemas, extracted by
// api/opensandbox/gen.
const schemaFile = "../../api/opensandbox/lifecycle-schemas.json"

// deviations are the places where a response knowingly differs from the
// spec, as "<schema>: <property>". The test fails when one is no longer
// needed, too, so the list stays true.
var deviations = map[string]string{
	// Snapshot allows no other property; ours adds extensions (runtime,
	// sizeBytes, expiresAt), all strings. Python SDK 1.3.0 and Go SDK 1.3.0
	// ignore it (test/sdk).
	"Snapshot": "extensions",
}

// contractServer is a Server with one runtime and keys, enough to render
// every response; it has no store and serves no request.
func contractServer(t *testing.T) *Server {
	t.Helper()
	keys, err := secret.New(bytes.Repeat([]byte("m"), 32), bytes.Repeat([]byte("p"), 32))
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "work", Image: "example/work:1",
		Command: []string{"tail"}, Args: []string{"-f", "/dev/null"}}}}}
	ex := config.Execd{Image: "example/execd:1", Port: config.DefaultExecdPort}
	rt := &config.Runtime{Name: "generic", Pod: pod, Credential: &config.Credential{Env: "SANDBOX_CREDENTIAL"},
		Snapshot: &config.Snapshot{Volume: "home"}, ExecdSpec: ex}
	cfg := &config.Config{GatewayHost: "127.0.0.1:18091"}
	rts := runtimes.Fixed(&config.RuntimeSet{Format: config.RuntimeSetFormat, Version: 1, Execd: ex,
		Runtimes: map[string]*config.Runtime{"generic": rt}})
	return &Server{cfg: cfg, rts: rts, keys: keys, now: time.Now}
}

// rendered is one response as the handlers write it.
type rendered struct {
	op     string // "METHOD /path" as in the spec
	path   string // the concrete path, for the SDK fixtures
	status int
	body   any // nil: no body
}

// responses renders a response of every operation the service implements,
// through the same functions and types its handlers use.
func responses(s *Server) []rendered {
	now := time.Date(2026, 12, 4, 6, 0, 0, 123456789, time.UTC)
	exp := now.Add(time.Hour)
	size := int64(4096)
	running := &store.Sandbox{Revision: 1, ID: "sbxcontract0001", Client: "e2e", Runtime: "generic", State: store.Running,
		Metadata: map[string]string{"probe": "contract"}, Generation: 3, Pod: "dev-abcde", Namespace: "sbx-a",
		CreatedAt: now, TransitionAt: now, ExpiresAt: &exp}
	pending := &store.Sandbox{Revision: 1, ID: "sbxcontract0001", Client: "e2e", Runtime: "generic", State: store.Pending,
		CreatedAt: now, TransitionAt: now, ExpiresAt: &exp}
	paused := *running
	paused.State, paused.Pod, paused.Reason, paused.Message = store.Paused, "", "PAUSED", "paused by its client"
	creating := &store.Snapshot{ID: "snapcontract001", Client: "e2e", Runtime: "generic", SandboxID: running.ID,
		Kind: store.KindClient, Name: "s1", State: store.SnapCreating, CreatedAt: now, TransitionAt: now, ExpiresAt: &exp}
	ready := *creating
	ready.State, ready.Size = store.SnapReady, &size
	id, snap := running.ID, creating.ID
	return []rendered{
		{"POST /sandboxes", "/v1/sandboxes", http.StatusAccepted, s.sandboxJSON(pending, true)},
		{"GET /sandboxes/{sandboxId}", "/v1/sandboxes/" + id, http.StatusOK, s.sandboxJSON(running, true)},
		{"GET /sandboxes", "/v1/sandboxes", http.StatusOK, listSandboxesJSON{Items: []sandboxJSON{s.sandboxJSON(running, false), s.sandboxJSON(&paused, false)}, Pagination: pages(1, 20, 2)}},
		{"PATCH /sandboxes/{sandboxId}/metadata", "/v1/sandboxes/" + id + "/metadata", http.StatusOK, s.sandboxJSON(running, false)},
		{"POST /sandboxes/{sandboxId}/pause", "/v1/sandboxes/" + id + "/pause", http.StatusAccepted, nil},
		{"POST /sandboxes/{sandboxId}/resume", "/v1/sandboxes/" + id + "/resume", http.StatusAccepted, nil},
		{"POST /sandboxes/{sandboxId}/renew-expiration", "/v1/sandboxes/" + id + "/renew-expiration", http.StatusOK, renewJSON{ExpiresAt: ts(exp)}},
		{"GET /sandboxes/{sandboxId}/endpoints/{port}", "/v1/sandboxes/" + id + "/endpoints/{port}", http.StatusOK, s.endpointJSON("e2e", id, 44772)},
		{"POST /sandboxes/{sandboxId}/snapshots", "/v1/sandboxes/" + id + "/snapshots", http.StatusAccepted, snapJSON(creating)},
		{"GET /snapshots/{snapshotId}", "/v1/snapshots/" + snap, http.StatusOK, snapJSON(&ready)},
		{"GET /snapshots", "/v1/snapshots", http.StatusOK, listSnapshotsJSON{Items: []snapshotJSON{snapJSON(&ready)}, Pagination: pages(1, 20, 1)}},
		{"DELETE /snapshots/{snapshotId}", "/v1/snapshots/" + snap, http.StatusNoContent, nil},
		{"DELETE /sandboxes/{sandboxId}", "/v1/sandboxes/" + id, http.StatusNoContent, nil},
		{"GET /sandboxes/{sandboxId}", "/v1/sandboxes/missing", http.StatusNotFound, errorJSON{Code: "NOT_FOUND", Message: "sandbox missing not found"}},
		{"POST /sandboxes", "/v1/sandboxes", http.StatusBadRequest, errorJSON{Code: "INVALID_REQUEST", Message: "templateId is not supported"}},
		{"POST /sandboxes/{sandboxId}/pause", "/v1/sandboxes/" + id + "/pause", http.StatusConflict, errorJSON{Code: "CONFLICT", Message: "a Paused sandbox cannot pause"}},
	}
}

type contract struct {
	defs map[string]any
	ops  map[string]map[string]any
	c    *jsonschema.Compiler
}

func loadContract(t *testing.T) *contract {
	t.Helper()
	raw, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Defs map[string]any            `json:"$defs"`
		Ops  map[string]map[string]any `json:"x-operations"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return &contract{defs: doc.Defs, ops: doc.Ops}
}

// schema compiles the operation's response schema for status, with the
// deviations allowed.
func (k *contract) schema(t *testing.T, op string, status int) *jsonschema.Schema {
	t.Helper()
	resps, ok := k.ops[op]
	if !ok {
		t.Fatalf("%s: not an operation of the spec", op)
	}
	sch, ok := resps[strconv.Itoa(status)]
	if !ok {
		t.Fatalf("%s: the spec has no %d response", op, status)
	}
	if sch == nil {
		return nil
	}
	defs := map[string]any{}
	for name, d := range k.defs {
		defs[name] = d
	}
	for name, prop := range deviations {
		d := clone(defs[name]).(map[string]any)
		d["properties"].(map[string]any)[prop] = map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}
		defs[name] = d
	}
	doc := map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "$defs": defs}
	for k, v := range sch.(map[string]any) {
		doc[k] = v
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	url := "mem://" + strings.NewReplacer(" ", "_", "/", "_", "{", "", "}", "").Replace(op) + "/" + strconv.Itoa(status) + ".json"
	if err := c.AddResource(url, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func clone(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// TestResponsesMatchTheSpec validates every rendered response against
// OpenSandbox's spec.
func TestResponsesMatchTheSpec(t *testing.T) {
	k := loadContract(t)
	s := contractServer(t)
	for _, r := range responses(s) {
		t.Run(r.op+" "+strconv.Itoa(r.status), func(t *testing.T) {
			sch := k.schema(t, r.op, r.status)
			if r.body == nil {
				if sch != nil {
					t.Fatalf("the spec has a body for %d, the service writes none", r.status)
				}
				return
			}
			if sch == nil {
				t.Fatalf("the service writes a body for %d, the spec has none", r.status)
			}
			b, err := json.Marshal(r.body)
			if err != nil {
				t.Fatal(err)
			}
			v, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			if err := sch.Validate(v); err != nil {
				t.Fatalf("%s\n%s", b, err)
			}
		})
	}
}

// TestDeviationsStillNeeded fails when a listed deviation is no longer one:
// either the spec now has the property or the service no longer sends it.
func TestDeviationsStillNeeded(t *testing.T) {
	k := loadContract(t)
	for name, prop := range deviations {
		props, _ := k.defs[name].(map[string]any)["properties"].(map[string]any)
		if _, inSpec := props[prop]; inSpec {
			t.Errorf("%s.%s is in the spec now: drop the deviation", name, prop)
		}
	}
	b, _ := json.Marshal(snapJSON(&store.Snapshot{ID: "snap", Runtime: "generic", CreatedAt: time.Now(), TransitionAt: time.Now()}))
	if !bytes.Contains(b, []byte(`"extensions"`)) {
		t.Error("snapshots no longer carry extensions: drop the Snapshot deviation")
	}
}

// TestHandlersUseTheContractTypes runs the error path of a real handler
// through the mux, so a handler that bypassed errorJSON would show.
func TestHandlersUseTheContractTypes(t *testing.T) {
	k := loadContract(t)
	s := contractServer(t)
	s.cfg.Clients = map[string]*config.Client{}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/sandboxes", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", rec.Code)
	}
	v, err := jsonschema.UnmarshalJSON(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.schema(t, "GET /sandboxes", http.StatusUnauthorized).Validate(v); err != nil {
		t.Fatal(err)
	}
}

// TestWriteSDKFixtures writes every rendered response to SDK_FIXTURES, for
// the SDK contract tests in test/sdk to serve from a fake server.
func TestWriteSDKFixtures(t *testing.T) {
	out := os.Getenv("SDK_FIXTURES")
	if out == "" {
		t.Skip("SDK_FIXTURES not set")
	}
	type fixture struct {
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body,omitempty"`
	}
	var fs []fixture
	for _, r := range responses(contractServer(t)) {
		if r.status >= 400 {
			continue
		}
		method, _, _ := strings.Cut(r.op, " ")
		f := fixture{Method: method, Path: r.path, Status: r.status}
		if r.body != nil {
			f.Body, _ = json.Marshal(r.body)
		}
		fs = append(fs, f)
	}
	b, _ := json.MarshalIndent(fs, "", " ")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestSchemaCatchesNumbersInExtensions: the response that broke the Python
// SDK (before v0.1.0, generation was a number) fails the check.
func TestSchemaCatchesNumbersInExtensions(t *testing.T) {
	k := loadContract(t)
	old := `{"id":"sbx1","status":{"state":"Pending","lastTransitionAt":"2026-12-04T06:00:00Z"},"metadata":{},
		"extensions":{"runtime":"generic","generation":0},"entrypoint":[],"createdAt":"2026-12-04T06:00:00Z"}`
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(old))
	if err != nil {
		t.Fatal(err)
	}
	if err := k.schema(t, "POST /sandboxes", http.StatusAccepted).Validate(v); err == nil {
		t.Fatal("a number in extensions passed the schema")
	}
}

// TestResolveShape pins /v1/resolve's answer, the service's own endpoint
// (OpenSandbox has none, so no spec schema): the IP form has no egress, the
// token form has the domains, an empty policy as [].
func TestResolveShape(t *testing.T) {
	s := contractServer(t)
	sb := &store.Sandbox{ID: "sbx1", Client: "e2e", Runtime: "generic", Namespace: "sbx-a", Pod: "p1", Generation: 2, State: store.Running}
	byIP := s.resolveJSON(sb)
	byToken := s.resolveJSON(sb)
	byToken.Egress = &resolveEgressJSON{Domains: []string{}}
	for name, tc := range map[string]struct {
		v    any
		want string
	}{
		"ip":    {byIP, `{"sandboxId":"sbx1","client":"e2e","runtime":"generic","serviceAccount":"","namespace":"sbx-a","pod":"p1","metadata":{},"generation":2,"state":"Running"}`},
		"token": {byToken, `{"sandboxId":"sbx1","client":"e2e","runtime":"generic","serviceAccount":"","namespace":"sbx-a","pod":"p1","metadata":{},"generation":2,"state":"Running","egress":{"domains":[]}}`},
	} {
		b, _ := json.Marshal(tc.v)
		if string(b) != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, b, tc.want)
		}
	}
}

// This service extension has no OpenSandbox schema. Pin its complete
// wire shape separately so the SDK fixtures remain lifecycle-only.
func TestInventoryJSON(t *testing.T) {
	got, err := json.Marshal(podInventory{"2026-12-22T00:00:00Z", []livePod{{"sbx1", 2, "uid1"}}})
	if err != nil || string(got) != `{"observedAt":"2026-12-22T00:00:00Z","pods":[{"sandboxId":"sbx1","generation":2,"uid":"uid1"}]}` {
		t.Fatalf("%s: %v", got, err)
	}
}

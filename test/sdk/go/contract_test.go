// Package contract runs OpenSandbox's Go SDK against this service: every
// lifecycle call the service implements, decoded by the SDK's own types.
//
// SDK_MODE=kind: the service in kind (test/sdk/run.sh); calls wait for real
// state changes. SDK_MODE=fake (the default): an httptest server replays
// the responses internal/api renders (SDK_FIXTURES, written by
// `go test -run TestWriteSDKFixtures ./internal/api`), for CI.
package contract

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
)

type fixture struct {
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

func fakeServer(t *testing.T) string {
	t.Helper()
	path := os.Getenv("SDK_FIXTURES")
	if path == "" {
		t.Skip("SDK_FIXTURES not set (see test/sdk/fake.sh)")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fs []fixture
	if err := json.Unmarshal(raw, &fs); err != nil {
		t.Fatal(err)
	}
	type route struct {
		rx *regexp.Regexp
		f  fixture
	}
	var routes []route
	for _, f := range fs {
		rx := regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(f.Path), regexp.QuoteMeta("{port}"), `\d+`) + "$")
		routes = append(routes, route{rx, f})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, rt := range routes {
			if rt.f.Method == r.Method && rt.rx.MatchString(r.URL.Path) {
				if len(rt.f.Body) > 0 {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(rt.f.Status)
				_, _ = w.Write(rt.f.Body)
				return
			}
		}
		t.Logf("fake: no fixture for %s %s", r.Method, r.URL.Path)
		http.Error(w, `{"code":"NOT_FOUND","message":"no fixture"}`, http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

func TestGoSDKContract(t *testing.T) {
	real := os.Getenv("SDK_MODE") == "kind"
	var base, access string
	if real {
		base = "http://" + os.Getenv("SDK_DOMAIN") + "/v1"
		b, err := os.ReadFile(os.Getenv("SDK_ACCESS"))
		if err != nil {
			t.Fatal(err)
		}
		access = strings.TrimSpace(string(b))
	} else {
		base, access = fakeServer(t), "fake-access"
	}
	runtime := os.Getenv("SDK_RUNTIME")
	if runtime == "" {
		runtime = "generic"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	c := opensandbox.NewLifecycleClient(base, access)
	waitState := func(id string, want opensandbox.SandboxState) {
		t.Helper()
		if !real {
			return
		}
		deadline := time.Now().Add(3 * time.Minute)
		for time.Now().Before(deadline) {
			info, err := c.GetSandbox(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if strings.EqualFold(string(info.Status.State), string(want)) {
				return
			}
			time.Sleep(time.Second)
		}
		t.Fatalf("sandbox %s is not %s after 3 minutes", id, want)
	}

	timeout := 1800
	sb, err := c.CreateSandbox(ctx, opensandbox.CreateSandboxRequest{
		Metadata: map[string]string{"sdk": "go"}, Extensions: map[string]string{"runtime": runtime}, Timeout: &timeout})
	if err != nil || sb.ID == "" {
		t.Fatalf("create: %v %+v", err, sb)
	}
	t.Logf("create: %s %s", sb.ID, sb.Status.State)
	defer func() {
		if err := c.DeleteSandbox(context.Background(), sb.ID); err != nil {
			t.Errorf("delete: %v", err)
		}
		t.Logf("delete: %s", sb.ID)
	}()
	waitState(sb.ID, opensandbox.StateRunning)

	info, err := c.GetSandbox(ctx, sb.ID)
	if err != nil || info.ID != sb.ID {
		t.Fatalf("get: %v %+v", err, info)
	}
	t.Logf("get: %s extensions=%v", info.Status.State, keys(info.Extensions))

	list, err := c.ListSandboxes(ctx, opensandbox.ListOptions{Metadata: map[string]string{"sdk": "go"}})
	if err != nil || len(list.Items) == 0 {
		t.Fatalf("list: %v %+v", err, list)
	}
	t.Logf("list: %d item(s)", len(list.Items))

	v := "contract"
	if _, err := c.PatchSandboxMetadata(ctx, sb.ID, opensandbox.MetadataPatch{"phase": &v}); err != nil {
		t.Fatalf("patch metadata: %v", err)
	}

	ep, err := c.GetEndpoint(ctx, sb.ID, 44772, nil)
	if err != nil || ep.Endpoint == "" || len(ep.Headers) == 0 {
		t.Fatalf("endpoint: %v %+v", err, ep)
	}
	t.Logf("endpoint: %s", ep.Endpoint)

	renewed, err := c.RenewExpiration(ctx, sb.ID, time.Now().Add(45*time.Minute))
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	t.Logf("renew: %v", renewed.ExpiresAt)

	snap, err := c.CreateSnapshot(ctx, sb.ID, opensandbox.CreateSnapshotRequest{Name: "sdk-go"})
	if err != nil || snap.ID == "" || snap.SandboxID != sb.ID {
		t.Fatalf("snapshot create: %v %+v", err, snap)
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		got, err := c.GetSnapshot(ctx, snap.ID)
		if err != nil {
			t.Fatalf("snapshot get: %v", err)
		}
		if !real || got.Status.State == opensandbox.SnapshotStateReady {
			t.Logf("snapshot get: %s", got.Status.State)
			break
		}
		if got.Status.State == opensandbox.SnapshotStateFailed || time.Now().After(deadline) {
			t.Fatalf("snapshot: %+v", got.Status)
		}
		time.Sleep(time.Second)
	}
	snaps, err := c.ListSnapshots(ctx, opensandbox.ListSnapshotsOptions{SandboxID: sb.ID})
	if err != nil || len(snaps.Items) == 0 {
		t.Fatalf("snapshot list: %v %+v", err, snaps)
	}

	if err := c.PauseSandbox(ctx, sb.ID); err != nil {
		t.Fatalf("pause: %v", err)
	}
	waitState(sb.ID, opensandbox.StatePaused)
	if err := c.ResumeSandbox(ctx, sb.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	waitState(sb.ID, opensandbox.StateRunning)
	t.Log("pause, resume: ok")

	if err := c.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatalf("snapshot delete: %v", err)
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

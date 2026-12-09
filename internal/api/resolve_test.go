package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/store"
)

func resolveByToken(t *testing.T, h http.Handler, ticket, ip string) (int, []byte) {
	t.Helper()
	b, _ := json.Marshal(resolveTokenRequest{ProxyTicket: ticket, SourceIP: ip})
	req := httptest.NewRequest("POST", "/v1/resolve", bytes.NewReader(b))
	req.Header.Set("OPEN-SANDBOX-API-KEY", resolverKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// runningOn records a Running sandbox with these domains, bound to pod at
// ip, and a warm pod beside it; it returns the sandbox ID.
func runningOn(t *testing.T, st *store.Store, pod, warm, ip string, domains []string) string {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	id := "sbxres" + strings.ReplaceAll(pod, "-", "")
	if _, err := st.InsertSandbox(ctx, &store.Sandbox{ID: id, Client: "a", Runtime: "r1", State: store.Pending,
		Metadata: map[string]string{}, EgressDomains: domains, CreatedAt: now, TransitionAt: now, LastActivityAt: now}, ""); err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimOps(ctx, "test", time.Minute, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var sb *store.Sandbox
	for _, c := range claimed {
		if c.ID == id {
			sb = c
		} else if err := st.ReleaseOp(ctx, c.ID, c.Lease); err != nil {
			t.Fatal(err)
		}
	}
	if sb == nil {
		t.Fatal("the test sandbox was not claimed")
	}
	for _, p := range []*store.Pod{{Name: pod, SandboxID: id, Generation: 1, Phase: "bound"}, {Name: warm, Phase: "ready"}} {
		p.Namespace, p.Runtime, p.Hash, p.CreatedAt = "a", "r1", "h", now
		if err := st.InsertPod(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err := st.PodReady(ctx, p.Name, ip); err != nil {
			t.Fatal(err)
		}
	}
	sb.State, sb.Generation, sb.Pod, sb.Namespace, sb.PodIP = store.Running, 1, pod, "a", ip
	if err := st.SaveOp(ctx, sb, sb.Lease, true); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestResolveByToken: the token of a Running sandbox's pod, from that
// pod's address, resolves to the sandbox and its domains; anything else is
// 404 that does not echo the token.
func TestResolveByToken(t *testing.T) {
	st := testStore(t)
	sfx := strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
	pod, warm, ip := "rt-bound-"+sfx, "rt-warm-"+sfx, "10.9.8.7"
	id := runningOn(t, st, pod, warm, ip, []string{"a.com", "*.b.org"})
	h, keys := newServerWith(t, st, "", engine{live: true})

	code, out := resolveByToken(t, h, keys.Egress(pod), ip)
	var got resolveJSON
	_ = json.Unmarshal(out, &got)
	if code != http.StatusOK || got.SandboxID != id || got.Pod != pod || got.Egress == nil ||
		!slices.Equal(got.Egress.Domains, []string{"a.com", "*.b.org"}) {
		t.Fatalf("HTTP %d %s", code, out)
	}

	_, mac, _ := strings.Cut(keys.Egress(pod), ".")
	for name, tc := range map[string]struct{ ticket, ip string }{
		"warm pod":   {keys.Egress(warm), ip},
		"forged MAC": {"sbe_" + pod + "." + strings.Repeat("0", len(mac)), ip},
		"other pod":  {"sbe_" + warm + "." + mac, ip},
		"wrong IP":   {keys.Egress(pod), "10.9.8.6"},
		"garbage":    {"not-a-token", ip},
	} {
		code, out := resolveByToken(t, h, tc.ticket, tc.ip)
		if code != http.StatusNotFound || bytes.Contains(out, []byte(tc.ticket)) {
			t.Errorf("%s: HTTP %d %s, want 404", name, code, out)
		}
	}

	dead, _ := newServerWith(t, st, "", engine{live: false})
	if code, out := resolveByToken(t, dead, keys.Egress(pod), ip); code != http.StatusNotFound {
		t.Errorf("pod not live: HTTP %d %s, want 404", code, out)
	}

	cur, err := st.GetSandbox(context.Background(), id, "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FailRunning(context.Background(), id, cur.Generation, "LOST", "test"); err != nil {
		t.Fatal(err)
	}
	if code, out := resolveByToken(t, h, keys.Egress(pod), ip); code != http.StatusNotFound {
		t.Errorf("sandbox no longer Running: HTTP %d %s, want 404", code, out)
	}
}

// TestResolveByTokenRequest: a malformed body is 400, and only a resolver
// may ask.
func TestResolveByTokenRequest(t *testing.T) {
	h, keys := newServerWith(t, nil, "", engine{})
	for _, body := range []string{``, `{}`, `{"proxyToken":"sbe_x.y"}`, `{"proxyToken":"sbe_x.y","sourceIp":"nope"}`, `{"proxyToken":"sbe_x.y","sourceIp":"10.0.0.1","x":1}`} {
		req := httptest.NewRequest("POST", "/v1/resolve", strings.NewReader(body))
		req.Header.Set("OPEN-SANDBOX-API-KEY", resolverKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: HTTP %d, want 400", body, rec.Code)
		}
	}
	b, _ := json.Marshal(resolveTokenRequest{ProxyTicket: keys.Egress("p"), SourceIP: "10.0.0.1"})
	req := httptest.NewRequest("POST", "/v1/resolve", bytes.NewReader(b))
	req.Header.Set("OPEN-SANDBOX-API-KEY", clientKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("a non-resolver client: HTTP %d, want 403", rec.Code)
	}
}

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/store"
	"github.com/Comet0322/sandbox-service/internal/store/storetest"
	"github.com/jackc/pgx/v5"
)

const (
	barrierPath = "/v1/fenced/barrier"
	createPath  = "/v1/fenced/sandboxes"
	scopedBody  = `{"metadata":{"owner":"one"}}`
)

type fencedClient struct {
	h                              http.Handler
	key, scope, runtime, term, rev string
}

func fencedServer(t *testing.T, st *store.Store, eng Engine) fencedClient {
	h, _ := serverWithPods(t, st, "    snapshot: {volume: home, include: [.], max_size: 1Gi}\n", eng, nil, func(cfg *config.Config) {
		for _, name := range []string{"a", "f"} {
			cfg.Clients[name].LifecycleScopeKey = "owner"
		}
	})
	return fencedClient{h, clientKey, "one", "r1", "1", "1"}
}

func (c fencedClient) request(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("OPEN-SANDBOX-API-KEY", c.key)
	req.Header.Set("X-Sandbox-Term", c.term)
	req.Header.Set("X-Sandbox-Scope", c.scope)
	req.Header.Set("X-Sandbox-Runtime", c.runtime)
	req.Header.Set("X-Sandbox-Revision", c.rev)
	req.Header.Set("Idempotency-Key", "stable")
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	return rec
}

func checkResponse(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var got errorJSON
	if rec.Code != status || code != "" && (json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Code != code) {
		t.Fatalf("want %d %s, got %d %s", status, code, rec.Code, rec.Body)
	}
}

func (c fencedClient) post(t *testing.T, path, body string, status int, code string) *httptest.ResponseRecorder {
	t.Helper()
	rec := c.request("POST", path, body)
	checkResponse(t, rec, status, code)
	return rec
}

func sandboxBody(t *testing.T, rec *httptest.ResponseRecorder) sandboxJSON {
	t.Helper()
	var sb sandboxJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &sb); err != nil || sb.ID == "" || sb.Extensions["revision"] == "" {
		t.Fatal(rec.Body.String())
	}
	return sb
}

func TestFencedAccess(t *testing.T) {
	st := testStore(t)
	c := fencedServer(t, st, engine{})
	legacy := newServer(t, st, "")
	old := c
	old.h = legacy
	old.post(t, barrierPath, "", 403, "FENCE_DISABLED")
	old.post(t, "/v1/sandboxes", scopedBody, 202, "")
	for _, route := range []string{"POST /sandboxes", "POST /sandboxes/id/pause", "POST /sandboxes/id/resume", "POST /sandboxes/id/renew-expiration", "DELETE /sandboxes/id", "PATCH /sandboxes/id/metadata"} {
		method, path, _ := strings.Cut(route, " ")
		checkResponse(t, c.request(method, "/v1"+path, ""), 403, "FENCE_REQUIRED")
	}
	c.post(t, createPath, scopedBody, 412, "STALE_TERM")
	c.post(t, barrierPath, "", 204, "")
	c.post(t, barrierPath, "", 204, "")
	c.post(t, createPath, "{}", 400, "INVALID_REQUEST")
	sb := sandboxBody(t, c.post(t, createPath, scopedBody, 202, ""))
	path := createPath + "/" + sb.ID
	checkResponse(t, c.request("GET", "/v1/sandboxes/"+sb.ID, ""), 200, "")
	checkResponse(t, c.request("PATCH", path+"/metadata", `{"owner":null}`), 400, "INVALID_REQUEST")
	checkResponse(t, c.request("PATCH", path+"/metadata", `{"label":"ok"}`), 200, "")
	// Another client and scope can advance their own terms and reuse the key.
	other := c
	other.key = overrideKey
	other.term = "8"
	other.post(t, barrierPath, "", 204, "")
	checkResponse(t, other.request("DELETE", path, ""), 404, "NOT_FOUND")
	if sandboxBody(t, other.post(t, createPath, scopedBody, 202, "")).ID == sb.ID {
		t.Fatal("shared create key")
	}
	other = c
	other.scope = "two"
	other.post(t, barrierPath, "", 204, "")
	checkResponse(t, other.request("PATCH", path+"/metadata", "{}"), 404, "NOT_FOUND")
	other.post(t, path+"/invalidate", "", 404, "NOT_FOUND")
	other.runtime = "r2"
	other.post(t, path+"/resume", "", 403, "FORBIDDEN")
	other = c
	other.rev = "0"
	other.post(t, path+"/pause", "", 400, "INVALID_REQUEST")
	other.term = "-1"
	other.post(t, barrierPath, "", 400, "INVALID_REQUEST")
	c.post(t, path+"/invalidate", "", 204, "")
	newer := c
	newer.term = "2"
	newer.post(t, barrierPath, "", 204, "")
	c.post(t, barrierPath, "", 412, "STALE_TERM")
	for _, route := range []string{"POST /resume", "POST /pause", "POST /invalidate", "DELETE ", "PATCH /metadata", "POST /renew-expiration"} {
		method, suffix, _ := strings.Cut(route, " ")
		checkResponse(t, c.request(method, path+suffix, `{"expiresAt":"`+ts(time.Now().Add(time.Hour))+`"}`), 412, "STALE_TERM")
	}
	// A delayed renew and a stale engine save cannot shorten the newest expiry.
	ops, err := st.ClaimOps(t.Context(), "engine", time.Minute, 10)
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	for _, at := range []time.Time{until, until.Add(-time.Hour)} {
		rec := newer.post(t, path+"/renew-expiration", `{"expiresAt":"`+ts(at)+`"}`, 200, "")
		if !strings.Contains(rec.Body.String(), ts(until)) {
			t.Fatal(rec.Body)
		}
	}
	for _, op := range ops {
		if err := st.SaveOp(t.Context(), op, op.Lease, true); err != nil {
			t.Fatal(err)
		}
	}
	row, err := st.GetSandbox(t.Context(), sb.ID, "a")
	if err != nil || !row.ExpiresAt.Equal(until) {
		t.Fatal(row, err)
	}
	checkResponse(t, newer.request("DELETE", path, ""), 204, "")
}

type blockedHealth struct {
	engine
	seen             atomic.Bool
	entered, release chan struct{}
}

func (b *blockedHealth) RuntimeUnhealthy(*config.Runtime) string {
	if !b.seen.Swap(true) {
		close(b.entered)
		<-b.release
	}
	return ""
}

func holdRequest(t *testing.T, c fencedClient, b *blockedHealth, path, body string) func() *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- c.request("POST", path, body) }()
	release := func() {
		select {
		case <-b.release:
		default:
			close(b.release)
		}
	}
	t.Cleanup(release)
	select {
	case <-b.entered:
	case r := <-done:
		t.Fatalf("request finished before health check: %d %s", r.Code, r.Body)
	case <-time.After(5 * time.Second):
		t.Fatal("health check not reached")
	}
	return func() *httptest.ResponseRecorder { release(); return <-done }
}

func TestFencedDelivery(t *testing.T) {
	for _, scenario := range []string{"create-takeover", "resume-takeover", "resume-invalidate", "resume-cycle"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			st := testStore(t)
			b := &blockedHealth{entered: make(chan struct{}), release: make(chan struct{})}
			c := fencedServer(t, st, b)
			c.post(t, barrierPath, "", 204, "")
			if scenario == "create-takeover" {
				finish := holdRequest(t, c, b, createPath, scopedBody)
				c.term = "2"
				c.post(t, barrierPath, "", 204, "")
				c.post(t, createPath, scopedBody, 202, "")
				checkResponse(t, finish(), 412, "STALE_TERM")
				return
			}
			seed := &store.Sandbox{ID: "held", Client: "a", Runtime: "r1", State: store.Paused, Metadata: map[string]string{"owner": "one"}, CreatedAt: time.Now()}
			if _, err := st.InsertSandbox(ctx, seed, ""); err != nil {
				t.Fatal(err)
			}
			path := createPath + "/held"
			finish := holdRequest(t, c, b, path+"/resume", "")
			code := "STALE_REVISION"
			switch scenario {
			case "resume-takeover":
				c.term = "2"
				c.post(t, barrierPath, "", 204, "")
				code = "STALE_TERM"
			case "resume-invalidate":
				c.post(t, path+"/invalidate", "", 204, "")
				c.post(t, path+"/invalidate", "", 412, code)
			case "resume-cycle":
				c.post(t, path+"/resume", "", 202, "")
				completeOp(t, st, store.Running, true)
				c.rev = "3"
				c.post(t, path+"/pause", "", 202, "")
				completeOp(t, st, store.Paused, false)
			}
			c.post(t, createPath, scopedBody, 202, "")
			checkResponse(t, finish(), 412, code)
			_, n, err := st.ListSandboxes(ctx, "a", []string{store.Pending, store.Resuming, store.Running}, nil, 1, 100)
			if err != nil || n != 1 {
				t.Fatal("live rows", n, err)
			}
		})
	}
}

func completeOp(t *testing.T, st *store.Store, state string, advance bool) {
	t.Helper()
	ops, err := st.ClaimOps(t.Context(), "engine", time.Minute, 1)
	if err != nil || len(ops) != 1 {
		t.Fatal(ops, err)
	}
	sb := ops[0]
	sb.State = state
	if advance {
		sb.Generation++
	}
	if err := st.SaveOp(t.Context(), sb, sb.Lease, true); err != nil {
		t.Fatal(err)
	}
}

func TestFencedABA(t *testing.T) {
	for _, action := range []string{"pause", "resume"} {
		t.Run(action, func(t *testing.T) {
			st := testStore(t)
			c := fencedServer(t, st, engine{})
			c.post(t, barrierPath, "", 204, "")
			source := store.Running
			if action == "resume" {
				source = store.Paused
			}
			if _, err := st.InsertSandbox(t.Context(), &store.Sandbox{ID: "held", Client: "a", Runtime: "r1", State: source, Metadata: map[string]string{"owner": "one"}, CreatedAt: time.Now()}, ""); err != nil {
				t.Fatal(err)
			}
			path := createPath + "/held/" + action
			c.post(t, path, "", 202, "")
			completeOp(t, st, source, false)
			c.post(t, path, "", 412, "STALE_REVISION")
			sb := sandboxBody(t, c.request("GET", "/v1/sandboxes/held", ""))
			if sb.Extensions["generation"] != "0" || sb.Extensions["revision"] != "3" {
				t.Fatal(sb)
			}
			c.rev = sb.Extensions["revision"]
			c.post(t, path, "", 202, "")
			if action == "pause" {
				completeOp(t, st, store.Paused, false)
				fresh := c
				fresh.rev = "5"
				fresh.post(t, createPath+"/held/resume", "", 202, "")
				completeOp(t, st, store.Running, true)
				c.post(t, path, "", 412, "STALE_REVISION")
			}
		})
	}
}

func TestFencedCreateRetention(t *testing.T) {
	ctx := t.Context()
	url := storetest.DB(t, "retention")
	st, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	b := &blockedHealth{entered: make(chan struct{}), release: make(chan struct{})}
	c := fencedServer(t, st, b)
	c.post(t, barrierPath, "", 204, "")
	finish := holdRequest(t, c, b, createPath, scopedBody)
	results := make(chan *httptest.ResponseRecorder, 8)
	for range cap(results) {
		go func() { results <- c.request("POST", createPath, scopedBody) }()
	}
	var id string
	for range cap(results) {
		r := <-results
		checkResponse(t, r, 202, "")
		sb := sandboxBody(t, r)
		if id != "" && id != sb.ID {
			t.Fatal("duplicate create")
		}
		id = sb.ID
	}
	if _, err := db.Exec(ctx, `UPDATE sandboxes SET created_at=now()-interval '25 hours';
 UPDATE idempotency SET created_at=now()-interval '25 hours'`); err != nil {
		t.Fatal(err)
	}
	if err := st.PurgeEnded(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sandboxBody(t, c.post(t, createPath, scopedBody, 202, "")).ID != id {
		t.Fatal("lost key after cleanup")
	}
	if _, err := db.Exec(ctx, `UPDATE sandboxes SET state='Terminated',ended_at=now()-interval '25 hours'`); err != nil {
		t.Fatal(err)
	}
	c.post(t, createPath, scopedBody, 410, "CREATE_GONE")
	if err := st.PurgeEnded(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	checkResponse(t, finish(), 410, "CREATE_GONE")
	c.term = "2"
	c.post(t, barrierPath, "", 204, "")
	c.post(t, createPath, scopedBody, 410, "CREATE_GONE")
	var n int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM sandboxes").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

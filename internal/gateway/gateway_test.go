package gateway

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/api"
	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/metrics"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestParseRoute(t *testing.T) {
	cases := []struct {
		path, header string
		want         route
		ok           bool
	}{
		{"/sandboxes/sbxabc/port/44772/command", "", route{"sbxabc", 44772, "/command"}, true},
		{"/sandboxes/sbxabc/port/3000", "", route{"sbxabc", 3000, "/"}, true},
		{"/sbxabc/3000/a/b", "", route{"sbxabc", 3000, "/a/b"}, true},
		{"/ping", "sbx-with-dash-44772", route{"sbx-with-dash", 44772, "/ping"}, true},
		{"/nothing", "", route{}, false},
		{"/sandboxes/x/port/notaport/a", "", route{}, false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", c.path, nil)
		if c.header != "" {
			r.Header.Set(IngressHeader, c.header)
		}
		got, ok := parseRoute(r)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%s %s: got %+v %v, want %+v %v", c.path, c.header, got, ok, c.want, c.ok)
		}
	}
}

func TestFencedWake(t *testing.T) {
	g := New(&config.Config{Clients: map[string]*config.Client{"a": {LifecycleScopeKey: "owner"}}}, nil, nil, nil, metrics.New(), nil)
	sb := &store.Sandbox{ID: "paused", Client: "a", State: store.Paused, IdlePolicy: &store.IdlePolicy{}}
	w := httptest.NewRecorder()
	if _, ok := g.wake(w, httptest.NewRequest("GET", "/", nil), sb); ok || w.Code != 503 {
		t.Fatalf("unexpected wake: %d", w.Code)
	}
}

type recordingTransport struct{ hosts []string }

func (tr *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tr.hosts = append(tr.hosts, r.URL.Host)
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody}, nil
}

func TestRoutable(t *testing.T) {
	for _, ip := range []string{"", "bad", "localhost", "127.0.0.1", "0.0.0.0", "::", "::1", "::ffff:127.0.0.1", "169.254.1.1", "224.0.0.1", "fe80::1%eth0", "fd00::1%zone"} {
		if routable(ip) {
			t.Errorf("accepted %q", ip)
		}
	}
}

func TestGatewayRetiringAddress(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, storetest.DB(t, "route"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	keys, err := secret.New(bytes.Repeat([]byte("m"), 32), bytes.Repeat([]byte("p"), 32))
	if err != nil {
		t.Fatal(err)
	}
	rts := runtimes.Fixed(&config.RuntimeSet{Runtimes: map[string]*config.Runtime{"r": {ExecdSpec: config.Execd{Port: 44772}}}})
	for i, tc := range []struct {
		wake bool
		ip   string
		want int
	}{
		{false, "", 503}, {false, "localhost", 503}, {false, "10.1.2.3", 200},
		{true, "", 503}, {true, "::1", 503}, {true, "fd00::10", 200},
	} {
		id := "sbx" + strconv.Itoa(i)
		sb := &store.Sandbox{ID: id, Client: "a", Runtime: "r", State: store.Resuming, CreatedAt: time.Now()}
		if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
			t.Fatal(err)
		}
		ops, err := st.ClaimOps(ctx, "test", time.Minute, 1)
		if err != nil || len(ops) != 1 {
			t.Fatal(err)
		}
		run := func() {
			sb.State, sb.Pod, sb.PodIP = store.Running, "pod", tc.ip
			if err := st.SaveOp(ctx, sb, ops[0].Lease, true); err != nil {
				t.Fatal(err)
			}
		}
		g := New(&config.Config{}, rts, st, keys, metrics.New(), nil)
		tr := &recordingTransport{}
		g.tr = tr
		req := httptest.NewRequest("GET", "/"+id+"/44772/ping", nil).WithContext(ctx)
		req.Header.Set(api.RouteTicketHeader, keys.Route("a", id, 44772))
		w := httptest.NewRecorder()
		if tc.wake {
			done := make(chan struct{})
			go func() { defer close(done); g.ServeHTTP(w, req) }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				g.mu.Lock()
				parked := g.parked[id] > 0
				g.mu.Unlock()
				if parked {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("request did not park")
				}
				time.Sleep(time.Millisecond)
			}
			run()
			<-done
		} else {
			run()
			g.ServeHTTP(w, req)
		}
		if w.Code != tc.want {
			t.Fatalf("%+v: %d %s", tc, w.Code, w.Body)
		}
		if tc.want == 503 {
			if len(tr.hosts) != 0 || len(g.activity) != 0 {
				t.Fatalf("%+v forwarded or recorded activity", tc)
			}
		} else if len(tr.hosts) != 1 || tr.hosts[0] != net.JoinHostPort(tc.ip, "44772") || g.activity[id].IsZero() {
			t.Fatalf("%+v: hosts %v", tc, tr.hosts)
		}
	}
}

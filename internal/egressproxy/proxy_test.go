package egressproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAllowed(t *testing.T) {
	domains := []string{"example.com", "*.github.com", "API.Mixed.ORG."}
	for _, c := range []struct {
		host string
		want bool
	}{
		{"example.com", true},
		{"EXAMPLE.com.", true},
		{"www.example.com", false},
		{"notexample.com", false},
		{"github.com", false},
		{"api.github.com", true},
		{"a.b.c.github.com", true},
		{"API.GITHUB.COM.", true},
		{"evilgithub.com", false},
		{"github.com.evil.io", false},
		{"api.mixed.org", true},
		{"", false},
	} {
		if got := Allowed(domains, c.host); got != c.want {
			t.Errorf("Allowed(%q) = %v, want %v", c.host, got, c.want)
		}
	}
	if Allowed([]string{"*."}, "x.com") || Allowed(nil, "example.com") {
		t.Error("an empty wildcard or an empty list allowed a host")
	}
}

// fakeService is the service's POST /v1/resolve: one token, valid from one
// address, and a count of calls.
type fakeService struct {
	ticket, ip string
	domains    []string
	calls      atomic.Int32
	mu         sync.Mutex
	revoked    bool
}

func (f *fakeService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	if r.Method != http.MethodPost || r.Header.Get("OPEN-SANDBOX-API-KEY") != "resolver-key" {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	var req struct {
		ProxyTicket string `json:"proxyToken"`
		SourceIP    string `json:"sourceIp"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	revoked := f.revoked
	f.mu.Unlock()
	if revoked || req.ProxyTicket != f.ticket || req.SourceIP != f.ip {
		http.Error(w, `{"code":"NOT_FOUND"}`, http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"sandboxId": "sbx-1", "generation": 2, "pod": "dev-1",
		"egress": map[string]any{"domains": f.domains}})
}

type env struct {
	addr string // the proxy, over TCP
	svc  *fakeService
	logs *bytes.Buffer
	now  *atomic.Int64
	mu   *sync.Mutex
}

// start serves a proxy on loopback. Lookups map names to addresses;
// blocked replaces DefaultBlocked so that a loopback upstream is reachable.
func start(t *testing.T, lookups map[string][]string, blocked []netip.Prefix, ports []int) *env {
	t.Helper()
	svc := &fakeService{ticket: "sbe_dev-1.mac", ip: "127.0.0.1", domains: []string{"allowed.test", "*.wild.test", "private.test", "mixed.test"}}
	hs := httptest.NewServer(svc)
	t.Cleanup(hs.Close)
	logs := &bytes.Buffer{}
	var mu sync.Mutex
	now := &atomic.Int64{}
	now.Store(time.Unix(1000, 0).UnixNano())
	p := New(Config{
		Resolver: &ServiceResolver{URL: hs.URL + "/v1/resolve", Key: "resolver-key", Client: hs.Client()},
		Log:      slog.New(slog.NewJSONHandler(lockedWriter{&mu, logs}, nil)),
		Blocked:  blocked,
		Ports:    ports,
		Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			var out []netip.Addr
			for _, s := range lookups[host] {
				out = append(out, netip.MustParseAddr(s))
			}
			if out == nil {
				return nil, fmt.Errorf("no such host")
			}
			return out, nil
		},
		Now: func() time.Time { return time.Unix(0, now.Load()) },
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer("", p)
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return &env{addr: ln.Addr().String(), svc: svc, logs: logs, now: now, mu: &mu}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

func (e *env) logBuf() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.logs.String()
}

func basic(ticket string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("sandbox:"+ticket))
}

// connect sends a raw CONNECT and returns the status code and the open
// connection (for a tunnel).
func connect(t *testing.T, proxy, target, auth string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxy, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if auth != "" {
		req += "Proxy-Authorization: " + auth + "\r\n"
	}
	fmt.Fprint(c, req+"\r\n")
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
	}
	return resp.StatusCode, c, br
}

func loopbackOpen() []netip.Prefix { return mustPrefixes("10.0.0.0/8") }

func TestAuth407(t *testing.T) {
	e := start(t, map[string][]string{"allowed.test": {"127.0.0.1"}}, loopbackOpen(), []int{443})
	for name, auth := range map[string]string{
		"missing":     "",
		"not basic":   "Bearer " + e.svc.ticket,
		"bad base64":  "Basic !!!",
		"no password": basic(""),
		"wrong token": basic("sbe_dev-2.mac"),
	} {
		t.Run(name, func(t *testing.T) {
			code, _, _ := connect(t, e.addr, "allowed.test:443", auth)
			if code != http.StatusProxyAuthRequired {
				t.Fatalf("got %d, want 407", code)
			}
		})
	}
	// The right token from another address: the service says 404, so 407.
	e.svc.ip = "10.9.9.9"
	if code, _, _ := connect(t, e.addr, "allowed.test:443", basic(e.svc.ticket)); code != http.StatusProxyAuthRequired {
		t.Fatalf("token from another address: got %d, want 407", code)
	}
	if strings.Contains(e.logBuf(), "sbe_") {
		t.Fatalf("a token is in the logs: %s", e.logs)
	}
}

func TestTunnelAllowedAndDenied(t *testing.T) {
	// An echo upstream behind CONNECT.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	_, upPort, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	fmt.Sscan(upPort, &port)
	e := start(t, map[string][]string{
		"allowed.test": {"127.0.0.1"}, "deep.a.wild.test": {"127.0.0.1"}, "other.test": {"127.0.0.1"},
		"private.test": {"10.1.2.3"}, "mixed.test": {"127.0.0.1", "10.1.2.3"},
	}, loopbackOpen(), []int{port})
	tok := basic(e.svc.ticket)

	for _, target := range []string{"allowed.test", "deep.a.wild.test", "ALLOWED.test."} {
		code, c, br := connect(t, e.addr, net.JoinHostPort(target, upPort), tok)
		if code != http.StatusOK {
			t.Fatalf("%s: got %d, want 200", target, code)
		}
		fmt.Fprint(c, "ping\n")
		line, err := br.ReadString('\n')
		if err != nil || line != "ping\n" {
			t.Fatalf("%s: tunnel echoed %q, %v", target, line, err)
		}
		c.Close() // the decision is logged when the tunnel ends
	}
	for target, want := range map[string]string{
		"other.test:" + upPort:   "not in the sandbox's network policy",
		"wild.test:" + upPort:    "not in the sandbox's network policy",
		"private.test:" + upPort: "private or cluster address",
		"mixed.test:" + upPort:   "private or cluster address",
		"127.0.0.1:" + upPort:    "IP address",
		"[::1]:" + upPort:        "IP address",
		"allowed.test:22":        "port 22 is not allowed",
	} {
		c, err := net.Dial("tcp", e.addr)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", target, target, tok)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		c.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), want) {
			t.Errorf("%s: got %d %q, want 403 with %q", target, resp.StatusCode, body, want)
		}
	}
	var logs string
	for i := 0; i < 50 && !strings.Contains(logs, `"decision":"allow"`); i++ {
		time.Sleep(20 * time.Millisecond)
		logs = e.logBuf()
	}
	if !strings.Contains(logs, `"sandbox":"sbx-1"`) || !strings.Contains(logs, `"decision":"allow"`) ||
		!strings.Contains(logs, `"decision":"deny"`) || strings.Contains(logs, "sbe_") {
		t.Fatalf("logs lack sandbox or decisions, or carry a token:\n%s", logs)
	}
}

func TestDefaultBlocked(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.96.0.1", "10.244.1.5", "172.18.0.2", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.1", "::1", "fe80::1", "fd00::1", "::ffff:10.0.0.1", "64:ff9b::a00:1"} {
		if !blocked(DefaultBlocked, netip.MustParseAddr(s)) {
			t.Errorf("%s is not blocked", s)
		}
	}
	for _, s := range []string{"93.184.215.14", "140.82.112.5", "2606:2800:21f:cb07:6820:80da:af6b:8b2c"} {
		if blocked(DefaultBlocked, netip.MustParseAddr(s)) {
			t.Errorf("%s is blocked", s)
		}
	}
}

func TestPlainHTTPForward(t *testing.T) {
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("X-Up", "yes")
		fmt.Fprintf(w, "hello %s %s", r.Method, r.URL.RequestURI())
	}))
	defer up.Close()
	_, upPort, _ := net.SplitHostPort(strings.TrimPrefix(up.URL, "http://"))
	var port int
	fmt.Sscan(upPort, &port)
	e := start(t, map[string][]string{"allowed.test": {"127.0.0.1"}, "other.test": {"127.0.0.1"}}, loopbackOpen(), []int{port})

	pu, _ := url.Parse("http://sandbox:" + e.svc.ticket + "@" + e.addr)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 10 * time.Second}
	resp, err := client.Get("http://allowed.test:" + upPort + "/path?q=1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello GET /path?q=1" || resp.Header.Get("X-Up") != "yes" {
		t.Fatalf("got %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if got.Get("Proxy-Authorization") != "" {
		t.Fatal("the upstream saw the proxy credentials")
	}
	resp, err = client.Get("http://other.test:" + upPort + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("other.test: got %d, want 403", resp.StatusCode)
	}
	// Without credentials: 407.
	noauth := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: e.addr})}}
	resp, err = noauth.Get("http://allowed.test:" + upPort + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("no credentials: got %d, want 407", resp.StatusCode)
	}
}

func TestCacheExpiry(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, upPort, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	fmt.Sscan(upPort, &port)
	e := start(t, map[string][]string{"allowed.test": {"127.0.0.1"}}, loopbackOpen(), []int{port})
	target := "allowed.test:" + upPort
	tok := basic(e.svc.ticket)
	step := func(d time.Duration) { e.now.Add(int64(d)) }

	if code, _, _ := connect(t, e.addr, target, tok); code != 200 {
		t.Fatalf("got %d", code)
	}
	// The sandbox is paused: within 5 s the cached grant still works, after it not.
	e.svc.mu.Lock()
	e.svc.revoked = true
	e.svc.mu.Unlock()
	step(4 * time.Second)
	if code, _, _ := connect(t, e.addr, target, tok); code != 200 || e.svc.calls.Load() != 1 {
		t.Fatalf("within the TTL: got %d after %d calls", code, e.svc.calls.Load())
	}
	step(2 * time.Second)
	if code, _, _ := connect(t, e.addr, target, tok); code != 407 || e.svc.calls.Load() != 2 {
		t.Fatalf("after the TTL: got %d after %d calls", code, e.svc.calls.Load())
	}
	// A negative answer is kept 1 s.
	e.svc.mu.Lock()
	e.svc.revoked = false
	e.svc.mu.Unlock()
	step(500 * time.Millisecond)
	if code, _, _ := connect(t, e.addr, target, tok); code != 407 || e.svc.calls.Load() != 2 {
		t.Fatalf("within the negative TTL: got %d after %d calls", code, e.svc.calls.Load())
	}
	step(600 * time.Millisecond)
	if code, _, _ := connect(t, e.addr, target, tok); code != 200 || e.svc.calls.Load() != 3 {
		t.Fatalf("after the negative TTL: got %d after %d calls", code, e.svc.calls.Load())
	}
}

func TestResolverDownIs503(t *testing.T) {
	p := New(Config{Resolver: &ServiceResolver{URL: "http://127.0.0.1:1/v1/resolve", Key: "k", Client: &http.Client{Timeout: time.Second}}})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv := NewServer("", p)
	go srv.Serve(ln)
	defer srv.Close()
	if code, _, _ := connect(t, ln.Addr().String(), "example.com:443", basic("sbe_x.y")); code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", code)
	}
}

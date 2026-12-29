// Package gateway forwards clients to a sandbox's execd and declared ports.
// A request names its sandbox and port by path (/sandboxes/<id>/port/<port>/...,
// OpenSandbox's endpoint form, or /<id>/<port>/...) or by the header
// OpenSandbox-Ingress-To: <id>-<port>, and carries the route token the
// lifecycle API returned with the endpoint. The gateway adds execd's token,
// records activity, renews on access, and wakes paused sandboxes.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Comet0322/sandbox-service/internal/api"
	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/execd"
	"github.com/Comet0322/sandbox-service/internal/metrics"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

const (
	IngressHeader = "OpenSandbox-Ingress-To"
	WakeHeader    = "OpenSandbox-Wake"
	// cacheTTL keeps a sandbox's renewal policy for the activity flush; it
	// is never used to route.
	cacheTTL         = 2 * time.Second
	wakeWait         = 90 * time.Second
	parkPerSandbox   = 64
	parkPerReplica   = 1024
	activityInterval = 5 * time.Second
)

type Gateway struct {
	cfg  *config.Config
	rts  *runtimes.Source
	st   *store.Store
	keys *secret.Keys
	m    *metrics.Metrics
	log  *slog.Logger
	tr   http.RoundTripper

	mu       sync.Mutex
	cache    map[string]cached
	activity map[string]time.Time
	parked   map[string]int
	parkedN  int
}

type cached struct {
	sb *store.Sandbox
	at time.Time
}

// New makes the gateway; the runtimes' ports and execd come from rts.
func New(cfg *config.Config, rts *runtimes.Source, st *store.Store, keys *secret.Keys, m *metrics.Metrics, log *slog.Logger) *Gateway {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &Gateway{cfg: cfg, rts: rts, st: st, keys: keys, m: m, log: log, tr: tr,
		cache: map[string]cached{}, activity: map[string]time.Time{}, parked: map[string]int{}}
}

// Run flushes activity until ctx ends.
func (g *Gateway) Run(ctx context.Context) {
	t := time.NewTicker(activityInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			g.flush(context.Background())
			return
		case <-t.C:
			g.flush(ctx)
		}
	}
}

func (g *Gateway) flush(ctx context.Context) {
	g.mu.Lock()
	act := g.activity
	g.activity = map[string]time.Time{}
	renew := map[string]time.Time{}
	for id, t := range act {
		if c, ok := g.cache[id]; ok && c.sb.RenewalPolicy != nil {
			renew[id] = t.Add(time.Duration(c.sb.RenewalPolicy.ExtendSeconds) * time.Second)
		}
	}
	g.mu.Unlock()
	if err := g.st.RecordActivity(ctx, act); err != nil {
		g.log.Warn("record activity", "error", err.Error())
	}
	for id, until := range renew {
		_ = g.st.Renew(ctx, id, until)
	}
}

type route struct {
	sandbox string
	port    int
	path    string
}

// parseRoute finds the sandbox, port and remaining path of a request.
func parseRoute(r *http.Request) (route, bool) {
	if h := r.Header.Get(IngressHeader); h != "" {
		i := strings.LastIndex(h, "-")
		if i <= 0 {
			return route{}, false
		}
		port, err := strconv.Atoi(h[i+1:])
		if err != nil {
			return route{}, false
		}
		return route{sandbox: h[:i], port: port, path: r.URL.Path}, true
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(p, "/", 5)
	if len(parts) >= 4 && parts[0] == "sandboxes" && parts[2] == "port" {
		port, err := strconv.Atoi(parts[3])
		if err != nil {
			return route{}, false
		}
		rest := "/"
		if len(parts) == 5 {
			rest += parts[4]
		}
		return route{sandbox: parts[1], port: port, path: rest}, true
	}
	parts = strings.SplitN(p, "/", 3)
	if len(parts) >= 2 {
		port, err := strconv.Atoi(parts[1])
		if err != nil {
			return route{}, false
		}
		rest := "/"
		if len(parts) == 3 {
			rest += parts[2]
		}
		return route{sandbox: parts[0], port: port, path: rest}, true
	}
	return route{}, false
}

func fail(w http.ResponseWriter, code int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": kind, "message": msg})
}

func (g *Gateway) sandbox(ctx context.Context, id string, fresh bool) (*store.Sandbox, error) {
	g.mu.Lock()
	c, ok := g.cache[id]
	g.mu.Unlock()
	if ok && !fresh && time.Since(c.at) < cacheTTL {
		return c.sb, nil
	}
	sb, err := g.st.GetSandbox(ctx, id, "")
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.cache[id] = cached{sb: sb, at: time.Now()}
	if len(g.cache) > 10000 {
		for k, v := range g.cache {
			if time.Since(v.at) > cacheTTL {
				delete(g.cache, k)
			}
		}
	}
	g.mu.Unlock()
	return sb, nil
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	rt, ok := parseRoute(r)
	if !ok {
		g.m.Request("bad_route")
		fail(w, http.StatusNotFound, "NOT_FOUND", "no sandbox route in the request")
		return
	}
	client, sid, port, err := g.keys.ParseRoute(r.Header.Get(api.RouteTicketHeader))
	if err != nil || sid != rt.sandbox || port != rt.port {
		g.m.Request("unauthorized")
		fail(w, http.StatusUnauthorized, "UNAUTHORIZED", "a valid "+api.RouteTicketHeader+" for this sandbox and port is required")
		return
	}
	// Always read the sandbox afresh: a pod deleted by a pause can have its
	// IP given to another sandbox's pod within moments, and a cached address
	// would forward there.
	sb, err := g.sandbox(r.Context(), rt.sandbox, true)
	if errors.Is(err, store.ErrNotFound) || (err == nil && sb.Client != client) {
		g.m.Request("not_found")
		fail(w, http.StatusNotFound, "NOT_FOUND", "sandbox not found")
		return
	}
	if err != nil {
		g.m.Request("error")
		fail(w, http.StatusBadGateway, "UNAVAILABLE", "the sandbox record cannot be read")
		return
	}
	runtime := g.rts.Get(sb.Runtime)
	if runtime == nil || !runtime.HasPort(rt.port, runtime.ExecdSpec.Port) {
		g.m.Request("not_found")
		fail(w, http.StatusNotFound, "NOT_FOUND", "port not open")
		return
	}
	parked := sb.State != store.Running
	switch sb.State {
	case store.Running:
	case store.Pausing:
		// Never forward into a pause: its processes may be stopped and a
		// write now would be lost with the pod. An automatic pause gives
		// way to traffic before the stop: record it now; the request waits
		// for Running again, or for the pause and then a wake if allowed.
		if sb.AutoPause && routable(sb.PodIP) {
			_ = g.st.RecordActivity(r.Context(), map[string]time.Time{sb.ID: time.Now()})
		}
		if sb, ok = g.wake(w, r, sb); !ok {
			return
		}
	case store.Paused, store.Resuming:
		if sb, ok = g.wake(w, r, sb); !ok {
			return
		}
	case store.Pending:
		g.m.Request("pending")
		w.Header().Set("Retry-After", "1")
		fail(w, http.StatusServiceUnavailable, "NOT_READY", "the sandbox is starting")
		return
	default:
		g.m.Request("gone")
		fail(w, http.StatusNotFound, "NOT_FOUND", "the sandbox is "+sb.State)
		return
	}
	// Both direct and parked requests can observe Running during Pod
	// retirement. Never pass an empty host to the transport or renew it.
	if !routable(sb.PodIP) {
		if parked {
			g.m.Wake("rejected")
		}
		g.m.Request("pending")
		fail(w, http.StatusServiceUnavailable, "NOT_READY", "the sandbox has no routable address")
		return
	}
	if parked {
		g.m.Wake("served")
	}
	g.mu.Lock()
	g.activity[sb.ID] = time.Now()
	g.mu.Unlock()
	g.forward(w, r, sb, rt)
}

func routable(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsGlobalUnicast()
}

// wake resumes a paused sandbox for a request and parks the request until it
// runs, within bounds. ok false means a response was written.
func (g *Gateway) wake(w http.ResponseWriter, r *http.Request, sb *store.Sandbox) (*store.Sandbox, bool) {
	// A sandbox already resuming is waited for; a paused one is woken only
	// when its idle policy allows it.
	cl := g.cfg.Clients[sb.Client]
	canWake := func(cur *store.Sandbox) bool {
		return cl != nil && cl.LifecycleScopeKey == "" && cur.IdlePolicy.Wakes()
	}
	if sb.State == store.Paused && !canWake(sb) {
		g.m.Wake("refused")
		fail(w, http.StatusServiceUnavailable, "PAUSED", "the sandbox is paused; resume it through the lifecycle API")
		return nil, false
	}
	g.mu.Lock()
	if g.parked[sb.ID] >= parkPerSandbox || g.parkedN >= parkPerReplica {
		g.mu.Unlock()
		g.m.Wake("rejected")
		w.Header().Set("Retry-After", "5")
		w.Header().Set(WakeHeader, "expired")
		fail(w, http.StatusServiceUnavailable, "WAKING", "too many requests are waiting for the sandbox to wake")
		return nil, false
	}
	g.parked[sb.ID]++
	g.parkedN++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.parked[sb.ID]--
		if g.parked[sb.ID] == 0 {
			delete(g.parked, sb.ID)
		}
		g.parkedN--
		g.mu.Unlock()
	}()
	var asked time.Time // when this request asked for a resume
	resume := func() {
		if err := api.Resume(r.Context(), g.st, sb.ID, ""); err != nil {
			g.log.Warn("wake failed", "sandbox", sb.ID, "error", err.Error())
			return
		}
		if asked.IsZero() {
			asked = time.Now()
			g.log.Info("wake on access", "audit", true, "sandbox", sb.ID)
		}
	}
	if sb.State == store.Paused {
		resume()
	}
	deadline := time.NewTimer(wakeWait)
	defer deadline.Stop()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return nil, false
		case <-deadline.C:
			g.m.Wake("rejected")
			w.Header().Set("Retry-After", "5")
			w.Header().Set(WakeHeader, "expired")
			fail(w, http.StatusServiceUnavailable, "WAKING", "the sandbox did not wake in time; retry")
			return nil, false
		case <-tick.C:
		}
		cur, err := g.sandbox(r.Context(), sb.ID, true)
		if err != nil {
			continue
		}
		switch cur.State {
		case store.Running:
			return cur, true
		case store.Paused:
			if !asked.IsZero() && cur.Reason != "" && cur.TransitionAt.After(asked) {
				// The resume this request asked for was given up.
				g.m.Wake("rejected")
				w.Header().Set(WakeHeader, "expired")
				fail(w, http.StatusServiceUnavailable, "WAKE_FAILED", "the sandbox could not wake: "+cur.Message)
				return nil, false
			}
			if !canWake(cur) {
				g.m.Wake("refused")
				fail(w, http.StatusServiceUnavailable, "PAUSED", "the sandbox is paused; resume it through the lifecycle API")
				return nil, false
			}
			resume()
		case store.Resuming, store.Pausing:
		default:
			g.m.Wake("rejected")
			fail(w, http.StatusNotFound, "NOT_FOUND", "the sandbox is "+cur.State)
			return nil, false
		}
	}
}

func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, sb *store.Sandbox, rt route) {
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(sb.PodIP, strconv.Itoa(rt.port))}
	execdPort := false
	if r := g.rts.Get(sb.Runtime); r != nil {
		execdPort = rt.port == r.ExecdSpec.Port
	}
	ticket := ""
	if execdPort {
		ticket = g.keys.Execd(sb.ID, sb.Generation)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = target.Scheme
			pr.Out.URL.Host = target.Host
			pr.Out.URL.Path = rt.path
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = r.URL.RawQuery
			pr.Out.Host = target.Host
			pr.Out.Header.Del(api.RouteTicketHeader)
			pr.Out.Header.Del(IngressHeader)
			pr.Out.Header.Del("OPEN-SANDBOX-API-KEY")
			pr.Out.Header.Del(execd.TicketHeader)
			if execdPort {
				pr.Out.Header.Set(execd.TicketHeader, ticket)
			}
			pr.SetXForwarded()
		},
		Transport:     g.tr,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			g.m.Request("upstream_error")
			g.mu.Lock()
			delete(g.cache, sb.ID)
			g.mu.Unlock()
			fail(w, http.StatusBadGateway, "UPSTREAM", "the sandbox did not answer")
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del(execd.TicketHeader)
			return nil
		},
	}
	g.m.Request("forwarded")
	proxy.ServeHTTP(w, r)
}

// Package egressproxy is the sandboxes' HTTP forward proxy. A sandbox pod
// authenticates with its proxy token (Proxy-Authorization Basic, the
// password); the proxy asks the service which sandbox that is and which
// domains it may reach, and lets through only those, on ports 80 and 443,
// to public addresses it resolved and checked itself.
package egressproxy

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Config sets a Proxy up. Zero durations take the defaults below.
type Config struct {
	Resolver Resolver
	Log      *slog.Logger
	// Blocked: destinations never dialled (default DefaultBlocked).
	Blocked []netip.Prefix
	// Lookup resolves a host name (default net.DefaultResolver).
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// Ports the proxy connects to (default 80 and 443).
	Ports []int

	CacheTTL     time.Duration // 5s
	NegCacheTTL  time.Duration // 1s
	ResolveWait  time.Duration // 3s: one call to the service
	LookupWait   time.Duration // 5s: DNS
	DialWait     time.Duration // 10s: TCP connect to the destination
	ResponseWait time.Duration // 60s: an HTTP destination's response header
	TunnelIdle   time.Duration // 5m: a CONNECT tunnel with no traffic either way
	Now          func() time.Time
}

// Proxy is an http.Handler; serve it with NewServer.
type Proxy struct {
	cfg   Config
	res   Resolver
	ports map[int]bool
	tr    *http.Transport
}

func New(cfg Config) *Proxy {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&cfg.CacheTTL, 5*time.Second)
	def(&cfg.NegCacheTTL, time.Second)
	def(&cfg.ResolveWait, 3*time.Second)
	def(&cfg.LookupWait, 5*time.Second)
	def(&cfg.DialWait, 10*time.Second)
	def(&cfg.ResponseWait, 60*time.Second)
	def(&cfg.TunnelIdle, 5*time.Minute)
	if cfg.Blocked == nil {
		cfg.Blocked = DefaultBlocked
	}
	if cfg.Lookup == nil {
		cfg.Lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if cfg.Ports == nil {
		cfg.Ports = []int{80, 443}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	p := &Proxy{cfg: cfg, ports: map[int]bool{}}
	for _, port := range cfg.Ports {
		p.ports[port] = true
	}
	p.res = &cache{next: cfg.Resolver, ttl: cfg.CacheTTL, negTTL: cfg.NegCacheTTL, now: cfg.Now, max: 10000, m: map[cacheKey]cacheEntry{}}
	p.tr = &http.Transport{
		Proxy: nil, // never through another proxy
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			addrs, _ := ctx.Value(checkedKey{}).([]netip.AddrPort)
			return p.dial(ctx, addrs)
		},
		// Pooled connections are keyed by host and port; each was dialled to an
		// address checked for that host, so reuse is safe, but keep the pool small.
		MaxIdleConns:           64,
		IdleConnTimeout:        30 * time.Second,
		ResponseHeaderTimeout:  cfg.ResponseWait,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
	}
	return p
}

// NewServer wraps the proxy with bounded headers and timeouts.
func NewServer(addr string, p *Proxy) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
}

type checkedKey struct{}

// decision is one request's outcome, logged once.
type decision struct {
	sandbox, host, src, verdict, reason string
	port                                int
}

func (p *Proxy) log(d decision) {
	p.cfg.Log.Info("egress", "sandbox", d.sandbox, "source", d.src, "host", d.host, "port", d.port,
		"decision", d.verdict, "reason", d.reason)
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d := decision{verdict: "deny"}
	defer func() { p.log(d) }()
	src, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		d.reason = "no source address"
		http.Error(w, "egress proxy: no source address", http.StatusBadRequest)
		return
	}
	d.src = src.Addr().Unmap().String()

	// Target: CONNECT host:port, or an absolute http:// URL.
	var hostport string
	switch {
	case r.Method == http.MethodConnect:
		hostport = r.Host
	case r.URL.IsAbs() && r.URL.Scheme == "http":
		hostport = r.URL.Host
		if r.URL.Port() == "" {
			hostport = net.JoinHostPort(r.URL.Hostname(), "80")
		}
	default:
		d.reason = "not a proxy request"
		http.Error(w, "egress proxy: only CONNECT and absolute http:// requests are proxied", http.StatusBadRequest)
		return
	}
	host, portStr, err := net.SplitHostPort(hostport)
	port16, perr := strconv.ParseUint(portStr, 10, 16)
	port := int(port16)
	if err != nil || perr != nil || host == "" {
		d.reason = "bad target"
		http.Error(w, "egress proxy: bad target", http.StatusBadRequest)
		return
	}
	d.host, d.port = normalizeHost(host), port

	ticket, ok := proxyToken(r.Header.Get("Proxy-Authorization"))
	if !ok {
		d.reason = "no proxy credentials"
		p.deny407(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.cfg.ResolveWait)
	g, err := p.res.Resolve(ctx, ticket, d.src)
	cancel()
	if errors.Is(err, errUnknown) {
		d.reason = "unknown token"
		p.deny407(w)
		return
	}
	if err != nil {
		d.reason = "resolver unavailable"
		p.cfg.Log.Warn("egress resolve failed", "source", d.src, "error", err.Error())
		http.Error(w, "egress proxy: cannot check the sandbox's policy", http.StatusServiceUnavailable)
		return
	}
	d.sandbox = g.SandboxID

	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		d.reason = "IP address target"
		forbid(w, "an IP address is not a domain the sandbox may reach")
		return
	}
	if !p.ports[port] {
		d.reason = "port not allowed"
		forbid(w, "port "+portStr+" is not allowed")
		return
	}
	if !Allowed(g.Domains, host) {
		d.reason = "domain not allowed"
		forbid(w, d.host+" is not in the sandbox's network policy")
		return
	}
	addrs, reason := p.check(r.Context(), d.host, uint16(port16))
	if reason != "" {
		d.reason = reason
		forbid(w, d.host+": "+reason)
		return
	}

	if r.Method == http.MethodConnect {
		d.verdict, d.reason = p.tunnel(w, r, addrs)
		return
	}
	d.verdict, d.reason = p.forward(w, r, addrs)
}

// check resolves host and refuses it when any of its addresses is blocked,
// so a name pointing partly inside the cluster is refused whole. The
// caller dials exactly these addresses.
func (p *Proxy) check(ctx context.Context, host string, port uint16) ([]netip.AddrPort, string) {
	ctx, cancel := context.WithTimeout(ctx, p.cfg.LookupWait)
	defer cancel()
	ips, err := p.cfg.Lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, "cannot resolve"
	}
	out := make([]netip.AddrPort, 0, len(ips))
	for _, ip := range ips {
		if blocked(p.cfg.Blocked, ip) {
			return nil, "resolves to a private or cluster address"
		}
		out = append(out, netip.AddrPortFrom(ip.Unmap(), port))
	}
	// IPv4 first: clusters often have no IPv6 route out.
	v4 := out[:0:0]
	var v6 []netip.AddrPort
	for _, a := range out {
		if a.Addr().Is4() {
			v4 = append(v4, a)
		} else {
			v6 = append(v6, a)
		}
	}
	return append(v4, v6...), ""
}

func (p *Proxy) dial(ctx context.Context, addrs []netip.AddrPort) (net.Conn, error) {
	if len(addrs) == 0 {
		return nil, errors.New("no checked address")
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.DialWait)
	defer cancel()
	var d net.Dialer
	var last error
	for _, a := range addrs {
		c, err := d.DialContext(ctx, "tcp", a.String())
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request, addrs []netip.AddrPort) (string, string) {
	up, err := p.dial(r.Context(), addrs)
	if err != nil {
		http.Error(w, "egress proxy: cannot connect", http.StatusBadGateway)
		return "deny", "connect failed"
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = up.Close()
		http.Error(w, "egress proxy: cannot tunnel", http.StatusInternalServerError)
		return "deny", "no hijack"
	}
	down, brw, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return "deny", "hijack failed"
	}
	_ = down.SetDeadline(time.Time{})
	if _, err := io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		_ = up.Close()
		_ = down.Close()
		return "deny", "client gone"
	}
	// Bytes the client sent after the CONNECT header (a TLS ClientHello).
	if n := brw.Reader.Buffered(); n > 0 {
		b, _ := brw.Reader.Peek(n)
		if _, err := up.Write(b); err != nil {
			_ = up.Close()
			_ = down.Close()
			return "allow", "upstream write failed"
		}
	}
	p.splice(down, up)
	return "allow", ""
}

// splice copies both ways until either side closes or neither moves for
// TunnelIdle.
func (p *Proxy) splice(a, b net.Conn) {
	var last atomic.Int64
	last.Store(p.cfg.Now().UnixNano())
	idle := p.cfg.TunnelIdle
	cp := func(dst, src net.Conn, done chan<- struct{}) {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32<<10)
		for {
			_ = src.SetReadDeadline(time.Now().Add(idle))
			n, err := src.Read(buf)
			if n > 0 {
				last.Store(p.cfg.Now().UnixNano())
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() && p.cfg.Now().Sub(time.Unix(0, last.Load())) < idle {
					continue // the other direction is busy
				}
				return
			}
		}
	}
	done := make(chan struct{}, 2)
	go cp(a, b, done)
	go cp(b, a, done)
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}

// hopHeaders are a single connection's, never forwarded.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, addrs []netip.AddrPort) (string, string) {
	out := r.Clone(context.WithValue(r.Context(), checkedKey{}, addrs))
	out.RequestURI = ""
	for _, f := range r.Header.Values("Connection") {
		for _, h := range strings.Split(f, ",") {
			out.Header.Del(strings.TrimSpace(h))
		}
	}
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	if r.ContentLength == 0 {
		out.Body = nil
	}
	resp, err := p.tr.RoundTrip(out)
	if err != nil {
		http.Error(w, "egress proxy: upstream failed", http.StatusBadGateway)
		return "allow", "upstream failed"
	}
	defer resp.Body.Close()
	for _, f := range resp.Header.Values("Connection") {
		for _, h := range strings.Split(f, ",") {
			resp.Header.Del(strings.TrimSpace(h))
		}
	}
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
	return "allow", ""
}

func (p *Proxy) deny407(w http.ResponseWriter) {
	w.Header().Set("Proxy-Authenticate", `Basic realm="sandbox-egress"`)
	http.Error(w, "egress proxy: a valid sandbox proxy token is required", http.StatusProxyAuthRequired)
}

func forbid(w http.ResponseWriter, reason string) {
	http.Error(w, "egress proxy: denied: "+reason, http.StatusForbidden)
}

// proxyToken reads Basic credentials; the user name is ignored and the
// password is the token.
func proxyToken(h string) (string, bool) {
	scheme, cred, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cred))
	if err != nil {
		return "", false
	}
	_, pass, ok := strings.Cut(string(raw), ":")
	if !ok || pass == "" || len(pass) > 512 {
		return "", false
	}
	return pass, true
}

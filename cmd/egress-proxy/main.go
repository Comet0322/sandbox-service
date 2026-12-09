// egress-proxy is the sandboxes' HTTP forward proxy: CONNECT for HTTPS,
// absolute-URI requests for HTTP, each allowed only to a domain on the
// sandbox's network policy, which it asks the service for by the pod's
// proxy token (internal/egressproxy).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Comet0322/sandbox-service/internal/egressproxy"
)

func main() {
	listen := flag.String("listen", ":3128", "proxy listener")
	resolveURL := flag.String("resolve-url", "http://sandbox-service:8080/v1/resolve", "the service's POST /v1/resolve")
	keyFile := flag.String("resolver-key-file", "/etc/egress-proxy/resolver-key", "a resolver client's API key")
	block := flag.String("block", "", "comma separated CIDRs to refuse besides the private, loopback, link-local and CGNAT ranges (the cluster's pod and service ranges, when public)")
	healthcheck := flag.Bool("healthcheck", false, "check that the listener accepts connections and exit (for the image's HEALTHCHECK)")
	flag.Parse()
	if *healthcheck {
		c, err := net.DialTimeout("tcp", "127.0.0.1"+(*listen)[strings.LastIndex(*listen, ":"):], 3*time.Second)
		if err != nil {
			os.Exit(1)
		}
		_ = c.Close()
		os.Exit(0)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*listen, *resolveURL, *keyFile, *block, log); err != nil {
		log.Error("egress-proxy stopped", "error", err.Error())
		os.Exit(1)
	}
}

func run(listen, resolveURL, keyFile, block string, log *slog.Logger) error {
	key, err := os.ReadFile(keyFile) // #nosec G304 -- keyFile is the operator's -resolver-key-file flag
	if err != nil {
		return fmt.Errorf("resolver key: %w", err)
	}
	blocked := append([]netip.Prefix{}, egressproxy.DefaultBlocked...)
	for _, s := range strings.Split(block, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return fmt.Errorf("-block %q: %w", s, err)
		}
		blocked = append(blocked, p.Masked())
	}
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second},
	}
	p := egressproxy.New(egressproxy.Config{
		Resolver: &egressproxy.ServiceResolver{URL: resolveURL, Key: strings.TrimSpace(string(key)), Client: client},
		Log:      log,
		Blocked:  blocked,
	})
	srv := egressproxy.NewServer(listen, p)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("egress-proxy listening", "addr", listen)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

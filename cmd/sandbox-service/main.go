// sandbox-service lends sandboxes on Kubernetes. One binary, two roles:
// control (the lifecycle API and the engine) and gateway (forwarding into
// sandboxes). -role all runs both, for development.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/Comet0322/sandbox-service/internal/api"
	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/engine"
	"github.com/Comet0322/sandbox-service/internal/gateway"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/metrics"
	"github.com/Comet0322/sandbox-service/internal/objstore"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

func main() {
	cfgPath := flag.String("config", "/etc/sandbox-service/config.yaml", "configuration file")
	role := flag.String("role", "control", "control, gateway or all")
	apiAddr := flag.String("api-listen", ":8080", "lifecycle API listener (control)")
	gwAddr := flag.String("gateway-listen", ":8081", "gateway listener")
	adminAddr := flag.String("admin-listen", ":9090", "health, readiness, metrics and inventory")
	healthcheck := flag.Bool("healthcheck", false, "check the admin listener's /healthz and exit (for the image's HEALTHCHECK)")
	flag.Parse()
	if *healthcheck {
		os.Exit(checkHealth(*adminAddr))
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*cfgPath, *role, *apiAddr, *gwAddr, *adminAddr, log); err != nil {
		log.Error("sandbox-service stopped", "error", err.Error())
		os.Exit(1)
	}
}

func run(cfgPath, role, apiAddr, gwAddr, adminAddr string, log *slog.Logger) error {
	control := role == "control" || role == "all"
	gw := role == "gateway" || role == "all"
	if !control && !gw {
		return fmt.Errorf("unknown role %q", role)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	keys, err := secret.New(cfg.Secrets.Master, cfg.Secrets.Payload)
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.Database.URL)
	if err != nil {
		return err
	}
	defer st.Close()
	m := metrics.New()
	// Runtime settings: control stores its config.yaml's when they are a
	// newer version; every replica runs on the newest stored set it can
	// read, and looks for a newer one every 5 seconds (ADR 0005).
	if control {
		host, _ := os.Hostname()
		if err := runtimes.Publish(ctx, st, cfg.RuntimeSet(), cfg.Namespaces, host, log); err != nil {
			return err
		}
	}
	rts := runtimes.New(st, cfg.Namespaces, log, nil)
	wait, cancelWait := context.WithTimeout(ctx, 2*time.Minute)
	err = rts.Wait(wait)
	cancelWait()
	if err != nil {
		return err
	}
	go rts.Run(ctx)
	go func() {
		t := time.NewTicker(runtimes.PollEvery)
		defer t.Stop()
		for {
			s := rts.Status()
			m.RuntimeSet(s.Version, s.Behind != "")
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	ready := func() error { return st.Ping(ctx) }
	admin := http.NewServeMux()
	admin.Handle("GET /metrics", m.Handler())
	admin.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	admin.HandleFunc("GET /v1/admin/runtimes", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rts.Status())
	})

	var servers []*http.Server
	if control {
		obj, err := objstore.New(objstore.Config{Endpoint: cfg.ObjectStore.Endpoint, PresignEndpoint: cfg.ObjectStore.PresignEndpoint,
			Secure: cfg.ObjectStore.Secure, Region: cfg.ObjectStore.Region, Bucket: cfg.ObjectStore.Bucket, Prefix: cfg.ObjectStore.Prefix,
			AccessKey: cfg.ObjectStore.AccessKey, SealedKey: cfg.ObjectStore.SealedKey, PresignTTL: cfg.ObjectStore.PresignTTL.Duration})
		if err != nil {
			return err
		}
		if err := obj.Check(ctx); err != nil {
			return err
		}
		cs, err := kubeClient()
		if err != nil {
			return err
		}
		var namespaces []string
		for _, n := range cfg.Namespaces {
			namespaces = append(namespaces, n.Name)
		}
		var eng *engine.Engine
		kc := kube.New(cs, cfg.Instance, namespaces, func(_ *corev1.Pod, _ bool) {
			if eng != nil {
				eng.Nudge()
			}
		})
		if cfg.NetworkPolicy != nil {
			kc.WatchNetworkPolicies()
		}
		eng = engine.New(cfg, rts, st, kc, keys, obj, m, log)
		for _, ns := range kc.Start(ctx, 10*time.Second) {
			eng.Unhealthy(ns, "the service cannot list pods in "+ns+": check its RoleBinding there")
			log.Error("namespace unhealthy", "namespace", ns, "reason", "pods cannot be listed")
		}
		go eng.Run(ctx)
		srv := api.New(cfg, rts, st, keys, obj, eng, log)
		servers = append(servers, &http.Server{Addr: apiAddr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second})
		admin.HandleFunc("GET /v1/admin/health", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"namespaces": eng.Health(), "runtimes": eng.RuntimesHealth()})
		})
		admin.HandleFunc("GET /v1/admin/inventory", func(w http.ResponseWriter, r *http.Request) {
			pods, err := st.Pods(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"runtimes": rts.Status(), "upgradeGuard": eng.UpgradeGuard(),
				"namespaces": eng.Health(), "runtimeHealth": eng.RuntimesHealth(), "pods": pods})
		})
	}
	if gw {
		g := gateway.New(cfg, rts, st, keys, m, log)
		go g.Run(ctx)
		servers = append(servers, &http.Server{Addr: gwAddr, Handler: g, ReadHeaderTimeout: 10 * time.Second})
	}
	admin.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if err := ready(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	servers = append(servers, &http.Server{Addr: adminAddr, Handler: admin, ReadHeaderTimeout: 10 * time.Second})
	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func(s *http.Server) {
			log.Info("listening", "addr", s.Addr)
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}(s)
	}
	select {
	case <-ctx.Done():
	case err := <-errs:
		stop()
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdown)
	}
	return nil
}

func checkHealth(addr string) int {
	host := addr
	if len(host) > 0 && host[0] == ':' {
		host = "127.0.0.1" + host
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + host + "/healthz")
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func kubeClient() (kubernetes.Interface, error) {
	rc, err := rest.InClusterConfig()
	if err != nil {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		rc, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("kubernetes: no in-cluster config and no kubeconfig: %w", err)
		}
	}
	rc.QPS, rc.Burst = 50, 100
	return kubernetes.NewForConfig(rc)
}

// Package metrics exposes the service's Prometheus metrics: sandboxes by
// state, pod starts and failures, start, resume, pause and snapshot times,
// and the gateway's wake parking.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Metrics struct {
	reg        *prometheus.Registry
	sandboxes  *prometheus.GaugeVec
	podCreated *prometheus.CounterVec
	podFailed  *prometheus.CounterVec
	podReady   *prometheus.HistogramVec
	started    *prometheus.HistogramVec
	ops        *prometheus.HistogramVec
	snapBytes  *prometheus.HistogramVec
	snapFailed *prometheus.CounterVec
	snapTime   *prometheus.HistogramVec
	wake       *prometheus.CounterVec
	requests   *prometheus.CounterVec
	throttled  *prometheus.CounterVec
	rtVersion  prometheus.Gauge
	rtBehind   prometheus.Gauge
	guard      prometheus.Gauge
}

var timeBuckets = []float64{0.5, 1, 2, 3, 5, 8, 13, 20, 30, 60, 120, 300}

func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		sandboxes: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sandbox_sandboxes",
			Help: "Sandboxes by runtime and state (Pending, Running, Paused, Failed)."}, []string{"runtime", "state"}),
		podCreated: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sandbox_pods_created_total",
			Help: "Pods created, by runtime."}, []string{"runtime"}),
		podFailed: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sandbox_pod_failures_total",
			Help: "Pod failures by kind."}, []string{"kind"}),
		podReady: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "sandbox_pod_ready_seconds",
			Help: "From pod creation to ready (execd answering), by runtime.", Buckets: timeBuckets}, []string{"runtime"}),
		started: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "sandbox_start_seconds",
			Help: "From create or resume request to Running, by runtime and kind (create, resume).", Buckets: timeBuckets}, []string{"runtime", "kind"}),
		ops: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "sandbox_operation_seconds",
			Help: "Time a replica worked on a sandbox, by state.", Buckets: timeBuckets}, []string{"state"}),
		snapBytes: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "sandbox_snapshot_bytes",
			Help: "Snapshot sizes, by kind (pause, client).", Buckets: prometheus.ExponentialBuckets(1<<16, 4, 10)}, []string{"kind"}),
		snapFailed: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sandbox_snapshot_failures_total",
			Help: "Failed snapshot attempts by kind and reason."}, []string{"kind", "reason"}),
		snapTime: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "sandbox_snapshot_seconds",
			Help: "Snapshot durations, by kind.", Buckets: timeBuckets}, []string{"kind"}),
		wake: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sandbox_gateway_wake_total",
			Help: "Requests that met a paused sandbox, by outcome (served, rejected, refused)."}, []string{"outcome"}),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sandbox_gateway_requests_total",
			Help: "Gateway requests by outcome."}, []string{"outcome"}),
		throttled: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sandbox_warm_creates_throttled_total",
			Help: "Rounds in which warm pods were held back by max_creates_per_minute, by runtime."}, []string{"runtime"}),
		rtVersion: prometheus.NewGauge(prometheus.GaugeOpts{Name: "sandbox_runtime_set_version",
			Help: "The version of the runtime set this replica runs on."}),
		rtBehind: prometheus.NewGauge(prometheus.GaugeOpts{Name: "sandbox_runtime_set_behind",
			Help: "1 when a newer runtime set is stored that this replica cannot run (it leaves warm pools to others)."}),
		guard: prometheus.NewGauge(prometheus.GaugeOpts{Name: "sandbox_upgrade_guard_held",
			Help: "1 while warm pools are held because clients of a version before v0.2.0 may still run (upgrade guard)."}),
	}
	m.reg.MustRegister(m.sandboxes, m.podCreated, m.podFailed, m.podReady, m.started, m.ops, m.snapBytes, m.snapTime, m.snapFailed,
		m.wake, m.requests, m.throttled, m.rtVersion, m.rtBehind, m.guard, prometheus.NewGoCollector(), prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))
	return m
}

func (m *Metrics) Handler() http.Handler { return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{}) }

func (m *Metrics) SetSandboxes(counts map[[2]string]int) {
	m.sandboxes.Reset()
	for k, n := range counts {
		m.sandboxes.WithLabelValues(k[0], k[1]).Set(float64(n))
	}
}

func (m *Metrics) PodCreated(runtime string) { m.podCreated.WithLabelValues(runtime).Inc() }
func (m *Metrics) PodFailure(kind string)    { m.podFailed.WithLabelValues(kind).Inc() }
func (m *Metrics) PodReady(runtime string, d time.Duration) {
	m.podReady.WithLabelValues(runtime).Observe(d.Seconds())
}
func (m *Metrics) ObserveOp(state string, d time.Duration) {
	m.ops.WithLabelValues(state).Observe(d.Seconds())
}
func (m *Metrics) Wake(outcome string)    { m.wake.WithLabelValues(outcome).Inc() }
func (m *Metrics) Request(outcome string) { m.requests.WithLabelValues(outcome).Inc() }
func (m *Metrics) SnapshotFailure(kind, reason string) {
	m.snapFailed.WithLabelValues(kind, reason).Inc()
}

func (m *Metrics) Snapshot(kind string, size int64, d time.Duration) {
	m.snapBytes.WithLabelValues(kind).Observe(float64(size))
	m.snapTime.WithLabelValues(kind).Observe(d.Seconds())
}

func (m *Metrics) Started(runtime string, resume bool, d time.Duration) {
	kind := "create"
	if resume {
		kind = "resume"
	}
	m.started.WithLabelValues(runtime, kind).Observe(d.Seconds())
}

func (m *Metrics) WarmThrottled(runtime string) { m.throttled.WithLabelValues(runtime).Inc() }

// RuntimeSet records the version this replica runs on and whether it is
// behind the newest stored one.
func (m *Metrics) RuntimeSet(version int64, behind bool) {
	m.rtVersion.Set(float64(version))
	if behind {
		m.rtBehind.Set(1)
	} else {
		m.rtBehind.Set(0)
	}
}

// UpgradeGuard records whether the upgrade guard holds the warm pools.
func (m *Metrics) UpgradeGuard(held bool) {
	if held {
		m.guard.Set(1)
	} else {
		m.guard.Set(0)
	}
}

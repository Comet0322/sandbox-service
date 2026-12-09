// Package config reads the operator's configuration: the namespaces the
// service may create pods in, the clients and their keys, and the runtimes
// with their pod templates. Everything is checked at start, so a mistake
// stops the service instead of failing a request later.
package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

// Defaults.
const (
	DefaultExecdPort      = 44772
	DefaultMax            = 10
	DefaultWarm           = 1
	DefaultStartTimeout   = 3 * time.Minute
	DefaultWarmMaxAge     = 24 * time.Hour
	DefaultExpiry         = 24 * time.Hour
	DefaultMaxExpiry      = 7 * 24 * time.Hour
	DefaultPausedTTL      = 12 * time.Hour
	DefaultSnapshotRetain = 12 * time.Hour
	DefaultSnapshotSize   = "2Gi"
	DefaultStartFailures  = 3
	DefaultPresignTTL     = 10 * time.Minute
)

// Duration is a time.Duration written as "90s", "10m" or "24h".
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration is a string such as \"10m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("duration %q is negative", s)
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

func (d Duration) or(def time.Duration) time.Duration {
	if d.Duration == 0 {
		return def
	}
	return d.Duration
}

// Config is the whole configuration file.
type Config struct {
	// Instance labels every pod; two deployments sharing a namespace never
	// touch each other's pods.
	Instance string `json:"instance"`
	// GatewayHost is what endpoints return: host[:port], without a scheme,
	// as clients reach the gateway.
	GatewayHost string      `json:"gateway_host"`
	Database    Database    `json:"database"`
	Secrets     Secrets     `json:"secrets"`
	ObjectStore ObjectStore `json:"object_store"`
	Execd       Execd       `json:"execd"`
	// EgressProxy, when set, is the forward proxy every sandbox's workload
	// is pointed at (HTTP_PROXY and friends). It is part of the runtime
	// set: a change replaces the warm pods.
	EgressProxy *EgressProxy `json:"egress_proxy"`
	// NetworkPolicy, when set, makes control check the NetworkPolicies in
	// its namespaces: a runtime whose pods one lets reach more than DNS,
	// the object store, the egress proxy and its infra_egress is unhealthy.
	// It repeats what deploy/namespace/render.sh was given. Needs
	// egress_proxy.
	NetworkPolicy *NetworkPolicy `json:"network_policy"`
	// Registries are the registry hosts an image_override client's image
	// may come from ("docker.io", "ghcr.io", "registry.example:5000").
	Registries []string           `json:"registries"`
	Namespaces []*Namespace       `json:"namespaces"`
	Clients    map[string]*Client `json:"clients"`
	// RuntimesVersion numbers this file's runtimes and execd. They are not
	// what runs: control stores them in Postgres when the number is higher
	// than the stored one, and every replica runs on the newest stored set
	// (runtimes.Source). Raise it with every change; a rollback is a new
	// number with the old content.
	RuntimesVersion int64               `json:"runtimes_version"`
	Runtimes        map[string]*Runtime `json:"runtimes"`

	dir    string
	digest string
}

type Database struct {
	URLFile string `json:"url_file"`
	URL     string `json:"-"`
}

type Secrets struct {
	// MasterKeyFile holds the secret every token is derived from; control
	// and gateway replicas share it.
	MasterKeyFile string `json:"master_key_file"`
	// PayloadKeyFile holds the key that encrypts a create's env at rest.
	PayloadKeyFile string `json:"payload_key_file"`
	Master         []byte `json:"-"`
	Payload        []byte `json:"-"`
}

type ObjectStore struct {
	// Endpoint is host[:port] of the S3-compatible store as the service
	// reaches it; PresignEndpoint, when set, is the one pods reach.
	Endpoint        string   `json:"endpoint"`
	PresignEndpoint string   `json:"presign_endpoint"`
	Secure          bool     `json:"secure"`
	Region          string   `json:"region"`
	Bucket          string   `json:"bucket"`
	Prefix          string   `json:"prefix"`
	AccessKeyFile   string   `json:"access_key_file"`
	SealedKeyFile   string   `json:"secret_key_file"`
	PresignTTL      Duration `json:"presign_ttl"`
	AccessKey       string   `json:"-"`
	SealedKey       string   `json:"-"`
}

// EgressProxy is the egress proxy the workload reaches the internet through.
type EgressProxy struct {
	// URL is http://host:port, without credentials: each pod gets its own.
	URL string `json:"url"`
	// NoProxy lists hosts reached directly, NO_PROXY's syntax (".svc",
	// "10.96.0.0/12", "minio.ns.svc:9000").
	NoProxy []string `json:"no_proxy"`
}

// check refuses a URL that is not http://host:port.
func (p *EgressProxy) check() error {
	u, err := url.Parse(p.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() == "" || u.Port() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("egress_proxy.url: http://host:port, without credentials or path")
	}
	if _, err := proxyPort(u); err != nil {
		return err
	}
	return checkNoProxy("egress_proxy.no_proxy", p.NoProxy)
}

// proxyPort is the egress proxy URL's port, 1 to 65535.
func proxyPort(u *url.URL) (int32, error) {
	n, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || n == 0 {
		return 0, errors.New("egress_proxy.url: port 1 to 65535")
	}
	return int32(n), nil
}

// NetworkPolicy is render.sh's view of the network: every sandbox pod
// reaches DNS (kube-dns, port 53), the object store and the egress proxy.
type NetworkPolicy struct {
	// ServiceNamespace is render.sh's second argument: the egress proxy's
	// pods run there.
	ServiceNamespace string `json:"service_namespace"`
	// ObjectStoreNamespace, or ObjectStoreCIDR, and ObjectStorePort (default
	// 9000): render.sh's OBJECT_STORE_* variables.
	ObjectStoreNamespace string `json:"object_store_namespace"`
	ObjectStoreCIDR      string `json:"object_store_cidr"`
	ObjectStorePort      int32  `json:"object_store_port"`
	// ProxyPort is the port of egress_proxy.url.
	ProxyPort int32 `json:"-"`
}

func checkNoProxy(what string, xs []string) error {
	for _, x := range xs {
		if x == "" || strings.ContainsAny(x, ", \t\n") {
			return fmt.Errorf("%s: %q: one host, domain or CIDR per entry", what, x)
		}
	}
	return nil
}

type Execd struct {
	Image           string `json:"image"`
	ImagePullPolicy string `json:"image_pull_policy"`
	Port            int    `json:"port"`
}

type Namespace struct {
	Name string `json:"name"`
	// SoftCap is how many of this instance's pods the namespace takes at
	// most; zero means no cap (its ResourceQuota stays the hard limit).
	SoftCap int `json:"soft_cap"`
	// Owner is "deployment/<name>": the anchor every pod there names as its
	// owner. Empty for none.
	Owner string `json:"owner"`
	// StartFailures in a row make the namespace unhealthy.
	StartFailures int `json:"start_failures"`
}

type Client struct {
	KeyFile        string   `json:"key_file"`
	Runtimes       []string `json:"runtimes"`
	DefaultRuntime string   `json:"default_runtime"`
	// Resolver marks a client that may only resolve a pod's address to its
	// sandbox (GET /v1/resolve), for a gateway that identifies sandboxes by
	// their network identity. It has no runtimes and no other endpoint.
	Resolver bool `json:"resolver"`
	// ResolveRuntimes limits a resolver to sandboxes of these runtimes;
	// empty, it resolves every runtime. A gateway that fronts OMA's
	// sandboxes alone should name only that runtime.
	ResolveRuntimes []string `json:"resolve_runtimes"`
	// ImageOverride lets the client create with its own image.uri and
	// entrypoint: the pod gets a new workload container with only the
	// service's layer, never a warm pod. The image's registry must be in
	// registries.
	ImageOverride bool     `json:"image_override"`
	KeyHash       [32]byte `json:"-"`
}

// Runtime is one kind of sandbox.
type Runtime struct {
	Template string `json:"template"`
	// Execd is where clients' commands run: "sidecar" (default) runs them in
	// execd's own container, beside the workload; "workload" puts execd
	// into the workload container, so commands run there (OMA's harness
	// needs this). Either way a sidecar execd serves the service's snapshots.
	Execd string `json:"execd"`
	// Start, with execd: workload, is when the workload's command starts:
	// "" (with the pod) or "on_bind" (when a sandbox takes the pod, with the
	// create's env). on_bind lets a warm pod wait without its workload
	// running, for a workload that needs per-sandbox settings to start.
	Start string `json:"start"`
	// Container is the workload container; empty means the only one.
	Container  string   `json:"container"`
	Namespaces []string `json:"namespaces"`
	Warm       *int     `json:"warm"`
	Max        int      `json:"max"`
	// MaxUnavailable bounds how many warm pods are being replaced at once
	// when the pod changes: a number, or a percentage of warm ("25%", the
	// default), rounded up, at least 1. As upstream's Pool updateStrategy.
	MaxUnavailable *IntOrPercent `json:"max_unavailable"`
	// MaxCreatesPerMinute bounds the warm pods created for the runtime in
	// any minute, across replicas: a brake should anything make the pool
	// churn. Default max(warm, 5).
	MaxCreatesPerMinute *int        `json:"max_creates_per_minute"`
	StartTimeout        Duration    `json:"start_timeout"`
	WarmMaxAge          Duration    `json:"warm_max_age"`
	Ports               []string    `json:"ports"`
	Credential          *Credential `json:"credential"`
	Expiry              Expiry      `json:"expiry"`
	PausedTTL           Duration    `json:"paused_ttl"`
	Snapshot            *Snapshot   `json:"snapshot"`
	IdlePolicy          *IdlePolicy `json:"idle_policy"`
	// ModelEgress declares that this runtime's pods reach the model (LLM)
	// gateway (their namespace bundle's RUNTIME_EGRESS gives it to them).
	// The service cannot tell which infra is the model gateway, so it enforces
	// what it can: a runtime without model egress never shares a namespace with
	// one that has it. A sandbox whose task id header would otherwise be
	// trusted (OMA's) then cannot reach the gateway through a namespace-wide
	// rule or a mistake in one.
	ModelEgress bool `json:"model_egress"`
	// Egress, when set, lets a create carry a networkPolicy: domains its
	// sandbox may reach. Without it, a networkPolicy is refused.
	Egress *EgressPolicy `json:"egress"`
	// NoProxy adds hosts this runtime's workload reaches without the egress
	// proxy (its callers' control planes), to egress_proxy.no_proxy.
	NoProxy []string `json:"no_proxy"`
	// InfraEgress names a file of NetworkPolicy egress rules: what this
	// runtime's pods reach directly besides DNS, the object store and the
	// proxy. It is the file render.sh's RUNTIME_EGRESS gives the runtime;
	// network_policy checks the namespaces' policies against it.
	InfraEgress string `json:"infra_egress"`

	Name string      `json:"-"`
	Pod  *corev1.Pod `json:"-"`
	// ServiceAccount is the template's serviceAccountName ("default" when
	// unset): the identity its pods carry in a mesh. A named one belongs to
	// this runtime alone.
	ServiceAccount string      `json:"-"`
	Workload       int         `json:"-"`
	UID            int64       `json:"-"`
	GID            int64       `json:"-"`
	Hash           string      `json:"-"`
	PortSet        []PortRange `json:"-"`
	// SnapshotMount is where the snapshot volume is mounted in the workload
	// container.
	SnapshotMount string `json:"-"`
	MaxBytes      int64  `json:"-"`
	// TemplateYAML is the template as written; ExecdSpec the execd of the
	// runtime set it belongs to.
	TemplateYAML []byte `json:"-"`
	ExecdSpec    Execd  `json:"-"`
	// Proxy is the set's egress proxy (nil: none), as ExecdSpec its execd.
	Proxy *EgressProxy `json:"-"`
	// Infra is InfraEgress's rules.
	Infra []networkingv1.NetworkPolicyEgressRule `json:"-"`
}

// CreatesPerMinute is MaxCreatesPerMinute or its default.
func (r *Runtime) CreatesPerMinute() int {
	if r.MaxCreatesPerMinute != nil {
		return *r.MaxCreatesPerMinute
	}
	return max(r.WarmCount(), 5)
}

type Credential struct {
	Container string `json:"container"`
	Env       string `json:"env"`
}

// EgressPolicy bounds the networkPolicy a create may carry.
type EgressPolicy struct {
	// MaxDomains is how many domains one sandbox may name.
	MaxDomains int `json:"max_domains"`
	// AllowWildcard admits "*.example.com" targets.
	AllowWildcard bool `json:"allow_wildcard"`
}

type Expiry struct {
	Default Duration `json:"default"`
	Max     Duration `json:"max"`
}

type Snapshot struct {
	Transport string   `json:"transport,omitempty"`
	Volume    string   `json:"volume"`
	Include   []string `json:"include"`
	Exclude   []string `json:"exclude"`
	MaxSize   string   `json:"max_size"`
	Retain    Duration `json:"retain"`
}

type IdlePolicy struct {
	IdleTimeout  Duration `json:"idle_timeout"`
	OnIdle       string   `json:"on_idle"`
	WakeOnAccess *bool    `json:"wake_on_access"`
}

// IntOrPercent is a count (3) or a percentage ("25%") of another count.
type IntOrPercent struct {
	N       int
	Percent bool
}

func (v *IntOrPercent) UnmarshalJSON(b []byte) error {
	var n int
	if err := json.Unmarshal(b, &n); err == nil {
		if n < 0 {
			return fmt.Errorf("%d is negative", n)
		}
		*v = IntOrPercent{N: n}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New("a count (3) or a percentage (\"25%\")")
	}
	p, ok := strings.CutSuffix(s, "%")
	n, err := strconv.Atoi(p)
	if !ok || err != nil || n < 0 || n > 100 {
		return fmt.Errorf("%q: a count (3) or a percentage (\"25%%\")", s)
	}
	*v = IntOrPercent{N: n, Percent: true}
	return nil
}

func (v IntOrPercent) MarshalJSON() ([]byte, error) {
	if v.Percent {
		return json.Marshal(strconv.Itoa(v.N) + "%")
	}
	return json.Marshal(v.N)
}

// DefaultMaxUnavailable is upstream OpenSandbox's.
var DefaultMaxUnavailable = IntOrPercent{N: 25, Percent: true}

// MaxUnavailableCount is how many warm pods may be unavailable (being
// replaced or starting) at once: at least 1.
func (r *Runtime) MaxUnavailableCount() int {
	v := DefaultMaxUnavailable
	if r.MaxUnavailable != nil {
		v = *r.MaxUnavailable
	}
	n := v.N
	if v.Percent {
		n = (v.N*r.WarmCount() + 99) / 100
	}
	return max(n, 1)
}

// PortRange is one port or an inclusive range.
type PortRange struct{ From, To int }

func (r PortRange) Has(p int) bool { return p >= r.From && p <= r.To }

// HasPort reports whether the gateway may forward to port of this runtime.
func (r *Runtime) HasPort(port, execd int) bool {
	if r.Snapshot != nil && r.Snapshot.Transport == "execd" && port == r.ServicePort(execd) {
		return false
	}
	if port == execd {
		return true
	}
	for _, pr := range r.PortSet {
		if pr.Has(port) {
			return true
		}
	}
	return false
}

// WarmCount is how many warm pods the runtime keeps.
func (r *Runtime) WarmCount() int {
	if r.Warm == nil {
		return DefaultWarm
	}
	return *r.Warm
}

// StartTimeoutOr and the like return a setting or its default.
func (r *Runtime) StartTimeoutOr() time.Duration { return r.StartTimeout.or(DefaultStartTimeout) }
func (r *Runtime) WarmMaxAgeOr() time.Duration   { return r.WarmMaxAge.or(DefaultWarmMaxAge) }
func (r *Runtime) ExpiryDefault() time.Duration  { return r.Expiry.Default.or(DefaultExpiry) }
func (r *Runtime) ExpiryMax() time.Duration      { return r.Expiry.Max.or(DefaultMaxExpiry) }
func (r *Runtime) PausedTTLOr() time.Duration    { return r.PausedTTL.or(DefaultPausedTTL) }
func (r *Runtime) SnapshotRetain() time.Duration {
	if r.Snapshot == nil {
		return DefaultSnapshotRetain
	}
	return r.Snapshot.Retain.or(DefaultSnapshotRetain)
}

// InWorkload reports whether clients' execd runs in the workload container.
func (r *Runtime) InWorkload() bool { return r.Execd == "workload" }

// ServicePort is the port of the sidecar execd the service uses: execd's
// port in sidecar mode, the next one in workload mode.
func (r *Runtime) ServicePort(execd int) int {
	if r.InWorkload() {
		return execd + 1
	}
	return execd
}

// Image is the workload container's image.
func (r *Runtime) Image() string { return r.Pod.Spec.Containers[r.Workload].Image }

// Entrypoint is the workload container's command and args.
func (r *Runtime) Entrypoint() []string {
	c := r.Pod.Spec.Containers[r.Workload]
	return append(append([]string{}, c.Command...), c.Args...)
}

// checkModelEgress refuses a namespace that holds runtimes with model egress
// and runtimes without it.
func checkModelEgress(runtimes map[string]*Runtime, namespaces []*Namespace) error {
	with, without := map[string][]string{}, map[string][]string{}
	for name, r := range runtimes {
		for _, ns := range r.Namespaces {
			if r.ModelEgress {
				with[ns] = append(with[ns], name)
			} else {
				without[ns] = append(without[ns], name)
			}
		}
	}
	for _, n := range namespaces {
		if len(with[n.Name]) > 0 && len(without[n.Name]) > 0 {
			sort.Strings(with[n.Name])
			sort.Strings(without[n.Name])
			return fmt.Errorf("namespace %s holds runtimes with model_egress (%s) and without it (%s): "+
				"a runtime without model egress needs namespaces of its own, so nothing namespace-wide can open the model gateway to it",
				n.Name, strings.Join(with[n.Name], ", "), strings.Join(without[n.Name], ", "))
		}
	}
	return nil
}

// Load reads and checks the configuration file and everything it names.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	c.dir = filepath.Dir(path)
	if err := c.load(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.digest, err = sourceDigest(raw, c.Runtimes); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) path(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.dir, p)
}

func readSecret(path, what string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("%s: no file named", what)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	b = []byte(strings.TrimSpace(string(b)))
	if len(b) == 0 {
		return nil, fmt.Errorf("%s: %s is empty", what, path)
	}
	return b, nil
}

func (c *Config) load() error {
	if c.Instance == "" {
		return errors.New("instance is required")
	}
	if len(c.Instance) > 40 || strings.Trim(c.Instance, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return errors.New("instance must be lowercase letters, digits and dashes, at most 40")
	}
	if c.GatewayHost == "" {
		return errors.New("gateway_host is required")
	}
	if c.Execd.Image == "" {
		return errors.New("execd.image is required")
	}
	if c.Execd.Port == 0 {
		c.Execd.Port = DefaultExecdPort
	}
	if c.Execd.ImagePullPolicy == "" {
		c.Execd.ImagePullPolicy = string(corev1.PullIfNotPresent)
	}
	if c.EgressProxy != nil {
		if err := c.EgressProxy.check(); err != nil {
			return err
		}
	}
	if np := c.NetworkPolicy; np != nil {
		if c.EgressProxy == nil {
			return errors.New("network_policy needs egress_proxy")
		}
		u, _ := url.Parse(c.EgressProxy.URL)
		np.ProxyPort, _ = proxyPort(u) // checked with egress_proxy
		if np.ServiceNamespace == "" {
			return errors.New("network_policy.service_namespace is required")
		}
		if (np.ObjectStoreNamespace == "") == (np.ObjectStoreCIDR == "") {
			return errors.New("network_policy: one of object_store_namespace and object_store_cidr")
		}
		if np.ObjectStorePort == 0 {
			np.ObjectStorePort = 9000
		}
		if np.ObjectStorePort < 1 || np.ObjectStorePort > 65535 {
			return errors.New("network_policy.object_store_port: 1 to 65535")
		}
	}
	dbURL, err := readSecret(c.path(c.Database.URLFile), "database.url_file")
	if err != nil {
		return err
	}
	c.Database.URL = string(dbURL)
	if c.Secrets.Master, err = readSecret(c.path(c.Secrets.MasterKeyFile), "secrets.master_key_file"); err != nil {
		return err
	}
	if len(c.Secrets.Master) < 32 {
		return errors.New("secrets.master_key_file: at least 32 bytes")
	}
	if c.Secrets.Payload, err = readSecret(c.path(c.Secrets.PayloadKeyFile), "secrets.payload_key_file"); err != nil {
		return err
	}
	if len(c.Secrets.Payload) < 32 {
		return errors.New("secrets.payload_key_file: at least 32 bytes")
	}
	if err := c.loadObjectStore(); err != nil {
		return err
	}
	ns := map[string]bool{}
	for _, n := range c.Namespaces {
		if n.Name == "" || ns[n.Name] {
			return fmt.Errorf("namespace %q: empty or listed twice", n.Name)
		}
		if n.SoftCap < 0 {
			return fmt.Errorf("namespace %s: soft_cap must not be negative", n.Name)
		}
		if n.Owner != "" && !strings.HasPrefix(n.Owner, "deployment/") {
			return fmt.Errorf("namespace %s: owner must be deployment/<name>", n.Name)
		}
		if n.StartFailures == 0 {
			n.StartFailures = DefaultStartFailures
		}
		ns[n.Name] = true
	}
	if len(ns) == 0 {
		return errors.New("at least one namespace is required")
	}
	if len(c.Runtimes) == 0 {
		return errors.New("at least one runtime is required")
	}
	if c.RuntimesVersion < 1 {
		return errors.New("runtimes_version is required: a whole number from 1, raised with every change to runtimes or execd")
	}
	for name, r := range c.Runtimes {
		r.Name = name
		raw, err := os.ReadFile(c.path(r.Template))
		if err != nil {
			return fmt.Errorf("runtime %s: template: %w", name, err)
		}
		if r.InfraEgress != "" {
			b, err := os.ReadFile(c.path(r.InfraEgress))
			if err != nil {
				return fmt.Errorf("runtime %s: infra_egress: %w", name, err)
			}
			if err := yaml.UnmarshalStrict(b, &r.Infra); err != nil {
				return fmt.Errorf("runtime %s: infra_egress %s: %w", name, r.InfraEgress, err)
			}
		}
		if err := buildRuntime(r, raw, c.Execd, c.EgressProxy, ns); err != nil {
			return fmt.Errorf("runtime %s: %w", name, err)
		}
	}
	if err := checkRuntimes(c.Runtimes, c.Namespaces); err != nil {
		return err
	}
	for i, r := range c.Registries {
		h := normalRegistry(r)
		if h == "" || strings.ContainsAny(h, "/@ ") {
			return fmt.Errorf("registries: %q is not a registry host", r)
		}
		c.Registries[i] = h
	}
	if len(c.Clients) == 0 {
		return errors.New("at least one client is required")
	}
	seen := map[[32]byte]string{}
	for name, cl := range c.Clients {
		key, err := readSecret(c.path(cl.KeyFile), "client "+name+" key_file")
		if err != nil {
			return err
		}
		if len(key) < 16 {
			return fmt.Errorf("client %s: key shorter than 16 bytes", name)
		}
		cl.KeyHash = sha256.Sum256(key)
		if other, dup := seen[cl.KeyHash]; dup {
			return fmt.Errorf("clients %s and %s share a key", other, name)
		}
		seen[cl.KeyHash] = name
		if cl.Resolver {
			if len(cl.Runtimes) > 0 || cl.DefaultRuntime != "" {
				return fmt.Errorf("client %s: a resolver has no runtimes", name)
			}
			for _, rt := range cl.ResolveRuntimes {
				if c.Runtimes[rt] == nil {
					return fmt.Errorf("client %s: unknown resolve runtime %s", name, rt)
				}
			}
			continue
		}
		if cl.ImageOverride && len(c.Registries) == 0 {
			return fmt.Errorf("client %s: image_override needs registries", name)
		}
		if len(cl.ResolveRuntimes) > 0 {
			return fmt.Errorf("client %s: resolve_runtimes is for a resolver", name)
		}
		if len(cl.Runtimes) == 0 {
			return fmt.Errorf("client %s: no runtimes", name)
		}
		for _, rt := range cl.Runtimes {
			if c.Runtimes[rt] == nil {
				return fmt.Errorf("client %s: unknown runtime %s", name, rt)
			}
		}
		if cl.DefaultRuntime != "" && !contains(cl.Runtimes, cl.DefaultRuntime) {
			return fmt.Errorf("client %s: default_runtime %s is not among its runtimes", name, cl.DefaultRuntime)
		}
		if cl.DefaultRuntime == "" && len(cl.Runtimes) == 1 {
			cl.DefaultRuntime = cl.Runtimes[0]
		}
	}
	return nil
}

func (c *Config) loadObjectStore() error {
	o := &c.ObjectStore
	if o.Endpoint == "" || o.Bucket == "" {
		return errors.New("object_store.endpoint and object_store.bucket are required")
	}
	if o.Region == "" {
		o.Region = "us-east-1"
	}
	o.PresignTTL.Duration = o.PresignTTL.or(DefaultPresignTTL)
	ak, err := readSecret(c.path(o.AccessKeyFile), "object_store.access_key_file")
	if err != nil {
		return err
	}
	sk, err := readSecret(c.path(o.SealedKeyFile), "object_store.secret_key_file")
	if err != nil {
		return err
	}
	o.AccessKey, o.SealedKey = string(ak), string(sk)
	return nil
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// checkRuntimes checks what concerns several runtimes at once.
func checkRuntimes(runtimes map[string]*Runtime, namespaces []*Namespace) error {
	if len(runtimes) == 0 {
		return errors.New("at least one runtime is required")
	}
	// A gateway may trust a mesh identity to mean "a pod of this runtime",
	// so a named service account is not shared.
	accounts := map[string]string{}
	names := make([]string, 0, len(runtimes))
	for name := range runtimes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r := runtimes[name]
		if r.ServiceAccount != "default" {
			if other, dup := accounts[r.ServiceAccount]; dup {
				return fmt.Errorf("runtimes %s and %s share the service account %s", other, name, r.ServiceAccount)
			}
			accounts[r.ServiceAccount] = name
		}
	}
	return checkModelEgress(runtimes, namespaces)
}

// buildRuntime checks a runtime and fills in what follows from it, from its
// template's YAML and the execd it runs with; ns is the namespaces it may use.
func buildRuntime(r *Runtime, raw []byte, ex Execd, proxy *EgressProxy, ns map[string]bool) error {
	if strings.Trim(r.Name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" || len(r.Name) > 40 || r.Name == "" {
		return errors.New("a runtime name is lowercase letters, digits and dashes, at most 40")
	}
	if len(r.Namespaces) == 0 {
		return errors.New("no namespaces")
	}
	for _, n := range r.Namespaces {
		if !ns[n] {
			return fmt.Errorf("namespace %s is not among the configured namespaces", n)
		}
	}
	if r.Max == 0 {
		r.Max = DefaultMax
	}
	if r.Max < 0 || r.WarmCount() < 0 || r.WarmCount() > r.Max {
		return fmt.Errorf("warm (%d) must be between 0 and max (%d)", r.WarmCount(), r.Max)
	}
	if r.MaxCreatesPerMinute != nil && *r.MaxCreatesPerMinute < 1 {
		return errors.New("max_creates_per_minute must be at least 1")
	}
	if r.ExpiryDefault() > r.ExpiryMax() {
		return errors.New("expiry.default exceeds expiry.max")
	}
	if r.Execd != "" && r.Execd != "sidecar" && r.Execd != "workload" {
		return fmt.Errorf("execd %q: sidecar or workload", r.Execd)
	}
	if r.Start != "" && (r.Start != "on_bind" || !r.InWorkload()) {
		return errors.New("start: on_bind, and only with execd: workload")
	}
	for _, p := range r.Ports {
		pr, err := parsePortRange(p)
		if err != nil {
			return err
		}
		if pr.Has(ex.Port) || pr.Has(ex.Port+1) {
			return fmt.Errorf("port %s covers execd's ports %d and %d", p, ex.Port, ex.Port+1)
		}
		r.PortSet = append(r.PortSet, pr)
	}
	if err := checkNoProxy("no_proxy", r.NoProxy); err != nil {
		return err
	}
	if r.Egress != nil && r.Egress.MaxDomains < 1 {
		return errors.New("egress.max_domains: at least 1")
	}
	if r.IdlePolicy != nil {
		if r.IdlePolicy.OnIdle == "" {
			r.IdlePolicy.OnIdle = "pause"
		}
		if r.IdlePolicy.OnIdle != "pause" {
			return errors.New("idle_policy.on_idle: only pause")
		}
		if r.IdlePolicy.IdleTimeout.Duration > 0 && r.IdlePolicy.IdleTimeout.Duration < time.Minute {
			return errors.New("idle_policy.idle_timeout: at least 1m")
		}
	}
	var pd corev1.Pod
	if err := yaml.UnmarshalStrict(raw, &pd); err != nil {
		return fmt.Errorf("template %s: %w", r.Template, err)
	}
	if pd.Kind != "" && pd.Kind != "Pod" {
		return fmt.Errorf("template %s is a %s, not a Pod", r.Template, pd.Kind)
	}
	r.Pod = &pd
	if err := checkTemplate(r); err != nil {
		return fmt.Errorf("template %s: %w", r.Template, err)
	}
	r.TemplateYAML, r.ExecdSpec, r.Proxy = raw, ex, proxy
	r.Hash = podHash(raw, ex, r)
	return nil
}

// podShape is every setting kube.Render puts into a runtime's pods, and
// nothing else: its hash says whether a warm pod is the one the runtime
// makes now. A change to the pool (warm, max), lifetimes, ports or what a
// snapshot keeps leaves the warm pods alone. TestRuntimeFieldsClassified
// makes every Runtime field say whether it belongs here.
type podShape struct {
	Template          []byte
	Execd             Execd
	ExecdMode         string
	Start             string
	Container         string
	Credential        *Credential
	SnapshotVol       string
	SnapshotSize      string
	SnapshotTransport string `json:",omitempty"`
	// Empty without a proxy, so a set without one keeps its hash.
	Proxy   *EgressProxy `json:",omitempty"`
	NoProxy []string     `json:",omitempty"`
}

func podHash(template []byte, ex Execd, r *Runtime) string {
	ps := podShape{Template: template, Execd: ex, ExecdMode: r.Execd, Start: r.Start, Container: r.Container,
		Credential: r.Credential}
	if r.Proxy != nil {
		ps.Proxy, ps.NoProxy = r.Proxy, r.NoProxy
	}
	if r.Snapshot != nil {
		ps.SnapshotTransport = r.Snapshot.Transport
		ps.SnapshotVol, ps.SnapshotSize = r.Snapshot.Volume, strconv.FormatInt(r.MaxBytes, 10)
	}
	b, _ := json.Marshal(ps)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])[:16]
}

func parsePortRange(s string) (PortRange, error) {
	from, to, isRange := strings.Cut(strings.TrimSpace(s), "-")
	a, err := strconv.Atoi(from)
	if err != nil || a < 1 || a > 65535 {
		return PortRange{}, fmt.Errorf("port %q: not a port or range", s)
	}
	if !isRange {
		return PortRange{a, a}, nil
	}
	b, err := strconv.Atoi(to)
	if err != nil || b < a || b > 65535 {
		return PortRange{}, fmt.Errorf("port %q: not a port or range", s)
	}
	return PortRange{a, b}, nil
}

// Reserved names the service adds to every pod.
const (
	ExecdContainer        = "execd"
	RestoreContainer      = "restore"
	ExecdTmpVolume        = "sandbox-execd-tmp"
	ExecdBinVolume        = "sandbox-execd-bin"
	ExecdInstallContainer = "execd-install"
)

// checkTemplate refuses what a sandbox pod must not have, and finds the
// workload container, its user and the snapshot volume.
func checkTemplate(r *Runtime) error {
	pd := r.Pod
	s := &pd.Spec
	switch {
	case len(s.Containers) == 0:
		return errors.New("no container")
	case s.HostNetwork || s.HostPID || s.HostIPC:
		return errors.New("hostNetwork, hostPID and hostIPC are refused")
	case s.AutomountServiceAccountToken != nil && *s.AutomountServiceAccountToken:
		return errors.New("automountServiceAccountToken: true is refused")
	}
	for _, v := range s.Volumes {
		if v.HostPath != nil {
			return fmt.Errorf("volume %s: hostPath is refused", v.Name)
		}
		if v.Name == ExecdTmpVolume || v.Name == ExecdBinVolume {
			return fmt.Errorf("volume name %s is reserved", v.Name)
		}
	}
	all := append(append([]corev1.Container{}, s.InitContainers...), s.Containers...)
	for _, ct := range all {
		if ct.Name == ExecdContainer || ct.Name == RestoreContainer || ct.Name == ExecdInstallContainer {
			return fmt.Errorf("container name %s is reserved", ct.Name)
		}
		if sc := ct.SecurityContext; sc != nil {
			if sc.Privileged != nil && *sc.Privileged {
				return fmt.Errorf("container %s: privileged is refused", ct.Name)
			}
			if sc.Capabilities != nil && len(sc.Capabilities.Add) > 0 {
				return fmt.Errorf("container %s: added capabilities are refused", ct.Name)
			}
		}
	}
	if s.DeprecatedServiceAccount != "" && s.DeprecatedServiceAccount != s.ServiceAccountName {
		return errors.New("serviceAccount is deprecated: set serviceAccountName")
	}
	r.ServiceAccount = s.ServiceAccountName
	if r.ServiceAccount == "" {
		r.ServiceAccount = "default"
	}
	r.Workload = -1
	for i, ct := range s.Containers {
		if ct.Name == r.Container || (r.Container == "" && len(s.Containers) == 1) {
			r.Workload = i
		}
	}
	if r.Workload < 0 {
		return fmt.Errorf("no workload container (set container: to one of %s)", names(s.Containers))
	}
	w := s.Containers[r.Workload]
	r.Container = w.Name
	if r.InWorkload() && len(w.Command) == 0 {
		return errors.New("execd: workload needs the workload container's command in the template (execd starts it)")
	}
	uid, gid := int64(-1), int64(-1)
	if psc := s.SecurityContext; psc != nil {
		if psc.RunAsUser != nil {
			uid = *psc.RunAsUser
		}
		if psc.RunAsGroup != nil {
			gid = *psc.RunAsGroup
		}
	}
	if sc := w.SecurityContext; sc != nil {
		if sc.RunAsUser != nil {
			uid = *sc.RunAsUser
		}
		if sc.RunAsGroup != nil {
			gid = *sc.RunAsGroup
		}
	}
	if uid <= 0 {
		return errors.New("the workload's user must be set (runAsUser, not root): execd runs as it to read the files")
	}
	if gid < 0 {
		gid = uid
	}
	r.UID, r.GID = uid, gid
	if r.Credential != nil {
		if r.Credential.Env == "" {
			return errors.New("credential.env is required")
		}
		if r.Credential.Container == "" {
			r.Credential.Container = w.Name
		}
		found := false
		for _, ct := range s.Containers {
			found = found || ct.Name == r.Credential.Container
		}
		if !found {
			return fmt.Errorf("credential.container %s is not in the template", r.Credential.Container)
		}
	}
	if r.Snapshot != nil {
		sn := r.Snapshot
		if sn.Transport != "" && sn.Transport != "execd" {
			return errors.New("snapshot.transport must be execd or omitted")
		}
		if sn.Transport == "execd" && (!r.InWorkload() || r.Start != "on_bind") {
			return errors.New("snapshot.transport execd requires execd: workload and start: on_bind")
		}
		var vol *corev1.Volume
		for i := range s.Volumes {
			if s.Volumes[i].Name == sn.Volume {
				vol = &s.Volumes[i]
			}
		}
		if vol == nil || vol.EmptyDir == nil {
			return fmt.Errorf("snapshot.volume %q must be an emptyDir volume of the template", sn.Volume)
		}
		for _, m := range w.VolumeMounts {
			if m.Name == sn.Volume && m.SubPath == "" {
				r.SnapshotMount = m.MountPath
			}
		}
		if r.SnapshotMount == "" {
			return fmt.Errorf("snapshot.volume %s is not mounted (whole) in the workload container", sn.Volume)
		}
		if len(sn.Include) == 0 {
			return errors.New("snapshot.include is empty")
		}
		for _, p := range append(append([]string{}, sn.Include...), sn.Exclude...) {
			if err := checkRelPath(p); err != nil {
				return fmt.Errorf("snapshot: %w", err)
			}
		}
		size := sn.MaxSize
		if size == "" {
			size = DefaultSnapshotSize
		}
		q, err := resource.ParseQuantity(size)
		if err != nil || q.Value() <= 0 {
			return fmt.Errorf("snapshot.max_size %q: not a size", size)
		}
		r.MaxBytes = q.Value()
	}
	return nil
}

// checkRelPath accepts a path relative to the snapshot volume: no leading
// slash, no "..", no quotes or newlines (it reaches a shell as data).
func checkRelPath(p string) error {
	switch {
	case p == "":
		return errors.New("empty path")
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("%q: paths are relative to the volume", p)
	case strings.ContainsAny(p, "'\"\\\n\r\t`$"):
		return fmt.Errorf("%q: quotes, backslashes, $ and control characters are refused", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("%q: .. is refused", p)
		}
	}
	return nil
}

func names(cs []corev1.Container) string {
	var n []string
	for _, c := range cs {
		n = append(n, c.Name)
	}
	sort.Strings(n)
	return strings.Join(n, ", ")
}

// Namespace returns the named namespace.
func (c *Config) Namespace(name string) *Namespace {
	for _, n := range c.Namespaces {
		if n.Name == name {
			return n
		}
	}
	return nil
}

// ClientByKey finds the client holding key.
func (c *Config) ClientByKey(key string) (string, *Client) {
	h := sha256.Sum256([]byte(key))
	for name, cl := range c.Clients {
		if subtle.ConstantTimeCompare(cl.KeyHash[:], h[:]) == 1 {
			return name, cl
		}
	}
	return "", nil
}

// RegistryOf is the registry host of an image reference, as Docker reads
// one: the first path component when it has a dot or a port or is
// localhost, else Docker Hub. Docker Hub's names all become docker.io.
func RegistryOf(image string) string {
	first, _, ok := strings.Cut(image, "/")
	if !ok || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		return "docker.io"
	}
	return normalRegistry(first)
}

func normalRegistry(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "index.docker.io" || h == "registry-1.docker.io" {
		return "docker.io"
	}
	return h
}

// ImageAllowed reports whether image may run as an override: a plain
// reference (a tag or a digest) from one of the registries.
func (c *Config) ImageAllowed(image string) bool {
	if image == "" || strings.ContainsAny(image, " \t\n") || strings.Contains(image, "://") {
		return false
	}
	return slices.Contains(c.Registries, RegistryOf(image))
}

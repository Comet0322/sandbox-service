// Package api serves the lifecycle API: OpenSandbox's /v1 for what the
// service implements, with the client's API key in OPEN-SANDBOX-API-KEY.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/objstore"
	"github.com/Comet0322/sandbox-service/internal/runtimes"
	"github.com/Comet0322/sandbox-service/internal/secret"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// sdkEgressPort is OpenSandbox's egress sidecar port (DEFAULT_EGRESS_PORT).
const sdkEgressPort = 18080

// RouteTicketHeader carries the gateway's route token.
// sdkDefaultEntrypoint is what OpenSandbox's SDKs send when the caller gives
// none, so it counts as no entrypoint, like an absent or empty one.
var sdkDefaultEntrypoint = []string{"tail", "-f", "/dev/null"}

// otherEntrypoint reports whether a create asks for an entrypoint the
// runtime would not run.
func otherEntrypoint(asked, runtime []string) bool {
	return len(asked) > 0 && !slices.Equal(asked, sdkDefaultEntrypoint) && !slices.Equal(asked, runtime)
}

const RouteTicketHeader = "Sandbox-Route-Token"

type Engine interface {
	Nudge()
	// PodLive reports whether the watch shows pod name as the only live pod
	// of the service in ns with this IP.
	PodLive(ns, name, ip string) bool
	// RuntimeUnhealthy says why the runtime takes no new pods for
	// sandboxes, "" when it does.
	RuntimeUnhealthy(rt *config.Runtime) string
}

type Server struct {
	cfg  *config.Config
	rts  *runtimes.Source
	st   *store.Store
	keys *secret.Keys
	obj  *objstore.Store
	eng  Engine
	kc   PodReader
	log  *slog.Logger
	now  func() time.Time
}

// New makes the API. Runtime settings come from rts, never from cfg's
// runtimes (ADR 0005); cfg gives the clients.
func New(cfg *config.Config, rts *runtimes.Source, st *store.Store, keys *secret.Keys, obj *objstore.Store, eng Engine, kc PodReader, log *slog.Logger) *Server {
	return &Server{cfg: cfg, rts: rts, st: st, keys: keys, obj: obj, eng: eng, kc: kc, log: log, now: time.Now}
}

// Handler routes /v1.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.lifecycle(mux)
	mux.HandleFunc("GET /v1/sandboxes", s.auth(s.list))
	mux.HandleFunc("GET /v1/live-pods", s.auth(s.livePods))
	mux.HandleFunc("GET /v1/sandboxes/{id}", s.auth(s.get))
	mux.HandleFunc("GET /v1/sandboxes/{id}/endpoints/{port}", s.auth(s.endpoint))
	mux.HandleFunc("POST /v1/sandboxes/{id}/snapshots", s.auth(s.createSnapshot))
	mux.HandleFunc("GET /v1/snapshots", s.auth(s.listSnapshots))
	mux.HandleFunc("GET /v1/snapshots/{id}", s.auth(s.getSnapshot))
	mux.HandleFunc("DELETE /v1/snapshots/{id}", s.auth(s.deleteSnapshot))
	mux.HandleFunc("GET /v1/resolve", s.resolverAuth(s.resolve))
	mux.HandleFunc("POST /v1/resolve", s.resolverAuth(s.resolveToken))
	mux.HandleFunc("/v1/", s.auth(func(w http.ResponseWriter, r *http.Request, _ string, _ *config.Client) {
		writeErr(w, http.StatusNotImplemented, "NOT_IMPLEMENTED", r.Method+" "+r.URL.Path+" is not supported by this sandbox service")
	}))
	return mux
}

type handler func(w http.ResponseWriter, r *http.Request, client string, cl *config.Client)

func (s *Server) auth(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("OPEN-SANDBOX-API-KEY")
		if key == "" {
			key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		name, cl := s.cfg.ClientByKey(key)
		if key == "" || cl == nil {
			writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "a valid OPEN-SANDBOX-API-KEY is required")
			return
		}
		if cl.Resolver {
			writeErr(w, http.StatusForbidden, "FORBIDDEN", "a resolver may only use /v1/resolve")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		h(w, r, name, cl)
	}
}

// resolverAuth admits resolver clients only.
func (s *Server) resolverAuth(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("OPEN-SANDBOX-API-KEY")
		if key == "" {
			key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		name, cl := s.cfg.ClientByKey(key)
		if key == "" || cl == nil {
			writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "a valid OPEN-SANDBOX-API-KEY is required")
			return
		}
		if !cl.Resolver {
			writeErr(w, http.StatusForbidden, "FORBIDDEN", "only a resolver client may resolve")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		h(w, r, name, cl)
	}
}

// ---- JSON shapes ----------------------------------------------------------
//
// Every response body is one of these types; api/opensandbox holds the
// schemas of OpenSandbox's spec they must match, and schema_test.go checks
// them. The spec's extensions are a map of strings: they are typed
// map[string]string here so a number can never slip into one again (it
// broke OpenSandbox's Python SDK, whose models are strict).

type status struct {
	State            string `json:"state"`
	Reason           string `json:"reason,omitempty"`
	Message          string `json:"message,omitempty"`
	LastTransitionAt string `json:"lastTransitionAt"`
}

type imageSpec struct {
	URI string `json:"uri"`
}

type sandboxJSON struct {
	ID            string            `json:"id"`
	Image         *imageSpec        `json:"image,omitempty"`
	SnapshotID    string            `json:"snapshotId,omitempty"`
	Status        status            `json:"status"`
	Metadata      map[string]string `json:"metadata"`
	Extensions    map[string]string `json:"extensions"`
	Entrypoint    []string          `json:"entrypoint"`
	NetworkPolicy *networkPolicy    `json:"networkPolicy,omitempty"`
	ExpiresAt     string            `json:"expiresAt,omitempty"`
	CreatedAt     string            `json:"createdAt"`
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (s *Server) sandboxJSON(sb *store.Sandbox, withCredential bool) sandboxJSON {
	rt := s.rts.Get(sb.Runtime)
	out := sandboxJSON{
		ID:         sb.ID,
		Status:     status{State: sb.State, Reason: sb.Reason, Message: sb.Message, LastTransitionAt: ts(sb.TransitionAt)},
		Metadata:   sb.Metadata,
		Extensions: map[string]string{"runtime": sb.Runtime, "generation": strconv.Itoa(sb.Generation), "revision": strconv.FormatInt(sb.Revision, 10)},
		Entrypoint: []string{},
		CreatedAt:  ts(sb.CreatedAt),
	}
	if rt != nil {
		out.Image = &imageSpec{URI: rt.Image()}
		out.Entrypoint = rt.Entrypoint()
		if sb.Image != nil {
			out.Entrypoint = sb.Image.Entrypoint
			if sb.Image.URI != "" {
				out.Image.URI = sb.Image.URI
			}
		}
		if withCredential && rt.Credential != nil && sb.Pod != "" && (sb.State == store.Running || sb.State == store.Pending || sb.State == store.Resuming) {
			out.Extensions["credential"] = s.keys.Credential(sb.Pod)
		}
	}
	if len(sb.EgressDomains) > 0 {
		out.NetworkPolicy = &networkPolicy{DefaultAction: "deny"}
		for _, d := range sb.EgressDomains {
			out.NetworkPolicy.Egress = append(out.NetworkPolicy.Egress, networkRule{Action: "allow", Target: d})
		}
	}
	if sb.Namespace != "" {
		out.Extensions["namespace"] = sb.Namespace
	}
	if sb.ExpiresAt != nil {
		out.ExpiresAt = ts(*sb.ExpiresAt)
	}
	if out.Metadata == nil {
		out.Metadata = map[string]string{}
	}
	return out
}

// snapshotJSON carries extensions (runtime, sizeBytes, expiresAt) though the
// spec's Snapshot has none and allows no other property: a deviation the
// SDKs tolerate (they ignore unknown snapshot fields), listed in
// schema_test.go.
type snapshotJSON struct {
	ID         string            `json:"id"`
	SandboxID  string            `json:"sandboxId"`
	Name       string            `json:"name,omitempty"`
	Mode       string            `json:"mode"`
	Status     status            `json:"status"`
	CreatedAt  string            `json:"createdAt"`
	Extensions map[string]string `json:"extensions,omitempty"`
}

func snapJSON(sn *store.Snapshot) snapshotJSON {
	out := snapshotJSON{ID: sn.ID, SandboxID: sn.SandboxID, Name: sn.Name, Mode: "full",
		Status:    status{State: sn.State, Reason: sn.Reason, Message: sn.Message, LastTransitionAt: ts(sn.TransitionAt)},
		CreatedAt: ts(sn.CreatedAt), Extensions: map[string]string{"runtime": sn.Runtime}}
	if sn.Size != nil {
		out.Extensions["sizeBytes"] = strconv.FormatInt(*sn.Size, 10)
	}
	if sn.ExpiresAt != nil {
		out.Extensions["expiresAt"] = ts(*sn.ExpiresAt)
	}
	return out
}

type listSandboxesJSON struct {
	Items      []sandboxJSON `json:"items"`
	Pagination pagination    `json:"pagination"`
}

type listSnapshotsJSON struct {
	Items      []snapshotJSON `json:"items"`
	Pagination pagination     `json:"pagination"`
}

type renewJSON struct {
	ExpiresAt string `json:"expiresAt"`
}

type endpointJSON struct {
	Endpoint string            `json:"endpoint"`
	Headers  map[string]string `json:"headers,omitempty"`
}

type errorJSON struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type pagination struct {
	Page        int  `json:"page"`
	PageSize    int  `json:"pageSize"`
	TotalItems  int  `json:"totalItems"`
	TotalPages  int  `json:"totalPages"`
	HasNextPage bool `json:"hasNextPage"`
}

func paging(r *http.Request) (int, int) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 200 {
		size = 200
	}
	return page, size
}

func pages(page, size, total int) pagination {
	tp := (total + size - 1) / size
	return pagination{Page: page, PageSize: size, TotalItems: total, TotalPages: tp, HasNextPage: page < tp}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, kind, msg string) {
	writeJSON(w, code, errorJSON{Code: kind, Message: msg})
}

func (s *Server) internal(w http.ResponseWriter, what string, err error) {
	if lifecycleError(w, err) {
		return
	}
	s.log.Error("api error", "what", what, "error", err.Error())
	writeErr(w, http.StatusInternalServerError, "INTERNAL", what+" failed")
}

// ---- create -----------------------------------------------------------------

type createRequest struct {
	Image *struct {
		URI  string          `json:"uri"`
		Auth json.RawMessage `json:"auth"`
	} `json:"image"`
	SnapshotID       string            `json:"snapshotId"`
	TemplateID       string            `json:"templateId"`
	Platform         json.RawMessage   `json:"platform"`
	Timeout          *int64            `json:"timeout"`
	ResourceLimits   json.RawMessage   `json:"resourceLimits"`
	ResourceRequests json.RawMessage   `json:"resourceRequests"`
	Env              map[string]string `json:"env"`
	Metadata         map[string]string `json:"metadata"`
	Lifecycle        *struct {
		IdlePolicy    *store.IdlePolicy    `json:"idlePolicy"`
		RenewalPolicy *store.RenewalPolicy `json:"renewalPolicy"`
		PreStart      json.RawMessage      `json:"preStart"`
		Periodic      json.RawMessage      `json:"periodic"`
	} `json:"lifecycle"`
	Entrypoint      []string        `json:"entrypoint"`
	NetworkPolicy   json.RawMessage `json:"networkPolicy"`
	CredentialProxy *struct {
		Enabled bool `json:"enabled"`
	} `json:"credentialProxy"`
	SecureAccess bool            `json:"secureAccess"`
	Volumes      json.RawMessage `json:"volumes"`
	// Extensions is a map of strings in the spec; it is read leniently (any
	// JSON values), and only "runtime", a string, is used. Responses are
	// strict.
	Extensions map[string]any `json:"extensions"`
}

func present(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return t != "" && t != "null" && t != "[]" && t != "{}"
}

func (s *Server) create(w http.ResponseWriter, r *http.Request, client string, cl *config.Client, f *store.Fence) {
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "the body is not a create request: "+err.Error())
		return
	}
	bad := func(msg string) { writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", msg) }
	rtName := cl.DefaultRuntime
	if v, ok := req.Extensions["runtime"].(string); ok && v != "" {
		rtName = v
	}
	if rtName == "" {
		bad("extensions.runtime is required: this client has no default runtime")
		return
	}
	allowed := false
	for _, n := range cl.Runtimes {
		allowed = allowed || n == rtName
	}
	rt := s.rts.Get(rtName)
	if !allowed || rt == nil {
		writeErr(w, http.StatusForbidden, "FORBIDDEN", "runtime "+rtName+" is not available to this client")
		return
	}
	switch {
	case req.TemplateID != "":
		bad("templateId is not supported: the runtime defines the pod")
		return
	case present(req.Volumes):
		bad("volumes are not supported: the runtime defines the pod's volumes")
		return
	case req.CredentialProxy != nil && req.CredentialProxy.Enabled:
		bad("credentialProxy is not supported")
		return
	case req.SecureAccess:
		bad("secureAccess is not supported: the gateway always requires a route token")
		return
	case present(req.Platform):
		bad("platform is not supported")
		return
	case req.Lifecycle != nil && (present(req.Lifecycle.PreStart) || present(req.Lifecycle.Periodic)):
		bad("lifecycle hooks are not supported")
		return
	}
	image, code, msg := s.workloadImage(&req, rt, cl)
	if code != 0 {
		kind := "INVALID_REQUEST"
		if code == http.StatusForbidden {
			kind = "FORBIDDEN"
		}
		writeErr(w, code, kind, msg)
		return
	}
	res := workloadResources(rt)
	if err := checkResources("resourceLimits", req.ResourceLimits, sdkDefaultLimits, res.Limits, true, rt.Name); err != nil {
		bad(err.Error())
		return
	}
	if err := checkResources("resourceRequests", req.ResourceRequests, nil, res.Requests, false, rt.Name); err != nil {
		bad(err.Error())
		return
	}
	egress, err := parseEgress(req.NetworkPolicy, rt.Egress)
	if err != nil {
		bad(err.Error())
		return
	}
	if !s.healthy(w, rt) {
		return
	}
	now := s.now()
	sb := &store.Sandbox{ID: "sbx" + secret.RandomID(12), Client: client, Runtime: rt.Name, State: store.Pending,
		Metadata: req.Metadata, EgressDomains: egress, Image: image, CreatedAt: now, TransitionAt: now, LastActivityAt: now}
	if sb.Metadata == nil {
		sb.Metadata = map[string]string{}
	}
	for k, v := range sb.Metadata {
		if len(k) > 253 || len(v) > 1024 {
			bad("metadata keys are at most 253 characters, values 1024")
			return
		}
	}
	exp := rt.ExpiryDefault()
	if req.Timeout != nil {
		if *req.Timeout < 60 {
			bad("timeout is at least 60 seconds")
			return
		}
		exp = time.Duration(*req.Timeout) * time.Second
		if exp > rt.ExpiryMax() {
			bad(fmt.Sprintf("timeout exceeds the runtime's maximum of %s", rt.ExpiryMax()))
			return
		}
	}
	at := now.Add(exp)
	sb.ExpiresAt = &at
	if req.SnapshotID != "" {
		sn, err := s.st.GetSnapshot(r.Context(), req.SnapshotID, client)
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", "snapshot "+req.SnapshotID+" not found")
			return
		}
		if err != nil {
			s.internal(w, "read the snapshot", err)
			return
		}
		if sn.State != store.SnapReady || sn.Runtime != rt.Name {
			writeErr(w, http.StatusConflict, "CONFLICT", "snapshot "+sn.ID+" is not a ready snapshot of runtime "+rt.Name)
			return
		}
		sb.RestoreSnapshot = sn.ID
	}
	if req.Lifecycle != nil && req.Lifecycle.IdlePolicy != nil {
		ip := req.Lifecycle.IdlePolicy
		if ip.IdleTimeoutSeconds > 0 {
			if rt.Snapshot == nil {
				bad("idlePolicy needs a runtime that keeps snapshots")
				return
			}
			if ip.IdleTimeoutSeconds < 60 {
				bad("idlePolicy.idleTimeoutSeconds is at least 60")
				return
			}
			if ip.OnIdle != "" && ip.OnIdle != "pause" {
				bad("idlePolicy.onIdle: only pause")
				return
			}
		}
		if ip.ActiveProbe != nil && (ip.ActiveProbe.Port < 1 || ip.ActiveProbe.Port > 65535 || !strings.HasPrefix(ip.ActiveProbe.Path, "/")) {
			bad("idlePolicy.activeProbe needs a port and an absolute path")
			return
		}
		sb.IdlePolicy = ip
	} else if rt.IdlePolicy != nil && rt.Snapshot != nil {
		sb.IdlePolicy = &store.IdlePolicy{IdleTimeoutSeconds: int(rt.IdlePolicy.IdleTimeout.Seconds()), OnIdle: "pause",
			WakeOnAccess: rt.IdlePolicy.WakeOnAccess}
	}
	if req.Lifecycle != nil && req.Lifecycle.RenewalPolicy != nil {
		if req.Lifecycle.RenewalPolicy.ExtendSeconds < 60 {
			bad("renewalPolicy.extendSeconds is at least 60")
			return
		}
		sb.RenewalPolicy = req.Lifecycle.RenewalPolicy
	}
	if len(req.Env) > 0 {
		raw, _ := json.Marshal(req.Env)
		sealed, err := s.keys.Seal(raw, sb.ID)
		if err != nil {
			s.internal(w, "seal env", err)
			return
		}
		sb.EnvSealed = sealed
	}
	var got *store.Sandbox
	if f != nil {
		key := singleHeader(r, "Idempotency-Key")
		if !f.Matches(sb) || key == "" || len(key) > 256 {
			bad("fenced create requires matching scope, runtime and an idempotency key of at most 256 bytes")
			return
		}
		got, err = s.st.InsertFenced(r.Context(), *f, sb, key)
	} else {
		got, err = s.st.InsertSandbox(r.Context(), sb, r.Header.Get("Idempotency-Key"))
	}
	if err != nil {
		s.internal(w, "record the sandbox", err)
		return
	}
	if got.ID != sb.ID && got.Client == client {
		// The same idempotency key: the sandbox created earlier.
		writeJSON(w, http.StatusAccepted, s.sandboxJSON(got, true))
		return
	}
	s.log.Info("sandbox requested", "audit", true, "sandbox", sb.ID, "client", client, "runtime", rt.Name, "restore", sb.RestoreSnapshot)
	s.eng.Nudge()
	writeJSON(w, http.StatusAccepted, s.sandboxJSON(got, true))
}

// workloadImage reads a create's image and entrypoint: nil runs the
// runtime's workload. Another image, or another entrypoint, needs a client
// with image_override (403), except that an entrypoint alone stays PR0's
// 400 for a client without it. An image of its own needs an entrypoint
// (OpenSandbox's rule), taken literally, SDK default included; an
// entrypoint alone runs the runtime's image. The code is 0 when the
// request is acceptable.
func (s *Server) workloadImage(req *createRequest, rt *config.Runtime, cl *config.Client) (*store.WorkloadImage, int, string) {
	uri := ""
	if req.Image != nil && req.Image.URI != rt.Image() {
		uri = req.Image.URI
	}
	switch {
	case uri != "" && !cl.ImageOverride:
		return nil, http.StatusForbidden, fmt.Sprintf("image %s is not the image of runtime %s (%s), and this client may not override it", uri, rt.Name, rt.Image())
	case uri == "" && otherEntrypoint(req.Entrypoint, rt.Entrypoint()) && !cl.ImageOverride:
		return nil, http.StatusBadRequest, fmt.Sprintf("entrypoint %q is not the entrypoint of runtime %s (%q)", req.Entrypoint, rt.Name, rt.Entrypoint())
	case req.Image != nil && present(req.Image.Auth):
		return nil, http.StatusBadRequest, "image.auth is not supported: images are pulled with the runtime's pull secrets"
	case uri != "" && !s.cfg.ImageAllowed(uri):
		return nil, http.StatusBadRequest, fmt.Sprintf("image %s: registry %s is not allowed (registries: %s)", uri, config.RegistryOf(uri), strings.Join(s.cfg.Registries, ", "))
	case uri != "" && len(req.Entrypoint) == 0:
		return nil, http.StatusBadRequest, "entrypoint is required with an image of the sandbox's own"
	case uri != "":
		return &store.WorkloadImage{URI: uri, Entrypoint: req.Entrypoint}, 0, ""
	case otherEntrypoint(req.Entrypoint, rt.Entrypoint()):
		return &store.WorkloadImage{Entrypoint: req.Entrypoint}, 0, ""
	}
	return nil, 0, ""
}

// healthy refuses with 503 a new sandbox pod of an unhealthy runtime.
func (s *Server) healthy(w http.ResponseWriter, rt *config.Runtime) bool {
	why := s.eng.RuntimeUnhealthy(rt)
	if why == "" {
		return true
	}
	writeErr(w, http.StatusServiceUnavailable, "RUNTIME_UNHEALTHY", "runtime "+rt.Name+" is unhealthy: "+why)
	return false
}

// ---- resolve ------------------------------------------------------------------

type resolveJSON struct {
	SandboxID      string            `json:"sandboxId"`
	Client         string            `json:"client"`
	Runtime        string            `json:"runtime"`
	ServiceAccount string            `json:"serviceAccount"`
	Namespace      string            `json:"namespace"`
	Pod            string            `json:"pod"`
	Metadata       map[string]string `json:"metadata"`
	Generation     int               `json:"generation"`
	State          string            `json:"state"`
	// Egress is the sandbox's policy, in an answer by proxy token only.
	Egress *resolveEgressJSON `json:"egress,omitempty"`
}

type resolveEgressJSON struct {
	Domains []string `json:"domains"`
}

// resolve answers which sandbox a pod address belongs to, for a gateway
// that identifies callers by their network identity. Every call reads the
// store and the watch afresh: pod IPs are reused. Only a Running sandbox
// whose bound pod is, live, the only one with the address resolves; every
// other case is 404, so a caller denies.
func (s *Server) resolve(w http.ResponseWriter, r *http.Request, _ string, cl *config.Client) {
	ns, rawIP := r.URL.Query().Get("namespace"), r.URL.Query().Get("ip")
	addr, err := netip.ParseAddr(rawIP)
	if err != nil || !validNamespace(ns) || addr.Zone() != "" {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "namespace and ip are required")
		return
	}
	ip := addr.Unmap().String()
	sb, err := s.st.SandboxAt(r.Context(), ns, ip)
	// A runtime outside the resolver's scope is not its business: 404, like
	// any address it may not know about.
	if errors.Is(err, store.ErrNotFound) || (err == nil && ((len(cl.ResolveRuntimes) > 0 && !slices.Contains(cl.ResolveRuntimes, sb.Runtime)) || !s.eng.PodLive(ns, sb.Pod, ip))) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "no running sandbox has this address")
		return
	}
	if err != nil {
		s.internal(w, "resolve", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.resolveJSON(sb))
}

func (s *Server) resolveJSON(sb *store.Sandbox) resolveJSON {
	out := resolveJSON{SandboxID: sb.ID, Client: sb.Client, Runtime: sb.Runtime, Namespace: sb.Namespace, Pod: sb.Pod,
		Metadata: sb.Metadata, Generation: sb.Generation, State: sb.State}
	if rt := s.rts.Get(sb.Runtime); rt != nil {
		out.ServiceAccount = rt.ServiceAccount
	}
	if out.Metadata == nil {
		out.Metadata = map[string]string{}
	}
	return out
}

type resolveTokenRequest struct {
	ProxyTicket string `json:"proxyToken"`
	SourceIP    string `json:"sourceIp"`
}

// resolveToken answers which sandbox an egress proxy token belongs to, and
// the domains it may reach, for the proxy. The token names the pod; the
// pod's bound sandbox must be Running, and the address the proxy saw must
// be that pod's, live. Every other case is 404, and nothing echoes the
// token. It comes in the body, so no URL or access log carries it.
func (s *Server) resolveToken(w http.ResponseWriter, r *http.Request, _ string, cl *config.Client) {
	var req resolveTokenRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.ProxyTicket == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "proxyToken and sourceIp are required")
		return
	}
	addr, err := netip.ParseAddr(req.SourceIP)
	if err != nil || addr.Zone() != "" {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "proxyToken and sourceIp are required")
		return
	}
	ip := addr.Unmap().String()
	notFound := func() { writeErr(w, http.StatusNotFound, "NOT_FOUND", "no running sandbox has this token and address") }
	pod, err := s.keys.ParseEgress(req.ProxyTicket)
	if err != nil {
		notFound()
		return
	}
	sb, err := s.st.SandboxOnPod(r.Context(), pod)
	if errors.Is(err, store.ErrNotFound) {
		notFound()
		return
	}
	if err != nil {
		s.internal(w, "resolve", err)
		return
	}
	if sb.PodIP != ip || (len(cl.ResolveRuntimes) > 0 && !slices.Contains(cl.ResolveRuntimes, sb.Runtime)) ||
		!s.eng.PodLive(sb.Namespace, sb.Pod, ip) {
		notFound()
		return
	}
	out := s.resolveJSON(sb)
	out.Egress = &resolveEgressJSON{Domains: sb.EgressDomains}
	if out.Egress.Domains == nil {
		out.Egress.Domains = []string{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// validNamespace: a DNS-1123 label, as Kubernetes names namespaces.
func validNamespace(ns string) bool {
	if ns == "" || len(ns) > 63 {
		return false
	}
	for i, c := range ns {
		alnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !alnum && (c != '-' || i == 0 || i == len(ns)-1) {
			return false
		}
	}
	return true
}

// ---- read, list, delete, metadata -----------------------------------------

func (s *Server) load(w http.ResponseWriter, r *http.Request, client string) (*store.Sandbox, bool) {
	sb, err := s.st.GetSandbox(r.Context(), r.PathValue("id"), client)
	if errors.Is(err, store.ErrNotFound) || (err == nil && sb.State == store.Terminated) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "sandbox "+r.PathValue("id")+" not found")
		return nil, false
	}
	if err != nil {
		s.internal(w, "read the sandbox", err)
		return nil, false
	}
	return sb, true
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, client string, _ *config.Client) {
	if sb, ok := s.load(w, r, client); ok {
		writeJSON(w, http.StatusOK, s.sandboxJSON(sb, true))
	}
}

func parseMetadataFilter(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range vals {
		if len(v) > 0 {
			out[k] = v[len(v)-1]
		}
	}
	return out, nil
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, client string, _ *config.Client) {
	q := r.URL.Query()
	states := q["state"]
	if len(states) == 0 {
		states = []string{store.Pending, store.Running, store.Pausing, store.Paused, store.Resuming, store.Stopping, store.Failed}
	}
	meta, err := parseMetadataFilter(q.Get("metadata"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "metadata filter: "+err.Error())
		return
	}
	page, size := paging(r)
	sbs, total, err := s.st.ListSandboxes(r.Context(), client, states, meta, page, size)
	if err != nil {
		s.internal(w, "list sandboxes", err)
		return
	}
	items := make([]sandboxJSON, 0, len(sbs))
	for _, sb := range sbs {
		items = append(items, s.sandboxJSON(sb, false))
	}
	writeJSON(w, http.StatusOK, listSandboxesJSON{Items: items, Pagination: pages(page, size, total)})
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request, client string, _ *config.Client, f *store.Fence) {
	sb, ok := s.load(w, r, client)
	if !ok {
		return
	}
	if f != nil {
		s.transition(w, r, f, sb, store.Stopping)
		return
	}
	if sb.State != store.Stopping {
		from := []string{store.Pending, store.Running, store.Pausing, store.Paused, store.Resuming, store.Failed}
		if _, err := s.st.Transition(r.Context(), sb.ID, client, from, store.Stopping, "DELETED", "deleted by its client", false); err != nil {
			s.internal(w, "delete the sandbox", err)
			return
		}
		s.log.Info("sandbox delete requested", "audit", true, "sandbox", sb.ID, "client", client)
		s.eng.Nudge()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) patchMetadata(w http.ResponseWriter, r *http.Request, client string, _ *config.Client, f *store.Fence) {
	var patch map[string]*string
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "the body is a JSON object of string or null values")
		return
	}
	var sb *store.Sandbox
	var err error
	if f != nil {
		if _, ok := patch[f.ScopeKey]; ok {
			writeErr(w, 400, "INVALID_REQUEST", "lifecycle scope is immutable")
			return
		}
		sb, err = s.st.FencedMetadata(r.Context(), *f, r.PathValue("id"), patch)
	} else {
		sb, err = s.st.PatchMetadata(r.Context(), r.PathValue("id"), client, patch)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "sandbox not found")
		return
	}
	if err != nil {
		s.internal(w, "patch metadata", err)
		return
	}
	writeJSON(w, http.StatusOK, s.sandboxJSON(sb, false))
}

// ---- pause, resume, renew ---------------------------------------------------

func (s *Server) pause(w http.ResponseWriter, r *http.Request, client string, _ *config.Client, f *store.Fence) {
	sb, ok := s.load(w, r, client)
	if !ok {
		return
	}
	if rt := s.rts.Get(sb.Runtime); rt == nil || rt.Snapshot == nil {
		writeErr(w, http.StatusConflict, "CONFLICT", "runtime "+sb.Runtime+" keeps no snapshot, so its sandboxes cannot pause")
		return
	}
	if f != nil {
		s.transition(w, r, f, sb, store.Pausing)
		return
	}
	switch sb.State {
	case store.Pausing, store.Paused:
	case store.Running:
		ok, err := s.st.Transition(r.Context(), sb.ID, client, []string{store.Running}, store.Pausing, "", "", false)
		if err != nil {
			s.internal(w, "pause", err)
			return
		}
		if !ok {
			writeErr(w, http.StatusConflict, "CONFLICT", "the sandbox changed state; try again")
			return
		}
		s.log.Info("pause requested", "audit", true, "sandbox", sb.ID, "client", client)
		s.eng.Nudge()
	default:
		writeErr(w, http.StatusConflict, "CONFLICT", "a "+sb.State+" sandbox cannot pause")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request, client string, _ *config.Client, f *store.Fence) {
	sb, ok := s.load(w, r, client)
	if !ok {
		return
	}
	if f != nil {
		s.transition(w, r, f, sb, store.Resuming)
		return
	}
	switch sb.State {
	case store.Resuming, store.Running:
	case store.Paused:
		if rt := s.rts.Get(sb.Runtime); rt != nil && !s.healthy(w, rt) {
			return
		}
		if err := Resume(r.Context(), s.st, sb.ID, client); err != nil {
			s.internal(w, "resume", err)
			return
		}
		s.eng.Nudge()
	default:
		writeErr(w, http.StatusConflict, "CONFLICT", "a "+sb.State+" sandbox cannot resume")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// Resume asks for a paused sandbox to run again; the gateway's wake uses it
// too.
func Resume(ctx context.Context, st *store.Store, id, client string) error {
	_, err := st.Transition(ctx, id, client, []string{store.Paused}, store.Resuming, "", "", false)
	return err
}

func (s *Server) renew(w http.ResponseWriter, r *http.Request, client string, _ *config.Client, f *store.Fence) {
	sb, ok := s.load(w, r, client)
	if !ok {
		return
	}
	var req struct {
		ExpiresAt string `json:"expiresAt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "expiresAt (RFC 3339) is required")
		return
	}
	at, err := time.Parse(time.RFC3339Nano, req.ExpiresAt)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "expiresAt is not an RFC 3339 time")
		return
	}
	rt := s.rts.Get(sb.Runtime)
	now := s.now()
	if !at.After(now) {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "expiresAt is in the past")
		return
	}
	if rt != nil && at.Sub(now) > rt.ExpiryMax() {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", fmt.Sprintf("expiresAt is more than the runtime's maximum of %s away", rt.ExpiryMax()))
		return
	}
	if f != nil {
		at, ok, err = s.st.FencedExpiry(r.Context(), *f, sb.ID, at)
	} else {
		ok, err = s.st.SetExpiry(r.Context(), sb.ID, client, at)
	}
	if err != nil {
		s.internal(w, "renew", err)
		return
	}
	if !ok {
		writeErr(w, http.StatusConflict, "CONFLICT", "the sandbox is stopping")
		return
	}
	writeJSON(w, http.StatusOK, renewJSON{ExpiresAt: ts(at)})
}

// ---- endpoints ----------------------------------------------------------------

func (s *Server) endpoint(w http.ResponseWriter, r *http.Request, client string, _ *config.Client) {
	sb, ok := s.load(w, r, client)
	if !ok {
		return
	}
	if r.URL.Query().Get("use_server_proxy") == "true" {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "use_server_proxy is not supported: endpoints always go through the gateway")
		return
	}
	if r.URL.Query().Get("expires") != "" {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "expires is not supported")
		return
	}
	port, err := strconv.Atoi(r.PathValue("port"))
	rt := s.rts.Get(sb.Runtime)
	// OpenSandbox's SDK resolves its egress sidecar's endpoint on every
	// create, and uses it only for network policy calls, which this service
	// does not support: answer it, and the gateway refuses what is sent.
	sdkEgress := port == sdkEgressPort
	if err != nil || rt == nil || (!rt.HasPort(port, rt.ExecdSpec.Port) && !sdkEgress) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "port "+r.PathValue("port")+" is not open in runtime "+sb.Runtime)
		return
	}
	writeJSON(w, http.StatusOK, s.endpointJSON(client, sb.ID, port))
}

func (s *Server) endpointJSON(client, id string, port int) endpointJSON {
	return endpointJSON{
		Endpoint: s.cfg.GatewayHost + "/sandboxes/" + id + "/port/" + strconv.Itoa(port),
		Headers:  map[string]string{RouteTicketHeader: s.keys.Route(client, id, port)},
	}
}

// ---- snapshots ---------------------------------------------------------------

func (s *Server) createSnapshot(w http.ResponseWriter, r *http.Request, client string, _ *config.Client) {
	sb, ok := s.load(w, r, client)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
		Mode string `json:"mode"`
	}
	if r.ContentLength != 0 {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if req.Mode != "" && req.Mode != "full" {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "mode "+req.Mode+" is not supported: snapshots keep files only")
		return
	}
	rt := s.rts.Get(sb.Runtime)
	if rt == nil || rt.Snapshot == nil {
		writeErr(w, http.StatusConflict, "CONFLICT", "runtime "+sb.Runtime+" keeps no snapshot")
		return
	}
	if sb.State != store.Running {
		writeErr(w, http.StatusConflict, "CONFLICT", "only a Running sandbox can be snapshotted")
		return
	}
	now := s.now()
	id := "snap" + secret.RandomID(12)
	exp := now.Add(rt.SnapshotRetain())
	sn := &store.Snapshot{ID: id, Client: client, Runtime: sb.Runtime, SandboxID: sb.ID, Kind: store.KindClient, Name: req.Name,
		State: store.SnapCreating, ObjectKey: s.obj.Key(s.cfg.Instance, sb.ID, id), CreatedAt: now, TransitionAt: now, ExpiresAt: &exp}
	got, err := s.st.InsertSnapshot(r.Context(), sn)
	if err != nil {
		s.internal(w, "record the snapshot", err)
		return
	}
	s.log.Info("snapshot requested", "audit", true, "snapshot", got.ID, "sandbox", sb.ID, "client", client)
	s.eng.Nudge()
	writeJSON(w, http.StatusAccepted, snapJSON(got))
}

func (s *Server) getSnapshot(w http.ResponseWriter, r *http.Request, client string, _ *config.Client) {
	sn, err := s.st.GetSnapshot(r.Context(), r.PathValue("id"), client)
	if errors.Is(err, store.ErrNotFound) || (err == nil && sn.State == store.SnapDeleting) {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "snapshot not found")
		return
	}
	if err != nil {
		s.internal(w, "read the snapshot", err)
		return
	}
	writeJSON(w, http.StatusOK, snapJSON(sn))
}

func (s *Server) listSnapshots(w http.ResponseWriter, r *http.Request, client string, _ *config.Client) {
	q := r.URL.Query()
	page, size := paging(r)
	sns, total, err := s.st.ListSnapshots(r.Context(), client, q.Get("sandboxId"), q.Get("name"), q["state"], page, size)
	if err != nil {
		s.internal(w, "list snapshots", err)
		return
	}
	items := make([]snapshotJSON, 0, len(sns))
	for _, sn := range sns {
		items = append(items, snapJSON(sn))
	}
	writeJSON(w, http.StatusOK, listSnapshotsJSON{Items: items, Pagination: pages(page, size, total)})
}

func (s *Server) deleteSnapshot(w http.ResponseWriter, r *http.Request, client string, _ *config.Client) {
	ok, err := s.st.MarkSnapshotDeleting(r.Context(), r.PathValue("id"), client)
	if err != nil {
		s.internal(w, "delete the snapshot", err)
		return
	}
	if !ok {
		if sn, err := s.st.GetSnapshot(r.Context(), r.PathValue("id"), client); err == nil && sn.State == store.SnapCreating {
			writeErr(w, http.StatusConflict, "CONFLICT", "the snapshot is still being taken; delete it once it is Ready or Failed")
			return
		}
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "snapshot not found")
		return
	}
	s.eng.Nudge()
	w.WriteHeader(http.StatusNoContent)
}

package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/yaml"
)

// RuntimeSetFormat is the format of a stored runtime set this build
// writes and reads. Raise it only when a new setting changes what a
// replica must do with the set (a replica that ignored it would act
// wrongly); a setting an older replica may safely ignore keeps the format.
// A replica refuses a set of a higher format (ErrNewerFormat).
// Format 2 carries an egress proxy: a replica that ignored it would make
// pods without one. A set without a proxy is still written as format 1.
const RuntimeSetFormat = 2

// ErrNewerFormat: the stored set was written by a newer build in a format
// this one cannot read.
var ErrNewerFormat = errors.New("runtime set in a newer format")

// RuntimeSet is one version of the runtimes and the execd they run with:
// what every replica runs on, read from Postgres.
type RuntimeSet struct {
	Format   int
	Version  int64
	Digest   string // of the operator's YAML that made it
	Execd    Execd
	Proxy    *EgressProxy
	Runtimes map[string]*Runtime
}

// Names lists the set's runtimes in order.
func (s *RuntimeSet) Names() []string {
	out := make([]string, 0, len(s.Runtimes))
	for n := range s.Runtimes {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// RuntimeSet is this file's runtimes and execd, to store.
func (c *Config) RuntimeSet() *RuntimeSet {
	format := 1
	if c.EgressProxy != nil {
		format = 2
	}
	return &RuntimeSet{Format: format, Version: c.RuntimesVersion, Digest: c.digest, Execd: c.Execd, Proxy: c.EgressProxy, Runtimes: c.Runtimes}
}

// document is a stored runtime set. Fields a reader does not know are
// ignored; Format says whether it may.
type document struct {
	Format   int                        `json:"format"`
	Version  int64                      `json:"version"`
	Digest   string                     `json:"digest"`
	Execd    Execd                      `json:"execd"`
	Proxy    *EgressProxy               `json:"egress_proxy,omitempty"`
	Runtimes map[string]json.RawMessage `json:"runtimes"`
}

// storedRuntime is a runtime's settings with its template inline (other
// replicas cannot read this one's files).
type storedRuntime struct {
	*Runtime
	TemplateYAML string                                 `json:"template_yaml"`
	Infra        []networkingv1.NetworkPolicyEgressRule `json:"infra_egress_rules,omitempty"`
}

// Document encodes the set for Postgres.
func (s *RuntimeSet) Document() ([]byte, error) {
	d := document{Format: s.Format, Version: s.Version, Digest: s.Digest, Execd: s.Execd, Proxy: s.Proxy, Runtimes: map[string]json.RawMessage{}}
	for name, r := range s.Runtimes {
		b, err := json.Marshal(storedRuntime{Runtime: r, TemplateYAML: string(r.TemplateYAML), Infra: r.Infra})
		if err != nil {
			return nil, err
		}
		d.Runtimes[name] = b
	}
	return json.Marshal(d)
}

// ParseRuntimeSet reads a stored set and checks it as a replica with these
// namespaces would check its own file: a set that does not pass is not run.
func ParseRuntimeSet(doc []byte, namespaces []*Namespace) (*RuntimeSet, error) {
	var d document
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, fmt.Errorf("runtime set: %w", err)
	}
	if d.Format > RuntimeSetFormat {
		return nil, fmt.Errorf("%w: format %d, this build reads up to %d", ErrNewerFormat, d.Format, RuntimeSetFormat)
	}
	if d.Format < 1 || d.Version < 1 {
		return nil, fmt.Errorf("runtime set: format %d, version %d", d.Format, d.Version)
	}
	s := &RuntimeSet{Format: d.Format, Version: d.Version, Digest: d.Digest, Execd: d.Execd, Proxy: d.Proxy, Runtimes: map[string]*Runtime{}}
	if s.Execd.Image == "" || s.Execd.Port == 0 || s.Execd.ImagePullPolicy == "" {
		return nil, errors.New("runtime set: execd image, port and pull policy are required")
	}
	if s.Proxy != nil {
		if err := s.Proxy.check(); err != nil {
			return nil, fmt.Errorf("runtime set: %w", err)
		}
	}
	ns := map[string]bool{}
	for _, n := range namespaces {
		ns[n.Name] = true
	}
	for name, raw := range d.Runtimes {
		sr := storedRuntime{Runtime: &Runtime{}}
		if err := json.Unmarshal(raw, &sr); err != nil {
			return nil, fmt.Errorf("runtime set %d: runtime %s: %w", d.Version, name, err)
		}
		r := sr.Runtime
		r.Name, r.Infra = name, sr.Infra
		if err := buildRuntime(r, []byte(sr.TemplateYAML), s.Execd, s.Proxy, ns); err != nil {
			return nil, fmt.Errorf("runtime set %d: runtime %s: %w", d.Version, name, err)
		}
		s.Runtimes[name] = r
	}
	if err := checkRuntimes(s.Runtimes, namespaces); err != nil {
		return nil, fmt.Errorf("runtime set %d: %w", d.Version, err)
	}
	return s, nil
}

// sourceDigest fingerprints what the operator wrote for the runtime set:
// the YAML's execd, egress_proxy and runtimes sections and every template,
// as written, and every infra_egress file's rules (egress_proxy and
// infra_egress only when present, so older digests stand).
// It does not depend on this build (a newer one that serialises the set
// differently gets the same digest), so "same version, other content" is
// caught across versions of the service.
func sourceDigest(file []byte, runtimes map[string]*Runtime) (string, error) {
	j, err := yaml.YAMLToJSON(file)
	if err != nil {
		return "", err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(j, &all); err != nil {
		return "", err
	}
	var execd, rts any
	if err := json.Unmarshal(orNull(all["execd"]), &execd); err != nil {
		return "", err
	}
	if err := json.Unmarshal(orNull(all["runtimes"]), &rts); err != nil {
		return "", err
	}
	templates := map[string]string{}
	infra := map[string]any{}
	for name, r := range runtimes {
		templates[name] = string(r.TemplateYAML)
		if len(r.Infra) > 0 {
			infra[name] = r.Infra
		}
	}
	src := map[string]any{"execd": execd, "runtimes": rts, "templates": templates}
	// Only when some runtime has infra egress, so older digests stand.
	if len(infra) > 0 {
		src["infra_egress"] = infra
	}
	if p, ok := all["egress_proxy"]; ok {
		var proxy any
		if err := json.Unmarshal(p, &proxy); err != nil {
			return "", err
		}
		src["egress_proxy"] = proxy
	}
	b, err := json.Marshal(src)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func orNull(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage("null")
	}
	return b
}

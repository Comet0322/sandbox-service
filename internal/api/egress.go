package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/Comet0322/sandbox-service/internal/config"
)

// networkPolicy is OpenSandbox's networkPolicy, as a create carries it and
// a read echoes it.
type networkPolicy struct {
	DefaultAction string        `json:"defaultAction,omitempty"`
	Egress        []networkRule `json:"egress"`
}

type networkRule struct {
	Action string `json:"action"`
	Target string `json:"target,omitempty"`
	Ports  []int  `json:"ports,omitempty"`
}

// parseEgress turns a create's networkPolicy into the domains its sandbox may
// reach: lower case, no trailing dot, without duplicates. Only domain allow
// rules under a deny default are accepted, up to the runtime's cap.
func parseEgress(raw json.RawMessage, pol *config.EgressPolicy) ([]string, error) {
	if !present(raw) {
		return []string{}, nil
	}
	if pol == nil {
		return nil, errors.New("networkPolicy is not supported by this runtime")
	}
	var np networkPolicy
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&np); err != nil {
		return nil, fmt.Errorf("networkPolicy: %w", err)
	}
	if np.DefaultAction != "" && np.DefaultAction != "deny" {
		return nil, errors.New("networkPolicy.defaultAction: only deny")
	}
	domains := []string{}
	for _, r := range np.Egress {
		if r.Action != "allow" {
			return nil, fmt.Errorf("networkPolicy rule %q: only allow rules", r.Target)
		}
		if len(r.Ports) > 0 {
			return nil, fmt.Errorf("networkPolicy rule %q: ports are not supported", r.Target)
		}
		d, err := normaliseDomain(r.Target, pol.AllowWildcard)
		if err != nil {
			return nil, fmt.Errorf("networkPolicy rule %q: %w", r.Target, err)
		}
		if !slices.Contains(domains, d) {
			domains = append(domains, d)
		}
	}
	if len(domains) > pol.MaxDomains {
		return nil, fmt.Errorf("networkPolicy names %d domains; this runtime allows %d", len(domains), pol.MaxDomains)
	}
	return domains, nil
}

// normaliseDomain checks a target is a domain name, or "*.name" when
// wildcards are allowed, and returns it lower case without a trailing dot.
func normaliseDomain(target string, wildcard bool) (string, error) {
	d := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(target)), ".")
	if d == "" {
		return "", errors.New("a domain is required")
	}
	if _, err := netip.ParsePrefix(d); err == nil {
		return "", errors.New("CIDR targets are not supported, only domains")
	}
	if _, err := netip.ParseAddr(strings.Trim(d, "[]")); err == nil {
		return "", errors.New("IP targets are not supported, only domains")
	}
	name := d
	if rest, ok := strings.CutPrefix(d, "*."); ok {
		if !wildcard {
			return "", errors.New("wildcard domains are not allowed by this runtime")
		}
		name = rest
	}
	if len(name) > 253 {
		return "", errors.New("not a domain name")
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return "", errors.New("not a domain name: it needs a dot")
	}
	for _, l := range labels {
		if !validLabel(l) {
			return "", errors.New("not a domain name")
		}
	}
	return d, nil
}

func validLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, c := range l {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

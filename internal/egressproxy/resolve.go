package egressproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// Grant is what the service answers for a valid token from its pod: the
// sandbox and the domains it may reach.
type Grant struct {
	SandboxID  string   `json:"sandboxId"`
	Generation int      `json:"generation"`
	Pod        string   `json:"pod"`
	Domains    []string `json:"-"`
}

// errUnknown: the service does not know this token from this address (404).
var errUnknown = errors.New("unknown token or address")

// Resolver asks the service's POST /v1/resolve which sandbox a proxy token
// belongs to.
type Resolver interface {
	Resolve(ctx context.Context, ticket, sourceIP string) (*Grant, error)
}

// ServiceResolver calls the service with a resolver client's key.
type ServiceResolver struct {
	URL    string // e.g. http://sandbox-service.sandbox-system.svc:8080/v1/resolve
	Key    string
	Client *http.Client
}

func (s *ServiceResolver) Resolve(ctx context.Context, ticket, sourceIP string) (*Grant, error) {
	body, _ := json.Marshal(map[string]string{"proxyToken": ticket, "sourceIp": sourceIP})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body)) // #nosec G704 -- s.URL is the operator's -resolve-url flag
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("OPEN-SANDBOX-API-KEY", s.Key)
	resp, err := s.Client.Do(req) // #nosec G704 -- s.URL is the operator's -resolve-url flag
	if err != nil {
		if ue, ok := err.(*url.Error); ok {
			err = ue.Err
		}
		return nil, fmt.Errorf("resolve: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("resolve: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, errUnknown
	default:
		return nil, fmt.Errorf("resolve: service answered %d", resp.StatusCode)
	}
	var out struct {
		Grant
		Egress *struct {
			Domains []string `json:"domains"`
		} `json:"egress"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("resolve: %w", err)
	}
	if out.SandboxID == "" || out.Egress == nil {
		return nil, errors.New("resolve: answer without sandbox or egress")
	}
	g := out.Grant
	g.Domains = out.Egress.Domains
	return &g, nil
}

// cache remembers answers per token and source address: a grant for TTL,
// an unknown token for NegTTL. Service errors are not cached.
type cache struct {
	next   Resolver
	ttl    time.Duration
	negTTL time.Duration
	now    func() time.Time
	max    int

	mu sync.Mutex
	m  map[cacheKey]cacheEntry
}

type cacheKey struct{ ticket, ip string }

type cacheEntry struct {
	g       *Grant // nil: unknown
	expires time.Time
}

func (c *cache) Resolve(ctx context.Context, ticket, ip string) (*Grant, error) {
	k := cacheKey{ticket, ip}
	now := c.now()
	c.mu.Lock()
	e, ok := c.m[k]
	c.mu.Unlock()
	if ok && now.Before(e.expires) {
		if e.g == nil {
			return nil, errUnknown
		}
		return e.g, nil
	}
	g, err := c.next.Resolve(ctx, ticket, ip)
	var ttl time.Duration
	switch {
	case err == nil:
		ttl = c.ttl
	case errors.Is(err, errUnknown):
		ttl = c.negTTL
	default:
		return nil, err
	}
	c.mu.Lock()
	if len(c.m) >= c.max {
		for k2, e2 := range c.m {
			if !now.Before(e2.expires) {
				delete(c.m, k2)
			}
		}
		if len(c.m) >= c.max {
			clear(c.m)
		}
	}
	c.m[k] = cacheEntry{g: g, expires: now.Add(ttl)}
	c.mu.Unlock()
	return g, err
}

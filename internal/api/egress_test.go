package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/Comet0322/sandbox-service/internal/config"
)

func TestParseEgress(t *testing.T) {
	capped := &config.EgressPolicy{MaxDomains: 2, AllowWildcard: true}
	cases := map[string]struct {
		raw  string
		pol  *config.EgressPolicy
		want []string // nil: refused
	}{
		"absent":                {``, nil, []string{}},
		"null":                  {`null`, nil, []string{}},
		"runtime without":       {`{"egress":[{"action":"allow","target":"a.com"}]}`, nil, nil},
		"default allow":         {`{"defaultAction":"allow","egress":[{"action":"allow","target":"a.com"}]}`, capped, nil},
		"default deny":          {`{"defaultAction":"deny","egress":[{"action":"allow","target":"a.com"}]}`, capped, []string{"a.com"}},
		"deny rule":             {`{"egress":[{"action":"deny","target":"a.com"}]}`, capped, nil},
		"ip":                    {`{"egress":[{"action":"allow","target":"1.2.3.4"}]}`, capped, nil},
		"ipv6":                  {`{"egress":[{"action":"allow","target":"2001:db8::1"}]}`, capped, nil},
		"cidr":                  {`{"egress":[{"action":"allow","target":"10.0.0.0/8"}]}`, capped, nil},
		"ports":                 {`{"egress":[{"action":"allow","target":"a.com","ports":[443]}]}`, capped, nil},
		"ports only":            {`{"egress":[{"action":"allow","ports":[443]}]}`, capped, nil},
		"over cap":              {`{"egress":[{"action":"allow","target":"a.com"},{"action":"allow","target":"b.com"},{"action":"allow","target":"c.com"}]}`, capped, nil},
		"duplicates count once": {`{"egress":[{"action":"allow","target":"a.com"},{"action":"allow","target":"A.com."},{"action":"allow","target":"b.com"}]}`, capped, []string{"a.com", "b.com"}},
		"case and dot":          {`{"egress":[{"action":"allow","target":" API.Example.COM. "}]}`, capped, []string{"api.example.com"}},
		"wildcard":              {`{"egress":[{"action":"allow","target":"*.Example.com."}]}`, capped, []string{"*.example.com"}},
		"wildcard not allowed":  {`{"egress":[{"action":"allow","target":"*.example.com"}]}`, &config.EgressPolicy{MaxDomains: 2}, nil},
		"inner wildcard":        {`{"egress":[{"action":"allow","target":"a.*.com"}]}`, capped, nil},
		"bare star":             {`{"egress":[{"action":"allow","target":"*"}]}`, capped, nil},
		"single label":          {`{"egress":[{"action":"allow","target":"localhost"}]}`, capped, nil},
		"url":                   {`{"egress":[{"action":"allow","target":"https://a.com/x"}]}`, capped, nil},
		"unknown field":         {`{"egress":[{"action":"allow","target":"a.com","via":"x"}]}`, capped, nil},
		"no rules":              {`{"defaultAction":"deny"}`, capped, []string{}},
	}
	for name, c := range cases {
		got, err := parseEgress(json.RawMessage(c.raw), c.pol)
		if c.want == nil {
			if err == nil {
				t.Errorf("%s: accepted as %q, want refused", name, got)
			}
			continue
		}
		if err != nil || got == nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, %v; want %q", name, got, err, c.want)
		}
	}
}

func TestCreateWithNetworkPolicy(t *testing.T) {
	h := newServer(t, testStore(t), "    egress: {max_domains: 1}\n")
	two := map[string]any{"networkPolicy": map[string]any{"defaultAction": "deny", "egress": []map[string]string{
		{"action": "allow", "target": "a.example.com"}, {"action": "allow", "target": "B.example.com."}}}}
	if code, out := do(t, h, "POST", "/v1/sandboxes", two); code != http.StatusBadRequest {
		t.Fatalf("over the cap: HTTP %d %s, want 400", code, out)
	}
	h = newServer(t, testStore(t), "    egress: {max_domains: 2}\n")
	code, out := do(t, h, "POST", "/v1/sandboxes", two)
	if code != http.StatusAccepted {
		t.Fatalf("create: HTTP %d %s", code, out)
	}
	var sb sandboxJSON
	_ = json.Unmarshal(out, &sb)
	code, out = do(t, h, "GET", "/v1/sandboxes/"+sb.ID, nil)
	var got sandboxJSON
	_ = json.Unmarshal(out, &got)
	want := []networkRule{{Action: "allow", Target: "a.example.com"}, {Action: "allow", Target: "b.example.com"}}
	if code != http.StatusOK || got.NetworkPolicy == nil || got.NetworkPolicy.DefaultAction != "deny" || !reflect.DeepEqual(got.NetworkPolicy.Egress, want) {
		t.Fatalf("get: HTTP %d %s", code, out)
	}
}

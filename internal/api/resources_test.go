package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestCreateRefusesOtherResources(t *testing.T) {
	h := newServer(t, nil, "")
	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{"another cpu limit", map[string]any{"resourceLimits": map[string]string{"cpu": "99"}}, "is not runtime r1's cpu (500m)"},
		{"another memory request", map[string]any{"resourceRequests": map[string]string{"memory": "2Gi"}}, "is not runtime r1's memory (512Mi)"},
		{"a resource the runtime does not set", map[string]any{"resourceLimits": map[string]string{"gpu": "1"}}, "sets no nvidia.com/gpu"},
		{"an unknown key", map[string]any{"resourceLimits": map[string]string{"tpu": "1"}}, "resourceLimits.tpu is not a known resource"},
		{"not a quantity", map[string]any{"resourceLimits": map[string]string{"cpu": "lots"}}, "is not a quantity"},
		{"not strings", map[string]any{"resourceLimits": map[string]any{"cpu": 1}}, "must be an object of strings"},
		{"the SDK default as requests", map[string]any{"resourceRequests": map[string]string{"cpu": "1", "memory": "2Gi"}}, "resourceRequests.cpu"},
	}
	for _, c := range cases {
		code, out := do(t, h, "POST", "/v1/sandboxes", c.body)
		if code != http.StatusBadRequest || !strings.Contains(string(out), c.want) {
			t.Errorf("%s: HTTP %d %s, want 400 with %q", c.name, code, out, c.want)
		}
	}
}

func TestCreateAcceptsTheRuntimesResources(t *testing.T) {
	h := newServer(t, testStore(t), "")
	for _, body := range []map[string]any{
		{},
		{"resourceLimits": map[string]string{}, "resourceRequests": nil},
		{"resourceLimits": map[string]string{"cpu": "1", "memory": "2Gi"}},
		{"resourceLimits": map[string]string{"cpu": "1000m", "memory": "2048Mi"}},
		{"resourceLimits": map[string]string{"cpu": "0.5", "memory": "1024Mi", "disk": "4Gi"}},
		{"resourceLimits": map[string]string{"storage": "4Gi"}, "resourceRequests": map[string]string{"cpu": "250m", "memory": "512Mi"}},
	} {
		code, out := do(t, h, "POST", "/v1/sandboxes", body)
		if code != http.StatusAccepted {
			t.Errorf("%v: HTTP %d %s, want 202", body, code, out)
		}
	}
}

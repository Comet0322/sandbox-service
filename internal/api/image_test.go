package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// TestCreateImageOverrideRefusals: each request is refused before anything
// is recorded (no store).
func TestCreateImageOverrideRefusals(t *testing.T) {
	h := newServer(t, nil, "")
	py := map[string]any{"uri": "python:3.12-alpine"}
	ep := []string{"python", "-m", "http.server", "8000"}
	cases := []struct {
		name, key string
		body      map[string]any
		code      int
		says      string
	}{
		{"another image, client without the flag", clientKey, map[string]any{"image": py, "entrypoint": ep}, http.StatusForbidden, "may not override"},
		{"another image, no entrypoint, client without the flag", clientKey, map[string]any{"image": py}, http.StatusForbidden, "may not override"},
		{"entrypoint alone, client without the flag (PR0)", clientKey, map[string]any{"entrypoint": ep}, http.StatusBadRequest, "entrypoint"},
		{"registry not allowed", overrideKey, map[string]any{"image": map[string]any{"uri": "quay.io/x/y:1"}, "entrypoint": ep}, http.StatusBadRequest, "registry quay.io"},
		{"image.auth", overrideKey, map[string]any{"image": map[string]any{"uri": "python:3.12-alpine", "auth": map[string]string{"username": "u", "password": "p"}}, "entrypoint": ep}, http.StatusBadRequest, "image.auth"},
		{"image.auth on the runtime's image", overrideKey, map[string]any{"image": map[string]any{"uri": "example/work:1", "auth": map[string]string{"username": "u"}}}, http.StatusBadRequest, "image.auth"},
		{"another image, no entrypoint", overrideKey, map[string]any{"image": py}, http.StatusBadRequest, "entrypoint is required"},
		{"another image, empty entrypoint", overrideKey, map[string]any{"image": py, "entrypoint": []string{}}, http.StatusBadRequest, "entrypoint is required"},
	}
	for _, c := range cases {
		code, out := doAs(t, h, c.key, "POST", "/v1/sandboxes", c.body)
		if code != c.code || !strings.Contains(string(out), c.says) {
			t.Errorf("%s: HTTP %d %s, want %d saying %q", c.name, code, out, c.code, c.says)
		}
	}
}

// TestCreateImageOverride: a flagged client's image and entrypoint are
// recorded and echoed; the SDK default entrypoint is taken literally with
// an image of its own; an entrypoint alone runs the runtime's image.
func TestCreateImageOverride(t *testing.T) {
	h := newServer(t, testStore(t), "")
	cases := []struct {
		name  string
		body  map[string]any
		image string
		entry []string
	}{
		{"image and entrypoint", map[string]any{"image": map[string]any{"uri": "docker.io/library/python:3.12-alpine"}, "entrypoint": []string{"python", "-V"}},
			"docker.io/library/python:3.12-alpine", []string{"python", "-V"}},
		{"image and the SDK default", map[string]any{"image": map[string]any{"uri": "python:3.12-alpine"}, "entrypoint": []string{"tail", "-f", "/dev/null"}},
			"python:3.12-alpine", []string{"tail", "-f", "/dev/null"}},
		{"entrypoint alone", map[string]any{"entrypoint": []string{"sleep", "60"}}, "example/work:1", []string{"sleep", "60"}},
		{"runtime's image, SDK default", map[string]any{"image": map[string]any{"uri": "example/work:1"}, "entrypoint": []string{"tail", "-f", "/dev/null"}},
			"example/work:1", []string{"tail", "-f", "/dev/null"}},
	}
	for _, c := range cases {
		code, out := doAs(t, h, overrideKey, "POST", "/v1/sandboxes", c.body)
		if code != http.StatusAccepted {
			t.Fatalf("%s: HTTP %d %s", c.name, code, out)
		}
		var sb sandboxJSON
		_ = json.Unmarshal(out, &sb)
		code, out = doAs(t, h, overrideKey, "GET", "/v1/sandboxes/"+sb.ID, nil)
		_ = json.Unmarshal(out, &sb)
		if code != http.StatusOK || sb.Image == nil || sb.Image.URI != c.image || !slices.Equal(sb.Entrypoint, c.entry) {
			t.Errorf("%s: GET %d image %+v entrypoint %q, want %s %q", c.name, code, sb.Image, sb.Entrypoint, c.image, c.entry)
		}
	}
}

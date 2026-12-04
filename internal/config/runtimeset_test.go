package config

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

const setRuntime = `    template: pod.yaml
    namespaces: [a]
    warm: 2
    max: 5
    max_unavailable: 1
    ports: ["3000"]
    credential: {env: TOKEN}
    snapshot: {volume: home, include: [.], max_size: 1Gi}
    idle_policy: {idle_timeout: 10m}
`

// TestRuntimeSetRoundTrip: a stored set reads back as the runtimes the
// file made, with the same pod hash.
func TestRuntimeSetRoundTrip(t *testing.T) {
	c, err := Load(setup(t, goodTemplate, setRuntime))
	if err != nil {
		t.Fatal(err)
	}
	set := c.RuntimeSet()
	if set.Version != 1 || set.Format != RuntimeSetFormat || len(set.Digest) != 64 {
		t.Fatalf("set %+v", set)
	}
	doc, err := set.Document()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseRuntimeSet(doc, c.Namespaces)
	if err != nil {
		t.Fatal(err)
	}
	a, b := c.Runtimes["r1"], got.Runtimes["r1"]
	if a.Hash != b.Hash || b.WarmCount() != 2 || b.Max != 5 || b.MaxUnavailableCount() != 1 || !b.HasPort(3000, 44772) ||
		b.IdlePolicy == nil || b.Credential.Env != "TOKEN" || b.MaxBytes != 1<<30 || b.ExecdSpec != c.Execd || got.Digest != set.Digest {
		t.Fatalf("read back %+v\nfrom %+v", b, a)
	}
}

// TestRuntimeSetFormat: a field this build does not know is ignored in its
// own format; a set in a newer format is refused.
func TestRuntimeSetFormat(t *testing.T) {
	c, err := Load(setup(t, goodTemplate, setRuntime))
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := c.RuntimeSet().Document()
	var m map[string]any
	_ = json.Unmarshal(doc, &m)
	m["future_top_level"] = true
	m["runtimes"].(map[string]any)["r1"].(map[string]any)["future_setting"] = "x"
	withUnknown, _ := json.Marshal(m)
	if _, err := ParseRuntimeSet(withUnknown, c.Namespaces); err != nil {
		t.Fatalf("unknown fields in format %d: %v", RuntimeSetFormat, err)
	}
	m["format"] = RuntimeSetFormat + 1
	newer, _ := json.Marshal(m)
	if _, err := ParseRuntimeSet(newer, c.Namespaces); !errors.Is(err, ErrNewerFormat) {
		t.Fatalf("newer format: %v", err)
	}
}

// TestRuntimeSetRefusesWhatTheFileWould: a stored set is checked as a file
// would be, against the reading replica's namespaces.
func TestRuntimeSetRefusesWhatTheFileWould(t *testing.T) {
	c, err := Load(setup(t, goodTemplate, setRuntime))
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := c.RuntimeSet().Document()
	if _, err := ParseRuntimeSet(doc, []*Namespace{{Name: "elsewhere"}}); err == nil || !strings.Contains(err.Error(), "not among") {
		t.Fatalf("a namespace this replica does not have: %v", err)
	}
	bad := strings.Replace(string(doc), `"max":5`, `"max":1`, 1)
	if _, err := ParseRuntimeSet([]byte(bad), c.Namespaces); err == nil || !strings.Contains(err.Error(), "warm") {
		t.Fatalf("warm over max: %v", err)
	}
	priv := strings.Replace(string(doc), `image: example/work:1`, `image: example/work:1\n      securityContext: {privileged: true}`, 1)
	if _, err := ParseRuntimeSet([]byte(priv), c.Namespaces); err == nil || !strings.Contains(err.Error(), "privileged") {
		t.Fatalf("privileged template: %v", err)
	}
	if _, err := ParseRuntimeSet([]byte(`{"format":1,"version":0}`), c.Namespaces); err == nil {
		t.Fatal("version 0 read")
	}
}

// TestRuntimesVersion: the file must number its runtimes; the digest
// follows what the operator wrote, not how this build stores it.
func TestRuntimesVersion(t *testing.T) {
	path := setup(t, goodTemplate, setRuntime)
	raw, _ := os.ReadFile(path)
	for _, v := range []string{"", "runtimes_version: 0\n"} {
		_ = os.WriteFile(path, []byte(strings.Replace(string(raw), "runtimes_version: 1\n", v, 1)), 0o600)
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "runtimes_version") {
			t.Fatalf("%q: %v", v, err)
		}
	}
	digest := func(tmpl, rt string) string {
		c, err := Load(setup(t, tmpl, rt))
		if err != nil {
			t.Fatal(err)
		}
		return c.RuntimeSet().Digest
	}
	d0 := digest(goodTemplate, setRuntime)
	if digest(goodTemplate, setRuntime) != d0 {
		t.Error("the same file gave another digest")
	}
	if digest(goodTemplate, strings.Replace(setRuntime, "warm: 2", "warm: 3", 1)) == d0 {
		t.Error("a pool change kept the digest")
	}
	if digest(strings.Replace(goodTemplate, "work:1", "work:2", 1), setRuntime) == d0 {
		t.Error("a template change kept the digest")
	}
}

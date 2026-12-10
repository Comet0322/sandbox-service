package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const goodTemplate = `apiVersion: v1
kind: Pod
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1001, runAsGroup: 2000, fsGroup: 2000}
  containers:
    - name: work
      image: example/work:1
      command: ["tail", "-f", "/dev/null"]
      volumeMounts: [{name: home, mountPath: /home/pod}]
  volumes:
    - name: home
      emptyDir: {}
`

func setup(t *testing.T, template, runtime string) string {
	t.Helper()
	dir := t.TempDir()
	w := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w("db", "postgres://x")
	w("master", strings.Repeat("m", 40))
	w("payload", strings.Repeat("p", 40))
	w("ak", "access")
	w("sk", "secret")
	w("key-a", "client-a-key-0123456789")
	w("pod.yaml", template)
	w("config.yaml", `instance: test
gateway_host: gw.example:8081
database: {url_file: db}
secrets: {master_key_file: master, payload_key_file: payload}
object_store: {endpoint: minio:9000, bucket: snaps, access_key_file: ak, secret_key_file: sk}
execd: {image: example/execd:1}
namespaces: [{name: a}, {name: b, soft_cap: 2, owner: deployment/anchor}]
runtimes_version: 1
clients:
  a: {key_file: key-a, runtimes: [r1]}
runtimes:
  r1:
`+runtime)
	return filepath.Join(dir, "config.yaml")
}

func TestLoad(t *testing.T) {
	c, err := Load(setup(t, goodTemplate, `    template: pod.yaml
    namespaces: [a, b]
    ports: ["3000", "45000-45010"]
    credential: {env: TOKEN}
    snapshot: {volume: home, include: [workspaces, .claude], exclude: [.multica, "**/node_modules"], max_size: 1Gi}
`))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Runtimes["r1"]
	if r.UID != 1001 || r.GID != 2000 || r.SnapshotMount != "/home/pod" || r.MaxBytes != 1<<30 {
		t.Fatalf("runtime %+v", r)
	}
	if !r.HasPort(45005, 44772) || !r.HasPort(44772, 44772) || r.HasPort(8080, 44772) {
		t.Fatal("ports")
	}
	if c.Clients["a"].DefaultRuntime != "r1" {
		t.Fatal("default runtime")
	}
	if name, cl := c.ClientByKey("client-a-key-0123456789"); name != "a" || cl == nil {
		t.Fatal("client by key")
	}
	if _, cl := c.ClientByKey("wrong"); cl != nil {
		t.Fatal("wrong key accepted")
	}
	if r.Image() != "example/work:1" || strings.Join(r.Entrypoint(), " ") != "tail -f /dev/null" {
		t.Fatal("image or entrypoint")
	}
}

func TestLoadRefuses(t *testing.T) {
	cases := map[string]struct{ template, runtime, want string }{
		"hostPath": {strings.Replace(goodTemplate, "emptyDir: {}", "hostPath: {path: /x}", 1), "    template: pod.yaml\n    namespaces: [a]\n", "hostPath"},
		"privileged": {strings.Replace(goodTemplate, "      image: example/work:1\n", "      image: example/work:1\n      securityContext: {privileged: true}\n", 1),
			"    template: pod.yaml\n    namespaces: [a]\n", "privileged"},
		"no user":                   {strings.Replace(goodTemplate, "runAsUser: 1001, ", "", 1), "    template: pod.yaml\n    namespaces: [a]\n", "runAsUser"},
		"reserved name":             {strings.Replace(goodTemplate, "name: work", "name: execd", 1), "    template: pod.yaml\n    namespaces: [a]\n", "reserved"},
		"unknown namespace":         {goodTemplate, "    template: pod.yaml\n    namespaces: [z]\n", "not among"},
		"snapshot not emptyDir":     {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    snapshot: {volume: other, include: [x]}\n", "emptyDir"},
		"dotdot":                    {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    snapshot: {volume: home, include: [../etc]}\n", ".."},
		"quote":                     {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    snapshot: {volume: home, include: [\"a'b\"]}\n", "quotes"},
		"port covers execd":         {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    ports: [\"44000-45000\"]\n", "execd"},
		"warm over max":             {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    warm: 5\n    max: 2\n", "warm"},
		"egress without domains":    {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    egress: {allow_wildcard: true}\n", "max_domains"},
		"typo":                      {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    wram: 1\n", "unknown field"},
		"max_unavailable over 100%": {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    max_unavailable: \"150%\"\n", "percentage"},
		"max_unavailable negative":  {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    max_unavailable: -1\n", "negative"},
		"max_unavailable word":      {goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    max_unavailable: half\n", "percentage"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(setup(t, c.template, c.runtime))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}
}

// TestExamples parses the shipped examples and checks every runtime in them.
func TestExamples(t *testing.T) {
	for _, dir := range []string{"../../deploy/examples", "../../deploy/dev", "../../deploy/strict"} {
		raw, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var c Config
		if err := yaml.UnmarshalStrict(raw, &c); err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		c.dir = dir
		if c.Execd.Port == 0 {
			c.Execd.Port = DefaultExecdPort
		}
		ns := map[string]bool{}
		for _, n := range c.Namespaces {
			ns[n.Name] = true
		}
		for name, r := range c.Runtimes {
			r.Name = name
			if _, err := os.Stat(c.path(r.Template)); err != nil && strings.HasSuffix(dir, "dev") {
				// Generated by up.sh from its .in file.
				raw, _ := os.ReadFile(c.path(r.Template) + ".in")
				tmp := filepath.Join(t.TempDir(), r.Template)
				_ = os.WriteFile(tmp, raw, 0o600)
				r.Template = tmp
			}
			tmpl, err := os.ReadFile(c.path(r.Template))
			if err != nil {
				t.Fatal(err)
			}
			if r.InfraEgress != "" && !strings.HasSuffix(dir, "dev") { // dev's are made by up.sh
				b, err := os.ReadFile(c.path(r.InfraEgress))
				if err != nil {
					t.Fatal(err)
				}
				if err := yaml.UnmarshalStrict(b, &r.Infra); err != nil || len(r.Infra) == 0 {
					t.Fatalf("%s: runtime %s: infra_egress: %v", dir, name, err)
				}
			}
			if err := buildRuntime(r, tmpl, c.Execd, nil, ns); err != nil {
				t.Fatalf("%s: runtime %s: %v", dir, name, err)
			}
		}
		if err := checkRuntimes(c.Runtimes, c.Namespaces); err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		if c.RuntimesVersion < 1 {
			t.Fatalf("%s: no runtimes_version", dir)
		}
		if dir == "../../deploy/examples" {
			if oma := c.Runtimes["oma"]; oma == nil || oma.ModelEgress {
				t.Fatalf("examples: the oma runtime must not have model egress: %+v", oma)
			}
			for _, ns := range c.Runtimes["oma"].Namespaces {
				for name, r := range c.Runtimes {
					if name != "oma" && slices.Contains(r.Namespaces, ns) {
						t.Fatalf("examples: oma shares namespace %s with %s", ns, name)
					}
				}
			}

			if p := c.Runtimes["multica-pool"]; p == nil || p.WarmCount() != 1 || p.Credential == nil || p.Snapshot == nil {
				t.Fatalf("multica-pool: %+v", p)
			}
		}
		if dir == "../../deploy/strict" {
			// No proxy, the check on, no client's own image, and every
			// runtime's egress its infra_egress alone.
			if c.EgressProxy != nil || c.NetworkPolicy == nil || len(c.Registries) != 0 {
				t.Fatalf("strict: egress_proxy %v, network_policy %v, registries %v", c.EgressProxy, c.NetworkPolicy, c.Registries)
			}
			for name, cl := range c.Clients {
				if cl.ImageOverride {
					t.Fatalf("strict: client %s has image_override", name)
				}
			}
			for name, r := range c.Runtimes {
				if r.InfraEgress == "" || r.Egress != nil || len(r.NoProxy) != 0 || len(r.Ports) != 0 {
					t.Fatalf("strict: runtime %s: %+v", name, r)
				}
			}
		}
	}
}

// TestResolverAndServiceAccounts: a resolver has no runtimes and only
// resolves; a named service account belongs to one runtime.
func TestResolverAndServiceAccounts(t *testing.T) {
	withSA := strings.Replace(goodTemplate, "spec:\n", "spec:\n  serviceAccountName: oma-sandbox\n", 1)
	load := func(t *testing.T, clients, runtimes string) (*Config, error) {
		t.Helper()
		path := setup(t, withSA, "    template: pod.yaml\n    namespaces: [a]\n"+runtimes)
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), "key-r"), []byte("resolver-key-0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(path)
		cfg := strings.Replace(string(raw), "clients:\n", "clients:\n"+clients, 1)
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	c, err := load(t, "  gw: {key_file: key-r, resolver: true}\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if name, cl := c.ClientByKey("resolver-key-0123456789"); name != "gw" || !cl.Resolver {
		t.Fatal("resolver client")
	}
	if c.Clients["a"].Resolver {
		t.Fatal("a runtime client is not a resolver")
	}
	if sa := c.Runtimes["r1"].ServiceAccount; sa != "oma-sandbox" {
		t.Fatalf("service account %q", sa)
	}
	if c, err := load(t, "  gw: {key_file: key-r, resolver: true, resolve_runtimes: [r1]}\n", ""); err != nil || len(c.Clients["gw"].ResolveRuntimes) != 1 {
		t.Fatalf("resolve_runtimes: %v", err)
	}
	if _, err := load(t, "  gw: {key_file: key-r, resolver: true, resolve_runtimes: [nope]}\n", ""); err == nil || !strings.Contains(err.Error(), "unknown resolve runtime") {
		t.Fatalf("unknown resolve runtime: %v", err)
	}
	if _, err := load(t, "  gw: {key_file: key-r, runtimes: [r1], resolve_runtimes: [r1]}\n", ""); err == nil || !strings.Contains(err.Error(), "is for a resolver") {
		t.Fatalf("resolve_runtimes without resolver: %v", err)
	}
	if _, err := load(t, "  gw: {key_file: key-r, resolver: true, runtimes: [r1]}\n", ""); err == nil || !strings.Contains(err.Error(), "resolver has no runtimes") {
		t.Fatalf("resolver with runtimes: %v", err)
	}
	if _, err := load(t, "", "  r2:\n    template: pod.yaml\n    namespaces: [b]\n"); err == nil || !strings.Contains(err.Error(), "share the service account oma-sandbox") {
		t.Fatalf("shared service account: %v", err)
	}
	// Runtimes on the namespace's default account may share it.
	c, err = Load(setup(t, goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n"))
	if err != nil || c.Runtimes["r1"].ServiceAccount != "default" {
		t.Fatalf("default account: %v", err)
	}
}

// TestModelEgress: a namespace holds runtimes with model egress or runtimes
// without it, never both.
func TestModelEgress(t *testing.T) {
	two := func(r1, r2 string) string {
		return "    template: pod.yaml\n" + r1 + "  r2:\n    template: pod.yaml\n" + r2
	}
	cases := map[string]struct {
		runtimes string
		want     string
	}{
		"apart":            {two("    namespaces: [a]\n    model_egress: true\n", "    namespaces: [b]\n"), ""},
		"both with":        {two("    namespaces: [a, b]\n    model_egress: true\n", "    namespaces: [b]\n    model_egress: true\n"), ""},
		"none declared":    {two("    namespaces: [a, b]\n", "    namespaces: [b]\n"), ""},
		"shared namespace": {two("    namespaces: [a, b]\n    model_egress: true\n", "    namespaces: [b]\n"), "namespace b holds runtimes with model_egress (r1) and without it (r2)"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(setup(t, goodTemplate, c.runtimes))
			if c.want == "" && err != nil {
				t.Fatal(err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}
}

// TestInfraEgressAndNetworkPolicy: infra_egress's rules are read, stored
// with the runtime set and fingerprinted; network_policy takes the proxy's
// port, or none without egress_proxy (deploy/strict).
func TestInfraEgressAndNetworkPolicy(t *testing.T) {
	path := setup(t, goodTemplate, "    template: pod.yaml\n    namespaces: [a]\n    infra_egress: infra.yaml\n")
	infra := filepath.Join(filepath.Dir(path), "infra.yaml")
	write := func(rules string) {
		if err := os.WriteFile(infra, []byte(rules), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("- to: [{ipBlock: {cidr: 10.0.0.1/32}}]\n  ports: [{port: 8080}]\n")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := c.RuntimeSet().Document()
	set, err := ParseRuntimeSet(doc, c.Namespaces)
	if err != nil {
		t.Fatal(err)
	}
	if r := set.Runtimes["r1"]; len(r.Infra) != 1 || r.Infra[0].To[0].IPBlock.CIDR != "10.0.0.1/32" {
		t.Fatalf("stored infra %+v", r.Infra)
	}
	write("- to: [{ipBlock: {cidr: 10.0.0.2/32}}]\n")
	if c2, err := Load(path); err != nil || c2.digest == c.digest {
		t.Fatalf("another infra_egress, same digest (%v)", err)
	}
	write("- to: [{ipBlok: {}}]\n")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "infra_egress") {
		t.Fatalf("a bad rule: %v", err)
	}
	write("[]\n")
	raw, _ := os.ReadFile(path)
	np := "network_policy: {service_namespace: svc}\n"
	if err := os.WriteFile(path, []byte(np+string(raw)), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := Load(path); err != nil || c.NetworkPolicy.ProxyPort != 0 || c.EgressProxy != nil {
		t.Fatalf("network_policy without a proxy: %v", err)
	}
	proxy := "egress_proxy: {url: http://proxy.svc:3128}\n"
	if err := os.WriteFile(path, []byte(proxy+np+string(raw)), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if p := c.NetworkPolicy; p.ProxyPort != 3128 {
		t.Fatalf("network_policy %+v", p)
	}
	// An older config's object store keys still load, ignored.
	old := "network_policy: {service_namespace: svc, object_store_namespace: svc, object_store_port: 9000}\n"
	if err := os.WriteFile(path, []byte(proxy+old+string(raw)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("an older network_policy: %v", err)
	}
	for bad, want := range map[string]string{
		"egress_proxy: {url: http://proxy.svc:70000}\n" + np: "egress_proxy.url: port",
		"egress_proxy: {url: http://proxy.svc:0}\n" + np:     "egress_proxy.url: port",
		proxy + "network_policy: {}\n":                       "service_namespace is required",
	} {
		if err := os.WriteFile(path, []byte(bad+string(raw)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestRegistryOf(t *testing.T) {
	c := &Config{Registries: []string{"docker.io", "ghcr.io", "registry.example:5000"}}
	cases := []struct {
		image, registry string
		allowed         bool
	}{
		{"python:3.12-alpine", "docker.io", true},
		{"library/python", "docker.io", true},
		{"docker.io/library/python:3.12", "docker.io", true},
		{"index.docker.io/library/python", "docker.io", true},
		{"Docker.IO/library/python", "docker.io", true},
		{"python@sha256:" + strings.Repeat("a", 64), "docker.io", true},
		{"ghcr.io/org/img:1", "ghcr.io", true},
		{"registry.example:5000/img", "registry.example:5000", true},
		{"registry.example/img", "registry.example", false},
		{"localhost/img", "localhost", false},
		{"quay.io/org/img", "quay.io", false},
		{"evil.io/docker.io/python", "evil.io", false},
		{"https://ghcr.io/org/img", "https:", false},
		{"", "docker.io", false},
	}
	for _, tc := range cases {
		if got := RegistryOf(tc.image); got != tc.registry {
			t.Errorf("RegistryOf(%q) = %q, want %q", tc.image, got, tc.registry)
		}
		if got := c.ImageAllowed(tc.image); got != tc.allowed {
			t.Errorf("ImageAllowed(%q) = %v, want %v", tc.image, got, tc.allowed)
		}
	}
}

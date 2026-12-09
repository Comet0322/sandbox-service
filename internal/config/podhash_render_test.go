package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/secret"
)

const renderTemplate = `apiVersion: v1
kind: Pod
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1001, runAsGroup: 2000, fsGroup: 2000}
  containers:
    - name: work
      image: example/work:1
      command: ["tail", "-f", "/dev/null"]
      volumeMounts: [{name: home, mountPath: /home/pod}]
    - name: side
      image: example/side:1
  volumes:
    - name: home
      emptyDir: {}
    - name: other
      emptyDir: {}
`

const baseRuntime = `    template: pod.yaml
    container: work
    execd: sidecar
    namespaces: [a]
    credential: {env: TOKEN}
    snapshot: {volume: home, include: [.], max_size: 1Gi}
`

func load(t *testing.T, execd, template, runtime string) *config.Config {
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
	w("sk", "sealed")
	w("key-a", "client-a-key-0123456789")
	w("pod.yaml", template)
	w("config.yaml", `instance: test
gateway_host: gw.example:8081
database: {url_file: db}
secrets: {master_key_file: master, payload_key_file: payload}
object_store: {endpoint: minio:9000, bucket: snaps, access_key_file: ak, secret_key_file: sk}
execd: `+execd+`
namespaces: [{name: a}, {name: b}]
runtimes_version: 1
clients:
  a: {key_file: key-a, runtimes: [r1]}
runtimes:
  r1:
`+runtime)
	c, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// render is the pod the runtime makes, without its hash label.
func render(t *testing.T, c *config.Config) any {
	t.Helper()
	keys, err := secret.New(c.Secrets.Master, c.Secrets.Payload)
	if err != nil {
		t.Fatal(err)
	}
	kc := kube.New(fake.NewClientset(), c.Instance, nil, nil)
	pd := kc.Render(c, c.Runtimes["r1"], keys, kube.PodSpec{Name: "p", Namespace: "a"})
	delete(pd.Labels, kube.HashLabel)
	return pd
}

// TestPodHashFollowsThePod changes one setting at a time: the pod hash
// changes exactly when the pod kube.Render makes changes.
func TestPodHashFollowsThePod(t *testing.T) {
	const execd = `{image: example/execd:1}`
	base := load(t, execd, renderTemplate, baseRuntime)
	h0, p0 := base.Runtimes["r1"].Hash, render(t, base)
	add := func(line string) string { return baseRuntime + "    " + line + "\n" }
	cases := []struct {
		name, execd, template, runtime string
		pod                            bool
	}{
		{"warm", execd, renderTemplate, add("warm: 3"), false},
		{"max", execd, renderTemplate, add("max: 7"), false},
		{"max_unavailable", execd, renderTemplate, add(`max_unavailable: "50%"`), false},
		{"max_creates_per_minute", execd, renderTemplate, add("max_creates_per_minute: 9"), false},
		{"namespaces", execd, renderTemplate, strings.Replace(baseRuntime, "[a]", "[a, b]", 1), false},
		{"start_timeout", execd, renderTemplate, add("start_timeout: 5m"), false},
		{"warm_max_age", execd, renderTemplate, add("warm_max_age: 1h"), false},
		{"ports", execd, renderTemplate, add(`ports: ["3000"]`), false},
		{"expiry", execd, renderTemplate, add("expiry: {default: 1h}"), false},
		{"paused_ttl", execd, renderTemplate, add("paused_ttl: 1h"), false},
		{"idle_policy", execd, renderTemplate, add("idle_policy: {idle_timeout: 10m}"), false},
		{"model_egress", execd, renderTemplate, add("model_egress: true"), false},
		{"snapshot include", execd, renderTemplate, strings.Replace(baseRuntime, "include: [.]", "include: [work], exclude: [tmp], retain: 1h", 1), false},
		{"template", execd, strings.Replace(renderTemplate, "work:1", "work:2", 1), baseRuntime, true},
		{"execd image", `{image: example/execd:2}`, renderTemplate, baseRuntime, true},
		{"execd pull policy", `{image: example/execd:1, image_pull_policy: Always}`, renderTemplate, baseRuntime, true},
		{"execd port", `{image: example/execd:1, port: 45000}`, renderTemplate, baseRuntime, true},
		{"execd mode", execd, renderTemplate, strings.Replace(baseRuntime, "execd: sidecar", "execd: workload", 1), true},
		{"execd mode by default (workload)", execd, renderTemplate, strings.Replace(baseRuntime, "    execd: sidecar\n", "", 1), true},
		{"container", execd, strings.Replace(renderTemplate, "      image: example/side:1", "      image: example/side:1\n      command: [sleep, infinity]\n      securityContext: {runAsUser: 1002}\n      volumeMounts: [{name: home, mountPath: /home/pod}]", 1), strings.Replace(baseRuntime, "container: work", "container: side", 1), true},
		{"credential env", execd, renderTemplate, strings.Replace(baseRuntime, "{env: TOKEN}", "{env: OTHER}", 1), true},
		{"credential container", execd, renderTemplate, strings.Replace(baseRuntime, "{env: TOKEN}", "{env: TOKEN, container: side}", 1), true},
		{"no_proxy without a proxy", execd, renderTemplate, add("no_proxy: [a.svc]"), false},
		{"egress_proxy", execd + "\negress_proxy: {url: \"http://proxy.ns.svc:3128\"}", renderTemplate, baseRuntime, true},
		{"snapshot max_size", execd, renderTemplate, strings.Replace(baseRuntime, "max_size: 1Gi", "max_size: 2Gi", 1), true},
		{"snapshot volume", execd, strings.Replace(renderTemplate, "volumeMounts: [{name: home, mountPath: /home/pod}]", "volumeMounts: [{name: home, mountPath: /home/pod}, {name: other, mountPath: /other}]", 1), strings.Replace(baseRuntime, "volume: home", "volume: other", 1), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := load(t, tc.execd, tc.template, tc.runtime)
			hashMoved := c.Runtimes["r1"].Hash != h0
			podMoved := !reflect.DeepEqual(render(t, c), p0)
			if podMoved != tc.pod {
				t.Fatalf("the rendered pod changed: %v, want %v", podMoved, tc.pod)
			}
			if hashMoved != podMoved {
				t.Fatalf("the pod changed: %v, but the hash changed: %v", podMoved, hashMoved)
			}
		})
	}
}

// TestProxyEnv: with an egress proxy, the workload container (only) gets
// the proxy with its pod's token, in place of the template's values, and
// NO_PROXY is the global list then the runtime's.
func TestProxyEnv(t *testing.T) {
	const execd = "{image: example/execd:1}\negress_proxy: {url: \"http://proxy.ns.svc:3128\", no_proxy: [.svc, 10.0.0.0/8]}"
	tmpl := strings.Replace(renderTemplate, "      command: [\"tail\", \"-f\", \"/dev/null\"]",
		"      command: [\"tail\", \"-f\", \"/dev/null\"]\n      env: [{name: HTTPS_PROXY, value: http://elsewhere:1}, {name: KEEP, value: x}, {name: no_proxy, value: '*'}]", 1)
	c := load(t, execd, tmpl, baseRuntime+"    no_proxy: [manager.example]\n")
	keys, _ := secret.New(c.Secrets.Master, c.Secrets.Payload)
	pd := kube.New(fake.NewClientset(), c.Instance, nil, nil).Render(c, c.Runtimes["r1"], keys, kube.PodSpec{Name: "p", Namespace: "a"})
	got := map[string][]string{}
	for _, e := range pd.Spec.Containers[0].Env {
		got[e.Name] = append(got[e.Name], e.Value)
	}
	proxy := "http://sandbox:" + keys.Egress("p") + "@proxy.ns.svc:3128"
	want := map[string][]string{"KEEP": {"x"}, "TOKEN": {keys.Credential("p")},
		"HTTP_PROXY": {proxy}, "HTTPS_PROXY": {proxy}, "http_proxy": {proxy}, "https_proxy": {proxy},
		"NO_PROXY": {".svc,10.0.0.0/8,manager.example"}, "no_proxy": {".svc,10.0.0.0/8,manager.example"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("workload env\n got %v\nwant %v", got, want)
	}
	for _, ct := range pd.Spec.Containers[1:] {
		for _, e := range ct.Env {
			if strings.Contains(strings.ToLower(e.Name), "proxy") {
				t.Errorf("container %s got %s", ct.Name, e.Name)
			}
		}
	}
	other := load(t, execd, tmpl, baseRuntime+"    no_proxy: [other.example]\n")
	if other.Runtimes["r1"].Hash == c.Runtimes["r1"].Hash {
		t.Error("a runtime's no_proxy does not move the pod hash")
	}
	if c.RuntimeSet().Format != 2 || load(t, "{image: example/execd:1}", renderTemplate, baseRuntime).RuntimeSet().Format != 1 {
		t.Error("format 2 is for a set with a proxy only")
	}
}

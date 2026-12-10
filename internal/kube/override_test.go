package kube_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/secret"
)

// The template has everything an override must drop: workload env, mounts,
// ports, a probe, args, a sidecar, an init container and a volume besides
// the snapshot's.
const overrideTemplate = `apiVersion: v1
kind: Pod
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1001, runAsGroup: 2000, fsGroup: 2000}
  imagePullSecrets: [{name: pull}]
  initContainers:
    - name: prep
      image: example/prep:1
  containers:
    - name: work
      image: example/work:1
      command: ["/bin/agent"]
      args: ["--serve"]
      env: [{name: TEMPLATE_SECRET, value: x}, {name: HTTPS_PROXY, value: http://elsewhere:1}]
      ports: [{containerPort: 8000}]
      readinessProbe: {tcpSocket: {port: 8000}}
      resources: {requests: {cpu: 100m, memory: 128Mi}, limits: {memory: 1Gi}}
      volumeMounts: [{name: home, mountPath: /home/pod}, {name: cache, mountPath: /cache}]
    - name: side
      image: example/side:1
  volumes:
    - name: home
      emptyDir: {}
    - name: cache
      emptyDir: {}
`

func loadOverride(t *testing.T, execd string) *config.Config {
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
	w("pod.yaml", overrideTemplate)
	w("config.yaml", `instance: test
gateway_host: gw.example:8081
database: {url_file: db}
secrets: {master_key_file: master, payload_key_file: payload}
object_store: {endpoint: minio:9000, bucket: snaps, access_key_file: ak, secret_key_file: sk}
execd: {image: example/execd:1}
egress_proxy: {url: "http://proxy.ns.svc:3128", no_proxy: [.svc]}
namespaces: [{name: a}]
registries: [docker.io]
runtimes_version: 1
clients:
  a: {key_file: key-a, runtimes: [r1], image_override: true}
runtimes:
  r1:
    template: pod.yaml
    container: work
    namespaces: [a]
    ports: ["8000"]
    credential: {container: work, env: TOKEN}
    snapshot: {volume: home, include: [.], max_size: 1Gi}
`+execd)
	c, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func renderOverride(t *testing.T, c *config.Config, o *kube.Workload) *corev1.Pod {
	t.Helper()
	keys, err := secret.New(c.Secrets.Master, c.Secrets.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return kube.New(fake.NewClientset(), c.Instance, nil, nil).Render(c, c.Runtimes["r1"], keys,
		kube.PodSpec{Name: "p", Namespace: "a", Override: o})
}

func names[T any](xs []T, name func(T) string) []string {
	out := []string{}
	for _, x := range xs {
		out = append(out, name(x))
	}
	return out
}

func envNames(env []corev1.EnvVar) []string {
	return names(env, func(e corev1.EnvVar) string { return e.Name })
}

// TestRenderOverrideKeepsOnlyTheServiceLayer: with an override, the pod is
// the new workload container and the service's layer, nothing else of the
// template's containers or volumes.
func TestRenderOverrideKeepsOnlyTheServiceLayer(t *testing.T) {
	c := loadOverride(t, "    execd: sidecar\n")
	o := &kube.Workload{Image: "python:3.12-alpine", Command: []string{"python", "-m", "http.server", "8000"}}
	pd := renderOverride(t, c, o)
	s := pd.Spec

	if got := names(s.Containers, func(c corev1.Container) string { return c.Name }); !slices.Equal(got, []string{"work", config.ExecdContainer}) {
		t.Fatalf("containers %v: the sidecar must go", got)
	}
	if len(s.InitContainers) != 0 {
		t.Errorf("init containers %v: the template's must go", s.InitContainers)
	}
	if got := names(s.Volumes, func(v corev1.Volume) string { return v.Name }); !slices.Equal(got, []string{"home", kube.WorkloadTmpVolume, config.ExecdTmpVolume}) {
		t.Errorf("volumes %v: only the snapshot's and the service's", got)
	}
	if !reflect.DeepEqual(s.ImagePullSecrets, []corev1.LocalObjectReference{{Name: "pull"}}) {
		t.Errorf("pull secrets %v: the template's stay", s.ImagePullSecrets)
	}
	if s.SecurityContext == nil || *s.SecurityContext.RunAsUser != 1001 {
		t.Errorf("pod security context %v: the template's stays", s.SecurityContext)
	}

	w := s.Containers[0]
	env := w.Env
	w.Env = nil
	want := corev1.Container{
		Name:    "work",
		Image:   "python:3.12-alpine",
		Command: []string{"python", "-m", "http.server", "8000"},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
		},
		SecurityContext: s.Containers[1].SecurityContext, // the service's, as execd's
		VolumeMounts:    []corev1.VolumeMount{{Name: kube.WorkloadTmpVolume, MountPath: "/tmp"}, {Name: "home", MountPath: "/home/pod"}},
	}
	if !reflect.DeepEqual(w, want) {
		t.Errorf("workload container\n got %+v\nwant %+v", w, want)
	}
	if got := envNames(env); !slices.Equal(got, []string{"TOKEN", "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy"}) {
		t.Errorf("workload env %v: the credential and the proxy only", got)
	}
	for _, e := range env {
		if e.Name == "HTTPS_PROXY" && !strings.Contains(e.Value, "@proxy.ns.svc:3128") {
			t.Errorf("HTTPS_PROXY %q is not the service's proxy", e.Value)
		}
	}
	if w.SecurityContext == nil || !*w.SecurityContext.ReadOnlyRootFilesystem || *w.SecurityContext.RunAsUser != 1001 {
		t.Errorf("workload security context %+v: the service's restricted one", w.SecurityContext)
	}
}

// TestRenderOverrideInjectedExecd: with execd in the workload, execd wraps
// the override's entrypoint, as it wraps the template's.
func TestRenderOverrideInjectedExecd(t *testing.T) {
	c := loadOverride(t, "    execd: workload\n")
	pd := renderOverride(t, c, &kube.Workload{Image: "python:3.12-alpine", Command: []string{"python", "-m", "http.server"}})
	w := pd.Spec.Containers[0]
	if w.Name != "work" || len(w.Args) != 0 {
		t.Fatalf("workload %s args %q", w.Name, w.Args)
	}
	if !slices.Equal(w.Command[len(w.Command)-4:], []string{"--", "python", "-m", "http.server"}) || w.Command[0] != kube.ExecdDir+"/execd" {
		t.Errorf("command %q: execd, then the entrypoint", w.Command)
	}
	if got := names(pd.Spec.InitContainers, func(c corev1.Container) string { return c.Name }); !slices.Equal(got, []string{config.ExecdInstallContainer}) {
		t.Errorf("init containers %v: execd's install only", got)
	}
	if slices.Contains(envNames(w.Env), "TEMPLATE_SECRET") {
		t.Errorf("template env leaked: %v", envNames(w.Env))
	}
}

// TestRenderWithoutOverrideKeepsTheTemplate: the runtime's own pod is
// unchanged by the override path.
func TestRenderWithoutOverrideKeepsTheTemplate(t *testing.T) {
	pd := renderOverride(t, loadOverride(t, "    execd: sidecar\n"), nil)
	if got := names(pd.Spec.Containers, func(c corev1.Container) string { return c.Name }); !slices.Equal(got, []string{"work", "side", config.ExecdContainer}) {
		t.Fatalf("containers %v", got)
	}
	if w := pd.Spec.Containers[0]; w.Image != "example/work:1" || !slices.Equal(w.Args, []string{"--serve"}) || !slices.Contains(envNames(w.Env), "TEMPLATE_SECRET") {
		t.Errorf("workload %+v", w)
	}
}

// TestExecdPorts reads back from a rendered pod where its execds are, in
// either mode.
func TestExecdPorts(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		service    int
		inWorkload bool
	}{{"sidecar", 44772, false}, {"workload", 44773, true}} {
		pd := renderOverride(t, loadOverride(t, "    execd: "+tc.mode+"\n"), nil)
		service, inWorkload, ok := kube.ExecdPorts(pd)
		if !ok || service != tc.service || inWorkload != tc.inWorkload {
			t.Errorf("%s: service %d, in workload %v, ok %v; want %d, %v", tc.mode, service, inWorkload, ok, tc.service, tc.inWorkload)
		}
	}
}

// TestRenderRestoreFetchesNothing: the restore init container runs execd
// on the service execd's port, with the bootstrap verifier only: no URL,
// no credential, nothing it could fetch a snapshot with.
func TestRenderRestoreFetchesNothing(t *testing.T) {
	c := loadOverride(t, "    execd: sidecar\n")
	keys, err := secret.New(c.Secrets.Master, c.Secrets.Payload)
	if err != nil {
		t.Fatal(err)
	}
	pd := kube.New(fake.NewClientset(), c.Instance, nil, nil).Render(c, c.Runtimes["r1"], keys,
		kube.PodSpec{Name: "p", Namespace: "a", Restore: true})
	var restore *corev1.Container
	for i := range pd.Spec.InitContainers {
		if pd.Spec.InitContainers[i].Name == config.RestoreContainer {
			restore = &pd.Spec.InitContainers[i]
		}
	}
	if restore == nil {
		t.Fatal("no restore init container")
	}
	if got := envNames(restore.Env); !slices.Equal(got, []string{"EXECD_ACCESS_TOKEN"}) {
		t.Fatalf("restore env %v", got)
	}
	cmd := strings.Join(restore.Command, " ")
	if !strings.Contains(cmd, "execd --init-auth --port 44772 &") || strings.Contains(cmd, "curl") || strings.Contains(cmd, "http") {
		t.Fatalf("restore command %q", cmd)
	}
	if kube.RestoreRunning(pd) {
		t.Fatal("running without a status")
	}
	pd.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: config.RestoreContainer,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	if !kube.RestoreRunning(pd) {
		t.Fatal("a running restore container is not seen")
	}
	if p := renderOverride(t, c, nil); slices.ContainsFunc(p.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == config.RestoreContainer }) {
		t.Fatal("a restore container without a restore")
	}
}

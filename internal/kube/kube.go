// Package kube creates, watches and deletes the service's pods in its
// namespaces. It needs, per namespace: pods create, delete, get, list and
// watch, get on the anchor Deployment, and get, list and watch on
// networkpolicies when it watches them.
package kube

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	listerv1 "k8s.io/client-go/listers/core/v1"
	listernetv1 "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/secret"
)

// Labels on every pod of the service.
const (
	AttemptAnnotation = "sandbox-service/create-attempt"
	ManagedBy         = "app.kubernetes.io/managed-by"
	ManagedByValue    = "sandbox-service"
	InstanceLabel     = "sandbox-service/instance"
	RuntimeLabel      = "sandbox-service/runtime"
	HashLabel         = "sandbox-service/template"
	RoleLabel         = "sandbox-service/role"
)

// Client is the service's view of Kubernetes.
type Client struct {
	cs        kubernetes.Interface
	instance  string
	listers   map[string]listerv1.PodLister
	synced    map[string]cache.InformerSynced
	factories map[string]informers.SharedInformerFactory
	stops     map[string]context.CancelFunc
	owners    map[string]*metav1.OwnerReference
	mu        sync.Mutex
	onChange  func(*corev1.Pod, bool)
	// The NetworkPolicies of each namespace, when WatchNetworkPolicies.
	policies       map[string]listernetv1.NetworkPolicyLister
	policiesSynced map[string]cache.InformerSynced
}

// New prepares informers on the instance's pods in each namespace. Start
// runs them. onChange is told of every change (deleted true for a delete).
func New(cs kubernetes.Interface, instance string, namespaces []string, onChange func(pod *corev1.Pod, deleted bool)) *Client {
	c := &Client{cs: cs, instance: instance, listers: map[string]listerv1.PodLister{}, synced: map[string]cache.InformerSynced{},
		factories: map[string]informers.SharedInformerFactory{}, stops: map[string]context.CancelFunc{},
		owners: map[string]*metav1.OwnerReference{}, onChange: onChange}
	sel := labels.SelectorFromSet(labels.Set{ManagedBy: ManagedByValue, InstanceLabel: instance}).String()
	for _, ns := range namespaces {
		f := informers.NewSharedInformerFactoryWithOptions(cs, 5*time.Minute, informers.WithNamespace(ns),
			informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = sel }))
		inf := f.Core().V1().Pods()
		_, _ = inf.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    func(o any) { c.notify(o, false) },
			UpdateFunc: func(_, o any) { c.notify(o, false) },
			DeleteFunc: func(o any) {
				if t, ok := o.(cache.DeletedFinalStateUnknown); ok {
					o = t.Obj
				}
				c.notify(o, true)
			},
		})
		c.listers[ns] = inf.Lister()
		c.synced[ns] = inf.Informer().HasSynced
		c.factories[ns] = f
	}
	return c
}

// WatchNetworkPolicies adds a watch on every NetworkPolicy of the
// namespaces (get, list and watch on networkpolicies). Call before Start.
func (c *Client) WatchNetworkPolicies() {
	c.policies, c.policiesSynced = map[string]listernetv1.NetworkPolicyLister{}, map[string]cache.InformerSynced{}
	for ns := range c.listers {
		f := informers.NewSharedInformerFactoryWithOptions(c.cs, 5*time.Minute, informers.WithNamespace(ns))
		inf := f.Networking().V1().NetworkPolicies()
		c.policies[ns] = inf.Lister()
		c.policiesSynced[ns] = inf.Informer().HasSynced
		c.factories[ns+"/networkpolicies"] = f
	}
}

// Watching reports whether the pods of ns are watched: a namespace whose
// pods could not be listed at Start gets no pods.
func (c *Client) Watching(ns string) bool {
	synced := c.synced[ns]
	return synced != nil && synced()
}

// NetworkPolicies returns ns's NetworkPolicies from the watch; ok is false
// until the watch has listed them (no rights, or no watch).
func (c *Client) NetworkPolicies(ns string) (policies []*networkingv1.NetworkPolicy, ok bool) {
	l := c.policies[ns]
	if l == nil || !c.policiesSynced[ns]() {
		return nil, false
	}
	ps, err := l.NetworkPolicies(ns).List(labels.Everything())
	return ps, err == nil
}

func (c *Client) notify(o any, deleted bool) {
	if pd, ok := o.(*corev1.Pod); ok && c.onChange != nil {
		c.onChange(pd, deleted)
	}
}

// Start runs the informers until ctx ends and waits up to wait for their
// first list. It returns the namespaces whose pods could not be listed (no
// rights, or no such namespace): the caller treats them as unhealthy.
func (c *Client) Start(ctx context.Context, wait time.Duration) []string {
	for ns, f := range c.factories {
		fctx, stop := context.WithCancel(ctx)
		c.stops[ns] = stop
		f.Start(fctx.Done())
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var unsynced []string
	for ns, synced := range c.synced {
		if !cache.WaitForCacheSync(wctx.Done(), synced) {
			unsynced = append(unsynced, ns)
			// Stop retrying: the namespace stays unhealthy until a restart.
			c.stops[ns]()
		}
	}
	return unsynced
}

// Get returns a pod from the watch, nil when it does not exist.
func (c *Client) Get(ns, name string) *corev1.Pod {
	l := c.listers[ns]
	if l == nil {
		return nil
	}
	pd, err := l.Pods(ns).Get(name)
	if err != nil {
		return nil
	}
	return pd
}

// ExecdPorts reads how a pod was rendered: the port of its service execd
// (the sidecar's execd-service port) and whether clients' execd runs in
// another container (a port named execd there, workload mode). ok is false
// when the pod has no service execd.
func ExecdPorts(pd *corev1.Pod) (service int, inWorkload, ok bool) {
	for _, c := range pd.Spec.Containers {
		for _, p := range c.Ports {
			switch {
			case c.Name == config.ExecdContainer && p.Name == "execd-service":
				service, ok = int(p.ContainerPort), true
			case c.Name != config.ExecdContainer && p.Name == "execd":
				inWorkload = true
			}
		}
	}
	return service, inWorkload, ok
}

// OnlyHolder reports whether pod name is, in the watch, a running pod of
// the instance in ns with this IP, not being deleted, and whether no other
// pod of the instance there has the IP. A dead pod's IP can be handed to a
// new pod before the store hears of the death; this is the live check.
func (c *Client) OnlyHolder(ns, name, ip string) bool {
	l := c.listers[ns]
	if l == nil {
		return false
	}
	pods, err := l.Pods(ns).List(labels.Everything())
	if err != nil {
		return false
	}
	held := false
	for _, pd := range pods {
		if !hasIP(pd, ip) {
			continue
		}
		if pd.Name != name || pd.DeletionTimestamp != nil || pd.Status.Phase != corev1.PodRunning {
			return false
		}
		held = true
	}
	return held
}

func hasIP(pd *corev1.Pod, ip string) bool {
	if pd.Status.PodIP == ip {
		return true
	}
	for _, a := range pd.Status.PodIPs {
		if a.IP == ip {
			return true
		}
	}
	return false
}

// List returns every pod of the instance, from the watch.
func (c *Client) List() []*corev1.Pod {
	var out []*corev1.Pod
	for _, l := range c.listers {
		pods, _ := l.List(labels.Everything())
		out = append(out, pods...)
	}
	return out
}

// ResolveOwner reads the anchor Deployment's UID; pods created in ns from
// then on name it as their owner.
func (c *Client) ResolveOwner(ctx context.Context, ns, owner string) error {
	if owner == "" {
		return nil
	}
	name := strings.TrimPrefix(owner, "deployment/")
	d, err := c.cs.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("anchor %s in %s: %w", owner, ns, err)
	}
	f := false
	c.mu.Lock()
	c.owners[ns] = &metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: d.Name, UID: d.UID,
		Controller: &f, BlockOwnerDeletion: &f}
	c.mu.Unlock()
	return nil
}

// Create never adopts an existing Pod solely by name.
func (c *Client) Create(ctx context.Context, pd *corev1.Pod) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := c.cs.CoreV1().Pods(pd.Namespace).Create(ctx, pd, metav1.CreateOptions{})
	return err
}

// Delete deletes a pod; one already gone is not an error.
func (c *Client) Delete(ctx context.Context, ns, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := c.cs.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// PodAbsent uses a current, namespaced read. A watch miss, an API error or
// a deletion timestamp cannot establish that the assigned Pod is gone.
func (c *Client) PodAbsent(ctx context.Context, ns, name string) (bool, error) {
	if ns == "" || c.listers[ns] == nil || name == "" {
		return false, fmt.Errorf("invalid pod or namespace outside service scope")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := c.cs.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// PodSpec is what one pod needs beyond its runtime.
type PodSpec struct {
	Name      string
	Namespace string
	// Restore adds the restore init container: the service unpacks a
	// snapshot through it before the workload starts.
	Restore bool
	// Override, when set, replaces the template's workload container with
	// one of the sandbox's own.
	Override *Workload
}

// Workload is a sandbox's own workload container: its image and command.
type Workload struct {
	Image   string
	Command []string
}

// PodLabels are the labels of every pod of the runtime: its template's and
// the service's.
func PodLabels(instance string, rt *config.Runtime) map[string]string {
	out := map[string]string{}
	for k, v := range rt.Pod.Labels {
		out[k] = v
	}
	out[ManagedBy], out[InstanceLabel], out[RuntimeLabel] = ManagedByValue, instance, rt.Name
	out[HashLabel], out[RoleLabel] = rt.Hash, "sandbox"
	return out
}

// Render builds a pod of the runtime: the operator's template, plus the
// service's labels, owner, execd container, restore init container and
// credential. With an override, the template keeps only its pod settings:
// see overrideWorkload.
func (c *Client) Render(cfg *config.Config, rt *config.Runtime, keys *secret.Keys, ps PodSpec) *corev1.Pod {
	pd := rt.Pod.DeepCopy()
	wi := rt.Workload
	if ps.Override != nil {
		overrideWorkload(rt, pd, *ps.Override)
		wi = 0
	}
	pd.TypeMeta = metav1.TypeMeta{}
	pd.Name, pd.Namespace = ps.Name, ps.Namespace
	pd.GenerateName = ""
	if pd.Labels == nil {
		pd.Labels = map[string]string{}
	}
	for k, v := range PodLabels(cfg.Instance, rt) {
		pd.Labels[k] = v
	}
	c.mu.Lock()
	if o := c.owners[ps.Namespace]; o != nil {
		pd.OwnerReferences = []metav1.OwnerReference{*o}
	}
	c.mu.Unlock()
	s := &pd.Spec
	s.RestartPolicy = corev1.RestartPolicyNever
	f := false
	s.AutomountServiceAccountToken = &f
	if s.EnableServiceLinks == nil {
		s.EnableServiceLinks = &f
	}
	if s.Hostname == "" {
		s.Hostname = "sandbox"
	}
	if rt.Credential != nil {
		for i := range s.Containers {
			if s.Containers[i].Name == rt.Credential.Container {
				s.Containers[i].Env = append(s.Containers[i].Env, corev1.EnvVar{Name: rt.Credential.Env, Value: keys.Credential(ps.Name)})
			}
		}
	}
	if rt.Proxy != nil {
		w := &s.Containers[wi]
		w.Env = withProxyEnv(w.Env, rt, keys.Egress(ps.Name))
	}

	tmpSize := resource.MustParse("64Mi")
	if rt.Snapshot != nil {
		// A snapshot is staged here whole; a restore's upload holds it
		// twice for a moment (execd's multipart buffer and the file).
		tmpSize = *resource.NewQuantity(2*rt.MaxBytes+512<<20, resource.BinarySI)
	}
	s.Volumes = append(s.Volumes, corev1.Volume{Name: config.ExecdTmpVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &tmpSize}}})
	mounts := []corev1.VolumeMount{{Name: config.ExecdTmpVolume, MountPath: "/tmp"}}
	if rt.Snapshot != nil {
		mounts = append(mounts, corev1.VolumeMount{Name: rt.Snapshot.Volume, MountPath: rt.SnapshotMount})
	}
	sc := securityContext(rt)
	verifier := corev1.EnvVar{Name: "EXECD_ACCESS_TOKEN", Value: keys.BootstrapVerifier(ps.Name)}
	if rt.InWorkload() {
		injectExecd(rt, &s.Containers[wi], s, verifier, sc)
	}
	port := int32(rt.ServicePort(rt.ExecdSpec.Port))
	s.Containers = append(s.Containers, corev1.Container{
		Name:            config.ExecdContainer,
		Image:           rt.ExecdSpec.Image,
		ImagePullPolicy: corev1.PullPolicy(rt.ExecdSpec.ImagePullPolicy),
		Args:            []string{"--init-auth", "--port", strconv.Itoa(int(port))},
		Env:             []corev1.EnvVar{verifier},
		Ports:           []corev1.ContainerPort{{Name: "execd-service", ContainerPort: port}},
		ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/ping", Port: intstr.FromInt32(port)}},
			PeriodSeconds: 2, TimeoutSeconds: 2},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
		SecurityContext: sc,
		VolumeMounts:    mounts,
	})
	if ps.Restore && rt.Snapshot != nil {
		s.InitContainers = append(s.InitContainers, corev1.Container{
			Name:            config.RestoreContainer,
			Image:           rt.ExecdSpec.Image,
			ImagePullPolicy: corev1.PullPolicy(rt.ExecdSpec.ImagePullPolicy),
			Command:         []string{"/bin/sh", "-c", restoreInit(int(port))},
			Env:             []corev1.EnvVar{verifier},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			},
			SecurityContext: sc,
			VolumeMounts:    mounts,
		})
	}
	return pd
}

// proxyEnvNames are the variables that point a workload at the egress
// proxy; the template's own values of them are dropped.
var proxyEnvNames = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy"}

// withProxyEnv points the workload at the runtime's egress proxy with the
// pod's token, and lists what it reaches directly.
func withProxyEnv(env []corev1.EnvVar, rt *config.Runtime, ticket string) []corev1.EnvVar {
	u, _ := url.Parse(rt.Proxy.URL) // checked at load
	proxy := (&url.URL{Scheme: "http", User: url.UserPassword("sandbox", ticket), Host: u.Host}).String()
	noProxy := strings.Join(slices.Concat(rt.Proxy.NoProxy, rt.NoProxy), ",")
	env = slices.DeleteFunc(slices.Clone(env), func(e corev1.EnvVar) bool { return slices.Contains(proxyEnvNames, e.Name) })
	for _, n := range proxyEnvNames {
		v := proxy
		if strings.EqualFold(n, "no_proxy") {
			v = noProxy
		}
		env = append(env, corev1.EnvVar{Name: n, Value: v})
	}
	return env
}

// RestoreArchive is where the service uploads the snapshot it restores, in
// the restore init container; RestoreStatus is the file it writes there
// when it is done: "ok", or "failed".
const (
	RestoreArchive = "/tmp/restore.tar.zst"
	RestoreStatus  = "/tmp/restore.status"
)

// restoreInit is the restore init container's command. It fetches
// nothing: it runs execd on the service execd's port, through which the
// service (which binds it as it binds the sidecar's) uploads the snapshot
// and runs RestoreScript, and ends when the service writes RestoreStatus,
// failing the pod unless that says ok. The pause before ending lets execd
// answer the command that wrote it.
func restoreInit(port int) string {
	return `/usr/local/bin/execd --init-auth --port ` + strconv.Itoa(port) + ` &
while [ ! -s ` + RestoreStatus + ` ]; do sleep 1; done
sleep 1
kill $! 2>/dev/null
[ "$(cat ` + RestoreStatus + `)" = ok ] || { echo "the restore failed" >&2; exit 1; }
echo restored`
}

// RestoreScript unpacks the uploaded snapshot, SNAPSHOT_FILE, into the
// volume. --no-overwrite-dir leaves the volume's root alone: it belongs to
// root, and a non-root user cannot change it (execd lab, rule 2).
const RestoreScript = `set -eu
tar --zstd --no-overwrite-dir -xpf "$SNAPSHOT_FILE" -C "$SNAPSHOT_DIR"
rm -f "$SNAPSHOT_FILE"
echo restored`

// RestoreRunning reports whether pd's restore init container runs: the
// service may restore through it now.
func RestoreRunning(pd *corev1.Pod) bool {
	for _, cs := range pd.Status.InitContainerStatuses {
		if cs.Name == config.RestoreContainer {
			return cs.State.Running != nil
		}
	}
	return false
}

// ExecdDir is where execd is copied into the workload container.
const ExecdDir = "/opt/sandbox-execd"

// injectExecd copies execd into the workload container and makes it the
// container's init process: it serves on execd's port and runs the
// workload's own command as its entrypoint, at once or (start: on_bind) when
// a sandbox binds the pod, with the bind's env. The entrypoint's exit ends
// the container.
func injectExecd(rt *config.Runtime, w *corev1.Container, s *corev1.PodSpec, verifier corev1.EnvVar, sc *corev1.SecurityContext) {
	s.Volumes = append(s.Volumes, corev1.Volume{Name: config.ExecdBinVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	mount := corev1.VolumeMount{Name: config.ExecdBinVolume, MountPath: ExecdDir}
	s.InitContainers = append([]corev1.Container{{
		Name:            config.ExecdInstallContainer,
		Image:           rt.ExecdSpec.Image,
		ImagePullPolicy: corev1.PullPolicy(rt.ExecdSpec.ImagePullPolicy),
		Command:         []string{"sh", "-c", "cp /usr/local/bin/execd " + ExecdDir + "/execd && mkdir -p " + ExecdDir + "/tmp"},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
		},
		SecurityContext: sc,
		VolumeMounts:    []corev1.VolumeMount{mount},
	}}, s.InitContainers...)
	port := rt.ExecdSpec.Port
	orig := append(append([]string{}, w.Command...), w.Args...)
	args := []string{ExecdDir + "/execd", "--init", "--init-auth", "--port", strconv.Itoa(port)}
	if rt.Start == "on_bind" {
		args = append(args, "--runtime-init")
	}
	w.Command = append(append(args, "--"), orig...)
	w.Args = nil
	w.Env = append(w.Env, verifier)
	// execd keeps command output under os.TempDir(); the image's /tmp may
	// not be usable before the workload prepares it (or the root may be
	// read-only), so it gets a directory of its own unless the template
	// sets TMPDIR.
	hasTmp := false
	for _, e := range w.Env {
		hasTmp = hasTmp || e.Name == "TMPDIR"
	}
	if !hasTmp {
		w.Env = append(w.Env, corev1.EnvVar{Name: "TMPDIR", Value: ExecdDir + "/tmp"})
	}
	w.VolumeMounts = append(w.VolumeMounts, mount)
	w.Ports = append(w.Ports, corev1.ContainerPort{Name: "execd", ContainerPort: int32(port)})
	if w.ReadinessProbe == nil {
		w.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/ping", Port: intstr.FromInt32(int32(port))}},
			PeriodSeconds: 2, TimeoutSeconds: 2}
	}
}

// WorkloadTmpVolume is an override workload's /tmp: its root is read-only.
const WorkloadTmpVolume = "workload-tmp"

// overrideWorkload replaces the template's containers with one new workload
// container, under the template workload's name and resources: the
// sandbox's image, its entrypoint as the command, no args (the image's CMD
// would otherwise follow it), and none of the template's env, mounts,
// ports or probes. The template's sidecars, init containers and volumes go,
// except the snapshot volume, which is mounted where the runtime keeps it.
// Pod settings (security context, pull secrets, service account,
// scheduling) stay.
func overrideWorkload(rt *config.Runtime, pd *corev1.Pod, o Workload) {
	s := &pd.Spec
	t := s.Containers[rt.Workload]
	w := corev1.Container{Name: t.Name, Image: o.Image, Command: slices.Clone(o.Command), Resources: t.Resources,
		SecurityContext: securityContext(rt),
		VolumeMounts:    []corev1.VolumeMount{{Name: WorkloadTmpVolume, MountPath: "/tmp"}}}
	var vols []corev1.Volume
	if rt.Snapshot != nil {
		w.VolumeMounts = append(w.VolumeMounts, corev1.VolumeMount{Name: rt.Snapshot.Volume, MountPath: rt.SnapshotMount})
		for _, v := range s.Volumes {
			if v.Name == rt.Snapshot.Volume {
				vols = append(vols, v)
			}
		}
	}
	size := resource.MustParse("1Gi")
	s.Volumes = append(vols, corev1.Volume{Name: WorkloadTmpVolume,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &size}}})
	s.Containers = []corev1.Container{w}
	s.InitContainers = nil
}

func securityContext(rt *config.Runtime) *corev1.SecurityContext {
	t, f := true, false
	uid, gid := rt.UID, rt.GID
	return &corev1.SecurityContext{
		RunAsUser:                &uid,
		RunAsGroup:               &gid,
		RunAsNonRoot:             &t,
		AllowPrivilegeEscalation: &f,
		ReadOnlyRootFilesystem:   &t,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// ListSandboxPods reads Kubernetes directly for the inventory. HasSynced
// only confirms the initial list and cannot detect a disconnected watch.
func (c *Client) ListSandboxPods(ctx context.Context, ns string) ([]corev1.Pod, error) {
	if ns == "" || c.listers[ns] == nil {
		return nil, fmt.Errorf("namespace outside service scope")
	}
	sel := labels.SelectorFromSet(labels.Set{ManagedBy: ManagedByValue, InstanceLabel: c.instance, RoleLabel: "sandbox"})
	list, err := c.cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
	if err != nil {
		return nil, err
	}
	if list.Continue != "" {
		return nil, fmt.Errorf("incomplete pod list")
	}
	return list.Items, nil
}

// Retiring confirms the original Pod still owns this address during deletion.
func (c *Client) Retiring(ctx context.Context, original *corev1.Pod) bool {
	pd, err := c.cs.CoreV1().Pods(original.Namespace).Get(ctx, original.Name, metav1.GetOptions{})
	return err == nil && pd.DeletionTimestamp != nil && original.UID != "" && pd.UID == original.UID &&
		pd.Status.Phase == corev1.PodRunning && original.Status.PodIP != "" && pd.Status.PodIP == original.Status.PodIP
}

// CurrentPod bypasses the watch when recovering a lost Create response.
func (c *Client) CurrentPod(ctx context.Context, ns, name string) (*corev1.Pod, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.cs.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
}

// DeleteObserved never removes a replacement that arrived after GET.
func (c *Client) DeleteObserved(ctx context.Context, pd *corev1.Pod) error {
	if pd.UID == "" {
		return fmt.Errorf("cannot retire a Pod without a UID")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.cs.CoreV1().Pods(pd.Namespace).Delete(ctx, pd.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pd.UID}})
}

package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Comet0322/sandbox-service/internal/config"
)

// sdkDefaultLimits is what OpenSandbox's SDKs send as resourceLimits when
// the caller gives none, so it counts as no limits, like an absent one.
var sdkDefaultLimits = map[string]string{"cpu": "1", "memory": "2Gi"}

// resourceNames maps OpenSandbox's resource keys to Kubernetes ones.
var resourceNames = map[string]corev1.ResourceName{
	"cpu":               corev1.ResourceCPU,
	"memory":            corev1.ResourceMemory,
	"gpu":               "nvidia.com/gpu",
	"nvidia.com/gpu":    "nvidia.com/gpu",
	"disk":              corev1.ResourceEphemeralStorage,
	"storage":           corev1.ResourceEphemeralStorage,
	"ephemeral-storage": corev1.ResourceEphemeralStorage,
}

// checkResources refuses a create's resourceLimits or resourceRequests
// unless each value equals the runtime workload container's own: a sandbox
// gets its runtime's resources, so another value would be dropped.
func checkResources(field string, raw json.RawMessage, sdkDefault map[string]string, runtime corev1.ResourceList, rtName string) error {
	if !present(raw) {
		return nil
	}
	var asked map[string]string
	if err := json.Unmarshal(raw, &asked); err != nil {
		return fmt.Errorf("%s must be an object of strings: %v", field, err)
	}
	if sdkDefault != nil && sameQuantities(asked, sdkDefault) {
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(asked)) {
		name, ok := resourceNames[key]
		if !ok {
			return fmt.Errorf("%s.%s is not a known resource (known: cpu, memory, gpu, disk)", field, key)
		}
		q, err := resource.ParseQuantity(asked[key])
		if err != nil {
			return fmt.Errorf("%s.%s %q is not a quantity", field, key, asked[key])
		}
		have, ok := runtime[name]
		if !ok {
			return fmt.Errorf("%s.%s %q: runtime %s sets no %s; a sandbox gets its runtime's resources", field, key, asked[key], rtName, name)
		}
		if q.Cmp(have) != 0 {
			return fmt.Errorf("%s.%s %q is not runtime %s's %s (%s); a sandbox gets its runtime's resources", field, key, asked[key], rtName, name, have.String())
		}
	}
	return nil
}

// sameQuantities reports whether a and b name the same keys with equal
// quantities.
func sameQuantities(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok {
			return false
		}
		x, err1 := resource.ParseQuantity(v)
		y, err2 := resource.ParseQuantity(w)
		if err1 != nil || err2 != nil || x.Cmp(y) != 0 {
			return false
		}
	}
	return true
}

// workloadResources is the runtime workload container's resources.
func workloadResources(rt *config.Runtime) corev1.ResourceRequirements {
	return rt.Pod.Spec.Containers[rt.Workload].Resources
}

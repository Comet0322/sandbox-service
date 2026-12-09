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
// the caller gives none, so it counts as no limits even on a runtime smaller
// than it.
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

// checkResources treats the runtime workload container's resources as a
// ceiling: a sandbox always gets its runtime's resources, so a create asking
// for no more than those is met, and one asking for more is refused with
// what the runtime provides. A limit the runtime leaves unset is unlimited,
// so any limit is met; a request it leaves unset guarantees nothing.
func checkResources(field string, raw json.RawMessage, sdkDefault map[string]string, runtime corev1.ResourceList, unsetIsUnlimited bool, rtName string) error {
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
			if unsetIsUnlimited {
				continue
			}
			return fmt.Errorf("%s.%s %q is more than runtime %s provides (no %s); a sandbox gets its runtime's resources", field, key, asked[key], rtName, name)
		}
		if q.Cmp(have) > 0 {
			return fmt.Errorf("%s.%s %q is more than runtime %s provides (%s %s); a sandbox gets its runtime's resources", field, key, asked[key], rtName, name, have.String())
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

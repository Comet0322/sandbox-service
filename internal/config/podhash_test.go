package config

import (
	"reflect"
	"testing"
)

// Every field of Runtime (and of the structs it holds) is one of:
var (
	// podFields go into the pod (kube.Render reads them): in podShape.
	podFields = map[string]bool{
		"Runtime.Template": true, "Runtime.Execd": true, "Runtime.Start": true, "Runtime.Container": true,
		"Runtime.Credential": true, "Credential.Container": true, "Credential.Env": true,
		"Runtime.Snapshot": true, "Snapshot.Volume": true, "Snapshot.MaxSize": true, "Snapshot.Transport": true,
		"Runtime.NoProxy": true,
	}
	// poolFields shape the pool, the sandboxes' lives or the gateway, not
	// the pod: a change keeps the warm pods.
	poolFields = map[string]bool{
		"Runtime.Namespaces": true, "Runtime.Warm": true, "Runtime.Max": true, "Runtime.MaxUnavailable": true, "Runtime.MaxCreatesPerMinute": true,
		"Runtime.StartTimeout": true, "Runtime.WarmMaxAge": true, "Runtime.Ports": true, "Runtime.Expiry": true,
		"Runtime.PausedTTL": true, "Runtime.IdlePolicy": true, "Runtime.ModelEgress": true,
		"Runtime.Egress": true, "Runtime.InfraEgress": true,
		"Snapshot.Include": true, "Snapshot.Exclude": true, "Snapshot.Retain": true,
	}
	// derivedFields are computed at load from the fields above (json:"-").
	derivedFields = map[string]bool{
		"Runtime.Name": true, "Runtime.Pod": true, "Runtime.ServiceAccount": true, "Runtime.Workload": true,
		"Runtime.UID": true, "Runtime.GID": true, "Runtime.Hash": true, "Runtime.PortSet": true,
		"Runtime.SnapshotMount": true, "Runtime.MaxBytes": true,
		// The template as written and the set's execd: both are hashed (podHash's arguments).
		"Runtime.TemplateYAML": true, "Runtime.ExecdSpec": true,
		// The set's egress proxy: hashed in podShape.Proxy.
		"Runtime.Proxy": true,
		// infra_egress's rules: checked against NetworkPolicies, not in the pod.
		"Runtime.Infra": true,
	}
)

// TestRuntimeFieldsClassified makes a new runtime setting say whether it
// goes into the pod, and so into the pod hash.
func TestRuntimeFieldsClassified(t *testing.T) {
	seen := map[string]bool{}
	for _, typ := range []reflect.Type{reflect.TypeFor[Runtime](), reflect.TypeFor[Credential](), reflect.TypeFor[Snapshot]()} {
		for f := range typ.Fields() {
			key := typ.Name() + "." + f.Name
			seen[key] = true
			n := 0
			for _, set := range []map[string]bool{podFields, poolFields, derivedFields} {
				if set[key] {
					n++
				}
			}
			switch {
			case n == 0:
				t.Errorf("%s is not classified: add it to podShape and podFields if kube.Render uses it, else to poolFields (or derivedFields if computed)", key)
			case n > 1:
				t.Errorf("%s is classified twice", key)
			}
			if derivedFields[key] != (f.Tag.Get("json") == "-") {
				t.Errorf("%s: derived fields are exactly the json:\"-\" ones", key)
			}
		}
	}
	for _, set := range []map[string]bool{podFields, poolFields, derivedFields} {
		for key := range set {
			if !seen[key] {
				t.Errorf("%s is classified but no longer exists", key)
			}
		}
	}
	// podShape holds every top-level pod field.
	shape := map[string]bool{}
	for f := range reflect.TypeFor[podShape]().Fields() {
		shape[f.Name] = true
	}
	for key, field := range map[string]string{"Runtime.Template": "Template", "Runtime.Execd": "ExecdMode",
		"Runtime.Start": "Start", "Runtime.Container": "Container", "Runtime.Credential": "Credential",
		"Snapshot.Volume": "SnapshotVol", "Snapshot.MaxSize": "SnapshotSize", "Snapshot.Transport": "SnapshotTransport", "Runtime.NoProxy": "NoProxy"} {
		if !podFields[key] || !shape[field] {
			t.Errorf("%s should reach podShape.%s", key, field)
		}
	}
}

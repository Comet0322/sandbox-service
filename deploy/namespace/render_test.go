package namespace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/yaml"
)

// render runs render.sh with env and returns its NetworkPolicies by name.
func render(t *testing.T, env ...string) (map[string]networkingv1.NetworkPolicy, error) {
	t.Helper()
	cmd := exec.Command("sh", "render.sh", "sbx", "sandbox-system")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, &renderError{string(ee.Stderr)}
		}
		return nil, err
	}
	policies := map[string]networkingv1.NetworkPolicy{}
	for _, doc := range strings.Split(string(out), "\n---\n") {
		var kind struct{ Kind string }
		if err := yaml.Unmarshal([]byte(doc), &kind); err != nil {
			t.Fatalf("not YAML: %v\n%s", err, doc)
		}
		if kind.Kind != "NetworkPolicy" {
			continue
		}
		var p networkingv1.NetworkPolicy
		if err := yaml.UnmarshalStrict([]byte(doc), &p); err != nil {
			t.Fatalf("NetworkPolicy: %v\n%s", err, doc)
		}
		policies[p.Name] = p
	}
	return policies, nil
}

type renderError struct{ stderr string }

func (e *renderError) Error() string { return e.stderr }

// namespaces lists the namespace names a policy's egress may reach.
func namespaces(p networkingv1.NetworkPolicy) []string {
	var names []string
	for _, rule := range p.Spec.Egress {
		for _, to := range rule.To {
			if to.NamespaceSelector != nil {
				if n := to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; n != "" {
					names = append(names, n)
				}
			}
		}
	}
	return names
}

func TestRuntimeEgress(t *testing.T) {
	ex := "../examples/"
	policies, err := render(t, "OBJECT_STORE_NAMESPACE=minio",
		"RUNTIME_EGRESS=multica-clean="+ex+"egress-multica.yaml oma="+ex+"egress-oma.yaml")
	if err != nil {
		t.Fatal(err)
	}
	base, ok := policies["sandbox-service-sandboxes"]
	if !ok || len(policies) != 3 {
		t.Fatalf("policies: %v", keys(policies))
	}
	// The base policy selects every sandbox pod and reaches DNS and the
	// object store only.
	if got := base.Spec.PodSelector.MatchLabels; len(got) != 1 || got["app.kubernetes.io/managed-by"] != "sandbox-service" {
		t.Fatalf("base selector %v", got)
	}
	if got := strings.Join(namespaces(base), ","); got != "minio" {
		t.Fatalf("base egress namespaces %q", got)
	}
	for runtime, want := range map[string]string{"multica-clean": "multica,ai-gateways", "oma": "oma,git-gateway"} {
		p, ok := policies["sandbox-service-egress-"+runtime]
		if !ok {
			t.Fatalf("no policy for %s", runtime)
		}
		sel := p.Spec.PodSelector.MatchLabels
		if sel["sandbox-service/runtime"] != runtime || sel["app.kubernetes.io/managed-by"] != "sandbox-service" || len(sel) != 2 {
			t.Fatalf("%s selector %v", runtime, sel)
		}
		if len(p.Spec.PolicyTypes) != 1 || p.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress || len(p.Spec.Ingress) != 0 {
			t.Fatalf("%s: egress only, got %v", runtime, p.Spec.PolicyTypes)
		}
		if got := strings.Join(namespaces(p), ","); got != want {
			t.Fatalf("%s egress namespaces %q, want %q", runtime, got, want)
		}
	}
	// Nothing an oma pod is selected by reaches the model gateway.
	for _, name := range []string{"sandbox-service-sandboxes", "sandbox-service-egress-oma"} {
		for _, n := range namespaces(policies[name]) {
			if n == "ai-gateways" {
				t.Fatalf("%s opens the model gateway to oma pods", name)
			}
		}
	}
}

func TestRuntimeEgressRefuses(t *testing.T) {
	dir := t.TempDir()
	rules := filepath.Join(dir, "rules.yaml")
	if err := os.WriteFile(rules, []byte("- to: [{ipBlock: {cidr: 10.0.0.1/32}}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ env, want string }{
		"no file":      {"RUNTIME_EGRESS=oma", "is not runtime=file"},
		"empty file":   {"RUNTIME_EGRESS=oma=", "is not runtime=file"},
		"bad runtime":  {"RUNTIME_EGRESS=Oma=" + rules, "runtime 'Oma' is not a DNS-1123 label"},
		"missing":      {"RUNTIME_EGRESS=oma=" + filepath.Join(dir, "nope.yaml"), "cannot read"},
		"glob":         {"RUNTIME_EGRESS=*=" + rules, "is not a DNS-1123 label"},
		"twice":        {"RUNTIME_EGRESS=oma=" + rules + " oma=" + rules, "named twice"},
		"bad instance": {"INSTANCE=Prod", "instance 'Prod' is not a DNS-1123 label"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := render(t, c.env); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

// TestRuntimeEgressInstance: with INSTANCE, a runtime's policy selects only
// that deployment's pods; a rules file without a final newline still renders.
func TestRuntimeEgressInstance(t *testing.T) {
	rules := filepath.Join(t.TempDir(), "rules.yaml")
	if err := os.WriteFile(rules, []byte("- to: [{ipBlock: {cidr: 10.0.0.1/32}}]"), 0o600); err != nil {
		t.Fatal(err)
	}
	policies, err := render(t, "INSTANCE=prod", "RUNTIME_EGRESS=oma="+rules+" agent="+rules, "EXTRA_EGRESS_FILE="+rules)
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range []string{"oma", "agent"} {
		p := policies["sandbox-service-egress-"+rt]
		sel := p.Spec.PodSelector.MatchLabels
		if sel["sandbox-service/instance"] != "prod" || sel["sandbox-service/runtime"] != rt || len(sel) != 3 {
			t.Fatalf("%s selector %v", rt, sel)
		}
		if len(p.Spec.Egress) != 1 || p.Spec.Egress[0].To[0].IPBlock == nil || p.Spec.Egress[0].To[0].IPBlock.CIDR != "10.0.0.1/32" {
			t.Fatalf("%s egress %+v", rt, p.Spec.Egress)
		}
	}
	// The namespace-wide policy keeps its own selector and gets the extra rule.
	base := policies["sandbox-service-sandboxes"]
	if len(base.Spec.PodSelector.MatchLabels) != 1 || len(base.Spec.Egress) != 2 {
		t.Fatalf("base %+v", base.Spec)
	}
}

func keys(m map[string]networkingv1.NetworkPolicy) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

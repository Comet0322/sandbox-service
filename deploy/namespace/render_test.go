package namespace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"slices"

	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/netpol"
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
	// The base policy selects every sandbox pod and reaches DNS, the
	// object store and the egress proxy only.
	if got := base.Spec.PodSelector.MatchLabels; len(got) != 1 || got["app.kubernetes.io/managed-by"] != "sandbox-service" {
		t.Fatalf("base selector %v", got)
	}
	if got := strings.Join(namespaces(base), ","); got != "sandbox-system,minio" {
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
		"extra egress": {"EXTRA_EGRESS_FILE=" + rules, "EXTRA_EGRESS_FILE is gone"},
		"bad port":     {"PROXY_PORT=x", "is not a port"},
		"bad proxy":    {"EGRESS_PROXY=off", "is not on or none"},
		"port 0":       {"INGRESS_PORTS=0", "INGRESS_PORTS entry '0'"},
		"big port":     {"INGRESS_PORTS=65536", "INGRESS_PORTS entry '65536'"},
		"bad range":    {"INGRESS_PORTS=5000-4000", "INGRESS_PORTS entry '5000-4000'"},
		"named port":   {"INGRESS_PORTS=http", "INGRESS_PORTS entry 'http'"},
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
	policies, err := render(t, "INSTANCE=prod", "RUNTIME_EGRESS=oma="+rules+" agent="+rules)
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
	// The namespace-wide policy keeps its own selector: DNS and the proxy.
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

// TestRenderedPassesTheCheck: what render.sh makes is exactly what the
// service's NetworkPolicy check allows, the runtime's file being its
// infra_egress; the Role reads NetworkPolicies and writes none.
func TestRenderedPassesTheCheck(t *testing.T) {
	ex := "../examples/"
	out, err := exec.Command("sh", "-c", "OBJECT_STORE_NAMESPACE=minio PROXY_PORT=3128 RUNTIME_EGRESS=oma="+ex+"egress-oma.yaml INSTANCE=prod sh render.sh sbx sandbox-system").Output()
	if err != nil {
		t.Fatal(err)
	}
	var policies []*networkingv1.NetworkPolicy
	for _, doc := range strings.Split(string(out), "\n---\n") {
		var head struct {
			Kind  string
			Rules []rbacv1.PolicyRule
		}
		_ = yaml.Unmarshal([]byte(doc), &head)
		switch head.Kind {
		case "NetworkPolicy":
			var p networkingv1.NetworkPolicy
			if err := yaml.UnmarshalStrict([]byte(doc), &p); err != nil {
				t.Fatal(err)
			}
			policies = append(policies, &p)
		case "Role":
			if !slices.ContainsFunc(head.Rules, func(r rbacv1.PolicyRule) bool {
				return slices.Equal(r.Resources, []string{"networkpolicies"}) && slices.Equal(r.Verbs, []string{"get", "list", "watch"})
			}) {
				t.Fatalf("Role %+v: no read-only networkpolicies rule", head.Rules)
			}
		}
	}
	var infra []networkingv1.NetworkPolicyEgressRule
	raw, _ := os.ReadFile(ex + "egress-oma.yaml")
	if err := yaml.UnmarshalStrict(raw, &infra); err != nil {
		t.Fatal(err)
	}
	np := &config.NetworkPolicy{ServiceNamespace: "sandbox-system", ObjectStoreNamespace: "minio", ObjectStorePort: 9000, ProxyPort: 3128}
	pod := map[string]string{"app.kubernetes.io/managed-by": "sandbox-service", "sandbox-service/runtime": "oma", "sandbox-service/instance": "prod"}
	if v := netpol.Violation(policies, pod, append(netpol.Base(np), infra...)); v != "" {
		t.Fatalf("render.sh's own policies fail the check: %s", v)
	}
	// Without the runtime's infra, its own policy is the violation.
	if v := netpol.Violation(policies, pod, netpol.Base(np)); !strings.Contains(v, "sandbox-service-egress-oma") {
		t.Fatalf("violation %q", v)
	}
}

// TestStrictPassesTheCheck: deploy/strict's bundle (EGRESS_PROXY=none,
// INGRESS_PORTS) reaches DNS, the object store and the gateway only, takes
// traffic from the service's pods on execd's port only, and is exactly what
// the check allows without egress_proxy. The default bundle's proxy rule
// fails that check.
func TestStrictPassesTheCheck(t *testing.T) {
	gw := "RUNTIME_EGRESS=strict=../strict/egress-gateway.yaml"
	policies, err := render(t, "EGRESS_PROXY=none", "INGRESS_PORTS=44772", "OBJECT_STORE_CIDR=10.20.0.15/32", "INSTANCE=prod", gw)
	if err != nil {
		t.Fatal(err)
	}
	base := policies["sandbox-service-sandboxes"]
	if len(base.Spec.Egress) != 2 || len(namespaces(base)) != 0 { // DNS and the object store's CIDR: no proxy namespace
		t.Fatalf("strict base egress %+v", base.Spec.Egress)
	}
	if in := base.Spec.Ingress; len(in) != 1 || len(in[0].Ports) != 1 || in[0].Ports[0].Port.IntValue() != 44772 || in[0].Ports[0].EndPort != nil {
		t.Fatalf("strict ingress %+v", in)
	}
	var list []*networkingv1.NetworkPolicy
	for _, p := range policies {
		list = append(list, &p)
	}
	var infra []networkingv1.NetworkPolicyEgressRule
	raw, _ := os.ReadFile("../strict/egress-gateway.yaml")
	if err := yaml.UnmarshalStrict(raw, &infra); err != nil || len(infra) != 1 {
		t.Fatalf("egress-gateway.yaml: one rule, got %d (%v)", len(infra), err)
	}
	np := &config.NetworkPolicy{ServiceNamespace: "sandbox-system", ObjectStoreCIDR: "10.20.0.15/32", ObjectStorePort: 9000}
	pod := map[string]string{"app.kubernetes.io/managed-by": "sandbox-service", "sandbox-service/runtime": "strict", "sandbox-service/instance": "prod"}
	if v := netpol.Violation(list, pod, append(netpol.Base(np), infra...)); v != "" {
		t.Fatalf("the strict bundle fails the strict check: %s", v)
	}
	// The default bundle (with the proxy) is wider than strict allows.
	withProxy, err := render(t, "OBJECT_STORE_CIDR=10.20.0.15/32", "INSTANCE=prod", gw)
	if err != nil {
		t.Fatal(err)
	}
	b := withProxy["sandbox-service-sandboxes"]
	if v := netpol.Violation([]*networkingv1.NetworkPolicy{&b}, pod, append(netpol.Base(np), infra...)); !strings.Contains(v, "sandbox-service-sandboxes") {
		t.Fatalf("a proxy rule passes the strict check: %q", v)
	}
	// Ranges render with endPort.
	ranged, err := render(t, "INGRESS_PORTS=44772 45000-64999")
	if err != nil {
		t.Fatal(err)
	}
	if ps := ranged["sandbox-service-sandboxes"].Spec.Ingress[0].Ports; len(ps) != 2 || ps[1].EndPort == nil || *ps[1].EndPort != 64999 {
		t.Fatalf("ranged ingress %+v", ps)
	}
}

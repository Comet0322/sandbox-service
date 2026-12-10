package netpol

import (
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/yaml"

	"github.com/Comet0322/sandbox-service/internal/config"
)

var np = &config.NetworkPolicy{ServiceNamespace: "sandbox-system", ProxyPort: 3128}

// infra is a runtime's infra_egress: its control plane, and one address.
const infra = `
- to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: ctl}}, podSelector: {matchLabels: {app: manager}}}]
  ports: [{port: 8080, protocol: TCP}]
- to: [{ipBlock: {cidr: 172.18.0.0/16, except: [172.18.0.1/32]}}]
  ports: [{port: 443}]
`

var podLabels = map[string]string{"app.kubernetes.io/managed-by": "sandbox-service", "sandbox-service/runtime": "agent",
	"sandbox-service/instance": "prod", "team": "x"}

func policy(t *testing.T, spec string) *networkingv1.NetworkPolicy {
	t.Helper()
	var p networkingv1.NetworkPolicy
	if err := yaml.UnmarshalStrict([]byte("metadata: {name: p, namespace: sbx}\nspec:\n"+spec), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestViolation(t *testing.T) {
	var rules []networkingv1.NetworkPolicyEgressRule
	if err := yaml.UnmarshalStrict([]byte(infra), &rules); err != nil {
		t.Fatal(err)
	}
	allowed := append(Base(np), rules...)
	const rt = "  podSelector: {matchLabels: {sandbox-service/runtime: agent}}\n  policyTypes: [Egress]\n"
	for name, c := range map[string]struct {
		spec string
		bad  bool
	}{
		"render.sh's base policy": {`  podSelector: {matchLabels: {app.kubernetes.io/managed-by: sandbox-service}}
  policyTypes: [Ingress, Egress]
  ingress: [{from: [{podSelector: {}}]}]
  egress:
    - to: [{namespaceSelector: {}, podSelector: {matchLabels: {k8s-app: kube-dns}}}]
      ports: [{port: 53, protocol: UDP}, {port: 53, protocol: TCP}]
    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: sandbox-system}}, podSelector: {matchLabels: {app.kubernetes.io/name: egress-proxy, app.kubernetes.io/part-of: sandbox-service}}}]
      ports: [{port: 3128, protocol: TCP}]
`, false},
		"render.sh's base policy without DNS": {`  podSelector: {matchLabels: {app.kubernetes.io/managed-by: sandbox-service}}
  policyTypes: [Ingress, Egress]
  ingress: [{from: [{podSelector: {}}]}]
  egress: []
`, false},
		"the object store":                {rt + "  egress: [{to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: minio}}}], ports: [{port: 9000, protocol: TCP}]}]\n", true},
		"equal infra rule":                {rt + "  egress: [{to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: ctl}}, podSelector: {matchLabels: {app: manager}}}], ports: [{port: 8080, protocol: TCP}]}]\n", false},
		"narrower rule":                   {rt + "  egress: [{to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: ctl, tier: a}}, podSelector: {matchLabels: {app: manager, v: '2'}}}], ports: [{port: 8080}]}]\n", false},
		"narrower ipBlock":                {rt + "  egress: [{to: [{ipBlock: {cidr: 172.18.0.2/32}}], ports: [{port: 443}]}]\n", false},
		"ipBlock with the except dropped": {rt + "  egress: [{to: [{ipBlock: {cidr: 172.18.0.0/24}}], ports: [{port: 443}]}]\n", true},
		"ipBlock keeping the except":      {rt + "  egress: [{to: [{ipBlock: {cidr: 172.18.0.0/24, except: [172.18.0.0/30]}}], ports: [{port: 443}]}]\n", false},
		"another port":                    {rt + "  egress: [{to: [{ipBlock: {cidr: 172.18.0.2/32}}], ports: [{port: 22}]}]\n", true},
		"any port":                        {rt + "  egress: [{to: [{ipBlock: {cidr: 172.18.0.2/32}}]}]\n", true},
		"namespace-wide podSelector {}": {`  podSelector: {}
  policyTypes: [Egress]
  egress: [{to: [{podSelector: {}}]}]
`, true},
		"0.0.0.0/0":                          {rt + "  egress: [{to: [{ipBlock: {cidr: 0.0.0.0/0}}], ports: [{port: 443}]}]\n", true},
		"allow all":                          {"  podSelector: {}\n  policyTypes: [Egress]\n  egress: [{}]\n", true},
		"every pod of the control namespace": {rt + "  egress: [{to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: ctl}}}], ports: [{port: 8080}]}]\n", true},
		"selects other pods only":            {"  podSelector: {matchLabels: {sandbox-service/runtime: other}}\n  policyTypes: [Egress]\n  egress: [{}]\n", false},
		"other instance":                     {"  podSelector: {matchLabels: {sandbox-service/instance: dev}}\n  egress: [{}]\n", false},
		"ingress only":                       {"  podSelector: {}\n  policyTypes: [Ingress]\n  ingress: [{}]\n", false},
		"deny all egress":                    {"  podSelector: {}\n  policyTypes: [Egress]\n", false},
		"no policyTypes, egress rules":       {"  podSelector: {}\n  egress: [{}]\n", true},
		"matchExpressions selecting": {`  podSelector: {matchExpressions: [{key: sandbox-service/runtime, operator: In, values: [agent, b]}, {key: team, operator: Exists}]}
  egress: [{}]
`, true},
		"matchExpressions not selecting": {`  podSelector: {matchExpressions: [{key: sandbox-service/runtime, operator: NotIn, values: [agent]}]}
  egress: [{}]
`, false},
		"matchExpressions narrower peer": {rt + `  egress:
    - to: [{namespaceSelector: {matchExpressions: [{key: kubernetes.io/metadata.name, operator: In, values: [ctl]}]}, podSelector: {matchLabels: {app: manager}}}]
      ports: [{port: 8080}]
`, false},
		"matchExpressions wider peer": {rt + `  egress:
    - to: [{namespaceSelector: {matchExpressions: [{key: kubernetes.io/metadata.name, operator: In, values: [ctl, other]}]}, podSelector: {matchLabels: {app: manager}}}]
      ports: [{port: 8080}]
`, true},
		"same-namespace pods": {rt + "  egress: [{to: [{podSelector: {matchLabels: {app: manager}}}], ports: [{port: 8080}]}]\n", true},
		"DNS to every pod":    {rt + "  egress: [{to: [{namespaceSelector: {}}], ports: [{port: 53, protocol: UDP}]}]\n", true},
		"named port":          {rt + "  egress: [{to: [{ipBlock: {cidr: 172.18.0.2/32}}], ports: [{port: https}]}]\n", true},
		"bad selector":        {"  podSelector: {matchExpressions: [{key: a, operator: Bogus}]}\n  egress: [{to: [{ipBlock: {cidr: 172.18.0.2/32}}], ports: [{port: 443}]}]\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			got := Violation([]*networkingv1.NetworkPolicy{policy(t, c.spec)}, podLabels, allowed)
			if (got != "") != c.bad {
				t.Fatalf("violation %q, want one: %v", got, c.bad)
			}
			if c.bad && !strings.HasPrefix(got, "sbx/p:") {
				t.Fatalf("violation %q does not name the policy", got)
			}
		})
	}
}

// TestViolationAnyPolicy: policies add up, so one wider policy among
// narrow ones is the violation.
func TestViolationAnyPolicy(t *testing.T) {
	ok := policy(t, "  podSelector: {}\n  policyTypes: [Egress]\n")
	wide := policy(t, "  podSelector: {}\n  egress: [{}]\n")
	wide.Name = "z-open"
	if got := Violation([]*networkingv1.NetworkPolicy{wide, ok}, podLabels, Base(np)); !strings.HasPrefix(got, "sbx/z-open:") {
		t.Fatalf("violation %q", got)
	}
}

// TestBaseWithoutProxy: without egress_proxy (ProxyPort 0) the base is DNS
// only, so a rule to the proxy is a violation.
func TestBaseWithoutProxy(t *testing.T) {
	strict := *np
	strict.ProxyPort = 0
	if got := len(Base(&strict)); got != 1 {
		t.Fatalf("base rules %d, want DNS only", got)
	}
	toProxy := policy(t, `  podSelector: {}
  policyTypes: [Egress]
  egress:
    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: sandbox-system}}, podSelector: {matchLabels: {app.kubernetes.io/name: egress-proxy, app.kubernetes.io/part-of: sandbox-service}}}]
      ports: [{port: 3128, protocol: TCP}]
`)
	if v := Violation([]*networkingv1.NetworkPolicy{toProxy}, podLabels, Base(&strict)); v == "" {
		t.Fatal("a rule to the proxy passes without egress_proxy")
	}
	if v := Violation([]*networkingv1.NetworkPolicy{toProxy}, podLabels, Base(np)); v != "" {
		t.Fatalf("with the proxy: %s", v)
	}
}

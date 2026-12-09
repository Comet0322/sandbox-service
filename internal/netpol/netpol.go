// Package netpol checks a namespace's NetworkPolicies against the egress a
// runtime's pods may have: DNS, the object store, the egress proxy (Base)
// and the runtime's infra_egress. NetworkPolicies add up per pod, so any one
// policy that selects the pods and lets them reach more is a violation.
// What it cannot read counts as reaching more.
package netpol

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/Comet0322/sandbox-service/internal/config"
)

// ProxyLabels select the egress proxy's pods (deploy/service/egress-proxy.yaml).
var ProxyLabels = map[string]string{"app.kubernetes.io/name": "egress-proxy", "app.kubernetes.io/part-of": "sandbox-service"}

const nsLabel = "kubernetes.io/metadata.name"

// Base is the egress allowed by the namespace renderer.
func Base(np *config.NetworkPolicy, allowObjectStore bool) []networkingv1.NetworkPolicyEgressRule {
	inNS := func(ns string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{nsLabel: ns}}
	}
	base := []networkingv1.NetworkPolicyEgressRule{
		{
			To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{},
				PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}}}},
			Ports: []networkingv1.NetworkPolicyPort{port(corev1.ProtocolUDP, 53), port(corev1.ProtocolTCP, 53)},
		},
		{
			To:    []networkingv1.NetworkPolicyPeer{{NamespaceSelector: inNS(np.ServiceNamespace), PodSelector: &metav1.LabelSelector{MatchLabels: ProxyLabels}}},
			Ports: []networkingv1.NetworkPolicyPort{port(corev1.ProtocolTCP, np.ProxyPort)},
		},
	}
	if allowObjectStore {
		store := networkingv1.NetworkPolicyPeer{NamespaceSelector: inNS(np.ObjectStoreNamespace)}
		if np.ObjectStoreCIDR != "" {
			store = networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: np.ObjectStoreCIDR}}
		}
		base = append(base, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{store}, Ports: []networkingv1.NetworkPolicyPort{port(corev1.ProtocolTCP, np.ObjectStorePort)},
		})
	}
	return base
}

func port(proto corev1.Protocol, n int32) networkingv1.NetworkPolicyPort {
	p := intstr.FromInt32(n)
	return networkingv1.NetworkPolicyPort{Protocol: &proto, Port: &p}
}

// Violation names the first of policies (by name) that selects a pod with
// these labels and lets it reach more than allowed, as "namespace/name:
// why"; "" when none does.
func Violation(policies []*networkingv1.NetworkPolicy, podLabels map[string]string, allowed []networkingv1.NetworkPolicyEgressRule) string {
	sorted := slices.Clone(policies)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, p := range sorted {
		if !selects(p, podLabels) || !limitsEgress(p) {
			continue
		}
		for i, r := range p.Spec.Egress {
			if !slices.ContainsFunc(allowed, func(a networkingv1.NetworkPolicyEgressRule) bool { return ruleWithin(r, a, p.Namespace) }) {
				return fmt.Sprintf("%s/%s: egress rule %d reaches beyond the runtime egress allowlist",
					p.Namespace, p.Name, i+1)
			}
		}
	}
	return ""
}

// Isolated reports whether a policy enforces egress on a pod with these labels.
func Isolated(policies []*networkingv1.NetworkPolicy, podLabels map[string]string) bool {
	return slices.ContainsFunc(policies, func(p *networkingv1.NetworkPolicy) bool {
		return selects(p, podLabels) && limitsEgress(p)
	})
}

func selects(p *networkingv1.NetworkPolicy, podLabels map[string]string) bool {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.PodSelector)
	return err != nil || sel.Matches(labels.Set(podLabels))
}

// limitsEgress: the policy has egress rules that apply (policyTypes
// defaults to Egress when it has egress rules).
func limitsEgress(p *networkingv1.NetworkPolicy) bool {
	if len(p.Spec.PolicyTypes) == 0 {
		return len(p.Spec.Egress) > 0
	}
	return slices.Contains(p.Spec.PolicyTypes, networkingv1.PolicyTypeEgress)
}

// ruleWithin: everything r lets a pod in ns reach, a lets it reach too.
// Each of r's peers and ports must fall within one of a's.
func ruleWithin(r, a networkingv1.NetworkPolicyEgressRule, ns string) bool {
	return within(r.Ports, a.Ports, portWithin) &&
		within(r.To, a.To, func(x, y networkingv1.NetworkPolicyPeer) bool { return peerWithin(x, y, ns) })
}

// within: an empty list means all, so xs ⊆ ys when ys is empty, or when
// xs is not and each x falls within some y.
func within[T any](xs, ys []T, in func(x, y T) bool) bool {
	if len(ys) == 0 {
		return true
	}
	if len(xs) == 0 {
		return false
	}
	for _, x := range xs {
		if !slices.ContainsFunc(ys, func(y T) bool { return in(x, y) }) {
			return false
		}
	}
	return true
}

func portWithin(x, y networkingv1.NetworkPolicyPort) bool {
	if proto(x) != proto(y) {
		return false
	}
	if y.Port == nil {
		return true
	}
	if x.Port == nil {
		return false
	}
	if x.Port.Type == intstr.String || y.Port.Type == intstr.String {
		return x.Port.Type == y.Port.Type && x.Port.StrVal == y.Port.StrVal && x.EndPort == nil && y.EndPort == nil
	}
	xlo, xhi := portRange(x)
	ylo, yhi := portRange(y)
	return xlo >= ylo && xhi <= yhi
}

func proto(p networkingv1.NetworkPolicyPort) corev1.Protocol {
	if p.Protocol == nil {
		return corev1.ProtocolTCP
	}
	return *p.Protocol
}

func portRange(p networkingv1.NetworkPolicyPort) (int32, int32) {
	lo := p.Port.IntVal
	if p.EndPort != nil {
		return lo, *p.EndPort
	}
	return lo, lo
}

func peerWithin(x, y networkingv1.NetworkPolicyPeer, ns string) bool {
	if x.IPBlock != nil || y.IPBlock != nil {
		return x.IPBlock != nil && y.IPBlock != nil && blockWithin(*x.IPBlock, *y.IPBlock)
	}
	if x.NamespaceSelector == nil && x.PodSelector == nil {
		return false
	}
	xn, xp := normal(x, ns)
	yn, yp := normal(y, ns)
	return selectorWithin(xn, yn) && selectorWithin(xp, yp)
}

// normal spells a selector peer out: no namespaceSelector means the
// policy's namespace, no podSelector every pod.
func normal(p networkingv1.NetworkPolicyPeer, ns string) (*metav1.LabelSelector, *metav1.LabelSelector) {
	n, pod := p.NamespaceSelector, p.PodSelector
	if n == nil {
		n = &metav1.LabelSelector{MatchLabels: map[string]string{nsLabel: ns}}
	}
	if pod == nil {
		pod = &metav1.LabelSelector{}
	}
	return n, pod
}

type requirement struct {
	key    string
	op     metav1.LabelSelectorOperator
	values []string
}

func requirements(s *metav1.LabelSelector) []requirement {
	var out []requirement
	for k, v := range s.MatchLabels {
		out = append(out, requirement{k, metav1.LabelSelectorOpIn, []string{v}})
	}
	for _, e := range s.MatchExpressions {
		out = append(out, requirement{e.Key, e.Operator, e.Values})
	}
	return out
}

// selectorWithin: whatever x matches, y matches. Each of y's requirements
// must follow from one of x's.
func selectorWithin(x, y *metav1.LabelSelector) bool {
	xs := requirements(x)
	for _, b := range requirements(y) {
		if !slices.ContainsFunc(xs, func(a requirement) bool { return a.key == b.key && implies(a, b) }) {
			return false
		}
	}
	return true
}

func implies(a, b requirement) bool {
	subset := func(xs, ys []string) bool {
		for _, x := range xs {
			if !slices.Contains(ys, x) {
				return false
			}
		}
		return true
	}
	disjoint := func(xs, ys []string) bool {
		return !slices.ContainsFunc(xs, func(x string) bool { return slices.Contains(ys, x) })
	}
	switch b.op {
	case metav1.LabelSelectorOpIn:
		return a.op == metav1.LabelSelectorOpIn && subset(a.values, b.values)
	case metav1.LabelSelectorOpNotIn:
		return (a.op == metav1.LabelSelectorOpIn && disjoint(a.values, b.values)) ||
			(a.op == metav1.LabelSelectorOpNotIn && subset(b.values, a.values)) || a.op == metav1.LabelSelectorOpDoesNotExist
	case metav1.LabelSelectorOpExists:
		return (a.op == metav1.LabelSelectorOpIn && len(a.values) > 0) || a.op == metav1.LabelSelectorOpExists
	case metav1.LabelSelectorOpDoesNotExist:
		return a.op == metav1.LabelSelectorOpDoesNotExist
	}
	return false
}

// blockWithin: every address x allows, y allows.
func blockWithin(x, y networkingv1.IPBlock) bool {
	xc, err1 := netip.ParsePrefix(x.CIDR)
	yc, err2 := netip.ParsePrefix(y.CIDR)
	if err1 != nil || err2 != nil || !prefixWithin(xc, yc) {
		return false
	}
	for _, e := range y.Except {
		ec, err := netip.ParsePrefix(e)
		if err != nil {
			return false
		}
		if !ec.Overlaps(xc) {
			continue
		}
		// x reaches part of what y excepts, unless x excepts it as well.
		if !slices.ContainsFunc(x.Except, func(xe string) bool {
			p, err := netip.ParsePrefix(xe)
			return err == nil && prefixWithin(ec, p)
		}) {
			return false
		}
	}
	return true
}

func prefixWithin(x, y netip.Prefix) bool {
	x, y = x.Masked(), y.Masked()
	return x.Addr().Is4() == y.Addr().Is4() && y.Bits() <= x.Bits() && y.Contains(x.Addr())
}

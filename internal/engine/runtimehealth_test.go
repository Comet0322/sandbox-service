package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
)

// TestRuntimeUnhealthyFollowsPolicies: a wider egress policy in one of the
// runtime's namespaces makes it unhealthy, naming the policy; deleting it
// makes it healthy again.
func TestRuntimeUnhealthyFollowsPolicies(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := fake.NewClientset()
	kc := kube.New(cs, "t", []string{"sb"}, nil)
	kc.WatchNetworkPolicies()
	kc.Start(ctx, 5*time.Second)
	e := &Engine{cfg: &config.Config{Instance: "t", NetworkPolicy: &config.NetworkPolicy{ServiceNamespace: "svc",
		ObjectStoreNamespace: "svc", ObjectStorePort: 9000, ProxyPort: 3128}}, kc: kc}
	rt := &config.Runtime{Name: "agent", Namespaces: []string{"sb"}, Pod: &corev1.Pod{}}
	wait := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			got := e.RuntimeUnhealthy(rt)
			if (want == "" && got == "") || (want != "" && strings.Contains(got, want)) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("unhealthy %q, want %q", got, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	wait("")
	open := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "open", Namespace: "sb"},
		Spec: networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{}}}}
	if _, err := cs.NetworkingV1().NetworkPolicies("sb").Create(ctx, open, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	wait("NetworkPolicy sb/open")
	if err := cs.NetworkingV1().NetworkPolicies("sb").Delete(ctx, "open", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	wait("")
}

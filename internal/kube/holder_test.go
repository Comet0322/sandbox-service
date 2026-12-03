package kube

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

func pod(name, ip string, phase corev1.PodPhase, deleting bool) *corev1.Pod {
	pd := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Status: corev1.PodStatus{Phase: phase, PodIP: ip, PodIPs: []corev1.PodIP{{IP: ip}}}}
	if deleting {
		now := metav1.Now()
		pd.DeletionTimestamp = &now
	}
	return pd
}

func client(t *testing.T, pods ...*corev1.Pod) *Client {
	t.Helper()
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, pd := range pods {
		if err := idx.Add(pd); err != nil {
			t.Fatal(err)
		}
	}
	return &Client{listers: map[string]listerv1.PodLister{"ns": listerv1.NewPodLister(idx)}}
}

// TestOnlyHolder: an address resolves to a pod only while that pod is, in
// the watch, the one live pod with it.
func TestOnlyHolder(t *testing.T) {
	cases := map[string]struct {
		c    *Client
		want bool
	}{
		"live and alone":        {client(t, pod("a", "10.0.0.5", corev1.PodRunning, false), pod("b", "10.0.0.6", corev1.PodRunning, false)), true},
		"gone from the watch":   {client(t, pod("b", "10.0.0.6", corev1.PodRunning, false)), false},
		"being deleted":         {client(t, pod("a", "10.0.0.5", corev1.PodRunning, true)), false},
		"not running":           {client(t, pod("a", "10.0.0.5", corev1.PodPending, false)), false},
		"address moved":         {client(t, pod("a", "10.0.0.9", corev1.PodRunning, false)), false},
		"another pod has it":    {client(t, pod("a", "10.0.0.5", corev1.PodRunning, false), pod("c", "10.0.0.5", corev1.PodRunning, false)), false},
		"a dying pod still has": {client(t, pod("a", "10.0.0.5", corev1.PodRunning, false), pod("old", "10.0.0.5", corev1.PodRunning, true)), false},
	}
	for name, tc := range cases {
		if got := tc.c.OnlyHolder("ns", "a", "10.0.0.5"); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
	if (&Client{listers: map[string]listerv1.PodLister{}}).OnlyHolder("other", "a", "10.0.0.5") {
		t.Error("an unwatched namespace resolved")
	}
}

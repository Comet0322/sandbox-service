package api

import (
	"context"
	"net/http"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/kube"
	"github.com/Comet0322/sandbox-service/internal/store"
)

// PodReader gives the display endpoint only the namespace list operation.
type PodReader interface {
	ListSandboxPods(context.Context, string) ([]corev1.Pod, error)
}

type podInventory struct {
	ObservedAt string    `json:"observedAt"`
	Pods       []livePod `json:"pods"`
}

type livePod struct {
	SandboxID  string `json:"sandboxId"`
	Generation int    `json:"generation"`
	UID        string `json:"uid"`
}

func (s *Server) livePods(w http.ResponseWriter, r *http.Request, client string, cl *config.Client) {
	w.Header().Set("Cache-Control", "no-store")
	unavailable := func() {
		writeErr(w, http.StatusServiceUnavailable, "INVENTORY_UNAVAILABLE", "live pod inventory unavailable")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	set := s.rts.Current()
	if set == nil || s.rts.Behind() != "" {
		unavailable()
		return
	}
	out := podInventory{ObservedAt: ts(s.now()), Pods: []livePod{}}
	bindings, err := s.st.PodBindings(ctx, client, cl.Runtimes)
	if err != nil {
		unavailable()
		return
	}
	byNS := make(map[string]map[string]store.PodBinding)
	for _, b := range bindings {
		rt := set.Runtimes[b.Runtime]
		if rt == nil || !slices.Contains(rt.Namespaces, b.Namespace) {
			continue
		}
		if byNS[b.Namespace] == nil {
			byNS[b.Namespace] = make(map[string]store.PodBinding)
		}
		byNS[b.Namespace][b.Name] = b
	}
	for ns, names := range byNS {
		pods, err := s.kc.ListSandboxPods(ctx, ns)
		if err != nil {
			unavailable()
			return
		}
		for i := range pods {
			p := &pods[i]
			b, ok := names[p.Name]
			if !ok || p.Namespace != ns || p.Labels[kube.RuntimeLabel] != b.Runtime || p.Labels[kube.HashLabel] != b.Hash {
				continue
			}
			if p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
				continue
			}
			if p.UID == "" {
				unavailable()
				return
			}
			out.Pods = append(out.Pods, livePod{SandboxID: b.SandboxID, Generation: b.Generation, UID: string(p.UID)})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

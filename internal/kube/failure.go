package kube

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// FailureKind is what went wrong with a pod. Adapted from sandbox-manager's
// internal/sandbox/failure.go.
type FailureKind string

const (
	FailOOM             FailureKind = "oom"
	FailEvicted         FailureKind = "evicted"
	FailUnresponsive    FailureKind = "unresponsive"
	FailDeleted         FailureKind = "deleted"
	FailExited          FailureKind = "exited"
	FailStartTimeout    FailureKind = "start-timeout"
	FailUnschedulable   FailureKind = "unschedulable"
	FailImage           FailureKind = "image"
	FailRefused         FailureKind = "refused"
	FailQuota           FailureKind = "quota"
	FailInvalidTemplate FailureKind = "invalid-template"
	FailAPI             FailureKind = "api"
)

// Permanent reports whether the failure recurs on every pod of the same
// template in the same namespace until an operator acts.
func (k FailureKind) Permanent() bool {
	switch k {
	case FailImage, FailRefused, FailInvalidTemplate:
		return true
	}
	return false
}

// Failure is one pod failure in words.
type Failure struct {
	Kind FailureKind `json:"kind"`
	What string      `json:"what"`
}

func (f Failure) String() string { return f.What }

// Match the ResourceQuota admission message, not an arbitrary denial
// mentioning quota (or a missing resource request).
func quotaExceeded(message string) bool {
	_, detail, ok := strings.Cut(message, " is forbidden: exceeded quota: ")
	return ok && strings.Contains(detail, ", requested: ") && strings.Contains(detail, ", used: ") && strings.Contains(detail, ", limited: ")
}

// APIFailure classifies a failed Kubernetes API call.
func APIFailure(what string, err error) Failure {
	f := Failure{What: what + ": " + err.Error()}
	switch {
	case apierrors.IsForbidden(err) && quotaExceeded(err.Error()):
		f.Kind = FailQuota
	case apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err):
		f.Kind = FailRefused
		f.What = "Kubernetes refused the service's credentials: " + f.What
	case apierrors.IsInvalid(err) || apierrors.IsBadRequest(err):
		f.Kind = FailInvalidTemplate
		f.What = "Kubernetes rejected the pod: " + f.What
	default:
		f.Kind = FailAPI
	}
	return f
}

var (
	imageWaiting = map[string]bool{
		"ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true,
		"ErrImageNeverPull": true, "RegistryUnavailable": true,
	}
	configWaiting = map[string]bool{"CreateContainerConfigError": true, "CreateContainerError": true}
)

// StartBlocked reports why a starting pod will never start as it is.
func StartBlocked(pd *corev1.Pod) (Failure, bool) {
	statuses := append(append([]corev1.ContainerStatus{}, pd.Status.InitContainerStatuses...), pd.Status.ContainerStatuses...)
	for _, cs := range statuses {
		w := cs.State.Waiting
		if w == nil {
			continue
		}
		msg := w.Reason
		if w.Message != "" {
			msg += ": " + strings.TrimSpace(w.Message)
		}
		switch {
		case imageWaiting[w.Reason]:
			return Failure{Kind: FailImage, What: "the pod's image cannot be pulled: " + msg}, true
		case configWaiting[w.Reason]:
			return Failure{Kind: FailInvalidTemplate, What: "the pod's container cannot be created: " + msg}, true
		}
	}
	for _, cs := range pd.Status.InitContainerStatuses {
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return Failure{Kind: FailExited, What: fmt.Sprintf("the pod's %s init container exited with code %d%s", cs.Name, t.ExitCode, tail(t.Message))}, true
		}
	}
	return Failure{}, false
}

func tail(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return ""
	}
	if len(msg) > 300 {
		msg = msg[len(msg)-300:]
	}
	return ": " + msg
}

// StartTimedOut is the failure of a pod that was not ready in time.
func StartTimedOut(pd *corev1.Pod, timeout string) Failure {
	f := Failure{Kind: FailStartTimeout, What: "the pod did not get ready within " + timeout}
	if pd == nil {
		return f
	}
	w := Waiting(pd)
	if strings.HasPrefix(w, notScheduled) {
		f.Kind = FailUnschedulable
	}
	if w != "" {
		f.What += ": " + w
	}
	return f
}

// Gone reports whether the pod can no longer run anything, and why.
func Gone(pd *corev1.Pod, deleted bool) (Failure, bool) {
	for _, cs := range pd.Status.ContainerStatuses {
		t := cs.State.Terminated
		if t == nil {
			continue
		}
		if t.Reason == "OOMKilled" {
			return Failure{Kind: FailOOM, What: "the pod ran out of memory" + memoryLimit(pd, cs.Name)}, true
		}
		if t.ExitCode == 137 && pd.DeletionTimestamp == nil && hasLiveness(pd, cs.Name) {
			return Failure{Kind: FailUnresponsive, What: "the pod's " + cs.Name + " container stopped answering (its liveness probe failed)"}, true
		}
		what := fmt.Sprintf("the pod's %s container exited with code %d", cs.Name, t.ExitCode)
		if t.Reason != "" {
			what += " (" + t.Reason + ")"
		}
		return Failure{Kind: FailExited, What: what}, true
	}
	switch {
	case pd.Status.Phase == corev1.PodFailed || pd.Status.Phase == corev1.PodSucceeded:
		what := "the pod stopped"
		if pd.Status.Reason == "Evicted" {
			what = "the node evicted the pod"
		}
		if pd.Status.Message != "" {
			what += ": " + pd.Status.Message
		}
		return Failure{Kind: FailEvicted, What: what}, true
	case deleted || pd.DeletionTimestamp != nil:
		return Failure{Kind: FailDeleted, What: "the pod was deleted"}, true
	}
	return Failure{}, false
}

const notScheduled = "not scheduled: "

// Waiting says why a pod is not running yet.
func Waiting(pd *corev1.Pod) string {
	for _, c := range pd.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return notScheduled + strings.TrimSpace(c.Reason+" "+c.Message)
		}
	}
	statuses := append(append([]corev1.ContainerStatus{}, pd.Status.InitContainerStatuses...), pd.Status.ContainerStatuses...)
	for _, cs := range statuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "PodInitializing" {
			return cs.Name + ": " + strings.TrimSpace(w.Reason+" "+w.Message)
		}
	}
	return ""
}

func hasLiveness(pd *corev1.Pod, container string) bool {
	for _, c := range pd.Spec.Containers {
		if c.Name == container {
			return c.LivenessProbe != nil
		}
	}
	return false
}

func memoryLimit(pd *corev1.Pod, container string) string {
	for _, c := range pd.Spec.Containers {
		if c.Name == container {
			if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
				return " (limit " + q.String() + ")"
			}
		}
	}
	return ""
}

// Ready reports whether every container of the pod is ready.
func Ready(pd *corev1.Pod) bool {
	if pd.Status.Phase != corev1.PodRunning || pd.Status.PodIP == "" {
		return false
	}
	for _, c := range pd.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

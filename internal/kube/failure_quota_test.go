package kube

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func TestQuotaAdmissionOnly(t *testing.T) {
	const detail = "exceeded quota: cap, requested: pods=1, used: pods=5, limited: pods=5"
	forbidden := func(s string) error { return apierrors.NewForbidden(corev1.Resource("pods"), "p", errors.New(s)) }
	for _, tc := range []struct {
		err  error
		want FailureKind
	}{
		{forbidden(detail), FailQuota},
		{forbidden("cannot create pods"), FailRefused},
		{forbidden("policy denied: " + detail), FailRefused},
		{forbidden("failed quota: cap: must specify requests.cpu"), FailRefused},
		{apierrors.NewUnauthorized(detail), FailRefused},
		{apierrors.NewTooManyRequests(detail, 1), FailAPI},
		{apierrors.NewInternalError(forbidden(detail)), FailAPI},
		{errors.New(detail), FailAPI},
	} {
		if got := APIFailure("create", tc.err).Kind; got != tc.want {
			t.Errorf("%v classified as %s, want %s", tc.err, got, tc.want)
		}
	}
}

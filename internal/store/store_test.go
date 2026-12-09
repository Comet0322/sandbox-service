package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/store/storetest"
)

func TestEgressDomainsRoundTrip(t *testing.T) {
	url := storetest.DB(t, "store")
	ctx := context.Background()
	st, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	for name, domains := range map[string][]string{"some": {"a.com", "*.b.org"}, "none": nil} {
		sb := &Sandbox{ID: "sbxtest" + name + now.Format("150405.000000"), Client: "c", Runtime: "r", State: Pending,
			Metadata: map[string]string{}, EgressDomains: domains, CreatedAt: now, TransitionAt: now, LastActivityAt: now}
		if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetSandbox(ctx, sb.ID, "c")
		if err != nil {
			t.Fatal(err)
		}
		if got.EgressDomains == nil || !slices.Equal(got.EgressDomains, domains) {
			t.Errorf("%s: got %#v, want %#v", name, got.EgressDomains, domains)
		}
	}
}

func TestImageRoundTrip(t *testing.T) {
	url := storetest.DB(t, "store")
	ctx := context.Background()
	st, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	for name, img := range map[string]*WorkloadImage{
		"override":        {URI: "python:3.12-alpine", Entrypoint: []string{"python", "-m", "http.server"}},
		"entrypoint only": {Entrypoint: []string{"sleep", "9"}},
		"runtime's":       nil,
	} {
		sb := &Sandbox{ID: "sbximg" + now.Format("150405.000000") + name, Client: "c", Runtime: "r", State: Pending,
			Metadata: map[string]string{}, Image: img, CreatedAt: now, TransitionAt: now, LastActivityAt: now}
		if _, err := st.InsertSandbox(ctx, sb, ""); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetSandbox(ctx, sb.ID, "c")
		if err != nil {
			t.Fatal(err)
		}
		if (got.Image == nil) != (img == nil) || img != nil && (got.Image.URI != img.URI || !slices.Equal(got.Image.Entrypoint, img.Entrypoint)) {
			t.Errorf("%s: got %#v, want %#v", name, got.Image, img)
		}
	}
}

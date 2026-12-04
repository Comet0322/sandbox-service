package engine

import (
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/config"
	"github.com/Comet0322/sandbox-service/internal/store"
)

func TestPlanWarm(t *testing.T) {
	now := time.Now()
	warm := func(n int) *int { return &n }
	rt := &config.Runtime{Name: "r", Hash: "new", Warm: warm(4), Max: 6}
	pod := func(hash, phase, sandbox string, age time.Duration) *store.Pod {
		return &store.Pod{Runtime: "r", Hash: hash, Phase: phase, SandboxID: sandbox, CreatedAt: now.Add(-age)}
	}
	cases := []struct {
		name            string
		pods            []*store.Pod
		replace, create int
	}{
		{"empty pool fills", nil, 0, 4},
		{"full pool rests", []*store.Pod{pod("new", "ready", "", 0), pod("new", "ready", "", 0), pod("new", "ready", "", 0), pod("new", "ready", "", 0)}, 0, 0},
		{"one stale replaced at a time (25% of 4)", []*store.Pod{pod("old", "ready", "", 3), pod("old", "ready", "", 2), pod("old", "ready", "", 1), pod("old", "ready", "", 0)}, 1, 2},
		{"a deleting pod uses the budget and holds its place",
			[]*store.Pod{pod("old", "deleting", "", 3), pod("old", "ready", "", 2), pod("old", "ready", "", 1), pod("old", "ready", "", 0), pod("new", "ready", "", 0)}, 0, 1},
		{"a starting fresh pod uses the budget",
			[]*store.Pod{pod("new", "starting", "", 0), pod("old", "ready", "", 1), pod("old", "ready", "", 0)}, 0, 3},
		{"bound pods count against max", []*store.Pod{pod("new", "bound", "s1", 0), pod("new", "bound", "s2", 0), pod("new", "bound", "s3", 0),
			pod("new", "bound", "s4", 0), pod("new", "bound", "s5", 0)}, 0, 1},
		{"deleting pods count against max", []*store.Pod{pod("new", "deleting", "", 0), pod("new", "deleting", "", 0), pod("new", "deleting", "", 0),
			pod("new", "deleting", "", 0), pod("new", "deleting", "", 0), pod("new", "deleting", "", 0)}, 0, 0},
		{"too old is stale", []*store.Pod{pod("new", "ready", "", 25 * time.Hour), pod("new", "ready", "", 0), pod("new", "ready", "", 0), pod("new", "ready", "", 0)}, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := planWarm(rt, tc.pods, now)
			if len(p.replace) != tc.replace || p.create != tc.create {
				t.Fatalf("replace %d create %d, want %d and %d", len(p.replace), p.create, tc.replace, tc.create)
			}
		})
	}
	// The oldest stale pod goes first.
	p := planWarm(rt, []*store.Pod{pod("old", "ready", "", time.Minute), pod("old", "ready", "", time.Hour)}, now)
	if len(p.replace) != 1 || now.Sub(p.replace[0].CreatedAt) != time.Hour {
		t.Fatalf("replaced %+v", p.replace)
	}
}

func TestMaxUnavailableCount(t *testing.T) {
	n := func(v int) *int { return &v }
	for _, tc := range []struct {
		warm int
		mu   *config.IntOrPercent
		want int
	}{
		{4, nil, 1}, {8, nil, 2}, {9, nil, 3}, {0, nil, 1}, {10, &config.IntOrPercent{N: 3}, 3},
		{10, &config.IntOrPercent{N: 0}, 1}, {10, &config.IntOrPercent{N: 50, Percent: true}, 5},
	} {
		rt := &config.Runtime{Warm: n(tc.warm), MaxUnavailable: tc.mu}
		if got := rt.MaxUnavailableCount(); got != tc.want {
			t.Errorf("warm %d, %+v: %d, want %d", tc.warm, tc.mu, got, tc.want)
		}
	}
}

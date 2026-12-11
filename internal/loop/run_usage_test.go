package loop

import (
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// Each box of a run carries the run's usage over the stages that finished before it, for coop
// status: none before the first stage, then totals that keep growing, with a cost only once a
// provider reported one.
func TestRunBoxCarriesTheRunsUsageSoFar(t *testing.T) {
	c := New(&config.Config{}, runtime.Runtime{Name: "true"}, "test", Host{})
	var seen []*forkspace.RunUsage
	c.boxRun = func(s box.RunSpec) (int, error) {
		seen = append(seen, s.ActivityUsage)
		return 0, nil
	}
	cost := 0.25
	_, _ = c.runBox(box.RunSpec{})
	c.addUsage(&iterResult{InTok: 100, OutTok: 10}) // a provider that reports no cost
	_, _ = c.runBox(box.RunSpec{})
	c.addUsage(&iterResult{InTok: 50, OutTok: 5, CostUSD: cost, ReportedCostUSD: &cost})
	c.addUsage(nil) // a stage with no result event counts nothing
	_, _ = c.runBox(box.RunSpec{})

	if seen[0] != nil {
		t.Errorf("the first box shows usage %+v before any stage finished", seen[0])
	}
	if u := seen[1]; u == nil || u.TokensIn != 100 || u.TokensOut != 10 || u.ReportedCostUSD != nil {
		t.Errorf("after one stage = %+v", u)
	}
	if u := seen[2]; u == nil || u.TokensIn != 150 || u.TokensOut != 15 || u.ReportedCostUSD == nil || *u.ReportedCostUSD != 0.25 {
		t.Errorf("after two stages = %+v", u)
	}
	c.addUsage(&iterResult{InTok: 1, CostUSD: cost, ReportedCostUSD: &cost})
	if *seen[2].ReportedCostUSD != 0.25 {
		t.Error("a box's usage changed after it started")
	}
}

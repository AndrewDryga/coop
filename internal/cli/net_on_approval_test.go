package cli

import (
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
)

// A request that only adds to the approval is reported as pending with its own headline and
// runs_on_approval set, so a view can say runs go on; any other pending request keeps the headline
// that says they wait.
func TestNetPendingSaysWhenRunsUseTheLastApproval(t *testing.T) {
	approval := &networkstate.Approval{Posture: egress.Filtered}
	for name, tc := range map[string]struct {
		additive bool
		headline string
	}{
		"an addition": {true, netOnApprovalHeadline},
		"a change":    {false, netPendingHeadline},
	} {
		access := box.NetworkAccess{Mode: egress.Filtered, Approval: approval,
			Pending: &networkstate.PendingApproval{Reason: "the network rules changed since your last approval", Additive: tc.additive}}
		doc := netAccessDocument("/repo", access, nil, nil)
		if doc.Pending == nil || doc.Pending.RunsOnApproval != tc.additive || doc.Pending.Headline != tc.headline || doc.Pending.Remedy != netPendingReview {
			t.Errorf("%s: pending = %+v; want runs_on_approval %v under %q", name, doc.Pending, tc.additive, tc.headline)
		}
	}
}

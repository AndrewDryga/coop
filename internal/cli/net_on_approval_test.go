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

// While runs use the last approval, a check answers from it: an approved host is allowed, and a
// host only the waiting rule allows is blocked with the reason, not with a draft of a rule the
// file already has.
func TestNetCheckNamesARuleThatWaitsForApproval(t *testing.T) {
	rule := func(domain string) egress.Rule {
		return egress.Rule{To: egress.Destination{Domain: domain}, Protocol: "tls", Ports: []int{443}}
	}
	access := box.NetworkAccess{Mode: egress.Filtered,
		Approval: &networkstate.Approval{Posture: egress.Filtered, Envelope: []egress.Rule{rule("a.example.com")}},
		Add:      []egress.Rule{rule("b.example.com")},
		Pending:  &networkstate.PendingApproval{Reason: "the network rules changed since your last approval", Additive: true}}
	if got := netCurrentCheck(access, "a.example.com", 443, nil); !got.Allowed {
		t.Errorf("an approved host = %+v; want allowed", got)
	}
	got := netCurrentCheck(access, "b.example.com", 443, nil)
	if got.Allowed || got.Verdict != "b.example.com:443 is blocked — the rule that allows it is not approved yet." || got.Cause != netPendingReview || got.Rule.Protocol != "" {
		t.Errorf("a host the waiting rule allows = %+v", got)
	}
	if got := netCurrentCheck(access, "c.example.com", 443, nil); got.Allowed || got.Rule.To.Domain != "c.example.com" {
		t.Errorf("a host no rule allows = %+v; want blocked with a draft rule", got)
	}
}

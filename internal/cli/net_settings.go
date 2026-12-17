package cli

import (
	"context"
	"os"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

type networkSettingsJSON struct {
	scaffold.NetworkSettings
	ApprovalDigest string `json:"approval_digest,omitempty"`
}

// Editing a request is separate from approving it. In particular, never
// answer a new approval (which may also include secrets, SSH or MCP) here.
func (a *app) cmdNetSettings(args []string) (int, error) {
	var mode egress.Mode
	var services bool
	var digest string
	switch {
	case len(args) == 4 && args[0] == "--apply" && validApproveDigest(args[1]):
		digest, args = args[1], args[2:]
	case (len(args) == 1 || len(args) == 3) && args[0] == "--json":
		args = args[1:]
	default:
		return 2, &ui.UsageError{
			Headline: "Invalid arguments for coop net settings",
			Rows: [][2]string{
				{"Usage:", "coop net settings --json [<mode> <on|off>]"},
				{ui.Continuation, "coop net settings --apply <digest> <mode> <on|off>"},
			},
		}
	}
	if len(args) > 0 {
		m, err := egress.ParseWord(args[0])
		if err != nil {
			return 2, err
		}
		if args[1] != "on" && args[1] != "off" {
			return 2, &ui.UsageError{
				Headline: "Invalid project services setting for coop net settings",
				Cause:    "Choose on or off for project services.",
			}
		}
		mode, services = m, args[1] == "on"
	}
	repo, err := netApprovalProject(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	inherited := func() (egress.Mode, error) {
		access, err := box.ProjectNetworkAccess(context.Background(), a.cfg, repo)
		return access.RequestedMode, err
	}
	plan, err := scaffold.ProjectNetworkSettings(repo, inherited, mode, services, digest)
	if err != nil {
		return 1, err
	}
	doc := networkSettingsJSON{NetworkSettings: plan}
	if plan.Proposed != nil && plan.Mode != plan.FromMode {
		doc.ApprovalDigest = a.modeApprovalDigest(repo, plan, mode)
	}
	return 0, netWriteJSON(os.Stdout, doc)
}

// Only offer a combined button if the settings preview shows everything
// a yes would do. An unavailable or wider review still permits a file edit.
func (a *app) modeApprovalDigest(repo string, plan scaffold.NetworkSettings, mode egress.Mode) string {
	if len(plan.Proposed.Box.SSH) != 0 || len(plan.Proposed.Box.Secrets) != 0 {
		return ""
	}
	review, err := box.PreviewProjectNetworkEdit(a.cfg, repo, plan.Proposed)
	if err != nil || review.Unchanged() {
		return ""
	}
	deps, err := a.reviewProjectDependencies(context.Background(), repo)
	if err != nil || deps.usesErr != nil {
		return ""
	}
	doc := approveReviewDocument(review, nil, deps)
	if doc.NeedsTerminal != "" || len(doc.SSHNotApproved) != 0 {
		return ""
	}
	if old := doc.Approved; old != nil {
		if old.Mode.Word() != plan.FromMode || len(old.Secrets) != 0 || len(old.SSH) != 0 {
			return ""
		}
		shown, err := egress.NormalizeRules(plan.Removed)
		if _, hidden := box.NetworkRuleDiff(old.Rules, shown); err != nil || len(hidden) != 0 {
			return ""
		}
	}
	// Compare to a mode-only approval using the same digest as approve --yes.
	// This excludes service grants, dependencies, MCP and any other decisions.
	onlyMode := approveReviewJSON{Project: doc.Project, Approved: doc.Approved,
		Approve: &approveAccessJSON{Mode: mode, Rules: []egress.Rule{}}}
	if doc.Digest != approveReviewDigest(onlyMode) {
		return ""
	}
	return doc.Digest
}

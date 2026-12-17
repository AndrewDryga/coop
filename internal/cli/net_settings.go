package cli

import (
	"context"
	"os"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

type networkSettingsJSON struct {
	scaffold.NetworkSettings
	Project        string `json:"project,omitempty"`
	ApprovalDigest string `json:"approval_digest,omitempty"`
}

// Editing a request is separate from approving it. In particular, never
// answer a new approval (which may also include secrets, SSH or MCP) here.
func (a *app) cmdNetSettings(args []string) (int, error) {
	invalid := func(cause string) error {
		return &ui.UsageError{
			Headline: "Invalid network settings",
			Cause:    cause,
			Rows:     [][2]string{{"Help:", "coop help net settings"}},
		}
	}
	var mode egress.Mode
	var services bool
	var digest string
	var rule *egress.Rule
	switch {
	case (len(args) == 4 || len(args) == 5) && args[0] == "--apply" && validApproveDigest(args[1]):
		digest, args = args[1], args[2:]
	case (len(args) == 1 || len(args) == 3 || len(args) == 4) && args[0] == "--json":
		args = args[1:]
	default:
		return 2, invalid("Preview the change with --json or save it with --apply <digest>.")
	}
	if len(args) == 3 {
		// Only the exact host entry printed by net blocked. A service,
		// wildcard, SSH host or a second entry needs its own review.
		rules, err := egress.DecodeRules([]byte("egress_rules:\n" + args[2]))
		if args[0] != "--add-rule" || err != nil || len(rules) != 1 || rules[0].To.Domain == "" ||
			rules[0].To.Domain != args[1] || strings.Contains(args[1], "*") || rules[0].Protocol != "tls" ||
			len(rules[0].Ports) != 1 || netRuleYAML(rules[0]) != args[2] {
			return 2, invalid("Use the single-port TLS rule for this host from coop net blocked.")
		}
		rule = &rules[0]
	} else if len(args) > 0 {
		m, err := egress.ParseWord(args[0])
		if err != nil {
			return 2, err
		}
		if args[1] != "on" && args[1] != "off" {
			return 2, invalid("Choose on or off for project services.")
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
	save := digest
	if rule != nil {
		// Validate the proposed port against services and serve ports before
		// both preview and save. The write rechecks the exact file digest.
		save = ""
	}
	plan, err := scaffold.ProjectNetworkSettings(repo, inherited, mode, services, save, rule)
	if err != nil {
		return 1, err
	}
	if rule != nil && plan.Proposed != nil {
		if _, err := box.PreviewProjectNetworkEdit(a.cfg, repo, plan.Proposed); err != nil {
			return 1, err
		}
	}
	if rule != nil && digest != "" {
		plan, err = scaffold.ProjectNetworkSettings(repo, inherited, mode, services, digest, rule)
		if err != nil {
			return 1, err
		}
	}
	doc := networkSettingsJSON{NetworkSettings: plan}
	if rule != nil {
		doc.Project = repo
	}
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

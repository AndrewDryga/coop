package cli

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

type networkSettingsJSON struct {
	scaffold.NetworkSettings
	Project        string       `json:"project,omitempty"`
	ApprovalDigest string       `json:"approval_digest,omitempty"`
	Added          *egress.Rule `json:"added,omitempty"` // the rule --add-rule writes, as the file gets it
}

const netAddRuleShape = "Use the single-port rule for this host from coop net blocked: TLS for a name, TCP for an address or project service."

// netAddRule is the one rule --add-rule takes for host, or the cause it is refused: the exact
// single-port entry coop net blocked prints, as one canonical list item, so a hidden field, a second
// entry or a second port cannot ride along. A name is TLS only, because the filter ties a name to a
// connection only by its TLS server name. Raw TCP goes to what the filter enforces without a name:
// one public IPv4 address or one project service. Every other rule is a hand edit of the project
// file. The preview still runs the checks coop approve runs on the edited file.
func netAddRule(host, text string) (egress.Rule, string) {
	rules, err := egress.DecodeRules([]byte("egress_rules:\n" + text))
	if err != nil || len(rules) != 1 || len(rules[0].Ports) != 1 || netRuleYAML(rules[0]) != text {
		return egress.Rule{}, netAddRuleShape
	}
	rule := rules[0]
	switch {
	case rule.Protocol == "tls" && rule.To.Domain == host && !strings.Contains(host, "*"):
	case rule.Protocol == "tcp" && rule.To.Service != "" && rule.To.Service == host:
	case rule.Protocol == "tcp" && rule.To.CIDR != "" && rule.To.CIDR == host+"/32":
		address, err := netip.ParseAddr(host)
		if err != nil || !address.Is4() || address.String() != host {
			return egress.Rule{}, netAddRuleShape
		}
		// A private or shared address is a machine near this computer, such as a router or a NAS.
		// The project file can still name one; this command does not.
		if !egress.PublicAnswer(address, nil) {
			return egress.Rule{}, "This command adds rules for public addresses only."
		}
	default:
		return egress.Rule{}, netAddRuleShape
	}
	return rule, ""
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
	var rule, unrule *egress.Rule
	switch {
	case (len(args) == 4 || len(args) == 5) && args[0] == "--apply" && validApproveDigest(args[1]):
		digest, args = args[1], args[2:]
	case (len(args) == 1 || len(args) == 3 || len(args) == 4) && args[0] == "--json":
		args = args[1:]
	default:
		return 2, invalid("Preview the change with --json or save it with --apply <digest>.")
	}
	if len(args) == 3 {
		if args[0] != "--add-rule" && args[0] != "--remove-rule" {
			return 2, invalid(netAddRuleShape)
		}
		// --remove-rule takes the same one rule --add-rule takes, so it can take back only what
		// this command could have added.
		one, cause := netAddRule(args[1], args[2])
		if cause != "" {
			return 2, invalid(cause)
		}
		if args[0] == "--add-rule" {
			rule = &one
		} else {
			unrule = &one
		}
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
	plan, err := scaffold.ProjectNetworkSettings(repo, inherited, mode, services, save, rule, unrule)
	if err != nil {
		return 1, netSettingsRefusal(err)
	}
	if rule != nil && plan.Proposed != nil {
		if _, err := box.PreviewProjectNetworkEdit(a.cfg, repo, plan.Proposed); err != nil {
			return 1, err
		}
	}
	if rule != nil && digest != "" {
		plan, err = scaffold.ProjectNetworkSettings(repo, inherited, mode, services, digest, rule, nil)
		if err != nil {
			return 1, netSettingsRefusal(err)
		}
	}
	doc := networkSettingsJSON{NetworkSettings: plan}
	if unrule != nil {
		doc.Project = repo
	}
	if rule != nil {
		doc.Project = repo
		if plan.Digest != "" { // an existing rule that covers it leaves the file as it is
			doc.Added = rule
		}
	}
	if plan.Proposed != nil && plan.Mode != plan.FromMode {
		doc.ApprovalDigest = a.modeApprovalDigest(repo, plan, mode)
	}
	return 0, netWriteJSON(os.Stdout, doc)
}

// netSettingsRefusal gives the edit's own refusals a headline and a next step. The desktop app
// shows the same headline and cause, so the next step names no command.
func netSettingsRefusal(err error) error {
	for _, r := range []struct {
		err      error
		headline string
		cause    string
	}{
		{scaffold.ErrSettingsChanged, "Project settings changed since the preview", "Review the project again."},
		{scaffold.ErrServicesOff, "Project services are off", "Turn them on before adding a rule for a service."},
		{scaffold.ErrRulesNeedFiltered, "Only filtered access uses host rules", "Choose filtered access before adding a rule."},
		{scaffold.ErrNetworkLayout, "Could not safely edit the network settings in .agent/project.yaml", "Review the file in your editor."},
	} {
		if errors.Is(err, r.err) {
			return ui.CommandFailed(r.headline, r.cause)
		}
	}
	return err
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

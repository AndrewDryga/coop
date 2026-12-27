package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	useAccountsFlag     = "--use-accounts"
	useAccountsPrompt   = "Allow these project settings to select the listed accounts?"
	useAccountsApproved = "Project accounts approved"
)

func checkPresetAccounts(cfg *config.Config, repo string, p *preset.Preset) error {
	if len(box.PresetAccounts(cfg, repo, p)) == 0 {
		return nil
	}
	if err := box.CheckHelperAccount(cfg, repo, "preset "+p.Name, p); err != nil {
		return err
	}
	targets, err := box.ApprovedProjectLadder(cfg, repo, "preset "+p.Name, p.LeadTargets)
	if err == nil {
		p.LeadTargets = targets
	}
	return err
}

// A project cannot fix an unavailable account by approving its use.
// Consult the ordinary rotation diagnostics on a refused ladder only.
// Its expansion is never returned or used to select an account.
func projectLadderRefusal(cfg *config.Config, targets []agents.Target, refusal error) error {
	var pending *box.ProjectAccountRequired
	var missing *agents.SignInError
	if len(targets) == 0 || !(errors.As(refusal, &pending) || errors.As(refusal, &missing)) {
		return refusal
	}
	if _, err := expandLadder(cfg, targets[0].Provider, targets); err != nil {
		if asUsage(err) != nil {
			return err
		}
		return ui.CommandFailed(err.Error(), "")
	}
	return refusal
}

// A broken preset or loop cannot launch. Leave its error to that command so it
// doesn't prevent the person from reviewing an unrelated request.
func reviewAccountRequests(cfg *config.Config, repo string) (*box.ProjectAccountReview, error) {
	var pins []box.ProjectAccount
	for _, name := range preset.List(repo, "") {
		if p, err := preset.Load(repo, "", name); err == nil {
			pins = append(pins, box.PresetAccounts(cfg, repo, p)...)
		}
	}
	if lc, err := loopcfg.Load(repo); err == nil {
		for _, stage := range []struct {
			name  string
			rungs []string
		}{
			{"work", lc.Work.Agent}, {"between", lc.Between.Agent}, {"signoff", lc.Signoff.Agent}, {"verify", lc.Verify.Agent},
		} {
			rungs, err := loopcfg.Rungs(stage.rungs)
			if err != nil {
				continue
			}
			source := "loop " + stage.name
			withHelpers := stage.name == "work"
			for _, r := range rungs {
				if r.Target != nil {
					pins = append(pins, box.ProjectAccounts(cfg, source, []agents.Target{*r.Target})...)
				} else if p, err := preset.Load(repo, cfg.GlobalPresetsDir(), r.Preset); err == nil {
					if withHelpers {
						withHelpers = false
						pins = append(pins, box.SelectedPresetAccounts(cfg, source, p)...)
					} else {
						pins = append(pins, box.ProjectAccounts(cfg, source, p.LeadTargets)...)
					}
				}
			}
		}
	}
	pins = slices.DeleteFunc(pins, func(pin box.ProjectAccount) bool { return pin.MissingOn(cfg) })
	review, err := box.ReviewProjectAccounts(cfg, repo, pins)
	if err != nil || len(review.Pending) == 0 {
		return nil, err
	}
	return &review, nil
}

func approveAccountRequests(ctx context.Context, w io.Writer, cfg *config.Config, repo string, confirm func(string) bool) (int, error) {
	review, err := reviewAccountRequests(cfg, repo)
	if err != nil {
		return 1, err
	}
	if review == nil {
		return 0, nil
	}
	fmt.Fprintln(w, "Accounts selected by project settings")
	for _, pin := range review.Pending {
		fmt.Fprintf(w, "  %s  %s@%s\n", ui.SafeInline(pin.Source), ui.SafeInline(pin.Provider), ui.SafeInline(pin.Account))
	}
	if !confirm(useAccountsPrompt) {
		ui.Note("Account access unchanged.")
		return 1, nil
	}
	current, err := reviewAccountRequests(cfg, repo)
	if err != nil {
		return 1, err
	}
	if current == nil || current.Scope != review.Scope {
		return 1, errors.New("the account request changed, run coop approve again")
	}
	if err := review.Approve(ctx); err != nil {
		return 1, err
	}
	ui.OK("%s", useAccountsApproved)
	return 0, nil
}

package cli

import (
	"strconv"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

func setupHooks(repo string, changes []initChangeJSON) (scaffold.HookActivation, []string, error) {
	planned := make([]scaffold.HookChange, 0, len(changes))
	for _, c := range changes {
		planned = append(planned, scaffold.HookChange{Path: c.Path, Action: c.Action, Kind: c.Kind, Mode: c.Mode, AfterSum: c.AfterSum})
	}
	return scaffold.PreviewHooks(repo, planned)
}

func (p *initPlanJSON) reviewHooks(repo string) {
	review, kept, err := setupHooks(repo, p.Changes)
	if err != nil {
		p.heldHooks = &initNoticeJSON{Headline: "Git’s hook path stays unchanged", Reason: "co:op could not verify all the files and links in .githooks.", Action: "Check the hook folders before enabling them."}
		p.Notices = append(p.Notices, *p.heldHooks)
		return
	}
	for _, name := range kept {
		p.Effects = append(p.Effects, initEffectJSON{Kind: "git_hook", Detail: "Git can run the existing hook " + ui.SafeInline(strconv.Quote(name)) + "."})
	}
	p.Effects = append(p.Effects, initEffectJSON{Kind: "git_config", Detail: "Set this repository's core.hooksPath to .githooks, so Git runs the checks in .githooks before each commit", Hooks: &review})
}

func (p *initPlanJSON) activateHooks(repo string) error {
	for _, effect := range p.Effects {
		if effect.Hooks == nil {
			continue
		}
		return box.EnableSetupHooks(repo, *effect.Hooks)
	}
	return nil
}

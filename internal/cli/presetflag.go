package cli

// A preset is named in the WHO-RUNS positional slot (coop <preset>, loop <preset>,
// acp <preset>, fork <name> <preset>) or a loop.yaml agent: rung — any
// bare word there that isn't a target (see isTargetHead) is a preset name. loadRunPreset
// resolves .agent/presets/<name>/preset.yaml and applies it: the preset's lead agent is the
// run's agent, its lead/role models and credentials seed the run's selections (an explicit
// target still wins), and box.Run mounts the generated role contracts + wrappers from the
// RunSpec's Preset.

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/ui"
)

// loadRunPreset resolves the repo and loads the preset named in command's who-runs slot ("" loads
// nothing). Pure local reads — validation fails loud here, before any box or detached worker starts.
// A preset that will not load is drawn as presetLoadErr draws it; a name nothing defines is
// unknownWhoErr. Either way refusalExit gives the exit code.
func (a *app) loadRunPreset(command, name string) (*preset.Preset, error) {
	if name == "" {
		return nil, nil
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return nil, ui.CommandFailed("Could not find the project", err.Error()) // a run that cannot start: exit 1
	}
	p, err := a.readRunPreset(repo, command, name)
	if err != nil {
		return nil, err
	}
	if err := checkPresetAccounts(a.cfg, repo, p); err != nil {
		if command == loopCommand || command == "coop acp" {
			err = projectLadderRefusal(a.cfg, p.LeadTargets, err)
		}
		return nil, err
	}
	return p, nil
}

// A loop's work ladder may span multiple presets. Apply its account checks
// once the complete ladder is available, just as for review stages.
func (a *app) readRunPreset(repo, command, name string) (*preset.Preset, error) {
	p, err := preset.Load(repo, a.cfg.GlobalPresetsDir(), name)
	if errors.Is(err, preset.ErrNotFound) {
		return nil, unknownWhoErr(command, name)
	}
	if err != nil {
		return nil, presetLoadErr(repo, name, err)
	}
	return p, nil
}

// unknownWhoErr refuses a who-runs word that is neither an agent nor a preset. The slot takes
// either (a word that is not a target is read as a preset name), so the refusal offers both instead
// of calling a mistyped agent a missing preset.
func unknownWhoErr(command, word string) error {
	return &ui.UsageError{
		Headline: fmt.Sprintf("Unknown agent or preset %q for %q", word, command),
		Cause:    "Name an agent (" + ui.List(agents.Names(), "or") + ") or a preset listed by coop presets.",
		Rows:     [][2]string{{"Help:", ui.HelpCommand(command)}},
	}
}

// presetNamed reports whether word names an EXISTING preset folder (.agent/presets/<word>/, or the
// global presets dir): ok=true with the loaded preset — or its load error, for a broken one. ok=false
// (not a valid preset name, not in a repo, or no such preset) leaves the caller to fall through. It's
// the top-level `coop <preset>` dispatch's existence check — distinct from loadRunPreset, which the
// launch surfaces use on a positional preset and which ERRORS on a miss. The command switch runs
// before this, so a command name is never shadowed by a same-named preset.
func (a *app) presetNamed(word string) (p *preset.Preset, ok bool, err error) {
	if !preset.ValidName(word) {
		return nil, false, nil
	}
	repo, rerr := box.ResolveRepo(a.cfg.RepoOverride)
	if rerr != nil {
		return nil, false, nil // not in a repo → no preset; fall to the unknown-command error
	}
	globalDir := a.cfg.GlobalPresetsDir()
	if !slices.Contains(preset.List(repo, globalDir), word) {
		return nil, false, nil
	}
	p, err = preset.Load(repo, globalDir, word)
	if err != nil {
		return nil, true, presetLoadErr(repo, word, err)
	}
	return p, true, nil
}

// presetLeadAgent resolves the launched agent under a preset: an agent the command
// named explicitly wins; otherwise the preset's lead.agent is the default.
func presetLeadAgent(p *preset.Preset, agent string, explicit bool) string {
	if p != nil && !explicit {
		return p.Lead().Provider
	}
	return agent
}

// applyPreset seeds the run's model/credential selections from the preset lead, then
// remembers the preset on the app so every RunSpec this run builds can carry it. Only the
// LEAD's model/credentials are seeded into global provider state, and only when the effective
// lead IS the preset's lead agent — a loop work.agent ladder like [antigravity, frontier] runs
// frontier's routing under an antigravity lead, which must not inherit claude's model id. Callers
// apply explicit CLI flags AFTER this, so they override.
//
// A role's model/effort are deliberately NOT seeded into global provider state. A role rides
// its OWN target (provider:model/effort) in the coop-consult/coop-delegate wrapper env
// (Role.Targets → COOP_CONSULT/DELEGATE_<ROLE>_TARGETS), which every provider's arm passes
// straight through as `--model`. Per-provider global state can't represent a provider that plays
// several parts at once — frontier runs codex as the thinker (terra), the fast delegate (luna),
// AND a lead rung (sol) — and seeding a role's model into the active tier would shadow the lead's
// rotated target when that provider later becomes the lead (ModelFor prefers the active tier),
// launching the role's model under the lead's banner while telemetry reports the rotated one.
func (a *app) applyPreset(p *preset.Preset, lead string) {
	if p == nil {
		return
	}
	if lead == p.Lead().Provider {
		// A run that doesn't rotate (single, or the loop before its first applyTarget) uses the
		// ladder's FIRST entry: its first account if pinned (else the marked default), and its
		// model in the target tier — below an explicit target model, above the account mark.
		first := p.Lead()
		if acct := first.Account(); acct != "" {
			a.cfg.SetActiveProfile(lead, acct)
		}
		a.cfg.SetTargetModel(lead, first.Model)
		a.cfg.SetTargetEffort(lead, first.Effort)
		a.cfg.SetTargetFast(lead, first.Fast)
	}
	a.preset = p
}

// applyPinnedPreset seeds a non-rotating preset run after validating the exact first account it
// will use. Rotating supervisors expand the ladder without seeding it and pass one concrete target
// to each inner child; a terminal single run has no such fallback.
func (a *app) applyPinnedPreset(p *preset.Preset, lead string) error {
	if p != nil && lead == p.Lead().Provider {
		first := p.Lead()
		if acct := first.Account(); acct != "" {
			if err := a.requireProfile(lead, acct); err != nil {
				return fmt.Errorf("preset %s first lead rung %s: %w", p.Name, first.String(), err)
			}
			// Peer syntax and account availability come first. A terminal
			// run never rotates, so authorize only the first account and
			// leave the active selection untouched on refusal.
			repo, err := box.ResolveRepo(a.cfg.RepoOverride)
			if err != nil {
				return err
			}
			// A different project must not make the old local preset look global.
			global := a.cfg.GlobalPresetsDir()
			if p.Dir != filepath.Join(repo, preset.Dir, p.Name) && (global == "" || p.Dir != filepath.Join(global, p.Name)) {
				return errors.New("the preset location changed, run the command again")
			}
			single := *p
			first.Accounts = []string{acct}
			single.LeadTargets = []agents.Target{first}
			if err := checkPresetAccounts(a.cfg, repo, &single); err != nil {
				return err
			}
			a.warnRunProfile(lead, acct)
		}
	}
	a.applyPreset(p, lead)
	return nil
}

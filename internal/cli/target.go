package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

// targetUsage renders a rejected target as coop's one refusal block. The parser already knows the
// headline, the constraint and the page that explains the rule (internal/agent returns them as
// data, never as terminal output); the command adds only what it alone knows — its own name, for
// an unknown agent's correction, and its usage line for a target that is missing entirely. A
// non-target error passes through untouched.
func targetUsage(err error, command, usage string) error {
	var te *agents.TargetError
	if !errors.As(err, &te) {
		return err
	}
	switch te.Kind {
	case agents.TargetEmpty:
		return ui.MissingArgument("agent", command, usage)
	case agents.TargetUnknownProvider:
		suggestion := ""
		if guess, ok := nearestCommand(te.Provider, agents.Names()); ok {
			suggestion = command + " " + strings.Replace(te.Target, te.Provider, guess, 1)
		}
		return ui.UnknownValue("agent", te.Target, command, te.Cause, suggestion)
	}
	return &ui.UsageError{Headline: te.Headline, Cause: te.Cause, Rows: [][2]string{{"Help:", "coop help " + te.Help}}}
}

// noAccountErr refuses a launch that named an account this agent has no login for: the two
// commands that resolve it — the agent's accounts, and signing this one in.
func noAccountErr(agent, account string) *ui.UsageError {
	rows := [][2]string{{"Accounts:", "coop credentials " + agent}}
	if validProfileName(account) { // coop login refuses any other name
		rows = append(rows, [2]string{"Sign in:", agents.LoginCommand(agents.LoginTarget(agent, account))})
	}
	return &ui.UsageError{Headline: fmt.Sprintf("No %s account named %q", titleName(agent), account), Rows: rows}
}

// accountsUnlistedErr stands in for noAccountErr when agent's accounts could not all be listed: the
// account may be in what could not be read, so it names that failure and its cause, not a sign-in.
func accountsUnlistedErr(agent string, err error) error {
	return ui.CommandFailed(fmt.Sprintf("Could not list every %s account", titleName(agent)), err.Error())
}

// needsAccountErr refuses a launch whose agent has no usable login at all — only where the run
// actually requires one (a peer coop is about to mount, not a heads-up before an interactive run,
// which stays the warning nudgeIfUnauthed prints). What was typed is fine and a sign-in is missing,
// so it is a failed job: callers return refusalExit, which gives 1 here and 2 for a malformed peer.
func needsAccountErr(agent string) error {
	return ui.CommandFailed(titleName(agent)+" needs a usable account", "",
		[2]string{"Sign in:", "coop login " + agent},
		[2]string{"Help:", "coop help credentials"})
}

// noProviderErr is coop's one actionable message when a launch names no target (and no
// preset supplies a lead). No agent is implied, so every agent-launching surface routes an
// empty selection here. cmd is the command word for the usage line ("loop", "acp", "fork",
// "" for a bare `coop`).
func noProviderErr(cmd string) error {
	usage := "coop " + cmd
	return fmt.Errorf("name the target or preset — %s <target|preset>; sign in with 'coop login <agent>' or see 'coop credentials'",
		strings.TrimSpace(usage))
}

// isTargetHead reports whether s is written as a target (agents.LooksLikeTarget), so `coop <s>`
// names an agent run, not a command/preset. Used by the top-level dispatch and takeHeadWho.
func isTargetHead(s string) bool { return agents.LooksLikeTarget(s) }

// takeHeadWho pulls the leading "who runs" positional off args — the unified grammar shared by
// loop/fork/acp: a TARGET (provider[:model][/effort][@account], detected by isTargetHead)
// OR a PRESET NAME (any other bare word — its existence is validated by the caller's loadRunPreset).
// A run picks ONE, so exactly one of hasTarget / presetName!="" is set. ok=false with both empty
// leaves args untouched when the first token is a flag or absent. A malformed target head still
// errors (ParseTarget's own diagnostic), so a typo'd provider isn't silently taken as a preset.
func takeHeadWho(args []string) (t agents.Target, hasTarget bool, presetName string, rest []string, err error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return agents.Target{}, false, "", args, nil
	}
	if !isTargetHead(args[0]) {
		return agents.Target{}, false, args[0], args[1:], nil // a preset name
	}
	t, err = agents.ParseTarget(args[0])
	if err != nil {
		return agents.Target{}, false, "", args, err
	}
	return t, true, "", args[1:], nil
}

// singleAccount returns the one account of a target for a NON-loop run (interactive, acp, a
// non-loop fork): "" for none, the account for one, a refusal for a ladder (@a,b only rotates
// under `coop loop`). command is the run being refused, so the block names what the user typed.
func singleAccount(t agents.Target, command string) (string, error) {
	switch len(t.Accounts) {
	case 0:
		return "", nil
	case 1:
		return t.Accounts[0], nil
	default:
		return "", &ui.UsageError{
			Headline: fmt.Sprintf("%q takes one account", command),
			Cause:    fmt.Sprintf("Account lists such as %q are supported by coop loop.", "@"+strings.Join(t.Accounts, ",")),
			Rows:     [][2]string{{"Help:", "coop help loop"}},
		}
	}
}

// foldTarget folds a positional target's model + single account into a run's one-off
// model/profile strings — acp and fork thread these through their inner box rather than
// through selectRun*. Only a non-empty segment overwrites, so a bare `provider` leaves an
// env-supplied model/account (a preset-rotation rung) intact. A >1-account ladder errors
// (loop-only). The caller takes the provider from t.Provider.
func foldTarget(t agents.Target, command string, model, profile *string) error {
	if t.Model != "" {
		*model = t.Model
	}
	acct, err := singleAccount(t, command)
	if err != nil {
		return err
	}
	if acct != "" {
		*profile = acct
	}
	return nil
}

// resolvePeers parses each --peer value into a peer target and validates it: a known, authed
// provider with an optional :model and NO account — a peer shares the run's selected account for
// its provider (the default unless that provider also leads). command names the run ("coop claude"), so a refusal
// points at that run's own page. An unknown peer, or one naming an account, is rejected input (exit
// 2); a peer without a login fails the job (exit 1). Each refusal names the peer and the fix; never
// a silent skip.
func (a *app) resolvePeers(command string, vals []string) ([]agents.Target, error) {
	if len(vals) == 0 {
		return nil, nil
	}
	// One credential scan for the whole slice: AuthedAgents walks every provider's profile and
	// reads the env file, and its answer cannot change between two peers of one launch. Passing
	// the result in is what keeps it out of the loop.
	return resolvePeerTargets(command, vals, box.AuthedAgents(a.cfg))
}

// resolvePeersForLeads checks each concrete launch without changing the supervisor's config.
// A peer shares its provider's selected lead account, but needs its ordinary account on other rungs.
func (a *app) resolvePeersForLeads(command string, vals []string, leads []agents.Target) ([]agents.Target, error) {
	if len(vals) == 0 {
		return nil, nil
	}
	if len(leads) == 0 {
		return a.resolvePeers(command, vals)
	}
	var peers []agents.Target
	for _, lead := range leads {
		cfg := a.cfg.Clone()
		if account := lead.Account(); account != "" {
			cfg.SetActiveProfile(lead.Provider, account)
		}
		var err error
		peers, err = resolvePeerTargets(command, vals, box.AuthedAgents(cfg))
		if err != nil {
			return nil, err
		}
	}
	return peers, nil
}

// peerTargetUsage is targetUsage for a --peer value: an unknown agent is named as the peer's, and its
// correction keeps --peer, so neither reads as the lead agent the command itself names.
func peerTargetUsage(err error, command string) error {
	var te *agents.TargetError
	if !errors.As(err, &te) || te.Kind != agents.TargetUnknownProvider {
		return targetUsage(err, command, command+" --peer <target>")
	}
	e := &ui.UsageError{Headline: fmt.Sprintf("Unknown agent %q for %q in %q", te.Target, "--peer", command)}
	if guess, ok := nearestCommand(te.Provider, agents.Names()); ok {
		e.Rows = [][2]string{{"Did you mean:", command + " --peer " + strings.Replace(te.Target, te.Provider, guess, 1)}}
		return e
	}
	e.Cause = te.Cause
	e.Rows = [][2]string{{"Help:", ui.HelpCommand(command)}}
	return e
}

// resolvePeerTargets validates each --peer value against one already-taken list of signed-in
// providers. Every peer's form is checked before any sign-in, so a peer typed wrong is refused as
// rejected input wherever it sits in the list, never hidden behind another peer's missing login. A
// refusal quotes the peer AS TYPED, model and all: "codex" when the user wrote "codex:gpt-6-astra"
// sends them looking for a peer they did not name.
func resolvePeerTargets(command string, vals, authed []string) ([]agents.Target, error) {
	var peers []agents.Target
	for _, v := range vals {
		t, err := agents.ParseTarget(v)
		if err != nil {
			return nil, peerTargetUsage(err, command)
		}
		if len(t.Accounts) > 0 {
			return nil, &ui.UsageError{
				Headline: "Peers share this run's selected accounts",
				Cause: fmt.Sprintf("Remove %q from %q.", "@"+strings.Join(t.Accounts, ","),
					"--peer "+agents.DisplayTarget(v)),
				Rows: [][2]string{{"Help:", ui.HelpCommand(command)}},
			}
		}
		peers = append(peers, t)
	}
	for _, t := range peers {
		if !slices.Contains(authed, t.Provider) {
			return nil, needsAccountErr(t.Provider)
		}
	}
	return peers, nil
}

// applyRunTarget seeds a single run's model + account selection from a target (the loop uses the
// rotation ladder instead). A >1-account ladder is rejected (loop-only).
func (a *app) applyRunTarget(t agents.Target, command string) error {
	acct, err := singleAccount(t, command)
	if err != nil {
		return err
	}
	if err := a.selectRunProfile(t.Provider, acct); err != nil {
		return err
	}
	a.selectRunModel(t.Provider, t.Model)
	a.selectRunEffort(t.Provider, t.Effort)
	a.selectRunFast(t.Provider, t.Fast)
	return nil
}

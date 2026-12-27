package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/AndrewDryga/coop/internal/config"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

// cmdCredentials drives the credentials family with a resource-path grammar — each token
// narrows: `coop credentials` lists every agent, `coop credentials claude` one agent,
// `coop credentials claude personal` one account, and a trailing attribute reads or writes
// one property of it: `default` (mark it the agent's default) or `rm` (delete it). An account
// is one stored login — the model rides a launch target or preset, never a
// property here. So marking the default reads as a path, not a verb sandwich:
//
//	coop credentials claude personal default
//
// A leading verb (`default|rm|model …`) reads as an unknown agent: the path grammar above is the
// only spelling for an edit.
func (a *app) cmdCredentials(args []string) (int, error) {
	// --json lists for a program: coop credentials [<agent>] --json.
	asJSON := false
	if n := len(args); n > 0 && n <= 2 && args[n-1] == "--json" {
		asJSON, args = true, args[:n-1]
	}
	// A dash word is an option, never an agent, account or action. The options are --json above and
	// --yes after rm, which profilePath checks.
	for i, arg := range args {
		if strings.HasPrefix(arg, "-") && (i < 3 || args[2] != "rm") {
			return 2, unknownOptionErr(arg, "coop credentials", []string{"--json"})
		}
	}
	if len(args) > 0 {
		if _, ok := agents.Get(args[0]); ok && len(args) > 1 {
			return a.profilePath(args[0], args[1], args[2:])
		}
		switch args[0] {
		case "ls":
			// Bare `coop credentials` already lists — steer `ls` there instead of "unknown agent" (rule:
			// `ls` is the list verb, so it must lead somewhere useful, not read as an agent filter).
			return 2, &ui.UsageError{
				Headline: `"coop credentials" already lists every account`,
				Cause:    `Run it without "ls".`,
				Rows:     [][2]string{{"Accounts:", "coop credentials"}},
			}
		}
	}
	names := agents.Names()
	if len(args) > 0 {
		if _, ok := agents.Get(args[0]); !ok {
			return 2, unknownAgentErr(args[0], "coop credentials")
		}
		names = []string{args[0]}
	}
	pal := ui.For(os.Stdout) // stdout view — gate color on stdout so a pipe stays clean
	blocks := make([]accountBlock, 0, len(names))
	for _, agent := range names {
		blocks = append(blocks, a.accountBlock(agent))
	}
	if asJSON {
		return 0, printCredentialsJSON(blocks)
	}
	blocks = withServersBlock(blocks)
	// One width per column across EVERY block, so `default` starts at the same visible column
	// down the whole listing. The warning marker is part of the fact it leads, so it is measured
	// with it. Pad the plain strings, then style — never color inside a width.
	var profileW, factW int
	for _, block := range blocks {
		for _, row := range block.rows {
			profileW = max(profileW, utf8.RuneCountInString(row.profile))
			factW = max(factW, utf8.RuneCountInString(row.fact))
		}
	}
	fmt.Println(pal.Bold("Accounts available to co:op"))
	for _, block := range blocks {
		fmt.Println()
		fmt.Println(pal.Bold(block.title))
		// An empty block whose listing failed may still have accounts, so it offers no sign-in.
		if len(block.rows) == 0 && block.unlisted == nil && block.agent != "" {
			fmt.Printf("  No accounts. Sign in: %s\n", pal.Cyan("coop login "+block.agent))
			continue
		}
		for _, row := range block.rows {
			// The default is marked once, by the word in the fixed last column: it needs no
			// legend, and it is not a success mark, so it is not green.
			tag := ""
			if row.isDefault {
				tag = pal.Dim("default")
			}
			fact := padRight(row.fact, factW)
			if row.issue {
				fact = pal.Yellow(fact)
			}
			line := fmt.Sprintf("  %s   %s  %s", padRight(row.profile, profileW), fact, tag)
			fmt.Println(strings.TrimRight(line, " ")) // a row with no tag ends at its last word
			if row.remedy != "" {
				// Aligned under the warning's TEXT, not under its glyph, so the remedy reads as
				// that row's own continuation.
				fmt.Printf("%s%s\n", strings.Repeat(" ", 2+profileW+3+2), pal.Cyan(row.remedy))
			}
		}
		// Surface a dangling default: the marked (or built-in) default points at an account that
		// doesn't exist, so an interactive run would land on nothing. Don't leave it silent.
		if block.missingDefault != "" {
			fmt.Println()
			fmt.Printf("  %s\n", pal.Yellow(fmt.Sprintf("⚠ Default account %q is missing", block.missingDefault)))
			fmt.Println()
			fmt.Printf("      Choose a default: %s\n", pal.Cyan(fmt.Sprintf("coop credentials %s %s default", block.agent, block.rows[0].profile)))
		}
		// The block ends with the failure the way coop usage reports it: the warning, then the
		// first cause (a path and a reason) undimmed beneath it, unwrapped so the path copies whole.
		if block.unlisted != nil {
			if len(block.rows) > 0 {
				fmt.Println()
			}
			cause, _, _ := strings.Cut(block.unlisted.Error(), "\n")
			fmt.Printf("  %s\n    %s\n", pal.Yellow("⚠ Could not list every "+block.title+" account"), cause)
		}
	}
	return 0, nil
}

// unknownAgentErr refuses a token in an agent slot — the shared rejected-value block, correcting a
// near miss against the registered agents and otherwise naming the ones that exist.
func unknownAgentErr(token, command string) error {
	suggestion := ""
	if guess, ok := nearestCommand(token, agents.Names()); ok {
		suggestion = command + " " + guess
	}
	return ui.UnknownValue("agent", agents.DisplayTarget(token), command,
		"Choose "+ui.List(agents.Names(), "or")+".", suggestion)
}

// accountBlock is one agent's accounts as the listing renders them. Building every block before
// printing is what lets the columns be measured once across all of them.
type accountBlock struct {
	agent, title   string
	rows           []accountRow
	missingDefault string // the marked default, when no account of that name exists
	unlisted       error  // why the accounts could not all be listed, so rows may be missing
}

// accountRow is one stored account: what a person needs to know about it, and — only when
// something is wrong — the exact command that fixes it.
type accountRow struct {
	profile   string
	fact      string // "refreshed 7 hours ago", or the problem in the same column
	issue     bool
	remedy    string
	isDefault bool
	// The same facts as values, for coop credentials --json.
	signIn    agents.SignIn
	env       bool      // its key is in the environment file, not a stored sign-in
	refreshed time.Time // when its token material last changed; zero when unknown
	server    string    // how a target names the inference server this account holds, or ""
}

// withServersBlock moves the accounts that hold an inference server out of their agent's block and
// into one of their own, where each goes by the name a target uses for it.
func withServersBlock(blocks []accountBlock) []accountBlock {
	servers := accountBlock{title: "Servers"}
	for i := range blocks {
		var kept []accountRow
		for _, row := range blocks[i].rows {
			if row.server == "" {
				kept = append(kept, row)
				continue
			}
			row.profile, row.isDefault = row.server, false
			servers.rows = append(servers.rows, row)
		}
		blocks[i].rows = kept
	}
	if len(servers.rows) == 0 {
		return blocks
	}
	return append(blocks, servers)
}

// accountBlock reads one agent's accounts. Being listed here already says an account is usable,
// so a healthy row carries no status word: it says when its token material last changed, which is
// the one fact a person cannot see for themselves.
func (a *app) accountBlock(agent string) accountBlock {
	// When the listing fails, the block keeps the accounts that could be read and says so.
	profiles, err := box.EffectiveProfiles(a.cfg, agent)
	block := accountBlock{agent: agent, title: titleName(agent), unlisted: err}
	def := a.cfg.DefaultProfileOf(agent)
	// The marked default first, then the rest — the same order a loop's rotation fans out over
	// accounts (accountsFor), so this listing reflects the try order.
	if slices.Contains(profiles, def) {
		ordered := []string{def}
		for _, p := range profiles {
			if p != def {
				ordered = append(ordered, p)
			}
		}
		profiles = ordered
	} else if len(profiles) > 0 && err == nil {
		// Only a complete listing can call the default missing: a failed one may hide it.
		block.missingDefault = def
	}
	for _, p := range profiles {
		row := accountRow{profile: p, isDefault: p == def}
		if agent == agents.ServerProvider {
			row.server = agents.ServerName(p)
		}
		switch need := box.ProfileSignIn(a.cfg, agent, p, time.Now()); {
		case need != agents.SignedIn:
			row.fact, row.issue, row.remedy, row.signIn = "⚠ "+need.Label(), true, agents.LoginCommand(agent+"@"+p), need
		case a.envBackedAccount(agent, p):
			// An env key has no token file to date; saying when it was "refreshed" would be
			// inventing an mtime, so name the authority instead.
			row.fact, row.env = "environment file", true
		default:
			row.fact = "refreshed " + a.credentialAge(agent, p)
			if at, ok := box.ProfileTokenMtime(a.cfg, agent, p); ok {
				row.refreshed = at
			}
		}
		if row.server != "" && row.remedy != "" {
			row.remedy = agents.LoginCommand(row.server) // a server signs in under its own name
		}
		block.rows = append(block.rows, row)
	}
	return block
}

// envBackedAccount reports whether this account's authority is the env file rather than a stored
// login: it is signed in, but has no marker file of its own.
func (a *app) envBackedAccount(agent, profile string) bool {
	return box.ProfileAuthed(a.cfg, agent, profile) && !box.ProfileMarkerPresent(a.cfg, agent, profile)
}

// credentialAge renders how long ago agent's profile token material last changed ("19 days ago"),
// or "—" when that's unknowable — a missing or unreadable marker. mtime is the honest proxy: a
// refresh or a fresh login rewrites the material and retires the old token, which is exactly what
// this clock should read. See box.ProfileTokenMtime.
func (a *app) credentialAge(agent, profile string) string {
	if t, ok := box.ProfileTokenMtime(a.cfg, agent, profile); ok {
		return ui.Ago(t)
	}
	return "—"
}

// profilePath routes the path grammar's per-profile tail: bare shows the account, an
// attribute token reads or writes one property. It is the only spelling for an edit.
func (a *app) profilePath(agent, profile string, rest []string) (int, error) {
	if len(rest) == 0 {
		return a.showProfile(agent, profile)
	}
	switch rest[0] {
	case "export", "import":
		if len(rest) != 1 {
			return 2, ui.UnexpectedArgument(rest[1], "coop credentials", "coop credentials <agent> <account> "+rest[0])
		}
		return a.accountTransfer(agent, profile, rest[0])
	case "default":
		if len(rest) > 1 {
			return 2, ui.UnexpectedArgument(rest[1], "coop credentials", fmt.Sprintf("coop credentials %s %s default", agent, profile))
		}
		return a.setProfileDefault(agent, profile)
	case "rm":
		for _, x := range rest[1:] { // only --yes may follow rm here; anything else is a mistake
			if x != "-y" && x != "--yes" {
				return 2, extraArgErr(x, "coop credentials", fmt.Sprintf("coop credentials %s %s rm [--yes]", agent, profile), []string{"--yes", "-y"})
			}
		}
		return a.removeProfile(agent, profile, ui.HasYes(rest))
	default:
		suggestion := ""
		if guess, ok := nearestCommand(rest[0], []string{"default", "rm", "export", "import"}); ok {
			suggestion = fmt.Sprintf("coop credentials %s %s %s", agent, profile, guess)
		}
		return 2, ui.UnknownValue("action", rest[0], "coop credentials",
			"Choose default, rm, export or import.", suggestion)
	}
}

// requireProfile refuses an account this agent does not list, with the two commands that resolve
// it — the agent's own list, and signing this one in. It fails closed: an account a failed listing
// hides is refused too, but by naming the failure, since signing in would not bring it back.
func (a *app) requireProfile(agent, profile string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if controlled, err := box.ControllerModelAccount(ctx, agent, profile); controlled {
		return err
	}
	profiles, err := box.EffectiveProfiles(a.cfg, agent)
	switch {
	case slices.Contains(profiles, profile):
		return nil
	case err != nil:
		return accountsUnlistedErr(agent, err)
	}
	return noAccountErr(agent, profile)
}

// showProfile answers the one question this depth is asked: which account a run will use, and every
// command that would work on it now. No storage path, token age or "default: yes" ledger — those say
// nothing a person can act on (see .agent/kb/rules/entity-blocks-with-labeled-fields.md).
func (a *app) showProfile(agent, profile string) (int, error) {
	if err := a.requireProfile(agent, profile); err != nil {
		return refusalExit(err), err
	}
	pal := ui.For(os.Stdout) // stdout view — gate color on stdout so a pipe stays clean
	name := titleName(agent)
	isDefault := profile == a.cfg.DefaultProfileOf(agent)
	env := a.envBackedAccount(agent, profile)
	need := box.ProfileSignIn(a.cfg, agent, profile, time.Now())
	login := agents.LoginCommand(agent + "@" + profile)

	switch {
	case need != agents.SignedIn:
		// A broken account cannot answer "which account will be used", so it leads with the
		// problem and the exact login that fixes it.
		fmt.Println(pal.Yellow("⚠ " + need.Label()))
		fmt.Println()
		fmt.Println(pal.Bold(need.Action() + ":"))
		fmt.Printf("  %s\n\n", pal.Cyan(login))
	case env:
		fmt.Printf("%s uses this account's configured environment key.\n\n", name)
	case isDefault:
		fmt.Printf("%s uses %s by default.\n\n", name, profile)
	}

	account := fmt.Sprintf("coop credentials %s %s ", agent, profile)
	rows := [][2]string{{"Use this account:", "coop " + agent + "@" + profile}}
	if !isDefault {
		rows = append(rows, [2]string{"Use it by default:", account + "default"})
	}
	// An env-backed account lives in the env file: editing that file is how it is renewed, copied or
	// removed, so login, export and rm would name the wrong mechanism. A broken account already
	// printed its login above, and has nothing to export.
	if need == agents.SignedIn && !env {
		rows = append(rows, [2]string{"Sign in again:", login}, [2]string{"Copy or move it:", account + "export"})
	}
	// rm refuses the default while another account could take over, so it is offered only when it works.
	profiles, listErr := box.EffectiveProfiles(a.cfg, agent)
	others := listErr != nil || slices.ContainsFunc(profiles, func(p string) bool { return p != profile })
	if !env && !(isDefault && others) {
		rows = append(rows, [2]string{"Remove it:", account + "rm"})
	}
	rows = append(rows, [2]string{"Manage accounts:", "coop credentials " + agent})

	width := 0
	for _, row := range rows {
		width = max(width, utf8.RuneCountInString(row[0]))
	}
	for _, row := range rows {
		fmt.Printf("%s %s\n", pal.Bold(padRight(row[0], width)), pal.Cyan(row[1]))
	}
	return 0, nil
}

// setProfileDefault marks <account> as <agent>'s default, so a run with no @account uses it. It
// rejects an account that doesn't exist (profilePath, its caller, already resolved the agent), and
// reports the choice alone — the full overview after a one-account change is noise.
func (a *app) setProfileDefault(agent, name string) (int, error) {
	if err := a.requireProfile(agent, name); err != nil {
		return refusalExit(err), err
	}
	if a.cfg.DefaultProfileOf(agent) == name {
		ui.Note("%s already uses %s by default.", titleName(agent), name)
		return 0, nil
	}
	if err := a.cfg.SetDefaultProfile(agent, name); err != nil {
		return -1, err
	}
	ui.OK("%s will use %s by default", titleName(agent), name)
	if need := box.ProfileSignIn(a.cfg, agent, name, time.Now()); need != agents.SignedIn {
		warnSignIn(name, need, agent+"@"+name)
	}
	return 0, nil
}

// warnSignIn is the heads-up a command gives about an account it is about to use that needs a
// sign-in: what is wrong, then the exact login, in the words coop credentials uses for that state.
func warnSignIn(subject string, need agents.SignIn, target string) {
	headline := subject + " is not signed in"
	if need == agents.SignInAgain {
		headline = subject + "'s saved sign-in no longer works"
	}
	warnRows(headline, [2]string{need.Action() + ":", agents.LoginCommand(target)})
}

// warnRows prints a heads-up in the shared refusal's COLUMN shape — a leading blank line, the ⚠
// headline, then two-space label rows whose commands start past the widest label. It is NOT
// rejected input (that is ui.UsageError, which exits 2), and it is not warnBlock (headline,
// reason, actions): this is for a warning whose body is label→command pairs a person scans.
func warnRows(headline string, rows ...[2]string) {
	ui.Note("")
	ui.Warn("%s", headline)
	if len(rows) == 0 {
		return
	}
	w := 0
	for _, r := range rows {
		w = max(w, utf8.RuneCountInString(r[0]))
	}
	ui.Note("")
	for _, r := range rows {
		ui.Note("  %s %s", padRight(r[0], w), r[1])
	}
}

// removeProfile deletes a stored account's login token and session history. It refuses to
// delete the agent's marked default (set another first, so a run never lands on an account
// that's gone). A preset ladder that still names the account is harmless: expandLadder skips a
// target that isn't signed in.
func (a *app) removeProfile(agent, name string, yes bool) (int, error) {
	if _, ok := agents.Get(agent); !ok {
		return 2, unknownAgentErr(agent, "coop credentials")
	}
	if err := a.requireProfile(agent, name); err != nil && !box.NativeAccountRemoved(a.cfg, agent, name) {
		return refusalExit(err), err
	}
	title := titleName(agent)
	// The default stays while another account could take over, so a run never lands on one that is
	// gone. The last account has nothing to give way to, and refusing it would make it permanent.
	wasDefault := name == a.cfg.DefaultProfileOf(agent)
	profiles, listErr := box.EffectiveProfiles(a.cfg, agent)
	if wasDefault && (listErr != nil || slices.ContainsFunc(profiles, func(p string) bool { return p != name })) {
		return 2, &ui.UsageError{
			Headline: fmt.Sprintf("Cannot remove %s account %q", title, name),
			Cause:    "It is the default account. Choose another default first.",
			Rows: [][2]string{
				{"Accounts:", "coop credentials " + agent},
				{"Help:", "coop help credentials default"},
			},
		}
	}
	dir := a.cfg.AgentProfileDir(agent, name)
	// The default account runs on the provider's API key lines in the env file, so removing it
	// deletes them too (box.RemoveNativeAccount), and the question says so.
	keys, envFile := box.AccountEnvKeys(a.cfg, agent, name), a.cfg.NativeAuthorityConfig().EnvFile()
	// Account-independent editor homes survive removal and account switches. --yes has already
	// answered, so it prints no question.
	if !yes && len(keys) > 0 {
		ui.Note("Permanently delete %s account %q, the %s line in %s\nand its ordinary repository history? Editor conversations will be kept.\n",
			title, name, strings.Join(keys, " and "), envFile)
	} else if !yes {
		ui.Note("Permanently delete %s account %q along with its saved login\nand ordinary repository history? Editor conversations will be kept.\n", title, name)
	}
	if err := ui.DestroyGate("Continue", yes); err != nil {
		if errors.Is(err, ui.ErrNeedsConfirmation) {
			return 2, ui.ConfirmationRequired("coop credentials rm")
		}
		removalCancelled()
		return ui.DeclineExit(err), ui.ErrReported
	}
	if !yes {
		ui.Note("") // the Enter that answered the prompt ended its line; keep the result a paragraph
	}
	if err := box.RemoveNativeAccount(context.Background(), a.cfg, agent, name); err != nil {
		return -1, fmt.Errorf("could not revoke %s account %q before removal: %w", title, name, err)
	}
	profileErr := os.RemoveAll(dir)
	// Its per-repository session history lives beside the profile, not in it (box/history.go). The
	// homes are deleted only while no launch is working in one.
	release, historyErr := box.LockAccountHomesForRemoval(context.Background(), a.cfg, agent, name)
	if historyErr == nil {
		historyErr = os.RemoveAll(box.HistoryAccountRoot(a.cfg, agent, name))
		release()
	}
	if err := errors.Join(profileErr, historyErr); err != nil {
		// A partial delete is durable: never claim nothing was removed unless that is proved.
		return -1, fmt.Errorf("could not finish removing %s account %q: %w", title, name, err)
	}
	if wasDefault && name != config.DefaultProfile {
		if err := a.cfg.SetDefaultProfile(agent, config.DefaultProfile); err != nil {
			return -1, fmt.Errorf("removed %s account %q, but could not clear it as the default: %w", title, name, err)
		}
	}
	if len(keys) > 0 {
		ui.OK("Deleted %s account %q and its %s line", title, name, strings.Join(keys, " and "))
		return 0, nil
	}
	ui.OK("Deleted %s account %q", title, name)
	return 0, nil
}

// removalCancelled is coop's whole say after a declined deletion: an answer, not a failure, so it
// reports what did NOT happen instead of a red ✗.
func removalCancelled() { ui.Note("\nCancelled. Nothing was removed.") }

package agent

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/prose"
)

// Target is coop's single addressing scheme — WHO runs on WHAT: a provider, optionally a
// model, optionally a reasoning effort, optionally the provider's fast mode, optionally one or
// more accounts. It is the ONE spelling used on the CLI and in preset `agent:` keys, parsed by
// ParseTarget. The wire grammar is
//
//	provider[:model][/effort][+fast][@account[,account…]]
//
//	claude                     provider only          (model → the CLI default; all accounts)
//	claude:opus                provider + model
//	claude:opus/xhigh          provider + model + reasoning effort
//	codex:gpt-6.2-sol+fast     provider + model, in the provider's fast mode
//	codex/high@work            provider + effort + account (default model)
//	claude:opus@work,personal  provider + model + an ACCOUNT LADDER (fan out work → personal)
//	openrouter:qwen3-coder     a signed-in inference server in the provider's place (server.go)
//
// `:` splits provider from model; `/` sets reasoning effort (a level the agent's CLI accepts —
// low/medium/high/xhigh/max — see isEffortLevel for which agents coop checks); `+fast` asks for the
// provider's faster, pricier service (FastMode); `@` starts the account slot; `,` separates
// ACCOUNTS (and only accounts, at every level — a list of peers is repeated flags, never a comma
// list).
type Target struct {
	Provider     string   // a registered agent; required
	Model        string   // "" = the agent CLI's own default model
	Effort       string   // "" = the agent CLI's own default; else a reasoning-effort level passed to the agent
	Fast         bool     // the provider's fast mode (`+fast`), for an agent with FastMode
	ACPUltrafast bool     `json:"-"` // negotiated in a live ACP session only
	Accounts     []string // nil/empty = every signed-in account (the widest ladder); else the explicit subset, in order
}

// LooksLikeTarget reports whether s is written as a target rather than a preset name: a registered
// provider, or anything carrying target syntax (a model, effort, fast-mode or account segment). A
// preset name can hold none of ":/+@", so a typo'd provider in `nope:model` reaches ParseTarget and
// fails as an unknown agent instead of being looked up as a preset.
func LooksLikeTarget(s string) bool {
	head := strings.TrimSpace(s)
	return strings.ContainsAny(head, ":/+@") || Valid(head) || IsServer(head)
}

// LoginCommand renders a copy-pasteable shell command for one LoginTarget. Profile
// directories can predate today's CLI validation or be created by hand, so quote an unsafe target
// instead of letting its name become shell syntax in an actionable error.
func LoginCommand(target string) string { return "coop login " + commandWord(target) }

// RunCommand renders the shell command that starts target, quoted like LoginCommand.
func RunCommand(target string) string { return "coop " + commandWord(target) }

// CredentialsCommand renders `coop credentials <provider> <account> <action>` to copy, with the
// account's name quoted as LoginCommand quotes it.
func CredentialsCommand(provider, account, action string) string {
	return "coop credentials " + provider + " " + commandWord(account) + " " + action
}

// commandWord is word as one argument of a printed command.
func commandWord(word string) string {
	printable := true
	for _, r := range word {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			strings.ContainsRune("_@.+-", r) {
			continue
		}
		if !unicode.IsPrint(r) {
			printable = false
			break
		}
	}
	if !printable {
		quoted := strconv.QuoteToASCII(word)
		return "$'" + strings.ReplaceAll(quoted[1:len(quoted)-1], `'`, `\'`) + "'"
	}
	for _, r := range word {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			strings.ContainsRune("_@.+-", r) {
			continue
		}
		return "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'"
	}
	return word
}

// SignIn is what an account still needs before Coop can run it. box.ProfileSignIn decides it from
// local state alone, and every command words it through Label and Remedy, so coop credentials,
// models, usage and a launch never describe one account two ways. A saved sign-in that can no
// longer work has expired for good, is damaged, or was refused by the provider.
type SignIn uint8

const (
	SignedIn    SignIn = iota // ready now, or renewable on use
	NotSignedIn               // nothing is saved for the account
	SignInAgain               // a saved sign-in that can no longer work
)

// Label is the state as the credentials listing shows it.
func (s SignIn) Label() string {
	switch s {
	case NotSignedIn:
		return "Not signed in"
	case SignInAgain:
		return "Sign in again"
	}
	return ""
}

// Action is the step that fixes the state: the heading its login command sits under.
func (s SignIn) Action() string {
	if s == SignInAgain {
		return "Sign in again"
	}
	return "Sign in"
}

// Remedy is the one line a command prints for an account in this state: the action, then the exact
// login that fixes it.
func (s SignIn) Remedy(target string) string { return s.Action() + ": " + LoginCommand(target) }

// SignInError is an account a command could not use until it is signed in. Its message is the
// account's Remedy; Err keeps the failure that showed it.
type SignInError struct {
	Need   SignIn
	Target string // LoginTarget of the account
	Err    error
}

func (e *SignInError) Error() string { return e.Need.Remedy(e.Target) }
func (e *SignInError) Unwrap() error { return e.Err }

// DisplayTarget keeps credential diagnostics one-line and terminal-safe even if an account folder's
// name or a hand-written preset contains control characters.
func DisplayTarget(target string) string {
	for _, r := range target {
		if !unicode.IsPrint(r) {
			return strconv.QuoteToASCII(target)
		}
	}
	return target
}

// TargetErrorKind says which slot of the grammar a token broke, because each one is refused
// differently by the surface that owns the terminal: an empty token is a MISSING argument (whose
// usage line only the command knows), an unrecognized provider is named against the command that
// was typed, and everything else already knows its own headline.
type TargetErrorKind int

const (
	TargetInvalid         TargetErrorKind = iota // a syntax rule the token broke
	TargetEmpty                                  // no target at all
	TargetUnknownProvider                        // the provider slot names no registered agent
)

// TargetError is a rejected target as DATA — the headline, the constraint behind it, and the help
// page that explains the rule — so the CLI renders coop's one refusal block from it and this
// package keeps no presentation dependency (see .agent/kb/rules/internal-import-dag.md). A
// consumer that only logs an error gets the same facts on one line from Error().
type TargetError struct {
	Kind     TargetErrorKind
	Target   string // the token as typed, made display-safe
	Provider string // the provider slot, for TargetUnknownProvider
	Headline string // what was refused ("Invalid agent target \"claude:\"")
	Cause    string // the constraint, one sentence per line
	Help     string // the command path whose page explains this rule: "models", "login"
}

func (e *TargetError) Error() string {
	if e.Cause == "" {
		return e.Headline
	}
	return e.Headline + " — " + strings.Join(strings.Split(e.Cause, "\n"), " ")
}

// ParseTarget parses one target token, validating SYNTAX and that the provider is a
// registered agent. It does NOT check that the accounts exist (that needs the config's
// signed-in list — the caller validates against cfg.Profiles). A malformed token returns a
// *TargetError naming the fix; this is the single place every surface funnels through, so the
// diagnostics are identical everywhere.
func ParseTarget(s string) (Target, error) {
	raw := strings.TrimSpace(s)
	bad := func(headline, cause, help string) (Target, error) {
		return Target{}, &TargetError{Target: DisplayTarget(raw), Headline: headline, Cause: cause, Help: help}
	}
	invalid := func(cause string) (Target, error) {
		return bad(fmt.Sprintf("Invalid agent target %q", raw), cause, "models")
	}
	if raw == "" {
		return Target{}, &TargetError{Kind: TargetEmpty, Headline: "Missing agent target", Cause: "Name an agent, such as " + Names()[0] + ".", Help: "models"}
	}
	head, accountSlot, hasAt := strings.Cut(raw, "@")
	if strings.Contains(accountSlot, "@") {
		return invalid(`Use one "@" before the account name.`)
	}
	// Fast mode closes the model and effort, before the account (provider:model/effort+fast@a).
	head, fast := strings.CutSuffix(head, fastSuffix)
	if strings.Contains(head, "+") {
		return invalid(`Write fast mode as "+fast", after the model and effort.`)
	}
	// Effort binds to the model, before the account (provider:model/effort@account). A '/' in the
	// account slot is left to the account path-safety check below, which rejects it as an invalid
	// account — so `@work/high` and a traversal like `@../x` both get the account error.
	modelSpec, effort, hasSlash := strings.Cut(head, "/")
	provider, model, hasColon := strings.Cut(modelSpec, ":")
	provider = strings.TrimSpace(provider)
	// A server's name stands in the agent's place; the run is ServerProvider's on its account.
	server := ""
	if IsServer(provider) {
		server, provider = provider, ServerProvider
	}
	if !Valid(provider) {
		return Target{}, &TargetError{
			Kind:     TargetUnknownProvider,
			Target:   DisplayTarget(raw),
			Provider: DisplayTarget(provider),
			Headline: fmt.Sprintf("Unknown agent %q", raw),
			Cause:    "Choose " + list(Names(), "or") + ".",
			Help:     "models",
		}
	}
	// After the provider check, so a mistyped agent still gets its did-you-mean.
	if strings.Contains(effort, "/") {
		return invalid(`Use one "/" before the reasoning effort.`)
	}
	if hasColon {
		model = strings.TrimSpace(model)
		if model == "" {
			return invalid(`Add a model after ":" or remove the colon.`)
		}
		if strings.ContainsAny(model, ":@/ \t") {
			return invalid(`A model name cannot contain ":", "@", "/", or spaces.`)
		}
		// A preset.yaml or loop.yaml, which a box can write, names targets that banners print: a
		// model name must be plain text, not an escape sequence or a character that draws as nothing.
		if !utf8.ValidString(model) || strings.IndexFunc(model, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			return invalid("A model name cannot contain control or invisible characters.")
		}
	}
	effort = strings.TrimSpace(effort)
	if hasSlash {
		if effort == "" {
			return invalid(`Add a reasoning effort after "/" or remove the slash.`)
		}
		if !isEffortLevel(effort) {
			return invalid(`Write the reasoning effort in lowercase letters, such as "high".`)
		}
		a, _ := Get(provider) // registered: Valid(provider) held above
		if !SupportsEffort(a) {
			// The agent's own name title-cased, not DisplayName() — the refusal is about the
			// token the user typed ("grok"), not about the product behind it.
			return bad(strings.ToUpper(provider[:1])+provider[1:]+" does not support a reasoning-effort setting",
				fmt.Sprintf("Remove %q from %q.", "/"+effort, DisplayTarget(raw)), "models")
		}
		if err := ValidateEffort(a, model, effort); err != nil {
			cause := err.Error()
			return invalid(prose.Start(cause) + ".")
		}
	}
	if fast {
		a, _ := Get(provider) // registered: Valid(provider) held above
		if !SupportsFast(a) {
			return bad(strings.ToUpper(provider[:1])+provider[1:]+" has no fast mode",
				fmt.Sprintf("Remove %q from %q.", fastSuffix, DisplayTarget(raw)), "models")
		}
	}
	t := Target{Provider: provider, Model: model, Effort: effort, Fast: fast}
	if hasAt {
		for _, a := range strings.Split(accountSlot, ",") {
			a = strings.TrimSpace(a)
			if a == "" {
				return invalid(`Add an account after "@" or remove the at sign.`)
			}
			// An account becomes a profile DIRECTORY name, so it must be a single path-safe
			// segment — no separators or traversal, and no leading '-' (would look like a flag).
			if strings.ContainsAny(a, ":@/\\") || a == "." || a == ".." || strings.HasPrefix(a, "-") {
				return bad(fmt.Sprintf("Invalid account name %q", a),
					"Use one name, without \":\", \"@\", \"/\", or \"\\\".\nThe name cannot be \".\", \"..\", or start with \"-\".", "login")
			}
			t.Accounts = append(t.Accounts, a)
		}
	}
	if server != "" {
		accounts, missing := serverAccounts(server, t.Accounts)
		if missing != nil {
			return Target{}, missing
		}
		t.Accounts = accounts
	}
	return t, nil
}

// CheckModelSetting checks a COOP_<AGENT>_MODEL value, model[/effort], by the same rules as a
// target's model and effort slots, so a value a target would refuse never reaches the agent. It
// returns the target's own reason as whole sentences; config names the setting around it.
func CheckModelSetting(provider, spec string) error {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil
	}
	if strings.Contains(spec, "@") {
		return settingAdvice(`Write only model[/effort] here; choose an account in the target, after "@".`)
	}
	token := provider + ":" + spec
	if strings.HasPrefix(spec, "/") { // effort only: the agent's default model
		token = provider + spec
	}
	_, err := ParseTarget(token)
	var te *TargetError
	if !errors.As(err, &te) {
		return err
	}
	if strings.HasPrefix(te.Headline, "Invalid agent target") {
		return settingAdvice(te.Cause) // the headline would name a target nobody typed
	}
	return settingAdvice(te.Headline + ".\n" + te.Cause)
}

// settingAdvice is a refused setting's reason in whole sentences, as config prints it.
type settingAdvice string

func (a settingAdvice) Error() string { return string(a) }

// list punctuates a set the way a sentence does ("antigravity, claude, codex, or grok"). ui.List says
// the same thing for the surfaces that own the terminal; this package cannot import it.
func list(items []string, conj string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " " + conj + " " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", " + conj + " " + items[len(items)-1]
}

// isEffortLevel reports whether s is a syntactically valid reasoning-effort token: lowercase
// letters only (low/medium/high/xhigh/max/minimal, and whatever future levels an agent adds).
// Only an agent that would quietly drop an unknown level checks it against its own list
// (EffortSpec.Validate: Claude); the rest pass it straight to the agent, like a model id,
// so a new level works the day it ships.
func isEffortLevel(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}

// Account returns the target's single account — the first listed, or "" when none. It is the
// rung view: a rotation ladder expands a multi-account target into concrete one-account rungs
// (expandLadder), so rung consumers (the loop, ACP, applyPreset) read this instead of Accounts.
func (t Target) Account() string {
	if len(t.Accounts) == 0 {
		return ""
	}
	return t.Accounts[0]
}

// String renders a target back to its wire form (provider[:model][/effort][+fast][@a,b]) — for
// messages, config round-trips, and tests. A Target with only a provider is just the provider.
func (t Target) String() string {
	s := t.Provider
	if t.Model != "" {
		s += ":" + t.Model
	}
	if t.Effort != "" {
		s += "/" + t.Effort
	}
	if t.Fast {
		s += fastSuffix
	}
	if len(t.Accounts) > 0 {
		s += "@" + strings.Join(t.Accounts, ",")
	}
	return s
}

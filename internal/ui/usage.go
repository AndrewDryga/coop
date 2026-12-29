package ui

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf8"
)

// UsageError is coop's ONE shape for a command that could not proceed: a red headline naming
// exactly what was refused and the full command it was refused for, an optional six-space cause
// explaining the constraint, then aligned label rows pointing at the fix. Every parser builds one
// from DATA (the command path, the offending token, a usage line) instead of formatting its own
// sentence, so a new command gets the approved shape for free and no family drifts into its own
// layout. Rejected INPUT is the common case (see the constructors below); a RUNTIME failure a
// person reads the same way uses the same block through Failure.
//
// Callers return it like any error; Main renders it (see Render) and exits 2 for rejected input,
// or the status the command returned.
type UsageError struct {
	Headline string      // "Unknown command \"coop doctro\"" — what was refused, with the full command
	Cause    string      // optional reason, indented six spaces ("Choose claude, codex, …"); one sentence per line
	Choices  []string    // optional values that would settle it (the run IDs a prefix matched)
	Rows     [][2]string // label → command ("Did you mean:" → "coop doctor"), aligned on the label
	ExitCode int         // process exit code; 0 means the usual 2 for rejected input (CommandFailed sets 1)
}

// Error flattens the block to one line, for a log, a wrap, or a machine consumer that only ever
// sees an error string. The human at a terminal gets Render instead.
func (e *UsageError) Error() string {
	parts := []string{e.Headline}
	if e.Cause != "" {
		parts = append(parts, e.Cause)
	}
	parts = append(parts, e.Choices...)
	for _, r := range e.Rows {
		// A continuation's label is a layout marker, not words: the log line keeps its value only,
		// the way the block shows it under the row above.
		if r[0] == Continuation || r[0] == "" {
			parts = append(parts, r[1])
			continue
		}
		parts = append(parts, r[0]+" "+r[1])
	}
	return strings.Join(parts, " — ")
}

// Continuation is the label of a row that CONTINUES the row above it — a second spelling of the
// same usage. It renders under that row's value instead of at the label column, and never widens
// the label column. A row labeled "" is an ordinary action sentence at the label column.
const Continuation = "\x00continuation"

// Render is the exact approved block: a leading blank line, the red ✗ headline, a blank line, the
// six-space cause between blank lines when there is one, then the two-space rows whose commands
// all start past the widest label. Padding is computed on PLAIN text and color applied after, so
// a NO_COLOR or redirected run has the same columns with no escape sequences. A cause carrying
// newlines keeps every line at the same six spaces — the constraint and the fix it implies are one
// block, not a second paragraph. Every value is made safe here, in the one place they all pass: a
// cause can quote a file name or a runtime's error, and a box could have chosen either.
func (e *UsageError) Render(p Palette) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", p.Red("✗ "+safeText(e.Headline)))
	if e.Cause != "" {
		b.WriteString("\n")
		for _, line := range strings.Split(e.Cause, "\n") {
			fmt.Fprintf(&b, "      %s\n", safeText(line))
		}
	}
	// The values that would settle the refusal are the answer itself, not a
	// labeled action: they sit in their own two-space block above the rows.
	if len(e.Choices) > 0 {
		b.WriteString("\n")
		for _, choice := range e.Choices {
			fmt.Fprintf(&b, "  %s\n", safeText(choice))
		}
	}
	if len(e.Rows) > 0 {
		w := 0
		for _, r := range e.Rows {
			if r[0] == Continuation {
				continue // a continuation borrows the width above it
			}
			if n := len([]rune(r[0])); n > w {
				w = n
			}
		}
		b.WriteString("\n")
		for _, r := range e.Rows {
			switch r[0] {
			case Continuation:
				// A second spelling of the row above — it sits under that row's VALUE, so the two
				// read as one usage rather than as two unrelated instructions.
				fmt.Fprintf(&b, "  %s %s\n", strings.Repeat(" ", w), safeText(r[1]))
				continue
			case "":
				// A plain action sentence: it answers the headline on its own, so it sits at the
				// label column rather than pretending to continue a labeled row.
				b.WriteString("  " + safeText(r[1]) + "\n")
				continue
			}
			label := r[0] + strings.Repeat(" ", w-len([]rune(r[0])))
			fmt.Fprintf(&b, "  %s %s\n", label, safeText(r[1]))
		}
	}
	return b.String()
}

// PrintUsageError writes the block to stderr (stdout stays empty for a rejected command), colored
// only when stderr is a real terminal and NO_COLOR is unset.
func PrintUsageError(e *UsageError) { emit(e.Render(For(os.Stderr))) }

// HelpCommand is the focused help route for a command path — "coop models" → "coop help models",
// "coop tasks add" → "coop help tasks add", and bare "coop" → "coop help". Every family derives its
// Help: row from its own command instead of carrying a second registry of help routes.
func HelpCommand(command string) string {
	if command == "coop" {
		return "coop help"
	}
	return "coop help " + strings.TrimPrefix(command, "coop ")
}

// UnknownCommand refuses a command or subcommand coop doesn't have. rejected and suggestion are
// FULL commands including "coop" ("coop tasks watxh", "coop tasks watch"), because a bare token
// reads like a rejected shell command. With no usable suggestion it points at help instead —
// helpCommand is the nearest valid family's page ("coop help", "coop help tasks").
func UnknownCommand(rejected, suggestion, helpCommand string) *UsageError {
	e := &UsageError{Headline: fmt.Sprintf("Unknown command %q", rejected)}
	if suggestion != "" {
		e.Rows = [][2]string{{"Did you mean:", suggestion}}
		return e
	}
	e.Rows = [][2]string{{"See available commands:", helpCommand}}
	return e
}

// UnknownCommandPath is UnknownCommand for a rejected command path — path is the tokens after
// "coop" ("tasks", "watxh"), guess is the corrected LAST token when its family had a near miss,
// and asHelp forms the suggestion as a help route so a help request stays a help request. With no
// guess it points at the nearest valid family's page, which is the path without its last token.
// The caller computes guess (Nearest); the SHAPE is assembled only here.
func UnknownCommandPath(path []string, guess string, asHelp bool) *UsageError {
	prefix := "coop "
	if asHelp {
		prefix = "coop help "
	}
	family := strings.Join(path[:len(path)-1], " ")
	if family != "" {
		family += " "
	}
	suggestion := ""
	if guess != "" {
		suggestion = prefix + family + guess
	}
	return UnknownCommand("coop "+strings.Join(path, " "), suggestion, strings.TrimRight("coop help "+family, " "))
}

// UnknownOption refuses an option its owning command does not accept. suggestion, when the typo
// has an obvious correction, is the whole corrected command — never a bare flag.
func UnknownOption(option, command, suggestion string) *UsageError {
	e := &UsageError{Headline: fmt.Sprintf("Unknown option %q for %q", option, command)}
	if suggestion != "" {
		e.Rows = [][2]string{{"Did you mean:", suggestion}}
		return e
	}
	e.Rows = [][2]string{{"See available options:", HelpCommand(command)}}
	return e
}

// UnknownOptionNear is UnknownOption for a typo with an obvious correction. It offers the command the
// person typed with only that option replaced, so the suggestion can be run as written. A command
// line it cannot find the option on, as in a test calling a parser directly, falls back to the command
// and the flag; one too long or too odd to repeat points at help instead.
func UnknownOptionNear(option, command, guess string) *UsageError {
	suggestion, typed := correctedCommand(os.Args[1:], option, guess)
	if !typed {
		suggestion = command + " " + guess
	}
	return UnknownOption(option, command, suggestion)
}

// UnknownOptionAmong is UnknownOption for a command whose real options are valid: a near miss of
// one is corrected, so the suggestion can never name an option the command would refuse.
func UnknownOptionAmong(option, command string, valid []string) *UsageError {
	option, _, _ = strings.Cut(option, "=") // a value is not part of the name, and may be secret
	if guess, ok := Nearest(option, valid); ok {
		return UnknownOptionNear(option, command, guess)
	}
	return UnknownOption(option, command, "")
}

// correctedCommand rebuilds a command line with its first copy of option replaced by guess, keeping
// a value given as --opt=value. typed reports whether the option was on the line at all.
func correctedCommand(args []string, option, guess string) (command string, typed bool) {
	const longest = 200 // past this, a suggestion is a wall of the person's own text
	typed = slices.ContainsFunc(args, func(arg string) bool { return arg == option || strings.HasPrefix(arg, option+"=") })
	parts := []string{"coop"}
	replaced := false
	for _, arg := range args {
		switch {
		case replaced:
		case arg == option:
			arg, replaced = guess, true
		case strings.HasPrefix(arg, option+"="):
			arg, replaced = guess+strings.TrimPrefix(arg, option), true
		}
		quoted, ok := ShellWord(arg)
		if !ok {
			return "", typed
		}
		parts = append(parts, quoted)
	}
	command = strings.Join(parts, " ")
	if !typed || len(command) > longest {
		return "", typed
	}
	return command, true
}

// ShellLine is args as one line a person can paste to run the same command: each argument quoted for
// a shell. An argument with a control or invisible character has no such form. Escaped but unquoted it
// would still hand the shell the rest, such as `$(…)`, so it shows as <value> for the person to fill in.
func ShellLine(args []string) string {
	words := make([]string, len(args))
	for i, arg := range args {
		word, ok := ShellWord(arg)
		if !ok {
			word = "<value>"
		}
		words[i] = word
	}
	return strings.Join(words, " ")
}

// ShellWord quotes one argument for a shell. A control character has no form a person could paste.
func ShellWord(arg string) (string, bool) {
	if arg != "" && strings.IndexFunc(arg, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=@%+,", r))
	}) < 0 {
		return arg, true
	}
	if SafeInline(arg) != arg {
		return "", false
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'", true
}

// UnknownValue refuses a positional VALUE its command does not accept — an agent name, a preset,
// a credential attribute. noun names the slot ("agent"), so the headline reads like the option
// form. suggestion, when the value is a near miss, is the whole corrected command; otherwise cause
// names the values the slot does accept and the block points at the command's own page.
func UnknownValue(noun, value, command, cause, suggestion string) *UsageError {
	e := &UsageError{Headline: fmt.Sprintf("Unknown %s %q for %q", noun, value, command)}
	if suggestion != "" {
		e.Rows = [][2]string{{"Did you mean:", suggestion}}
		return e
	}
	e.Cause = cause
	e.Rows = [][2]string{{"Help:", HelpCommand(command)}}
	return e
}

// ConfirmationRequired refuses an unrecoverable deletion nothing could confirm: no terminal to ask
// at, and no --yes standing in for the answer (see DestroyGate). command is the deleting command,
// whose page documents --yes.
func ConfirmationRequired(command string) *UsageError {
	return &UsageError{
		Headline: "Confirmation required",
		Cause:    "Run this command in a terminal, or pass --yes to confirm deletion.",
		Rows:     [][2]string{{"Help:", HelpCommand(command)}},
	}
}

// FlagValue reads --flag value or --flag=value. A match consumes one or two arguments.
// A missing value, empty assignment or another flag in the value's place is an error.
func FlagValue(args []string, i int, flag string) (val string, consumed int, ok bool, err error) {
	if args[i] == flag {
		if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			return args[i+1], 2, true, nil
		}
	} else if v, found := strings.CutPrefix(args[i], flag+"="); !found {
		return "", 0, false, nil
	} else if v != "" {
		return v, 1, true, nil
	}
	return "", 0, true, fmt.Errorf("%s needs a value", flag)
}

// MissingOptionValue refuses a recognized option whose REQUIRED value is absent. It says Example,
// not "did you mean": nothing here proves which value was intended.
func MissingOptionValue(option, command, example string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Missing value for %q in %q", option, command),
		Rows:     [][2]string{{"Example:", example}, {"Help:", HelpCommand(command)}},
	}
}

// MissingRepeatableOptionValue refuses a REPEATABLE option given with no value. It carries the
// usage row the plain form does not need: that the option may be given more than once is part of
// how to fix this, and one example cannot show it.
func MissingRepeatableOptionValue(option, command, usage, example string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Missing value for %q in %q", option, command),
		Rows:     [][2]string{{"Usage:", usage}, {"Example:", example}, {"Help:", HelpCommand(command)}},
	}
}

// InvalidOptionValue refuses a supplied value the parser cannot accept. cause states the ACTUAL
// constraint ("Choose antigravity, claude, codex, or all.", "Use a whole number greater than 0.") —
// the accepted tokens or the failing bound, never a bare "invalid".
func InvalidOptionValue(value, option, command, cause, example string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Invalid value %q for %q in %q", value, option, command),
		Cause:    cause,
		Rows:     [][2]string{{"Example:", example}, {"Help:", HelpCommand(command)}},
	}
}

// MissingArgument refuses a command missing a REQUIRED positional. name is the human word for it
// ("title", "task ID"), not "positional argument"; usage is the command's own syntax line.
func MissingArgument(name, command, usage string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Missing %s for %q", name, command),
		Rows:     [][2]string{{"Usage:", usage}, {"Help:", HelpCommand(command)}},
	}
}

// UnexpectedArgument refuses the FIRST genuinely extra token — not a count, and not every
// argument supplied. It reuses MissingArgument's Usage:/Help: rows on purpose.
func UnexpectedArgument(arg, command, usage string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Unexpected argument %q for %q", arg, command),
		Rows:     [][2]string{{"Usage:", usage}, {"Help:", HelpCommand(command)}},
	}
}

// ExtraArgument refuses a token its command did not take, by the one rule every command shares: a
// token that starts with "-" is an option the command does not have (UnknownOptionAmong its
// options), and any other token is an argument with no place, shown with usage, the syntax line of
// the command's own help page.
func ExtraArgument(arg, command, usage string, options []string) *UsageError {
	if strings.HasPrefix(arg, "-") {
		return UnknownOptionAmong(arg, command, options)
	}
	return UnexpectedArgument(arg, command, usage)
}

// ConflictingOptions refuses two options that cannot be combined. The constraint is already in the
// headline, so the block shows only the focused help route — no usage block, and no guess about
// which side the user meant to drop.
func ConflictingOptions(first, second, command string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Cannot combine %q and %q in %q", first, second, command),
		Rows:     [][2]string{{"Help:", HelpCommand(command)}},
	}
}

// OptionNeedsAnother refuses an option that only works alongside another one.
func OptionNeedsAnother(option, needed, command string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Option %q needs %q in %q", option, needed, command),
		Rows:     [][2]string{{"Help:", HelpCommand(command)}},
	}
}

// RepeatedOption refuses a second copy of an option that takes only one value. Genuinely
// repeatable options (peers, subtasks, domains) must not route here.
func RepeatedOption(option, command string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Option %q can only be used once in %q", option, command),
		Rows:     [][2]string{{"Help:", HelpCommand(command)}},
	}
}

// StandaloneValue refuses a sentinel value ("all", "none") mixed into a list it must stand alone in.
func StandaloneValue(value, option, command string) *UsageError {
	return &UsageError{
		Headline: fmt.Sprintf("Value %q must be used alone for %q in %q", value, option, command),
		Rows:     [][2]string{{"Help:", HelpCommand(command)}},
	}
}

// CommandFailed is a RUNTIME failure the command RETURNS, drawn in the same block as a rejected
// input: the red headline, the bounded cause six spaces in, and the labeled route to the page that
// explains it. Rejected input and a command that could not do its job are different kinds of wrong,
// but a person reads them the same way, so they share one shape instead of drifting into two — they
// part only at the exit code, which stays 1 here because nothing about the input was wrong. cause is
// the ACTUAL bounded reason — a validator's message, a runtime's error — never a guessed diagnosis;
// rows are the command's own follow-up (`Help:` → its page), empty when there is nothing useful to
// say. Use ui.Failure instead when the failure must print as it happens (a loop mid-run) rather than
// end the command.
func CommandFailed(headline, cause string, rows ...[2]string) *UsageError {
	return &UsageError{Headline: headline, Cause: cause, Rows: rows, ExitCode: 1}
}

// Nearest suggests the candidate closest to a mistyped word. The allowed edit distance scales with
// input length so short words don't attract noise: 1-2 runes get no suggestion (fuzzy matches on
// `ls`/`go`/`cp` are mostly noise), 3 runes match only at distance 1 (`lop`→loop, `lss`→ls — a
// single slip of the most-typed verbs), and 4+ runes match within 2. This is what catches a
// distance-1 typo of `ls` before `coop fork lss` silently clones a stray fork.
func Nearest(input string, candidates []string) (string, bool) {
	n := len([]rune(input))
	if n < 3 {
		return "", false
	}
	maxDist := 2
	if n == 3 {
		maxDist = 1
	}
	best, bestDist := "", -1
	for _, c := range candidates {
		if d := levenshtein(input, c); bestDist < 0 || d < bestDist {
			best, bestDist = c, d
		}
	}
	if bestDist >= 0 && bestDist <= maxDist {
		return best, true
	}
	return "", false
}

// levenshtein returns the edit distance between a and b, for "did you mean" suggestions.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

// PadRight right-pads s to w columns counted in RUNES — unlike fmt's %-Ns, which counts bytes and
// so mis-pads a value carrying a multibyte glyph (e.g. a truncated name's "…").
func PadRight(s string, w int) string {
	if n := utf8.RuneCountInString(s); n < w {
		return s + strings.Repeat(" ", w-n)
	}
	return s
}

// UnknownSubcommand refuses a verb a command family does not have, correcting a near miss from
// that family's OWN verb list and otherwise pointing at the family's help.
func UnknownSubcommand(family, verb string, valid []string) error {
	guess, _ := Nearest(verb, valid)
	return UnknownCommandPath([]string{family, verb}, guess, false)
}

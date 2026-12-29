package cli

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/eval"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// coop completion bash|zsh prints a static script that defers every dynamic value to `coop __complete`
// (a hidden command), so the completion surface never becomes a fourth hand-synced copy of the
// commands/verbs — it reads them from the same code the dispatch and help do. All candidate lookups
// are local filesystem reads (fork dirs, task ids, credential profiles); nothing hits a container.

const bashCompletion = `# co:op Bash completion.
# Candidate lookup is best-effort; a failed lookup must not block the shell.
# Generate: coop completion bash > ~/.config/coop/completion.bash
# Source this file from ~/.bashrc.
_coop() {
  local candidate word prefix='' i last
  local -a words=()
  # Bash 4+ splits a target's colon and @ into words of their own; Bash 3.2 keeps them joined.
  for ((i=1; i<=COMP_CWORD; i++)); do
    word=${COMP_WORDS[i]}
    last=$((${#words[@]}-1))
    if ((last >= 0)) && [[ $word == : || $word == @ || ${COMP_WORDS[i-1]} == : || ${COMP_WORDS[i-1]} == @ ]]; then
      words[last]+=$word
    else
      words+=("$word")
    fi
  done
  word=${words[${#words[@]}-1]:-}
  if [[ ${COMP_WORDBREAKS:-} == *:* && $word == *:* ]]; then
    prefix=${word%:*}:
  fi
  # An account follows the last @, and Readline keeps the @ in the text it replaces.
  if [[ ${COMP_WORDBREAKS:-} == *@* && $word == *@* ]]; then
    prefix=${word%@*}
  fi
  COMPREPLY=()
  while IFS= read -r candidate; do
    # Readline replaces only the suffix after the last word-breaking colon.
    COMPREPLY+=("${candidate#"$prefix"}")
  done < <(coop __complete "${words[@]}" 2>/dev/null)
}
complete -o default -F _coop coop
`

const zshCompletion = `#compdef coop
# co:op Zsh integration.
# Generate: coop completion zsh > ~/.config/coop/completion.zsh
# Source this file after compinit in ~/.zshrc.
_coop() {
  local -a cands shown
  local line listed
  # A line is a candidate, or a candidate, a tab and the text to list for it: a task id and its title.
  for line in ${(f)"$(coop __complete-zsh "${(@)words[2,$CURRENT]}" 2>/dev/null)"}; do
    cands+=("${line%%$'\t'*}")
    shown+=("${line#*$'\t'}")
    [[ $line == *$'\t'* ]] && listed=-l
  done
  # coop has matched the word already, by any part of a task id too: -U keeps zsh from filtering again.
  compadd -U $listed -d shown -- $cands
  # Several part matches share less than the word: keep the word, not cut it short. Only the
  # unambiguous insert is dropped, so the next Tab starts menu completion or menu select as usual.
  if (( compstate[nmatches] > 1 )) && [[ $compstate[unambiguous] != "${words[CURRENT]}"* ]]; then
    case $compstate[insert] in
      unambiguous|automenu-unambiguous) compstate[insert]= ;;
    esac
  fi
}
alias coop='nocorrect coop'
# Autoloaded from fpath as _coop, as Homebrew installs it, this file is the first call itself.
if [[ ${funcstack[1]-} == _coop ]]; then
  _coop "$@"
else
  compdef _coop coop
fi
`

// cmdCompletion prints the static completion script for a shell.
func cmdCompletion(args []string) (int, error) {
	const command, usage = "coop completion", "coop completion <bash|zsh>"
	for i, arg := range args {
		if i > 0 || strings.HasPrefix(arg, "-") {
			return 2, extraArgErr(arg, command, usage, nil)
		}
	}
	if len(args) == 0 {
		return 2, ui.MissingArgument("shell", command, usage)
	}
	switch args[0] {
	case "bash":
		fmt.Print(bashCompletion)
	case "zsh":
		fmt.Print(zshCompletion)
	default:
		return 2, ui.InvalidOptionValue(args[0], "shell", command, "Choose bash or zsh.", "coop completion zsh")
	}
	return 0, nil
}

// cmdComplete is the hidden `coop __complete <words...>` the shell scripts call: words are the tokens
// after `coop` up to and including the (possibly empty) word being completed. It prints the candidates
// whose prefix matches that last word, one per line, or when none does, the ones that hold it in any
// letter case: a task id starts with its date, and the task commands take any part of it.
// Best-effort — any lookup error just yields fewer candidates (exit 0), so a broken completion never
// blocks the shell. The zsh script calls `coop __complete-zsh` (titled) instead: it follows a task id
// with a tab and the line zsh lists for it, the id and its title; the Bash script's output is unchanged.
func (a *app) cmdComplete(words []string, titled bool) (int, error) {
	cur := ""
	prev := words
	if len(words) > 0 {
		cur = words[len(words)-1]
		prev = words[:len(words)-1]
	}
	matches := completionMatches(a.completionCandidatesFor(prev, cur), cur)
	width := 0
	for _, c := range matches {
		if a.completionTitles[c] != "" {
			width = max(width, len(c))
		}
	}
	for _, c := range matches {
		if title := a.completionTitles[c]; titled && title != "" {
			fmt.Printf("%s\t%-*s  -- %s\n", c, width, c, title)
		} else {
			fmt.Println(c)
		}
	}
	return 0, nil
}

// completionTitleRunes is the longest title zsh lists beside an id, "…" included.
const completionTitleRunes = 80

// noteCompletionTitle keeps a task's title for zsh to list beside its id. A title that only repeats
// the id (an archived task is not read) adds nothing. Tabs and line breaks would split the line
// protocol, so every control character becomes a space; zsh lists the text as given, unexpanded.
// Format characters (a right-to-left override, a zero-width space) are dropped so the listed line
// reads as it is, and a long title is cut to completionTitleRunes so each one fits a line.
func (a *app) noteCompletionTitle(it tasks.Item) {
	title := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, it.Title)
	title = strings.Join(strings.FieldsFunc(title, unicode.IsControl), " ")
	if title == "" || title == it.ID {
		return
	}
	if runes := []rune(title); len(runes) > completionTitleRunes {
		title = strings.TrimSpace(string(runes[:completionTitleRunes-1])) + "…"
	}
	if a.completionTitles == nil {
		a.completionTitles = map[string]string{}
	}
	a.completionTitles[it.ID] = title
}

// completionMatches are the candidates that start with cur, else the ones that hold it.
func completionMatches(cands []string, cur string) []string {
	prefixed := slices.DeleteFunc(slices.Clone(cands), func(c string) bool { return !strings.HasPrefix(c, cur) })
	if len(prefixed) > 0 || cur == "" {
		return prefixed
	}
	part := strings.ToLower(cur)
	return slices.DeleteFunc(cands, func(c string) bool { return !strings.Contains(strings.ToLower(c), part) })
}

// completionCandidatesFor returns candidates for prev (the already-complete words after `coop`)
// and cur (the word currently being edited). Keeping cur here lets target completion stay useful
// without dumping every model/effort/account combination into an empty completion menu.
func (a *app) completionCandidatesFor(prev []string, cur string) []string {
	if len(prev) == 0 { // completing the command itself
		return appendCompletionCandidates(topLevelCommands, a.targetCandidates(cur, false, true), a.presetCandidates())
	}
	switch prev[0] {
	case "usage":
		if len(prev) == 1 {
			var values []string
			for _, name := range agents.Names() {
				values = append(values, name)
				accounts, _ := box.EffectiveProfiles(a.cfg, name) // shell completion is deliberately best-effort
				for _, account := range accounts {
					values = append(values, name+"@"+account)
				}
			}
			return values
		}
	case "build":
		if len(prev) == 1 {
			return []string{"--egress", approvedOnly}
		}
		if len(prev) == 2 && prev[1] == "--egress" {
			return []string{"filtered", "open", "offline"}
		}
	case "fork":
		if len(prev) == 1 { // a verb, or a fork to re-enter
			repo, _ := box.ResolveRepo(a.cfg.RepoOverride)
			names, _ := forkspace.Names(repo) // shell completion is deliberately best-effort
			return append(forkspace.VerbList(), names...)
		}
		if len(prev) == 2 && forkVerbList2(prev[1]) { // coop fork <verb> <name> — an existing fork
			repo, _ := box.ResolveRepo(a.cfg.RepoOverride)
			names, _ := forkspace.Names(repo) // shell completion is deliberately best-effort
			if prev[1] == "rm" {
				// rm also finishes what coop fork ls shows as partly removed.
				names = append(names, forkspace.PartlyRemovedNames(repo)...)
				slices.Sort(names)
			}
			return names
		}
		if len(prev) == 2 && forkspace.Reserved(prev[1]) {
			return nil
		}
		if len(prev) == 2 { // coop fork <name> <target|preset>
			return appendCompletionCandidates(a.targetCandidates(cur, true, true), a.presetCandidates(), []string{"acp", "--loop", "--isolated"})
		}
		if len(prev) == 3 && prev[2] == "acp" { // coop fork <name> acp [<target>]
			return appendCompletionCandidates(a.targetCandidates(cur, true, true), acpOptions)
		}
		if len(prev) > 3 && prev[2] == "acp" && prev[len(prev)-1] == "--peer" {
			return a.targetCandidates(cur, true, false)
		}
		if len(prev) > 3 && prev[2] == "acp" && prev[len(prev)-1] == "--label" {
			return nil // the label is the person's own words
		}
		if len(prev) >= 4 && prev[2] == "acp" {
			return appendCompletionCandidates(acpOptions)
		}
		if len(prev) >= 3 && prev[1] == "logs" { // coop fork logs [<name>] [--follow] [--task <id>]
			return a.logsCandidates(prev[2:], true)
		}
		if len(prev) >= 3 {
			fa, err := parseForkCreate(prev[1:])
			if err != nil {
				return nil
			}
			var flags []string
			if !fa.isolated {
				flags = []string{"--isolated"}
			}
			if !fa.agentSet && fa.preset == "" {
				return appendCompletionCandidates(a.targetCandidates(cur, true, true), a.presetCandidates(), flags, []string{"--loop"})
			}
			return flags
		}
	case "tasks":
		if len(prev) == 1 {
			return tasks.TasksVerbs
		}
		if states, ok := taskIDStates[prev[1]]; ok && len(prev) == 2 {
			return a.taskIDs(states...)
		}
	case "backlog":
		if len(prev) == 1 {
			return tasks.BacklogVerbs
		}
		if len(prev) == 2 && (prev[1] == "rm" || prev[1] == "promote") {
			return a.backlogIDs()
		}
	case "loop":
		if len(prev) == 1 {
			return appendCompletionCandidates(
				[]string{"logs", "stop"},
				a.targetCandidates(cur, true, true),
				a.presetCandidates(),
				loopOptions,
			) // `coop loop [<target|preset>]`, `coop loop logs`, `coop loop stop`
		}
		if prev[1] == "logs" {
			return a.logsCandidates(prev[2:], false)
		}
		if prev[1] == "stop" {
			return nil
		}
		if len(prev) > 1 && prev[len(prev)-1] == "--max-tasks" {
			return []string{"1", "2", "3", "5"}
		}
		if len(prev) > 1 && prev[len(prev)-1] == "--task" { // a loop works Todo and In progress only
			return a.taskIDs(tasks.StateTodo, tasks.StateInProgress)
		}
		if len(prev) > 1 && prev[len(prev)-1] == "--peer" {
			return a.targetCandidates(cur, true, false)
		}
		if len(prev) > 1 && prev[len(prev)-1] == "--egress" {
			return []string{"filtered", "open", "offline"}
		}
		if len(prev) > 1 {
			return appendCompletionCandidates(loopOptions)
		}
	case "stop":
		return appendCompletionCandidates(a.runningBoxIDs(), []string{"--kill", "--json"})
	case "acp":
		if len(prev) == 1 {
			return appendCompletionCandidates(a.targetCandidates(cur, true, true), a.presetCandidates(), acpOptions)
		}
		if len(prev) > 1 && prev[len(prev)-1] == "--peer" {
			return a.targetCandidates(cur, true, false)
		}
		if len(prev) > 1 && prev[len(prev)-1] == "--egress" {
			return []string{"filtered", "open", "offline"}
		}
		if len(prev) > 1 && prev[len(prev)-1] == "--label" {
			return nil // the label is the person's own words
		}
		if len(prev) > 1 {
			return appendCompletionCandidates(acpOptions)
		}
	case "run", "shell":
		if prev[0] == "shell" {
			checkouts := []string{"--list-checkouts", "--publish-checkout", "--discard-checkout"}
			if len(prev) == 1 {
				return appendCompletionCandidates(runOptions, checkouts)
			}
			if slices.Contains(checkouts, prev[1]) {
				if prev[1] == "--discard-checkout" && len(prev) == 3 {
					return []string{"--yes", "-y"}
				}
				return nil
			}
		}
		if prev[len(prev)-1] == "--egress" {
			return []string{"filtered", "open", "offline"}
		}
		if !slices.Contains(prev, "--") {
			return appendCompletionCandidates(runOptions)
		}
	case "update":
		if len(prev) == 1 {
			return appendCompletionCandidates(updateOptions)
		}
	case "approve":
		if !slices.Contains(approveValueOptions, prev[len(prev)-1]) {
			return slices.Clone(approveOptions)
		}
	case "setup":
		if len(prev) == 1 {
			return setupCommands
		}
		return nil
	case "lfs":
		if len(prev) == 1 {
			return append([]string{"--json"}, lfsCommands...)
		}
		return nil
	case "secrets":
		if len(prev) == 1 {
			return secretsCommands
		}
		if len(prev) == 2 && (prev[1] == "rm" || prev[1] == "use") {
			return box.SecretNames(a.cfg)
		}
		if len(prev) == 3 && prev[1] == "rm" {
			return []string{"--all", "--yes"}
		}
		if len(prev) == 2 && prev[1] == "ls" {
			return []string{"--json"}
		}
		return nil
	case "mcp":
		switch {
		case len(prev) == 1:
			return mcpCommands
		case prev[1] == "ls" && len(prev) == 2:
			return []string{"--json"}
		case prev[1] == "projects" && len(prev) == 2:
			names, _ := mcp.ServerNames(a.cfg.MCPFile)
			return names
		case prev[1] == "projects" && len(prev) == 3:
			return []string{"--all", "--none"}
		}
		return nil
	case "net":
		if len(prev) == 1 {
			return netCommands
		}
		if len(prev) == 2 && (prev[1] == "inspect" || prev[1] == "watch" || prev[1] == "export" || prev[1] == "recover") {
			return a.netRunIDs()
		}
		if len(prev) > 1 && prev[len(prev)-1] == "--run" {
			return a.netRunIDs()
		}
		switch prev[1] {
		case "settings":
			if len(prev) == 2 {
				return []string{"--json", "--apply"}
			}
			if prev[2] == "--apply" && len(prev) < 4 {
				return nil
			}
			if prev[len(prev)-1] == "--json" || len(prev) == 4 && prev[2] == "--apply" {
				return []string{"filtered", "open", "offline"}
			}
			return []string{"on", "off"}
		case "runs":
			return []string{"--all", "--all-projects", "--json"}
		case "inspect", "watch":
			return []string{"--json"}
		case "export":
			return []string{"--include-addresses"}
		case "check":
			return appendCompletionCandidates(netDiagnosticFlags)
		case "blocked":
			return []string{"--run", "--json"}
		}
	case "eval":
		if len(prev) == 1 {
			return evalCommands
		}
		if (prev[1] == "inspect" && len(prev) == 2) || (prev[1] == "compare" && len(prev) <= 3) {
			root, err := evalStateRoot()
			if err != nil {
				return nil
			}
			ids, _ := eval.ListRuns(root)
			return ids
		}
		if prev[1] == "run" {
			return a.evalRunCandidates(prev[2:], cur)
		}
		if prev[1] == "runs" && len(prev) == 2 {
			return []string{"--all"}
		}
	case "credentials":
		if len(prev) == 1 {
			return agents.Names()
		}
		if len(prev) > 3 {
			return nil
		}
		if _, ok := agents.Get(prev[1]); !ok {
			return nil
		}
		accounts, _ := box.EffectiveProfiles(a.cfg, prev[1]) // shell completion is deliberately best-effort
		if len(prev) == 2 {
			return accounts
		}
		if slices.Contains(accounts, prev[2]) {
			return []string{"default", "rm", "export", "import"}
		}
		return []string{"import"}
	case "login":
		if len(prev) == 1 {
			return append(agents.Names(), agents.CodexOpenRouter, agents.ServerLocal)
		}
		// Only a server's sign-in has an option, and its value is typed.
		if name, _, _ := strings.Cut(prev[1], "@"); agents.Valid(name) || prev[len(prev)-1] == "--model" {
			return nil
		}
		return serverLoginOptions
	case "models":
		if len(prev) == 1 {
			return appendCompletionCandidates(agents.Names(), modelsOptions)
		}
		return modelsOptions
	case "completion":
		if len(prev) == 1 {
			return []string{"bash", "zsh"}
		}
	case "presets":
		if len(prev) == 1 {
			return appendCompletionCandidates([]string{"init", "--json"}, a.presetCandidates())
		}
	case "sessions":
		if len(prev) == 1 {
			return sessionCommands
		}
		if prev[1] == "inspect" && prev[len(prev)-1] == "--section" {
			return inspectSections
		}
		if prev[1] == "fleet" && len(prev) == 2 {
			return fleetCommands
		}
		return sessionFlags[prev[1]]
	}
	return nil
}

func (a *app) evalRunCandidates(args []string, cur string) []string {
	positionals := 0
	used := map[string]bool{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "--") {
			used[arg] = true
			if arg != "--dry-run" {
				if i+1 == len(args) {
					return nil // the shell can complete a path; never offer models as flag values
				}
				i++
			}
		} else {
			positionals++
		}
	}
	var out []string
	if positionals == 0 {
		for _, s := range eval.Starters() {
			out = append(out, s.ID)
		}
	} else {
		out = appendCompletionCandidates(a.targetCandidates(cur, true, true), a.presetCandidates())
	}
	for _, flag := range evalRunOptions {
		if !used[flag] {
			out = append(out, flag)
		}
	}
	return out
}

var effortCompletionLevels = []string{"low", "medium", "high", "xhigh", "max"}

// targetCandidates returns provider targets in the CLI's one target grammar. Model ids come from
// the existing live cache/static menu; account variants are only expanded once the user types '@'
// so the initial menu stays readable. Effort variants are likewise shown only after '/'.
func (a *app) targetCandidates(cur string, includeModels, includeAccounts bool) []string {
	wantModels := includeModels || strings.Contains(cur, ":") || strings.Contains(cur, "/")
	wantEffort := strings.Contains(cur, "/")
	wantAccounts := includeAccounts && strings.Contains(cur, "@")
	var out []string
	seen := make(map[string]bool)
	add := func(value string) {
		if value != "" && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		add(name)
		var profiles []string
		if wantAccounts {
			profiles, _ = box.EffectiveProfiles(a.cfg, name) // shell completion is deliberately best-effort
			for _, profile := range profiles {
				add(name + "@" + profile)
			}
		}
		if !wantModels {
			continue
		}
		models, _ := a.agentModels(name, ag)
		for _, model := range models {
			base := name + ":" + model
			add(base)
			if wantAccounts {
				for _, profile := range profiles {
					add(base + "@" + profile)
				}
			}
			if !wantEffort || !agents.SupportsEffort(ag) {
				continue
			}
			for _, level := range effortCompletionLevels {
				if agents.ValidateEffort(ag, model, level) != nil {
					continue
				}
				effort := base + "/" + level
				add(effort)
				if wantAccounts {
					for _, profile := range profiles {
						add(effort + "@" + profile)
					}
				}
			}
		}
		if wantEffort && agents.SupportsEffort(ag) {
			for _, level := range effortCompletionLevels {
				if agents.ValidateEffort(ag, "", level) != nil {
					continue
				}
				effort := name + "/" + level
				add(effort)
				if wantAccounts {
					for _, profile := range profiles {
						add(effort + "@" + profile)
					}
				}
			}
		}
	}
	return out
}

// presetCandidates lists names from this repo and the global preset directory.
// Broken presets remain visible so completion never hides repairable config.
func (a *app) presetCandidates() []string {
	repo, _ := box.ResolveRepo(a.cfg.RepoOverride)
	return preset.List(repo, a.cfg.GlobalPresetsDir())
}

func appendCompletionCandidates(groups ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, group := range groups {
		for _, candidate := range group {
			if candidate != "" && !seen[candidate] {
				seen[candidate] = true
				out = append(out, candidate)
			}
		}
	}
	return out
}

// forkVerbList2 reports whether v is a fork subcommand that takes a fork name (rm/merge/stop/…), so
// `coop fork <v> <TAB>` offers existing forks.
func forkVerbList2(v string) bool {
	switch v {
	case "rm", "merge", "stop", "logs", "review", "rework", "open", "path":
		return true
	}
	return false
}

// taskIDStates are the tasks subcommands that take a task id, each with the states it takes a task
// in, so `coop tasks <verb> <TAB>` offers only the tasks it can act on; none means every task. done
// closes a todo task nobody wrote and finishes a close that stopped partway; a blocked task needs
// its answer first. block moves a done task back and asks a blocked one a new question.
var taskIDStates = map[string][]string{
	"claim":   {tasks.StateTodo, tasks.StateInProgress},
	"resume":  {tasks.StateTodo, tasks.StateInProgress},
	"release": {tasks.StateTodo, tasks.StateInProgress},
	"park":    {tasks.StateTodo, tasks.StateBlocked},
	"lease":   {tasks.StateInProgress},
	"done":    {tasks.StateTodo, tasks.StateInProgress, tasks.StateDone},
	"block":   nil,
	"unblock": {tasks.StateBlocked},
	"reopen":  {tasks.StateDone},
	"edit":    nil,
	"path":    nil,
	"rm":      nil,
}

// netRunIDs completes a run id from this project's recorded runs, newest first.
// Best-effort like every other candidate lookup: a host with no evidence root
// simply completes nothing.
func (a *app) netRunIDs() []string {
	page, err := netExecutions()
	if err != nil {
		return nil
	}
	runs := page.Executions
	if repo, err := netProject(a.cfg.RepoOverride); err == nil {
		if scoped := netFilterProject(runs, netResolvedPath(repo)); len(scoped) > 0 {
			runs = scoped
		}
	}
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
	}
	return ids
}

// logsCandidates completes coop loop logs, or coop fork logs when fork, after the words given: task
// ids after --task, else the options not given yet and, for a fork, the fork names until one is.
func (a *app) logsCandidates(given []string, fork bool) []string {
	if len(given) > 0 && given[len(given)-1] == "--task" {
		return a.taskIDs()
	}
	used, named := map[string]bool{}, !fork
	for i, word := range given {
		switch {
		case word == "-f" || word == "--follow":
			used["--follow"] = true
		case word == "--task" || strings.HasPrefix(word, "--task="):
			used["--task"] = true
		case !strings.HasPrefix(word, "-") && (i == 0 || given[i-1] != "--task"):
			named = true
		}
	}
	var candidates []string
	if !named {
		repo, _ := box.ResolveRepo(a.cfg.RepoOverride)
		candidates, _ = forkspace.Names(repo) // shell completion is deliberately best-effort
	}
	for _, option := range []string{"--follow", "--task"} {
		if !used[option] {
			candidates = append(candidates, option)
		}
	}
	return candidates
}

// taskIDs lists the task ids across the configured queue(s) — local reads, for `__complete` —
// limited to the given states when any are named.
func (a *app) taskIDs(states ...string) []string {
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return nil
	}
	queues, err := a.queueRoots(repo)
	if err != nil {
		return nil
	}
	var ids []string
	for _, queue := range queues {
		items, err := tasks.ReadOpenTaskTree(queue)
		if err != nil {
			continue // a queue that cannot be read hides only its own tasks
		}
		for _, it := range items {
			if len(states) == 0 || slices.Contains(states, it.State) {
				ids = append(ids, it.ID)
				a.noteCompletionTitle(it)
			}
		}
	}
	return ids
}

// runningBoxIDs lists the ids of this project's running boxes, for `coop stop <TAB>` completion.
func (a *app) runningBoxIDs() []string {
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return nil
	}
	observations, _ := forkspace.Executions(repo)
	var ids []string
	for _, observation := range observations {
		if observation.Running {
			ids = append(ids, observation.Record.ID)
		}
	}
	return ids
}

// backlogIDs lists the backlog item ids across the configured queue(s) — local reads, for
// `coop backlog rm|promote <TAB>` completion.
func (a *app) backlogIDs() []string {
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return nil
	}
	queues, err := a.queueRoots(repo)
	if err != nil {
		return nil
	}
	var ids []string
	for _, queue := range queues {
		items, err := tasks.ReadBacklog(queue)
		if err != nil {
			continue // a queue that cannot be read hides only its own tasks
		}
		for _, it := range items {
			ids = append(ids, it.ID)
			a.noteCompletionTitle(it)
		}
	}
	return ids
}

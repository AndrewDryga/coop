package hostsurface

import (
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strings"
)

// The project files Claude Code on the host loads or runs without a deliberate command. A box
// reads them and never changes them (internal/box); a change reaches the host through coop approve.
const (
	ClaudeDir      = ".claude"
	ClaudeHooksDir = "hooks"
	// ClaudeMCPFile lists the MCP servers of the project. Claude Code starts a server once the
	// person approved its name, so a changed command under an approved name runs unasked.
	ClaudeMCPFile = ".mcp.json"
)

// ClaudeSettingsFiles are the two project settings files in ClaudeDir. Each can list hooks, a status
// line and credential helpers, all of which are commands Claude Code runs as the person.
var ClaudeSettingsFiles = []string{"settings.json", "settings.local.json"}

const (
	claudeSettingsTrigger = "Claude Code runs its hooks when a session starts or uses a tool in this project."
	claudeHookTrigger     = "Claude Code runs it when a hook in this project's settings names it."
	claudeMCPTrigger      = "Claude Code starts its servers when a session starts in this project."
)

// ClaudeHostFile reports whether the project-relative path is a Claude Code settings file, a file
// in its hooks folder or the project's MCP server list, at the project's root, and what runs it.
// Like Classify it judges the path's Key, so every spelling a Mac's disk opens as that file counts.
func ClaudeHostFile(rel string) (trigger string, ok bool) {
	parts := strings.Split(Key(strings.ReplaceAll(rel, "\\", "/")), "/")
	switch {
	case len(parts) == 1 && parts[0] == ClaudeMCPFile:
		return claudeMCPTrigger, true
	case len(parts) < 2 || parts[0] != ClaudeDir:
		return "", false
	case len(parts) == 2 && slices.Contains(ClaudeSettingsFiles, parts[1]):
		return claudeSettingsTrigger, true
	case len(parts) > 2 && parts[1] == ClaudeHooksDir:
		return claudeHookTrigger, true
	}
	return "", false
}

// HookTargetTrigger is the trigger text of a file outside the hooks folders that a command in a
// Claude Code or Codex settings file or the MCP server list names.
const HookTargetTrigger = "Claude Code or Codex runs it: a command in this project's settings or MCP server list names it."

const (
	maxHookTargets       = 64
	maxUnreadCommands    = 16
	maxSettingsDepth     = 32
	maxHookCommandLength = 4096
	maxCommandNesting    = 3 // bash -c 'bash -c ...'
	maxMCPArguments      = 64
	unreadCommandShown   = 120
)

// claudeCommandKeys are the settings keys whose string value is a command line Claude Code runs:
// a hook's or the status line's "command", and the credential helpers.
var claudeCommandKeys = []string{"command", "apiKeyHelper", "awsAuthRefresh", "awsCredentialExport", "otelHeadersHelper"}

// ClaudeCommands is what the commands in a Claude Code settings document run from the project.
type ClaudeCommands struct {
	// Targets are the files the commands name: a path relative to the project when the command
	// spells it with $CLAUDE_PROJECT_DIR, ./ or no leading slash, and absolute otherwise; the
	// caller decides whether an absolute one is inside the project.
	Targets []string
	// Unread are the commands that could not be read to the end, each shortened: a part of the
	// command runs something this parser cannot name. What it did read is in Targets.
	Unread []string
	// Runners are the rows of Unread that are there only because a package runner runs a tool
	// or a package script by name (npx some-server, uv run tool, bun run lint). Notes leaves one
	// out when it names no file of the project.
	Runners []RunnerCommand
	// Unparsed is a settings file whose text this reader could not parse, so nothing in it was read.
	Unparsed bool
}

// RunnerCommand is a command that a package runner makes unread, and the project-relative names
// among its words that may be files: the script of bun run or uv run, and the tool's arguments.
type RunnerCommand struct {
	Command string
	Names   []string
}

// Notes is the unread commands worth telling a person about. A package runner fetches its tool or
// finds it in a folder the package manager rebuilds, so a command that is unread only for that
// names no file to protect, and is left out, unless a word of it is a file of the project: exists
// reports whether a project-relative path is one. bun run index runs index.ts, so a name is also
// tried with each script suffix.
func (c ClaudeCommands) Notes(exists func(rel string) bool) []string {
	var notes []string
	for _, command := range c.Unread {
		at := slices.IndexFunc(c.Runners, func(runner RunnerCommand) bool { return runner.Command == command })
		if at < 0 || slices.ContainsFunc(c.Runners[at].Names, func(name string) bool {
			return exists(name) || slices.ContainsFunc(scriptSuffixes, func(suffix string) bool { return exists(name + suffix) })
		}) {
			notes = append(notes, command)
		}
	}
	return notes
}

// ReadClaudeCommands reads every command in a settings document. For each simple command on a
// line (split at && || ; | & and line breaks) it names the program when that is a path, the script
// an interpreter or a runner is given (bash x.sh, node tools/hook.js, npx tsx x.ts, uv run x.py),
// and a file read with . or source. cd with a literal folder moves the paths that follow. Only
// literal paths count. One level only: what a named file itself runs is not followed. Settings that
// do not parse as JSON name nothing, as Claude Code runs nothing from them.
func ReadClaudeCommands(settings []byte) ClaudeCommands {
	return readClaudeCommands(settings, ".")
}

func readClaudeCommands(settings []byte, project string) ClaudeCommands {
	var doc any
	if json.Unmarshal(settings, &doc) != nil {
		return ClaudeCommands{}
	}
	r := &commandReader{project: project, targets: map[string]bool{}}
	r.document(doc, claudeCommandKeys)
	return r.commands()
}

// document reads the command line under each of keys, at any depth of a settings document.
func (r *commandReader) document(doc any, keys []string) {
	var walk func(value any, depth int)
	walk = func(value any, depth int) {
		if depth > maxSettingsDepth {
			r.unread("settings nested deeper than co:op reads")
			return
		}
		switch value := value.(type) {
		case []any:
			for _, item := range value {
				walk(item, depth+1)
			}
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(value)) {
				if command, ok := value[key].(string); ok && slices.Contains(keys, key) {
					r.command(command)
					continue
				}
				walk(value[key], depth+1)
			}
		}
	}
	walk(doc, 0)
}

func (r *commandReader) commands() ClaudeCommands {
	return ClaudeCommands{Targets: slices.Sorted(maps.Keys(r.targets)), Unread: r.unreadRows, Runners: r.runners}
}

// ReadClaudeMCPCommands reads the command of every server in an MCP server list (.mcp.json):
// "command" is the program and "args" its arguments, run with no shell, in the project's folder.
// They are read as ReadClaudeCommands reads one simple command, so node tools/server.js names
// tools/server.js. A word with a $ is expanded by Claude Code from the environment and is no
// literal path. A server reached by URL runs nothing.
func ReadClaudeMCPCommands(list []byte) ClaudeCommands {
	return readClaudeMCPCommands(list, ".")
}

func readClaudeMCPCommands(list []byte, project string) ClaudeCommands {
	var doc struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(list, &doc) != nil {
		return ClaudeCommands{}
	}
	r := &commandReader{project: project, targets: map[string]bool{}}
	for _, name := range slices.Sorted(maps.Keys(doc.Servers)) {
		var server struct {
			Command *string `json:"command"`
			Args    []any   `json:"args"`
		}
		if json.Unmarshal(doc.Servers[name], &server) != nil || server.Command == nil {
			continue
		}
		r.program(*server.Command, server.Args, project)
	}
	return r.commands()
}

// program reads a program run with its arguments and no shell, in folder dir.
func (r *commandReader) program(command string, args []any, dir string) {
	words := []shellToken{{text: command, literal: !strings.Contains(command, "$")}}
	shown := []string{command}
	read := len(args) <= maxMCPArguments
	for _, arg := range args[:min(len(args), maxMCPArguments)] {
		text, isText := arg.(string)
		if !isText {
			read = false
			continue
		}
		words = append(words, shellToken{text: text, literal: !strings.Contains(text, "$")})
		shown = append(shown, text)
	}
	line := strings.Join(shown, " ")
	if len(line) > maxHookCommandLength {
		r.unread(line)
		return
	}
	r.runner, r.names = false, nil
	_, ok := r.simple(words, dir, 0)
	r.finish(line, ok && read)
}

type commandReader struct {
	project    string
	targets    map[string]bool
	unreadRows []string
	runners    []RunnerCommand
	// runner is set while one command is read, when a package runner in it runs a tool by name,
	// and names are that tool's words that may be files.
	runner bool
	names  []string
}

// finish records a command that was read to the end or not. One that was, except for the tool of
// a package runner, is unread as well, and listed in runners.
func (r *commandReader) finish(line string, read bool) {
	if read && !r.runner {
		return
	}
	row := r.unread(line)
	if read && row != "" && !slices.ContainsFunc(r.runners, func(runner RunnerCommand) bool { return runner.Command == row }) {
		r.runners = append(r.runners, RunnerCommand{Command: row, Names: r.names})
	}
}

// unread records a command as not read and returns the row, "" past the cap on rows.
func (r *commandReader) unread(command string) string {
	command = strings.Join(strings.Fields(command), " ")
	if len(command) > unreadCommandShown {
		command = strings.ToValidUTF8(command[:unreadCommandShown], "") + "…"
	}
	if slices.Contains(r.unreadRows, command) {
		return command
	}
	if len(r.unreadRows) >= maxUnreadCommands {
		return ""
	}
	r.unreadRows = append(r.unreadRows, command)
	return command
}

// tool reads the words after the tool or package script a package runner runs by name. It returns
// false, as for any command not read to the end, when a word is spelled like a file (./x, ../x,
// a/x.ts, server.js), is an absolute path, is not literal, names a module (-m) or sits in a
// folder that is not known. Otherwise the command is unread for the runner alone, and the words
// that are no options are kept for Notes to look up.
func (r *commandReader) tool(script *shellToken, args []shellToken, dir string) bool {
	if dir == "" || strings.HasPrefix(dir, "/") {
		return false
	}
	var names []string
	words := args
	if script != nil {
		words = append([]shellToken{*script}, args...)
	}
	for _, word := range words {
		text := word.text
		switch {
		case !word.literal || text == "-m" || text == "--module":
			return false
		case strings.HasPrefix(text, "-"):
			continue
		case strings.HasPrefix(text, "/") || strings.HasPrefix(text, "./") || strings.HasPrefix(text, "../"):
			return false
		case strings.Contains(text, "/") && path.Ext(text) != "" && !strings.HasPrefix(text, "@"):
			return false
		case slices.ContainsFunc(scriptSuffixes, func(suffix string) bool { return strings.HasSuffix(text, suffix) }):
			return false
		}
		if name := path.Join(dir, text); name != "." && name != ".." && !strings.HasPrefix(name, "../") {
			names = append(names, name)
		}
	}
	r.runner, r.names = true, append(r.names, names...)
	return true
}

func (r *commandReader) target(name string) bool {
	if !r.targets[name] && len(r.targets) >= maxHookTargets {
		return false
	}
	r.targets[name] = true
	return true
}

// command reads one command line and records what it names. A line it cannot read to the end is
// recorded as unread once, with whatever it did name kept.
func (r *commandReader) command(line string) {
	if len(line) > maxHookCommandLength {
		r.unread(line)
		return
	}
	r.runner, r.names = false, nil
	r.finish(line, r.line(line, r.project, 0))
}

// line reads the simple commands of a shell line run in folder dir (relative to the project, or
// absolute). It returns false when any part could not be read.
func (r *commandReader) line(line, dir string, depth int) bool {
	commands, ok := splitCommands(line)
	for _, words := range commands {
		next, read := r.simple(words, dir, depth)
		ok = ok && read
		dir = next
	}
	return ok
}

// A word of a command line, with its quotes removed. literal is false when the shell would change
// it: a $, a backquote or a glob outside single quotes.
type shellToken struct {
	text    string
	literal bool
}

// wrapperWords run the rest of their line as a command.
var wrapperWords = []string{"exec", "command", "time", "nohup", "builtin"}

// interpreters run the file given as their first argument that is not an option. values are the
// options that take a value, code the options whose value is the program itself, which lies in the
// settings file, and module the options that name code this parser cannot find.
var interpreters = map[string]struct{ values, code, module []string }{
	"sh":      {values: []string{"-o", "+o"}, code: []string{"-c"}},
	"bash":    {values: []string{"-o", "+o", "-O", "+O", "--rcfile", "--init-file"}, code: []string{"-c"}},
	"zsh":     {values: []string{"-o", "+o"}, code: []string{"-c"}},
	"dash":    {values: []string{"-o", "+o"}, code: []string{"-c"}},
	"node":    {values: []string{"-C", "--conditions", "--env-file", "--max-old-space-size"}, code: []string{"-e", "--eval", "-p", "--print"}, module: []string{"-r", "--require", "--import", "--loader", "--experimental-loader"}},
	"bun":     {code: []string{"-e", "--eval", "-p", "--print"}, module: []string{"-r", "--preload", "--require", "--import"}},
	"deno":    {},
	"tsx":     {module: []string{"-r", "--require", "--import", "--loader"}},
	"ts-node": {values: []string{"-P", "--project", "-O", "--compiler-options"}, code: []string{"-e", "--eval", "-p", "--print"}, module: []string{"-r", "--require"}},
	"python":  {values: []string{"-W", "-X", "-Q"}, code: []string{"-c"}, module: []string{"-m"}},
	"python3": {values: []string{"-W", "-X", "-Q"}, code: []string{"-c"}, module: []string{"-m"}},
	"ruby":    {values: []string{"-E", "-C"}, code: []string{"-e"}, module: []string{"-r", "-I"}},
	"perl":    {code: []string{"-e", "-E"}, module: []string{"-M", "-m", "-I"}},
	"php":     {values: []string{"-d", "-c"}, code: []string{"-r"}, module: []string{"-z"}},
}

// shells take a command line as the value of -c, which is read like the line that holds it.
var shells = []string{"sh", "bash", "zsh", "dash"}

// subcommandRunners run a file after a subcommand word: deno run x.ts, bun run x.ts, uv run x.py.
var subcommandRunners = map[string][]string{"deno": {"run"}, "bun": {"run"}, "uv": {"run"}}

// runnerValueOptions are the options of those runners that take a value.
var runnerValueOptions = []string{"--with", "--with-requirements", "--python", "-p", "--project", "--directory", "--env-file", "--group", "--extra", "-c", "--config", "--import-map", "--lock"}

// packageRunners fetch or find a tool and run it with the rest of the line: npx tsx x.ts.
var packageRunners = []string{"npx", "bunx", "pnpx"}

// scriptSuffixes mark a word after a runner as a file, not a tool's or a package script's name.
var scriptSuffixes = []string{".py", ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".tsx", ".jsx", ".sh", ".rb", ".pl", ".php"}

// programName is the name a word runs when it is a bare name or an absolute path to one, such as
// bash or /usr/bin/env. A relative path with a slash is a file of the project, not a program.
func programName(token shellToken) string {
	if !token.literal || strings.Contains(token.text, "/") && !strings.HasPrefix(token.text, "/") {
		return ""
	}
	return path.Base(token.text)
}

// simple reads one simple command and returns the folder the next command runs in.
func (r *commandReader) simple(words []shellToken, dir string, depth int) (string, bool) {
	// NAME=value settings come before the command's own word.
	for len(words) > 0 && words[0].literal {
		name, _, assigned := strings.Cut(words[0].text, "=")
		if !assigned || !shellName(name) {
			break
		}
		words = words[1:]
	}
	if len(words) == 0 {
		return dir, true
	}
	first, rest := words[0], words[1:]
	if first.text == "[" {
		return dir, true // the test program
	}
	name := programName(first)
	switch {
	case name == "cd" && !strings.Contains(first.text, "/"):
		// The folder the rest of the line runs in. One that is not known makes every relative
		// path after it unknown too.
		if len(rest) != 1 {
			return "", len(rest) == 0
		}
		target, ok := r.resolve(rest[0], dir)
		return target, ok
	case (name == "." || name == "source") && !strings.Contains(first.text, "/"):
		if len(rest) == 0 {
			return dir, false
		}
		return dir, r.file(rest[0], dir)
	case slices.Contains(wrapperWords, name) && !strings.Contains(first.text, "/"):
		for len(rest) > 0 && rest[0].literal && strings.HasPrefix(rest[0].text, "-") {
			rest = rest[1:]
		}
		return r.simple(rest, dir, depth)
	case name == "env":
		// env [-i] [-u NAME] [NAME=value]... command
		for len(rest) > 0 && rest[0].literal {
			word := rest[0].text
			if word == "-C" || word == "--chdir" {
				return dir, false
			}
			if word == "-u" || word == "--unset" {
				if len(rest) < 2 {
					return dir, false
				}
				rest = rest[2:]
				continue
			}
			if key, _, assigned := strings.Cut(word, "="); !strings.HasPrefix(word, "-") && (!assigned || !shellName(key)) {
				break
			}
			rest = rest[1:]
		}
		return r.simple(rest, dir, depth)
	case slices.Contains(packageRunners, name):
		for len(rest) > 0 && rest[0].literal && strings.HasPrefix(rest[0].text, "-") {
			if word := rest[0].text; (word == "-p" || word == "--package" || word == "-c" || word == "--call") && len(rest) > 1 {
				if word == "-c" || word == "--call" {
					return dir, false
				}
				rest = rest[1:]
			}
			rest = rest[1:]
		}
		// The tool comes from the project's node_modules/.bin when it is there, which a box can
		// write, or from a package fetched on the spot: what runs cannot be named, so the line is
		// never read to the end. A file it is given is still named.
		if len(rest) > 0 {
			// @scope/name is a package, not a path.
			if _, known := interpreters[programName(rest[0])]; known || strings.Contains(rest[0].text, "/") && !strings.HasPrefix(rest[0].text, "@") || !rest[0].literal {
				r.simple(rest, dir, depth)
				return dir, false
			}
			return dir, r.tool(nil, rest[1:], dir)
		}
		return dir, false
	}
	if subcommands, runner := subcommandRunners[name]; runner && len(rest) > 0 && rest[0].literal && slices.Contains(subcommands, rest[0].text) {
		rest = rest[1:]
		module := false
		for len(rest) > 0 && rest[0].literal && strings.HasPrefix(rest[0].text, "-") {
			module = module || rest[0].text == "-m" || rest[0].text == "--module"
			if slices.Contains(runnerValueOptions, rest[0].text) && len(rest) > 1 {
				rest = rest[1:]
			}
			rest = rest[1:]
		}
		if len(rest) == 0 {
			return dir, true
		}
		if module {
			return dir, false // uv run -m pkg.mod: code of the project that cannot be named
		}
		if _, known := interpreters[programName(rest[0])]; known && name == "uv" {
			return r.simple(rest, dir, depth)
		}
		if !rest[0].literal {
			return dir, false
		}
		if strings.Contains(rest[0].text, "/") || slices.ContainsFunc(scriptSuffixes, func(suffix string) bool { return strings.HasSuffix(rest[0].text, suffix) }) {
			return dir, r.file(rest[0], dir)
		}
		// A script of the project's package file or a tool installed in the project: a box can
		// write both, and neither can be named.
		return dir, r.tool(&rest[0], rest[1:], dir)
	}
	options, interpreter := interpreters[name]
	if !interpreter {
		if !first.literal {
			return dir, r.file(first, dir)
		}
		if !strings.Contains(first.text, "/") {
			return dir, true // a program found on PATH
		}
		return dir, r.file(first, dir)
	}
	ok := true
	for len(rest) > 0 {
		word := rest[0]
		rest = rest[1:]
		switch {
		case !word.literal && strings.HasPrefix(word.text, "-"):
			return dir, false
		case slices.Contains(options.code, word.text) && word.literal:
			if !slices.Contains(shells, name) {
				return dir, ok // the program is the option's value, in the settings file itself
			}
			if len(rest) == 0 || !rest[0].literal || depth >= maxCommandNesting {
				return dir, false
			}
			return dir, r.line(rest[0].text, dir, depth+1) && ok
		case slices.Contains(options.module, word.text) && word.literal:
			// A module or a preloaded file: named as a file when it is spelled as a path.
			if len(rest) == 0 {
				return dir, false
			}
			if value := rest[0]; strings.Contains(value.text, "/") {
				ok = r.file(value, dir) && ok
			} else {
				ok = false
			}
			rest = rest[1:]
		case slices.Contains(options.values, word.text) && word.literal:
			if len(rest) == 0 {
				return dir, false
			}
			rest = rest[1:]
		case word.literal && strings.HasPrefix(word.text, "-") && word.text != "-":
		default:
			return dir, r.file(word, dir) && ok
		}
	}
	return dir, ok
}

// file records the file a word names in folder dir. It returns false for a word that is not a
// literal path, for a folder that is not known, and past the cap on named files.
func (r *commandReader) file(word shellToken, dir string) bool {
	// The person's home folder is outside every project and no box writes it.
	for _, home := range []string{"~/", "$HOME/", "${HOME}/"} {
		if after, found := strings.CutPrefix(word.text, home); found && !strings.ContainsAny(after, "$`*?[{") {
			return true
		}
	}
	target, ok := r.resolve(word, dir)
	return ok && r.target(target)
}

// resolve is a word as a clean path: relative to the project, or absolute.
func (r *commandReader) resolve(word shellToken, dir string) (string, bool) {
	text, literal := word.text, word.literal
	for _, prefix := range []string{"$CLAUDE_PROJECT_DIR", "${CLAUDE_PROJECT_DIR}"} {
		if after, found := strings.CutPrefix(text, prefix); found && (after == "" || strings.HasPrefix(after, "/")) {
			after = strings.TrimLeft(after, "/")
			if strings.ContainsAny(after, "$`*?[{") {
				return "", false
			}
			text, literal, dir = after, true, r.project
			if text == "" {
				text = "."
			}
		}
	}
	if !literal || text == "" {
		return "", false
	}
	if strings.HasPrefix(text, "/") {
		return path.Clean(text), true
	}
	if dir == "" {
		return "", false
	}
	clean := path.Join(dir, text)
	if !strings.HasPrefix(dir, "/") && (clean == ".." || strings.HasPrefix(clean, "../")) {
		return "", false
	}
	return clean, true
}

func shellName(name string) bool {
	if name == "" || name[0] >= '0' && name[0] <= '9' {
		return false
	}
	for _, c := range name {
		if c != '_' && (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// splitCommands splits a shell line into its simple commands, each a list of words, at && || ; |
// & and line breaks, as a POSIX shell does. A redirection and the word it takes are dropped. ok is
// false when part of the line is not a list of simple commands: a quote that never closes, a
// subshell or group, a here-document, a command substitution used as a command, or a compound
// command such as if or for; the commands read before and after it are still returned.
func splitCommands(line string) (commands [][]shellToken, ok bool) {
	ok = true
	var words []shellToken
	flush := func() {
		// A keyword of a compound command is passed over and what follows it is read, so that the
		// script inside an if or a loop is still named; the line is said to be unread all the same.
		for len(words) > 0 && slices.Contains(compoundWords, words[0].text) {
			words, ok = words[1:], false
		}
		if len(words) > 0 && slices.Contains(opaqueCommands, words[0].text) {
			words, ok = nil, false
		}
		if len(words) > 0 {
			commands = append(commands, words)
		}
		words = nil
	}
	var b strings.Builder
	literal, started, dropNext := true, false, false
	end := func() {
		if started {
			if dropNext {
				dropNext = false
			} else {
				words = append(words, shellToken{b.String(), literal})
			}
		}
		b.Reset()
		literal, started = true, false
	}
	for i := 0; i < len(line); i++ {
		switch c := line[i]; c {
		case ' ', '\t':
			end()
		case '\n', '\r', ';', '|', '&':
			end()
			flush()
		case '#':
			if started {
				b.WriteByte(c)
				continue
			}
			// A comment runs to the end of its line.
			for i+1 < len(line) && line[i+1] != '\n' {
				i++
			}
		case '<', '>':
			// A redirection: n>file, >>file, >&2, <file. A leading file descriptor is not a word.
			if started && literal && strings.Trim(b.String(), "0123456789") == "" {
				b.Reset()
				started = false
			}
			end()
			if c == '<' && i+1 < len(line) && line[i+1] == '<' {
				return commands, false // a here-document
			}
			for i+1 < len(line) && (line[i+1] == '>' || line[i+1] == '&' || line[i+1] == '|') {
				i++
			}
			dropNext = true
		case '(', ')':
			ok = false
			if c == '(' && started && strings.HasSuffix(b.String(), "$") {
				// A command substitution is part of its word, which is then no literal path.
				literal = false
				for depth := 1; i+1 < len(line) && depth > 0; {
					i++
					switch line[i] {
					case '(':
						depth++
					case ')':
						depth--
					}
				}
				continue
			}
			end()
			flush()
		case '\'':
			closed := strings.IndexByte(line[i+1:], '\'')
			if closed < 0 {
				return commands, false
			}
			b.WriteString(line[i+1 : i+1+closed])
			i += closed + 1
			started = true
		case '"':
			started = true
			closed := false
			for i++; i < len(line); i++ {
				if line[i] == '"' {
					closed = true
					break
				}
				if line[i] == '\\' && i+1 < len(line) && strings.IndexByte("\\\"$`\n", line[i+1]) >= 0 {
					i++
				} else if line[i] == '$' || line[i] == '`' {
					literal = false
				}
				b.WriteByte(line[i])
			}
			if !closed {
				return commands, false
			}
		case '\\':
			if i+1 >= len(line) {
				return commands, false
			}
			i++
			if line[i] != '\n' { // a backslash before a line break joins the two lines
				b.WriteByte(line[i])
				started = true
			}
		default:
			if strings.IndexByte("$`*?[{~!", c) >= 0 {
				literal = false
			}
			b.WriteByte(c)
			started = true
		}
	}
	end()
	flush()
	return commands, ok
}

// compoundWords are the keywords of commands that hold other commands, and opaqueCommands the
// programs that build a command from their arguments or input. This parser reads neither.
var (
	compoundWords  = []string{"if", "then", "else", "elif", "fi", "for", "while", "until", "do", "done", "case", "esac", "function", "select", "{", "}", "[[", "!"}
	opaqueCommands = []string{"eval", "xargs", "find", "sudo"}
)

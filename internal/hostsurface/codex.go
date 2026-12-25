package hostsurface

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// The project files the Codex CLI on the host loads or runs once the person trusted the project,
// which they do one time. A box reads them and never changes them (internal/box); a change
// reaches the host through coop approve. The names are Codex's own: a project's settings layer is
// its .codex folder, which holds config.toml, hooks.json and the rules folder of *.rules files.
const (
	CodexDir = ".codex"
	// CodexConfigFile holds hooks, MCP servers and the notify program among its settings, and
	// CodexHooksFile holds hooks only, in the shape of a Claude Code settings file.
	CodexConfigFile = "config.toml"
	CodexHooksFile  = "hooks.json"
	// CodexHooksDir is where a project keeps the scripts its hooks call. Codex runs no file from
	// it by itself.
	CodexHooksDir = "hooks"
	// CodexRulesDir holds the rules that let Codex run a command without asking.
	CodexRulesDir = "rules"
)

const (
	codexConfigTrigger = "Codex runs its hooks and starts its MCP servers when a session starts or uses a tool in this project."
	codexHooksTrigger  = "Codex runs its hooks when a session starts or uses a tool in this project."
	codexHookTrigger   = "Codex runs it when a hook in this project's Codex settings names it."
	codexRulesTrigger  = "Codex reads it when a session starts in this project: it chooses the commands Codex runs without asking."
)

// CodexHostFile reports whether the project-relative path is the Codex settings file, its hooks
// file or a file in its hooks or rules folder, at the project's root, and what runs it. Like
// ClaudeHostFile it judges the path's Key.
func CodexHostFile(rel string) (trigger string, ok bool) {
	parts := strings.Split(Key(strings.ReplaceAll(rel, "\\", "/")), "/")
	switch {
	case len(parts) < 2 || parts[0] != CodexDir:
		return "", false
	case len(parts) == 2 && parts[1] == CodexConfigFile:
		return codexConfigTrigger, true
	case len(parts) == 2 && parts[1] == CodexHooksFile:
		return codexHooksTrigger, true
	case len(parts) > 2 && parts[1] == CodexHooksDir:
		return codexHookTrigger, true
	case len(parts) > 2 && parts[1] == CodexRulesDir:
		return codexRulesTrigger, true
	}
	return "", false
}

// ReadCodexCommands reads what a Codex settings file (config.toml) runs: the command of every hook
// under hooks, read as ReadClaudeCommands reads one; for every server under mcp_servers its command
// and args, run with no shell in the server's cwd or the project's folder, and the shell command
// that prints the headers of a server reached by URL (http_headers_helper); the notify program;
// and the Node program of js_repl_node_path, a path that starts in the .codex folder. Settings
// that do not parse as TOML name nothing and are Unparsed: Codex does not start with them, but its
// parser and this one may differ.
//
// Not read, because Codex 0.177 runs nothing from them in a project's file: model_providers and
// profiles, which it drops there, and an agent role file (agents.<role>.config_file,
// agents/*.toml), from which it applies the instructions and the model only.
func ReadCodexCommands(settings []byte) ClaudeCommands {
	return readCodexCommands(settings, ".")
}

func readCodexCommands(settings []byte, project string) ClaudeCommands {
	var doc map[string]any
	if toml.Unmarshal(settings, &doc) != nil {
		return ClaudeCommands{Unparsed: true}
	}
	r := &commandReader{project: project, targets: map[string]bool{}}
	r.document(doc["hooks"], []string{"command"})
	servers, _ := doc["mcp_servers"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		server, _ := servers[name].(map[string]any)
		if helper, set := server["http_headers_helper"].(string); set {
			r.command(helper)
		}
		command, runs := server["command"].(string)
		if !runs {
			continue // a server reached by URL runs nothing else
		}
		args, _ := server["args"].([]any)
		dir := project
		if cwd, set := server["cwd"]; set {
			// Empty for a folder that is not a literal one: the paths after it are then unknown.
			dir = ""
			if text, isText := cwd.(string); isText && text != "" && !strings.ContainsAny(text, "$~") {
				dir = path.Clean(text)
				if !path.IsAbs(text) {
					dir = path.Join(project, text)
				}
				if dir == ".." || strings.HasPrefix(dir, "../") {
					dir = ""
				}
			}
		}
		r.program(command, args, dir)
	}
	if notify, _ := doc["notify"].([]any); len(notify) > 0 {
		if program, isText := notify[0].(string); isText {
			r.program(program, notify[1:], project)
		}
	}
	if node, set := doc["js_repl_node_path"].(string); set && !r.file(shellToken{text: node, literal: !strings.ContainsAny(node, "$~")}, path.Join(project, CodexDir)) {
		r.unread("js_repl_node_path = " + node)
	}
	return r.commands()
}

// HostFile reports whether the project-relative path is a file Claude Code or Codex on the host
// loads or runs under a fixed name, and what runs it.
func HostFile(rel string) (trigger string, ok bool) {
	if trigger, ok = ClaudeHostFile(rel); ok {
		return trigger, true
	}
	return CodexHostFile(rel)
}

// FileCommands reads the commands of the Claude Code or Codex file at rel from its bytes: the hooks
// and helpers of a settings file, or the servers of an MCP list. ok is false for a file that holds
// no commands, such as a hook script.
func FileCommands(rel string, data []byte) (commands ClaudeCommands, ok bool) {
	return FileCommandsIn(rel, data, ".")
}

// FileCommandsIn resolves commands both from the workspace and from the
// subproject where a tool can start. Apply checkout bounds after resolving
// the working directory so a subproject can name a sibling program.
func FileCommandsIn(rel string, data []byte, project string) (ClaudeCommands, bool) {
	var read func([]byte, string) ClaudeCommands
	switch trigger, _ := HostFile(rel); trigger {
	case claudeSettingsTrigger, codexHooksTrigger:
		read = readClaudeCommands
	case claudeMCPTrigger:
		read = readClaudeMCPCommands
	case codexConfigTrigger:
		read = readCodexCommands
	default:
		return ClaudeCommands{}, false
	}
	c := read(data, ".")
	if project != "" && project != "." {
		other := read(data, project)
		c.Targets = append(c.Targets, other.Targets...)
		slices.Sort(c.Targets)
		c.Targets = slices.Compact(c.Targets)
		for _, note := range other.Unread {
			if !slices.Contains(c.Unread, note) {
				c.Unread = append(c.Unread, note)
			}
		}
	}
	return c, true
}

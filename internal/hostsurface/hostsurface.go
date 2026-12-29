// Package hostsurface names the files in a repository that change what runs on the HOST — on
// your machine, outside any sandbox — the next time you or your tools touch the checkout: a git
// hook or attribute filter that runs on your commit or checkout, an editor or agent settings file
// whose hooks run when a session starts, a compose file or Dockerfile that runs containers on your
// Docker, a Makefile that runs when you run the gate. Coop's sandbox contains what an agent does
// inside the box; it cannot contain what your own tools do with files the agent left behind. So a
// change to one of these surfaces is not proof of anything wrong — it is the place to look first.
//
// The list is deliberately about files that run AUTOMATICALLY or on an ordinary action, not every
// script in the tree: a reviewer can read `scripts/deploy.sh` when they choose to run it; they do
// not choose to run a pre-commit hook.
package hostsurface

import (
	"path"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/gitdiff"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Finding is one changed file that alters what runs on the host, with the reason a reviewer
// should read it — one sentence saying when the file runs.
type Finding struct {
	Path   string
	Reason string
	// When is the short fixed name of what runs the file: "Git hook", "make", "CI workflow".
	When string
}

// Key is the name a case-insensitive disk resolves a slash-separated path to: each segment in
// Unicode NFC and case-folded, with the format characters Darwin ignores dropped and the trailing
// dots and spaces Windows trims removed. Two spellings with one Key may open the same file, so a
// spelling-based safety check compares Keys, on every disk: .GITATTRIBUTES or .AGENT/compose.yml
// in a commit lands on .gitattributes or .agent/compose.yml when a Mac checks it out.
func Key(p string) string {
	// ASCII case folding is lowercase. A trailing dot or space in any
	// component still needs the same trimming as a Unicode path.
	for i := 0; i < len(p); i++ {
		if p[i] >= utf8.RuneSelf || (p[i] == '.' || p[i] == ' ') && (i+1 == len(p) || p[i+1] == '/') {
			return normalizedKey(p)
		}
	}
	return strings.ToLower(p)
}

func normalizedKey(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		part = strings.Map(func(r rune) rune {
			if unicode.Is(unicode.Cf, r) {
				return -1
			}
			return r
		}, part)
		parts[i] = cases.Fold().String(norm.NFC.String(strings.TrimRight(part, ". ")))
	}
	return strings.Join(parts, "/")
}

// PublicationBlocker names automatic local execution that a controller-authorized
// remote publication must still refuse. CI belongs to the authorized repository
// task, not the worker host. Classify keeps it visible for local fork review/merge.
// Classification order matters: a local hook nested under workflows stays blocked.
func PublicationBlocker(status, relPath string) string {
	if s := classify(status, relPath, false); s.automatic {
		return s.reason
	}
	return ""
}

// surface is one row of the table: the sentence saying when the file runs, the short fixed name
// of what runs it (Finding.When), and whether that happens without a deliberate command.
type surface struct {
	reason, when string
	automatic    bool
}

// AutomaticOnSave covers project inputs a live source transfer must keep
// private. Tracked editor configuration remains editable for Git review.
// The caller still checks ignored files, shared paths, hooks and helpers.
func AutomaticOnSave(relPath string) bool {
	// A tool can start below the checkout root. Check every settings
	// layer, including one inside a skill or a generated build folder.
	// Commands named by the current settings are checked separately.
	ordinary := false
	for suffix := Key(relPath); suffix != ""; {
		if suffix[0] == '.' {
			if _, ok := HostFile(suffix); ok {
				return true
			}
		}
		dir, rest, _ := strings.Cut(suffix, "/")
		switch dir {
		case ClaudeDir, CodexDir:
			if !strings.HasPrefix(rest, "skills/") && !strings.HasPrefix(rest, "agents/") {
				return true
			}
			ordinary = true
		case ".agent":
			ordinary = ordinary || strings.HasPrefix(rest, "skills/")
		}
		suffix = rest
	}
	s := classify("M", relPath, false)
	if ordinary && (s.when == whenAgent || s.when == "agent skill") {
		return false
	}
	switch s.when {
	case "Copilot hooks", "Antigravity":
		return false
	case "MCP server":
		// Keep project .mcp.json and configured servers protected. The
		// editor's own tracked settings stay in ordinary Git review.
		dir, base := path.Split(Key(relPath))
		if base == "mcp.json" && (path.Base(path.Clean(dir)) == ".cursor" || path.Base(path.Clean(dir)) == ".vscode") {
			return false
		}
	}
	return s.automatic && s.when != whenEditor && s.reason != agentConfigReason
}

// agentFolders hold the settings of the agents other than Claude Code.
var agentFolders = []string{".agents", CodexDir, ".gemini", ".grok"}

// AgentFolder reports whether a folder's name is one that agents read their
// project settings from.
func AgentFolder(name string) bool {
	name = Key(name)
	return name == ClaudeDir || name == ".agent" || slices.Contains(agentFolders, name)
}

func classify(status, relPath string, includeCI bool) surface {
	if status != "" && status[0] == 'D' {
		return surface{}
	}
	p := Key(strings.ReplaceAll(relPath, "\\", "/"))
	base := path.Base(p)
	dir := path.Dir(p)
	switch {
	case base == ".envrc":
		return surface{"Runs when you enter the folder with direnv.", "direnv", true}
	case base == ".gitattributes":
		return surface{"Selects Git filters and diff drivers used by your Git commands.", "Git filter", true}
	case base == ".gitmodules":
		return surface{"Changes sources fetched by git submodule update.", "Git submodule", true}
	case base == ".pre-commit-config.yaml":
		return surface{"Runs on Git commits through pre-commit.", whenGitHook, true}
	case HasSegment(p, ".githooks") || HasSegment(p, ".husky") || HasSegment(p, ".git-hooks") || HasSegment(p, "githooks"):
		return surface{hookReason, whenGitHook, true}
	case dir == ".github/hooks" && strings.HasSuffix(base, ".json"),
		p == ".github/copilot/settings.json", p == ".github/copilot/settings.local.json":
		return surface{"Can run hooks in a Copilot session.", "Copilot hooks", true}
	case antigravityStartup(p):
		return surface{"Antigravity can load hooks, plugins or MCP servers from this agent configuration.", "Antigravity", true}
	case base == "makefile" || base == "gnumakefile":
		return surface{"Runs when you use make.", "make", false}
	case base == "justfile":
		return surface{justTaskReason, "just", false}
	case base == "taskfile.yml" || base == "taskfile.yaml":
		return surface{justTaskReason, "task", false}
	case strings.HasSuffix(base, ".mcp.json") || base == "mcp.json":
		return surface{"Starts MCP server commands in your host agent session.", "MCP server", true}
	case HasSegment(p, ".claude"):
		if base == "settings.json" || base == "settings.local.json" || HasSegment(p, "hooks") {
			return surface{"Runs Claude Code hooks in your host session.", whenAgent, true}
		}
		return surface{"Provides commands or skills to your host Claude session.", whenAgent, true}
	case slices.ContainsFunc(agentFolders, func(dir string) bool { return HasSegment(p, dir) }):
		return surface{agentConfigReason, whenAgent, true}
	case HasSegment(p, ".agent"):
		switch {
		case HasSegment(p, "skills"):
			return surface{"Runs when your host agent uses the skill.", "agent skill", true}
		case base == "compose.yml" || base == "compose.yaml" || base == "docker-compose.yml":
			return surface{composeReason, whenCompose, true}
		case base == "dockerfile" || strings.HasPrefix(base, "dockerfile."):
			return surface{dockerfileReason, whenImage, true}
		case base == "project.yaml" || base == "loop.yaml":
			return surface{"Changes co:op settings used on your machine.", "co:op settings", true}
		}
	case HasSegment(p, ".vscode") && (base == "tasks.json" || base == "launch.json" || base == "settings.json"):
		return surface{"Can run commands in your VS Code session.", whenEditor, true}
	case HasSegment(p, ".zed") && (base == "tasks.json" || base == "settings.json"):
		return surface{"Can run commands in your Zed session.", whenEditor, true}
	case HasSegment(p, ".idea") && strings.HasSuffix(base, ".xml"):
		return surface{"Defines commands run by your IDE.", whenEditor, true}
	case dir == ".github/workflows" || strings.HasPrefix(p, ".github/workflows/"):
		if includeCI {
			return surface{"Runs on the project's CI runners.", "CI workflow", true}
		}
	}
	return surface{}
}

const (
	composeReason     = "Starts containers on your runtime when services start."
	dockerfileReason  = "Runs build steps on your runtime when you build the box."
	hookReason        = "Runs during Git operations."
	justTaskReason    = "Runs when you use just or task."
	agentConfigReason = "Provides agent configuration to your host sessions."
)

// The names of what runs a file that more than one row shares.
const (
	whenGitHook = "Git hook"
	whenAgent   = "agent session"
	whenEditor  = "editor task"
	whenCompose = "docker compose"
	whenImage   = "image build"
)

// Configured names the box inputs a project's own project.yaml points Coop at, anywhere in the
// repository: box.dockerfile, and the compose files of box.compose and review.compose. They run on
// your machine as the .agent defaults do. Callers fill it from the trusted parent's project.yaml,
// never the fork's, which could point the setting away from the file it changes.
type Configured struct {
	Dockerfiles []string
	Composes    []string
	// HooksFolder is the folder inside the repository that core.hooksPath names on this computer,
	// "" for none. Runs lists its files; Classify does not read it, so it blocks no merge.
	HooksFolder string
}

// Classify is the package Classify, with the configured paths automatic surfaces too.
func (c Configured) Classify(status, relPath string) (reason string, automatic bool) {
	s := c.classify(status, relPath)
	return s.reason, s.automatic
}

func (c Configured) classify(status, relPath string) surface {
	s := classify(status, relPath, true)
	if s.automatic || status != "" && status[0] == 'D' {
		return s
	}
	key := Key(strings.ReplaceAll(relPath, "\\", "/"))
	for _, configured := range []struct {
		paths []string
		as    surface
	}{{c.Composes, surface{composeReason, whenCompose, true}}, {c.Dockerfiles, surface{dockerfileReason, whenImage, true}}} {
		for _, p := range configured.paths {
			if p != "" && Key(path.Clean(strings.ReplaceAll(p, "\\", "/"))) == key {
				return configured.as
			}
		}
	}
	return s
}

// Findings classifies exact changed paths, with the configured paths: the files Classify names
// and no other. A rename's new path counts; results are sorted by path and deduplicated. Display
// escaping belongs to the caller. Runs is the longer list a change's summary shows.
func (c Configured) Findings(changes []gitdiff.Change) []Finding {
	return c.list(changes, func(change gitdiff.Change) surface { return c.classify(change.Status, change.Path) })
}

func (c Configured) list(changes []gitdiff.Change, classify func(gitdiff.Change) surface) []Finding {
	seen := map[string]bool{}
	var out []Finding
	for _, change := range changes {
		if seen[change.Path] {
			continue
		}
		s := classify(change)
		if s.reason == "" {
			continue
		}
		seen[change.Path] = true
		out = append(out, Finding{Path: change.Path, Reason: s.reason, When: s.when})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Antigravity discovers these names at each project level. In particular,
// .agent also contains ordinary co:op tasks, documentation and state.
func antigravityStartup(p string) bool {
	for {
		part, rest, ok := strings.Cut(p, "/")
		if !ok {
			return false
		}
		switch part {
		case ".agents", ".agent", "_agents", "_agent":
			if rest == "hooks.json" || rest == "mcp_config.json" {
				return true
			}
			if plugin, ok := strings.CutPrefix(rest, "plugins/"); ok {
				if name, file, ok := strings.Cut(plugin, "/"); ok && name != "" && file != "" {
					return true
				}
			}
		}
		p = rest
	}
}

// HasSegment reports whether the slash path p lies in a folder named seg, at any depth.
func HasSegment(p, seg string) bool {
	return strings.HasPrefix(p, seg+"/") || strings.Contains(p, "/"+seg+"/")
}

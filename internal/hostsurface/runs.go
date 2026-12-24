package hostsurface

import (
	"bytes"
	"encoding/json"
	"path"
	"reflect"
	"strings"

	"github.com/AndrewDryga/coop/internal/gitdiff"

	"github.com/pelletier/go-toml/v2"
)

// RunsHeading is the title over a list of Finding rows.
const RunsHeading = "Runs on this computer"

// Row is the finding as one line of such a list: the path, made safe to print by safe, and what
// runs it.
func (f Finding) Row(safe func(string) string) string {
	return safe(f.Path) + " — " + f.When
}

// Content reads one changed file before and after the change. ok is false when either side could
// not be read; old is empty for a file the change adds.
type Content func(change gitdiff.Change) (old, new []byte, ok bool)

// Runs lists the changed files that run on this computer, for every place that tells a person
// what a change brings: each with the sentence saying when it runs and the name of what runs it.
// It is the Classify table and the configured paths, plus the files below that a person is told
// about and no merge waits for: agents edit them in ordinary work.
//
// Some files count only when the part of them that runs or selects a program differs: the
// "scripts" of a package.json, the "tasks" of a deno.json, the [build-system] table of a
// pyproject.toml, the go and toolchain lines of a go.mod or go.work, and shell blocks in
// OpenCode commands. That needs read: with a
// nil read they are never listed, and one whose contents could not be read is listed. A rename's
// new path counts; results are sorted by path and deduplicated. Display escaping belongs to the
// caller.
func (c Configured) Runs(changes []gitdiff.Change, read Content) []Finding {
	return c.list(changes, func(change gitdiff.Change) surface {
		if s := c.classify(change.Status, change.Path); s.reason != "" {
			return s
		}
		return c.told(change, read)
	})
}

// told is the rows Runs adds to Classify. None is automatic in Classify's sense: the tier decides
// what a merge refuses, and these never do.
func (c Configured) told(change gitdiff.Change, read Content) surface {
	if change.Status != "" && change.Status[0] == 'D' {
		return surface{}
	}
	p := Key(strings.ReplaceAll(change.Path, "\\", "/"))
	base := path.Base(p)
	if folder := Key(path.Clean(strings.ReplaceAll(c.HooksFolder, "\\", "/"))); c.HooksFolder != "" && folder != "." && strings.HasPrefix(p, folder+"/") {
		return surface{reason: hookReason, when: whenGitHook}
	}
	// differs is whether the part of the file a row is about changed, for the files that change
	// daily for other reasons: a dependency bump must not put a row on every merge.
	differs := func(part func(old, updated []byte) bool) bool {
		if read == nil {
			return false
		}
		old, updated, ok := read(change)
		return !ok || part(old, updated)
	}
	dir := path.Dir(p)
	renamed := change.OldPath != "" && change.OldPath != change.Path
	if strings.HasSuffix("/"+path.Dir(dir), "/.opencode/plugins") {
		switch base {
		case "package.json":
			if !renamed && !differs(openCodePackageChanged) {
				return surface{}
			}
			fallthrough
		case "index.js", "index.ts":
			return surface{reason: "Can load code from this plugin package when you start OpenCode.", when: "OpenCode plugin"}
		}
	}
	if path.Ext(base) == ".md" && (strings.Contains("/"+p, "/.opencode/commands/") || strings.Contains("/"+p, "/.opencode/command/")) {
		if differs(func(old, updated []byte) bool {
			if renamed {
				old = nil // the same text can become a command at its new name
			}
			return openCodeShellChanged(old, updated)
		}) {
			return surface{reason: "Can run shell commands when you invoke this OpenCode command.", when: "OpenCode command"}
		}
	}
	switch base {
	case "lefthook.yml", "lefthook.yaml", ".lefthook.yml", ".lefthook.yaml":
		return surface{reason: "Runs on Git commits through Lefthook.", when: whenGitHook}
	case "package.json":
		if differs(ScriptsDiffer) {
			return surface{reason: "Runs when you use npm scripts or install packages.", when: "npm scripts"}
		}
	case "deno.json", "deno.jsonc":
		if differs(func(old, updated []byte) bool { return jsonKeyDiffers(old, updated, "tasks") }) {
			return surface{reason: "Runs when you use deno task.", when: "deno task"}
		}
	case "pyproject.toml":
		if differs(buildSystemDiffers) {
			return surface{reason: "Names the build program pip runs when you install the package.", when: "pip install"}
		}
	case "go.mod", "go.work":
		if differs(goVersionDiffers) {
			return surface{reason: "Selects the Go toolchain the go command downloads and runs.", when: "go toolchain"}
		}
	case "build.rs":
		return surface{reason: "Runs when you build with cargo.", when: "cargo build"}
	case "rust-toolchain", "rust-toolchain.toml":
		return surface{reason: "Selects the Rust toolchain rustup runs for cargo and rustc.", when: "rustup"}
	case "cmakelists.txt":
		return surface{reason: "Runs commands when you configure the project with cmake.", when: whenCMake}
	case "cmakepresets.json", "cmakeuserpresets.json":
		return surface{reason: "Selects the generator and toolchain file when you use a cmake preset.", when: whenCMake}
	case ".npmrc":
		return surface{reason: "Names the shell and programs npm runs.", when: "npm"}
	case ".yarnrc.yml", ".yarnrc":
		return surface{reason: "Names the Yarn program and plugins that run when you use yarn.", when: "yarn"}
	case ".pnpmfile.cjs", ".pnpmfile.mjs":
		return surface{reason: "Runs when you install packages with pnpm.", when: "pnpm install"}
	case "bunfig.toml":
		return surface{reason: "Names scripts bun runs before your code and tests.", when: "bun"}
	case "setup.py":
		return surface{reason: "Runs when you install the package with pip.", when: "pip install"}
	case "conftest.py":
		return surface{reason: "Runs when you run pytest.", when: "pytest"}
	case "tox.ini", "tox.toml":
		return surface{reason: "Runs when you use tox.", when: "tox"}
	case "noxfile.py":
		return surface{reason: "Runs when you use nox.", when: "nox"}
	case ".rprofile":
		return surface{reason: "Runs when you start R in the folder.", when: "R"}
	case "brewfile":
		return surface{reason: "Runs when you use brew bundle.", when: "brew bundle"}
	case "mise.toml", ".mise.toml":
		return surface{reason: miseReason, when: whenMise}
	case ".tool-versions":
		return surface{reason: "Selects the tool versions asdf or mise runs in the folder.", when: "asdf or mise"}
	case "flake.nix":
		return surface{reason: "Runs when you use nix develop, nix build or nix run.", when: whenNix}
	case "shell.nix":
		return surface{reason: "Runs when you use nix-shell.", when: whenNix}
	case "default.nix":
		return surface{reason: "Runs when you use nix-build or nix-shell.", when: whenNix}
	case ".devcontainer.json":
		return devContainer()
	case "devcontainer.json":
		dir := path.Dir(p)
		if path.Base(dir) == ".devcontainer" || path.Base(path.Dir(dir)) == ".devcontainer" {
			return devContainer()
		}
	case "hooks.json":
		if path.Base(path.Dir(p)) == ".cursor" {
			return surface{reason: "Can run hooks during a Cursor session.", when: "Cursor hooks"}
		}
	case "worktrees.json":
		if path.Base(path.Dir(p)) == ".cursor" {
			return surface{reason: "Can run setup commands when Cursor creates a worktree.", when: "Cursor worktree setup"}
		}
	case "opencode.json", "opencode.jsonc":
		return surface{reason: agentConfigReason, when: whenAgent}
	case "compose.yml", "compose.yaml", "docker-compose.yml", "docker-compose.yaml":
		return surface{reason: "Starts containers when you use docker compose.", when: whenCompose}
	case "config.toml", "config":
		// Cargo reads .cargo/config.toml, and the older .cargo/config, from the folder it runs in
		// and every folder above it.
		if path.Base(path.Dir(p)) == ".cargo" {
			return surface{reason: "Names programs cargo runs when you build, run or test.", when: "cargo"}
		}
		if base == "config.toml" && (path.Base(path.Dir(p)) == ".mise" || path.Base(path.Dir(p)) == "mise") {
			return surface{reason: miseReason, when: whenMise}
		}
	}
	if ext := path.Ext(base); ext == ".js" || ext == ".ts" {
		if (path.Base(dir) == "plugins" || path.Base(dir) == "plugin") && path.Base(path.Dir(dir)) == ".opencode" {
			return surface{reason: "Loads a plugin when you start OpenCode.", when: "OpenCode plugin"}
		}
	}
	if base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") || strings.HasSuffix(base, ".dockerfile") {
		return surface{reason: "Runs build steps when you build the image.", when: whenImage}
	}
	return surface{}
}

// A new package can select an entry point by convention. For an existing
// one, keep version and dependency updates out of the run summary.
func openCodePackageChanged(old, updated []byte) bool {
	var before, after struct{ Main, Module, Type, Exports, Opencode, Scripts any }
	if json.Unmarshal(old, &before) != nil || json.Unmarshal(updated, &after) != nil {
		return !bytes.Equal(old, updated)
	}
	return !reflect.DeepEqual(before, after)
}

// OpenCode expands !`...` before sending a command. Compare only the shell
// blocks, in order, and never put their contents in the report.
func openCodeShellChanged(old, updated []byte) bool {
	next := func(data []byte) ([]byte, []byte) {
		for len(data) > 0 {
			_, body, found := bytes.Cut(data, []byte("!`"))
			if !found {
				break
			}
			block, rest, closed := bytes.Cut(body, []byte("`"))
			if !closed {
				break
			}
			if len(bytes.TrimSpace(block)) > 0 {
				return block, rest
			}
			data = rest
		}
		return nil, nil
	}
	for {
		block, rest := next(updated)
		if block == nil {
			return false
		}
		previous, before := next(old)
		if previous == nil {
			return true
		}
		// Removing a block alone adds nothing to run.
		if bytes.Equal(previous, block) {
			updated = rest
		}
		old = before
	}
}

func devContainer() surface {
	return surface{reason: "Can run commands on this computer when you start a dev container.", when: "dev container setup"}
}

const (
	miseReason = "Sets the tools, tasks and hooks mise runs in the folder."
	whenMise   = "mise"
	whenCMake  = "cmake"
	whenNix    = "nix"
)

// ScriptsDiffer reports whether two copies of a package.json hold different "scripts": the commands
// npm, yarn and pnpm run by name and around an install. A changed dependency, version or key order
// is no difference. old is empty for a new file. A new copy that is not a JSON object counts as
// different from any other bytes, because nothing can say what it holds.
func ScriptsDiffer(old, updated []byte) bool { return jsonKeyDiffers(old, updated, "scripts") }

// jsonKeyDiffers is ScriptsDiffer for any top-level key that holds named commands: the "tasks" of
// a deno.json too. A deno.jsonc with comments is not JSON, so any change to one counts.
func jsonKeyDiffers(old, updated []byte, key string) bool {
	after, ok := namedCommands(updated, key)
	if !ok {
		return !bytes.Equal(old, updated)
	}
	before, _ := namedCommands(old, key)
	return before != after
}

// buildSystemDiffers reports whether two copies of a pyproject.toml hold different [build-system]
// tables: the packages pip installs to build the project and the backend it then runs. The rest of
// the file is dependencies and tool settings, which change daily. A new copy that is not TOML
// counts as different from any other bytes.
func buildSystemDiffers(old, updated []byte) bool {
	var before, after map[string]any
	if toml.Unmarshal(updated, &after) != nil {
		return !bytes.Equal(old, updated)
	}
	_ = toml.Unmarshal(old, &before) // an unreadable old copy held no table to compare
	return !reflect.DeepEqual(before["build-system"], after["build-system"])
}

// goVersionDiffers reports whether two copies of a go.mod or go.work hold different go or
// toolchain lines: the two the go command reads to pick the toolchain it downloads and runs. A
// changed requirement is no difference.
func goVersionDiffers(old, updated []byte) bool {
	return goVersionLines(old) != goVersionLines(updated)
}

func goVersionLines(data []byte) string {
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "//")
		if fields := strings.Fields(line); len(fields) > 0 && (fields[0] == "go" || fields[0] == "toolchain") {
			lines = append(lines, strings.Join(fields, " "))
		}
	}
	return strings.Join(lines, "\n")
}

// namedCommands is the object under key of a package.json or deno.json with its keys sorted and
// its values compact, "" when it has none or an empty one. The key is matched exactly and its
// last copy wins, as npm reads it. ok is false when data is not a JSON object.
func namedCommands(data []byte, key string) (scripts string, ok bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil || top == nil {
		return "", false
	}
	raw, has := top[key]
	if !has {
		return "", true
	}
	var named map[string]json.RawMessage
	if json.Unmarshal(raw, &named) != nil { // not an object: compared as it is written
		var compact bytes.Buffer
		if json.Compact(&compact, raw) != nil {
			return "", false
		}
		return compact.String(), true
	}
	if len(named) == 0 {
		return "", true
	}
	sorted, err := json.Marshal(named)
	if err != nil {
		return "", false
	}
	return string(sorted), true
}

// Between is the Content of a change between two revisions, given at, which reads one file as one
// revision holds it. A file the change adds has no old copy to read.
func Between(oldRev, newRev string, at func(rev, path string) ([]byte, bool)) Content {
	return func(change gitdiff.Change) (old, updated []byte, ok bool) {
		if updated, ok = at(newRev, change.Path); !ok {
			return nil, nil, false
		}
		if change.Status != "" && change.Status[0] == 'A' {
			return nil, updated, true
		}
		from := change.OldPath
		if from == "" {
			from = change.Path
		}
		old, ok = at(oldRev, from)
		return old, updated, ok
	}
}

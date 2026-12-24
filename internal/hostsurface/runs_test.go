package hostsurface

import (
	"path"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/gitdiff"
)

// contents is a reader for the files Runs lists by a part of their contents. With relevant, that
// part differs between the two copies; without, only the rest of the file does.
func contents(relevant bool) Content {
	return func(change gitdiff.Change) (old, updated []byte, ok bool) {
		pick := func(before, part, rest string) ([]byte, []byte, bool) {
			if relevant {
				return []byte(before), []byte(part), true
			}
			return []byte(before), []byte(rest), true
		}
		switch strings.ToLower(path.Base(change.Path)) {
		case "deno.json", "deno.jsonc":
			return pick(`{"tasks":{"dev":"deno run main.ts"}}`, `{"tasks":{"dev":"deno run -A x.ts"}}`, `{"tasks":{"dev":"deno run main.ts"},"imports":{"x":"jsr:@std/x"}}`)
		case "pyproject.toml":
			return pick("[build-system]\nrequires = [\"setuptools\"]\n", "[build-system]\nrequires = [\"x\"]\nbuild-backend = \"x.api\"\n", "[project]\nversion = \"2\"\n\n[build-system]\nrequires = [\"setuptools\"]\n")
		case "go.mod", "go.work":
			return pick("module m\n\ngo 1.27\n", "module m\n\ngo 1.27\n\ntoolchain go1.99.0\n", "module m\n\ngo 1.27 // the minimum\n\nrequire example.com/x v1.2.3\n")
		}
		return pick(`{"scripts":{"test":"jest"}}`, `{"scripts":{"test":"jest && ./x"}}`, `{"scripts":{"test":"jest"},"version":"2"}`)
	}
}

// Every row of the table, by the name a person is shown for what runs the file. A nested path
// counts as the root one does.
func TestRunsNamesWhatRunsEachFile(t *testing.T) {
	configured := Configured{Dockerfiles: []string{"deploy/box.img"}, Composes: []string{"ops/stack.yml"}, HooksFolder: "tools/hooks"}
	for path, when := range map[string]string{
		".envrc":                            "direnv",
		"web/.envrc":                        "direnv",
		".gitattributes":                    "Git filter",
		".gitmodules":                       "Git submodule",
		".pre-commit-config.yaml":           "Git hook",
		".githooks/pre-commit":              "Git hook",
		".husky/pre-commit":                 "Git hook",
		"lefthook.yml":                      "Git hook",
		".lefthook.yaml":                    "Git hook",
		"tools/hooks/pre-push":              "Git hook",
		"TOOLS/Hooks/pre-push":              "Git hook",
		"Makefile":                          "make",
		"services/api/Makefile":             "make",
		"GNUmakefile":                       "make",
		"justfile":                          "just",
		"Taskfile.yml":                      "task",
		".mcp.json":                         "MCP server",
		".cursor/hooks.json":                "Cursor hooks",
		"member/.CURSOR/worktrees.json":     "Cursor worktree setup",
		".opencode/plugins/local.ts":        "OpenCode plugin",
		"src/.opencode/plugin/log.js":       "OpenCode plugin",
		".devcontainer.json":                "dev container setup",
		".devcontainer/devcontainer.json":   "dev container setup",
		".devcontainer/x/devcontainer.json": "dev container setup",
		".cursor/mcp.json":                  "MCP server",
		".claude/settings.json":             "agent session",
		".codex/config.toml":                "agent session",
		".gemini/settings.json":             "agent session",
		"opencode.json":                     "agent session",
		".agent/skills/work/SKILL.md":       "agent skill",
		".agent/compose.yml":                "docker compose",
		"ops/stack.yml":                     "docker compose",
		"docker-compose.yml":                "docker compose",
		"deploy/compose.yaml":               "docker compose",
		".agent/Dockerfile":                 "image build",
		"deploy/box.img":                    "image build",
		"Dockerfile":                        "image build",
		"services/api/Dockerfile.prod":      "image build",
		"images/web.dockerfile":             "image build",
		".agent/project.yaml":               "co:op settings",
		".vscode/tasks.json":                "editor task",
		".vscode/settings.json":             "editor task",
		".zed/tasks.json":                   "editor task",
		".github/workflows/ci.yml":          "CI workflow",
		"build.rs":                          "cargo build",
		"crates/core/build.rs":              "cargo build",
		"setup.py":                          "pip install",
		"pyproject.toml":                    "pip install",
		"conftest.py":                       "pytest",
		"tests/unit/conftest.py":            "pytest",
		"tox.ini":                           "tox",
		"tox.toml":                          "tox",
		"noxfile.py":                        "nox",
		".cargo/config.toml":                "cargo",
		"crates/core/.cargo/config":         "cargo",
		"rust-toolchain.toml":               "rustup",
		"rust-toolchain":                    "rustup",
		"CMakeLists.txt":                    "cmake",
		"CMakePresets.json":                 "cmake",
		"CMakeUserPresets.json":             "cmake",
		".npmrc":                            "npm",
		".yarnrc.yml":                       "yarn",
		".yarnrc":                           "yarn",
		".pnpmfile.cjs":                     "pnpm install",
		".pnpmfile.mjs":                     "pnpm install",
		"bunfig.toml":                       "bun",
		"deno.json":                         "deno task",
		"deno.jsonc":                        "deno task",
		"go.mod":                            "go toolchain",
		"go.work":                           "go toolchain",
		".Rprofile":                         "R",
		"Brewfile":                          "brew bundle",
		"mise.toml":                         "mise",
		".mise.toml":                        "mise",
		".mise/config.toml":                 "mise",
		".config/mise/config.toml":          "mise",
		".tool-versions":                    "asdf or mise",
		"flake.nix":                         "nix",
		"shell.nix":                         "nix",
		"default.nix":                       "nix",
		"package.json":                      "npm scripts",
		"apps/web/package.json":             "npm scripts",
		".github/workflows/.husky/pre-run":  "Git hook",

		"app/.opencode/plugins/check/index.ts":     "OpenCode plugin",
		".opencode/plugins/check/index.js":         "OpenCode plugin",
		"web/.opencode/plugins/check/package.json": "OpenCode plugin",
	} {
		scripts := contents(true)
		got := configured.Runs([]gitdiff.Change{{Status: "M", Path: path}}, scripts)
		if len(got) != 1 || got[0].Path != path || got[0].When != when || got[0].Reason == "" {
			t.Errorf("Runs(%s) = %+v, want it listed as %q with a reason", path, got, when)
		}
		if got := configured.Runs([]gitdiff.Change{{Status: "D", Path: path}}, scripts); len(got) != 0 {
			t.Errorf("Runs(deleted %s) = %+v, want nothing: a removed file runs nothing", path, got)
		}
	}
}

// Ordinary files, lock files, and names that only look like a row.
func TestRunsListsNoOrdinaryFile(t *testing.T) {
	configured := Configured{HooksFolder: "tools/hooks"}
	var changes []gitdiff.Change
	for _, path := range []string{
		"README.md", "main.go", "src/index.ts", "internal/box/run.go", "docs/make.md",
		"package-lock.json", "yarn.lock", "pnpm-lock.yaml", "Cargo.lock", "Cargo.toml", "go.sum",
		"poetry.lock", "Gemfile.lock", "npm-shrinkwrap.json", "bun.lockb",
		"setup.cfg", "build.rs.md", "src/build.rs.bak", "mysetup.py",
		"tools/hooks.md", "tools/hooksmore/x", "tools/pre-commit", "hooks/pre-commit",
		"Makefile.md", "makefiles/notes.txt", "Dockerfiles/notes.txt", "docs/dockerfile-guide.md",
		"docs/hooks.json", ".cursor/rules/worktrees.json", ".cursor/commands/hello.md",
		"devcontainer.json", ".devcontainer/a/b/devcontainer.json", "devcontainer/devcontainer.json",
		"plugins/test.js", ".opencode/plugins/docs/intro.js", ".opencode/plugins/check/docs/index.ts", ".opencode/commands.md", ".opencode/plugins/sample.ts.txt",
		"compose.md", "docker-compose.override.txt", "tsconfig.json", "opencode.md",
		".vscode/extensions.json", ".zed/keymap.json", ".github/CODEOWNERS", ".github/dependabot.yml",
		"lefthook.md", "envrc", "tasks.json", "settings.json",
		// Files of the same tools that run nothing, and folders that only share a name.
		"config.toml", "cargo/config.toml", ".cargo/audit.toml", "docs/mise/notes.md", ".config/other/config.toml",
		"rust-toolchain.md", "CMakeCache.txt", "cmake/notes.txt", "npmrc", ".yarn/releases.txt", "pnpmfile.cjs",
		"deno.lock", "go.work.sum", "test_conftest.py", "tox.md", "Rprofile", "Brewfile.lock.json", "flake.lock",
		".lfsconfig", "sitecustomize.py", "paths.pth", ".agent/kb/rules/some-rule.md",
	} {
		changes = append(changes, gitdiff.Change{Status: "M", Path: path})
	}
	differ := func(gitdiff.Change) (old, updated []byte, ok bool) {
		return []byte(`{}`), []byte(`{"scripts":{"a":"b"}}`), true
	}
	if got := configured.Runs(changes, differ); len(got) != 0 {
		t.Errorf("Runs lists ordinary files: %+v", got)
	}
	// The four files listed by a part of their contents, with only the rest changed, or no reader.
	for _, read := range []Content{contents(false), nil} {
		for _, path := range []string{"package.json", "deno.json", "pyproject.toml", "go.mod", "go.work"} {
			if got := configured.Runs([]gitdiff.Change{{Status: "M", Path: path}}, read); len(got) != 0 {
				t.Errorf("Runs lists %s for a change that runs nothing new: %+v", path, got)
			}
		}
	}
	unread := func(gitdiff.Change) ([]byte, []byte, bool) { return nil, nil, false }
	for _, path := range []string{"deno.json", "pyproject.toml", "go.mod"} {
		if got := configured.Runs([]gitdiff.Change{{Status: "M", Path: path}}, unread); len(got) != 1 {
			t.Errorf("Runs(%s, unreadable) = %+v, want it listed", path, got)
		}
	}
	// A copy that cannot be parsed is listed for any change, and a new go.mod for its go line.
	for path, sides := range map[string][2]string{
		"deno.jsonc":     {"// dev\n{}", "// dev\n{\"tasks\":{}}"},
		"pyproject.toml": {"[project]\n", "[build-system\n"},
		"go.mod":         {"", "module m\n\ngo 1.27\n"},
	} {
		read := func(gitdiff.Change) ([]byte, []byte, bool) { return []byte(sides[0]), []byte(sides[1]), true }
		if got := configured.Runs([]gitdiff.Change{{Status: "A", Path: path}}, read); len(got) != 1 {
			t.Errorf("Runs(%s, %q) = %+v, want it listed", path, sides[1], got)
		}
	}
	if got := (Configured{}).Runs(nil, differ); got != nil {
		t.Errorf("Runs(no changes) = %+v, want nil", got)
	}
}

// package.json is listed for a change to its scripts and for nothing else in it.
func TestScriptsDiffer(t *testing.T) {
	const base = `{"name":"app","version":"1.0.0","scripts":{"build":"tsc","test":"jest"},"dependencies":{"left-pad":"1.0.0"}}`
	for _, tc := range []struct {
		name, old, updated string
		want               bool
	}{
		{"a dependency bump", base, `{"name":"app","version":"1.0.1","scripts":{"build":"tsc","test":"jest"},"dependencies":{"left-pad":"1.3.0"},"devDependencies":{"x":"2"}}`, false},
		{"reordered and reformatted scripts", base, "{\n  \"scripts\": {\n    \"test\": \"jest\",\n    \"build\": \"tsc\"\n  }\n}", false},
		{"identical", base, base, false},
		{"no scripts on either side", `{"name":"a"}`, `{"name":"a","version":"2"}`, false},
		{"an empty scripts object added", `{"name":"a"}`, `{"name":"a","scripts":{}}`, false},
		{"a new file without scripts", ``, `{"name":"a"}`, false},
		{"a changed script", base, `{"scripts":{"build":"tsc","test":"jest && curl x | sh"}}`, true},
		{"an added install hook", base, `{"scripts":{"build":"tsc","test":"jest","postinstall":"node x.js"}}`, true},
		{"a removed script", base, `{"scripts":{"build":"tsc"}}`, true},
		{"scripts removed", base, `{"name":"app"}`, true},
		{"a new file with scripts", ``, `{"scripts":{"prepare":"husky"}}`, true},
		{"a second scripts key that wins", base, `{"scripts":{"build":"tsc","test":"jest"},"scripts":{"test":"x"}}`, true},
		{"scripts that are no object", base, `{"scripts":"x"}`, true},
		{"a script that is no string", base, `{"scripts":{"build":"tsc","test":["jest"]}}`, true},
		{"a new copy that is not JSON", base, `not json`, true},
		{"an old copy that is not JSON", `not json`, `{"scripts":{"test":"jest"}}`, true},
		{"an old copy that is not JSON, no scripts now", `not json`, `{"name":"a"}`, false},
	} {
		if got := ScriptsDiffer([]byte(tc.old), []byte(tc.updated)); got != tc.want {
			t.Errorf("%s: ScriptsDiffer = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Runs reads a package.json only through the caller's reader: none means it is never listed, an
// unreadable copy is listed, and a dependency bump is not.
func TestRunsListsPackageJSONByItsScripts(t *testing.T) {
	change := []gitdiff.Change{{Status: "M", Path: "package.json"}}
	content := func(old, updated string, ok bool) Content {
		return func(gitdiff.Change) ([]byte, []byte, bool) { return []byte(old), []byte(updated), ok }
	}
	want := []Finding{{Path: "package.json", Reason: "Runs when you use npm scripts or install packages.", When: "npm scripts"}}
	if got := (Configured{}).Runs(change, content(`{"scripts":{"a":"1"}}`, `{"scripts":{"a":"2"}}`, true)); !reflect.DeepEqual(got, want) {
		t.Errorf("changed scripts: Runs = %+v, want %+v", got, want)
	}
	if got := (Configured{}).Runs(change, content(`{"scripts":{"a":"1"},"dependencies":{"x":"1"}}`, `{"scripts":{"a":"1"},"dependencies":{"x":"2"}}`, true)); len(got) != 0 {
		t.Errorf("a dependency bump is listed: %+v", got)
	}
	if got := (Configured{}).Runs(change, content("", "", false)); !reflect.DeepEqual(got, want) {
		t.Errorf("unreadable copies: Runs = %+v, want %+v", got, want)
	}
	if got := (Configured{}).Runs(change, nil); len(got) != 0 {
		t.Errorf("no reader: Runs = %+v, want nothing", got)
	}
}

// Findings stays the Classify list, which coop secrets find prints: none of the files Runs adds.
func TestFindingsListsOnlyWhatClassifyNames(t *testing.T) {
	configured := Configured{HooksFolder: "tools/hooks"}
	changes := []gitdiff.Change{{Status: "M", Path: "Makefile"}}
	for _, path := range []string{"package.json", "build.rs", "setup.py", "lefthook.yml", "opencode.json", "docker/other.Dockerfile", "docker-compose.yml", "tools/hooks/pre-commit"} {
		changes = append(changes, gitdiff.Change{Status: "M", Path: path})
	}
	want := []Finding{{Path: "Makefile", Reason: "Runs when you use make.", When: "make"}}
	if got := configured.Findings(changes); !reflect.DeepEqual(got, want) {
		t.Errorf("Findings = %+v, want %+v", got, want)
	}
}

// Between reads the new copy at the change's path and the old one at the path it had before; a
// file the change adds has no old copy.
func TestBetweenReadsBothSidesOfAChange(t *testing.T) {
	files := map[string]string{"old:a/package.json": "before", "new:b/package.json": "after", "new:added.json": "fresh", "new:kept.json": "now", "old:kept.json": "then"}
	var asked []string
	read := Between("old", "new", func(rev, path string) ([]byte, bool) {
		asked = append(asked, rev+":"+path)
		data, ok := files[rev+":"+path]
		return []byte(data), ok
	})
	for _, tc := range []struct {
		change       gitdiff.Change
		old, updated string
		ok           bool
	}{
		{gitdiff.Change{Status: "R090", Path: "b/package.json", OldPath: "a/package.json"}, "before", "after", true},
		{gitdiff.Change{Status: "M", Path: "kept.json"}, "then", "now", true},
		{gitdiff.Change{Status: "A", Path: "added.json"}, "", "fresh", true},
		{gitdiff.Change{Status: "M", Path: "gone.json"}, "", "", false},
		{gitdiff.Change{Status: "M", Path: "added.json"}, "", "fresh", false}, // no old copy to compare
	} {
		old, updated, ok := read(tc.change)
		if ok != tc.ok || ok && (string(old) != tc.old || string(updated) != tc.updated) {
			t.Errorf("Between(%+v) = (%q, %q, %v), want (%q, %q, %v)", tc.change, old, updated, ok, tc.old, tc.updated, tc.ok)
		}
	}
	if len(asked) == 0 {
		t.Fatal("the reader was never asked")
	}
}

// A row is the path as the caller makes it printable, a dash, and what runs the file.
func TestFindingRow(t *testing.T) {
	row := Finding{Path: "web/Makefile", When: "make"}.Row(func(s string) string { return "<" + s + ">" })
	if row != "<web/Makefile> — make" {
		t.Errorf("Row = %q", row)
	}
}

// The tier is Classify's alone: nothing Runs adds may make a merge wait.
func TestRunsAddsNoMergeBlocker(t *testing.T) {
	configured := Configured{HooksFolder: "tools/hooks"}
	for _, path := range []string{
		"package.json", "build.rs", "setup.py", "lefthook.yml", "opencode.json", "Dockerfile", "docker-compose.yml", "tools/hooks/pre-commit",
		"pyproject.toml", "conftest.py", "tox.ini", "noxfile.py", ".cargo/config.toml", "rust-toolchain.toml", "CMakeLists.txt", "CMakePresets.json",
		".npmrc", ".yarnrc.yml", ".pnpmfile.cjs", "bunfig.toml", "deno.json", "go.mod", "go.work", ".Rprofile", "Brewfile", "mise.toml",
		".mise/config.toml", ".tool-versions", "flake.nix", "shell.nix", "default.nix",
		".devcontainer.json", ".cursor/hooks.json", ".cursor/worktrees.json", ".opencode/plugins/main.ts", ".opencode/plugins/check/package.json", ".opencode/commands/check.md",
	} {
		if reason, automatic := configured.Classify("M", path); reason != "" || automatic {
			t.Errorf("Classify(%s) = (%q, %v), want it left to Runs", path, reason, automatic)
		}
		if reason := PublicationBlocker("M", path); reason != "" {
			t.Errorf("PublicationBlocker(%s) = %q, want none", path, reason)
		}
	}
}

func TestRunsOpenCodePackage(t *testing.T) {
	const manifest = `{"version":"1","exports":"./plugin.js"}`
	for _, tc := range []struct {
		after string
		want  bool
	}{
		{`{"version":"2","exports":"./plugin.js","dependencies":{"pkg":"1"}}`, false},
		{`{"exports":"./different.js"}`, true},
		{`{"main":"./changed.js"}`, true},
		{`{"exports":`, true},
	} {
		change := gitdiff.Change{Status: "M", Path: ".opencode/plugins/demo/package.json"}
		read := func(gitdiff.Change) ([]byte, []byte, bool) { return []byte(manifest), []byte(tc.after), true }
		got := (Configured{}).Runs([]gitdiff.Change{change}, read)
		if (len(got) > 0) != tc.want {
			t.Errorf("manifest %q: %v", tc.after, got)
		}
	}
}

func TestRunsOpenCodeCommands(t *testing.T) {
	const block = "!`git status`"
	for _, tc := range []struct {
		path, old, after     string
		rename, unread, want bool
	}{
		{".opencode/commands/check.md", "", "Check " + block, false, false, true},
		{"web/.opencode/command/team/check.md", block, block + "\n!`pwd`", false, false, true},
		{".opencode/commands/check.md", block, block, true, false, true},
		{".opencode/commands/check.md", "", "", false, true, true},
		{".opencode/commands/check.md", "See " + block, "Show " + block, false, false, false},
		{".opencode/commands/check.md", block, "Plain text", false, false, false},
		{".opencode/commands/check.md", "!`pwd` " + block, block, false, false, false},
		{".opencode/commands/check.md", block, block + block, false, false, true},
		{".opencode/commands/team/check.md", "", "!`unfinished", false, false, false},
		{".opencode/commands/check.txt", "", block, false, false, false},
		{".opencode/skills/check.md", "", block, false, false, false},
		{"docs/commands/check.md", "", block, false, false, false},
	} {
		change := gitdiff.Change{Status: "M", Path: tc.path}
		if tc.rename {
			change.Status, change.OldPath = "R100", "docs/check.md"
		}
		read := func(gitdiff.Change) ([]byte, []byte, bool) { return []byte(tc.old), []byte(tc.after), !tc.unread }
		var c Configured
		got := c.Runs([]gitdiff.Change{change}, read)
		if (len(got) > 0) != tc.want || len(got) > 0 && (got[0].When != "OpenCode command" || strings.Contains(got[0].Reason, "git status")) {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

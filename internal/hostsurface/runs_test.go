package hostsurface

import (
	"reflect"
	"testing"

	"github.com/AndrewDryga/coop/internal/gitdiff"
)

// Every row of the table, by the name a person is shown for what runs the file. A nested path
// counts as the root one does.
func TestRunsNamesWhatRunsEachFile(t *testing.T) {
	configured := Configured{Dockerfiles: []string{"deploy/box.img"}, Composes: []string{"ops/stack.yml"}, HooksFolder: "tools/hooks"}
	for path, when := range map[string]string{
		".envrc":                           "direnv",
		"web/.envrc":                       "direnv",
		".gitattributes":                   "Git filter",
		".gitmodules":                      "Git submodule",
		".pre-commit-config.yaml":          "Git hook",
		".githooks/pre-commit":             "Git hook",
		".husky/pre-commit":                "Git hook",
		"lefthook.yml":                     "Git hook",
		".lefthook.yaml":                   "Git hook",
		"tools/hooks/pre-push":             "Git hook",
		"TOOLS/Hooks/pre-push":             "Git hook",
		"Makefile":                         "make",
		"services/api/Makefile":            "make",
		"GNUmakefile":                      "make",
		"justfile":                         "just",
		"Taskfile.yml":                     "task",
		".mcp.json":                        "MCP server",
		".cursor/mcp.json":                 "MCP server",
		".claude/settings.json":            "agent session",
		".codex/config.toml":               "agent session",
		".gemini/settings.json":            "agent session",
		"opencode.json":                    "agent session",
		".agent/skills/work/SKILL.md":      "agent skill",
		".agent/compose.yml":               "docker compose",
		"ops/stack.yml":                    "docker compose",
		"docker-compose.yml":               "docker compose",
		"deploy/compose.yaml":              "docker compose",
		".agent/Dockerfile":                "image build",
		"deploy/box.img":                   "image build",
		"Dockerfile":                       "image build",
		"services/api/Dockerfile.prod":     "image build",
		"images/web.dockerfile":            "image build",
		".agent/project.yaml":              "co:op settings",
		".vscode/tasks.json":               "editor task",
		".vscode/settings.json":            "editor task",
		".zed/tasks.json":                  "editor task",
		".github/workflows/ci.yml":         "CI workflow",
		"build.rs":                         "cargo build",
		"crates/core/build.rs":             "cargo build",
		"setup.py":                         "pip install",
		"package.json":                     "npm scripts",
		"apps/web/package.json":            "npm scripts",
		".github/workflows/.husky/pre-run": "Git hook",
	} {
		scripts := func(gitdiff.Change) (old, updated []byte, ok bool) {
			return []byte(`{"scripts":{"test":"jest"}}`), []byte(`{"scripts":{"test":"jest && ./x"}}`), true
		}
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
		"package-lock.json", "yarn.lock", "pnpm-lock.yaml", "Cargo.lock", "Cargo.toml", "go.sum", "go.mod",
		"poetry.lock", "Gemfile.lock", "npm-shrinkwrap.json", "bun.lockb",
		"setup.cfg", "pyproject.toml", "build.rs.md", "src/build.rs.bak", "mysetup.py",
		"tools/hooks.md", "tools/hooksmore/x", "tools/pre-commit", "hooks/pre-commit",
		"Makefile.md", "makefiles/notes.txt", "Dockerfiles/notes.txt", "docs/dockerfile-guide.md",
		"compose.md", "docker-compose.override.txt", "tsconfig.json", "opencode.md",
		".vscode/extensions.json", ".zed/keymap.json", ".github/CODEOWNERS", ".github/dependabot.yml",
		"lefthook.md", "envrc", "tasks.json", "settings.json",
	} {
		changes = append(changes, gitdiff.Change{Status: "M", Path: path})
	}
	differ := func(gitdiff.Change) (old, updated []byte, ok bool) {
		return []byte(`{}`), []byte(`{"scripts":{"a":"b"}}`), true
	}
	if got := configured.Runs(changes, differ); len(got) != 0 {
		t.Errorf("Runs lists ordinary files: %+v", got)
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
	for _, path := range []string{"package.json", "build.rs", "setup.py", "lefthook.yml", "opencode.json", "Dockerfile", "docker-compose.yml", "tools/hooks/pre-commit"} {
		if reason, automatic := configured.Classify("M", path); reason != "" || automatic {
			t.Errorf("Classify(%s) = (%q, %v), want it left to Runs", path, reason, automatic)
		}
		if reason := PublicationBlocker("M", path); reason != "" {
			t.Errorf("PublicationBlocker(%s) = %q, want none", path, reason)
		}
	}
}

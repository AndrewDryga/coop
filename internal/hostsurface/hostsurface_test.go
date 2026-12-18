package hostsurface

import (
	"github.com/AndrewDryga/coop/internal/gitdiff"
	"strings"
	"testing"
)

func TestClassifyNamesTheActionThatRunsIt(t *testing.T) {
	for p, want := range map[string]string{
		".envrc":                             "direnv",
		".gitattributes":                     "Git filters",
		".githooks/pre-commit":               "Git operations",
		"tools/githooks/post-checkout":       "Git operations",
		".husky/pre-push":                    "Git operations",
		".pre-commit-config.yaml":            "Git commits",
		"Makefile":                           "make",
		"sub/GNUmakefile":                    "make",
		"justfile":                           "just",
		".mcp.json":                          "MCP server",
		".claude/settings.json":              "Claude Code hooks",
		".claude/hooks/stop-guard.sh":        "Claude Code hooks",
		".claude/commands/deploy.md":         "commands or skills",
		".codex/config.toml":                 "agent configuration",
		".gemini/settings.json":              "agent configuration",
		".grok/hooks/stop.sh":                "agent configuration",
		".agents/mcp_config.json":            "agent configuration",
		"sub/.grok/skills/deploy/SKILL.md":   "agent configuration",
		".agent/skills/sweep/queue-guard.sh": "uses the skill",
		".agent/compose.yml":                 "Starts containers",
		".agent/Dockerfile":                  "build the box",
		".agent/project.yaml":                "co:op settings",
		"sub/.agent/project.yaml":            "co:op settings",
		".vscode/tasks.json":                 "VS Code",
		".zed/tasks.json":                    "Zed",
		".idea/runConfigurations/x.xml":      "run by your IDE",
		".github/workflows/ci.yml":           "CI",
	} {
		if got, _ := Classify("M", p); !strings.Contains(got, want) {
			t.Errorf("Classify(%q) = %q, want it to mention %q", p, got, want)
		}
	}
	for _, p := range []string{"main.go", "docs/README.md", "scripts/deploy.sh", ".agent/tasks/README.md", ".agent/kb/card.md", ".agentish/project.yaml", ".grokish/hooks/stop.sh", ".githooksish/pre-commit", "internal/box/run.go", "package.json", "package-lock.json", ".vscode/extensions.json"} {
		if got, _ := Classify("M", p); got != "" {
			t.Errorf("Classify(%q) = %q, want nothing: ordinary files are not surfaces", p, got)
		}
	}
	if got, _ := Classify("D", ".githooks/pre-commit"); got != "" {
		t.Errorf("a deleted hook cannot run anything, got %q", got)
	}
	// Surfaces that run by themselves block a fork merge; ones you run deliberately only flag.
	for p, automatic := range map[string]bool{".githooks/pre-commit": true, ".claude/settings.json": true, ".grok/hooks/stop.sh": true, ".agent/compose.yml": true, ".envrc": true, "Makefile": false, "justfile": false} {
		if _, got := Classify("M", p); got != automatic {
			t.Errorf("Classify(%q) automatic = %v, want %v", p, got, automatic)
		}
	}
}

// Every spelling a case-insensitive disk resolves to a surface is that surface: a commit can name
// .GITATTRIBUTES, and a Mac checks it out as the .gitattributes Git reads.
func TestClassifyJudgesEverySpelling(t *testing.T) {
	for p, want := range map[string]string{
		".GITATTRIBUTES":           "Git filters",
		".AGENT/Compose.yml":       "Starts containers",
		".agent/DOCKERFILE":        "build the box",
		"MAKEFILE":                 "make",
		".Claude/Settings.json":    "Claude Code hooks",
		".GROK/Hooks/stop.sh":      "agent configuration",
		".GitHub/Workflows/ci.yml": "CI",
		".git\u200battributes":     "Git filters",
	} {
		if got, _ := Classify("M", p); !strings.Contains(got, want) {
			t.Errorf("Classify(%q) = %q, want it to mention %q", p, got, want)
		}
	}
}

func TestFindingsReadsNameStatusAndKeepsRenameTargets(t *testing.T) {
	changes := []gitdiff.Change{
		{Status: "M", Path: "main.go"}, {Status: "A", Path: ".githooks/pre-commit"},
		{Status: "R100", OldPath: "old.mk", Path: "Makefile"}, {Status: "D", Path: ".envrc"},
		{Status: "M", Path: ".claude/settings.json"}, {Status: "M", Path: ".claude/settings.json"},
	}
	got := Configured{}.Findings(changes)
	if len(got) != 3 || got[0].Path != ".claude/settings.json" || got[1].Path != ".githooks/pre-commit" || got[2].Path != "Makefile" {
		t.Fatalf("Findings = %+v; want the hook, the settings file (once) and the renamed Makefile, sorted", got)
	}
	if (Configured{}).Findings(nil) != nil {
		t.Fatal("empty listing must yield nothing")
	}
}

func TestPublicationAllowsCIWithoutChangingLocalForkProtection(t *testing.T) {
	for _, p := range []string{".github/workflows/ci.yml", ".GitHub/Workflows/ci.yml", ".git\u200bhub/workflows/ci.yml"} {
		if got := PublicationBlocker("M", p); got != "" {
			t.Errorf("authorized CI publication blocked: %q", got)
		}
		if reason, automatic := Classify("M", p); reason == "" || !automatic {
			t.Errorf("local fork protection changed: reason=%q automatic=%v", reason, automatic)
		}
	}
	for _, p := range []string{".envrc", ".github/workflows/.ENVRC", ".github/workflows/.git\u200battributes", ".github/workflows/.githooks/pre-commit", ".github/workflows/.claude/settings.json", ".github/workflows/.agent/project.yaml"} {
		if got := PublicationBlocker("A", p); got == "" {
			t.Errorf("local execution was allowed: %q", p)
		}
	}
}

// project.yaml may point box.dockerfile, box.compose and review.compose anywhere in the repository;
// the files it names run on your machine as the .agent defaults do, in every spelling.
func TestConfiguredBoxInputsAreAutomaticSurfaces(t *testing.T) {
	configured := Configured{Dockerfiles: []string{"deploy/box.Dockerfile"}, Composes: []string{"ops/stack.yml", ".agent/review-compose.yml", ""}}
	for p, want := range map[string]string{
		"deploy/box.Dockerfile":     "build the box",
		"Deploy/BOX.dockerfile":     "build the box",
		"ops/stack.yml":             "Starts containers",
		".agent/review-compose.yml": "Starts containers",
		".agent/compose.yml":        "Starts containers",
	} {
		if reason, automatic := configured.Classify("M", p); !strings.Contains(reason, want) || !automatic {
			t.Errorf("Configured.Classify(%q) = %q, %v; want an automatic surface that mentions %q", p, reason, automatic, want)
		}
	}
	for _, p := range []string{"ops/other.yml", "deploy/Dockerfile.old", "main.go"} {
		if reason, _ := configured.Classify("M", p); reason != "" {
			t.Errorf("Configured.Classify(%q) = %q, want nothing", p, reason)
		}
	}
	if reason, _ := configured.Classify("D", "ops/stack.yml"); reason != "" {
		t.Errorf("a deleted compose file cannot run anything, got %q", reason)
	}
	if reason, _ := Classify("M", "ops/stack.yml"); reason != "" {
		t.Errorf("without the project's settings ops/stack.yml = %q, want nothing", reason)
	}
	got := configured.Findings([]gitdiff.Change{{Status: "A", Path: "ops/stack.yml"}})
	if len(got) != 1 || got[0].Path != "ops/stack.yml" {
		t.Errorf("Configured.Findings = %+v, want the configured compose file", got)
	}
}

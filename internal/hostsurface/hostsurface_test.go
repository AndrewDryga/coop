package hostsurface

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/gitdiff"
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

func TestClaudeHostFile(t *testing.T) {
	for path, want := range map[string]string{
		".claude/settings.json":             claudeSettingsTrigger,
		".claude/settings.local.json":       claudeSettingsTrigger,
		".CLAUDE/Settings.JSON":             claudeSettingsTrigger, // a Mac's disk opens the same file
		".claude/hooks/commit-gate.sh":      claudeHookTrigger,
		".claude/hooks/lib/common.sh":       claudeHookTrigger,
		".mcp.json":                         claudeMCPTrigger,
		".MCP.json":                         claudeMCPTrigger,
		"sub/.mcp.json":                     "",
		".claude/.mcp.json":                 "",
		".claude":                           "",
		".claude/hooks":                     "", // the folder itself is no file to review
		".claude/settings.json.bak":         "",
		".claude/skills/review/SKILL.md":    "",
		".claude/worktrees/a/.claude/x":     "",
		".claude/agents/coop-thinker.md":    "",
		"sub/.claude/settings.json":         "", // only the project's root
		".claude/worktrees/a/settings.json": "",
		"settings.json":                     "",
	} {
		got, ok := ClaudeHostFile(path)
		if got != want || ok != (want != "") {
			t.Errorf("ClaudeHostFile(%q) = %q, %v; want %q", path, got, ok, want)
		}
	}
}

func TestReadClaudeCommands(t *testing.T) {
	for command, want := range map[string]string{
		`"$CLAUDE_PROJECT_DIR"/.claude/hooks/commit-gate.sh`: ".claude/hooks/commit-gate.sh",
		`$CLAUDE_PROJECT_DIR/scripts/hook.sh --flag`:         "scripts/hook.sh",
		`"$CLAUDE_PROJECT_DIR/scripts/my hook.sh" x`:         "scripts/my hook.sh",
		`"${CLAUDE_PROJECT_DIR}/scripts/hook.sh"`:            "scripts/hook.sh",
		`./scripts/hook.sh`:                                  "scripts/hook.sh",
		`scripts/hook.sh arg`:                                "scripts/hook.sh",
		`'scripts/hook.sh'`:                                  "scripts/hook.sh",
		`bash scripts/hook.sh`:                               "scripts/hook.sh",
		`sh hook.sh`:                                         "hook.sh",
		`bash -e "$CLAUDE_PROJECT_DIR/tools/x.sh"`:           "tools/x.sh",
		`node tools/hook.js`:                                 "tools/hook.js",
		`python3 -u tools/hook.py`:                           "tools/hook.py",
		`/usr/bin/env bash scripts/hook.sh`:                  "scripts/hook.sh",
		`/bin/bash scripts/hook.sh`:                          "scripts/hook.sh",
		`FOO=1 BAR=2 ./scripts/hook.sh`:                      "scripts/hook.sh",
		`/opt/tools/hook`:                                    "/opt/tools/hook", // the caller drops a path outside the project
		`a/../scripts/hook.sh`:                               "scripts/hook.sh",
		// Every simple command on the line.
		`scripts/hook.sh; rm -rf x`:                       "scripts/hook.sh",
		`./a.sh && ./b.sh || ./c.sh | ./d.sh & ./e.sh`:    "a.sh,b.sh,c.sh,d.sh,e.sh",
		"./a.sh\n./b.sh":                                  "a.sh,b.sh",
		`| scripts/hook.sh`:                               "scripts/hook.sh",
		`[ -f gate.sh ] && ./gate.sh`:                     "gate.sh",
		`./gate.sh > /dev/null 2>&1 < in.txt`:             "gate.sh",
		`./gate.sh 2>>log # then ./not.sh`:                "gate.sh",
		`cd tools && ./check.sh`:                          "tools/check.sh",
		`cd "$CLAUDE_PROJECT_DIR/tools" && bash check.sh`: "tools/check.sh",
		`cd /opt && ./x.sh`:                               "/opt/x.sh",
		// Words before the command, and wrappers.
		`env -i A=1 -u B ./x.sh`:  "x.sh",
		`. ./lib/env.sh`:          "lib/env.sh",
		`source lib/env.sh`:       "lib/env.sh",
		`exec ./x.sh`:             "x.sh",
		`command -p ./x.sh`:       "x.sh",
		`time nohup bash x.sh`:    "x.sh",
		`A=1 exec env B=2 ./x.sh`: "x.sh",
		// Options that take a value, code given in the settings file itself, and runners.
		`bash -o pipefail x.sh`:               "x.sh",
		`bash -eu -o pipefail -- x.sh arg`:    "x.sh",
		`python -W ignore x.py`:               "x.py",
		`node --require ./tools/reg.js x.js`:  "tools/reg.js,x.js",
		`bash -c "scripts/hook.sh && ./b.sh"`: "b.sh,scripts/hook.sh",
		`sh -c 'cd tools; exec ./check.sh'`:   "tools/check.sh",
		`node -e "require('./x')"`:            "",
		`python3 -c 'print(1)'`:               "",
		`uv run tools/hook.py`:                "tools/hook.py",
		`uv run --with rich python hook.py`:   "hook.py",
		`bun run tools/hook.ts`:               "tools/hook.ts",
		`deno run --allow-read hook.ts`:       "hook.ts",
		// Nothing in the project to protect.
		`make check`:        "",
		`~/hook.sh`:         "",
		`$HOME/bin/hook`:    "",
		`bash ~/hook.sh`:    "",
		`true`:              "",
		``:                  "",
		`   `:               "",
		`echo "a; b" 'c|d'`: "",
	} {
		got := readOneCommand(t, command)
		if strings.Join(got.Targets, ",") != want || len(got.Unread) != 0 {
			t.Errorf("%q names %q (unread %q), want %q", command, got.Targets, got.Unread, want)
		}
	}
	// A command co:op cannot read to the end says so, and keeps what it did read.
	for command, want := range map[string]string{
		`python3 -m tool`:                              "",
		`$HOOK_COMMAND`:                                "",
		`"$CLAUDE_PROJECT_DIR/$NAME.sh"`:               "",
		`$CLAUDE_PROJECT_DIR/hooks/*.sh`:               "",
		`$(pwd)/hook.sh`:                               "",
		"`pwd`/hook.sh":                                "",
		`../outside.sh`:                                "",
		`$CLAUDE_PROJECT_DIR/../outside.sh`:            "",
		`"unterminated/hook.sh`:                        "",
		`scripts/*.sh`:                                 "",
		`./a.sh && (./b.sh)`:                           "a.sh,b.sh",
		`./a.sh && if true; then ./b.sh; fi; ./c.sh`:   "a.sh,b.sh,c.sh",
		`cd "$DIR" && ./x.sh; /opt/y`:                  "/opt/y",
		`./a.sh; eval "$X"`:                            "a.sh",
		`cat <<EOF`:                                    "",
		`bash -c "$CMD"`:                               "",
		`env -C tools ./x.sh`:                          "",
		`find . -name x -exec ./y.sh {} +`:             "",
		`bash -c 'bash -c "bash -c \"bash -c x.sh\""'`: "",
		// A tool npx finds in the project's node_modules, a package script and a tool of the
		// project's environment are files a box can write and no one can name.
		`npx prettier --check .`:           "",
		`npx tsx tools/hook.ts`:            "tools/hook.ts",
		`npx -y -p typescript tsx hook.ts`: "hook.ts",
		`npx`:                              "",
		`bun run lint`:                     "",
		`uv run pytest`:                    "",
		strings.Repeat("a/", 3000) + "x":   "", // longer than a command line co:op reads
	} {
		got := readOneCommand(t, command)
		if strings.Join(got.Targets, ",") != want || len(got.Unread) != 1 || len(got.Unread[0]) > 130 {
			t.Errorf("%q names %q (unread %q), want %q and one unread row", command, got.Targets, got.Unread, want)
		}
	}
	// Every place a settings file holds a command line, each once, sorted.
	all := ReadClaudeCommands([]byte(`{
		"statusLine": {"type": "command", "command": "bash .claude/status.sh"},
		"apiKeyHelper": "./bin/key",
		"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "./bin/key"}, {"type": "command", "command": "a/b.sh"}]}]},
		"env": {"command": 3},
		"permissions": {"allow": ["Bash(./not/a/command.sh)"]}
	}`))
	if want := []string{".claude/status.sh", "a/b.sh", "bin/key"}; !slices.Equal(all.Targets, want) || len(all.Unread) != 0 {
		t.Errorf("targets = %q, unread %q, want %q", all.Targets, all.Unread, want)
	}
	// Past the cap on named files the rest is said to be unread, never dropped in silence.
	var hooks []any
	for i := range maxHookTargets + 5 {
		hooks = append(hooks, map[string]any{"type": "command", "command": fmt.Sprintf("./hook-%03d.sh", i)})
	}
	body, err := json.Marshal(map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": hooks}}}})
	if err != nil {
		t.Fatal(err)
	}
	if capped := ReadClaudeCommands(body); len(capped.Targets) != maxHookTargets || len(capped.Unread) != 5 {
		t.Errorf("past the cap: %d targets, unread %q", len(capped.Targets), capped.Unread)
	}
	for _, garbage := range []string{"", "{", "[1,2", "\x00"} {
		if got := ReadClaudeCommands([]byte(garbage)); len(got.Targets)+len(got.Unread) != 0 {
			t.Errorf("%q names %+v", garbage, got)
		}
	}
}

func readOneCommand(t *testing.T, command string) ClaudeCommands {
	t.Helper()
	body, err := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{
		map[string]any{"matcher": "Bash", "hooks": []any{map[string]any{"type": "command", "command": command}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return ReadClaudeCommands(body)
}

// The MCP server list names a program and its arguments for each server, with no shell. They are
// read like one simple command of a hook.
func TestMCPServerCommandsNameProjectFiles(t *testing.T) {
	got := ReadClaudeMCPCommands([]byte(`{"mcpServers": {
		"docs":    {"command": "node", "args": ["tools/mcp/server.js", "--stdio"]},
		"direct":  {"command": "./bin/mcp-server", "args": []},
		"abs":     {"command": "/usr/local/bin/python3", "args": ["-u", "$CLAUDE_PROJECT_DIR/tools/serve.py"]},
		"shell":   {"command": "bash", "args": ["-c", "cd tools && ./run.sh"]},
		"remote":  {"type": "http", "url": "https://example.com/mcp"},
		"path":    {"command": "docker", "args": ["run", "-i", "image"]},
		"env":     {"command": "node", "args": ["${SERVER_JS}"]},
		"package": {"command": "npx", "args": ["-y", "@example/mcp"]},
		"odd":     {"command": "node", "args": [7, "tools/odd.js"]},
		"split":   {"command": "node tools/not-a-file.js"}
	}}`))
	if want := []string{"bin/mcp-server", "node tools/not-a-file.js", "tools/mcp/server.js", "tools/odd.js", "tools/run.sh", "tools/serve.py"}; !slices.Equal(got.Targets, want) {
		t.Errorf("targets = %q, want %q", got.Targets, want)
	}
	if want := []string{"node ${SERVER_JS}", "node tools/odd.js", "npx -y @example/mcp"}; !slices.Equal(got.Unread, want) {
		t.Errorf("unread = %q, want %q", got.Unread, want)
	}
	for _, garbage := range []string{"", "{", `{"mcpServers": 3}`, `{"mcpServers": {"x": 3}}`, `{"mcpServers": {"x": {"command": 3}}}`, `{"hooks": {"command": "./x.sh"}}`} {
		if got := ReadClaudeMCPCommands([]byte(garbage)); len(got.Targets)+len(got.Unread) != 0 {
			t.Errorf("%q names %+v", garbage, got)
		}
	}
	// The file's path chooses the reader, and a hook script holds no commands co:op reads.
	if got, ok := ClaudeFileCommands(".MCP.json", []byte(`{"mcpServers": {"a": {"command": "./a.sh"}}}`)); !ok || !slices.Equal(got.Targets, []string{"a.sh"}) {
		t.Errorf(".mcp.json read as %+v, %v", got, ok)
	}
	if got, ok := ClaudeFileCommands(".claude/settings.json", []byte(`{"apiKeyHelper": "./key.sh", "mcpServers": {"a": {"command": "./a.sh"}}}`)); !ok || !slices.Equal(got.Targets, []string{"a.sh", "key.sh"}) {
		t.Errorf("settings read as %+v, %v", got, ok)
	}
	if _, ok := ClaudeFileCommands(".claude/hooks/x.sh", []byte(`{}`)); ok {
		t.Error("a hook script was read for commands")
	}
}

package agent

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
)

// hasModelFlag reports whether a test command selects a model before its argument separator.
func hasModelFlag(cmd []string) bool {
	for _, a := range cmd {
		if a == "--" {
			return false
		}
		if a == "--model" || a == "-m" || strings.HasPrefix(a, "--model=") || strings.HasPrefix(a, "-m=") {
			return true
		}
	}
	return false
}

// cleanCmdEnv unsets the per-agent command and model overrides so the defaults are exercised.
func cleanCmdEnv(t *testing.T) {
	t.Helper()
	for _, e := range []string{
		"COOP_ANTIGRAVITY_CMD", "COOP_CLAUDE_CMD", "COOP_CODEX_CMD", "COOP_GROK_CMD",
		"COOP_ANTIGRAVITY_MODEL", "COOP_CLAUDE_MODEL", "COOP_CODEX_MODEL", "COOP_GROK_MODEL",
	} {
		if v, ok := os.LookupEnv(e); ok {
			os.Unsetenv(e)
			t.Cleanup(func() { os.Setenv(e, v) })
		}
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// allNativeArtifacts reports whether every client a adapter pins, on every platform, is a native
// binary the image installs read-only — the folder a background updater cannot write.
func allNativeArtifacts(a Agent) bool {
	for _, arch := range []string{"amd64", "arm64"} {
		clients := a.LockedClients(ClientPlatform{OS: "linux", Architecture: arch, Libc: "glibc"})
		if len(clients) == 0 {
			return false
		}
		for _, client := range clients {
			if client.NativeArtifact == nil {
				return false
			}
		}
	}
	return true
}

func mustLiveCredentials(t *testing.T, agent Agent) LiveCredentialSpec {
	t.Helper()
	return agent.LiveCredentials()
}

func TestRegistry(t *testing.T) {
	names := Names()
	if !slices.IsSorted(names) {
		t.Errorf("Names() = %v, want sorted registry order", names)
	}
	if want := []string{"antigravity", "claude", "codex", "grok"}; !slices.Equal(names, want) {
		t.Errorf("Names() = %v, want exactly %v", names, want)
	}
	for _, name := range []string{"antigravity", "claude", "codex", "grok"} {
		if !slices.Contains(names, name) {
			t.Errorf("Names() = %v, missing supported provider %s", names, name)
		}
	}
	if !Valid("codex") || Valid("nope") {
		t.Error("Valid: codex should be valid, nope should not")
	}
	if _, ok := Get("antigravity"); !ok {
		t.Error("Get(antigravity) missing")
	}
	if Valid("gemini") {
		t.Error("Valid(gemini): the removed Gemini CLI adapter is still registered")
	}
	if _, ok := Get("nope"); ok {
		t.Error("Get(nope) should be absent")
	}
	// Every agent carries a human product name for the UX surfaces (the ACP dropdowns) —
	// distinct from its grammar token, never empty.
	for _, n := range Names() {
		a, _ := Get(n)
		if d := a.DisplayName(); d == "" || d == n {
			t.Errorf("%s: DisplayName() = %q, want a human product name (e.g. Codex)", n, d)
		}
		// And the company behind it, for the launch line that says whose endpoints a box may reach.
		if v := a.Vendor(); v == "" || v == n || v == a.DisplayName() {
			t.Errorf("%s: Vendor() = %q, want the provider company (e.g. OpenAI)", n, v)
		}
	}
	// Coop qualifies the exact client every box runs, so every adapter must switch its updater off —
	// or, for a client with no such switch (agy), install a native binary its updater cannot replace.
	for _, n := range Names() {
		a, _ := Get(n)
		if controls := a.UpdateControls(); len(controls.Env) == 0 && len(controls.Files) == 0 && !allNativeArtifacts(a) {
			t.Errorf("%s declares no update controls: its client could update itself past the qualified version", n)
		}
	}
}

// `-p` means one prompt on every agent: a launch with it holds the same tokens as the loop's Headless
// form, with the prompt last, and a new adapter whose CLI spells it differently fails here until its
// LaunchArgs says so. A separator only protects the prompt, so it is not counted.
func TestLaunchArgsPromptFlagIsHeadlessOnEveryAgent(t *testing.T) {
	cleanCmdEnv(t)
	cfg := &config.Config{}
	tokens := func(argv []string) []string {
		out := slices.DeleteFunc(slices.Clone(argv), func(token string) bool { return token == "--" })
		slices.Sort(out)
		return out
	}
	for _, name := range Names() {
		ag, _ := Get(name)
		launch := append(ag.Interactive(cfg), ag.LaunchArgs([]string{"-p", "go"}, nil)...)
		if got, want := tokens(launch), tokens(ag.Headless(cfg, "go")); !slices.Equal(got, want) {
			t.Errorf("%s: -p launches %v, want the tokens of its Headless form %v", name, launch, ag.Headless(cfg, "go"))
		}
		if launch[len(launch)-1] != "go" {
			t.Errorf("%s: -p launches %v, want the prompt last", name, launch)
		}
		if ag.InteractiveInvocation(launch) {
			t.Errorf("%s: %v reads as an interactive session", name, launch)
		}
		native := []string{"-p", "work"}
		if got := ag.LaunchArgs(nil, native); !slices.Equal(got, native) {
			t.Errorf("%s: rewrote the agent's own arguments past --: %v", name, got)
		}
	}
}

func TestCommands(t *testing.T) {
	cleanCmdEnv(t)
	cfg := &config.Config{} // box.Run applies any MCP command args after these base commands
	cases := []struct {
		name                       string
		interactive, headless, acp []string
	}{
		{"claude",
			[]string{"claude", "--dangerously-skip-permissions"},
			[]string{"claude", "--dangerously-skip-permissions", "-p", "go"},
			[]string{"claude-agent-acp"}},
		{"codex",
			[]string{"codex", "--dangerously-bypass-approvals-and-sandbox"},
			[]string{"codex", "exec", "--dangerously-bypass-approvals-and-sandbox", "--", "go"},
			[]string{"env", "INITIAL_AGENT_MODE=agent-full-access", "codex-acp"}},
		{"antigravity",
			[]string{"agy", "--dangerously-skip-permissions"},
			[]string{"agy", "--dangerously-skip-permissions", "-p", "go"},
			[]string{"agy", "acp", "--disable-telemetry"}},
		{"grok",
			[]string{"grok", "--permission-mode", "bypassPermissions"},
			// -p takes the prompt as its value, so the prompt is last, after the mode flags.
			[]string{"grok", "--permission-mode", "bypassPermissions", "-p", "go"},
			[]string{"grok", "agent", "stdio"}},
	}
	for _, c := range cases {
		a, _ := Get(c.name)
		if got := a.Interactive(cfg); !slices.Equal(got, c.interactive) {
			t.Errorf("%s Interactive = %v", c.name, got)
		}
		if got := a.Headless(cfg, "go"); !slices.Equal(got, c.headless) {
			t.Errorf("%s Headless = %v", c.name, got)
		}
		if got := a.ACP(cfg); !slices.Equal(got, c.acp) {
			t.Errorf("%s ACP = %v", c.name, got)
		}
	}
}

func TestStreamSpecs(t *testing.T) {
	cases := []struct {
		name string
		want StreamSpec
	}{
		{"claude", StreamSpec{Format: StreamClaudeJSON, Flags: []string{"--output-format", "stream-json", "--verbose"}}},
		{"codex", StreamSpec{Format: StreamCodexJSON, Flags: []string{"--json"}, TrailingArgs: 2, ReviewStdoutOnly: true}},
		{"antigravity", StreamSpec{Format: StreamAntigravityJSON, Flags: []string{"--output-format", "stream-json"}, TrailingArgs: 2}},
		// Grok's pinned 1.0.25 streaming-json opens and closes every tool under a toolCallId (the
		// v0.2.101 CLI emitted only thought/text/end), so its tools suspend the idle deadline too.
		{"grok", StreamSpec{Format: StreamGrokJSON, Flags: []string{"--output-format", "streaming-json"}, TrailingArgs: 2}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, _ := Get(c.name)
			got := a.Stream()
			if got.Format != c.want.Format || got.TrailingArgs != c.want.TrailingArgs || !slices.Equal(got.Flags, c.want.Flags) ||
				got.ReviewStdoutOnly != c.want.ReviewStdoutOnly {
				t.Errorf("Stream() = %#v, want %#v", got, c.want)
			}
		})
	}
}

// TestModelSelection: a resolved model rides every command form as a --model flag, replaces
// a COOP_<AGENT>_CMD baked default without duplicates, and every agent answers Models()
// (non-empty menu for `coop models`).
func TestModelSelection(t *testing.T) {
	cleanCmdEnv(t)
	cfg := &config.Config{}
	cfg.SetActiveModel("claude", "opus")
	cfg.SetActiveModel("codex", "gpt-5")
	cfg.SetActiveModel("antigravity", "gemini-3.8-flash")
	cfg.SetActiveModel("grok", "grok-4.5")
	cases := []struct {
		name                 string
		interactive, acp     []string
		headlessHasModelFlag bool
	}{
		{"claude", []string{"claude", "--dangerously-skip-permissions", "--model", "opus"}, []string{"claude-agent-acp"}, true},
		{"codex", []string{"codex", "--dangerously-bypass-approvals-and-sandbox", "--model", "gpt-5"}, []string{"env", "INITIAL_AGENT_MODE=agent-full-access", "codex-acp"}, true},
		// agy's ACP takes the model by session/set_model (ACPSessionSettings), never on its command.
		{"antigravity", []string{"agy", "--dangerously-skip-permissions", "--model", "gemini-3.8-flash"}, []string{"agy", "acp", "--disable-telemetry"}, true},
		// grok's ACP is its own binary; the model flag goes BEFORE the `stdio` mode.
		{"grok", []string{"grok", "--permission-mode", "bypassPermissions", "--model", "grok-4.5"}, []string{"grok", "agent", "--model", "grok-4.5", "stdio"}, true},
	}
	for _, c := range cases {
		a, _ := Get(c.name)
		if got := a.Interactive(cfg); !slices.Equal(got, c.interactive) {
			t.Errorf("%s Interactive with model = %v, want %v", c.name, got, c.interactive)
		}
		if got := a.ACP(cfg); !slices.Equal(got, c.acp) {
			t.Errorf("%s ACP with model = %v, want %v", c.name, got, c.acp)
		}
		if got := a.Headless(cfg, "go"); hasModelFlag(got) != c.headlessHasModelFlag {
			t.Errorf("%s Headless with model = %v, want a --model flag", c.name, got)
		}
		if len(a.Models()) == 0 {
			t.Errorf("%s Models() is empty — `coop models` would show nothing", c.name)
		}
	}
	// An env-var default (COOP_<AGENT>_MODEL) reaches base() the same way.
	cfg2 := &config.Config{}
	t.Setenv("COOP_CLAUDE_MODEL", "haiku")
	a, _ := Get("claude")
	want := []string{"claude", "--dangerously-skip-permissions", "--model", "haiku"}
	if got := a.Interactive(cfg2); !slices.Equal(got, want) {
		t.Errorf("claude Interactive with COOP_CLAUDE_MODEL = %v, want %v", got, want)
	}
	// A resolved model outranks a CMD override's baked default, without adding a duplicate flag.
	t.Setenv("COOP_CLAUDE_CMD", "claude --model sonnet")
	want = []string{"claude", "--model", "haiku"}
	if got := a.Interactive(cfg2); !slices.Equal(got, want) {
		t.Errorf("claude Interactive with resolved + baked model = %v, want %v", got, want)
	}
}

func TestWithModel(t *testing.T) {
	if got := withModel([]string{"claude"}, ""); !slices.Equal(got, []string{"claude"}) {
		t.Errorf("empty model must be a no-op, got %v", got)
	}
	if got := withModel([]string{"claude", "--model", "baked"}, ""); !slices.Equal(got, []string{"claude", "--model", "baked"}) {
		t.Errorf("empty resolved model changed baked command: %v", got)
	}
	for _, tc := range []struct {
		baked, want []string
	}{
		{[]string{"codex", "--model", "x"}, []string{"codex", "--model", "y"}},
		{[]string{"codex", "--model=x"}, []string{"codex", "--model=y"}},
		{[]string{"codex", "-m", "x"}, []string{"codex", "-m", "y"}},
		{[]string{"codex", "-m=x"}, []string{"codex", "-m=y"}},
		{[]string{"codex", "--model", "--json"}, []string{"codex", "--model", "y", "--json"}},
		{[]string{"codex", "--model", "x", "-m=z"}, []string{"codex", "--model", "y"}},
		{[]string{"codex", "--", "--model", "prompt"}, []string{"codex", "--model", "y", "--", "--model", "prompt"}},
	} {
		if got := withModel(tc.baked, "y"); !slices.Equal(got, tc.want) {
			t.Errorf("withModel(%v) = %v, want %v", tc.baked, got, tc.want)
		}
	}
}

func TestEffortSelection(t *testing.T) {
	cleanCmdEnv(t)
	cfg := &config.Config{}
	cfg.SetActiveEffort("claude", "xhigh")
	cfg.SetActiveEffort("codex", "high")
	cfg.SetActiveEffort("antigravity", "high")
	cfg.SetActiveEffort("grok", "high")
	cases := []struct {
		name             string
		interactive, acp []string
	}{
		{"claude", []string{"claude", "--dangerously-skip-permissions", "--effort", "xhigh"}, []string{"claude-agent-acp"}},
		{"codex", []string{"codex", "--dangerously-bypass-approvals-and-sandbox", "-c", "model_reasoning_effort=high"}, []string{"env", "INITIAL_AGENT_MODE=agent-full-access", "codex-acp"}},
		// agy takes --effort on its command line; its ACP command carries neither model nor effort.
		{"antigravity", []string{"agy", "--dangerously-skip-permissions", "--effort", "high"}, []string{"agy", "acp", "--disable-telemetry"}},
		// grok's ACP is its own binary; the effort flag goes BEFORE the `stdio` mode, like the model.
		{"grok", []string{"grok", "--permission-mode", "bypassPermissions", "--reasoning-effort", "high"}, []string{"grok", "agent", "--reasoning-effort", "high", "stdio"}},
	}
	for _, c := range cases {
		a, _ := Get(c.name)
		if got := a.Interactive(cfg); !slices.Equal(got, c.interactive) {
			t.Errorf("%s Interactive with effort = %v, want %v", c.name, got, c.interactive)
		}
		if got := a.ACP(cfg); !slices.Equal(got, c.acp) {
			t.Errorf("%s ACP with effort = %v, want %v", c.name, got, c.acp)
		}
	}
	for name, want := range map[string]bool{"antigravity": true, "claude": true, "codex": true, "grok": true} {
		a, _ := Get(name)
		if SupportsEffort(a) != want {
			t.Errorf("SupportsEffort(%s) = %v, want %v", name, SupportsEffort(a), want)
		}
	}
	// claude-agent-acp takes no flags, so claude's effort rides an env var instead.
	if claude, _ := Get("claude"); claude.EffortEnv() != "CLAUDE_CODE_EFFORT_LEVEL" {
		t.Errorf("claude EffortEnv = %q, want CLAUDE_CODE_EFFORT_LEVEL", claude.EffortEnv())
	}
}

// Every pinned client hosts native helpers in its own format and home. Each rendering must parse back
// to exactly the role — a strict parser drops the whole helper over one unquoted colon — and each
// format says whether it can carry the role's reasoning effort.
func TestNativeSubagentCapabilityIsAdapterOwned(t *testing.T) {
	role := NativeSubagent{Name: "coop-thinker", Description: "Use for: architecture, code-review.", Model: "some-model",
		Effort: "high", Prompt: "Think hard: say \"why\" first.\n\n- then: the plan"}
	for _, test := range []struct {
		provider, home, file string
		effort, model        bool
	}{
		{"claude", ".claude/agents", "coop-thinker.md", true, true},
		{"codex", ".codex/agents", "coop-thinker.toml", true, true},
		{"antigravity", ".gemini/config/agents", "coop-thinker.md", false, false},
		{"grok", ".grok/agents", "coop-thinker.md", true, true},
	} {
		t.Run(test.provider, func(t *testing.T) {
			a, ok := Get(test.provider)
			if !ok {
				t.Fatalf("agent %q not registered", test.provider)
			}
			support := a.NativeSubagents()
			if support.Render == nil || support.HomeDir != test.home || (support.Effort != nil) != test.effort || support.NoModel == test.model {
				t.Fatalf("native support = home %q, renders %v, carries effort %v, carries no model %v", support.HomeDir, support.Render != nil, support.Effort != nil, support.NoModel)
			}
			rendered := role
			if !test.effort {
				rendered.Effort = ""
			}
			if !test.model {
				rendered.Model = ""
			}
			file, content := support.Render(rendered)
			if file != test.file {
				t.Fatalf("file = %q, want %q", file, test.file)
			}
			var got struct {
				Name        string `yaml:"name" toml:"name"`
				Description string `yaml:"description" toml:"description"`
				Model       string `yaml:"model" toml:"model"`
				Effort      string `yaml:"effort" toml:"model_reasoning_effort"`
				Kind        string `yaml:"kind" toml:"-"`
				Prompt      string `yaml:"-" toml:"developer_instructions"`
			}
			if test.provider == "codex" {
				if err := toml.Unmarshal([]byte(content), &got); err != nil {
					t.Fatalf("role file does not parse: %v\n%s", err, content)
				}
			} else {
				frontmatter, body, ok := strings.Cut(strings.TrimPrefix(content, "---\n"), "\n---\n\n")
				if !ok || !strings.HasPrefix(content, "---\n") {
					t.Fatalf("not a frontmatter document:\n%s", content)
				}
				if err := yaml.Unmarshal([]byte(frontmatter), &got); err != nil {
					t.Fatalf("frontmatter does not parse: %v\n%s", err, content)
				}
				got.Prompt = strings.TrimSuffix(body, "\n")
			}
			if got.Name != role.Name || got.Description != role.Description || got.Model != rendered.Model ||
				got.Effort != rendered.Effort || got.Prompt != role.Prompt {
				t.Fatalf("rendering does not read back as the role: %+v\n%s", got, content)
			}
		})
	}
	grok, _ := Get("grok")
	for effort, ok := range map[string]bool{"low": true, "max": true, "minimal": false, "none": false} {
		if err := grok.NativeSubagents().Effort(effort); (err == nil) != ok {
			t.Errorf("a Grok subagent with effort %q accepted = %v, want %v", effort, err == nil, ok)
		}
	}
}

// effortlessAgent is an adapter whose client takes no effort flag: every registered one takes one.
type effortlessAgent struct{ antigravityAgent }

func (effortlessAgent) Effort() EffortSpec { return EffortSpec{} }

func TestWithEffort(t *testing.T) {
	claude, _ := Get("claude")
	antigravity, _ := Get("antigravity")
	codex, _ := Get("codex")
	grok, _ := Get("grok")
	if got := withEffort([]string{"claude"}, claude, ""); !slices.Equal(got, []string{"claude"}) {
		t.Errorf("empty effort must be a no-op, got %v", got)
	}
	if got := withEffort([]string{"claude", "--effort", "baked"}, claude, ""); !slices.Equal(got, []string{"claude", "--effort", "baked"}) {
		t.Errorf("empty resolved effort changed baked command: %v", got)
	}
	if got := withEffort([]string{"agy"}, effortlessAgent{}, "high"); !slices.Equal(got, []string{"agy"}) {
		t.Errorf("withEffort for an effortless agent must be a no-op, got %v", got)
	}
	for _, tc := range []struct {
		a           Agent
		baked, want []string
	}{
		{claude, []string{"claude", "--effort", "low"}, []string{"claude", "--effort", "high"}},
		{claude, []string{"claude", "--effort=low"}, []string{"claude", "--effort=high"}},
		{claude, []string{"claude", "--effort", "--verbose"}, []string{"claude", "--effort", "high", "--verbose"}},
		{claude, []string{"claude", "--effort", "low", "--effort=max"}, []string{"claude", "--effort", "high"}},
		{codex, []string{"codex", "-c", "model_reasoning_effort=low"}, []string{"codex", "-c", "model_reasoning_effort=high"}},
		{codex, []string{"codex", "--config", "model_reasoning_effort=low"}, []string{"codex", "--config", "model_reasoning_effort=high"}},
		{codex, []string{"codex", "--config=model_reasoning_effort=low"}, []string{"codex", "--config=model_reasoning_effort=high"}},
		{codex, []string{"codex", "-c", "sandbox_mode=read-only", "-c", "model_reasoning_effort=low", "-c", "model_reasoning_effort=max"}, []string{"codex", "-c", "sandbox_mode=read-only", "-c", "model_reasoning_effort=high"}},
		{grok, []string{"grok", "--effort", "low"}, []string{"grok", "--effort", "high"}},
		{grok, []string{"grok", "--effort=low", "--reasoning-effort", "max"}, []string{"grok", "--effort=high"}},
		{grok, []string{"grok", "--", "--effort", "prompt"}, []string{"grok", "--reasoning-effort", "high", "--", "--effort", "prompt"}},
		{antigravity, []string{"agy"}, []string{"agy", "--effort", "high"}},
		{antigravity, []string{"agy", "--effort", "low", "-p", "go"}, []string{"agy", "--effort", "high", "-p", "go"}},
		{antigravity, []string{"agy", "--effort=low"}, []string{"agy", "--effort=high"}},
	} {
		if got := withEffort(tc.baked, tc.a, "high"); !slices.Equal(got, tc.want) {
			t.Errorf("withEffort(%v) = %v, want %v", tc.baked, got, tc.want)
		}
	}
	if got, ok := normalizeAssignmentFlag([]string{"agent", "--config=reasoning=low", "-c", "reasoning=max"}, []string{"-c", "--config"}, "reasoning=", "reasoning=high"); !ok || !slices.Equal(got, []string{"agent", "--config=reasoning=high"}) {
		t.Errorf("assignment-alias effort normalization = %v, %v", got, ok)
	}
}

func TestEmptyCmdOverrideStillRunnable(t *testing.T) {
	cfg := &config.Config{} // box.Run applies any MCP command args after these base commands
	// An explicitly-empty override (COOP_<AGENT>_CMD="") must still produce a runnable command:
	// base()[0] is the executable, and the headless/exec forms index it — an empty argv would
	// otherwise try to exec the first flag (or run the image with no command).
	for _, c := range []struct{ name, env, want string }{
		{"claude", "COOP_CLAUDE_CMD", "claude"},
		{"codex", "COOP_CODEX_CMD", "codex"},
		{"antigravity", "COOP_ANTIGRAVITY_CMD", "agy"},
		{"grok", "COOP_GROK_CMD", "grok"},
	} {
		t.Setenv(c.env, "")
		a, _ := Get(c.name)
		if got := a.Interactive(cfg); len(got) == 0 || got[0] != c.want {
			t.Errorf("%s Interactive with empty override = %v, want it to start with %q", c.name, got, c.want)
		}
		if got := a.Headless(cfg, "go"); len(got) == 0 || got[0] != c.want {
			t.Errorf("%s Headless with empty override = %v, want it to start with %q", c.name, got, c.want)
		}
	}
}

func TestClaudeMCPConfig(t *testing.T) {
	cleanCmdEnv(t)
	dir := t.TempDir()
	mcp := filepath.Join(dir, "mcp.json")
	mustWrite(t, mcp, `{"mcpServers":{"fs":{"command":"npx","args":["-y","server"]}}}`) // a declared server → MCP active
	cfg := &config.Config{MCPFile: mcp, MCPInBox: "/home/node/.mcp.json"}
	a, _ := Get("claude")
	wiring, err := a.MCP(cfg, "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := a.Interactive(cfg), []string{"claude", "--dangerously-skip-permissions"}; !slices.Equal(got, want) {
		t.Errorf("claude Interactive before snapshot wiring = %v, want %v", got, want)
	}
	if want := []string{"--mcp-config", "/home/node/.mcp.json"}; !slices.Equal(wiring.CommandArgs, want) {
		t.Errorf("claude MCP command args = %v, want %v", wiring.CommandArgs, want)
	}
	if want := []string{"COOP_CLAUDE_MCP_CONFIG=/home/node/.mcp.json"}; !slices.Equal(wiring.NestedCommandEnv, want) {
		t.Errorf("claude nested MCP env = %v, want %v", wiring.NestedCommandEnv, want)
	}
	for name, command := range map[string]string{
		"consult fresh":  a.ConsultFresh(),
		"consult resume": a.ConsultResume(),
		"delegate":       a.DelegateExec(),
	} {
		for _, want := range []string{"--mcp-config", "COOP_CLAUDE_MCP_CONFIG"} {
			if !strings.Contains(command, want) {
				t.Errorf("claude %s command missing nested MCP wiring %q: %s", name, want, command)
			}
		}
		// Claude's --mcp-config accepts multiple values, so terminate options before the prompt.
		if !strings.Contains(command, claudeNestedMCPArgs+` -- "$prompt"`) {
			t.Errorf("claude %s command does not protect prompt from variadic MCP config: %s", name, command)
		}
	}
}

func TestDelegateExecRequestsStructuredUsageOutput(t *testing.T) {
	wants := map[string][]string{
		"claude":      {"--output-format", "json"},
		"codex":       {"--json"},
		"antigravity": {"--output-format", "stream-json"},
		"grok":        {"--output-format", "streaming-json"},
	}
	for name, fragments := range wants {
		agent, ok := Get(name)
		if !ok {
			t.Fatalf("missing registered agent %s", name)
		}
		command := agent.DelegateExec()
		for _, fragment := range fragments {
			if !strings.Contains(command, fragment) {
				t.Errorf("%s delegate command missing %q: %s", name, fragment, command)
			}
		}
		prelude := agent.UsagePrelude()
		for _, suffix := range []string{"_text()", "_peer_row()"} {
			if !strings.Contains(prelude, name+suffix) {
				t.Errorf("%s usage prelude missing %s", name, name+suffix)
			}
		}
	}
}

func TestResume(t *testing.T) {
	cleanCmdEnv(t)
	cfgDir := t.TempDir()
	ws := "/work/myrepo-forks/demo"
	id := "11111111-2222-4333-8444-555555555555"
	cfg := &config.Config{ConfigDir: cfgDir}

	// No session yet → fresh command, resumed=false (for every agent).
	for _, name := range Names() {
		a, _ := Get(name)
		if cmd, resumed := a.Resume(cfg, cfg.AgentDir(a.Name()), ws, id); resumed {
			t.Errorf("Resume(%s) resumed with no session: %v", name, cmd)
		}
	}

	// claude resumes the exact coop-owned id (projects/<cwd>/<id>.jsonl), not --continue.
	claude, _ := Get("claude")
	mustWrite(t, filepath.Join(cfg.AgentDir("claude"), "projects", ClaudeProjectKey(ws), id+".jsonl"), "{}")
	if cmd, ok := claude.Resume(cfg, cfg.AgentDir("claude"), ws, id); !ok ||
		!slices.Equal(cmd, []string{"claude", "--dangerously-skip-permissions", "--resume", id}) {
		t.Errorf("claude Resume = (%v, %v)", cmd, ok)
	}
	// A different id (no session file) must not resume.
	if cmd, ok := claude.Resume(cfg, cfg.AgentDir("claude"), ws, "99999999-2222-4333-8444-555555555555"); ok {
		t.Errorf("claude Resume matched an id with no session file: %v", cmd)
	}
	linkedClaudeID := "22222222-2222-4333-8444-555555555555"
	outsideClaude := filepath.Join(t.TempDir(), "outside.jsonl")
	mustWrite(t, outsideClaude, "{}\n")
	if err := os.Symlink(outsideClaude, filepath.Join(cfg.AgentDir("claude"), "projects", ClaudeProjectKey(ws), linkedClaudeID+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if cmd, ok := claude.Resume(cfg, cfg.AgentDir("claude"), ws, linkedClaudeID); ok {
		t.Errorf("claude Resume followed a session symlink: %v", cmd)
	}
	directoryClaudeID := "33333333-2222-4333-8444-555555555555"
	if err := os.Mkdir(filepath.Join(cfg.AgentDir("claude"), "projects", ClaudeProjectKey(ws), directoryClaudeID+".jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if cmd, ok := claude.Resume(cfg, cfg.AgentDir("claude"), ws, directoryClaudeID); ok {
		t.Errorf("claude Resume accepted a session directory: %v", cmd)
	}

	// antigravity resumes the exact conversation agy's own index places in this folder (not "latest").
	antigravity, _ := Get("antigravity")
	writeAntigravityIndex(t, cfg.AgentDir("antigravity"), map[string][]string{id: {ws}}, nil)
	if cmd, ok := antigravity.Resume(cfg, cfg.AgentDir("antigravity"), ws, id); !ok ||
		!slices.Equal(cmd, []string{"agy", "--dangerously-skip-permissions", "--conversation", id}) {
		t.Errorf("antigravity Resume = (%v, %v)", cmd, ok)
	}
	if cmd, ok := antigravity.Resume(cfg, cfg.AgentDir("antigravity"), ws, "99999999-2222-4333-8444-555555555555"); ok {
		t.Errorf("antigravity Resume matched an id its index does not hold: %v", cmd)
	}
	if cmd, ok := antigravity.Resume(cfg, cfg.AgentDir("antigravity"), filepath.Join(t.TempDir(), "wrong-cwd"), id); ok {
		t.Errorf("antigravity Resume matched the same id under another cwd: %v", cmd)
	}

	// grok resumes the exact coop-owned id in the matching cwd bucket.
	grok, _ := Get("grok")
	mustWrite(t, filepath.Join(cfg.AgentDir("grok"), "sessions", url.PathEscape(ws), id, "summary.json"), `{}`)
	if cmd, ok := grok.Resume(cfg, cfg.AgentDir("grok"), ws, id); !ok ||
		!slices.Equal(cmd, []string{"grok", "--permission-mode", "bypassPermissions", "--resume", id}) {
		t.Errorf("grok Resume = (%v, %v)", cmd, ok)
	}
	// A different id (no matching session) must not resume.
	if cmd, ok := grok.Resume(cfg, cfg.AgentDir("grok"), ws, "88888888-2222-4333-8444-555555555555"); ok {
		t.Errorf("grok Resume matched an id with no session: %v", cmd)
	}
	if cmd, ok := grok.Resume(cfg, cfg.AgentDir("grok"), filepath.Join(t.TempDir(), "wrong-cwd"), id); ok {
		t.Errorf("grok Resume matched the same id under another cwd: %v", cmd)
	}
	// Overlong encoded cwd names use a slug/hash bucket plus a bounded .cwd marker.
	longGrokID := "55555555-2222-4333-8444-555555555555"
	longGrokWS := "/" + strings.Repeat("long-directory/", 24) + "repo"
	longBucket := filepath.Join(cfg.AgentDir("grok"), "sessions", "repo-deadbeef")
	mustWrite(t, filepath.Join(longBucket, ".cwd"), longGrokWS+"\n")
	mustWrite(t, filepath.Join(longBucket, longGrokID, "summary.json"), `{}`)
	if _, ok := grok.Resume(cfg, cfg.AgentDir("grok"), longGrokWS, longGrokID); !ok {
		t.Error("grok Resume must match a long-cwd .cwd bucket")
	}
	duplicateGrokWS := "/" + strings.Repeat("duplicate-directory/", 24) + "repo"
	duplicateGrokID := "66666666-2222-4333-8444-555555555555"
	staleGrokBucket := filepath.Join(cfg.AgentDir("grok"), "sessions", "repo-stale")
	validGrokBucket := filepath.Join(cfg.AgentDir("grok"), "sessions", "repo-valid")
	mustWrite(t, filepath.Join(staleGrokBucket, ".cwd"), duplicateGrokWS+"\n")
	mustWrite(t, filepath.Join(validGrokBucket, ".cwd"), duplicateGrokWS+"\n")
	mustWrite(t, filepath.Join(validGrokBucket, duplicateGrokID, "summary.json"), `{}`)
	if _, ok := grok.Resume(cfg, cfg.AgentDir("grok"), duplicateGrokWS, duplicateGrokID); !ok {
		t.Error("grok Resume let a stale matching cwd bucket mask a later valid bucket")
	}
	emptyGrokID := "44444444-2222-4333-8444-555555555555"
	if err := os.MkdirAll(filepath.Join(longBucket, emptyGrokID), 0o700); err != nil {
		t.Fatal(err)
	}
	if cmd, ok := grok.Resume(cfg, cfg.AgentDir("grok"), longGrokWS, emptyGrokID); ok {
		t.Errorf("grok Resume accepted an empty session directory: %v", cmd)
	}

	// Codex resumes only an exact persisted CLI session for the cwd. Newer
	// exec/editor/unknown records are not interactive CLI sessions.
	codex, _ := Get("codex")
	sess := filepath.Join(cfg.AgentDir("codex"), "sessions", "2026", "06")
	interactiveCodexID := "019f6a60-a28e-7d22-919c-81f43bef064f"
	execCodexID := "019f6a61-b39f-7e33-a811-92f64cf17550"
	mustWrite(t, filepath.Join(sess, "16", "rollout-interactive.jsonl"),
		`{"type":"session_meta","payload":{"id":"`+interactiveCodexID+`","cwd":"`+ws+`","source":"cli"}}`+"\n")
	mustWrite(t, filepath.Join(sess, "17", "rollout-exec.jsonl"),
		`{"type":"session_meta","payload":{"id":"`+execCodexID+`","cwd":"`+ws+`","source":"exec"}}`+"\n")
	for i, source := range []string{"vscode", "unknown"} {
		foreignID := fmt.Sprintf("019f6a6%d-b39f-7e33-a811-92f64cf1755%d", i+2, i+1)
		mustWrite(t, filepath.Join(sess, fmt.Sprintf("%d", 18+i), "rollout-foreign.jsonl"),
			`{"type":"session_meta","payload":{"id":"`+foreignID+`","cwd":"`+ws+`","source":"`+source+`"}}`+"\n")
	}
	mustWrite(t, filepath.Join(sess, "20", "rollout-malformed.jsonl"),
		`{"type":"session_meta","payload":{"id":"--help","cwd":"`+ws+`","source":"cli"}}`+"\n")
	mustWrite(t, filepath.Join(sess, "21", "rollout-wrong-type.jsonl"),
		`{"type":"response_item","payload":{"id":"019f6a64-b39f-7e33-a811-92f64cf17553","cwd":"`+ws+`","source":"cli"}}`+"\n")
	if cmd, ok := codex.Resume(cfg, cfg.AgentDir("codex"), ws, ""); ok {
		t.Errorf("codex Resume(empty) selected global history: %v", cmd)
	}
	if cmd, ok := codex.Resume(cfg, cfg.AgentDir("codex"), ws, interactiveCodexID); !ok || !slices.Contains(cmd, interactiveCodexID) {
		t.Errorf("codex Resume(exact id) = (%v, %v)", cmd, ok)
	}
	if cmd, ok := codex.Resume(cfg, cfg.AgentDir("codex"), ws, "missing-id"); ok {
		t.Errorf("codex Resume accepted another native id: %v", cmd)
	}
	discoverer := codex.(SessionDiscoverer)
	if got := discoverer.SessionIDs(cfg.AgentDir("codex"), ws); !slices.Equal(got, []string{interactiveCodexID}) {
		t.Errorf("codex CLI session IDs = %v, want only %q", got, interactiveCodexID)
	}
	// An interactive (or resume) launch produces a discoverable session needing the lock; a
	// headless `exec` writes a source:"exec" rollout that discovery excludes, so it needs none.
	if !discoverer.ProducesSession(nil) || !discoverer.ProducesSession([]string{"resume"}) {
		t.Error("codex interactive/resume argv should produce a discoverable session")
	}
	for _, args := range [][]string{{"exec", "prompt"}, {"e", "prompt"}, {"--model", "m", "exec", "prompt"}, {"-p", "work", "exec", "prompt"}, {"-o", "out.txt", "exec", "prompt"}} {
		if discoverer.ProducesSession(args) {
			t.Errorf("codex %q should not produce a discoverable session", args)
		}
	}
	for _, args := range [][]string{{"--model", "exec"}, {"-p", "exec"}, {"-C", "e"}, {"-i", "a.png", "exec", "prompt"}, {"--", "exec"}} {
		if !discoverer.ProducesSession(args) {
			t.Errorf("codex %q is an interactive launch whose word only looks like `exec`", args)
		}
	}
	unsafeCodexID := "019f6a62-8f6e-7440-a55e-9df3ff5b77dd"
	outsideCodex := filepath.Join(t.TempDir(), "outside.jsonl")
	mustWrite(t, outsideCodex, `{"type":"session_meta","payload":{"id":"`+unsafeCodexID+`","cwd":"`+ws+`","source":"cli"}}`+"\n")
	if err := os.Symlink(outsideCodex, filepath.Join(sess, "symlink.jsonl")); err != nil {
		t.Fatal(err)
	}
	if cmd, ok := codex.Resume(cfg, cfg.AgentDir("codex"), ws, unsafeCodexID); ok {
		t.Errorf("codex Resume followed a provider-created rollout symlink: %v", cmd)
	}
	oversizeCodexID := "019f6a63-8f6e-7440-a55e-9df3ff5b77dd"
	mustWrite(t, filepath.Join(sess, "oversize.jsonl"), strings.Repeat(" ", codexSessionMetadataLimit+1)+
		`{"type":"session_meta","payload":{"id":"`+oversizeCodexID+`","cwd":"`+ws+`","source":"cli"}}`)
	if cmd, ok := codex.Resume(cfg, cfg.AgentDir("codex"), ws, oversizeCodexID); ok {
		t.Errorf("codex Resume accepted oversized first-line metadata: %v", cmd)
	}
	if err := os.Mkdir(filepath.Join(sess, "special.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A session recorded for a DIFFERENT cwd must not match.
	if cmd, ok := codex.Resume(cfg, cfg.AgentDir("codex"), "/work/myrepo-forks/other", id); ok {
		t.Errorf("codex Resume(other fork) wrongly matched: %v", cmd)
	}
	for _, name := range Names() {
		ag, _ := Get(name)
		if cmd, ok := ag.Resume(cfg, cfg.AgentDir(ag.Name()), ws, "--help"); ok {
			t.Errorf("%s Resume accepted a non-UUID session id: %v", name, cmd)
		}
	}
}

func TestValidSessionID(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"019f6a60-a28e-7d22-919c-81f43bef064f", true},
		{"11111111-2222-4333-8444-555555555555", true},
		{"--help", false},
		{"019F6A60-A28E-7D22-919C-81F43BEF064F", false},
		{"019f6a60a28e7d22919c81f43bef064f", false},
		{"019f6a60-a28e-0d22-919c-81f43bef064f", false},
		{"019f6a60-a28e-7d22-719c-81f43bef064f", false},
	} {
		if got := ValidSessionID(tc.id); got != tc.want {
			t.Errorf("ValidSessionID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

func TestResumeRejectsSymlinkedSessionRoots(t *testing.T) {
	ws := "/work/repo"
	id := "019f6a60-a28e-7d22-919c-81f43bef064f"
	for _, provider := range []string{"antigravity", "claude", "codex", "grok"} {
		t.Run(provider, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir()}
			outside := t.TempDir()
			var rootPath string
			switch provider {
			case "claude":
				rootPath = filepath.Join(cfg.AgentDir(provider), "projects")
				mustWrite(t, filepath.Join(outside, ClaudeProjectKey(ws), id+".jsonl"), `{}`)
			case "codex":
				rootPath = filepath.Join(cfg.AgentDir(provider), "sessions")
				mustWrite(t, filepath.Join(outside, "2026", "07", "rollout.jsonl"),
					`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"`+ws+`","source":"cli"}}`+"\n")
			case "antigravity":
				rootPath = filepath.Join(cfg.AgentDir(provider), antigravityState)
				writeAntigravityIndex(t, outside, map[string][]string{id: {ws}}, map[string]string{ws: id})
				outside = filepath.Join(outside, antigravityState)
			case "grok":
				rootPath = filepath.Join(cfg.AgentDir(provider), "sessions")
				mustWrite(t, filepath.Join(outside, url.PathEscape(ws), id, "summary.json"), `{}`)
			}
			if err := os.MkdirAll(filepath.Dir(rootPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, rootPath); err != nil {
				t.Fatal(err)
			}
			ag, _ := Get(provider)
			if cmd, ok := ag.Resume(cfg, cfg.AgentDir(ag.Name()), ws, id); ok {
				t.Errorf("Resume followed symlinked %s history root: %v", provider, cmd)
			}
		})
	}
}

func TestStartSessionAndPreset(t *testing.T) {
	cleanCmdEnv(t)
	cfg := &config.Config{ConfigDir: t.TempDir()}
	id := "11111111-2222-4333-8444-555555555555"

	// claude/grok preset a caller-chosen id; antigravity and codex cannot.
	for name, want := range map[string]bool{"claude": true, "grok": true, "antigravity": false, "codex": false} {
		a, _ := Get(name)
		if a.PresetSessionID() != want {
			t.Errorf("%s PresetSessionID = %v, want %v", name, a.PresetSessionID(), want)
		}
	}

	claude, _ := Get("claude")
	if cmd := claude.StartSession(cfg, id); !slices.Equal(cmd, []string{"claude", "--dangerously-skip-permissions", "--session-id", id}) {
		t.Errorf("claude StartSession = %v", cmd)
	}
	grok, _ := Get("grok")
	if cmd := grok.StartSession(cfg, id); !slices.Equal(cmd, []string{"grok", "--permission-mode", "bypassPermissions", "--session-id", id}) {
		t.Errorf("grok StartSession = %v", cmd)
	}
	// antigravity and codex ignore the id and just start interactively.
	for _, name := range []string{"antigravity", "codex"} {
		a, _ := Get(name)
		if cmd := a.StartSession(cfg, id); !slices.Equal(cmd, a.Interactive(cfg)) {
			t.Errorf("%s StartSession = %v, want Interactive", name, cmd)
		}
	}
	// Empty id → Interactive for the preset agents too.
	if cmd := claude.StartSession(cfg, ""); !slices.Equal(cmd, claude.Interactive(cfg)) {
		t.Errorf("claude StartSession(empty) = %v, want Interactive", cmd)
	}
}

func TestHeadlessSessionCommands(t *testing.T) {
	cleanCmdEnv(t)
	cfg := &config.Config{}
	id := "11111111-2222-4333-8444-555555555555"
	tests := []struct {
		name        string
		fresh, next []string
	}{
		{"claude", []string{"claude", "--dangerously-skip-permissions", "--session-id", id, "-p", "review"}, []string{"claude", "--dangerously-skip-permissions", "--resume", id, "-p", "correct"}},
		{"codex", []string{"codex", "exec", "--dangerously-bypass-approvals-and-sandbox", "--", "review"}, []string{"codex", "exec", "resume", id, "--dangerously-bypass-approvals-and-sandbox", "--", "correct"}},
		{"grok", []string{"grok", "--permission-mode", "bypassPermissions", "--session-id", id, "-p", "review"}, []string{"grok", "--permission-mode", "bypassPermissions", "--resume", id, "-p", "correct"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a, _ := Get(test.name)
			if got, ok := a.HeadlessSession(cfg, "review", id, false); !ok || !slices.Equal(got, test.fresh) {
				t.Fatalf("fresh = %v/%v, want %v/true", got, ok, test.fresh)
			}
			if got, ok := a.HeadlessSession(cfg, "correct", id, true); !ok || !slices.Equal(got, test.next) {
				t.Fatalf("resume = %v/%v, want %v/true", got, ok, test.next)
			}
			if got, ok := a.HeadlessSession(cfg, "correct", "--last", true); ok || got != nil {
				t.Fatalf("unsafe resume = %v/%v, want nil/false", got, ok)
			}
		})
	}
	// agy names its own conversations: a fresh session ignores id (the stream's init event names it),
	// and a continuation names the recorded one.
	t.Run("antigravity", func(t *testing.T) {
		a, _ := Get("antigravity")
		if got, ok := a.HeadlessSession(cfg, "review", id, false); !ok || !slices.Equal(got, []string{"agy", "--dangerously-skip-permissions", "-p", "review"}) {
			t.Fatalf("fresh = %v/%v, want agy -p review/true", got, ok)
		}
		want := []string{"agy", "--dangerously-skip-permissions", "--conversation", id, "-p", "correct"}
		if got, ok := a.HeadlessSession(cfg, "correct", id, true); !ok || !slices.Equal(got, want) {
			t.Fatalf("resume = %v/%v, want %v/true", got, ok, want)
		}
		if got, ok := a.HeadlessSession(cfg, "correct", "--last", true); ok || got != nil {
			t.Fatalf("unsafe resume = %v/%v, want nil/false", got, ok)
		}
	})
}

// safeHomeRelative is a file name in an agent's home, or one folder and a file name: Antigravity keeps
// its token a folder down (antigravity-cli/antigravity-oauth-token).
func safeHomeRelative(name string) bool {
	parts := strings.Split(name, "/")
	if name == "" || len(parts) > 2 || strings.Contains(name, `\\`) || filepath.IsAbs(name) {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || filepath.Base(part) != part {
			return false
		}
	}
	return true
}

func TestMetadata(t *testing.T) {
	owners := map[string]string{}
	for _, name := range Names() {
		a, _ := Get(name)
		instruction := a.InstructionFile()
		if instruction == "" || filepath.Base(instruction) != instruction || strings.ContainsAny(instruction, `/\\`) {
			t.Errorf("%s InstructionFile = %q, want one safe basename", name, instruction)
		}
		authFile, authEnv := a.AuthMarker()
		if !safeHomeRelative(authFile) || authEnv == "" {
			t.Errorf("%s AuthMarker = (%q,%q), want a safe home-relative name and env key", name, authFile, authEnv)
		}
		seen := map[string]bool{}
		primaryEnvCount := 0
		for _, key := range a.CredentialEnvKeys() {
			if key == "" || seen[key] {
				t.Errorf("%s CredentialEnvKeys contains an empty or duplicate key %q", name, key)
			}
			seen[key] = true
			if owner, exists := owners[key]; exists {
				t.Errorf("credential key %q is owned by both %s and %s", key, owner, name)
			} else {
				owners[key] = name
			}
			if key == authEnv {
				primaryEnvCount++
			}
		}
		if primaryEnvCount != 1 {
			t.Errorf("%s primary AuthMarker key %q appears %d times in CredentialEnvKeys", name, authEnv, primaryEnvCount)
		}
		broker := a.CredentialBroker()
		if broker.Declared() {
			if !broker.Valid() || !seen[broker.CredentialEnv] {
				t.Errorf("%s CredentialBroker is malformed or uses an undeclared credential key: %#v", name, broker)
			}
		}
		live := a.LiveCredentials()
		if len(live.AuthSignals) == 0 {
			t.Errorf("%s live credentials have no auth diagnostics", name)
		}
		artifactSeen := map[string]bool{}
		primaryFiles := 0
		for _, artifact := range live.Artifacts {
			if !safeHomeRelative(artifact.Name) || artifactSeen[artifact.Name] {
				t.Errorf("%s live credentials contain an unsafe or duplicate name %q", name, artifact.Name)
			}
			artifactSeen[artifact.Name] = true
			if artifact.Project == nil {
				t.Errorf("%s credential artifact %q has no safe projector", name, artifact.Name)
			}
			if artifact.Primary {
				primaryFiles++
				if artifact.Name != authFile {
					t.Errorf("%s primary credential artifact = %q, want AuthMarker %q", name, artifact.Name, authFile)
				}
			}
		}
		if primaryFiles != 1 {
			t.Errorf("%s has %d primary credential artifacts, want 1", name, primaryFiles)
		}
	}
}

func TestCredentialArtifactProjectionUsesExactAccessOnlySchemas(t *testing.T) {
	tests := []struct {
		provider string
		input    string
		want     string
	}{
		{
			provider: "claude",
			input:    `{"TOP_UNKNOWN_CANARY":"drop","claudeAiOauth":{"accessToken":"access","expiresAt":4102444800000,"scopes":["user:inference","account:read"],"refreshToken":"REFRESH_CANARY","subscriptionType":"NESTED_CANARY","deep":{"refreshToken":"DEEP_CANARY"}}}`,
			want:     `{"claudeAiOauth":{"accessToken":"access","expiresAt":4102444800000,"scopes":["user:inference"]}}` + "\n",
		},
		{
			provider: "codex",
			input:    `{"auth_mode":"chatgpt","OPENAI_API_KEY":"INACTIVE_CANARY","tokens":{"id_token":"identity","access_token":"access","refresh_token":"REFRESH_CANARY","account_id":"account","deep":{"refresh_token":"DEEP_CANARY"}},"last_refresh":"2026-07-15T00:00:00Z","TOP_UNKNOWN_CANARY":"drop"}`,
			want:     `{"auth_mode":"chatgpt","tokens":{"id_token":"identity","access_token":"access","refresh_token":"","account_id":"account"},"last_refresh":"2026-07-15T00:00:00Z"}` + "\n",
		},
		{
			provider: "grok",
			input:    `{"issuer::one":{"key":"access-one","expires_at":"2999-01-01T00:00:00Z","auth_mode":"oauth","oidc_issuer":"issuer-one","oidc_client_id":"client-one","principal_id":"principal-one","principal_type":"user","user_id":"user-one","team_id":"team-one","create_time":"2026-07-16T01:00:00Z","refresh_token":"REFRESH_CANARY","email":"PRIVATE_CANARY","profile":{"deep":"DEEP_CANARY"}},"issuer::two":{"key":"access-two","expires_at":"2999-02-01T00:00:00Z","auth_mode":"oauth","oidc_issuer":"issuer-two","oidc_client_id":"client-two","principal_id":"principal-two","principal_type":"user","user_id":"user-two","team_id":"team-two","create_time":"2026-07-16T02:00:00Z","coding_data_retention_opt_out":true,"TOP_UNKNOWN_CANARY":"drop"},"incomplete":{"key":"drop"}}`,
			want:     `{"issuer::one":{"key":"access-one","expires_at":"2999-01-01T00:00:00Z","auth_mode":"oauth","oidc_issuer":"issuer-one","oidc_client_id":"client-one","principal_id":"principal-one","principal_type":"user","user_id":"user-one","team_id":"team-one","create_time":"2026-07-16T01:00:00Z"},"issuer::two":{"key":"access-two","expires_at":"2999-02-01T00:00:00Z","auth_mode":"oauth","oidc_issuer":"issuer-two","oidc_client_id":"client-two","principal_id":"principal-two","principal_type":"user","user_id":"user-two","team_id":"team-two","create_time":"2026-07-16T02:00:00Z"}}` + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			ag, _ := Get(tt.provider)
			got, err := mustLiveCredentials(t, ag).Artifacts[0].Project([]byte(tt.input))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Fatalf("projected credential = %s, want %s", got, tt.want)
			}
			for _, canary := range []string{"REFRESH_CANARY", "TOP_UNKNOWN_CANARY", "NESTED_CANARY", "DEEP_CANARY", "INACTIVE_CANARY", "PRIVATE_CANARY"} {
				if strings.Contains(string(got), canary) {
					t.Fatalf("projected credential retained unknown authority %s: %s", canary, got)
				}
			}
		})
	}

	codex, _ := Get("codex")
	codexProject := mustLiveCredentials(t, codex).Artifacts[0].Project
	got, err := codexProject([]byte(`{"tokens":{"id_token":"identity","access_token":"access","refresh_token":"REFRESH_CANARY","account_id":"account"},"last_refresh":"2026-07-15T00:00:00Z","future_field":"drop"}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"auth_mode":"chatgpt","tokens":{"id_token":"identity","access_token":"access","refresh_token":"","account_id":"account"},"last_refresh":"2026-07-15T00:00:00Z"}` + "\n"; string(got) != want {
		t.Fatalf("modern Codex projection = %s, want %s", got, want)
	}
	got, err = codexProject([]byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"api-access","tokens":{"id_token":"INACTIVE_CANARY","access_token":"INACTIVE_CANARY","refresh_token":"REFRESH_CANARY"},"last_refresh":"INACTIVE_CANARY"}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"auth_mode":"apikey","OPENAI_API_KEY":"api-access"}` + "\n"; string(got) != want {
		t.Fatalf("Codex API-key projection = %s, want %s", got, want)
	}
	for name, input := range map[string]string{
		"unsupported mode":     `{"auth_mode":"other","OPENAI_API_KEY":"key"}`,
		"missing id token":     `{"auth_mode":"chatgpt","tokens":{"access_token":"access"},"last_refresh":"now"}`,
		"missing last refresh": `{"auth_mode":"chatgpt","tokens":{"id_token":"id","access_token":"access"}}`,
	} {
		t.Run("codex "+name, func(t *testing.T) {
			if got, err := codexProject([]byte(input)); err == nil || got != nil {
				t.Fatalf("projection = %q, %v; want fail closed", got, err)
			}
		})
	}

	claude, _ := Get("claude")
	claudeProject := mustLiveCredentials(t, claude).Artifacts[0].Project
	if got, err := claudeProject([]byte(`{"claudeAiOauth":{"accessToken":"access","expiresAt":7,"scopes":["account:read"]}}`)); err == nil || got != nil {
		t.Fatalf("Claude projection without inference scope = %q, %v; want fail closed", got, err)
	}
	got, err = claudeProject([]byte(`{"claudeAiOauth":{"accessToken":"","expiresAt":0,"scopes":["user:inference"],"refreshToken":"REFRESH_CANARY"}}`))
	if err != nil {
		t.Fatalf("Claude refresh-only projection: %v", err)
	}
	if want := `{"claudeAiOauth":{"accessToken":"","expiresAt":0,"scopes":["user:inference"]}}` + "\n"; string(got) != want {
		t.Fatalf("Claude refresh-only projection = %s, want %s", got, want)
	}

	for _, provider := range []string{"claude", "codex", "grok"} {
		ag, _ := Get(provider)
		if got, err := mustLiveCredentials(t, ag).Artifacts[0].Project([]byte(`{}`)); err == nil || got != nil {
			t.Errorf("%s empty credential projection = %q, %v; want a fail-closed error", provider, got, err)
		}
	}
	grok, _ := Get("grok")
	grokProject := mustLiveCredentials(t, grok).Artifacts[0].Project
	if got, err := grokProject([]byte(`{"rootRefresh":"ROOT_CANARY","issuer::id":{"key":"access","expires_at":"2999-01-01T00:00:00Z"}}`)); err == nil || got != nil {
		t.Errorf("Grok scalar root projection = %q, %v; want a fail-closed error", got, err)
	}
	validGrokEntry := map[string]string{
		"key": "access", "expires_at": "2999-01-01T00:00:00Z", "auth_mode": "oauth",
		"oidc_issuer": "issuer", "oidc_client_id": "client", "principal_id": "principal",
		"principal_type": "user", "user_id": "user", "team_id": "team",
		"create_time": "2026-07-16T01:00:00Z",
	}
	for _, missing := range []string{
		"key", "expires_at", "auth_mode", "oidc_issuer", "oidc_client_id", "principal_id",
		"principal_type", "user_id", "team_id", "create_time",
	} {
		t.Run("grok missing "+missing, func(t *testing.T) {
			entry := make(map[string]string, len(validGrokEntry)-1)
			for key, value := range validGrokEntry {
				if key != missing {
					entry[key] = value
				}
			}
			input, err := json.Marshal(map[string]map[string]string{"issuer::id": entry})
			if err != nil {
				t.Fatal(err)
			}
			if got, err := grokProject(input); err == nil || got != nil {
				t.Fatalf("projection = %q, %v; want fail closed", got, err)
			}
		})
	}
	for name, input := range map[string]string{
		"malformed expiry":      `{"issuer::id":{"key":"access","expires_at":"not-a-time","auth_mode":"oauth","oidc_issuer":"issuer","oidc_client_id":"client","principal_id":"principal","principal_type":"user","user_id":"user","team_id":"team","create_time":"2026-07-16T01:00:00Z"}}`,
		"malformed create time": `{"issuer::id":{"key":"access","expires_at":"2999-01-01T00:00:00Z","auth_mode":"oauth","oidc_issuer":"issuer","oidc_client_id":"client","principal_id":"principal","principal_type":"user","user_id":"user","team_id":"team","create_time":"not-a-time"}}`,
	} {
		t.Run("grok "+name, func(t *testing.T) {
			if got, err := grokProject([]byte(input)); err == nil || got != nil {
				t.Fatalf("projection = %q, %v; want fail closed", got, err)
			}
		})
	}

}

// Without a sign-in marker agy's one API key is offered; with one, a file-backed login gets no env
// authority, and filtered networking takes only the API key.
func TestAntigravityCredentialEnvPrecedence(t *testing.T) {
	antigravity, _ := Get("antigravity")
	dir := t.TempDir()
	if got := antigravity.ActiveCredentialEnvKeys(dir, false); !slices.Equal(got, []string{"GEMINI_API_KEY"}) {
		t.Errorf("no marker: env keys = %v, want [GEMINI_API_KEY]", got)
	}
	if got := antigravity.ActiveCredentialEnvKeys(dir, true); got != nil {
		t.Errorf("marker: env keys = %v, want none", got)
	}
	selection, err := antigravity.(NetworkAuthSelector).NetworkAuthSelection(dir, false)
	if err != nil || selection.EnvKey != "GEMINI_API_KEY" || selection.AuthMode != "api-key" {
		t.Errorf("no marker: network selection = %+v, %v; want the API key", selection, err)
	}
	if selection, err := antigravity.(NetworkAuthSelector).NetworkAuthSelection(dir, true); err != nil || selection != (NetworkAuthSelection{AuthMode: "access-file"}) {
		t.Errorf("marker: network selection = %+v, %v; want the signed-in token file", selection, err)
	}
}

func TestCLIErrorClassificationIsProviderOwnedAndRedacted(t *testing.T) {
	cases := map[string]string{
		"claude":      "Not logged in",
		"codex":       "Authentication required",
		"antigravity": "error: agent executor error: generating and executing: Error 400, Message: API key not valid. Please pass a valid API key., Status: INVALID_ARGUMENT",
		"grok":        "Not signed in",
	}
	for provider, output := range cases {
		ag, _ := Get(provider)
		live := mustLiveCredentials(t, ag)
		if got := ClassifyCLIError(live, output); got != "authentication" {
			t.Errorf("%s auth classification = %q", provider, got)
		}
		if got := ClassifyCLIError(live, "usage limit reached"); got != "rate_limit" {
			t.Errorf("%s rate classification = %q", provider, got)
		}
		if got := ClassifyCLIError(live, "unknown failure"); got != "process" {
			t.Errorf("%s generic classification = %q", provider, got)
		}
	}
}

func TestMCP(t *testing.T) {
	dir := t.TempDir()
	mcpFile := filepath.Join(dir, "mcp.json")
	mustWrite(t, mcpFile, `{"mcpServers":{"x":{"command":"y"}}}`)
	cfg := &config.Config{MCPFile: mcpFile, ConfigDir: dir, HomeInBox: "/home/node"}

	// Claude reads mcp.json raw (--mcp-config) → command args and no generated mounts.
	claude, _ := Get("claude")
	if wiring, err := claude.MCP(cfg, "/workspace"); err != nil || len(wiring.Mounts) != 0 || len(wiring.CommandArgs) != 2 {
		t.Errorf("claude MCP = %v, %v; want command args only (reads mcp.json directly)", wiring, err)
	}
	// Antigravity, Codex and Grok generate a config file at their native path.
	for name, boxPath := range map[string]string{
		"antigravity": "/home/node/.gemini/config/mcp_config.json",
		"codex":       "/home/node/.codex/config.toml",
		"grok":        "/home/node/.grok/config.toml",
	} {
		ag, _ := Get(name)
		wiring, err := ag.MCP(cfg, "/workspace")
		if err != nil {
			t.Errorf("%s MCP: %v", name, err)
			continue
		}
		if len(wiring.Mounts) != 1 || wiring.Mounts[0].BoxPath != boxPath || wiring.Mounts[0].Content == "" || len(wiring.CommandArgs) != 0 {
			t.Errorf("%s MCP = %v; want one non-empty mount at %s", name, wiring, boxPath)
			continue
		}
		switch name {
		case "codex":
			if !strings.Contains(wiring.Mounts[0].Content, `[projects."/workspace"]`) {
				t.Errorf("generated Codex MCP overlay lacks workdir trust:\n%s", wiring.Mounts[0].Content)
			}
		case "antigravity":
			// agy expands no ${VAR}, so only its mount asks the box to fill header references.
			var config struct {
				MCPServers map[string]map[string]any `json:"mcpServers"`
			}
			if err := json.Unmarshal([]byte(wiring.Mounts[0].Content), &config); err != nil {
				t.Fatalf("generated Antigravity MCP config: %v", err)
			}
			if !wiring.Mounts[0].ResolveEnv || config.MCPServers["x"]["command"] != "y" {
				t.Errorf("generated Antigravity MCP mount = %+v, want the server and ResolveEnv", wiring.Mounts[0])
			}
		}
		if name != "antigravity" && wiring.Mounts[0].ResolveEnv {
			t.Errorf("%s MCP mount asks the box to resolve header references its client expands itself", name)
		}
	}
}

func TestGrokMCPRequiresBearerEnvironment(t *testing.T) {
	dir := t.TempDir()
	mcpFile := filepath.Join(dir, "mcp.json")
	mustWrite(t, mcpFile, `{"mcpServers":{"private":{"url":"https://mcp.example","bearer_token_env_var":"MCP_TOKEN"}}}`)
	cfg := &config.Config{MCPFile: mcpFile, ConfigDir: dir, HomeInBox: "/home/node"}
	grok, _ := Get("grok")
	wiring, err := grok.MCP(cfg, "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(wiring.RequiredEnv, []string{"MCP_TOKEN"}) {
		t.Fatalf("Grok required MCP env = %v, want MCP_TOKEN", wiring.RequiredEnv)
	}
	if len(wiring.Mounts) != 1 || !strings.Contains(wiring.Mounts[0].Content, `Authorization = "Bearer ${MCP_TOKEN}"`) {
		t.Fatalf("Grok MCP mount does not use the captured environment: %+v", wiring.Mounts)
	}
}

// Codex resolves env_http_headers and bearer_token_env_var itself, which only works if the box
// actually carries those values — and the pinned client drops an unset header variable SILENTLY, so
// nothing downstream would report the miss. The adapter must therefore declare every name the
// generated config refers to, not just the bearer one.
func TestCodexMCPRequiresEveryReferencedEnvironmentName(t *testing.T) {
	dir := t.TempDir()
	mcpFile := filepath.Join(dir, "mcp.json")
	mustWrite(t, mcpFile, `{"mcpServers":{"private":{"url":"https://mcp.example",`+
		`"headers":{"X-Tenant":"one","X-Token":"${TENANT_TOKEN}"},"bearer_token_env_var":"MCP_TOKEN"}}}`)
	cfg := &config.Config{MCPFile: mcpFile, ConfigDir: dir, HomeInBox: "/home/node"}
	codex, _ := Get("codex")
	wiring, err := codex.MCP(cfg, "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(wiring.RequiredEnv, []string{"MCP_TOKEN", "TENANT_TOKEN"}) {
		t.Fatalf("Codex required MCP env = %v, want both referenced names", wiring.RequiredEnv)
	}
	if len(wiring.Mounts) != 1 {
		t.Fatalf("Codex MCP mounts = %+v, want one config.toml", wiring.Mounts)
	}
	if content := wiring.Mounts[0].Content; strings.Contains(content, "${TENANT_TOKEN}") {
		t.Fatalf("the reference was written as a literal value instead of a variable name:\n%s", content)
	}
}

// The generated Codex configuration selects the Fast tier for the CLI and editor adapter,
// so a +fast run's box config.toml leads with it, for the CLI and the adapter alike; a controller
// job's box gets it the same way. A run that asked for no fast mode keeps the file as it was.
func TestCodexFastTargetSetsTheServiceTierInTheBoxConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir, HomeInBox: "/home/node"}
	codex, _ := Get("codex")
	job, _ := codex.(ControllerJobConfig)
	standard, err := codex.MCP(cfg, "/workspace")
	if err != nil || strings.Contains(standard.Mounts[0].Content, "service_tier") {
		t.Fatalf("standard run config = %+v, %v; want no service tier", standard, err)
	}
	cfg.SetActiveFast("codex", true)
	for name, generate := range map[string]func(*config.Config, string) (MCPConfig, error){
		"box": codex.MCP, "controller job": job.ControllerJobMCP,
	} {
		wiring, err := generate(cfg, "/workspace")
		if err != nil {
			t.Fatal(err)
		}
		if content := wiring.Mounts[0].Content; !strings.HasPrefix(content, codexFastTier) {
			t.Fatalf("%s config does not lead with the Fast tier:\n%s", name, content)
		}
	}
	if got := codexServiceTier("service_tier = \"flex\"\nmodel = \"m\"\n\n[x]\nservice_tier = \"kept\"\n", true); got != codexFastTier+"model = \"m\"\n\n[x]\nservice_tier = \"kept\"\n" {
		t.Fatalf("a profile's own tier was not replaced, or a table's key was: %q", got)
	}
}

// Claude Code reads fast mode from its settings; a +fast CLI run passes it with --settings.
func TestClaudeFastTargetPassesFastModeSetting(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	claude := claudeAgent{}
	if slices.Contains(claude.base(cfg), "--settings") {
		t.Fatalf("a standard run passed settings: %v", claude.base(cfg))
	}
	cfg.SetActiveFast("claude", true)
	cmd := claude.base(cfg)
	if i := slices.Index(cmd, "--settings"); i < 0 || i+1 >= len(cmd) || cmd[i+1] != `{"fastMode":true}` {
		t.Fatalf("fast run command = %v, want --settings {\"fastMode\":true}", cmd)
	}
}

// Without shared MCP, antigravity, claude and grok need no generated file; codex still gets its
// always-on box overlay, because that is where the managed-client defaults live.
func TestMCPWithoutSharedSourceBuildsOnlyTheAlwaysOnOverlays(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir, HomeInBox: "/home/node"}
	for _, name := range []string{"antigravity", "claude", "grok"} {
		ag, _ := Get(name)
		wiring, err := ag.MCP(cfg, "/workspace")
		if err != nil || len(wiring.Mounts) != 0 || len(wiring.CommandArgs) != 0 || len(wiring.NestedCommandEnv) != 0 || len(wiring.RequiredEnv) != 0 {
			t.Errorf("%s MCP without shared source = (%+v, %v), want empty success", name, wiring, err)
		}
	}
	codex, _ := Get("codex")
	wiring, err := codex.MCP(cfg, "/workspace")
	if err != nil || len(wiring.Mounts) != 1 || wiring.Mounts[0].BoxPath != "/home/node/.codex/config.toml" {
		t.Fatalf("codex MCP without shared source = (%+v, %v), want always-on config.toml mount", wiring, err)
	}
	if content := wiring.Mounts[0].Content; !strings.HasPrefix(content, mcp.CodexManagedDefaults) || !strings.Contains(content, `[projects."/workspace"]`) {
		t.Fatalf("codex overlay without shared MCP lacks the managed defaults or workdir trust:\n%s", content)
	}
}

// TestManagedClientDefaultsAreBoxOnly pins the upstream control names each managed client is
// launched with and proves the host profile is never written on the way: claude's ride the box
// environment (code.claude.com/docs/en/env-vars), codex's the generated overlay
// (developers.openai.com/codex/config-reference), grok's the box environment (read out of the pinned
// 1.0.25 binary and proved in a filtered run). agy has no switch outside ACP: its box env is empty.
func TestManagedClientDefaultsAreBoxOnly(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir, HomeInBox: "/home/node"}
	claude, _ := Get("claude")
	env := claude.BoxEnv("/home/node")
	for _, want := range []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_UPDATES=1"} {
		if !slices.Contains(env, want) {
			t.Errorf("claude BoxEnv %v lacks %s", env, want)
		}
	}
	// Connectors stay: the switch that would drop them is never set.
	for _, kv := range env {
		if strings.HasPrefix(kv, "ENABLE_CLAUDEAI_MCP_SERVERS=") || strings.HasPrefix(kv, "DISABLE_TELEMETRY=") {
			t.Errorf("claude BoxEnv sets %s: the two documented controls are the whole box-only policy", kv)
		}
	}
	antigravity, _ := Get("antigravity")
	if env := antigravity.BoxEnv("/home/node"); len(env) != 0 {
		t.Errorf("antigravity BoxEnv = %v, want none", env)
	}
	// GROK_FOLDER_TRUST=0 is the 1.0.77 client's own documented switch: without it the project's
	// AGENTS.md and .grok/skills never load in the box.
	grok, _ := Get("grok")
	if env := grok.BoxEnv("/home/node"); !slices.Equal(env, []string{"GROK_TELEMETRY_ENABLED=false", "GROK_FOLDER_TRUST=0", "GROK_DISABLE_AUTOUPDATER=1"}) {
		t.Errorf("grok BoxEnv = %v, want the telemetry, folder-trust and update switches only", env)
	}

	codexConfig := filepath.Join(cfg.AgentDir("codex"), "config.toml")
	codexHost := "model = \"o3\"\ncheck_for_update_on_startup = true\n\n[analytics]\nenabled = true\n\n[mcp_servers.own]\ncommand = \"keep\"\n"
	mustWrite(t, codexConfig, codexHost)

	codex, _ := Get("codex")
	wiring, err := codex.MCP(cfg, "/workspace")
	if err != nil || len(wiring.Mounts) != 1 {
		t.Fatalf("codex MCP = (%+v, %v)", wiring, err)
	}
	var codexBox map[string]any
	if err := toml.Unmarshal([]byte(wiring.Mounts[0].Content), &codexBox); err != nil {
		t.Fatalf("codex overlay is not valid TOML: %v\n%s", err, wiring.Mounts[0].Content)
	}
	analytics, _ := codexBox["analytics"].(map[string]any)
	otel, _ := codexBox["otel"].(map[string]any)
	if codexBox["check_for_update_on_startup"] != false || analytics["enabled"] != false ||
		otel["exporter"] != "none" || otel["metrics_exporter"] != "none" || otel["trace_exporter"] != "none" {
		t.Errorf("codex overlay does not force the managed defaults:\n%s", wiring.Mounts[0].Content)
	}
	own, _ := codexBox["mcp_servers"].(map[string]any)
	if codexBox["model"] != "o3" || own["own"] == nil {
		t.Errorf("codex overlay lost the host's model or native MCP server:\n%s", wiring.Mounts[0].Content)
	}

	for path, want := range map[string]string{codexConfig: codexHost} {
		if after, err := os.ReadFile(path); err != nil || string(after) != want {
			t.Errorf("host file %s changed = (%q, %v)", path, after, err)
		}
	}
}

// Each adapter can reach shared tools through its mounted config or through ACP.
func TestEveryAgentReachesTheSharedServersThroughItsSupportedRoutes(t *testing.T) {
	dir := t.TempDir()
	mcpFile := filepath.Join(dir, "mcp.json")
	mustWrite(t, mcpFile, `{"mcpServers":{"x":{"url":"https://x.example/mcp"}}}`)
	cfg := &config.Config{MCPFile: mcpFile, ConfigDir: dir, HomeInBox: "/home/node"}
	for _, name := range Names() {
		ag, _ := Get(name)
		wiring, err := ag.MCP(cfg, "/workspace")
		if err != nil {
			t.Fatalf("%s MCP = %v", name, err)
		}
		servers, err := ag.ACPMCPServers(wiring, mcpFile, func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatalf("%s ACPMCPServers = %v", name, err)
		}
		if len(wiring.Mounts) == 0 && len(servers.Forwarded) == 0 {
			t.Errorf("%s: %d generated mount(s) and %d ACP server(s); want at least one route",
				name, len(wiring.Mounts), len(servers.Forwarded))
		}
	}
}

// One SSE server would take the whole session down: the pinned adapter answers such an entry with
// `RequestError.invalidRequest("Codex doesn't support MCP SSE transport protocol")`, which fails
// session/new entirely rather than dropping that one server. Coop refuses first and names it,
// because "invalid request" at session start names nothing. Every other adapter carries SSE
// through ACP — Grok speaks it for real, Claude's client decides for itself, and Antigravity declares
// nothing over ACP (its mounted config refuses SSE when it is generated).
func TestCodexRefusesAnSSEServerBeforeItsACPSessionStarts(t *testing.T) {
	dir := t.TempDir()
	mcpFile := filepath.Join(dir, "mcp.json")
	mustWrite(t, mcpFile, `{"mcpServers":{"legacy":{"type":"sse","url":"https://a.example/sse"}}}`)

	codex, _ := Get("codex")
	_, err := codex.ACPMCPServers(MCPConfig{}, mcpFile, nil)
	if err == nil || !strings.Contains(err.Error(), "codex-acp refuses") {
		t.Fatalf("codex ACPMCPServers = %v, want a refusal naming the server", err)
	}
	if !strings.Contains(err.Error(), "legacy") {
		t.Errorf("the refusal does not name the server: %v", err)
	}

	// Only Claude actually declares servers over ACP; grok and antigravity read the mounted config and
	// return nil here, so assert what each one really does rather than looping over an empty slice
	// and calling it coverage.
	for _, name := range Names() {
		if name == "codex" {
			continue
		}
		agent, _ := Get(name)
		servers, err := agent.ACPMCPServers(MCPConfig{}, mcpFile, nil)
		if err != nil {
			t.Errorf("%s refused an SSE server its client accepts: %v", name, err)
		}
		switch name {
		case "claude":
			if len(servers.Forwarded) != 1 || servers.Forwarded[0]["type"] != "sse" {
				t.Errorf("claude did not carry the SSE declaration: %+v", servers)
			}
		default:
			if servers.Forwarded != nil {
				t.Errorf("%s declares ACP servers now; this test assumed it reads the mount: %+v", name, servers)
			}
		}
	}
}

func TestCodexACPReservesNamesFromTheMountedConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir, HomeInBox: "/home/node"}
	codex, _ := Get("codex")
	settings, err := cfg.AgentSettingsDir("codex")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(settings, 0700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(settings, "config.toml"), `[mcp_servers."user.tool"]
command = "disabled-command"
enabled = false
`)
	shared := filepath.Join(dir, "shared.json")
	mustWrite(t, shared, `{"mcpServers":{"shared":{"url":"https://fixture.example/mcp","bearer_token_env_var":"TOKEN"}}}`)
	for _, tc := range []struct{ source, name string }{{"", "user.tool"}, {shared, "shared"}} {
		cfg.MCPFile = tc.source
		wiring, err := codex.MCP(cfg, "/workspace")
		if err != nil {
			t.Fatal(err)
		}
		servers, err := codex.ACPMCPServers(wiring, tc.source, func(string) (string, bool) { t.Fatal("looked up a native server credential"); return "", false })
		if err != nil || len(servers.Forwarded) != 0 || !slices.Equal(servers.NativeNames, []string{tc.name}) {
			t.Fatalf("Codex session MCP = %+v, %v", servers, err)
		}
	}
}

func TestCodexACPForwardsSharedNamesThatOnlyTheAdapterCanNormalize(t *testing.T) {
	dir := t.TempDir()
	shared := filepath.Join(dir, "shared.json")
	cfg := &config.Config{ConfigDir: dir, MCPFile: shared, HomeInBox: "/home/node"}
	codex, _ := Get("codex")
	mustWrite(t, shared, `{"mcpServers":{"native":{"command":"node"},"second name":{"command":"other"}}}`)
	wiring, err := codex.MCP(cfg, "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	servers, err := codex.ACPMCPServers(wiring, shared, nil)
	if err != nil || !slices.Equal(servers.NativeNames, []string{"native"}) || len(servers.Forwarded) != 1 || servers.Forwarded[0]["name"] != "second name" || servers.Forwarded[0]["command"] != "other" {
		t.Fatalf("mixed native and forwarded names = %+v, %v", servers, err)
	}
	mustWrite(t, shared, `{"mcpServers":{"second_name":{"command":"node"},"second name":{"command":"other"}}}`)
	wiring, err = codex.MCP(cfg, "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := codex.ACPMCPServers(wiring, shared, nil); err == nil {
		t.Fatal("accepted conflicting normalized shared names")
	}
}

// Without a native config mount the adapter needs complete definitions through ACP.
func TestCodexACPForwardsSharedServersWithoutAMount(t *testing.T) {
	dir := t.TempDir()
	mcpFile := filepath.Join(dir, "mcp.json")
	mustWrite(t, mcpFile, `{"mcpServers":{"emisar":{"command":"emisar-mcp","env":{"EMISAR_URL":"https://emisar.example","EMISAR_API_KEY":"secret"}}}}`)
	agent, _ := Get("codex")

	servers, err := agent.ACPMCPServers(MCPConfig{}, mcpFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(servers.Forwarded)
	if err != nil {
		t.Fatal(err)
	}
	// ACP requires args even for a command without arguments; both adapters share that serializer.
	want := `[{"args":[],"command":"emisar-mcp","env":[{"name":"EMISAR_API_KEY","value":"secret"},{"name":"EMISAR_URL","value":"https://emisar.example"}],"name":"emisar"}]`
	if string(got) != want {
		t.Fatalf("Codex ACP servers = %s, want %s", got, want)
	}
}

// TestClaudeProjectKey: the session-dir key dashes every non-alphanumeric char (matching
// Claude Code), so a dotted segment like ".agent" maps to "-agent" and coop resolves the
// right project dir. Ground truth: Claude stores "/x/.config" as "-x--config".
func TestClaudeProjectKey(t *testing.T) {
	cases := map[string]string{
		"/Users/a/Projects/os/coop": "-Users-a-Projects-os-coop",
		"/x/.config/hammerspoon":    "-x--config-hammerspoon",
		"/repo/.agent":              "-repo--agent",
		"/has_underscore/and.dot":   "-has-underscore-and-dot",
	}
	for in, want := range cases {
		if got := ClaudeProjectKey(in); got != want {
			t.Errorf("ClaudeProjectKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogin(t *testing.T) {
	cfg := &config.Config{}
	for name, want := range map[string][]string{
		"claude":      {"claude", "auth", "login"},
		"antigravity": {"agy", "acp", "--login"},
		"codex":       {"codex", "login", "--device-auth"},
		"grok":        {"grok", "login", "--device-auth"},
	} {
		a, _ := Get(name)
		if got := a.Login(cfg); !slices.Equal(got, want) {
			t.Errorf("%s Login = %v, want %v", name, got, want)
		}
	}
}

// TestACPRateLimitSignalsPinned pins each adapter's structured limit markers — the wire
// format the ACP controller rotates on. A change here must be a conscious adapter edit
// (the controller itself carries no provider constants).
func TestACPRateLimitSignalsPinned(t *testing.T) {
	want := map[string][]ACPSignal{
		"claude":      {{Key: "errorKind", Value: "rate_limit"}},
		"codex":       {{Value: "usageLimitExceeded"}},
		"antigravity": {{Value: "RESOURCE_EXHAUSTED"}},
		"grok":        {{Key: "http_status", Value: "402"}},
	}
	for _, name := range Names() {
		w, ok := want[name]
		if !ok {
			t.Fatalf("registered agent %s has no pinned ACP rate-signal expectation", name)
		}
		a, ok := Get(name)
		if !ok {
			t.Fatalf("agent %s not registered", name)
		}
		got := a.ACPRateLimitSignals()
		if len(got) != len(w) {
			t.Fatalf("%s signals = %+v, want %+v", name, got, w)
		}
		for i := range w {
			if got[i] != w[i] {
				t.Errorf("%s signal[%d] = %+v, want %+v", name, i, got[i], w[i])
			}
		}
	}
}

// TestACPSessionSettingsAndBoxEnv pins each adapter's ordered target settings and box env.
func TestACPSessionSettingsAndBoxEnv(t *testing.T) {
	claude, _ := Get("claude")
	target := Target{Model: "model-x", Effort: "xhigh"}
	if got := claude.ACPSessionSettings(target); !slices.Equal(got, []ACPSessionSetting{
		{Method: ACPSetConfigOption, ConfigID: "mode", Value: "bypassPermissions"},
		{Method: ACPSetConfigOption, ConfigID: "model", Value: "model-x", ResolvesAlias: true},
		{Method: ACPSetConfigOption, ConfigID: "effort", Value: "xhigh"},
	}) {
		t.Errorf("claude ACPSessionSettings = %v", got)
	}
	wantEnv := []string{"CLAUDE_CONFIG_DIR=/home/node/.claude", "CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=0",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_UPDATES=1"}
	if got := claude.BoxEnv("/home/node"); !slices.Equal(got, wantEnv) {
		t.Errorf("claude BoxEnv = %v, want %v", got, wantEnv)
	}
	// codex redirects its single-writer sqlite state OFF the shared home to a container-local
	// path, so parallel codex boxes on one account don't collide on the state runtime.
	codex, _ := Get("codex")
	if got := codex.ACPSessionSettings(target); !slices.Equal(got, []ACPSessionSetting{
		{Method: ACPSetConfigOption, ConfigID: "model", Value: "model-x"},
		{Method: ACPSetConfigOption, ConfigID: "reasoning_effort", Value: "xhigh"},
	}) {
		t.Errorf("codex ACPSessionSettings = %v", got)
	}
	if got := codex.BoxEnv("/home/node"); len(got) != 1 || got[0] != "CODEX_SQLITE_HOME=/home/node/.codex-state" {
		t.Errorf("codex BoxEnv = %v, want [CODEX_SQLITE_HOME=/home/node/.codex-state]", got)
	}
	// Fast mode comes after the model, the only order Fable 5.2 keeps it in. Codex's Fast tier
	// rides the box's config.toml and codex-acp's fast-mode option both.
	fast := Target{Model: "model-x", Effort: "xhigh", Fast: true}
	if got := claude.ACPSessionSettings(fast); !slices.Equal(got, []ACPSessionSetting{
		{Method: ACPSetConfigOption, ConfigID: "mode", Value: "bypassPermissions"},
		{Method: ACPSetConfigOption, ConfigID: "model", Value: "model-x", ResolvesAlias: true},
		{Method: ACPSetConfigOption, ConfigID: "effort", Value: "xhigh"},
		{Method: ACPSetConfigOption, ConfigID: "fast", Value: "on", Optional: true},
	}) {
		t.Errorf("claude fast ACPSessionSettings = %v", got)
	}
	if got := codex.ACPSessionSettings(fast); !slices.Equal(got, []ACPSessionSetting{
		{Method: ACPSetConfigOption, ConfigID: "model", Value: "model-x"},
		{Method: ACPSetConfigOption, ConfigID: "reasoning_effort", Value: "xhigh"},
		{Method: ACPSetConfigOption, ConfigID: "fast-mode", Value: "fast"},
	}) {
		t.Errorf("codex fast ACPSessionSettings = %v", got)
	}
	// A server's model may take no effort level and no fast mode: a refusal leaves its default.
	SetServerAccounts(func(account string) string {
		if account == "openrouter" {
			return "openrouter"
		}
		return ""
	})
	t.Cleanup(func() { SetServerAccounts(func(string) string { return "" }) })
	served := fast
	served.Accounts = []string{"openrouter"}
	if got := codex.ACPSessionSettings(served); !slices.Equal(got, []ACPSessionSetting{
		{Method: ACPSetConfigOption, ConfigID: "model", Value: "model-x"},
		{Method: ACPSetConfigOption, ConfigID: "reasoning_effort", Value: "xhigh", Optional: true},
		{Method: ACPSetConfigOption, ConfigID: "fast-mode", Value: "fast", Optional: true},
	}) {
		t.Errorf("codex server ACPSessionSettings = %v", got)
	}
	// agy takes the model by session/set_model; a target without a model sets nothing.
	antigravity, _ := Get("antigravity")
	if got := antigravity.ACPSessionSettings(target); !slices.Equal(got, []ACPSessionSetting{{Method: ACPSetModel, Value: "model-x"}}) {
		t.Errorf("antigravity ACPSessionSettings = %v", got)
	}
	if got := antigravity.ACPSessionSettings(Target{Effort: "high"}); len(got) != 0 {
		t.Errorf("antigravity ACPSessionSettings without a model = %v, want none", got)
	}
	if got := antigravity.BoxEnv("/home/node"); len(got) != 0 {
		t.Errorf("antigravity BoxEnv = %v, want none", got)
	}
	for _, n := range Names() {
		a, _ := Get(n)
		_ = a.ACPSessionSettings(target)
		_ = a.BoxEnv("/home/node")
		if n == "grok" {
			if settings := a.ACPSessionSettings(target); len(settings) != 0 {
				t.Errorf("grok should force no session settings, got %v", settings)
			}
		}
	}
}

// A controller job's Codex box starts every session from the same prompt: its config turns off
// the plugin features Codex would otherwise sync at start, while an ordinary box keeps them.
func TestCodexControllerJobConfigTurnsOffPluginSync(t *testing.T) {
	cleanCmdEnv(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	a, _ := Get("codex")
	controller, ok := a.(ControllerJobConfig)
	if !ok {
		t.Fatal("codex has no controller job config")
	}
	job, err := controller.ControllerJobMCP(cfg, "/workspace")
	if err != nil || len(job.Mounts) != 1 || job.Mounts[0].BoxPath != "/home/node/.codex/config.toml" {
		t.Fatalf("controller job config = %+v, %v", job, err)
	}
	var values map[string]any
	if err := toml.Unmarshal([]byte(job.Mounts[0].Content), &values); err != nil {
		t.Fatalf("controller job config is not TOML: %v", err)
	}
	features, _ := values["features"].(map[string]any)
	for _, off := range []string{"plugins", "remote_plugin", "recommended_plugins", "apps", "tool_suggest"} {
		if features[off] != false {
			t.Errorf("controller job config did not disable %s:\n%s", off, job.Mounts[0].Content)
		}
	}
	ordinary, err := a.MCP(cfg, "/workspace")
	if err != nil || len(ordinary.Mounts) != 1 || strings.Contains(ordinary.Mounts[0].Content, "features.") {
		t.Fatalf("an ordinary box's config = %+v, %v", ordinary, err)
	}
}

func TestCodexACPResolvesHTTPHeaders(t *testing.T) {
	for _, test := range []struct {
		name, value, resolved, want string
		lookup, present, drop       bool
	}{
		{name: "literal", value: "literal-value", want: "literal-value"},
		{name: "whole reference", value: "${TOKEN}", resolved: "exact secret", want: "exact secret", lookup: true, present: true},
		{name: "missing", value: "${TOKEN}", lookup: true, drop: true},
		{name: "no lookup", value: "${TOKEN}", drop: true},
		{name: "blank", value: "${TOKEN}", resolved: " \t", lookup: true, present: true, drop: true},
		{name: "mixed", value: "Bearer ${TOKEN}", resolved: "exact secret", lookup: true, present: true, want: "Bearer exact secret"},
		{name: "opaque secret", value: "${TOKEN}", resolved: "${OTHER}", lookup: true, present: true, want: "${OTHER}"},
		{name: "opaque mixed secret", value: "Bearer ${TOKEN}", resolved: "${OTHER}", lookup: true, present: true, want: "Bearer ${OTHER}"},
	} {
		t.Run(test.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "mcp.json")
			raw, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"server": map[string]any{"url": "https://example.test/mcp", "headers": map[string]string{"X-Token": test.value}}}})
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, file, string(raw))
			var lookup func(string) (string, bool)
			if test.lookup {
				lookup = func(name string) (string, bool) {
					if name != "TOKEN" {
						t.Fatalf("unexpected variable %q", name)
					}
					return test.resolved, test.present
				}
			}
			agent, _ := Get("codex")
			servers, err := agent.ACPMCPServers(MCPConfig{}, file, lookup)
			if test.drop {
				if err != nil || len(servers.Forwarded) != 0 {
					t.Fatalf("header refusal: %v", err)
				}
				return
			}
			if err != nil || len(servers.Forwarded) != 1 {
				t.Fatalf("servers: %+v %v", servers, err)
			}
			headers := servers.Forwarded[0]["headers"].([]map[string]any)
			if len(headers) != 1 || headers[0]["name"] != "X-Token" || headers[0]["value"] != test.want {
				t.Fatalf("outgoing headers: %+v", headers)
			}
		})
	}
}

// A command that names no agent picks the default one when it is available, whatever its place in
// the alphabetical registry order, and otherwise the first available.
func TestFirstChoicePrefersTheDefaultAgent(t *testing.T) {
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{[]string{"antigravity", "claude", "codex", "grok"}, "claude"},
		{[]string{"antigravity", "codex"}, "antigravity"},
		{[]string{"grok"}, "grok"},
		{nil, ""},
	} {
		if got := FirstChoice(tc.names); got != tc.want {
			t.Errorf("FirstChoice(%v) = %q, want %q", tc.names, got, tc.want)
		}
	}
}

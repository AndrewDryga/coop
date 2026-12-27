package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/ui"
)

// presetsRepo lays out a repo with one valid preset ("frontier") and one broken one.
func presetsRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	good := filepath.Join(repo, ".agent", "presets", "frontier")
	if err := os.MkdirAll(good, 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := "lead:\n" +
		"  agent: [claude:claude-fable-5@work, codex:gpt-5.6-sol/xhigh]\n" +
		"  prompt: roles/lead.md\n" +
		"roles:\n" +
		"  critic: {mode: consult, agent: [codex:gpt-5.6-sol/xhigh, grok:grok-4.5/high]}\n" +
		"  fast: {mode: delegate, agent: antigravity:gemini-3.8-flash, when: [boilerplate, bulk-edits], prompt: roles/fast.md}\n"
	if err := os.WriteFile(filepath.Join(good, "preset.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	// The critic deliberately configures no prompt: its block must cost no Prompt line.
	if err := os.MkdirAll(filepath.Join(good, "roles"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"lead.md", "fast.md"} {
		if err := os.WriteFile(filepath.Join(good, "roles", f), []byte("extra\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bad := filepath.Join(repo, ".agent", "presets", "broken")
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "preset.yaml"), []byte("roles: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

// `coop presets` is a real command: bare lists every preset (a broken one shows its
// error instead of hiding), `coop presets <name>` shows the full recipe, and the usual
// grammar rules hold (`ls` redirects, extra args error, unknown preset fails loud).
func TestCmdPresets(t *testing.T) {
	a := &app{cfg: &config.Config{RepoOverride: presetsRepo(t), ConfigDir: t.TempDir()}}

	list := captureStdout(t, func() {
		if code, err := a.cmdPresets(nil); code != 0 || err != nil {
			t.Errorf("cmdPresets() = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{
		"PRESET", "FIRST LEAD MODEL", "ROLES", "SOURCE",
		"frontier  claude:claude-fable-5@work", "1 adviser, 1 editor", "project",
		"broken", "✗ Could not load this preset", "The lead needs an agent.",
	} {
		if !strings.Contains(list, want) {
			t.Errorf("listing missing %q:\n%s", want, list)
		}
	}

	if code, err := a.cmdPresets([]string{"ghost"}); code != 2 || err == nil || !strings.Contains(err.Error(), `No preset named "ghost"`) {
		t.Errorf("unknown preset = (%d, %v), want a loud miss", code, err)
	}
	if code, err := a.cmdPresets([]string{"ls"}); code != 2 || err == nil || !strings.Contains(err.Error(), "already lists") {
		t.Errorf("presets ls = (%d, %v), want the redirect", code, err)
	}
	if code, err := a.cmdPresets([]string{"a", "b"}); code != 2 || err == nil {
		t.Errorf("extra args = (%d, %v), want a usage error", code, err)
	}

	// An empty repo lists nothing, with the pointer to the scaffolder.
	b := &app{cfg: &config.Config{RepoOverride: t.TempDir(), ConfigDir: t.TempDir()}}
	empty := captureStdout(t, func() {
		if code, err := b.cmdPresets(nil); code != 0 || err != nil {
			t.Errorf("cmdPresets(empty) = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(empty, "No presets yet.") || !strings.Contains(empty, "coop presets init") {
		t.Errorf("empty listing should point at the scaffolder:\n%s", empty)
	}
}

// The preset projection is ONE renderer with two doors: `coop presets <name>` and
// `coop help <name>` must print the same bytes, or the two will drift apart the first time
// somebody edits one of them.
func TestPresetDetailIsOneRendererBehindBothDoors(t *testing.T) {
	repo := presetsRepo(t)
	cfg := &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), BoxHome: t.TempDir()}
	a := &app{cfg: cfg}

	show := captureStdout(t, func() {
		if code, err := a.cmdPresets([]string{"frontier"}); code != 0 || err != nil {
			t.Errorf("cmdPresets(frontier) = (%d, %v)", code, err)
		}
	})
	help := captureStdout(t, func() {
		if code, err := helpForPath([]string{"frontier"}, cfg, true); code != 0 || err != nil {
			t.Errorf("helpForPath(frontier) = (%d, %v), want (0, nil)", code, err)
		}
	})
	if show != help {
		t.Errorf("coop presets <name> and coop help <name> drifted:\n--- presets ---\n%s\n--- help ---\n%s", show, help)
	}
	want := `frontier: a preset for multiple models and providers to work together

RUN IT
  coop frontier       start an interactive session with the lead agent
  coop loop frontier  work through tasks with this preset
  coop acp frontier   use this preset in your editor

LEAD MODELS (tried in order when one is unavailable):
  Agent:  claude:claude-fable-5@work codex:gpt-5.6-sol/xhigh
  Prompt: .agent/presets/frontier/roles/lead.md

ROLES AVAILABLE TO THE LEAD
  critic   Mode: consult — read-only advice
           Agent: codex:gpt-5.6-sol/xhigh, grok:grok-4.5/high

  fast     Mode: delegate — edits files; never commits; runs one at a time
           Agent: antigravity:gemini-3.8-flash
           When: boilerplate and bulk edits
           Prompt: .agent/presets/frontier/roles/fast.md

EDIT THIS PRESET
  .agent/presets/frontier/preset.yaml

For a guide to creating and using presets:
  coop help presets
`
	if show != want {
		t.Errorf("preset projection drifted:\n--- got ---\n%s\n--- want ---\n%s", show, want)
	}
}

// A role with no routing hints and no prompt costs no line — an absent prompt never prints
// "Coop default" or an empty label — and every label starts at ONE column, however long the
// longest role name is.
func TestPresetDetailBlocksAlignOnTheLongestRoleName(t *testing.T) {
	repo := t.TempDir()
	dir := filepath.Join(repo, ".agent", "presets", "wide")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := "lead: {agent: claude}\n" +
		"roles:\n" +
		"  documentation-reviewer: {mode: consult, agent: codex, when: [docs]}\n" +
		"  fast: {mode: delegate, agent: codex}\n"
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := preset.Load(repo, "", "wide")
	if err != nil {
		t.Fatal(err)
	}
	out := presetDetail(p, repo, ui.Palette{})
	_, roles, ok := strings.Cut(out, "ROLES AVAILABLE TO THE LEAD\n")
	if !ok {
		t.Fatalf("the preset has roles, so the detail must have their section:\n%s", out)
	}
	column := -1
	for _, line := range strings.Split(roles, "\n") {
		for _, label := range []string{"Mode:", "Agent:", "When:"} {
			at := strings.Index(line, label)
			if at < 0 {
				continue
			}
			if column == -1 {
				column = at
			}
			if at != column {
				t.Errorf("label %q starts at column %d, want %d (one gutter across the preset): %q", label, at, column, line)
			}
		}
	}
	if column != 2+len("documentation-reviewer")+3 {
		t.Errorf("gutter = %d, want the longest role name plus its separator", column)
	}
	if strings.Contains(roles, "Prompt:") {
		t.Errorf("no role configures a prompt, so no Prompt row belongs here:\n%s", out)
	}
	if n := strings.Count(out, "When:"); n != 1 {
		t.Errorf("only one role has routing hints, got %d When rows:\n%s", n, out)
	}
	// One lead target cannot fall back, so it never promises it will.
	if strings.Contains(out, "Lead models") {
		t.Errorf("a single lead target should read as one model:\n%s", out)
	}
}

// `coop help <name>` resolves like a run does: a built-in command and a registered agent win a
// name collision, then a project preset, then a global one. A name nobody claims is unknown
// (exit 2), and a preset whose YAML is broken returns THAT error, as a page coop could not show
// (exit 1), rather than pretending the name doesn't exist. All of it is file-only — no runtime, no box.
func TestHelpTopicResolutionOrder(t *testing.T) {
	repo := t.TempDir()
	global := t.TempDir()
	write := func(root, name, body string) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	projectRoot := filepath.Join(repo, ".agent", "presets")
	// A project preset and a global one under the same name, plus presets named after a
	// command and an agent — neither may shadow the real page.
	write(projectRoot, "shared", "lead: {agent: claude:opus}\n")
	write(global, "shared", "lead: {agent: codex:gpt-5.6-sol}\n")
	write(global, "onlyglobal", "lead: {agent: grok:grok-4.5}\n")
	write(projectRoot, "loop", "lead: {agent: claude:opus}\n")
	write(projectRoot, "antigravity", "lead: {agent: claude:opus}\n")
	write(projectRoot, "wrecked", "lead: {agent: claude}\nroles: {x: {mode: nonsense, agent: codex}}\n")

	cfg := &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), BoxHome: global}
	t.Setenv("COOP_PRESETS_DIR", global)
	run := func(topic string) (string, int) {
		t.Helper()
		var code int
		out := captureStdout(t, func() { code, _ = helpForPath([]string{topic}, cfg, true) })
		return out, code
	}

	if out, code := run("shared"); code != 0 || !strings.Contains(out, "claude:opus") {
		t.Errorf("project preset should win over the global one: (%d)\n%s", code, out)
	}
	if out, code := run("onlyglobal"); code != 0 || !strings.Contains(out, "grok:grok-4.5") {
		t.Errorf("a global preset is a help topic too: (%d)\n%s", code, out)
	}
	if out, code := run("loop"); code != 0 || !strings.Contains(out, "coop loop") || strings.Contains(out, "Run it") {
		t.Errorf("the loop COMMAND keeps its page against a preset of the same name: (%d)\n%s", code, out)
	}
	if out, code := run("antigravity"); code != 0 || !strings.Contains(out, "run Antigravity in the box") {
		t.Errorf("the antigravity AGENT keeps its page against a preset of the same name: (%d)\n%s", code, out)
	}
	if _, code := run("nonsense-name"); code != 2 {
		t.Errorf("unknown topic = %d, want 2", code)
	}
	broken := captureStderr(t, func() {
		if code, _ := helpForPath([]string{"wrecked"}, cfg, true); code != 1 {
			t.Errorf("a broken preset = %d, want 1", code)
		}
	})
	if !strings.Contains(broken, "mode \"nonsense\"") {
		t.Errorf("a broken preset should surface its validation error, not an unknown command:\n%s", broken)
	}
}

// A global preset's paths stay usable and its origin is labeled, so a file outside the checkout
// is never mistaken for one inside it.
func TestPresetDetailLabelsAGlobalOrigin(t *testing.T) {
	repo := t.TempDir()
	global := t.TempDir()
	dir := filepath.Join(global, "review")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte("lead: {agent: claude:opus}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := preset.Load(repo, global, "review")
	if err != nil {
		t.Fatal(err)
	}
	out := presetDetail(p, repo, ui.Palette{})
	if !strings.Contains(out, filepath.ToSlash(dir)+"/preset.yaml (global)") {
		t.Errorf("a global preset shows its own path, labeled:\n%s", out)
	}
	if !strings.Contains(out, "review: a preset for Claude") {
		t.Errorf("the summary comes from the preset's shape, not its name:\n%s", out)
	}
}

// `coop presets init [name]` scaffolds the documented template (default name frontier),
// which then lists and shows like any hand-written preset; re-init refuses to clobber.
func TestCmdPresetsInit(t *testing.T) {
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir(), ConfigDir: t.TempDir()}}
	if code, err := a.cmdPresets([]string{"init"}); code != 0 || err != nil {
		t.Fatalf("presets init = (%d, %v)", code, err)
	}
	list := captureStdout(t, func() {
		if code, err := a.cmdPresets(nil); code != 0 || err != nil {
			t.Errorf("cmdPresets() after init = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{"frontier", "claude:claude-opus-5-6", "2 advisers, 1 editor", "project"} {
		if !strings.Contains(list, want) {
			t.Errorf("scaffolded preset should list cleanly, missing %q:\n%s", want, list)
		}
	}
	// init also writes every prompt file the recipe references (all under roles/) — including
	// the critic's, so the show view has a real path to print beneath all four.
	for _, rel := range []string{"lead.md", "thinker.md", "critic.md", "fast.md"} {
		if _, err := os.Stat(filepath.Join(a.cfg.RepoOverride, ".agent", "presets", "frontier", "roles", rel)); err != nil {
			t.Errorf("init should scaffold roles/%s: %v", rel, err)
		}
	}
	show := captureStdout(t, func() {
		if code, err := a.cmdPresets([]string{"frontier"}); code != 0 || err != nil {
			t.Errorf("cmdPresets(frontier) = (%d, %v)", code, err)
		}
	})
	for _, rel := range []string{"lead.md", "thinker.md", "critic.md", "fast.md"} {
		if !strings.Contains(show, "Prompt: .agent/presets/frontier/roles/"+rel) {
			t.Errorf("show should point at the scaffolded roles/%s:\n%s", rel, show)
		}
	}
	if code, err := a.cmdPresets([]string{"init"}); code != 2 || err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("re-init = (%d, %v), want a refusal", code, err)
	}
	// A custom name lands under its own folder; extra args and bad names are usage errors.
	if code, err := a.cmdPresets([]string{"init", "myteam"}); code != 0 || err != nil {
		t.Fatalf("presets init myteam = (%d, %v)", code, err)
	}
	if _, err := os.Stat(filepath.Join(a.cfg.RepoOverride, ".agent", "presets", "myteam", "preset.yaml")); err != nil {
		t.Errorf("named init should write its own folder: %v", err)
	}
	if code, err := a.cmdPresets([]string{"init", "a", "b"}); code != 2 || err == nil {
		t.Errorf("extra init args = (%d, %v), want a usage error", code, err)
	}
	if code, err := a.cmdPresets([]string{"init", "../evil"}); code != 2 || err == nil {
		t.Errorf("bad init name = (%d, %v), want a refusal", code, err)
	}
}

func TestCmdPresetsInitPreservesIncompleteDestinations(t *testing.T) {
	for _, shape := range []string{"empty", "prompt", "file", "dangling", "external"} {
		t.Run(shape, func(t *testing.T) {
			repo, outside := t.TempDir(), t.TempDir()
			dest := filepath.Join(repo, preset.Dir, "custom")
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				t.Fatal(err)
			}
			kept := dest
			switch shape {
			case "empty":
				if err := os.Mkdir(dest, 0o700); err != nil {
					t.Fatal(err)
				}
			case "prompt", "file":
				if shape == "prompt" {
					kept = filepath.Join(dest, "roles", "lead.md")
					if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(kept, []byte("my instructions"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "dangling", "external":
				target := outside
				if shape == "dangling" {
					target = filepath.Join(outside, "absent")
				}
				if err := os.Symlink(target, dest); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Lstat(kept)
			if err != nil {
				t.Fatal(err)
			}
			a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			out := captureStdout(t, func() {
				code, err := a.cmdPresets([]string{"init", "custom"})
				if code != 2 || err == nil || !strings.Contains(err.Error(), "already exists but is incomplete") ||
					!strings.Contains(err.Error(), "Inspect that folder") {
					t.Fatalf("incomplete preset refusal = %d, %v", code, err)
				}
			})
			if out != "" {
				t.Fatalf("failed init announced success: %q", out)
			}
			after, err := os.Lstat(kept)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
				t.Fatalf("CLI replaced existing entry: %v", err)
			}
			if shape == "prompt" || shape == "file" {
				if data, err := os.ReadFile(kept); err != nil || string(data) != "my instructions" {
					t.Fatal("CLI changed user content")
				}
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("CLI wrote outside the repository: %v, %v", entries, err)
			}
		})
	}
}

// The complete reference ends with the pages for THIS project's presets: `coop frontier` is a
// command a person can run here, and the manual is where every runnable command is explained. The
// generated docs stay free of them — a project's presets are its state, not the tool's manual.
func TestManualEndsWithThisProjectsPresets(t *testing.T) {
	repo := presetsRepo(t)
	cfg := &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), BoxHome: t.TempDir()}

	pages := presetManualPages(cfg)
	if !strings.HasPrefix(pages, "\n"+manualSeparator+"\n\n") {
		t.Fatalf("a preset page must arrive behind the manual's separator, got:\n%s", pages)
	}
	if !strings.Contains(pages, "frontier: a preset for multiple models") {
		t.Errorf("the project's preset is missing from the manual:\n%s", pages)
	}
	if strings.Contains(RenderManual(), "frontier:") {
		t.Error("RenderManual is the tool's documentation — a project's preset must not be in it")
	}
}

// A preset folder a box named with an escape sequence is not a preset, even with a preset.yaml
// that would load: coop presets lists it among the broken ones, its name escaped, and never prints
// the raw sequence.
func TestCmdPresetsListsAControlCharacterNameAsBroken(t *testing.T) {
	cfg := freshConfig(t)
	writePresetFile(t, cfg.RepoOverride, "team\x1b[2J", "lead: {agent: claude}\n")
	writePresetFile(t, cfg.RepoOverride, "frontier", "lead: {agent: claude}\n")
	out := captureStdout(t, func() { _, _ = (&app{cfg: cfg}).cmdPresets(nil) })
	if strings.Contains(out, "\x1b[2J") || !strings.Contains(out, `team\u001B[2J`) {
		t.Fatalf("the list printed the name raw or not at all:\n%q", out)
	}
	if !strings.Contains(out, "Could not load this preset") || !strings.Contains(out, "frontier") {
		t.Errorf("the list should keep the good preset and show the other as broken:\n%s", out)
	}
	if strings.Contains(out, "Show the problem") {
		t.Errorf("the list points at a name coop presets cannot show:\n%s", out)
	}
}

// A box can also write a preset's preset.yaml, and the target parser takes a model name as it is,
// so the lead model's cell is escaped like the name: an OSC 52 sequence in it would otherwise write
// the person's clipboard just by listing presets.
// A lead model holding an escape sequence is refused when the preset loads (agent.ParseTarget), and
// coop presets shows that refusal with the target escaped, never the raw sequence.
func TestCmdPresetsEscapesTheLeadModel(t *testing.T) {
	cfg := freshConfig(t)
	writePresetFile(t, cfg.RepoOverride, "team", "lead: {agent: \"claude:x\\e]52;c;SGk=\\a\"}\n")
	out := captureStdout(t, func() { _, _ = (&app{cfg: cfg}).cmdPresets(nil) })
	if strings.ContainsAny(out, "\x1b\x07") || !strings.Contains(out, `"claude:x\x1b]52;c;SGk=\a" is not a valid target`) ||
		!strings.Contains(out, "A model name cannot contain control or invisible characters.") {
		t.Fatalf("the lead model printed raw, or its refusal is missing:\n%q", out)
	}
}

// A box can write a preset folder's preset.yaml, so presetDetail escapes every value it prints from
// one: no escape sequence, bidirectional override or zero-width character reaches the terminal.
func TestPresetDetailEscapesWhatThePresetNames(t *testing.T) {
	repo := t.TempDir()
	p := &preset.Preset{
		Name: "plain", Dir: filepath.Join(repo, ".agent", "presets", "plain\u202e"),
		LeadTargets:    []agents.Target{{Provider: "claude"}},
		LeadPromptPath: "roles/lead\u200b.md",
		Roles: []preset.Role{{
			Name: "rev\x1b[2Jiewer", Mode: "native", Targets: []agents.Target{{Provider: "codex"}},
			When: []string{"\x1b]52;c;cGF5bG9hZA==\a"}, Subagent: "sub\u202eagent", PromptPath: "roles/\x1b[31mred.md",
		}},
	}
	out := presetDetail(p, repo, ui.Palette{})
	for _, r := range out {
		if r != '\n' && (r < 0x20 || r == 0x7f || r == '\u202e' || r == '\u200b') {
			t.Fatalf("presetDetail printed the raw character %U:\n%q", r, out)
		}
	}
	for _, want := range []string{`\u202E`, `\u200B`, `\u001B]52`, `rev\u001B[2Jiewer`, `sub\u202Eagent`} {
		if !strings.Contains(out, want) {
			t.Errorf("presetDetail does not show %s escaped:\n%s", want, out)
		}
	}
}

// A preset runs as `coop <name>`, and dispatch tries Coop's own commands and then the agents
// first, so a preset under one of those names could never start; a name outside the preset
// character set would need shell quoting the printed "coop <name>" hint does not have. presets
// init refuses every such name with the reason, exits 2 and creates nothing.
func TestCmdPresetsInitRefusesNamesThatCanNeverRun(t *testing.T) {
	taken := append(append([]string{"ls"}, topLevelCommands...), agents.Names()...)
	for _, name := range append(taken, "bad name!", "Frontier", "codex:fast", "caf\u00E9-team", "_x") {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			var code int
			var err error
			out := captureStderr(t, func() { code, err = a.cmdPresets([]string{"init", name}) })
			usage := asUsage(err)
			if code != 2 || usage == nil || usage.Headline != `Cannot name a preset "`+name+`"` || usage.Cause == "" {
				t.Fatalf("presets init %q = (%d, %v), want the refusal block", name, code, err)
			}
			if strings.Contains(out, "Created preset") {
				t.Errorf("a refused name announced success:\n%s", out)
			}
			if _, statErr := os.Stat(filepath.Join(repo, ".agent")); !os.IsNotExist(statErr) {
				t.Errorf("a refused name created .agent: %v", statErr)
			}
		})
	}
	for name, want := range map[string]string{
		"claude":    `"claude" is also an agent, so coop claude starts that agent instead.`,
		"tasks":     `"tasks" is also a co:op command, so coop tasks runs that command instead.`,
		"init":      `"init" is also a co:op command, so coop init runs that command instead.`,
		"ls":        `"ls" is also a presets command word, so coop presets ls never shows this preset.`,
		"bad name!": preset.NameRule,
	} {
		_, err := (&app{cfg: &config.Config{RepoOverride: t.TempDir(), ConfigDir: t.TempDir()}}).cmdPresets([]string{"init", name})
		if usage := asUsage(err); usage == nil || usage.Cause != want {
			t.Errorf("presets init %q gave %v; want the cause %q", name, err, want)
		}
	}
}

// A preset that already carries such a name (made before the refusal, or by hand) is not offered
// as a runnable row: coop presets gives it its own block naming the folder to rename, the example
// row offers a preset that really starts, and a name outside the character set says which
// characters a preset name uses.
func TestCmdPresetsFlagsPresetsThatCannotStart(t *testing.T) {
	cfg := freshConfig(t)
	for _, name := range []string{"claude", "tasks", "Team", "review"} {
		writePresetFile(t, cfg.RepoOverride, name, "lead: {agent: codex}\n")
	}
	out := captureStdout(t, func() {
		if code, err := (&app{cfg: cfg}).cmdPresets(nil); code != 0 || err != nil {
			t.Fatalf("cmdPresets() = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{
		"PRESET  FIRST LEAD MODEL  ROLES  SOURCE\nreview  codex             none   project\n",
		"claude\n  \u26A0 Rename this preset\n\n      .agent/presets/claude\n      \"claude\" is also an agent, so coop claude starts that agent instead.\n",
		"tasks\n  \u26A0 Rename this preset\n\n      .agent/presets/tasks\n      \"tasks\" is also a co:op command, so coop tasks runs that command instead.\n",
		"Team\n  \u2717 Could not load this preset\n\n      \"Team\" is not a usable preset name.\n      " + preset.NameRule + "\n      Rename its folder to use this preset.\n",
		"coop review          start the lead agent with its team",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("listing lacks %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"claude    codex", "tasks     codex", "coop claude  ", "coop presets claude"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("listing offers a preset that cannot start (%q):\n%s", unwanted, out)
		}
	}
}

// The preset page and the manual answer "how do I run this", so a preset whose name Coop runs as
// something else never claims `coop <name>` starts it: the page says to rename it instead, and the
// manual, which lists what this project can run, leaves it out.
func TestPresetPagesNeverOfferANameThatRunsSomethingElse(t *testing.T) {
	cfg := freshConfig(t)
	writePresetFile(t, cfg.RepoOverride, "claude", "lead: {agent: codex}\n")
	writePresetFile(t, cfg.RepoOverride, "review", "lead: {agent: codex}\n")
	page := captureStdout(t, func() {
		if code, err := (&app{cfg: cfg}).cmdPresets([]string{"claude"}); code != 0 || err != nil {
			t.Fatalf("presets claude = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(page, "RUN IT\n  \"claude\" is also an agent, so coop claude starts that agent instead.\n  Rename its folder to use this preset.\n") ||
		strings.Contains(page, "coop loop claude") {
		t.Errorf("the page for a preset named after an agent offers commands that start the agent:\n%s", page)
	}
	manual := presetManualPages(cfg)
	if strings.Contains(manual, "claude:") || !strings.Contains(manual, "review:") {
		t.Errorf("the manual should list review and leave out the preset coop claude never starts:\n%s", manual)
	}
}

// A preset Coop could not write is the command failing (exit 1), not rejected input; an existing
// preset stays a refusal (exit 2).
func TestCmdPresetsInitExitsOneWhenItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	repo := t.TempDir()
	presets := filepath.Join(repo, ".agent", "presets")
	if err := os.MkdirAll(presets, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(presets, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(presets, 0o755) })
	a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	if code, err := a.cmdPresets([]string{"init", "review"}); code != 1 || err == nil || !strings.Contains(err.Error(), `Could not create preset "review"`) {
		t.Errorf("presets init into a read-only folder = (%d, %v), want exit 1", code, err)
	}
}

func TestPresetJobExportReadsOnlyTheConfiguredGlobalRecipe(t *testing.T) {
	global := t.TempDir()
	t.Setenv("COOP_PRESETS_DIR", global)
	repo := presetsRepo(t)
	a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	// The checkout contains frontier. Export cannot discover a recipe there.
	// The refusal says why: export reads only global presets, not that no preset exists.
	if code, err := a.cmdPresets([]string{"frontier", "--export-job"}); code != 2 || err == nil ||
		!strings.Contains(err.Error(), `No global preset named "frontier"`) || !strings.Contains(err.Error(), "Only global presets can be exported") {
		t.Fatalf("export of a checkout-only recipe = (%d, %v), want the global-only refusal", code, err)
	}
	// An invalid name is refused with the name rule, not as a missing global preset.
	if code, err := a.cmdPresets([]string{"Bad_Name", "--export-job"}); code != 2 || err == nil ||
		!strings.Contains(err.Error(), preset.NameRule) || strings.Contains(err.Error(), "No global preset") {
		t.Fatalf("export of an invalid name = (%d, %v), want the name rule", code, err)
	}
	// A failure to read the global folder is a command that could not do its job: exit 1.
	t.Setenv("COOP_PRESETS_DIR", "relative")
	if code, err := a.cmdPresets([]string{"frontier", "--export-job"}); code != 1 || err == nil {
		t.Fatalf("export from a relative global folder = (%d, %v), want exit 1", code, err)
	}
	t.Setenv("COOP_PRESETS_DIR", global)
	dir := filepath.Join(global, "frontier")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	spec := "lead: {agent: codex, prompt: lead.md}\nroles:\n  reader: {mode: consult, agent: claude:opus}\n"
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lead.md"), []byte("Read the reviewed change."), 0600); err != nil {
		t.Fatal(err)
	}
	raw := captureStdout(t, func() {
		if code, err := a.cmdPresets([]string{"frontier", "--export-job"}); code != 0 || err != nil {
			t.Fatalf("export = %d, %v", code, err)
		}
	})
	var exported struct {
		Targets []string `json:"targets"`
		Preset  struct {
			LeadPrompt string `json:"lead_prompt"`
			Roles      []struct {
				Targets []string `json:"targets"`
			}
		}
	}
	if err := json.Unmarshal([]byte(raw), &exported); err != nil {
		t.Fatal(err)
	}
	if len(exported.Targets) != 1 || exported.Targets[0] != "codex@default" || exported.Preset.LeadPrompt != "Read the reviewed change." || len(exported.Preset.Roles) != 1 || exported.Preset.Roles[0].Targets[0] != "claude:opus@default" {
		t.Fatalf("export changed the global recipe: %s", raw)
	}
	file := filepath.Join(dir, "preset.yaml")
	spec = "lead: {agent: codex@work}\nroles:\n  reader: {mode: consult, agent: codex}\n"
	if err := os.WriteFile(file, []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	raw = captureStdout(t, func() {
		if _, err := a.exportJobPreset("frontier"); err != nil {
			t.Fatal(err)
		}
	})
	if err := json.Unmarshal([]byte(raw), &exported); err != nil || exported.Preset.Roles[0].Targets[0] != "codex@work" {
		t.Fatalf("lost inherited account: %s", raw)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(spec, "agent: codex}", "agent: codex@personal}", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.exportJobPreset("frontier"); err == nil || !strings.Contains(err.Error(), "remote controller") {
		t.Fatalf("mixed job: %v", err)
	}
}

// coop presets --json lists every preset a run here can name, project and global, with where it
// lives and what it runs; a broken preset carries its problem instead of being dropped.
func TestCmdPresetsJSON(t *testing.T) {
	repo := presetsRepo(t)
	global := t.TempDir()
	t.Setenv("COOP_PRESETS_DIR", global)
	for name, spec := range map[string]string{
		"review":   "lead: {agent: codex/high}\nroles:\n  reader: {mode: consult, agent: claude:opus}\n",
		"frontier": "lead: {agent: grok}\n", // shadowed by the project's frontier
	} {
		dir := filepath.Join(global, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(spec), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	raw := captureStdout(t, func() {
		if code, err := a.cmdPresets([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("cmdPresets(--json) = (%d, %v)", code, err)
		}
	})
	var doc presetsJSON
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, raw)
	}
	if doc.Version != 1 || len(doc.Presets) != 3 {
		t.Fatalf("doc = %s, want broken, frontier and review", raw)
	}
	broken, frontier, review := doc.Presets[0], doc.Presets[1], doc.Presets[2]
	repo, err := filepath.EvalSymlinks(repo) // the repository resolves to its real path (macOS /private)
	if err != nil {
		t.Fatal(err)
	}
	if broken.Name != "broken" || !strings.Contains(broken.Error, "The lead needs an agent.") || broken.Lead != nil ||
		broken.Path != filepath.Join(repo, ".agent", "presets", "broken", "preset.yaml") {
		t.Errorf("broken = %+v, want its path and problem", broken)
	}
	if frontier.Source != "project" || strings.Join(frontier.Lead, ",") != "claude:claude-fable-5@work,codex:gpt-5.6-sol/xhigh" ||
		len(frontier.Roles) != 2 || frontier.Roles[1].Name != "fast" || frontier.Roles[1].Mode != "delegate" ||
		strings.Join(frontier.Roles[1].When, ",") != "boilerplate,bulk-edits" || frontier.Error != "" {
		t.Errorf("frontier = %+v, want the project preset with its roles", frontier)
	}
	if review.Source != "global" || review.Path != filepath.Join(global, "review", "preset.yaml") ||
		strings.Join(review.Lead, ",") != "codex/high" || len(review.Roles) != 1 ||
		strings.Join(review.Roles[0].Targets, ",") != "claude:opus" {
		t.Errorf("review = %+v, want the global preset", review)
	}

	if code, err := a.cmdPresets([]string{"frontier", "--json"}); code != 2 || err == nil {
		t.Errorf("presets <name> --json = (%d, %v), want a usage error", code, err)
	}
}

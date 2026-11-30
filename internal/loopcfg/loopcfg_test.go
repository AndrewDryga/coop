package loopcfg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func write(t *testing.T, body string) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "loop.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

// An absent file is not an error — it's "all built-in defaults".
func TestLoadAbsent(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("absent loop.yaml should be nil error, got %v", err)
	}
	if c == nil || len(c.Work.Agent) != 0 || c.Signoff.Rounds != nil || c.Preflight.Enabled || c.Between.Enabled {
		t.Errorf("absent file should decode to a zero Config, got %+v", c)
	}
	if c.MCPDisabled() {
		t.Error("absent file must not disable MCP (mcp is tri-state; nil = today's behavior)")
	}
}

// mcp: is tri-state — only an explicit false disables; absent and explicit true keep the default
// (MCP mounts whenever mcp.json has servers).
func TestLoadMCP(t *testing.T) {
	for body, wantDisabled := range map[string]bool{
		"mcp: false\n":            true,
		"mcp: true\n":             false,
		"work:\n  agent: [codex]": false, // key absent
	} {
		c, err := Load(write(t, body))
		if err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
		if c.MCPDisabled() != wantDisabled {
			t.Errorf("MCPDisabled() with %q = %v, want %v", body, c.MCPDisabled(), wantDisabled)
		}
	}
}

func TestLoadFull(t *testing.T) {
	repo := write(t, `
work:
  agent: [frontier, claude:opus, codex:gpt-5.6-luna]
  command: [make, loop-iter]
signoff:
  rounds: 7
  agent: [codex:gpt-5.6-sol/xhigh, claude:fable]
  prompt: |
    - The changelog is updated.
preflight:
  enabled: true
  prompt: |
    Also drop stale screenshots.
between:
  enabled: true
  agent: [claude:sonnet]
  writes: repo
  prompt: |
    Audit the finished task.
verify:
  enabled: true
  agent: [grok]
  writes: tasks
  prompt: |
    Exercise the affected feature.
`)
	c, err := Load(repo)
	if err != nil {
		t.Fatalf("valid config should load: %v", err)
	}
	if len(c.Work.Agent) != 3 || c.Work.Agent[0] != "frontier" {
		t.Errorf("work.agent = %v", c.Work.Agent)
	}
	if c.Signoff.Rounds == nil || *c.Signoff.Rounds != 7 || len(c.Signoff.Agent) != 2 {
		t.Errorf("signoff = %+v", c.Signoff)
	}
	if !c.Preflight.Enabled || c.Preflight.Prompt == "" {
		t.Errorf("preflight = %+v", c.Preflight)
	}
	if !c.Between.Enabled || len(c.Between.Agent) != 1 || c.Between.Prompt == "" {
		t.Errorf("between = %+v", c.Between)
	}
	if !c.Between.Writes.RepositoryWritable() {
		t.Errorf("between.writes = %q, want repo", c.Between.Writes)
	}
	if !c.Verify.Enabled || len(c.Verify.Agent) != 1 || c.Verify.Agent[0] != "grok" || c.Verify.Prompt == "" {
		t.Errorf("verify = %+v", c.Verify)
	}
	if c.Verify.Writes.RepositoryWritable() {
		t.Errorf("verify.writes = %q, want tasks", c.Verify.Writes)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]string{
		"unknown top-level key":     "signoffs:\n  rounds: 5\n",
		"unknown nested key":        "signoff:\n  round: 5\n",
		"malformed target rung":     "work:\n  agent: [\"claude:opus:extra\"]\n",
		"preset rung with model":    "work:\n  agent: [frontier:opus]\n", // unknown provider 'frontier'
		"bad preset name":           "work:\n  agent: [\"has space\"]\n",
		"between enabled no prompt": "between:\n  enabled: true\n",
		"unknown review writes":     "signoff:\n  writes: source\n",
		"second document":           "work:\n  agent: [claude]\n---\nwork:\n  agent: [grok]\n",
		"empty second document":     "work:\n  agent: [claude]\n---\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(write(t, body)); err == nil {
				t.Errorf("expected error for:\n%s", body)
			}
		})
	}
}

// A refusal names the file and the line the person edits, never the parser behind it: before, an
// unknown key printed "yaml: unmarshal errors:" ahead of the line. The YAML problem stays underneath
// so the CLI can escape it exactly as written.
func TestLoadNamesTheFileAndLineWithoutTheParser(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"unknown key", "# comment\nwork: {bogus: 1}\n", File + ` line 2: unknown setting "bogus"`},
		{"two unknown keys", "work:\n  bogus: 1\nsignoff:\n  round: 2\n",
			File + ` line 2: unknown setting "bogus"` + "\n" + File + ` line 4: unknown setting "round"`},
		{"wrong type", "signoff:\n  rounds: two\n", File + ` line 2: "two" should be a number`},
		{"broken syntax", "work: [\n", File + " line 1: did not find expected node content"},
		// The manual pass of 2026-11-21 wrote the command as one line and got no hint of the list form.
		{"command as text", "work:\n  command: sleep 120\n", File + ` line 2: work.command should be a list, one item per argument: command: ["sleep", "120"]`},
		// Shell text split on spaces would be a wrong list someone pastes, so it gets the sh -c form.
		{"shell command as text", "work:\n  command: sh -c 'make test && echo ok'\n",
			File + ` line 2: work.command should be a list, one item per argument. For shell syntax, run it through a shell: command: ["sh", "-c", "make test && echo ok"]`},
		{"command as text beside a typo", "work:\n  command: sleep 120\n  bogus: 1\n",
			File + ` line 2: "sleep 120" should be a list` + "\n" + File + ` line 3: unknown setting "bogus"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(write(t, tc.body))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Load = %v, want %q", err, tc.want)
			}
		})
	}
	_, err := Load(write(t, "work: {bogus: 1}\n"))
	if problems := new(yaml.TypeError); !errors.As(err, &problems) || len(problems.Errors) != 1 {
		t.Fatalf("Load = %#v, want the YAML problem underneath", err)
	}
}

// signoff.rounds caps the final review's rounds, so it takes a whole number of 1 or more. Before, a
// negative or zero value silently meant the default of 5; leaving the key out still does.
func TestLoadRefusesSignoffRoundsBelowOne(t *testing.T) {
	for _, rounds := range []string{"-1", "0"} {
		_, err := Load(write(t, "signoff:\n  rounds: "+rounds+"\n"))
		if want := File + ": signoff.rounds must be 1 or more, got " + rounds; err == nil || err.Error() != want {
			t.Errorf("rounds %s: Load = %v, want %q", rounds, err, want)
		}
	}
	c, err := Load(write(t, "signoff:\n  rounds: 1\n"))
	if err != nil || c.Signoff.Rounds == nil || *c.Signoff.Rounds != 1 {
		t.Fatalf("rounds 1: Load = %+v, %v", c, err)
	}
}

func TestLoadRejectsMalformedVerifyAgent(t *testing.T) {
	_, err := Load(write(t, "verify:\n  agent: [\"claude:opus:extra\"]\n"))
	if err == nil || !strings.Contains(err.Error(), File+" verify.agent:") {
		t.Fatalf("malformed verify agent error = %v, want field-scoped load error", err)
	}
}

// LoadSnapshot digests the same bytes the Config was parsed from; an absent file has no digest.
func TestLoadSnapshotDigest(t *testing.T) {
	body := "signoff:\n  rounds: 7\n"
	repo := write(t, body)
	c, snap, err := LoadSnapshot(repo)
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if c.Signoff.Rounds == nil || *c.Signoff.Rounds != 7 {
		t.Errorf("snapshot config = %+v, want the parsed file", c)
	}
	if want := Digest([]byte(body)); !snap.Configured() || snap.Digest() != want {
		t.Errorf("snapshot = configured %v digest %q, want true and %q", snap.Configured(), snap.Digest(), want)
	}
	if _, absentSnap, err := LoadSnapshot(t.TempDir()); err != nil || absentSnap.Configured() || absentSnap.Digest() != "" {
		t.Errorf("absent snapshot = %+v, %v", absentSnap, err)
	}
}

// A mid-run edit drifts ONCE per new digest — the run keeps its startup snapshot, so the same
// changed bytes must not warn again at every later box launch, while an edit-of-the-edit must.
func TestSnapshotDrift(t *testing.T) {
	original := "signoff:\n  rounds: 7\n"
	repo := write(t, original)
	_, snap, err := LoadSnapshot(repo)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo, ".agent", "loop.yaml")
	if warning, drifted := snap.Drift(); drifted {
		t.Errorf("unchanged file drifted: %q", warning)
	}
	// Drift compares bytes, never re-parses: even an invalid edit only warns.
	edited := "signoff:\n  rounds: [not yaml"
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	warning, drifted := snap.Drift()
	if !drifted || !strings.Contains(warning, "still using "+File+" from startup") ||
		!strings.Contains(warning, "Restart the loop to use the new settings.") {
		t.Errorf("edit drift = %q, %v", warning, drifted)
	}
	if warning, drifted := snap.Drift(); drifted {
		t.Errorf("same digest warned twice: %q", warning)
	}
	if err := os.WriteFile(path, []byte(edited+"\n# again"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, drifted := snap.Drift(); !drifted {
		t.Error("a second distinct edit must warn again")
	}
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if warning, drifted := snap.Drift(); drifted {
		t.Errorf("an earlier drift digest warned again: %q", warning)
	}
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if warning, drifted := snap.Drift(); drifted {
		t.Errorf("reverting to the startup bytes drifted: %q", warning)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	warning, drifted = snap.Drift()
	if !drifted || !strings.Contains(warning, "The file was removed") || !strings.Contains(warning, "Restart the loop to use the new settings.") {
		t.Errorf("delete drift = %q, %v", warning, drifted)
	}
	if warning, drifted := snap.Drift(); drifted {
		t.Errorf("still-deleted file warned twice: %q", warning)
	}
}

// A run started WITHOUT loop.yaml warns when one appears — it will not be picked up mid-run.
func TestSnapshotDriftFromAbsent(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, snap, err := LoadSnapshot(repo)
	if err != nil {
		t.Fatal(err)
	}
	if warning, drifted := snap.Drift(); drifted {
		t.Errorf("still-absent file drifted: %q", warning)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "loop.yaml"), []byte("mcp: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	warning, drifted := snap.Drift()
	if !drifted || !strings.Contains(warning, "still uses its built-in settings") || !strings.Contains(warning, "Restart the loop to use the new settings.") {
		t.Errorf("appear drift = %q, %v", warning, drifted)
	}
	if warning, drifted := snap.Drift(); drifted {
		t.Errorf("appeared file warned twice: %q", warning)
	}
}

func TestRungsClassify(t *testing.T) {
	rungs, err := Rungs([]string{"frontier", "claude", "claude:opus", "codex:gpt-5.6-sol/xhigh@work", "codex+fast"})
	if err != nil {
		t.Fatalf("valid rungs: %v", err)
	}
	if rungs[0].Preset != "frontier" || rungs[0].Target != nil {
		t.Errorf("rung 0 should be preset frontier, got %+v", rungs[0])
	}
	if rungs[1].Target == nil || rungs[1].Target.Provider != "claude" || rungs[1].Preset != "" {
		t.Errorf("rung 1 should be a bare claude target, got %+v", rungs[1])
	}
	if rungs[2].Target == nil || rungs[2].Target.Model != "opus" {
		t.Errorf("rung 2 should be claude:opus, got %+v", rungs[2])
	}
	if rungs[3].Target == nil || rungs[3].Target.Effort != "xhigh" || len(rungs[3].Target.Accounts) != 1 {
		t.Errorf("rung 3 should carry effort + account, got %+v", rungs[3])
	}
	// A bare provider with only fast mode is still a target, never a preset lookup.
	if rungs[4].Target == nil || !rungs[4].Target.Fast || rungs[4].Preset != "" {
		t.Errorf("rung 4 should be a codex fast-mode target, got %+v", rungs[4])
	}
	if r, err := Rungs(nil); err != nil || r != nil {
		t.Errorf("nil rungs → nil, nil; got %v, %v", r, err)
	}
}

// A box can write .agent/loop.yaml, and banners print its targets: a model name with a control or
// invisible character fails the load instead.
func TestLoadRefusesAnUnprintableModelName(t *testing.T) {
	repo := write(t, "work:\n  agent: [\"codex:gpt\\u200b5\"]\n")
	if _, err := Load(repo); err == nil || !strings.Contains(err.Error(), "control or invisible characters") {
		t.Fatalf("Load = %v, want the model-name refusal", err)
	}
}

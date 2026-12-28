package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// modelsApp builds an app whose vault has one claude credential ("work"), so the
// credential path grammar has a real credential to act on.
//
// No unit test may reach a real provider: `coop models` now refreshes a due catalog by itself, so
// the app comes with an empty PATH (no agent CLI to probe) and a failing ACP fetcher stub (so no
// container runtime is ever detected, let alone a box spawned). A test that wants a fetch to
// succeed replaces a.acpModels; one that wants no fetch at all writes a fresh cache first.
func modelsApp(t *testing.T) *app {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "claude", "profiles", "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(dir, "no-agent-cli"))
	return &app{
		cfg:       &config.Config{ConfigDir: dir},
		acpModels: func(string) ([]agents.Model, error) { return nil, errors.New("no provider in tests") },
	}
}

// TestCredentialsModelIsNotAnAttribute: a credential is just an account, the model is a separate
// axis. A `model` token (path form or leading verb) is an unknown attribute/agent (exit 2).
func TestCredentialsModelIsNotAnAttribute(t *testing.T) {
	a := modelsApp(t)
	for _, args := range [][]string{
		{"claude", "work", "model", "opus"}, // path form
		{"claude", "work", "model"},         // path form, no value
		{"model", "claude", "work", "opus"}, // leading verb
	} {
		if code, err := a.cmdCredentials(args); code != 2 || err == nil {
			t.Errorf("cmdCredentials(%v) = (%d, %v), want (2, error)", args, code, err)
		}
	}
}

// TestProfilePathGrammar: the narrowing path — a profile shows its detail, `default`
// marks it, an unknown attribute or profile errors (exit 2).
func TestProfilePathGrammar(t *testing.T) {
	a := modelsApp(t)
	// A second profile so default-marking has something to move off of.
	if err := os.MkdirAll(filepath.Join(a.cfg.ConfigDir, "claude", "profiles", "personal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, err := a.cmdCredentials([]string{"claude", "work"}); code != 0 || err != nil {
		t.Errorf("profiles <agent> <profile> (show) = (%d, %v)", code, err)
	}
	if code, err := a.cmdCredentials([]string{"claude", "personal", "default"}); code != 0 || err != nil {
		t.Fatalf("profiles <path> default = (%d, %v)", code, err)
	}
	if got := a.cfg.DefaultProfileOf("claude"); got != "personal" {
		t.Errorf("default after path-form mark = %q, want personal", got)
	}
	for _, args := range [][]string{
		{"claude", "ghost"},                    // show: no such profile
		{"claude", "work", "colour", "opus"},   // unknown attribute
		{"claude", "work", "default", "extra"}, // stray token
	} {
		if code, err := a.cmdCredentials(args); code != 2 || err == nil {
			t.Errorf("cmdCredentials(%v) = (%d, %v), want (2, error)", args, code, err)
		}
	}
}

// The models command is read-only: an unknown agent or a mutation verb errors, and a stray token
// after a valid agent errors too.
func TestModelsCommandIsReadOnly(t *testing.T) {
	a := modelsApp(t)
	for _, args := range [][]string{{"borg"}, {"default"}, {"clear"}, {"claude", "extra"}} {
		if code, err := a.cmdModels(args); code != 2 || err == nil {
			t.Errorf("cmdModels(%v) = (%d, %v), want (2, error)", args, code, err)
		}
	}
}

// TestModelsIsACompactMenu: `coop models` is a block of ids per agent plus two copyable footers —
// no title, no repeated field labels, no healthy cache age, no credential rows. The 12-models-*
// transcripts pin its bytes; this fixture adds a stored account they don't have.
func TestModelsIsACompactMenu(t *testing.T) {
	a := modelsApp(t)
	out := captureStdout(t, func() {
		if code, err := a.cmdModels(nil); code != 0 || err != nil {
			t.Errorf("cmdModels = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{
		"Claude\n", "fable", "gpt-6", "gemini-4-hydrogen",
		"Start Antigravity with a model\n  → coop antigravity:gemini-4-hydrogen\n",
		"Set models for presets and loops\n  → coop help models\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("menu missing %q:\n%s", want, out)
		}
	}
	// Ids and footers only: no title, env var or option, and no credential row ("\n  work" anchors
	// the name as a row, not a substring).
	for _, reject := range []string{"Models:", "COOP_CLAUDE_MODEL", "\n  work", "--refresh"} {
		if strings.Contains(out, reject) {
			t.Errorf("menu shows %q:\n%s", reject, out)
		}
	}
}

func TestModelsAnnouncesCatalogRefreshBeforeFetching(t *testing.T) {
	a := modelsApp(t)
	status, err := os.CreateTemp(t.TempDir(), "models-status-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = status.Close() })
	oldStderr := os.Stderr
	os.Stderr = status
	t.Cleanup(func() { os.Stderr = oldStderr })
	a.acpModels = func(string) ([]agents.Model, error) {
		data, err := os.ReadFile(status.Name())
		if err != nil {
			t.Error(err)
		} else if got := string(data); got != "Refreshing model lists for Claude…\n" {
			t.Errorf("status before fetch = %q", got)
		}
		return []agents.Model{{ID: "claude-live"}}, nil
	}
	menu := captureStdout(t, func() {
		if code, err := a.cmdModels([]string{"claude"}); code != 0 || err != nil {
			t.Fatalf("cmdModels = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(menu, "claude-live") || strings.Contains(menu, "Refreshing model lists") {
		t.Errorf("menu should contain the model, not the progress line:\n%s", menu)
	}
	if got := captureStderr(t, func() {
		if code, err := a.cmdModels([]string{"claude"}); code != 0 || err != nil {
			t.Fatalf("cached cmdModels = (%d, %v)", code, err)
		}
	}); got != "" {
		t.Errorf("fresh cache produced progress: %q", got)
	}
}

// TestModelsShowsStandingDefaultAsAFact: a configured COOP_<AGENT>_MODEL is a human sentence in
// that agent's block — never a synthetic id in the list, never the env var's name.
func TestModelsShowsStandingDefaultAsAFact(t *testing.T) {
	a := modelsApp(t)
	t.Setenv("COOP_CLAUDE_MODEL", "fable/high") // the effort rides the same var; the fact is the model
	out := captureStdout(t, func() {
		if code, err := a.cmdModels([]string{"claude"}); code != 0 || err != nil {
			t.Errorf("cmdModels = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(out, "\n  Default for Claude runs: fable\n") {
		t.Errorf("menu missing the standing-default fact:\n%s", out)
	}
	if strings.Contains(out, "COOP_") {
		t.Errorf("the normal menu must not name the env var:\n%s", out)
	}
}

// TestWrapModelIDs: ids wrap to the terminal width without ever being split, and the width is
// measured on plain text — the caller styles the separator afterwards (no-color-in-width-fields).
func TestWrapModelIDs(t *testing.T) {
	ids := []string{"opus[1m]", "claude-fable-5", "sonnet", "haiku"}
	rows := wrapModelIDs(ids, 30) // "opus[1m] · claude-fable-5" is 25; adding " · sonnet" is 34
	want := [][]string{{"opus[1m]", "claude-fable-5"}, {"sonnet", "haiku"}}
	if len(rows) != len(want) {
		t.Fatalf("wrapModelIDs(30) = %v, want %v", rows, want)
	}
	for i := range want {
		if strings.Join(rows[i], "|") != strings.Join(want[i], "|") {
			t.Errorf("row %d = %v, want %v", i, rows[i], want[i])
		}
	}
	// An id wider than the whole terminal still comes out whole — a model id you cannot copy is
	// worse than a long row.
	if rows := wrapModelIDs(ids, 4); len(rows) != 4 || rows[1][0] != "claude-fable-5" {
		t.Errorf("wrapModelIDs(4) = %v, want one whole id per row", rows)
	}
}

// The menu names the current ids the frontier preset recipe uses, so a preset author
// can copy them straight from `coop models`.
func TestModelsMenuHasFrontierIDs(t *testing.T) {
	out := captureStdout(t, func() {
		if code, err := modelsApp(t).cmdModels(nil); code != 0 || err != nil {
			t.Errorf("cmdModels = (%d, %v)", code, err)
		}
	})
	for _, want := range []string{"claude-fable-5-2", "claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-5", "gpt-6-astra", "gemini-3.8-flash"} {
		if !strings.Contains(out, want) {
			t.Errorf("menu missing the recipe id %q:\n%s", want, out)
		}
	}
}

// The models menu names the runtime as every other command does: Docker, even when COOP_RUNTIME is
// a path to it, never the path itself.
func TestProbeBoxRuntimeNamesTheRuntimeLikeOtherCommands(t *testing.T) {
	shim := filepath.Join(t.TempDir(), "docker") // EnsureDaemon probes only the Docker kind, read off the name
	if err := os.WriteFile(shim, []byte("#!/bin/sh\ncase \"$1\" in info) exit 1 ;; esac\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: shim}, rtSet: true}
	var fetch modelFetchError
	if err := a.probeBoxRuntime(); !errors.As(err, &fetch) || fetch.cause != "Docker is unavailable." {
		t.Errorf("probeBoxRuntime = %v, want the cause \"Docker is unavailable.\"", err)
	}
}

// A stopped or missing runtime is not the provider's failure: once it is back, the next menu asks
// the provider instead of repeating for an hour that there is no runtime.
func TestModelsAsksAgainOnceTheRuntimeIsBack(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir(), RuntimeName: "coop-no-such-runtime-xyz"}}
	var causes map[string]string
	captureStderr(t, func() { causes = a.refreshDueCatalogs([]string{"claude"}, false) })
	if !strings.Contains(causes["claude"], "coop-no-such-runtime-xyz") {
		t.Errorf("cause = %q, want the wrong COOP_RUNTIME named", causes["claude"])
	}
	if mc, _ := loadModelsCache(a.cfg, "claude"); !mc.due(time.Now()) {
		t.Errorf("the missing runtime was recorded as a failed attempt: %+v", mc)
	}
}

// coop models --json prints the menu's blocks for a program: every agent with its ids, which kind
// of list they are, the standing default, and the efforts Coop knows. A failed refresh says why;
// an unknown option or agent is still refused.
func TestModelsJSON(t *testing.T) {
	a := modelsApp(t)
	t.Setenv("COOP_CLAUDE_MODEL", "fable")
	raw := captureStdout(t, func() {
		if code, err := a.cmdModels([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("cmdModels(--json) = (%d, %v)", code, err)
		}
	})
	var doc modelsJSON
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, raw)
	}
	if doc.Version != 1 || len(doc.Agents) != len(agents.Names()) {
		t.Fatalf("doc = %+v, want version 1 and every agent", doc)
	}
	byAgent := map[string]modelsAgentJS{}
	for _, entry := range doc.Agents {
		byAgent[entry.Agent] = entry
		if len(entry.Models) == 0 || entry.List != "examples" || entry.RefreshError == "" || !entry.Effort {
			t.Errorf("%s = %+v, want example ids, the refresh failure and effort", entry.Agent, entry)
		}
	}
	claude := byAgent["claude"]
	if claude.DefaultModel != "fable" || strings.Join(claude.Efforts, ",") != "low,medium,high,xhigh,max" {
		t.Errorf("claude = %+v, want its default and known efforts", claude)
	}
	if codex := byAgent["codex"]; codex.Efforts != nil {
		t.Errorf("codex efforts = %v, want none: its CLI judges the level", codex.Efforts)
	}

	// A fetched catalog is reported as one, with its time.
	a.acpModels = func(string) ([]agents.Model, error) { return []agents.Model{{ID: "claude-live"}}, nil }
	raw = captureStdout(t, func() {
		if code, err := a.cmdModels([]string{"claude", "--json", "--refresh"}); code != 0 || err != nil {
			t.Fatalf("cmdModels(claude --json --refresh) = (%d, %v)", code, err)
		}
	})
	doc = modelsJSON{}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, raw)
	}
	if len(doc.Agents) != 1 || doc.Agents[0].List != "catalog" || doc.Agents[0].FetchedAt == nil ||
		strings.Join(doc.Agents[0].Models, ",") != "claude-live" || doc.Agents[0].RefreshError != "" {
		t.Errorf("fetched claude = %+v, want the current catalog", doc.Agents)
	}

	for _, args := range [][]string{{"--jsn"}, {"borg", "--json"}} {
		if code, err := a.cmdModels(args); code != 2 || err == nil {
			t.Errorf("cmdModels(%v) = (%d, %v), want (2, error)", args, code, err)
		}
	}
}

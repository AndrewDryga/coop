package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/preset"
)

func TestEffortOnlyTargetHeadsReachTheSharedParser(t *testing.T) {
	for _, raw := range []string{"claude/high", "codex/xhigh@work", "antigravity/high", "grok/low", "codex+fast", "claude+fast@work"} {
		if !isTargetHead(raw) {
			t.Errorf("isTargetHead(%q) = false, want a direct target", raw)
		}
		target, hasTarget, presetName, rest, err := takeHeadWho([]string{raw, "--flag"})
		if err != nil || !hasTarget || presetName != "" || target.String() != raw || len(rest) != 1 || rest[0] != "--flag" {
			t.Errorf("takeHeadWho(%q) = (%s, %v, %q, %q, %v)", raw, target.String(), hasTarget, presetName, rest, err)
		}
	}
	// An effort the provider cannot express is still a target head; the shared parser owns the
	// actionable error naming the levels that work.
	if !isTargetHead("claude:claude-haiku-4-5/high") {
		t.Fatal("claude:claude-haiku-4-5/high was misclassified before ParseTarget could reject the effort")
	}
	if _, _, _, _, err := takeHeadWho([]string{"claude:claude-haiku-4-5/high"}); err == nil ||
		!strings.Contains(err.Error(), "Haiku 4.5 does not support reasoning effort") {
		t.Fatalf("claude effort error = %v", err)
	}
}

// One grammar, one explanation: a malformed target is explained the SAME on every surface — the
// CLI positional, a preset's lead.agent, and a preset role's agent: — because they all funnel
// through agents.ParseTarget. A surface names the slot it owns ("The lead's agent …"), but the
// CONSTRAINT sentence is the parser's own, verbatim, so a typo diagnoses identically wherever it
// was written.
//
// The cases are all TARGET-SHAPED (a known provider with a bad :model/@account) so they classify
// as targets on every surface. A bare UNKNOWN word (e.g. "gpt4") is deliberately excluded: under
// the unified who-runs grammar it's a PRESET NAME on the loop positional (validated later by
// loadRunPreset), so it does NOT surface a ParseTarget error there — only on lead.agent / role
// agent:, which take a target and never a preset name.
func TestTargetErrorsAgreeAcrossSurfaces(t *testing.T) {
	cases := []struct{ name, target string }{
		{"empty model", "claude:"},
		{"traversal account", "claude:opus@../x"},
		{"double at", "claude:opus@work@x"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, perr := agents.ParseTarget(c.target)
			if perr == nil {
				t.Fatalf("ParseTarget(%q) = nil, the suite needs a malformed target", c.target)
			}
			var te *agents.TargetError
			if !errors.As(perr, &te) || te.Cause == "" {
				t.Fatalf("ParseTarget(%q) = %v, want a *TargetError carrying its constraint", c.target, perr)
			}
			want := strings.Join(strings.Split(te.Cause, "\n"), " ")

			// CLI surface: the loop's positional target.
			if _, _, _, _, _, _, _, _, err := parseLoopArgs([]string{c.target}, false); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("loop positional: err = %v, want it to carry %q", err, want)
			}

			// Preset lead.agent.
			if _, err := loadTempPreset(t, fmt.Sprintf("lead: {agent: %q}\n", c.target)); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("preset lead.agent: err = %v, want it to carry %q", err, want)
			}

			// Preset role agent: (roles reject @accounts before parsing errors surface only for
			// account-shaped cases — those get the role's own message; the rest must match).
			if !strings.Contains(c.target, "@") {
				yaml := fmt.Sprintf("lead: {agent: claude}\nroles: {r: {mode: consult, agent: %q}}", c.target)
				if _, err := loadTempPreset(t, yaml); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("preset role agent: err = %v, want it to carry %q", err, want)
				}
			}
		})
	}
}

// loadTempPreset writes a one-off preset.yaml in a temp repo and loads it.
func loadTempPreset(t *testing.T, yaml string) (*preset.Preset, error) {
	t.Helper()
	repo := t.TempDir()
	dir := filepath.Join(repo, ".agent", "presets", "p")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return preset.Load(repo, "", "p")
}

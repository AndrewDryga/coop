package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

func withSessionTerminal(t *testing.T, terminal bool) {
	t.Helper()
	old := sessionInputIsTerminal
	sessionInputIsTerminal = func() bool { return terminal }
	t.Cleanup(func() { sessionInputIsTerminal = old })
}

// assertNeedsTerminal checks the refusal: exit 2, Coop's own block naming the command, and a row
// that does the same work without a terminal.
func assertNeedsTerminal(t *testing.T, code int, err error, command, instead string) {
	t.Helper()
	var usage *ui.UsageError
	if code != 2 || !errors.As(err, &usage) || usage.Headline != `"`+command+`" needs a terminal` {
		t.Fatalf("%s = (%d, %v), want exit 2 and the needs-a-terminal refusal", command, code, err)
	}
	if !strings.Contains(usage.Cause, "interactive session") || !strings.Contains(usage.Error(), instead) {
		t.Fatalf("%s refusal = %q, want it to explain the session and offer %q", command, usage.Error(), instead)
	}
}

// Without a terminal the box gets no TTY, and an agent session never reads piped input, so an
// interactive session could only fail inside a box that took a full start. Coop refuses it first.
func TestAgentSessionWithoutTerminalIsRefusedBeforeTheBox(t *testing.T) {
	withSessionTerminal(t, false)
	for _, args := range [][]string{nil, {"--"}, {"--continue"}} {
		f := newResumeFixture(t, "claude", "")
		var code int
		var err error
		captureStderr(t, func() { code, err = f.app("claude", true).launchAgent("claude:haiku", args) })
		assertNeedsTerminal(t, code, err, "coop claude:haiku", `coop claude:haiku -p "fix the failing test"`)
		if calls, readErr := os.ReadFile(f.calls); !os.IsNotExist(readErr) {
			t.Fatalf("coop claude %q without a terminal reached the runtime: %q", args, calls)
		}
	}
}

// A command that ends on its own, or that hands the agent a word to act on, still runs without a
// terminal, and a terminal runs the session itself. (A one-prompt run is refused offline for its own
// reason, so TestSessionTerminalRefusalReadsEachAgentsGrammar covers -p.)
func TestAgentLaunchesThatNeedNoTerminalStillRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal bool
		args     []string
	}{
		{"the agent's version", false, []string{"--version"}},
		{"the agent's own option after --", false, []string{"--", "--help"}},
		{"a prompt word", false, []string{"fix the build"}},
		{"a subcommand", false, []string{"mcp", "list"}},
		{"a session at a terminal", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSessionTerminal(t, tc.terminal)
			f := newResumeFixture(t, "claude", "")
			f.launch(f.app("claude", true), "claude", tc.args...)
			if calls, err := os.ReadFile(f.calls); err != nil || !strings.Contains(string(calls), "run ") {
				t.Fatalf("coop claude %q never ran its box: %q, %v", tc.args, calls, err)
			}
		})
	}
}

// The refusal follows each adapter's own grammar for a command that ends at once.
func TestSessionTerminalRefusalReadsEachAgentsGrammar(t *testing.T) {
	withSessionTerminal(t, false)
	a := &app{cfg: &config.Config{}}
	for _, tc := range []struct {
		agent  string
		args   []string
		refuse bool
	}{
		{"claude", []string{"-p", "fix it"}, false},
		{"claude", []string{"--print", "fix it"}, false},
		{"codex", nil, true},
		{"codex", []string{"-p", "fix it"}, false}, // rewritten to codex exec
		{"codex", []string{"--version"}, false},
		{"antigravity", nil, true},
		{"antigravity", []string{"--prompt=fix it"}, false},
		{"grok", nil, true},
		{"grok", []string{"--single", "fix it"}, false},
	} {
		err := a.refuseSessionWithoutTerminal("coop "+tc.agent, "coop help "+tc.agent, tc.agent, tc.args)
		if (err != nil) != tc.refuse {
			t.Errorf("coop %s %q without a terminal: refused = %v, want %v", tc.agent, tc.args, err, tc.refuse)
		}
	}
}

// An interactive fork without a terminal is refused before the fork is made or a box starts, and it
// names the background loop, which needs none. A loop is not refused.
func TestInteractiveForkWithoutTerminalIsRefusedBeforeTheFork(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	withSessionTerminal(t, false)
	repo := initRepo(t)
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	newApp := func() *app {
		return &app{
			cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), BoxHome: t.TempDir(), ImageOverride: "test-image", Egress: "none"},
			rt:  recordingRuntime(t, recorder), rtSet: true,
		}
	}
	var code int
	var err error
	captureStderr(t, func() { code, err = newApp().forkCreate([]string{"f3", "claude:haiku"}) })
	assertNeedsTerminal(t, code, err, "coop fork f3", "coop fork f3 claude:haiku -d")
	if _, statErr := os.Stat(forkspace.Workspace(repo, "f3")); !os.IsNotExist(statErr) {
		t.Fatalf("the refused fork was made: %v", statErr)
	}
	if calls, readErr := os.ReadFile(recorder); !os.IsNotExist(readErr) {
		t.Fatalf("the refused fork reached the runtime: %q", calls)
	}
	captureStderr(t, func() { code, err = newApp().forkCreate([]string{"f3", "claude:haiku", "--loop"}) })
	if err != nil && strings.Contains(err.Error(), "needs a terminal") {
		t.Fatalf("a fork loop was refused for want of a terminal: %v", err)
	}
}

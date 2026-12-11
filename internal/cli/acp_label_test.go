package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

// --label is taken out of the arguments in both spellings, and anything that is not one short
// printable line is refused with what is allowed.
func TestExtractACPLabel(t *testing.T) {
	longest := strings.Repeat("é", acpLabelMax)
	for _, tc := range []struct {
		args  []string
		label string
		rest  []string
	}{
		{args: []string{"claude"}, rest: []string{"claude"}},
		{args: []string{"claude", "--label", "Zed, coop", "--peer", "codex"}, label: "Zed, coop", rest: []string{"claude", "--peer", "codex"}},
		{args: []string{"--label=-left window"}, label: "-left window"},
		{args: []string{"--label", longest}, label: longest},
	} {
		label, rest, err := extractACPLabel("coop acp", tc.args)
		if err != nil || label != tc.label || !slices.Equal(rest, tc.rest) {
			t.Errorf("extractACPLabel(%q) = (%q, %q, %v), want (%q, %q)", tc.args, label, rest, err, tc.label, tc.rest)
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--label"}, `Missing value for "--label"`},
		{[]string{"--label="}, `Missing value for "--label"`},
		{[]string{"--label", "--peer", "codex"}, `Missing value for "--label"`},
		{[]string{"--label", longest + "x"}, "1 to 40 printable characters"},
		{[]string{"--label", "two\nlines"}, "1 to 40 printable characters"},
		{[]string{"--label", "bell\a"}, "1 to 40 printable characters"},
		{[]string{"--label", "\x1b[31mred"}, "1 to 40 printable characters"},
		{[]string{"--label", "bad\xffbyte"}, "1 to 40 printable characters"},
		{[]string{"--label", "one", "--label", "two"}, "can only be used once"},
	} {
		_, _, err := extractACPLabel("coop acp", tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("extractACPLabel(%q) = %v, want a refusal with %q", tc.args, err, tc.want)
		}
	}
}

// A bad label is a usage error before anything starts, for coop acp and for a fork's.
func TestACPRefusesABadLabel(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	for _, args := range [][]string{{"claude", "--label"}, {"claude", "--label", "two\nlines"}} {
		if code, err := a.cmdACP(args); code != 2 || err == nil {
			t.Errorf("cmdACP(%q) = (%d, %v), want (2, usage error)", args, code, err)
		}
		if code, err := a.forkACP("perf", args); code != 2 || err == nil {
			t.Errorf("forkACP(%q) = (%d, %v), want (2, usage error)", args, code, err)
		}
	}
}

// The supervisor accepts the label and hands it to each child in the child's own arguments, where
// the child reads it for its box.
func TestCmdACPHandsTheLabelToItsChildren(t *testing.T) {
	cfg := openNetwork(&config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()})
	signInCred(t, cfg, "codex", "default")
	var inner []string
	a := &app{cfg: cfg, acpSupervise: func(args []string, _ *acpctl.Control) (int, error) {
		inner = args
		return 0, nil
	}}
	if code, err := a.cmdACP([]string{"codex", "--label", "Zed, coop"}); code != 0 || err != nil {
		t.Fatalf("coop acp codex --label = (%d, %v)", code, err)
	}
	if label, rest, err := extractACPLabel("coop acp", inner); err != nil || label != "Zed, coop" || !slices.Equal(rest, []string{"codex"}) {
		t.Errorf("child argv %q reads as (%q, %q, %v), want the label and the target", inner, label, rest, err)
	}
}

// Every child of one supervisor names the same session, whatever its role, and a model probe or a
// box with no supervisor names none.
func TestACPSessionID(t *testing.T) {
	t.Setenv("COOP_ACP_SUPERVISOR", "")
	if got := acpSessionID(); got != "" {
		t.Errorf("a box with no supervisor has session %q", got)
	}
	t.Setenv("COOP_ACP_SUPERVISOR", "0123456789abcdef")
	for _, role := range []forkspace.ExecutionRole{"", forkspace.ExecutionRoleActive, forkspace.ExecutionRoleWarm} {
		t.Setenv("COOP_ACP_ACTIVITY_ROLE", string(role))
		if got := acpSessionID(); got != "acp-0123456789abcdef" {
			t.Errorf("a %q box of the supervisor has session %q", role, got)
		}
	}
	t.Setenv("COOP_ACP_ACTIVITY_ROLE", string(forkspace.ExecutionRoleProbe))
	if got := acpSessionID(); got != "" {
		t.Errorf("a model probe has session %q", got)
	}
}

// coop status --json ties an editor session's boxes together with one session and its label, and
// a box of another kind has neither field.
func TestStatusRunsNameTheirEditorSession(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(forkspace.TestExecutionRegistryRootEnv, t.TempDir())
	begin := func(kind forkspace.ExecutionKind, role forkspace.ExecutionRole, facts forkspace.ExecutionFacts) string {
		t.Helper()
		record, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: kind, Role: role, Workspace: repo})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = forkspace.EndExecution(repo, record) })
		facts.ID = record.ID
		if err := forkspace.WriteExecutionFacts(repo, facts); err != nil {
			t.Fatal(err)
		}
		return record.ID
	}
	active := begin(forkspace.ExecutionACP, forkspace.ExecutionRoleActive, forkspace.ExecutionFacts{Agent: "claude", Session: "acp-0123456789abcdef", Label: "Zed, coop"})
	warm := begin(forkspace.ExecutionACP, forkspace.ExecutionRoleWarm, forkspace.ExecutionFacts{Agent: "codex", Session: "acp-0123456789abcdef", Label: "Zed, coop"})
	unnamed := begin(forkspace.ExecutionACP, forkspace.ExecutionRoleActive, forkspace.ExecutionFacts{Agent: "claude", Session: "acp-fedcba9876543210"})
	loop := begin(forkspace.ExecutionLocalLoop, forkspace.ExecutionRoleSandbox, forkspace.ExecutionFacts{Agent: "claude", Stage: "work"})
	a := &app{cfg: freshConfig(t), rt: fakeStatusRuntime(t, repo, active), rtSet: true}
	statusContainerCache.Lock()
	statusContainerCache.at = time.Time{} // another test's listing must not serve this one
	statusContainerCache.Unlock()
	byID := map[string]string{}
	for _, run := range a.statusDocument(repo).Runs {
		body, _ := json.Marshal(run)
		byID[run.ID] = string(body)
	}
	for _, id := range []string{active, warm} {
		if got := byID[id]; !strings.Contains(got, `"session":"acp-0123456789abcdef","label":"Zed, coop"`) {
			t.Errorf("a named session's box = %s", got)
		}
	}
	if got := byID[unnamed]; !strings.Contains(got, `"session":"acp-fedcba9876543210"`) || strings.Contains(got, `"label"`) {
		t.Errorf("a session with no label = %s", got)
	}
	if got := byID[loop]; got == "" || strings.Contains(got, `"session"`) || strings.Contains(got, `"label"`) {
		t.Errorf("a loop's box = %q", got)
	}
}

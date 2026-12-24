package box

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
)

func TestPersonalSettingsSelectedOnce(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	agent, _ := agents.Get("codex")
	selected := func(account string, editor bool) (*config.Config, string) {
		t.Helper()
		c := cfg.Clone()
		c.SetActiveProfile("codex", account)
		home, err := PrepareNativeHome(t.Context(), c, "codex", account, repo, editor)
		if err != nil {
			t.Fatal(err)
		}
		c = c.WithNativeHomes(map[string]string{"codex": home})
		launch, err := selectNativeSettings(c, RunSpec{Repo: repo, Agent: "codex", ShareACPSessions: editor}, "codex", agent.(agents.ReviewedSettings), false)
		if err != nil {
			t.Fatal(err)
		}
		return launch, filepath.Join(home, "config.toml")
	}
	review := func() HostFilesReview {
		t.Helper()
		r, err := ReviewApprovalFiles(cfg, repo)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	check := func(c *config.Config, want bool) {
		t.Helper()
		_, names := PersonalMCPNames(c)
		if slices.Contains(names, "sample") != want {
			t.Fatal("server name decision", names)
		}
		for _, render := range []func(*config.Config, string) (agents.MCPConfig, error){agent.MCP, agent.(agents.ControllerJobConfig).ControllerJobMCP} {
			wiring, err := render(c, repo)
			if err != nil || len(wiring.Mounts) != 1 {
				t.Fatalf("render: %+v %v", wiring, err)
			}
			text := wiring.Mounts[0].Content
			if strings.Contains(text, "approved-sample") != want || strings.Contains(text, "later-sample") || !strings.Contains(text, "trust_level") {
				t.Fatalf("unexpected render (want approved=%v): %s", want, text)
			}
		}
	}
	first, path := selected("work", false)
	if review().Pending() {
		t.Fatal("generated trust requested approval")
	}
	const settings = "model = \"approved-sample\"\n[mcp_servers.sample]\ncommand = \"example\"\n"
	write := func(value string) {
		t.Helper()
		if err := config.WriteFileAtomicMode(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(settings)
	check(first, false)
	before, _ := selected("work", false)
	check(before, false)
	r := review()
	write(settings + "# another change\n")
	if _, err := r.Publish(t.Context()); !errors.Is(err, ErrHostFilesChanged) {
		t.Fatalf("stale review: %v", err)
	}
	if _, err := review().Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(before, false)
	approved, _ := selected("work", false)
	check(approved, true)
	write("model=\"later-sample\"\n")
	if _, err := review().Dismiss(t.Context()); err != nil {
		t.Fatal(err)
	}
	if review().Pending() {
		t.Fatal("repeated the refusal")
	}
	if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), "later-sample") {
		t.Fatal("original lost", err)
	}
	same, _ := selected("work", false)
	check(same, true)
	check(approved, true)
	other, _ := selected("personal", false)
	check(other, false)
	editor, editorPath := selected("work", true)
	check(editor, false)
	if err := os.WriteFile(editorPath, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := review().Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	editor, _ = selected("personal", true)
	check(editor, true)
	if _, ok := approved.WithNativeHomes(map[string]string{}).NativeSettings("codex"); ok {
		t.Fatal("reselecting a home retained settings")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r = review()
	if len(r.Applicable()) != 1 || r.Changes[0].Operation != "delete" {
		t.Fatalf("no removal review: %+v", r)
	}
	if _, err := r.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	reset, _ := selected("work", false)
	check(reset, false)
	if err := os.Symlink("other.toml", path); err != nil {
		t.Fatal(err)
	}
	if _, err := selectNativeSettings(reset, RunSpec{Repo: repo, Agent: "codex"}, "codex", agent.(agents.ReviewedSettings), false); err == nil {
		t.Fatal("settings mount accepted a link")
	}
}

func TestPersonalSettingsRetainNativeSizeLimit(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	home, err := PrepareNativeHome(t.Context(), cfg, "codex", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.toml")
	settings := strings.Repeat("# commentary\n", 100000) + "model=\"my-choice\"\n"
	if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := ReviewApprovalFiles(cfg, repo)
	if err != nil || len(r.Applicable()) != 1 {
		t.Fatalf("large input: %v %+v", err, r)
	}
	if _, err := r.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("#", 4<<20+1)), 0600); err != nil {
		t.Fatal(err)
	}
	r, err = ReviewApprovalFiles(cfg, repo)
	if err != nil || !r.Pending() || len(r.Applicable()) != 0 {
		t.Fatalf("oversize: %v %+v", err, r)
	}
}

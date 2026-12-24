package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
)

const projectMCPYAML = "mcp:\n  playwright:\n    command: npx\n    args: [--no-install, '@playwright/mcp', --headless]\n    env: {PLAYWRIGHT_BROWSERS_PATH: /ms-playwright}\n  db:\n    command: db-mcp\n    args: ['a b']\n"

func projectMCPRepo(t *testing.T, body string) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := box.ResolveRepo(initRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	writeProjectYAML(t, repo, body)
	return repo
}

func approvedCodexMCPFixture(t *testing.T, cfg *config.Config, repo string) {
	t.Helper()
	dir, err := box.PrepareNativeHome(t.Context(), cfg, "codex", cfg.ActiveProfile("codex"), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[mcp_servers.Docs]\ncommand = \"mine\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, names := box.ReviewMCPNames(cfg, repo); len(names) != 0 {
		t.Fatal("unapproved native server in review", names)
	}
	review, err := box.ReviewApprovalFiles(cfg, repo)
	if err != nil || review.PersonalKind() != "settings" {
		t.Fatalf("settings: %v %+v", err, review)
	}
	if _, err := review.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// coop approve lists each server's command line and environment, names the one the person's own
// file replaces, and asks again only after a change.
func TestApproveProjectMCPShowsServersAndAsksOnChange(t *testing.T) {
	repo := projectMCPRepo(t, projectMCPYAML+"  docs:\n    command: docs-mcp\n")
	cfg := &config.Config{ConfigDir: t.TempDir()}
	cfg.MCPFile = filepath.Join(cfg.ConfigDir, "mcp.json")
	own := cfg.MCPFile
	if err := os.WriteFile(own, []byte(`{"mcpServers":{"playwright":{"command":"mine"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	approvedCodexMCPFixture(t, cfg, repo)
	asked, answer := 0, false
	confirm := func(prompt string) bool {
		asked++
		if prompt != mcpApprovePrompt {
			t.Errorf("prompt = %q", prompt)
		}
		return answer
	}
	var out bytes.Buffer
	if code, err := approveProjectMCP(&out, repo, cfg, confirm); code != 1 || err != nil || asked != 1 {
		t.Fatalf("declined review = %d, %v, asked %d", code, err, asked)
	}
	want := "MCP servers (mcp: in .agent/project.yaml)\n" +
		"  db  db-mcp 'a b'\n" +
		"  docs  docs-mcp\n" +
		"    skipped when the selected agent already has a server named docs\n" +
		"  playwright  npx --no-install @playwright/mcp --headless\n" +
		"    env      PLAYWRIGHT_BROWSERS_PATH=/ms-playwright\n" +
		"    skipped  your mcp.json has a server named playwright\n\n"
	if out.String() != want {
		t.Errorf("review =\n%s\nwant\n%s", out.String(), want)
	}
	answer = true
	if code, err := approveProjectMCP(&out, repo, cfg, confirm); code != 0 || err != nil || asked != 2 {
		t.Fatalf("approved review = %d, %v, asked %d", code, err, asked)
	}
	if code, err := approveProjectMCP(&out, repo, cfg, confirm); code != 0 || err != nil || asked != 2 {
		t.Fatalf("unchanged review asked again: %d, %v, asked %d", code, err, asked)
	}
	writeProjectYAML(t, repo, strings.Replace(projectMCPYAML, "/ms-playwright", "/opt/browsers", 1))
	out.Reset()
	if code, err := approveProjectMCP(&out, repo, cfg, confirm); code != 0 || err != nil || asked != 3 {
		t.Fatalf("changed review = %d, %v, asked %d", code, err, asked)
	}
	if !strings.Contains(out.String(), "PLAYWRIGHT_BROWSERS_PATH=/opt/browsers") {
		t.Errorf("changed review =\n%s", out.String())
	}
	// With the person's own server gone, the project's runs instead: asked again, and with no shared
	// servers left, the agents' own config is not used.
	if err := os.WriteFile(own, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code, err := approveProjectMCP(&out, repo, cfg, confirm); code != 0 || err != nil || asked != 4 {
		t.Fatalf("unskipped review = %d, %v, asked %d", code, err, asked)
	}
	if strings.Contains(out.String(), "your mcp.json has") || !strings.Contains(out.String(), "  not used  the MCP servers in your Codex, Grok and Antigravity config, in this project's boxes\n") {
		t.Errorf("unskipped review =\n%s", out.String())
	}
}

// Without a terminal, pending servers fail coop approve, like pending uses:.
func TestApproveWithoutTerminalRefusesPendingProjectMCP(t *testing.T) {
	repo := projectMCPRepo(t, projectMCPYAML)
	a := &app{cfg: &config.Config{RepoOverride: repo}}
	code, err := a.approveWithoutTerminal(false)
	if code != 1 || err == nil || !strings.Contains(err.Error(), "needs your confirmation in a terminal") || !strings.Contains(err.Error(), "coop approve --json") {
		t.Fatalf("pending mcp = %d, %v", code, err)
	}
}

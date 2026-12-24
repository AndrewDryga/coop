package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

func TestMCPProjects(t *testing.T) {
	home := t.TempDir()
	a := &app{cfg: &config.Config{BoxHome: home, MCPFile: filepath.Join(home, "mcp.json")}}
	list := func() string {
		return captureStdout(t, func() {
			if code, err := a.cmdMCP(nil); code != 0 || err != nil {
				t.Fatalf("list = %d, %v", code, err)
			}
		})
	}
	if err := os.WriteFile(a.cfg.MCPFile, []byte(`{"mcpServers":{"sentry":{"type":"http","url":"https://mcp.sentry.dev/mcp"},"docs":{"command":"docs"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	web := filepath.Join(t.TempDir(), "web")
	if err := os.MkdirAll(filepath.Join(web, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out := list(); !strings.Contains(out, "sentry  every project") || !strings.Contains(out, "docs    every project") {
		t.Fatalf("listing:\n%s", out)
	}
	if code, err := a.cmdMCP([]string{"projects", "sentry", web}); code != 0 || err != nil {
		t.Fatalf("projects = %d, %v", code, err)
	}
	if out := list(); !strings.Contains(out, "sentry  web\n") || !strings.Contains(out, "docs    every project") {
		t.Fatalf("listing:\n%s", out)
	}
	if code, err := a.cmdMCP([]string{"projects", "sentry", "--none"}); code != 0 || err != nil {
		t.Fatalf("--none = %d, %v", code, err)
	}
	if out := list(); !strings.Contains(out, "sentry  no project\n") {
		t.Fatalf("listing:\n%s", out)
	}
	for _, args := range [][]string{{"projects"}, {"projects", "sentry"}, {"projects", "sentry", "--all", "--none"}, {"projects", "sentry", "--all", web}, {"projects", "sentry", "--every"}, {"give"}} {
		if code, err := a.cmdMCP(args); code != 2 || err == nil {
			t.Errorf("%q = %d, %v; want a usage error", args, code, err)
		}
	}
	for _, args := range [][]string{{"projects", "sentri", web}, {"projects", "sentry", filepath.Join(web, "gone")}} {
		if code, err := a.cmdMCP(args); code != 1 || err == nil {
			t.Errorf("%q = %d, %v; want a refusal", args, code, err)
		}
	}
}

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A project server joins the person's servers, and one whose name the person's file or an agent's
// own config already has, as a client compares names, never replaces it.
func TestAddProjectServersKeepsThePersonsServer(t *testing.T) {
	shared := []byte(`{"mcpServers":{"PlayWright":{"command":"my-playwright"},"github":{"command":"gh-mcp"}},"other":1}`)
	merged, skipped, err := AddProjectServers(shared, map[string]any{
		"playwright": map[string]any{"command": "npx", "args": []string{"@playwright/mcp"}},
		"db":         map[string]any{"command": "db-mcp", "env": map[string]string{"DB": "dev"}},
		"my_notes":   map[string]any{"command": "notes-mcp"},
	}, []string{"My.Notes"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(skipped, []string{"my_notes", "playwright"}) {
		t.Errorf("skipped = %q", skipped)
	}
	var doc struct {
		MCPServers map[string]server `json:"mcpServers"`
		Other      int               `json:"other"`
	}
	if err := json.Unmarshal(merged, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.MCPServers["playwright"]; ok || doc.MCPServers["PlayWright"].Command != "my-playwright" {
		t.Errorf("the project's playwright joined the person's PlayWright: %s", merged)
	}
	if len(doc.MCPServers) != 3 || doc.MCPServers["github"].Command != "gh-mcp" || doc.MCPServers["db"].Command != "db-mcp" || doc.MCPServers["db"].Env["DB"] != "dev" || doc.Other != 1 {
		t.Errorf("merged = %s", merged)
	}
}

func TestAddProjectServersWithoutASharedFile(t *testing.T) {
	merged, skipped, err := AddProjectServers(nil, map[string]any{"db": map[string]any{"command": "db-mcp"}}, nil)
	if err != nil || len(skipped) != 0 {
		t.Fatal(skipped, err)
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, merged, 0o600); err != nil {
		t.Fatal(err)
	}
	if names, err := ServerNames(path); err != nil || !slices.Equal(names, []string{"db"}) {
		t.Fatalf("ServerNames = %q, %v", names, err)
	}
	if same, _, err := AddProjectServers(nil, nil, nil); err != nil || same != nil {
		t.Fatalf("no project servers changed the snapshot: %s, %v", same, err)
	}
	if same, skipped, err := AddProjectServers(nil, map[string]any{"db": map[string]any{"command": "x"}}, []string{"DB"}); err != nil || same != nil || !slices.Equal(skipped, []string{"db"}) {
		t.Fatalf("all skipped = %s, %q, %v", same, skipped, err)
	}
	if names, err := ServerNames(filepath.Join(t.TempDir(), "absent.json")); err != nil || len(names) != 0 {
		t.Fatalf("absent file = %q, %v", names, err)
	}
}

func TestNativeServerNames(t *testing.T) {
	dir := t.TempDir()
	toml := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(toml, []byte("model = \"x\"\n[mcp_servers.github]\ncommand = \"gh\"\n[mcp_servers.\"my docs\"]\ncommand = \"d\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := NativeServerNames(toml); !slices.Equal(got, []string{"github", "my docs"}) {
		t.Errorf("toml names = %q", got)
	}
	json := filepath.Join(dir, "mcp_config.json")
	if err := os.WriteFile(json, []byte(`{"mcpServers":{"search":{"serverUrl":"https://x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := NativeServerNames(json); !slices.Equal(got, []string{"search"}) {
		t.Errorf("json names = %q", got)
	}
	if got := NativeServerNames(filepath.Join(dir, "absent.toml")); got != nil {
		t.Errorf("absent = %q", got)
	}
}

func TestClientName(t *testing.T) {
	for in, want := range map[string]string{"GitHub": "github", "my.docs": "my_docs", "a b": "a_b", "coop-tasks": "coop-tasks", "x_1": "x_1"} {
		if got := ClientName(in); got != want {
			t.Errorf("ClientName(%q) = %q, want %q", in, got, want)
		}
	}
}

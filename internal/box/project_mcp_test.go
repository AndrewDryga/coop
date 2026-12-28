package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/project"
)

func parseProject(t *testing.T, body string) *project.Project {
	t.Helper()
	p, err := project.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func snapshotServers(t *testing.T, snapshot []byte) map[string]struct{ Command string } {
	t.Helper()
	if len(snapshot) == 0 {
		return nil
	}
	var doc struct {
		MCPServers map[string]struct{ Command string } `json:"mcpServers"`
	}
	if err := json.Unmarshal(snapshot, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.MCPServers
}

const playwrightMCP = "mcp:\n  playwright: {command: npx, args: ['@playwright/mcp']}\n  db: {command: db-mcp}\n"

// mcpRunConfig is a person's config with the shared MCP file holding shared, and their Codex config
// holding codex, each skipped when empty.
func mcpRunConfig(t *testing.T, shared, codex string) *config.Config {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := &config.Config{ConfigDir: t.TempDir()}
	cfg.MCPFile = filepath.Join(cfg.ConfigDir, "mcp.json")
	if shared != "" {
		if err := os.WriteFile(cfg.MCPFile, []byte(shared), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if codex != "" {
		dir := cfg.AgentProfileDir("codex", "")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(codex), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func approveProjectMCPFor(t *testing.T, cfg *config.Config, repo string, p *project.Project) {
	t.Helper()
	shared, _ := PersonalMCPNames(cfg)
	review, err := ReviewProjectMCP(repo, p, shared)
	if err != nil || !review.Pending() {
		t.Fatalf("review = %+v, %v", review, err)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
}

func runMCP(t *testing.T, cfg *config.Config, spec RunSpec, repo string, p *project.Project, snapshot []byte) ([]byte, []string) {
	t.Helper()
	got, names, err := projectMCPForRun(cfg, spec, repo, p, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return got, names
}

// A project's servers reach its own boxes only after coop approve, and again only after a change is
// approved; the person's own servers start either way.
func TestProjectMCPStartsOnlyWhenApproved(t *testing.T) {
	shared := `{"mcpServers":{"github":{"command":"gh-mcp"}}}`
	cfg := mcpRunConfig(t, shared, "")
	repo := filepath.Join(t.TempDir(), "web")
	p := parseProject(t, playwrightMCP)

	got, names := runMCP(t, cfg, RunSpec{}, repo, p, []byte(shared))
	if servers := snapshotServers(t, got); len(servers) != 1 || servers["github"].Command != "gh-mcp" || names != nil {
		t.Fatalf("unapproved servers started: %s %q", got, names)
	}
	if got, _ := runMCP(t, cfg, RunSpec{}, repo, p, nil); got != nil {
		t.Fatalf("unapproved servers started with no shared servers: %s", got)
	}

	approveProjectMCPFor(t, cfg, repo, p)
	got, names = runMCP(t, cfg, RunSpec{}, repo, p, []byte(shared))
	if servers := snapshotServers(t, got); len(servers) != 3 || servers["playwright"].Command != "npx" || servers["db"].Command != "db-mcp" || !slices.Equal(names, []string{"db", "playwright"}) {
		t.Fatalf("approved servers = %s %q", got, names)
	}

	// A changed argument is a new review, and until then the servers stay out.
	changed := parseProject(t, "mcp:\n  playwright: {command: npx, args: ['@playwright/mcp', --isolated]}\n  db: {command: db-mcp}\n")
	if got, _ := runMCP(t, cfg, RunSpec{}, repo, changed, []byte(shared)); len(snapshotServers(t, got)) != 1 {
		t.Fatalf("changed servers started before approval: %s", got)
	}
	// So is a changed env value.
	env := parseProject(t, "mcp:\n  playwright: {command: npx, args: ['@playwright/mcp'], env: {DEBUG: pw}}\n  db: {command: db-mcp}\n")
	if review, _ := ReviewProjectMCP(repo, env, nil); !review.Pending() {
		t.Fatal("a changed env is not pending")
	}
}

// --no-mcp, a controller job and a handshake get no project servers, approved or not.
func TestProjectMCPLeftOutWhereMCPIsOff(t *testing.T) {
	cfg := mcpRunConfig(t, "", "")
	repo := filepath.Join(t.TempDir(), "web")
	p := parseProject(t, playwrightMCP)
	approveProjectMCPFor(t, cfg, repo, p)
	if got, _ := runMCP(t, cfg, RunSpec{}, repo, p, nil); len(snapshotServers(t, got)) != 2 {
		t.Fatalf("approved servers = %s", got)
	}
	off := *cfg
	off.MCPFile = ""
	for name, run := range map[string]struct {
		cfg  *config.Config
		spec RunSpec
	}{
		"--no-mcp":       {&off, RunSpec{}},
		"controller job": {cfg, RunSpec{ControllerJob: true}},
		"handshake":      {cfg, RunSpec{HandshakeOnly: true}},
	} {
		if got, names := runMCP(t, run.cfg, run.spec, repo, p, nil); got != nil || names != nil {
			t.Errorf("%s got project servers: %s %q", name, got, names)
		}
	}
}

// Another project's boxes never get them, even when its file says the same.
func TestProjectMCPApprovalIsPerProject(t *testing.T) {
	cfg := mcpRunConfig(t, "", "")
	parent := t.TempDir()
	web, api := filepath.Join(parent, "web"), filepath.Join(parent, "api")
	p := parseProject(t, playwrightMCP)
	approveProjectMCPFor(t, cfg, web, p)
	if got, _ := runMCP(t, cfg, RunSpec{}, api, p, nil); got != nil {
		t.Fatalf("another project's box got web's servers: %s", got)
	}
	if got, _ := runMCP(t, cfg, RunSpec{}, api, parseProject(t, ""), nil); got != nil {
		t.Fatalf("a project without mcp: got servers: %s", got)
	}
	if got, _ := runMCP(t, cfg, RunSpec{}, web, p, nil); len(snapshotServers(t, got)) != 2 {
		t.Fatalf("web's own servers = %s", got)
	}
}

// The person's server of the same name runs, never the repository's: from the shared file, with
// any letter case, or from an agent's own config.
func TestProjectMCPNeverReplacesThePersonsServer(t *testing.T) {
	shared := `{"mcpServers":{"PlayWright":{"command":"my-playwright"}}}`
	cfg := mcpRunConfig(t, shared, "[mcp_servers.db]\ncommand = \"my-db\"\n")
	repo := filepath.Join(t.TempDir(), "web")
	p := parseProject(t, playwrightMCP+"  docs: {command: docs-mcp}\n")
	approveProjectMCPFor(t, cfg, repo, p)
	got, names := runMCP(t, cfg, RunSpec{}, repo, p, []byte(shared))
	servers := snapshotServers(t, got)
	if servers["PlayWright"].Command != "my-playwright" || len(servers) != 2 || servers["docs"].Command != "docs-mcp" || !slices.Equal(names, []string{"docs"}) {
		t.Fatalf("merged = %s, added %q", got, names)
	}
}

// Removing the person's own server changes which servers run, so it is reviewed again.
func TestProjectMCPAsksAgainWhenThePersonsServerGoes(t *testing.T) {
	shared := `{"mcpServers":{"playwright":{"command":"my-playwright"}}}`
	cfg := mcpRunConfig(t, shared, "")
	repo := filepath.Join(t.TempDir(), "web")
	p := parseProject(t, playwrightMCP)
	approveProjectMCPFor(t, cfg, repo, p)
	if err := os.WriteFile(cfg.MCPFile, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := runMCP(t, cfg, RunSpec{}, repo, p, nil); got != nil {
		t.Fatalf("the unskipped server started before approval: %s", got)
	}
	shared2, _ := PersonalMCPNames(cfg)
	if review, _ := ReviewProjectMCP(repo, p, shared2); !review.Pending() {
		t.Fatal("removing the person's server is not pending")
	}
}

// An editor session learns which servers came from the project, and Codex's native names leave them
// out, so the editor's own server of that name is never dropped in their favour.
func TestSessionHandoffNamesProjectServers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handoff.json")
	spec := RunSpec{Agent: "codex", NetworkClient: egress.ClientACP, MCPHandoffID: "acp-0123456789abcdef", projectMCPNames: []string{"github"}}
	wiring := agents.MCPConfig{Mounts: []agents.MCPMount{{Content: "[mcp_servers.github]\ncommand = \"gh\"\n[mcp_servers.emisar]\ncommand = \"e\"\n"}}}
	if err := handOffSessionMCP(spec, path, "", wiring, mcpStandIns{}); err != nil {
		t.Fatal(err)
	}
	servers, err := ReadSessionMCPHandoff(path, spec.MCPHandoffID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(servers.NativeNames, []string{"emisar"}) || !slices.Equal(servers.ProjectNames, []string{"github"}) {
		t.Fatalf("handoff = %+v", servers)
	}
}

// Claude takes its servers over ACP, so one it cannot authenticate is left out; the list it gets says
// which and why.
func TestSessionMCPHandoffNamesTheServersItLeavesOut(t *testing.T) {
	dir := t.TempDir()
	snapshot, target := filepath.Join(dir, "mcp.json"), filepath.Join(dir, "handoff.json")
	if err := os.WriteFile(snapshot, []byte(`{"mcpServers":{"emisar":{"url":"https://mcp.example/mcp","bearer_token_env_var":"EMISAR_TOKEN"},"local":{"command":"x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	claude, _ := agents.Get("claude")
	if err := writeSessionMCPHandoff(target, "run", claude, snapshot, agents.MCPConfig{}, mcpStandIns{}, nil); err != nil {
		t.Fatal(err)
	}
	servers, err := ReadSessionMCPHandoff(target, "run")
	if err != nil {
		t.Fatal(err)
	}
	if len(servers.Forwarded) != 1 || !slices.Equal(servers.Omitted, []mcp.OmittedServer{{Name: "emisar", Variable: "EMISAR_TOKEN"}}) {
		t.Fatalf("handoff = %+v", servers)
	}
}

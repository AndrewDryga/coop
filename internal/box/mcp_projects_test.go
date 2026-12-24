package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/mcp"
)

const twoServers = `{"mcpServers":{"emisar":{"type":"http","url":"https://emisar.example/mcp","bearer_token_env_var":"EMISAR_TOKEN"},` +
	`"docs":{"type":"http","url":"https://docs.example/mcp","headers":{"X-Key":"${DOCS_TOKEN}","X-Org":"${SHARED}"}},` +
	`"lint":{"type":"http","url":"https://lint.example/mcp","bearer_token_env_var":"SHARED"}}}`

func mcpProjectsFixture(t *testing.T) (cfg *config.Config, spec RunSpec, web, api string) {
	t.Helper()
	cfg, spec = brokerFixture(t, "EMISAR_TOKEN=emisar-secret\nDOCS_TOKEN=docs-secret\nSHARED=shared\nOTHER=1\n")
	cfg.BoxHome = t.TempDir()
	cfg.MCPFile = filepath.Join(cfg.ConfigDir, "mcp.json")
	if err := os.WriteFile(cfg.MCPFile, []byte(twoServers), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, spec, t.TempDir(), t.TempDir()
}

func shownServers(t *testing.T, cfg *config.Config, spec RunSpec, repo string) (names, tokens []string) {
	t.Helper()
	snapshot, err := mcpForProject(cfg, spec, repo, []byte(twoServers))
	if err != nil {
		t.Fatal(err)
	}
	if tokens, err = hiddenMCPTokens(cfg, spec, repo); err != nil {
		t.Fatal(err)
	}
	for name := range snapshotServers(t, snapshot) {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, tokens
}

// A limited server and the tokens only it reads reach the projects it names and no other.
func TestMCPServerReachesOnlyItsProjects(t *testing.T) {
	cfg, spec, web, api := mcpProjectsFixture(t)
	every := []string{"docs", "emisar", "lint"}
	if names, tokens := shownServers(t, cfg, spec, api); !slices.Equal(names, every) || len(tokens) != 0 {
		t.Fatalf("with no record = %q, hidden %q", names, tokens)
	}
	if err := SetMCPServerProjects(cfg, "emisar", false, []string{web}); err != nil {
		t.Fatal(err)
	}
	if err := SetMCPServerProjects(cfg, "docs", false, nil); err != nil {
		t.Fatal(err)
	}
	// SHARED stays: lint still reads it.
	if names, tokens := shownServers(t, cfg, spec, web); !slices.Equal(names, []string{"emisar", "lint"}) || !slices.Equal(tokens, []string{"DOCS_TOKEN"}) {
		t.Fatalf("the named project = %q, hidden %q", names, tokens)
	}
	if names, tokens := shownServers(t, cfg, spec, api); !slices.Equal(names, []string{"lint"}) || !slices.Equal(tokens, []string{"DOCS_TOKEN", "EMISAR_TOKEN"}) {
		t.Fatalf("another project = %q, hidden %q", names, tokens)
	}
	remote := spec
	remote.ControllerJob = true
	if names, _ := shownServers(t, cfg, remote, api); !slices.Equal(names, every) {
		t.Fatalf("a controller job lost its own servers: %q", names)
	}
	if err := SetMCPServerProjects(cfg, "emisar", true, nil); err != nil {
		t.Fatal(err)
	}
	if names, _ := shownServers(t, cfg, spec, api); !slices.Equal(names, []string{"emisar", "lint"}) {
		t.Fatalf("after --all = %q", names)
	}
	if err := SetMCPServerProjects(cfg, "emisr", true, nil); err == nil || !strings.Contains(err.Error(), `"emisr"`) {
		t.Fatalf("an unknown server = %v", err)
	}
}

// The network review, the broker and the box's environment all see the project's servers only.
func TestHiddenMCPServerLeavesNoTrace(t *testing.T) {
	cfg, spec, web, api := mcpProjectsFixture(t)
	if err := SetMCPServerProjects(cfg, "emisar", false, []string{web}); err != nil {
		t.Fatal(err)
	}
	spec.Repo = api
	if got, err := BrokeredMCPServers(cfg, spec); err != nil || slices.Contains(got, "emisar") {
		t.Fatalf("brokered for another project = %q, %v", got, err)
	}
	// A fork is asked about through its project.
	fork := spec
	fork.Repo, fork.PolicyRepo = t.TempDir(), web
	if got, err := BrokeredMCPServers(cfg, fork); err != nil || !slices.Contains(got, "emisar") {
		t.Fatalf("brokered for a fork of the project = %q, %v", got, err)
	}
	for _, egress := range []string{"open", "filtered", "none"} {
		cfg.SetEgress(egress)
		run := spec
		var err error
		if run.mcpSnapshot, err = mcpForProject(cfg, run, api, []byte(twoServers)); err != nil {
			t.Fatal(err)
		}
		if run.hiddenMCPTokens, err = hiddenMCPTokens(cfg, run, api); err != nil {
			t.Fatal(err)
		}
		path, _, err := prepareBoxEnvFile(cfg, run, compositionArtifactOps{parent: t.TempDir()}, map[string]string{"EMISAR_TOKEN": "again"})
		if err != nil {
			t.Fatal(err)
		}
		env, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(env), "EMISAR_TOKEN") || !strings.Contains(string(env), "OTHER=1") {
			t.Fatalf("%s: box env = %q, %v", egress, env, err)
		}
		if scrub, err := mcpScrubNames(cfg, run); err != nil || !slices.Contains(scrub, "EMISAR_TOKEN") {
			t.Fatalf("%s: scrubbed names = %q, %v", egress, scrub, err)
		}
	}
}

// A repository can turn MCP off for its loop, and some boxes load no servers at all. Neither gives an
// open box the token of a server its project does not get.
func TestHiddenMCPTokensStayOutOfBoxesWithoutMCP(t *testing.T) {
	for name, change := range map[string]func(*config.Config, *RunSpec){
		"MCP off":           func(cfg *config.Config, _ *RunSpec) { cfg.MCPFile = "" },
		"format correction": func(_ *config.Config, spec *RunSpec) { spec.FormatCorrection = true },
		"sign-in":           func(_ *config.Config, spec *RunSpec) { spec.Login = true },
		"a broken file": func(cfg *config.Config, _ *RunSpec) {
			if err := os.WriteFile(cfg.MCPFile, []byte(twoServers+"}"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg.MCPFile = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, spec, web, api := mcpProjectsFixture(t)
			if err := SetMCPServerProjects(cfg, "emisar", false, []string{web}); err != nil {
				t.Fatal(err)
			}
			cfg.SetEgress("open")
			change(cfg, &spec)
			var err error
			if spec.hiddenMCPTokens, err = hiddenMCPTokens(cfg, spec, api); err != nil {
				t.Fatal(err)
			}
			path, _, err := prepareBoxEnvFile(cfg, spec, compositionArtifactOps{parent: t.TempDir()}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if env, err := os.ReadFile(path); err != nil || strings.Contains(string(env), "EMISAR_TOKEN") || !strings.Contains(string(env), "OTHER=1") {
				t.Fatalf("box env = %q, %v", env, err)
			}
		})
	}
}

// Runtime arguments cannot carry a hidden token in either; the project that gets the server is not
// held to that here.
func TestHiddenMCPTokenIsRefusedInRuntimeArguments(t *testing.T) {
	cfg, spec, web, api := mcpProjectsFixture(t)
	if err := SetMCPServerProjects(cfg, "emisar", false, []string{web}); err != nil {
		t.Fatal(err)
	}
	cfg.ExtraRunArgs = []string{"-e", "EMISAR_TOKEN=again"}
	if _, err := hiddenMCPTokens(cfg, spec, api); err == nil || !strings.Contains(err.Error(), "EMISAR_TOKEN") || strings.Contains(err.Error(), "again") {
		t.Fatalf("a hidden token through -e = %v", err)
	}
	if _, err := hiddenMCPTokens(cfg, spec, web); err != nil {
		t.Fatalf("the project that gets the server = %v", err)
	}
}

// Hiding every server keeps an empty shared list: without one, an agent would load its own config's.
func TestHidingEveryMCPServerKeepsAnEmptyList(t *testing.T) {
	cfg, spec, _, api := mcpProjectsFixture(t)
	for _, name := range []string{"emisar", "docs", "lint"} {
		if err := SetMCPServerProjects(cfg, name, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := mcpForProject(cfg, spec, api, []byte(twoServers))
	if err != nil || len(snapshot) == 0 || len(snapshotServers(t, snapshot)) != 0 {
		t.Fatalf("snapshot = %q, %v", snapshot, err)
	}
	if _, err := mcp.ClaudeView(snapshot); err != nil {
		t.Fatal(err)
	}
}

// A record that cannot be read refuses the box; it never falls back to every server.
func TestUnreadableMCPProjectsRefuseTheBox(t *testing.T) {
	cfg, spec, _, api := mcpProjectsFixture(t)
	path := mcpProjectsPath(cfg)
	for name, body := range map[string]string{
		"not JSON": "{", "a later version": `{"version":2,"servers":{}}`, "null projects": `{"version":1,"servers":{"emisar":null}}`,
		"no servers": `{"version":1}`, "null servers": `{"version":1,"servers":null}`,
		"one server twice": `{"version":1,"servers":{"emisar":[],"emisar":["/web"]}}`, "a second value": `{"version":1,"servers":{}}{}`,
		"an unknown field": `{"version":1,"servers":{},"extra":1}`, "empty": "",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := mcpForProject(cfg, spec, api, []byte(twoServers)); err == nil {
			t.Errorf("%s: the box started with %s", name, got)
		}
		if err := SetMCPServerProjects(cfg, "emisar", true, nil); err == nil {
			t.Errorf("%s: a change replaced the record", name)
		}
	}
	_ = os.Remove(path)
	if err := os.Symlink(filepath.Join(t.TempDir(), "x"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := mcpForProject(cfg, spec, api, []byte(twoServers)); err == nil {
		t.Error("a linked record was accepted")
	}
}

// A project cannot take the name of a server it does not get.
func TestProjectServerCannotTakeAHiddenServersName(t *testing.T) {
	shared := `{"mcpServers":{"playwright":{"command":"mine"}}}`
	cfg := mcpRunConfig(t, shared, "")
	cfg.BoxHome = t.TempDir()
	repo := t.TempDir()
	p := parseProject(t, playwrightMCP)
	approveProjectMCPFor(t, cfg, repo, p)
	if err := SetMCPServerProjects(cfg, "playwright", false, nil); err != nil {
		t.Fatal(err)
	}
	snapshot, err := mcpForProject(cfg, RunSpec{}, repo, []byte(shared))
	if err != nil {
		t.Fatal(err)
	}
	got, names := runMCP(t, cfg, RunSpec{}, repo, p, snapshot)
	if servers := snapshotServers(t, got); len(servers) != 1 || !slices.Equal(names, []string{"db"}) {
		t.Fatalf("servers = %v, added %q", servers, names)
	}
}

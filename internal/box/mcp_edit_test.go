package box

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

func mcpEditConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	return &config.Config{ConfigDir: dir, BoxHome: filepath.Join(dir, "home"), MCPFile: filepath.Join(dir, "mcp.json")}
}

// The app adds a server with its token and projects, changes it, and takes all of it away again. The
// token is only ever in the env file.
func TestMCPServerFormSavesAndDeletes(t *testing.T) {
	cfg, repo := mcpEditConfig(t), secretStoreRepo(t)
	if err := os.WriteFile(cfg.EnvFile(), []byte("# mine\nOTHER=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest := func() string {
		t.Helper()
		_, digest, err := MCPServerInfos(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	stale := digest()
	change := MCPServerChange{Digest: stale, New: true, Name: "my-api", URL: "https://mcp.example.com/mcp", Token: "tok-1", Projects: []string{repo}}
	if err := SaveMCPServer(cfg, change); err != nil {
		t.Fatal(err)
	}
	infos, _, err := MCPServerInfos(cfg)
	project, _ := secretProject(repo)
	if err != nil || len(infos) != 1 || infos[0].All || !slices.Equal(infos[0].Projects, []string{project}) || !infos[0].HasToken || !infos[0].Counted || infos[0].TokenEnv != "MCP_MY_API_TOKEN" {
		t.Fatalf("infos = %+v, %v", infos, err)
	}
	env, _ := os.ReadFile(cfg.EnvFile())
	file, _ := os.ReadFile(cfg.MCPFile)
	if string(env) != "# mine\nOTHER=1\nMCP_MY_API_TOKEN=tok-1\n" || strings.Contains(string(file), "tok-1") {
		t.Fatalf("env = %q, file = %s", env, file)
	}
	if err := SaveMCPServer(cfg, change); !errors.Is(err, ErrMCPChanged) {
		t.Fatalf("a stale form = %v", err)
	}
	change.Digest = digest()
	if err := SaveMCPServer(cfg, change); err == nil {
		t.Fatal("a new server replaced one of the same name")
	}
	change.New, change.Token, change.All = false, "tok-2", true
	if err := SaveMCPServer(cfg, change); err != nil {
		t.Fatal(err)
	}
	if values := EnvFileValues(cfg.EnvFile()); values["MCP_MY_API_TOKEN"] != "tok-2" || values["OTHER"] != "1" {
		t.Fatalf("values = %v", values)
	}
	if infos, _, _ = MCPServerInfos(cfg); !infos[0].All {
		t.Fatalf("infos = %+v", infos)
	}
	change.Digest, change.Token = digest(), "a\nOTHER=2"
	if err := SaveMCPServer(cfg, change); err == nil {
		t.Fatal("a token of two lines was saved")
	}
	if err := DeleteMCPServer(cfg, "my-api", digest()); err != nil {
		t.Fatal(err)
	}
	if env, _ := os.ReadFile(cfg.EnvFile()); string(env) != "# mine\nOTHER=1\n" {
		t.Fatalf("env after = %q", env)
	}
}

// Once no server reads a variable every box would get it, so it goes with its last server, whoever
// named it. One that another server still reads stays.
func TestMCPServerDeleteTakesItsToken(t *testing.T) {
	cfg := mcpEditConfig(t)
	const file = `{"mcpServers": {"a": {"url": "https://a.example", "bearer_token_env_var": "PROD_TOKEN"},
		"b": {"url": "https://b.example", "bearer_token_env_var": "MCP_B_TOKEN"}, "c": {"url": "https://c.example", "headers": {"X-Key": "${MCP_B_TOKEN}"}}}}`
	writeMCPEditFiles(t, cfg, file, "PROD_TOKEN=1\nMCP_B_TOKEN=2\nOTHER=3\n")
	for _, name := range []string{"a", "b"} {
		if err := DeleteMCPServer(cfg, name, mcpEditDigest(t, cfg)); err != nil {
			t.Fatal(err)
		}
	}
	if env, _ := os.ReadFile(cfg.EnvFile()); string(env) != "MCP_B_TOKEN=2\nOTHER=3\n" {
		t.Fatalf("env = %q", env)
	}
}

func writeMCPEditFiles(t *testing.T, cfg *config.Config, file, env string) {
	t.Helper()
	for path, text := range map[string]string{cfg.MCPFile: file, cfg.EnvFile(): env} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func mcpEditDigest(t *testing.T, cfg *config.Config) string {
	t.Helper()
	_, digest, err := MCPServerInfos(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// A token goes only to the site it was typed for, and to no other server.
func TestMCPServerTokenStaysWithItsSite(t *testing.T) {
	const file = `{"mcpServers": {"a": {"url": "https://a.example/mcp", "bearer_token_env_var": "A"},
		"b": {"url": "https://b.example", "bearer_token_env_var": "SHARED"}, "c": {"url": "https://c.example", "bearer_token_env_var": "SHARED"},
		"d": {"url": "https://d.example", "headers": {"X-Key": "literal"}}}}`
	const env = "A=1\nSHARED=2\n"
	for name, try := range map[string]struct {
		change MCPServerChange
		fault  string
		env    string
	}{
		"another site needs its token": {MCPServerChange{Name: "a", URL: "https://x.example/mcp", All: true}, "another site", env},
		"another path keeps it":        {MCPServerChange{Name: "a", URL: "https://a.example/v2", All: true}, "", env},
		"another site with a token":    {MCPServerChange{Name: "a", URL: "https://x.example", Token: "9", All: true}, "", "SHARED=2\nA=9\n"},
		"a program reads none":         {MCPServerChange{Name: "a", Command: "npx", All: true}, "", "SHARED=2\n"},
		"a shared token":               {MCPServerChange{Name: "b", URL: "https://b.example", Token: "9", All: true}, "another MCP server reads", env},
		"headers of its own":           {MCPServerChange{Name: "d", URL: "https://x.example", All: true}, "headers of its own", env},
	} {
		cfg := mcpEditConfig(t)
		writeMCPEditFiles(t, cfg, file, env)
		try.change.Digest = mcpEditDigest(t, cfg)
		err := SaveMCPServer(cfg, try.change)
		if (err != nil) != (try.fault != "") || err != nil && !strings.Contains(err.Error(), try.fault) {
			t.Errorf("%s = %v", name, err)
		}
		if got, _ := os.ReadFile(cfg.EnvFile()); string(got) != try.env {
			t.Errorf("%s: env = %q", name, got)
		}
		if data, _ := os.ReadFile(cfg.MCPFile); err != nil && string(data) != file {
			t.Errorf("%s changed the file: %s", name, data)
		}
	}
}

// What a crash leaves after any step gives no box more than before: the list of projects narrows before
// the server changes and widens after, and a token is written only once a server reads it.
func TestMCPServerSaveCrashGivesNoMore(t *testing.T) {
	cfg, a := mcpEditConfig(t), secretStoreRepo(t)
	b := secretStoreRepo(t)
	// The file is a link into a folder that takes no new file, so its write fails and nothing before it.
	kept := filepath.Join(t.TempDir(), "kept")
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "mcp.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(kept, "mcp.json"), cfg.MCPFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(kept, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(kept, 0o700) })
	change := MCPServerChange{Digest: mcpEditDigest(t, cfg), New: true, Name: "x", URL: "https://x.example", Token: "1", Projects: []string{a}}
	if err := SaveMCPServer(cfg, change); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("the save = %v", err)
	}
	if values := EnvFileValues(cfg.EnvFile()); len(values) != 0 {
		t.Fatalf("a failed save left %v", values)
	}
	if err := os.Chmod(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	// The failed save had already limited the new server to its project, so a retry reads that first.
	change.Digest = mcpEditDigest(t, cfg)
	if err := SaveMCPServer(cfg, change); err != nil {
		t.Fatal(err)
	}
	change.New, change.Token, change.Projects, change.Digest = false, "", []string{b}, mcpEditDigest(t, cfg)
	if err := SaveMCPServer(cfg, change); err != nil {
		t.Fatal(err)
	}
	want, _ := secretProject(b)
	if limits, err := readMCPProjects(cfg); err != nil || !slices.Equal(limits["x"], []string{want}) {
		t.Fatalf("limits = %v, %v", limits, err)
	}
}

// A form drawn before a project switch changed must not write the old list back.
func TestMCPServerSaveRefusesAChangedProjectList(t *testing.T) {
	cfg, a := mcpEditConfig(t), secretStoreRepo(t)
	b := secretStoreRepo(t)
	change := MCPServerChange{Digest: mcpEditDigest(t, cfg), New: true, Name: "x", URL: "https://x.example", Projects: []string{a}}
	if err := SaveMCPServer(cfg, change); err != nil {
		t.Fatal(err)
	}
	change.New, change.Digest = false, mcpEditDigest(t, cfg)
	if err := SetMCPServerProjects(cfg, "x", false, []string{a, b}); err != nil {
		t.Fatal(err)
	}
	if err := SaveMCPServer(cfg, change); !errors.Is(err, ErrMCPChanged) {
		t.Fatalf("a save over a changed project list = %v", err)
	}
	if limits, err := readMCPProjects(cfg); err != nil || len(limits["x"]) != 2 {
		t.Fatalf("limits = %v, %v", limits, err)
	}
}

type handlerTransport struct{ http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result(), nil
}

// The test asks for the tools with the token of the form or the saved one, and never follows the
// server to another address.
func TestTestMCPServer(t *testing.T) {
	cfg := mcpEditConfig(t)
	if err := SaveMCPServer(cfg, MCPServerChange{Digest: mcpDigest(nil, nil), New: true, Name: "a", URL: "https://a.example/mcp", Token: "good", All: true}); err != nil {
		t.Fatal(err)
	}
	stream := false
	mcpTestTransport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "https://b.example", http.StatusFound)
			return
		}
		if r.Host != "a.example" || r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var call struct {
			ID     int
			Method string
			Params struct{ Cursor string }
		}
		_ = json.NewDecoder(r.Body).Decode(&call)
		answer := `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`
		switch {
		case call.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
		case r.Header.Get("Mcp-Session-Id") != "s1":
			w.WriteHeader(http.StatusBadRequest)
			return
		case call.ID == 0:
			w.WriteHeader(http.StatusAccepted)
			return
		case call.Params.Cursor == "":
			answer = `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"find","description":"Find\nmore"}],"nextCursor":"n"}}`
		default:
			answer = `{"jsonrpc":"2.0","id":3,"result":{"tools":[{"name":"get\u001b[31m","description":"for Bearer good"}]}}`
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			answer = "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"x\"}\n\ndata: " + answer + "\n\n"
		}
		_, _ = w.Write([]byte(answer))
	})}
	t.Cleanup(func() { mcpTestTransport = nil })
	for _, stream = range []bool{false, true} {
		tools, err := TestMCPServer(t.Context(), cfg, "a", "https://a.example/mcp", "")
		if err != nil || len(tools) != 2 || tools[0] != (MCPTool{"find", "Find"}) || tools[1] != (MCPTool{"get[31m", "for Bearer …"}) {
			t.Fatalf("stream %v: tools = %+v, %v", stream, tools, err)
		}
	}
	for want, try := range map[string][3]string{
		"refused the token": {"a", "https://a.example/mcp", "bad"},
		"asks for a token":  {"new", "https://a.example/mcp", ""},
		"another address":   {"a", "https://a.example/moved", ""},
		"on another site":   {"a", "https://b.example/mcp", ""},
		"plain https":       {"new", "http://a.example", ""},
	} {
		if _, err := TestMCPServer(t.Context(), cfg, try[0], try[1], try[2]); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v = %v, want %q", try, err, want)
		}
	}
}

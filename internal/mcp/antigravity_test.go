package mcp

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// agyServer is one entry of agy's mcp_config.json, read independently of the generator.
type agyServer struct {
	ServerURL string            `json:"serverUrl"`
	Headers   map[string]string `json:"headers"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
}

func readAgyConfig(t *testing.T, content string) map[string]agyServer {
	t.Helper()
	var doc struct {
		MCPServers map[string]agyServer `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("not agy's mcp_config.json: %v\n%s", err, content)
	}
	return doc.MCPServers
}

func TestGenerateAntigravity(t *testing.T) {
	t.Setenv("MCP_TOKEN", "must-not-persist-this-token")
	src := `{"mcpServers":{
		"remote":{"type":"http","url":"https://mcp.example/mcp","headers":{"X-Tenant":"${TENANT}","X-Plain":"one"},"bearer_token_env_var":"MCP_TOKEN"},
		"second":{"url":"https://two.example/mcp","bearer_token_env_var":"MCP_TOKEN"},
		"local":{"command":"node","args":["server.js","--flag"],"env":{"LEVEL":5,"KEY":"${LOCAL_KEY}"}},
		"bare":{"command":"tool"},
		"empty":{}
	}}`
	path := writeTmp(t, "mcp.json", src)
	got, required, err := GenerateAntigravity(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(required, []string{"MCP_TOKEN", "TENANT"}) {
		t.Fatalf("required env = %v, want the header references, sorted and once each", required)
	}
	for _, leak := range []string{"must-not-persist", "bearer_token_env_var", `"url"`, `"type"`} {
		if strings.Contains(got, leak) {
			t.Fatalf("generated config holds %s:\n%s", leak, got)
		}
	}
	servers := readAgyConfig(t, got)
	if len(servers) != 4 {
		t.Fatalf("servers = %v; a server with no transport is skipped", servers)
	}
	remote := servers["remote"]
	if remote.ServerURL != "https://mcp.example/mcp" || remote.Command != "" || len(remote.Headers) != 3 ||
		remote.Headers["X-Tenant"] != "${TENANT}" || remote.Headers["X-Plain"] != "one" || remote.Headers["Authorization"] != "Bearer ${MCP_TOKEN}" {
		t.Fatalf("remote = %+v; headers keep their references for the box to fill", remote)
	}
	if second := servers["second"]; second.ServerURL != "https://two.example/mcp" || !onlyHeader(second.Headers, "Authorization", "Bearer ${MCP_TOKEN}") {
		t.Fatalf("second = %+v", second)
	}
	if local := servers["local"]; local.Command != "node" || !slices.Equal(local.Args, []string{"server.js", "--flag"}) ||
		len(local.Env) != 2 || local.Env["LEVEL"] != "5" || local.Env["KEY"] != "${LOCAL_KEY}" || local.ServerURL != "" || local.Headers != nil {
		t.Fatalf("local = %+v", local)
	}
	if bare := servers["bare"]; bare.Command != "tool" || bare.Args != nil || bare.Env != nil {
		t.Fatalf("bare = %+v; empty fields are omitted", bare)
	}
	if !strings.HasPrefix(got, "{\n  \"mcpServers\": {\n") || !strings.HasSuffix(got, "}\n") {
		t.Fatalf("generated config is not indented JSON:\n%s", got)
	}
	again, _, err := GenerateAntigravity(path)
	if err != nil || again != got {
		t.Fatalf("generation is not deterministic:\n%s\n---\n%s", got, again)
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != src {
		t.Fatal("generation changed the shared source")
	}

	got, required, err = GenerateAntigravity(writeTmp(t, "mcp.json", `{"mcpServers":{}}`))
	if err != nil || len(required) != 0 || len(readAgyConfig(t, got)) != 0 || !strings.Contains(got, `"mcpServers": {}`) {
		t.Fatalf("no servers = %q, %v, %v", got, required, err)
	}
}

func onlyHeader(m map[string]string, key, value string) bool { return len(m) == 1 && m[key] == value }

func TestGenerateAntigravityRefusesWhatAgyCannotRun(t *testing.T) {
	for name, tc := range map[string]struct{ src, want string }{
		"SSE server": {`{"mcpServers":{"legacy":{"type":"sse","url":"https://a.example/sse"}}}`, `MCP server "legacy" is declared SSE`},
		"unusable header variable": {`{"mcpServers":{"keyed":{"url":"https://a.example/mcp","headers":{"X-Api-Key":"${api key}"}}}}`,
			`header "X-Api-Key" refers to "api key"`},
		"unusable bearer variable": {`{"mcpServers":{"b":{"url":"https://a.example/mcp","bearer_token_env_var":"1TOKEN"}}}`, `MCP server "b"`},
		"malformed":                {`{"mcpServers":`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, _, err := GenerateAntigravity(writeTmp(t, "mcp.json", tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("GenerateAntigravity = %q, %v; want an error containing %q", got, err, tc.want)
			}
		})
	}
}

func TestResolveHeaderReferences(t *testing.T) {
	src := writeTmp(t, "mcp.json", `{"mcpServers":{
		"remote":{"url":"https://mcp.example/${PATH_VAR}","headers":{"X-Tenant":"tenant-${TENANT}-x","X-Plain":"one"},"bearer_token_env_var":"MCP_TOKEN"},
		"local":{"command":"node","args":["${ARG}"],"env":{"KEY":"${LOCAL_KEY}"}}
	}}`)
	content, required, err := GenerateAntigravity(src)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"MCP_TOKEN": "inert-token", "TENANT": "acme"}
	var asked []string
	lookup := func(name string) (string, bool) {
		asked = append(asked, name)
		value, ok := values[name]
		return value, ok
	}
	resolved, err := ResolveHeaderReferences(content, lookup)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(asked)
	if !slices.Equal(asked, required) {
		t.Fatalf("looked up %v, want only the header references %v", asked, required)
	}
	servers := readAgyConfig(t, resolved)
	remote, local := servers["remote"], servers["local"]
	if remote.Headers["Authorization"] != "Bearer inert-token" || remote.Headers["X-Tenant"] != "tenant-acme-x" || remote.Headers["X-Plain"] != "one" {
		t.Fatalf("remote headers = %v", remote.Headers)
	}
	// Only header values are filled: agy sends them as written. Everything else stays as generated.
	if remote.ServerURL != "https://mcp.example/${PATH_VAR}" || local.Command != "node" || !slices.Equal(local.Args, []string{"${ARG}"}) || local.Env["KEY"] != "${LOCAL_KEY}" {
		t.Fatalf("non-header fields changed: %+v / %+v", remote, local)
	}
	if strings.Contains(resolved, "${MCP_TOKEN}") || strings.Contains(resolved, "${TENANT}") {
		t.Fatalf("a header reference survived:\n%s", resolved)
	}

	for name, values := range map[string]map[string]string{
		"missing": {"MCP_TOKEN": "inert-token"},
		"empty":   {"MCP_TOKEN": "inert-token", "TENANT": ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ResolveHeaderReferences(content, func(name string) (string, bool) {
				value, ok := values[name]
				return value, ok
			})
			if err == nil || got != "" || !strings.Contains(err.Error(), `MCP server "remote" header "X-Tenant" needs TENANT`) {
				t.Fatalf("ResolveHeaderReferences = %q, %v; want a refusal naming the server, header and variable", got, err)
			}
		})
	}
	if _, err := ResolveHeaderReferences("{", lookup); err == nil {
		t.Fatal("a malformed config was resolved")
	}
	// A config with no header references needs no lookup and comes back unchanged in content.
	plain, _, err := GenerateAntigravity(writeTmp(t, "plain.json", `{"mcpServers":{"local":{"command":"node"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := ResolveHeaderReferences(plain, func(name string) (string, bool) { t.Fatalf("looked up %s", name); return "", false })
	if err != nil || got != plain {
		t.Fatalf("plain config = %q, %v", got, err)
	}
}

// A resolved value is the secret itself: text in it that looks like a reference is not filled again.
func TestResolveHeaderReferencesKeepsResolvedValuesOpaque(t *testing.T) {
	content, _, err := GenerateAntigravity(writeTmp(t, "mcp.json",
		`{"mcpServers":{"remote":{"url":"https://mcp.example/mcp","headers":{"X-Pair":"${FIRST}:${SECOND}"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"FIRST": "${SECOND}", "SECOND": "two"}
	resolved, err := ResolveHeaderReferences(content, func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := readAgyConfig(t, resolved)["remote"].Headers["X-Pair"]; got != "${SECOND}:two" {
		t.Fatalf("X-Pair = %q, want %q: the first secret was rewritten by the second", got, "${SECOND}:two")
	}
}

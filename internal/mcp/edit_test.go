package mcp

import (
	"strings"
	"testing"
)

const sharedFile = `{
  "note": "mine",
  "mcpServers": {
    "sentry": { "type": "http", "url": "https://mcp.sentry.dev/mcp",
      "bearer_token_env_var": "SENTRY_TOKEN" },
    "docs": {"command": "npx", "args": ["-y", "docs"], "env": {"A": "1"}}
  }
}
`

// An edit changes one server's own bytes: the rest of the person's file stays as they wrote it.
func TestSharedServerEditsKeepTheRest(t *testing.T) {
	const sentry = `"sentry": { "type": "http", "url": "https://mcp.sentry.dev/mcp",
      "bearer_token_env_var": "SENTRY_TOKEN" }`
	const docs = `"docs": {"command": "npx", "args": ["-y", "docs"], "env": {"A": "1"}}`
	set := func(want SharedServer) func(string) ([]byte, error) {
		return func(data string) ([]byte, error) { return SetSharedServer([]byte(data), want) }
	}
	remove := func(name string) func(string) ([]byte, error) {
		return func(data string) ([]byte, error) { return RemoveSharedServer([]byte(data), name) }
	}
	for name, test := range map[string]struct {
		file       string
		edit       func(string) ([]byte, error)
		has, hasnt []string
	}{
		"add":             {sharedFile, set(SharedServer{Name: "linear", URL: "https://mcp.linear.app/mcp", TokenEnv: "T"}), []string{`"note": "mine"`, sentry, docs + ",\n    \"linear\": {\n      \"type\": \"http\"", `"bearer_token_env_var": "T"`}, nil},
		"change program":  {sharedFile, set(SharedServer{Name: "docs", Command: "bunx", Args: []string{"docs"}}), []string{sentry, `"bunx"`, `"A": "1"`}, []string{"npx"}},
		"change address":  {sharedFile, set(SharedServer{Name: "sentry", URL: "https://eu.sentry.dev/mcp"}), []string{docs, "eu.sentry.dev", "SENTRY_TOKEN"}, []string{"mcp.sentry.dev"}},
		"change the kind": {sharedFile, set(SharedServer{Name: "sentry", Command: "sentry-mcp"}), []string{docs, "sentry-mcp"}, []string{"SENTRY_TOKEN", "http"}},
		"nothing changed": {sharedFile, set(SharedServer{Name: "sentry", URL: "https://mcp.sentry.dev/mcp"}), []string{sharedFile}, nil},
		"remove first":    {sharedFile, remove("sentry"), []string{`"note": "mine"`, docs}, []string{"sentry"}},
		"remove last":     {sharedFile, remove("docs"), []string{sentry + "\n  }"}, []string{"docs"}},
		"no file":         {"", set(SharedServer{Name: "a", Command: "a"}), []string{"{\n  \"mcpServers\": {\n    \"a\": {\n      \"command\": \"a\"\n    }\n  }\n}\n"}, nil},
		"no servers":      {`{"note": 1}`, set(SharedServer{Name: "a", Command: "a"}), []string{`"note": 1`, `"command": "a"`}, nil},
		"empty root":      {`{}`, set(SharedServer{Name: "a", Command: "a"}), []string{`"command": "a"`}, nil},
		"null servers":    {`{"mcpServers": null}`, set(SharedServer{Name: "a", Command: "a"}), []string{`"command": "a"`}, nil},
		"empty servers":   {`{"mcpServers": { }}`, set(SharedServer{Name: "a", Command: "a"}), []string{`"command": "a"`}, nil},
		"remove the only": {`{"mcpServers": {"a": {"command": "a"}}}`, remove("a"), []string{`{"mcpServers": {}}`}, nil},
	} {
		got, err := test.edit(test.file)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, text := range test.has {
			if !strings.Contains(string(got), text) {
				t.Errorf("%s: no %q in\n%s", name, text, got)
			}
		}
		for _, text := range test.hasnt {
			if strings.Contains(string(got), text) {
				t.Errorf("%s: %q still in\n%s", name, text, got)
			}
		}
	}
}

func TestSharedServerEditRefusals(t *testing.T) {
	for name, test := range map[string]struct {
		file string
		want SharedServer
	}{
		"bad name":         {sharedFile, SharedServer{Name: "a b", Command: "a"}},
		"co:op's name":     {sharedFile, SharedServer{Name: TaskToolsServer, Command: "a"}},
		"same to a client": {sharedFile, SharedServer{Name: "Docs", Command: "a"}},
		"both kinds":       {sharedFile, SharedServer{Name: "a", Command: "a", URL: "https://a.example"}},
		"neither":          {sharedFile, SharedServer{Name: "a"}},
		"plain http":       {sharedFile, SharedServer{Name: "a", URL: "http://a.example"}},
		"a query":          {sharedFile, SharedServer{Name: "a", URL: "https://a.example/?k=v"}},
		"a variable":       {sharedFile, SharedServer{Name: "a", Command: "a", Args: []string{"${X}"}}},
		"another token":    {sharedFile, SharedServer{Name: "sentry", URL: "https://mcp.sentry.dev/mcp", TokenEnv: "OTHER"}},
		"a null file":      {"null", SharedServer{Name: "a", Command: "a"}},
		"a broken file":    {"{", SharedServer{Name: "a", Command: "a"}},
	} {
		if got, err := SetSharedServer([]byte(test.file), test.want); err == nil {
			t.Errorf("%s: accepted\n%s", name, got)
		}
	}
	if _, err := RemoveSharedServer([]byte(sharedFile), "none"); err == nil {
		t.Error("removed a server the file does not have")
	}
}

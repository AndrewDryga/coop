package project

import (
	"reflect"
	"strings"
	"testing"
)

func TestMCPParsesCommandServers(t *testing.T) {
	p, err := Parse([]byte(`mcp:
  playwright:
    command: npx
    args: [--no-install, "@playwright/mcp", --headless]
    env:
      PLAYWRIGHT_BROWSERS_PATH: /ms-playwright
`))
	if err != nil {
		t.Fatal(err)
	}
	want := MCPServer{Command: "npx", Args: []string{"--no-install", "@playwright/mcp", "--headless"}, Env: map[string]string{"PLAYWRIGHT_BROWSERS_PATH": "/ms-playwright"}}
	if got := p.MCP["playwright"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("MCP = %+v, want %+v", got, want)
	}
}

func TestMCPRefusesURLServersSecretsAndBadShapes(t *testing.T) {
	// Built at run time, so this file holds no token the repository's own scanner would flag.
	github := "ghp_" + strings.Repeat("aB3dE5fG7h", 4)
	entropic := "x9Qz4LmP2vR8tY6wK1nB7cJ3"
	many := "mcp:\n"
	for i := range maxMCPServers + 1 {
		many += "  s" + strings.Repeat("x", i+1) + ": {command: x}\n"
	}
	for file, want := range map[string]string{
		"mcp:\n  web: {url: 'https://mcp.example.com/mcp'}\n":                              "mcp.web is a URL server",
		"mcp:\n  web: {type: http, command: x}\n":                                          "mcp.web is a URL server",
		"mcp:\n  web: {command: x, headers: {A: b}}\n":                                     "mcp.web is a URL server",
		"mcp:\n  web: {args: [x]}\n":                                                       "mcp.web.command is required",
		"mcp:\n  web: {command: x, bearer_token_env_var: TOKEN}\n":                         `unknown setting "bearer_token_env_var"`,
		"mcp:\n  web: npx\n":                                                               "should be",
		"mcp:\n  web: {command: x, args: '--a'}\n":                                         "should be",
		"mcp:\n  'a b': {command: x}\n":                                                    `mcp name "a b"`,
		"mcp:\n  coop-tasks: {command: x}\n":                                               "co:op's own server",
		"mcp:\n  web: {command: x, env: {lower-case: y}}\n":                                `env "lower-case" must be a POSIX`,
		"mcp:\n  web: {command: x, env: {COOP_X: y}}\n":                                    "outside COOP_",
		"mcp:\n  web: {command: x, env: {HOME_DIR: '${HOME}'}}\n":                          "mcp.web.env.HOME_DIR must not contain $",
		"mcp:\n  web: {command: x, args: ['$TOKEN']}\n":                                    "mcp.web.args[0] must not contain $",
		"mcp:\n  web: {command: x, args: [\"a\\nb\"]}\n":                                   "must be one line",
		"mcp:\n  web: {command: x, env: {GITHUB_PERSONAL_ACCESS_TOKEN: " + github + "}}\n": "mcp.web.env.GITHUB_PERSONAL_ACCESS_TOKEN holds what looks like a credential (GitHub token); a project's files must hold none",
		"mcp:\n  web: {command: x, env: {API_KEY: " + entropic + "}}\n":                    "looks like a credential (Possible secret assigned to API_KEY)",
		"mcp:\n  web: {command: x, args: [--token, " + github + "]}\n":                     "mcp.web.args[1] holds what looks like a credential",
		// A random token that matches no provider's shape, after an option that names a credential.
		"mcp:\n  web: {command: x, args: [--api-key, " + entropic + "]}\n":           "mcp.web.args[1] holds what looks like a credential (Possible secret assigned to --api-key)",
		"mcp:\n  web: {command: x, args: ['--api-key " + entropic + "']}\n":          "mcp.web.args[0] holds what looks like a credential",
		"mcp:\n  web: {command: x, args: [-v, --client-secret, " + entropic + "]}\n": "mcp.web.args[2] holds what looks like a credential",
		"mcp:\n  CoOp-Tasks: {command: x}\n":                                         "co:op's own server",
		"mcp:\n  controller-tools: {command: x}\n":                                   "co:op's own server",
		"mcp:\n  GitHub: {command: x}\n  github: {command: y}\n":                     `mcp names "GitHub" and "github" are one name to an agent`,
		many: "more than 16 servers",
	} {
		if _, err := Parse([]byte(file)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want %q", file, err, want)
		}
	}
	// An option's ordinary value is not a credential.
	if _, err := Parse([]byte("mcp:\n  web: {command: x, args: [--port, '3000', --browser chromium, --output-dir, /tmp/" + entropic + "]}\n")); err != nil {
		t.Errorf("ordinary options refused: %v", err)
	}
}

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The Loadout page reads both kinds of server, saves one of each through standard input, and an
// added SSH server waits for approval.
func TestDesktopLoadoutForms(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a, repo := desktopSecretsApp(t, false)
	a.cfg.MCPFile = a.cfg.DefaultMCPFile()
	page := func() desktopLoadout {
		t.Helper()
		var out desktopLoadout
		text := captureStdout(t, func() {
			if code, err := a.cmdDesktopLoadout([]string{repo}); code != 0 || err != nil {
				t.Fatal(code, err)
			}
		})
		if err := json.Unmarshal([]byte(text), &out); err != nil || len(out.Projects) != 1 || out.Projects[0].Error != "" {
			t.Fatalf("page = %s, %v", text, err)
		}
		return out
	}
	run := func(command func([]string) (int, error), verb string) (code int, out string) {
		t.Helper()
		out = captureStdout(t, func() { code, _ = command([]string{verb}) })
		return code, out
	}
	mcp := func(form any) func([]string) (int, error) {
		body, _ := json.Marshal(form)
		return func(args []string) (int, error) { return a.cmdDesktopMCP(args, strings.NewReader(string(body))) }
	}
	ssh := func(form any) func([]string) (int, error) {
		body, _ := json.Marshal(form)
		return func(args []string) (int, error) { return a.cmdDesktopSSH(args, strings.NewReader(string(body))) }
	}
	first := page()
	form := desktopMCPForm{Digest: first.ServersDigest, New: true, Name: "docs", Program: `npx -y "my docs"`, Projects: []string{repo}}
	if code, out := run(mcp(form), "save"); code != 0 || !strings.Contains(out, `"saved":true`) {
		t.Fatalf("save = %d, %s", code, out)
	}
	now := page()
	if len(now.Servers) != 1 || now.Servers[0].Program != "npx -y 'my docs'" || now.Servers[0].All || !slices.Equal(now.Servers[0].Projects, []string{now.Projects[0].Name}) {
		t.Fatalf("servers = %+v", now.Servers)
	}
	if code, out := run(mcp(form), "save"); code != 1 || !strings.Contains(out, `"changed":true`) {
		t.Fatalf("a stale save = %d, %s", code, out)
	}
	host := desktopSSHHost{Host: "Web.Example.com", Port: 2222, User: "deploy"}
	if code, out := run(ssh(desktopSSHForm{Digest: now.Projects[0].Digest, Host: &host}), "save"); code != 0 {
		t.Fatalf("add a server = %d, %s", code, out)
	}
	if now = page(); len(now.Projects[0].SSH) != 1 || now.Projects[0].SSH[0].Host != "web.example.com" || now.Projects[0].SSH[0].Approved {
		t.Fatalf("ssh = %+v", now.Projects[0].SSH)
	}
	if code, out := run(ssh(desktopSSHForm{Was: "web.example.com:2222"}), "test"); code != 1 || !strings.Contains(out, "Approve the server first") {
		t.Fatalf("test before approval = %d, %s", code, out)
	}
	if code, out := run(ssh(desktopSSHForm{Digest: now.Projects[0].Digest, Was: "web.example.com:2222"}), "save"); code != 0 {
		t.Fatalf("take it out = %d, %s", code, out)
	}
	if file, _ := os.ReadFile(filepath.Join(repo, ".agent", "project.yaml")); strings.Contains(string(file), "ssh") {
		t.Fatalf("file = %s", file)
	}
}

func TestProgramWords(t *testing.T) {
	for line, want := range map[string][]string{
		"npx  -y docs":       {"npx", "-y", "docs"},
		`a 'b c' "d \"e" ''`: {"a", "b c", `d "e`, ""},
		`a\ b "c\d"`:         {"a b", `c\d`},
		"":                   nil,
	} {
		got, err := splitWords(line)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s = %q, %v", line, got, err)
		}
		if again, err := splitWords(joinWords(got)); err != nil || !slices.Equal(again, want) {
			t.Errorf("%s back = %q, %v", line, again, err)
		}
	}
	for _, line := range []string{"a 'b", `a \`, "a\nb"} {
		if got, err := splitWords(line); err == nil {
			t.Errorf("%q = %q", line, got)
		}
	}
}

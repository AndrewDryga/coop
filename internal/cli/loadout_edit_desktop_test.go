package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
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
	server := func(form any) func([]string) (int, error) {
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
	if code, out := run(server(desktopSSHForm{Digest: now.Projects[0].Digest, Host: &host}), "save"); code != 0 {
		t.Fatalf("add a server = %d, %s", code, out)
	}
	if now = page(); len(now.Projects[0].SSH) != 1 || now.Projects[0].SSH[0].Host != "web.example.com" || now.Projects[0].SSH[0].Approved {
		t.Fatalf("ssh = %+v", now.Projects[0].SSH)
	}
	if code, out := run(server(desktopSSHForm{Host: &host}), "test"); code != 1 || !strings.Contains(out, "Choose a key first") {
		t.Fatalf("test with no key = %d, %s", code, out)
	}
	if code, out := run(server(desktopSSHForm{Digest: now.Projects[0].Digest, Was: "web.example.com:2222"}), "save"); code != 0 {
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

// A server is tried before anything lists it, and never when known_hosts names another one.
func TestDesktopSSHTestRefusesAnotherServer(t *testing.T) {
	key := func() ssh.PublicKey {
		public, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		out, err := ssh.NewPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	theirs, known := key(), key()
	servers := fakeSSHServers(t, "web.example.com "+string(ssh.MarshalAuthorizedKey(known)))
	servers.keys["web.example.com:22"] = []ssh.PublicKey{theirs}
	servers.keys["new.example.com:22"] = []ssh.PublicKey{theirs}
	t.Setenv("SSH_AUTH_SOCK", "")
	host := project.SSHHost{Host: "web.example.com", Port: 22, User: "deploy", Key: ssh.FingerprintSHA256(key())}
	if err := testSSH(t.Context(), host); err == nil || !strings.Contains(err.Error(), "known_hosts") {
		t.Errorf("another server's identity: %v", err)
	}
	host.Host = "new.example.com"
	if err := testSSH(t.Context(), host); !errors.Is(err, sshagent.ErrNoAgent) {
		t.Errorf("a new server goes on to the sign-in: %v", err)
	}
	host.HostKey = ssh.FingerprintSHA256(known)
	if err := testSSH(t.Context(), host); err == nil || !strings.Contains(err.Error(), "did not offer") {
		t.Errorf("not the identity the file names: %v", err)
	}
}

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestExtractSSHFlags(t *testing.T) {
	hosts, rest, err := extractSSHFlags("coop claude", []string{"--ssh", "GitHub.com", "--continue", "--ssh=deploy.example.com:2222", "--ssh", "github.com:22", "--", "--ssh", "x"})
	if err != nil {
		t.Fatal(err)
	}
	want := []project.SSHHost{{Host: "github.com", Port: 22}, {Host: "deploy.example.com", Port: 2222}}
	if !slices.Equal(hosts, want) || !slices.Equal(rest, []string{"--continue", "--", "--ssh", "x"}) {
		t.Fatalf("hosts = %+v, rest = %q", hosts, rest)
	}
	for value, cause := range map[string]string{
		"*.example.com":    "is not one exact name",
		"10.0.0.5":         "is an address",
		"a_b":              "is not a valid host name",
		"github.com:0":     "is not a TCP port",
		"github.com:22x":   "is not a TCP port",
		"github.com:65536": "is not a TCP port",
	} {
		_, _, err := extractSSHFlags("coop run", []string{"--ssh", value})
		var usage *ui.UsageError
		if !errors.As(err, &usage) || !strings.Contains(usage.Headline, `Invalid value "`+value+`" for "--ssh" in "coop run"`) || !strings.Contains(usage.Cause, cause) {
			t.Errorf("--ssh %s: %v, want cause %q", value, err, cause)
		}
	}
	if _, _, err := extractSSHFlags("coop run", []string{"--ssh"}); err == nil || !strings.Contains(err.Error(), `Missing value for "--ssh"`) {
		t.Fatalf("missing value: %v", err)
	}
	var many []string
	for i := range maxOneRunSSH + 1 {
		many = append(many, "--ssh", fmt.Sprintf("h%d.example.com", i))
	}
	if _, _, err := extractSSHFlags("coop run", many); err == nil || !strings.Contains(err.Error(), "at most 16 SSH hosts") {
		t.Fatalf("17 hosts: %v", err)
	}
}

// --ssh with --egress offline is refused as the combination; coop run reads --ssh's value as an
// option's, so the command starts after it.
func TestSSHFlagWithTheLaunchOptions(t *testing.T) {
	offline := egress.None
	a := &app{argv: []string{"claude"}, network: networkFlags{Mode: &offline}}
	_, err := a.takeSSHFlags([]string{"--ssh", "github.com"})
	var usage *ui.UsageError
	if !errors.As(err, &usage) || usage.Headline != `Cannot combine "--egress offline" and "--ssh" in "coop claude"` ||
		usage.Cause != "--ssh needs network access. Use --egress filtered or open, or leave out --ssh." {
		t.Fatalf("offline --ssh = %v", err)
	}
	if got := runCommandStart([]string{"--ssh", "github.com", "git", "push"}); got != 2 {
		t.Fatalf("command starts at %d", got)
	}
	apple := &app{rt: runtime.Runtime{Name: "/usr/local/bin/container"}, ssh: []project.SSHHost{{Host: "github.com", Port: 22}}}
	if err := apple.refuseSSHRuntime(); err == nil || !strings.Contains(err.Error(), "--ssh needs Docker; container cannot run Coop's SSH agent helper") ||
		!strings.Contains(err.Error(), "Set COOP_RUNTIME=docker, or leave out --ssh.") {
		t.Fatalf("apple runtime: %v", err)
	}
	apple.ssh = nil
	if err := apple.refuseSSHRuntime(); err != nil {
		t.Fatalf("no --ssh on apple: %v", err)
	}
}

// oneRunFlow is one --ssh question: fake agent keys, a counted fake scan, a known_hosts file and a
// scripted answer.
type oneRunFlow struct {
	scans  int
	asked  []string
	answer bool
	keys   []sshagent.AgentKey
	server []ssh.PublicKey
	known  string
}

func (f *oneRunFlow) run(t *testing.T, terminal bool) ([]networkstate.SSHGrant, string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(f.known), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	grants, err := oneRunSSH{
		keys: func() ([]sshagent.AgentKey, error) { return f.keys, nil },
		scan: func(context.Context, string, int) ([]ssh.PublicKey, error) {
			f.scans++
			return f.server, nil
		},
		known: func() (*sshagent.KnownHosts, error) { return sshagent.OpenKnownHosts(path) },
		ask:   func(q string) bool { f.asked = append(f.asked, q); return f.answer },
	}.approve(t.Context(), &out, ui.Palette{}, "Claude Code", terminal, []project.SSHHost{{Host: "github.com", Port: 22}})
	return grants, out.String(), err
}

func TestOneRunSSHAsksAfterShowingTheKeys(t *testing.T) {
	matching, unknown := newHostKey(t), newHostKey(t)
	for name, c := range map[string]struct {
		server ssh.PublicKey
		known  string
		shown  string
	}{
		"in known_hosts": {matching, knownhosts.Line([]string{"github.com"}, matching) + "\n", "✓ match your ~/.ssh/known_hosts"},
		"first use":      {unknown, "", "New to your ~/.ssh/known_hosts"},
	} {
		f := &oneRunFlow{answer: true, keys: []sshagent.AgentKey{testSSHKeyA}, server: []ssh.PublicKey{c.server}, known: c.known}
		grants, out, err := f.run(t, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(grants) != 1 || !slices.Equal(grants[0].HostKeys, []string{networkstate.HostKeyLine(c.server)}) ||
			grants[0].UseKey != testSSHKeyA.Fingerprint || grants[0].User != "" || grants[0].Always {
			t.Fatalf("%s: grants = %+v", name, grants)
		}
		for _, line := range []string{"SSH HOST KEYS", "github.com:22", c.shown, "    ED25519  " + ssh.FingerprintSHA256(c.server) + "\n",
			"key  ED25519 " + testSSHKeyA.Fingerprint + "  andrew@mac, as any user", "A sign-in opens a whole session"} {
			if !strings.Contains(out, line) {
				t.Fatalf("%s: output lacks %q:\n%s", name, line, out)
			}
		}
		if !slices.Equal(f.asked, []string{"Allow SSH sign-ins to github.com for this run?"}) || f.scans != 1 {
			t.Fatalf("%s: asked %q after %d scans", name, f.asked, f.scans)
		}
	}
}

// The policy fingerprint does not cover box.ssh, so an approval that changes only the SSH grants
// moves an editor session to a new box, as a secrets-only one does.
func TestACPRefreshMovesToNewSSHGrantsUnderTheSamePolicy(t *testing.T) {
	h := newRefreshHarness(t)
	startup := h.r.current()
	h.admit = func() (*box.CapturedEgress, error) {
		return &box.CapturedEgress{Fingerprint: startup.Fingerprint, Secrets: startup.Secrets, SSH: "new-ssh-grants"}, nil
	}
	h.generation++
	h.r.check()
	if current := h.r.current(); h.admits != 1 || current == startup || current.SSH != "new-ssh-grants" || h.drains != 1 {
		t.Fatalf("an SSH-only approval left the session on its old capture: admits=%d ssh=%q drains=%d", h.admits, current.SSH, h.drains)
	}
}

func TestOneRunSSHRefusals(t *testing.T) {
	differs := newHostKey(t)
	for name, c := range map[string]struct {
		flow     oneRunFlow
		terminal bool
		headline string
		cause    string
		exit     int
		scanned  bool
	}{
		"no terminal": {oneRunFlow{answer: true, keys: []sshagent.AgentKey{testSSHKeyA}}, false,
			"Claude Code cannot start because --ssh github.com needs your answer in a terminal",
			"Run it in a terminal, or list the host under box.ssh in .agent/project.yaml and run coop approve.", 2, false},
		"several keys": {oneRunFlow{answer: true, keys: []sshagent.AgentKey{testSSHKeyA, testSSHKeyB}}, true,
			"--ssh github.com has no key to use",
			"--ssh github.com names no key, and your SSH agent holds 2 keys. To choose one, list the host under box.ssh with key:, then run coop approve:", 2, false},
		"no keys": {oneRunFlow{answer: true}, true, "--ssh github.com has no key to use",
			"--ssh github.com names no key, and your SSH agent holds no keys. Add one with ssh-add, or list the host under box.ssh with key:, then run coop approve.", 2, false},
		"answered no": {oneRunFlow{keys: []sshagent.AgentKey{testSSHKeyA}, server: []ssh.PublicKey{newHostKey(t)}}, true,
			"Stopped: SSH to github.com was not allowed.", "", 1, true},
		"only a key that differs from known_hosts": {oneRunFlow{answer: true, keys: []sshagent.AgentKey{testSSHKeyA}, server: []ssh.PublicKey{differs},
			known: knownhosts.Line([]string{"github.com"}, newHostKey(t)) + "\n"}, true,
			"Stopped: SSH to github.com was not allowed.", "offered no host key Coop can pin for one run", 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := c.flow
			grants, _, err := f.run(t, c.terminal)
			var usage *ui.UsageError
			if grants != nil || !errors.As(err, &usage) || !strings.Contains(usage.Headline, c.headline) || !strings.Contains(usage.Cause, c.cause) || refusalExit(err) != c.exit {
				t.Fatalf("approve = %+v, %v (exit %d); want %q / %q, exit %d", grants, err, refusalExit(err), c.headline, c.cause, c.exit)
			}
			if (f.scans != 0) != c.scanned {
				t.Fatalf("scanned %d times", f.scans)
			}
			if name != "answered no" && len(f.asked) != 0 {
				t.Fatalf("asked %q before a refusal", f.asked)
			}
		})
	}
}

package project

import (
	"strings"
	"testing"
)

const testFingerprint = "SHA256:+DiY3wvvV6TuJJhbpZisF/zLDA0zPMSvHdkr4UvCOqU"

func TestParseSSHCanonicalizesEntries(t *testing.T) {
	p, err := Parse([]byte(`box:
  ssh:
    - host: GitHub.com.
      key: ` + testFingerprint + `
    - host: deploy.example.com
      port: 2222
      user: deploy
      host_key: ` + testFingerprint + `
    - host: other.example.com
      port: 22
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []SSHHost{
		{Host: "github.com", Port: 22, Key: testFingerprint},
		{Host: "deploy.example.com", Port: 2222, User: "deploy", HostKey: testFingerprint},
		{Host: "other.example.com", Port: 22},
	}
	if len(p.Box.SSH) != len(want) {
		t.Fatalf("ssh = %+v", p.Box.SSH)
	}
	for i := range want {
		if p.Box.SSH[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i+1, p.Box.SSH[i], want[i])
		}
	}
}

func TestParseSSHRefusesWhatCoopCannotEnforce(t *testing.T) {
	entry := func(fields string) string { return "box:\n  ssh:\n    - " + fields + "\n" }
	many := "box:\n  ssh:\n"
	for i := range maxSSHHosts + 1 {
		many += "    - host: h" + strings.Repeat("x", i+1) + ".example.com\n"
	}
	for _, tc := range []struct{ body, want string }{
		{many, ".agent/project.yaml: box.ssh lists more than 16 hosts"},
		{entry("port: 22"), ".agent/project.yaml: box.ssh entry 1 names no host; add host:, such as github.com"},
		{entry(`host: "*.example.com"`), `.agent/project.yaml: box.ssh entry 1 host "*.example.com" is not one exact name; SSH access is pinned to one server's host key`},
		{entry("host: 10.0.0.5"), `.agent/project.yaml: box.ssh entry 1 host "10.0.0.5" is an address; use the server's host name`},
		{entry(`host: "::1"`), `.agent/project.yaml: box.ssh entry 1 host "::1" is an address; use the server's host name`},
		{entry(`host: "[2001:db8::1]"`), `.agent/project.yaml: box.ssh entry 1 host "[2001:db8::1]" is an address; use the server's host name`},
		{entry("host: a_b"), `.agent/project.yaml: box.ssh entry 1 host "a_b" is not a valid host name`},
		{entry("host: localhost"), `.agent/project.yaml: box.ssh entry 1 host "localhost" is not a valid host name`},
		{entry("host: github.com\n      port: 0"), ".agent/project.yaml: box.ssh entry 1 port 0 is not a TCP port; use 1 to 65535, or leave it out for 22"},
		{entry("host: github.com\n      port: 65536"), ".agent/project.yaml: box.ssh entry 1 port 65536 is not a TCP port; use 1 to 65535, or leave it out for 22"},
		{entry(`host: github.com` + "\n      " + `user: "a b"`), `.agent/project.yaml: box.ssh entry 1 user "a b" is not a user name; use the name you sign in as, such as git`},
		{entry(`host: github.com` + "\n      " + `user: ""`), `.agent/project.yaml: box.ssh entry 1 user "" is not a user name; use the name you sign in as, such as git`},
		{entry(`host: github.com` + "\n      " + `user: "a\u0007"`), `.agent/project.yaml: box.ssh entry 1 user "a\a" is not a user name`},
		{entry("host: github.com\n      user: " + strings.Repeat("u", 65)), "is not a user name"},
		{entry("host: github.com\n      key: abc"), `.agent/project.yaml: box.ssh entry 1 key "abc" is not a key fingerprint; use the SHA256:… form that ssh-add -l prints`},
		{entry("host: github.com\n      key: " + testFingerprint + "x"), "is not a key fingerprint"},
		{entry("host: github.com\n      host_key: abc"), `.agent/project.yaml: box.ssh entry 1 host_key "abc" is not a host key fingerprint; use the SHA256:… form that ssh-keygen -lf prints`},
		{entry(`host: github.com` + "\n      " + `host_key: "SHA256:` + strings.Repeat("-", 43) + `"`), "is not a host key fingerprint"},
		{entry("host: github.com\n      approve: always"), ".agent/project.yaml: box.ssh entry 1 approve: was removed; an approved host is always available to runs, so delete the line"},
		{"box:\n  ssh:\n    - host: ok.example.com\n    - host: github.com\n      approve: each\n", "box.ssh entry 2 approve: was removed"},
		{"box:\n  ssh:\n    - host: github.com\n    - host: GITHUB.com\n      port: 22\n", ".agent/project.yaml: box.ssh lists github.com:22 twice"},
		{entry("host: github.com\n      hostname: x"), `unknown setting "hostname"`},
		{"box:\n  ssh:\n    - host: ok.example.com\n    - host: a_b\n", `box.ssh entry 2 host "a_b"`},
	} {
		_, err := Parse([]byte(tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Parse(%q) = %v, want an error containing %q", tc.body, err, tc.want)
		}
	}
}

func TestParseSSHAllowsTheSameHostOnAnotherPort(t *testing.T) {
	if _, err := Parse([]byte("box:\n  ssh:\n    - host: github.com\n    - host: github.com\n      port: 443\n")); err != nil {
		t.Fatal(err)
	}
}

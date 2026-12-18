//go:build networkruntimee2e

package box

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
)

// sshRoutePrivateName is a public DNS name whose answer is a private address (sslip.io answers
// the address its name spells), the DNS-rebinding shape a filtered run must refuse.
const sshRoutePrivateName = "10-0-0-1.sslip.io"

// TestRestrictedNetworkSSHRoute is the filtered half of box.ssh on a real daemon: the qualified
// image pair, a real filtered run whose box's own OpenSSH uses the image's ProxyCommand, and a
// throwaway ssh-agent on the host. The approved host is github.com:22 with the host keys read from
// it now: the box reaches it only through the gateway's SSH route, the proxy signs the sign-in, and
// GitHub refuses the throwaway key — which proves the session reached the real server. An
// unapproved name and an approved name that resolves to a private address are refused by the
// gateway, recorded in the run's receipt, and explained by the real `coop net blocked`.
//
// No test seam reaches production: the server is public because it is GitHub's, and the private
// answer is the real DNS of a public name. The run goes through the private network preflight
// permit, which takes only the one-run hosts this test gives it, never a project's box.ssh.
func TestRestrictedNetworkSSHRoute(t *testing.T) {
	for _, tool := range []string{"ssh-agent", "ssh-add", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("the host needs %s: %v", tool, err)
		}
	}
	// Everything this run records lands in folders of its own: the network store (which `coop net
	// blocked` reads below), the SSH log beside it, and the run's configuration.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root, err := NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	build, cancelBuild := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancelBuild()
	docker, err := runtime.BindDocker(build, runtime.Runtime{Name: "docker"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	candidate, err := BuildNetworkCandidate(build, docker, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	clients := qualifiedClients(t, candidate)

	// The host agent: a throwaway on a short socket path, holding one throwaway key.
	state, err := os.MkdirTemp("/tmp", "coop-sshroute-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	agentSock := filepath.Join(state, "agent.sock")
	agentCmd := exec.Command("ssh-agent", "-D", "-a", agentSock)
	if err := agentCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agentCmd.Process.Kill(); _ = agentCmd.Wait() })
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(agentSock); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	keyPath := filepath.Join(state, "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "coop-ssh-route-test", "-f", keyPath).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}
	add := exec.Command("ssh-add", keyPath)
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+agentSock)
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("ssh-add: %v\n%s", err, out)
	}
	t.Setenv("SSH_AUTH_SOCK", agentSock) // the run's proxy asks the agent of the coop process
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	clientKey, _, _, _, err := ssh.ParseAuthorizedKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	useKey := ssh.FingerprintSHA256(clientKey)

	// The grants a person would approve: github.com with the keys it presents now, and the
	// private-answer name with a host key nothing will ever present.
	scanned, err := sshagent.ScanHostKeys(build, "github.com", 22)
	if err != nil {
		t.Fatalf("read github.com's host keys: %v", err)
	}
	var githubKeys []string
	for _, key := range scanned {
		githubKeys = append(githubKeys, networkstate.HostKeyLine(key))
	}
	unused, _, _ := ed25519.GenerateKey(rand.Reader)
	unusedKey, _ := ssh.NewPublicKey(unused)
	grants, err := networkstate.CanonicalSSH([]networkstate.SSHGrant{
		{Host: "github.com", Port: 22, UseKey: useKey, HostKeys: githubKeys},
		{Host: sshRoutePrivateName, Port: 22, UseKey: useKey, HostKeys: []string{networkstate.HostKeyLine(unusedKey)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	smoke, err := store.BeginQualification(candidate, clients)
	if err != nil {
		t.Fatal(err)
	}
	mode := egress.Filtered
	policy, err := store.Admit(repo, networkstate.Admission{InvocationMode: &mode, Operator: []egress.Input{{Origin: egress.Origin{Kind: "operator"},
		Rules: []egress.Rule{{To: egress.Destination{Domain: "example.com"}, Protocol: "tls", Ports: []int{443}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	// Each attempt prints its exit status and output; the run itself always succeeds, so a failed
	// expectation is reported below with everything the box saw.
	script := `attempt() { label=$1; shift; out=$(timeout 60 ssh -o BatchMode=yes -o ConnectTimeout=20 -T "$@" 2>&1); printf '== %s exit=%s\n%s\n' "$label" "$?" "$out"; }
attempt approved git@github.com
attempt unapproved git@gitlab.com
attempt private git@` + sshRoutePrivateName + `
attempt literal git@140.82.112.3
exit 0
`
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "filtered", Memory: "512m", Pids: "128", CPUs: "1", NoNewPrivileges: true, AutoUp: true}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	var registered networkstate.Execution
	var output bytes.Buffer
	spec := RunSpec{Repo: repo, Workdir: "/workspace", Batch: true, Quiet: true, Ctx: ctx, Stdout: &output, Stderr: &output,
		CapturedEgress: &CapturedEgress{Store: store, Project: repo, Fingerprint: policy.Fingerprint}, Cmd: []string{"sh", "-c", script},
		OneRunSSH: grants}
	code, runErr := runWithNetworkSmoke(cfg, runtime.Runtime{Name: "docker"}, spec, defaultCompositionArtifactOps(),
		&networkSmokeLaunch{authority: smoke, registered: func(r networkstate.Execution) { registered = r }})
	t.Logf("box output:\n%s", output.String())
	if runErr != nil || code != 0 {
		t.Fatalf("the run failed: %d %v", code, runErr)
	}
	attempts := map[string]string{}
	for _, part := range strings.Split(output.String(), "== ")[1:] {
		label, rest, _ := strings.Cut(part, " ")
		attempts[label] = rest
	}
	// GitHub answers the throwaway key with its own refusal: the session reached github.com through
	// the gateway, its pinned host key matched, and the agent proxy signed the sign-in.
	if got := attempts["approved"]; !strings.Contains(got, "Permission denied (publickey)") || strings.Contains(got, "coop: the gateway") {
		t.Errorf("ssh to the approved github.com did not reach GitHub:\n%s", got)
	}
	for _, label := range []string{"unapproved", "private"} {
		if got := attempts[label]; !strings.Contains(got, "exit=255") || !strings.Contains(got, "coop: the gateway refused or could not reach") {
			t.Errorf("the %s attempt was not refused by the gateway:\n%s", label, got)
		}
	}
	// coop net blocked takes only a name, so the box's proxy answers an address with the by-name line;
	// socat's CONNECT error carries the gateway's own refusal.
	if got := attempts["literal"]; !strings.Contains(got, "exit=255") || !strings.Contains(got, "CONNECT 140.82.112.3:22: coop: SSH hosts are reached by name") ||
		!strings.Contains(got, "coop: SSH hosts are reached by name, as listed under box.ssh.") {
		t.Errorf("the literal attempt was not refused by the gateway:\n%s", got)
	}

	record, err := store.Execution(registered.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Receipt == nil || record.Receipt.Finality != "final" {
		t.Fatal("the run sealed no final receipt")
	}
	snapshot := record.Receipt.Snapshot
	if !slices.ContainsFunc(snapshot.Connections, func(c networkview.Connection) bool {
		return c.Name == "github.com" && c.Transport == "ssh" && c.NameSource == "connect" && strings.HasSuffix(c.Peer, ":22") &&
			c.RuleID == "ssh:github.com:22" && c.SentBytes != nil && *c.SentBytes > 0 && c.ReceivedBytes != nil && *c.ReceivedBytes > 0
	}) {
		t.Errorf("no metered SSH connection to github.com:22: %+v", snapshot.Connections)
	}
	for _, want := range []struct{ name, reason string }{
		{"gitlab.com", "ssh_host_unapproved"}, {sshRoutePrivateName, "ssh_address_not_public"}, {"", "ssh_address_literal"},
	} {
		if !slices.ContainsFunc(snapshot.Denials, func(d networkview.Denial) bool {
			return d.Source == "guard" && d.Kind == "ssh_denied" && d.Name == want.name && d.Reason == want.reason && d.Port != nil && *d.Port == 22
		}) {
			t.Errorf("the receipt has no %s refusal for %q: %+v", want.reason, want.name, snapshot.Denials)
		}
	}
	for _, resource := range record.Resources {
		if resource.State != "gone" {
			t.Errorf("resource cleanup pending: %s", resource.Role)
		}
	}

	// The run's SSH log: the proxy bound the session to github.com's pinned host key, which proves
	// the server holding that key signed this very key exchange. GitHub refuses the throwaway key
	// before it asks for a signature, so nothing is signed.
	pinned := map[string]bool{}
	for _, key := range scanned {
		pinned[ssh.FingerprintSHA256(key)] = true
	}
	dir, err := SSHRunLogDir()
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(filepath.Join(dir, registered.ID+".jsonl"))
	if err != nil {
		t.Fatalf("the run's SSH log: %v", err)
	}
	defer file.Close()
	bound := false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var line sshagent.LogLine
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("log line %q: %v", scanner.Text(), err)
		}
		t.Logf("ssh log: %s", scanner.Text())
		switch {
		case line.Kind == "bind" && line.Allowed && line.Host == "github.com" && line.Port == 22 && pinned[line.HostKey]:
			bound = true
		case line.Kind == "sign" && line.Allowed:
			t.Errorf("the proxy signed something GitHub never asked for: %s", scanner.Text())
		}
	}
	if !bound {
		t.Error("the run's SSH log has no session bound to github.com's pinned host key")
	}

	// The real `coop net blocked`, reading this run's store, names each refusal's cause; the
	// unapproved host's fix is a box.ssh entry, never a network rule.
	binary := filepath.Join(t.TempDir(), "coop")
	if out, err := exec.Command("go", "build", "-o", binary, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build coop: %v\n%s", err, out)
	}
	blocked := func(host string) string {
		cmd := exec.Command(binary, "net", "blocked", host, "--run", registered.ID)
		cmd.Dir, cmd.Env = repo, append(os.Environ(), "NO_COLOR=1", "COOP_NO_UPDATE_CHECK=1")
		out, _ := cmd.CombinedOutput()
		t.Logf("$ coop net blocked %s\n%s", host, out)
		return string(out)
	}
	if out := blocked("gitlab.com"); !strings.Contains(out, "co:op refused SSH to this host because box.ssh does not list it.") ||
		!strings.Contains(out, "Add this host under box.ssh in .agent/project.yaml:\n\n  - host: gitlab.com\n") || strings.Contains(out, "egress_rules") {
		t.Errorf("coop net blocked gitlab.com:\n%s", out)
	}
	if out := blocked(sshRoutePrivateName); !strings.Contains(out, "resolves to a private or protected address") || strings.Contains(out, "box.ssh in .agent/project.yaml") {
		t.Errorf("coop net blocked %s:\n%s", sshRoutePrivateName, out)
	}
}

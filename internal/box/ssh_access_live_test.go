//go:build boxruntimee2e

package box

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
)

// TestSSHAccessLiveWithARealAgentAndServer is box.ssh end to end on a real runtime: a throwaway
// ssh-agent on the host holding two keys, a scratch sshd built from the box image's Debian base
// with a host key made for this test, and a container standing in for the box — the box image's
// base with its openssh-client, mounted and configured exactly as a launch mounts a box
// (sshAccess.boxArgs) — whose real OpenSSH client signs in through the run's helper and proxy.
// The proxy refuses ssh-add -D, a forwarded agent (ssh -A), arbitrary-data signing, an impostor
// server behind the approved name and an unapproved host, and every decision is in the run's log.
// `make ssh-access-e2e` runs only this test, so a missing runtime fails it.
func TestSSHAccessLiveWithARealAgentAndServer(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatalf("no runtime: %v", err)
	}
	if !rt.SupportsRunLimits() {
		t.Fatalf("SSH access needs Docker, not %s", rt.Name)
	}
	for _, tool := range []string{"ssh-agent", "ssh-add", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("the host needs %s: %v", tool, err)
		}
	}
	// Canceled by a cleanup, not a defer: the cleanups that remove this test's containers run after
	// the function returns, and need the context alive.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	cfg := &config.Config{ConfigDir: t.TempDir()}
	gateway, err := ensureOpenBrokerImage(ctx, cfg, rt, func() { t.Log("building the gateway image") })
	if err != nil {
		t.Fatalf("gateway image: %v", err)
	}
	nonce := randid.Hex(6)
	docker := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, rt.Name, args...).CombinedOutput()
		return string(out), err
	}
	build := func(tag, dockerfile string) {
		cmd := exec.CommandContext(ctx, rt.Name, "build", "-q", "-t", tag, "-")
		cmd.Stdin = strings.NewReader(dockerfile)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", tag, err, out)
		}
		t.Cleanup(func() { _, _ = docker("image", "rm", tag) })
	}
	clientImage, serverImage := "coop-sshtest-box:"+nonce, "coop-sshtest-sshd:"+nonce
	build(clientImage, "FROM "+pinnedNodeImage+"\nRUN apt-get update && apt-get install -y --no-install-recommends openssh-client && rm -rf /var/lib/apt/lists/*\n")
	build(serverImage, "FROM "+pinnedNodeImage+"\nRUN apt-get update && apt-get install -y --no-install-recommends openssh-server && rm -rf /var/lib/apt/lists/* "+
		"&& rm -f /etc/ssh/ssh_host_* && mkdir -p /run/sshd && useradd -m -s /bin/sh test && usermod -p '*' test\n")

	// The host side: a throwaway agent on a short socket path, holding the approved key and another.
	dir, err := os.MkdirTemp("/tmp", "coop-sshlive-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	agentSock := filepath.Join(dir, "agent.sock")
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
	hostSSHAdd := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "ssh-add", args...)
		cmd.Env = append(os.Environ(), "SSH_AUTH_SOCK="+agentSock)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	var approvedKey, approvedPub string
	for _, name := range []string{"approved", "other"} {
		path := filepath.Join(dir, name)
		if out, err := exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "coop-test-"+name, "-f", path).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v\n%s", err, out)
		}
		if out, err := hostSSHAdd(path); err != nil {
			t.Fatalf("ssh-add: %v\n%s", err, out)
		}
		if name == "approved" {
			data, _ := os.ReadFile(path + ".pub")
			approvedPub = strings.TrimSpace(string(data))
			key, _, _, _, err := ssh.ParseAuthorizedKey(data)
			if err != nil {
				t.Fatal(err)
			}
			approvedKey = ssh.FingerprintSHA256(key)
		}
	}

	// The servers: the approved one, and an impostor with its own host key that also answers to an
	// unapproved name. Both accept the approved client key.
	network := "coop-sshtest-" + nonce
	if out, err := docker("network", "create", network); err != nil {
		t.Fatalf("network: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = docker("network", "rm", network) })
	startServer := func(name string, aliases ...string) string {
		keys := filepath.Join(dir, name)
		if err := os.MkdirAll(keys, 0o755); err != nil {
			t.Fatal(err)
		}
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(private, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keys, "host"), pem.EncodeToMemory(block), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keys, "authorized_keys"), []byte(approvedPub+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		container := "coop-sshtest-" + name + "-" + nonce
		args := []string{"run", "-d", "--rm", "--name", container, "--network", network}
		for _, alias := range aliases {
			args = append(args, "--network-alias", alias)
		}
		args = append(args, "-v", keys+":/keys:ro", serverImage, "sh", "-c",
			"install -m 600 /keys/host /etc/ssh/ssh_host_ed25519_key && install -d -m 700 -o test -g test /home/test/.ssh && "+
				"install -m 600 -o test -g test /keys/authorized_keys /home/test/.ssh/authorized_keys && "+
				"exec /usr/sbin/sshd -D -e -p 2222 -h /etc/ssh/ssh_host_ed25519_key")
		if out, err := docker(args...); err != nil {
			t.Fatalf("start %s: %v\n%s", container, err, out)
		}
		t.Cleanup(func() {
			if t.Failed() {
				logs, _ := docker("logs", container)
				t.Logf("%s logs:\n%s", container, logs)
			}
			_, _ = docker("rm", "-f", container)
		})
		signer, _ := ssh.NewSignerFromKey(private)
		return networkstate.HostKeyLine(signer.PublicKey())
	}
	approvedHostKey := startServer("sshd", "sshd.coop.test")
	startServer("impostor", "impostor.coop.test", "unapproved.coop.test")
	impostorIP, err := docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", "coop-sshtest-impostor-"+nonce)
	if impostorIP = strings.TrimSpace(impostorIP); err != nil || impostorIP == "" {
		t.Fatalf("impostor address: %q, %v", impostorIP, err)
	}

	// The run: approved grant, generated files, helper, proxy and log, as a launch makes them.
	access := &sshAccess{volume: NewSSHChannelVolume(), upstream: agentSock,
		grants: []networkstate.SSHGrant{{Host: "sshd.coop.test", Port: 2222, UseKey: approvedKey, HostKeys: []string{approvedHostKey}}}}
	artifacts := defaultCompositionArtifactOps()
	artifacts.parent = t.TempDir()
	if _, err := access.writeFiles(artifacts); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(t.TempDir(), "ssh-runs")
	t.Cleanup(func() { _, _ = docker("volume", "rm", "-f", access.volume) })
	channel, runLog, err := access.startLogged(ctx, rt, gateway, "", "", logDir, t.TempDir(), "", "/work/app")
	if err != nil {
		t.Fatalf("start SSH access: %v", err)
	}
	t.Cleanup(func() { _ = channel.close(); _ = runLog.Close() })

	// box runs one shell command in a fresh stand-in box as the image's unprivileged user.
	box := func(script string, extra ...string) (string, bool) {
		t.Helper()
		args := append([]string{"run", "--rm", "--name", "coop-sshtest-box-" + randid.Hex(4), "--network", network, "--user", "node"}, extra...)
		args = append(args, access.boxArgs()...)
		args = append(args, clientImage, "sh", "-c", script)
		out, err := docker(args...)
		t.Logf("box $ %s\n%s", script, out)
		return out, err == nil
	}
	const target = "ssh -o BatchMode=yes -o ConnectTimeout=20 -p 2222"
	workaround := target + " -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o GlobalKnownHostsFile=/dev/null"

	if out, _ := box("ssh -V"); !strings.Contains(out, "OpenSSH_9.2") {
		t.Fatalf("the box image's base ships %q; box.ssh needs OpenSSH 8.9 or newer", out)
	}
	if out, ok := box("ssh-add -l"); !ok || strings.Count(out, "SHA256:") != 1 || !strings.Contains(out, approvedKey+" coop: sshd.coop.test") {
		t.Fatalf("the box lists\n%s\nwant only %s", out, approvedKey)
	}
	if out, ok := box(target + " test@sshd.coop.test 'echo signed-in-as-$(whoami)'"); !ok || !strings.Contains(out, "signed-in-as-test") {
		t.Fatalf("ssh to the approved host failed:\n%s", out)
	}
	if out, ok := box("ssh-add -D"); ok {
		t.Fatalf("ssh-add -D succeeded:\n%s", out)
	}
	if out, err := hostSSHAdd("-l"); err != nil || strings.Count(out, "SHA256:") != 2 {
		t.Fatalf("the host agent after the box's ssh-add -D:\n%s (%v)", out, err)
	}
	// Agent forwarding: the session works, and on the far side the forwarded agent signs nothing.
	if out, ok := box(target + " -A test@sshd.coop.test 'ssh-add -l; echo far-side-exit=$?'"); !ok || strings.Contains(out, approvedKey) || !strings.Contains(out, "far-side-exit=1") {
		t.Fatalf("ssh -A gave the far side the agent:\n%s", out)
	}
	if out, ok := box("ssh-add -L > /tmp/k.pub && echo data | ssh-keygen -Y sign -n file -f /tmp/k.pub"); ok || strings.Contains(out, "BEGIN SSH SIGNATURE") {
		t.Fatalf("the box signed arbitrary data:\n%s", out)
	}
	// An impostor behind the approved name (a DNS or /etc/hosts trick): OpenSSH stops at the pinned
	// known_hosts, and a box that works around the file is refused by the proxy instead.
	behindTheName := "--add-host=sshd.coop.test:" + impostorIP
	if out, ok := box(target+" test@sshd.coop.test true", behindTheName); ok || !strings.Contains(out, "REMOTE HOST IDENTIFICATION HAS CHANGED") {
		t.Fatalf("an impostor behind the approved name was not stopped by known_hosts:\n%s", out)
	}
	for _, host := range []string{"sshd.coop.test", "unapproved.coop.test"} {
		if out, ok := box(workaround+" test@"+host+" true", behindTheName); ok || !strings.Contains(out, "Permission denied (publickey") {
			t.Fatalf("a box working around known_hosts signed in to %s:\n%s", host, out)
		}
	}

	if err := channel.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := runLog.Close(); err != nil {
		t.Fatal(err)
	}
	if out, _ := docker("volume", "ls", "-q", "--filter", "name=^"+access.volume+"$"); strings.TrimSpace(out) != "" {
		t.Fatalf("the SSH volume outlived the run: %q", out)
	}
	if out, _ := docker("ps", "-aq", "--filter", "name=^"+access.volume+"$"); strings.TrimSpace(out) != "" {
		t.Fatalf("the SSH helper outlived the run: %q", out)
	}

	entries, err := os.ReadDir(logDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("log folder: %v, %v", entries, err)
	}
	file, err := os.Open(filepath.Join(logDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	seen := map[string]bool{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var line sshagent.LogLine
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("log line %q: %v", scanner.Text(), err)
		}
		t.Logf("log: %s", scanner.Text())
		switch {
		case line.Kind == "sign" && line.Allowed && line.Host == "sshd.coop.test" && line.User == "test" && line.Key == approvedKey:
			seen["allowed sign"] = true
		case line.Kind == "request" && line.Reason == sshagent.ReasonChangeRefused && line.Request == "remove_all_identities":
			seen["ssh-add -D"] = true
		// OpenSSH binds a forwarded connection to the first hop's session, which the first bind already
		// used: replay refuses it before the forwarding rule would.
		case line.Kind == "bind" && (line.Reason == sshagent.ReasonForwardingRefused || line.Reason == sshagent.ReasonBindReplayed):
			seen["ssh -A"] = true
		case line.Kind == "sign" && (line.Reason == sshagent.ReasonSignUnbound || line.Reason == sshagent.ReasonSignNotUserAuth):
			seen["arbitrary data"] = true
		case line.Kind == "bind" && line.Reason == sshagent.ReasonHostKeyUnknown:
			seen["unpinned server"] = true
		}
	}
	for _, want := range []string{"allowed sign", "ssh-add -D", "ssh -A", "arbitrary data", "unpinned server"} {
		if !seen[want] {
			t.Errorf("the run's log does not record %s", want)
		}
	}
}

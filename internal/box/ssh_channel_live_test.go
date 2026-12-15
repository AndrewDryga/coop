//go:build boxruntimee2e

package box

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// TestSSHChannelLiveInARealContainer is the real proof of the SSH channel's transport: the helper
// runs from the gateway image on a real runtime, and an agent client in another container — as an
// unprivileged user and as root, the volume mounted read-only the way a box mounts it — lists
// through the socket exactly the one key the run's proxy allows from an in-test keyring holding
// two, cannot empty the agent, and cannot replace the socket. A container without the volume
// finds no socket, another run's socket serves only that run's proxy, and once the channel closes
// its helper and volume are gone. `make ssh-channel-e2e` runs only this test, so a missing runtime fails it.
func TestSSHChannelLiveInARealContainer(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatalf("no runtime: %v", err)
	}
	if rt.AppleReady() {
		testSSHChannelApple(t, rt)
		return
	}
	if !rt.SupportsRunLimits() {
		t.Fatalf("the SSH channel needs Docker, not %s", rt.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cfg := &config.Config{ConfigDir: t.TempDir()}
	image, err := ensureOpenBrokerImage(ctx, cfg, rt, func() { t.Log("building the gateway image") })
	if err != nil {
		t.Fatalf("gateway image: %v", err)
	}
	client := buildSSHAgentClient(t, rt)

	proxy, allowed, keyring, _ := sshTestProxy(t)
	volume := NewSSHChannelVolume()
	t.Cleanup(func() { _ = rt.Silent("volume", "rm", "-f", volume) })
	channel, err := startSSHChannel(ctx, rt, image, volume, "", "", proxy)
	if err != nil {
		t.Fatalf("startSSHChannel: %v", err)
	}
	t.Cleanup(func() { _ = channel.close() })

	otherProxy, otherAllowed, _, _ := sshTestProxy(t)
	otherVolume := NewSSHChannelVolume()
	t.Cleanup(func() { _ = rt.Silent("volume", "rm", "-f", otherVolume) })
	other, err := startSSHChannel(ctx, rt, image, otherVolume, "", "", otherProxy)
	if err != nil {
		t.Fatalf("startSSHChannel (other run): %v", err)
	}
	t.Cleanup(func() { _ = other.close() })

	// An agent user, and root, whose write access to the volume only the read-only mount stops.
	for _, user := range []string{"1000:1000", "0:0"} {
		got := runSSHAgentClient(t, ctx, rt, image, client, volume, user)
		if want := "KEY " + allowed + " coop: github.com\n"; !strings.HasPrefix(got, want) || strings.Count(got, "KEY ") != 1 {
			t.Fatalf("the box (user %s) listed\n%s\nwant only %q", user, got, want)
		}
		for _, want := range []string{"REMOVEALL refused", "UNLINK refused"} {
			if !strings.Contains(got, want) {
				t.Fatalf("the box output (user %s) lacks %q:\n%s", user, want, got)
			}
		}
	}
	if held, _ := keyring.List(); len(held) != 2 {
		t.Fatalf("the host agent holds %d keys after the box's remove-all, want 2", len(held))
	}
	if got := runSSHAgentClient(t, ctx, rt, image, client, otherVolume, "1000:1000"); !strings.Contains(got, "KEY "+otherAllowed) || strings.Contains(got, allowed) {
		t.Fatalf("another run's socket served\n%s", got)
	}
	if got := runSSHAgentClient(t, ctx, rt, image, client, "", "1000:1000"); !strings.HasPrefix(got, "NOCONNECT") {
		t.Fatalf("a container without the volume reached an agent:\n%s", got)
	}

	if err := channel.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	var out strings.Builder
	if code, err := rt.Run(nil, &out, &out, "ps", "-a", "--quiet", "--filter", "name=^"+volume+"$"); err != nil || code != 0 || strings.TrimSpace(out.String()) != "" {
		t.Fatalf("the helper outlived the run: %q (%d, %v)", out.String(), code, err)
	}
	if rt.Silent("volume", "inspect", volume) {
		t.Fatal("the channel volume outlived the run")
	}
}

// buildSSHAgentClient builds the box-side agent client for the runtime's platform.
func buildSSHAgentClient(t *testing.T, rt runtime.Runtime) string {
	t.Helper()
	platform, _, err := rt.BuildPlatform()
	if err != nil {
		t.Fatal(err)
	}
	_, arch, _ := strings.Cut(platform, "/")
	dir := t.TempDir()
	cmd := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, "sshagentclient"), "./testdata/sshagentclient")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the agent client: %v\n%s", err, output)
	}
	return dir
}

// runSSHAgentClient runs the client in a fresh container as user with no network, mounting volume
// ("" for none) the way a box mounts it, and returns its output.
func runSSHAgentClient(t *testing.T, ctx context.Context, rt runtime.Runtime, image, clientDir, volume, user string) string {
	t.Helper()
	name := "coop-sshtest-" + randid.Hex(6)
	args := []string{"run", "--rm", "--name", name, "--network", "none", "--user", user,
		"--read-only", "-v", clientDir + ":/probe:ro"}
	if volume != "" {
		args = append(args, "-v", sshChannelMount(volume))
	}
	args = append(args, "--entrypoint", "/probe/sshagentclient", image, "/coop/ssh/agent.sock")
	var out, errOut strings.Builder
	if _, err := rt.RunInterruptible(ctx, nil, &out, &errOut, args...); err != nil {
		t.Fatalf("run the agent client: %v\n%s", err, errOut.String())
	}
	t.Logf("client (volume %q, user %s):\n%s%s", volume, user, out.String(), errOut.String())
	return out.String()
}

// Apple does not share a helper volume between VMs. Use the same Go
// agent client and the same in-memory keyrings through the actual box.
func testSSHChannelApple(t *testing.T, rt runtime.Runtime) {
	t.Helper()
	dir := buildSSHAgentClient(t, rt)
	image := appleBase()
	cfg := &config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", CPUs: "1", Pids: "128"}
	PrepareRuntimeState(t, rt, cfg)
	run := func(server SSHAgentServer) string {
		t.Helper()
		var out, stderr strings.Builder
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		code, err := Run(cfg, rt, RunSpec{Ctx: ctx, Repo: dir, Workdir: "/workspace", Image: image, SSHAgentProbe: server, Cmd: []string{"sh", "-c", "exec ./sshagentclient \"$SSH_AUTH_SOCK\""}, Quiet: true, Batch: true, Stdout: &out, Stderr: &stderr})
		if code != 0 && !(server == nil && code == 3) || err != nil {
			t.Fatalf("SSH client failed (%d): %v\n%s", code, err, stderr.String())
		}
		return out.String()
	}
	proxy, allowed, keys, _ := sshTestProxy(t)
	other, otherAllowed, _, _ := sshTestProxy(t)
	got := run(proxy)
	if !strings.HasPrefix(got, "KEY "+allowed+" coop: github.com\n") || strings.Count(got, "KEY ") != 1 || !strings.Contains(got, "REMOVEALL refused") || !strings.Contains(got, "UNLINK refused") {
		t.Fatalf("SSH agent channel: %s", got)
	}
	if held, _ := keys.List(); len(held) != 2 {
		t.Fatalf("agent retained %d keys", len(held))
	}
	if got := run(other); !strings.Contains(got, "KEY "+otherAllowed) || strings.Contains(got, allowed) {
		t.Fatalf("agent reused across runs: %s", got)
	}
	if got := run(nil); !strings.HasPrefix(got, "NOCONNECT") {
		t.Fatalf("unapproved agent available: %s", got)
	}
}

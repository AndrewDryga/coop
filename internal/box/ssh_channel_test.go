package box

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// The launches' agent proxy is what the channel serves.
var _ SSHAgentServer = (*sshagent.Proxy)(nil)

const sshRelaySocketEnv = "COOP_TEST_SSH_RELAY_SOCKET"

// TestSSHChannelHelperProcess is the fake runtime's helper container: the real relay, on a host
// socket instead of the volume. It runs only when the fake runtime starts it.
func TestSSHChannelHelperProcess(t *testing.T) {
	socket := os.Getenv(sshRelaySocketEnv)
	if socket == "" {
		t.Skip("run by the fake SSH channel runtime")
	}
	if err := networkgateway.RunSSHAgentRelay(context.Background(), socket, os.Stdin, os.Stdout); err != nil {
		os.Exit(1)
	}
	os.Exit(0) // before the test framework writes to the relay's stdout
}

// fakeSSHChannelRuntime is a runtime named docker (so every restriction applies) whose `run` is
// the real relay on sock. Every call is logged.
func fakeSSHChannelRuntime(t *testing.T, sock string) (runtime.Runtime, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "docker")
	body := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + log + "\n" +
		"case \"$1 $2\" in\n" +
		"  'volume create'|'volume rm') exit 0 ;;\n" +
		"  'run '*) " + sshRelaySocketEnv + "=" + sock + " exec " + os.Args[0] + " -test.run='^TestSSHChannelHelperProcess$' ;;\n" +
		"esac\n" +
		"echo \"fake runtime: unexpected $*\" >&2; exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: script}, log
}

type sshTestRecorder struct {
	mu     sync.Mutex
	events []sshagent.Event
}

func (r *sshTestRecorder) Record(ev sshagent.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

// sshTestProxy is a real agent proxy over an in-memory keyring holding two keys, of which the
// grant allows one. It returns the proxy, the allowed key's fingerprint and the keyring.
func sshTestProxy(t *testing.T) (*sshagent.Proxy, string, agent.Agent, *sshTestRecorder) {
	t.Helper()
	keyring := agent.NewKeyring()
	var allowed string
	for i, comment := range []string{"allowed", "other"} {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if err := keyring.Add(agent.AddedKey{PrivateKey: private, Comment: comment}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			signer, _ := ssh.NewSignerFromKey(private)
			allowed = ssh.FingerprintSHA256(signer.PublicKey())
		}
	}
	hostPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, _ := ssh.NewPublicKey(hostPub)
	recorder := &sshTestRecorder{}
	proxy, err := sshagent.New([]sshagent.Grant{{Host: "github.com", Port: 22, UseKey: allowed,
		HostKeys: []string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey)))}}},
		func() (io.ReadWriteCloser, error) {
			box, host := net.Pipe()
			go func() { _ = agent.ServeAgent(keyring, host); _ = host.Close() }()
			return box, nil
		}, nil, recorder)
	if err != nil {
		t.Fatal(err)
	}
	return proxy, allowed, keyring, recorder
}

// The whole host side with the real relay: the helper's run line carries every restriction, the
// box's agent client lists only the approved key through the socket, cannot empty the agent, and
// after close the socket is gone and the volume removed.
func TestSSHChannelServesTheAgentAndTearsDown(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "coop-sshchan-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "agent.sock")
	rt, log := fakeSSHChannelRuntime(t, sock)
	proxy, allowed, keyring, recorder := sshTestProxy(t)
	volume := NewSSHChannelVolume()
	channel, err := startSSHChannel(context.Background(), rt, "coop-network:test", volume, "run-1", "owner-1", proxy)
	if err != nil {
		t.Fatalf("startSSHChannel: %v", err)
	}
	t.Cleanup(func() { _ = channel.close() })

	calls, _ := os.ReadFile(log)
	if !strings.Contains(string(calls), "volume create --label coop=ssh-channel --label coop.run=run-1 --label coop.host=owner-1 "+volume+"\n") {
		t.Fatalf("volume not created with its labels: %s", calls)
	}
	runLine := ""
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "run ") {
			runLine = line
		}
	}
	want := "run --rm -i --network none --user 0:0 --name " + volume + " --label coop=ssh-channel --label coop.run=run-1" +
		" --cap-drop ALL --security-opt no-new-privileges --read-only --memory 32m --pids-limit 16 -e GOMAXPROCS=2" +
		" -v " + volume + ":/coop/ssh --entrypoint /usr/local/bin/coop-net coop-network:test ssh-agent-relay /coop/ssh/agent.sock"
	if runLine != want {
		t.Fatalf("helper run line\n got %s\nwant %s", runLine, want)
	}

	conn, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	client := agent.NewClient(conn)
	keys, err := client.List()
	if err != nil || len(keys) != 1 || ssh.FingerprintSHA256(keys[0]) != allowed {
		t.Fatalf("listed %v (%v), want only %s", keys, err, allowed)
	}
	if err := client.RemoveAll(); err == nil {
		t.Fatal("the box emptied the agent")
	}
	if held, _ := keyring.List(); len(held) != 2 {
		t.Fatalf("the host agent holds %d keys after the box's remove-all, want 2", len(held))
	}
	recorder.mu.Lock()
	refused := slices.ContainsFunc(recorder.events, func(ev sshagent.Event) bool { return ev.Reason == sshagent.ReasonChangeRefused })
	recorder.mu.Unlock()
	if !refused {
		t.Fatal("the refused remove-all was not recorded")
	}

	if err := channel.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("the socket outlived the run: %v", err)
	}
	if _, err := net.DialTimeout("unix", sock, time.Second); err == nil {
		t.Fatal("the socket still accepts after the run")
	}
	calls, _ = os.ReadFile(log)
	if !strings.HasSuffix(strings.TrimSpace(string(calls)), "volume rm "+volume) {
		t.Fatalf("volume not removed last: %s", calls)
	}
}

// The channel refuses anything but Docker, a name it did not make, or no server, before it
// creates anything.
func TestSSHChannelRefusesBeforeCreatingAnything(t *testing.T) {
	proxy, _, _, _ := sshTestProxy(t)
	dockerRT, log := fakeSSHChannelRuntime(t, filepath.Join(t.TempDir(), "unused.sock"))
	apple := runtime.Runtime{Name: filepath.Join(filepath.Dir(dockerRT.Name), "container")}
	for name, start := range map[string]func() (*helperChannel, error){
		"apple runtime": func() (*helperChannel, error) {
			return startSSHChannel(t.Context(), apple, "img", NewSSHChannelVolume(), "", "", proxy)
		},
		"foreign volume": func() (*helperChannel, error) {
			return startSSHChannel(t.Context(), dockerRT, "img", "coop-tasks-0123456789abcdef", "", "", proxy)
		},
		"path volume": func() (*helperChannel, error) {
			return startSSHChannel(t.Context(), dockerRT, "img", "/var/run/docker.sock", "", "", proxy)
		},
		"no server": func() (*helperChannel, error) {
			return startSSHChannel(t.Context(), dockerRT, "img", NewSSHChannelVolume(), "", "", nil)
		},
	} {
		if c, err := start(); err == nil || c != nil {
			t.Errorf("%s: started (%v)", name, err)
		}
	}
	if calls, _ := os.ReadFile(log); len(calls) != 0 {
		t.Fatalf("a refused channel touched the runtime: %s", calls)
	}
}

func TestSSHChannelVolumeAndMount(t *testing.T) {
	a, b := NewSSHChannelVolume(), NewSSHChannelVolume()
	if a == b || !validSSHChannelVolume(a) || !strings.HasPrefix(a, "coop-ssh-") {
		t.Fatalf("volumes = %q %q", a, b)
	}
	if got := sshChannelMount(a); got != a+":/coop/ssh:ro" {
		t.Fatalf("mount = %q", got)
	}
	for _, name := range []string{"", "coop-ssh-", "coop-ssh-0123456789ABCDEF", "coop-ssh-0123456789abcde", "coop-ssh-../../etc/x", "coop-tasks-0123456789abcdef"} {
		if validSSHChannelVolume(name) {
			t.Errorf("validSSHChannelVolume(%q) = true", name)
		}
	}
}

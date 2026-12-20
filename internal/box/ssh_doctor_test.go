package box

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh/agent"
)

// coop doctor reads a project's box.ssh as a launch would: nothing when the file asks for none, the
// approved grants when they match, and pending when the file asks for something else. A file that
// only asks for more hosts is pending too, and launches still start with the approved ones.
func TestProjectSSHComparesTheFileWithItsApproval(t *testing.T) {
	l := newSSHLaunch(t, "open")
	if grants, pending, _, err := ProjectSSH(l.cfg, l.repo); grants != nil || pending || err != nil {
		t.Fatalf("no project file = %v, %t, %v", grants, pending, err)
	}
	writeCopyFixture(t, filepath.Join(l.repo, ".agent", "project.yaml"), sshProjectYAML)
	if grants, pending, runs, err := ProjectSSH(l.cfg, l.repo); grants != nil || !pending || runs || err != nil {
		t.Fatalf("never approved = %v, %t, %v", grants, pending, err)
	}
	approved := l.grant(t, project.SSHHost{Host: "github.com", Port: 22})
	l.approve(t, approved)
	grants, pending, _, err := ProjectSSH(l.cfg, l.repo)
	if err != nil || pending || len(grants) != 1 || !sameJSON(grants[0], approved) {
		t.Fatalf("approved = %v, %t, %v", grants, pending, err)
	}
	writeCopyFixture(t, filepath.Join(l.repo, ".agent", "project.yaml"), "box:\n  ssh:\n    - host: github.com\n      user: git\n")
	if grants, pending, runs, err := ProjectSSH(l.cfg, l.repo); !pending || runs || err != nil || len(grants) != 1 {
		t.Fatalf("edited after approval = %v, %t, %t, %v", grants, pending, runs, err)
	}
	writeCopyFixture(t, filepath.Join(l.repo, ".agent", "project.yaml"), "box:\n  ssh:\n    - host: github.com\n    - host: deploy.example.com\n")
	if grants, pending, runs, err := ProjectSSH(l.cfg, l.repo); !pending || !runs || err != nil || len(grants) != 1 {
		t.Fatalf("a host added after approval = %v, %t, %t, %v; want pending, with runs on the approved host", grants, pending, runs, err)
	}
}

// Doctor's own agent server takes the place of box.ssh's: the run gets the channel and nothing
// else (no grants, files or log), and only on Docker. box.ssh is not even read.
func TestSSHAgentProbeServesOnlyDoctorsAgent(t *testing.T) {
	l := newSSHLaunch(t, "open") // box.ssh asks for github.com, never approved
	keyring := agent.NewKeyring()
	proxy, err := sshagent.New([]sshagent.Grant{{Host: "doctor.coop.invalid", Port: 22, UseKey: sshKeyA.Fingerprint,
		HostKeys: []string{sshTestHostKey(t)}}}, func() (io.ReadWriteCloser, error) {
		mine, theirs := net.Pipe()
		go func() { _ = agent.ServeAgent(keyring, theirs); _ = theirs.Close() }()
		return mine, nil
	}, discardEvents{})
	if err != nil {
		t.Fatal(err)
	}
	access, err := l.attach(RunSpec{SSHAgentProbe: proxy})
	if err != nil || !access.active() || access.probe != proxy || len(access.grants) != 0 || access.filtered {
		t.Fatalf("attach = %+v, %v", access, err)
	}
	if files, err := access.writeFiles(compositionArtifactOps{}); files != nil || err != nil {
		t.Fatalf("doctor's run wrote SSH files: %v, %v", files, err)
	}
	if args := access.boxArgs(); len(args) != 4 || !strings.Contains(args[1], access.volume) {
		t.Fatalf("box args = %q; want the channel and SSH_AUTH_SOCK only", args)
	}

	sockDir, err := os.MkdirTemp("/tmp", "coop-sshprobe-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "agent.sock")
	rt, _ := fakeSSHChannelRuntime(t, sock)
	channel, log, err := access.start(t.Context(), rt, "img", "", "", "", l.repo)
	if err != nil || log != nil {
		t.Fatalf("start = %v, %v; want the channel and no log", log, err)
	}
	t.Cleanup(func() { _ = channel.close() })
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := agent.NewClient(conn).RemoveAll(); err == nil {
		t.Fatal("the probe's channel let the box empty the agent")
	}
	if dir, _ := SSHRunLogDir(); dirHasEntries(dir) {
		t.Fatal("doctor's run wrote an SSH log")
	}

	l.rt = runtime.Runtime{Name: "/usr/local/bin/container"}
	if _, err := l.attach(RunSpec{SSHAgentProbe: proxy}); err == nil || !strings.Contains(err.Error(), "isn't ready for SSH access") {
		t.Fatalf("Apple runtime = %v", err)
	}
}

type discardEvents struct{}

func (discardEvents) Record(sshagent.Event) {}

func dirHasEntries(dir string) bool {
	entries, _ := os.ReadDir(dir)
	return len(entries) != 0
}

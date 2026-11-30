package box

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// A run asks approve: always questions only when a person can answer them: an interactive run or
// an editor session says so (RunSpec.SSHQuestions). A loop does not, so it never writes a question,
// and its launch says those hosts refuse every sign-in.
func TestSSHQuestionsOnlyWhereSomeoneCanAnswer(t *testing.T) {
	always := project.SSHHost{Host: "deploy.example.com", Port: 22, Approve: "always"}
	l := newSSHLaunch(t, "open", always, project.SSHHost{Host: "github.com", Port: 22})
	l.approve(t, l.grant(t, l.project.Box.SSH[0]), l.grant(t, l.project.Box.SSH[1]))
	unattended := "SSH: nobody can answer approve: always questions in this run, so sign-ins to deploy.example.com are refused. Use coop run, coop shell or an editor session to be asked."

	loop, err := l.attach(RunSpec{Batch: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(loop.launchNotes(), unattended) {
		t.Fatalf("loop notes = %q", loop.launchNotes())
	}
	if p := loop.prompter(t.TempDir(), strings.Repeat("a", 32), l.repo); p != nil {
		t.Fatalf("a loop asks through %#v", p)
	}

	told := []string{}
	interactive, err := l.attach(RunSpec{SSHQuestions: true, SSHNotice: func(text string) { told = append(told, text) },
		Agent: "claude", ActivityKind: forkspace.ExecutionACP})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(interactive.launchNotes(), unattended) {
		t.Fatalf("interactive notes = %q", interactive.launchNotes())
	}
	dir := t.TempDir()
	p, ok := interactive.prompter(dir, strings.Repeat("a", 32), l.repo).(*sshagent.FilePrompter)
	if !ok || p.Dir != dir || p.Run != strings.Repeat("a", 32) || p.Project != l.repo || p.Announce == nil || p.Comment == nil ||
		p.Origin != "claude, editor session" {
		t.Fatalf("interactive prompter = %#v", p)
	}
	if got := p.Comment(sshKeyA.Fingerprint); got != "" { // no agent in this run
		t.Fatalf("key comment = %q", got)
	}
	if got := sshUnattendedNote([]networkstate.SSHGrant{{Host: "github.com"}}, false); got != "" {
		t.Fatalf("no approve: always host, yet %q", got)
	}
}

// The run prints one line where it runs, and an editor session hears the same line.
func TestSSHAnnounceTellsTheRunAndTheEditor(t *testing.T) {
	var out bytes.Buffer
	previous := sshPromptOut
	sshPromptOut = &out
	t.Cleanup(func() { sshPromptOut = previous })
	var told []string
	access := &sshAccess{notice: func(text string) { told = append(told, text) }}
	line := sshagent.PromptNotice(strings.Repeat("ab", 16), sshagent.Question{Host: "deploy.example.com", Port: 22, User: "deploy", Key: sshKeyA.Fingerprint})
	access.announce(line)
	want := `coop: run abababab: deploy.example.com asks to sign in as "deploy" with your key ` + sshKeyA.Fingerprint + ". Answer on the host with: coop approve"
	if out.String() != want+"\n" || len(told) != 1 || told[0] != want {
		t.Fatalf("stderr %q, editor %q", out.String(), told)
	}
	(&sshAccess{}).announce(line) // no editor: the line alone
	if strings.Count(out.String(), "\n") != 2 {
		t.Fatalf("stderr %q", out.String())
	}
}

// A question says what run asked it, so coop approve can tell two runs of one project apart.
func TestSSHPromptOriginNamesTheRun(t *testing.T) {
	for want, spec := range map[string]RunSpec{
		"claude, editor session": {Agent: "claude", ActivityKind: forkspace.ExecutionACP},
		"codex, editor session":  {Agent: "codex", ActivityKind: forkspace.ExecutionForkACP},
		"claude, terminal":       {Agent: "claude", ActivityKind: forkspace.ExecutionInteractive},
		"terminal":               {ActivityKind: forkspace.ExecutionForkInteractive},
	} {
		if got := sshPromptOrigin(spec); got != want {
			t.Errorf("origin of %+v = %q, want %q", spec.ActivityKind, got, want)
		}
	}
}

// No box may mount the folder the questions live in, or a question in it: a box that could would
// ask or answer its own question.
func TestSSHPromptFolderIsNeverMounted(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	networkState, err := NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := SSHPromptDir()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(dir) != filepath.Dir(networkState) {
		t.Fatalf("questions live in %s, outside Coop's private state %s", dir, filepath.Dir(networkState))
	}
	question := filepath.Join(dir, strings.Repeat("ab", 16)+".json")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(question, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	allow, err := protectRunPrivateState(nil, RunSpec{}, authorityMountAllowlist{})
	if err != nil {
		t.Fatal(err)
	}
	for _, mount := range []string{dir + ":/host", dir + ":/host:ro", question + ":/q.json", question + ":/q.json:ro",
		filepath.Dir(dir) + ":/state:ro"} {
		if err := validateAuthorityMounts(t.Context(), RunSpec{}, []string{"-v", mount}, networkState, nil, allow); err == nil {
			t.Fatalf("mount %s was allowed", mount)
		}
	}
}

// Through the launch's own proxy and channel: a sign-in to an approve: always host waits for the
// question, says where to answer it, and signs once coop approve's yes arrives.
func TestSSHAccessAsksAndSignsOnYes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SSH_AUTH_SOCK", "") // only the test's own agent below
	var out bytes.Buffer
	previous := sshPromptOut
	sshPromptOut = &out
	t.Cleanup(func() { sshPromptOut = previous })
	sockDir, err := os.MkdirTemp("/tmp", "coop-sshask-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "agent.sock")
	rt, _ := fakeSSHChannelRuntime(t, sock)

	_, clientPriv, _ := ed25519.GenerateKey(rand.Reader)
	client, _ := ssh.NewSignerFromKey(clientPriv)
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	host, _ := ssh.NewSignerFromKey(hostPriv)
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: clientPriv, Comment: "andrew@mac"}); err != nil {
		t.Fatal(err)
	}
	upstream := filepath.Join(sockDir, "up.sock")
	listener, err := net.Listen("unix", upstream)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, conn); _ = conn.Close() }()
		}
	}()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var told []string
	access := &sshAccess{volume: NewSSHChannelVolume(), upstream: upstream, ask: true, origin: "claude, terminal",
		notice: func(text string) { mu.Lock(); told = append(told, text); mu.Unlock() },
		grants: []networkstate.SSHGrant{{Host: "github.com", Port: 22, UseKey: ssh.FingerprintSHA256(client.PublicKey()),
			HostKeys: []string{networkstate.HostKeyLine(host.PublicKey())}, Always: true}}}
	prompts, err := SSHPromptDir()
	if err != nil {
		t.Fatal(err)
	}
	channel, log, err := access.startLogged(t.Context(), rt, "img", "", "", filepath.Join(t.TempDir(), "ssh-runs"), prompts, "", repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = channel.close(); _ = log.Close() })

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	box := agent.NewClient(conn).(agent.ExtendedAgent)
	session := make([]byte, 32)
	_, _ = rand.Read(session)
	sig, err := host.Sign(rand.Reader, session)
	if err != nil {
		t.Fatal(err)
	}
	bind := ssh.Marshal(struct {
		HostKey, Session, Signature []byte
		Forwarding                  bool
	}{host.PublicKey().Marshal(), session, ssh.Marshal(sig), false})
	if _, err := box.Extension("session-bind@openssh.com", bind); err != nil {
		t.Fatalf("bind: %v", err)
	}
	data := ssh.Marshal(struct {
		Session               []byte
		Type                  byte
		User, Service, Method string
		HasSig                bool
		Algorithm             string
		Key                   []byte
	}{session, 50, "git", "ssh-connection", "publickey", true, client.PublicKey().Type(), client.PublicKey().Marshal()})
	signedErr := make(chan error, 1)
	go func() { _, err := box.Sign(client.PublicKey(), data); signedErr <- err }()

	var waiting []sshagent.Prompt
	for deadline := time.Now().Add(10 * time.Second); len(waiting) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, waiting, err = PendingSSHPrompts(repo); err != nil {
			t.Fatal(err)
		}
	}
	if len(waiting) != 1 || waiting[0].Host != "github.com" || waiting[0].User != "git" || waiting[0].KeyComment != "andrew@mac" ||
		waiting[0].Origin != "claude, terminal" {
		t.Fatalf("waiting questions = %+v", waiting)
	}
	if err := sshagent.AnswerPrompt(prompts, waiting[0], true, time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-signedErr:
		if err != nil {
			t.Fatalf("the approved sign-in was refused: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the sign-in did not finish")
	}
	want := "coop: run " + waiting[0].Run[:8] + `: github.com asks to sign in as "git" with your key ` + ssh.FingerprintSHA256(client.PublicKey()) + ". Answer on the host with: coop approve"
	mu.Lock()
	defer mu.Unlock()
	if out.String() != want+"\n" || len(told) != 1 || told[0] != want {
		t.Fatalf("stderr %q, editor %q", out.String(), told)
	}
}

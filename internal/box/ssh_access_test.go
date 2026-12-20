package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh/agent"
)

// sshLaunch is a project with box.ssh, its approval store and a Docker-named runtime.
type sshLaunch struct {
	cfg     *config.Config
	repo    string
	root    string
	project *project.Project
	rt      runtime.Runtime
}

func newSSHLaunch(t *testing.T, egressMode string, hosts ...project.SSHHost) *sshLaunch {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SSH_AUTH_SOCK", "")
	fakeSSHAgent(t, []sshagent.AgentKey{sshKeyA}, nil)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) == 0 {
		hosts = []project.SSHHost{{Host: "github.com", Port: 22}}
	}
	return &sshLaunch{cfg: &config.Config{ConfigDir: t.TempDir(), Egress: egressMode, RepoOverride: repo}, repo: repo, root: root,
		project: &project.Project{Box: project.Box{SSH: hosts}}, rt: runtime.Runtime{Name: "/usr/local/bin/docker"}}
}

// grant is the approved form of host with sshKeyA and a fresh pinned host key.
func (l *sshLaunch) grant(t *testing.T, host project.SSHHost) networkstate.SSHGrant {
	t.Helper()
	g := networkstate.SSHRequest(host)
	g.UseKey, g.HostKeys = sshKeyA.Fingerprint, []string{sshTestHostKey(t)}
	return g
}

func (l *sshLaunch) approve(t *testing.T, grants ...networkstate.SSHGrant) {
	t.Helper()
	store, err := networkstate.Open(l.root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	canonical, err := networkstate.CanonicalSSH(grants)
	if err != nil {
		t.Fatal(err)
	}
	review, err := store.ReviewApproval(l.repo, egress.Open, nil, nil, nil, nil, canonical)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Approve(t.Context(), l.repo, egress.Open, nil, nil, nil, nil, canonical, review.Digest); err != nil {
		t.Fatal(err)
	}
}

func (l *sshLaunch) attach(spec RunSpec) (*sshAccess, error) {
	spec.Repo = l.repo
	return attachProjectSSH(l.cfg, l.rt, spec, l.project, l.repo)
}

// An approved box.ssh becomes the run's access: the approved grants, a fresh channel volume, and the
// launch's notes. A one-run host joins them; one box.ssh already approves keeps box.ssh's grant.
func TestAttachProjectSSHUsesTheApprovedGrants(t *testing.T) {
	l := newSSHLaunch(t, "open", project.SSHHost{Host: "github.com", Port: 22, User: "git"})
	approved := l.grant(t, l.project.Box.SSH[0])
	l.approve(t, approved)
	oneRun := l.grant(t, project.SSHHost{Host: "deploy.example.com", Port: 2222})
	sameHost := l.grant(t, project.SSHHost{Host: "github.com", Port: 22}) // any user: must not widen git
	access, err := l.attach(RunSpec{OneRunSSH: []networkstate.SSHGrant{oneRun, sameHost}})
	if err != nil {
		t.Fatal(err)
	}
	if !access.active() || !validSSHChannelVolume(access.volume) || access.filtered {
		t.Fatalf("access = %+v", access)
	}
	if len(access.grants) != 2 || access.grants[0].Host != "deploy.example.com" || !sameJSON(access.grants[1], approved) {
		t.Fatalf("grants = %+v; want the one-run host and box.ssh's own github.com grant", access.grants)
	}
	if len(access.notes) != 0 {
		t.Fatalf("notes = %q; the agent holds the approved key", access.notes)
	}
	if again, _ := l.attach(RunSpec{}); again.volume == access.volume {
		t.Fatal("two runs share an SSH channel volume")
	}
}

// A file that names a host beyond the approved ones starts with the approved grants only.
func TestAttachProjectSSHLeavesOutAHostThatWaitsForApproval(t *testing.T) {
	l := newSSHLaunch(t, "open", project.SSHHost{Host: "github.com", Port: 22, User: "git"}, project.SSHHost{Host: "deploy.example.com", Port: 2222})
	approved := l.grant(t, l.project.Box.SSH[0])
	l.approve(t, approved)
	access, err := l.attach(RunSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if len(access.grants) != 1 || !sameJSON(access.grants[0], approved) {
		t.Fatalf("grants = %+v; want only the approved github.com", access.grants)
	}
}

func TestAttachProjectSSHRefusesOrExplainsWhatItCannotGive(t *testing.T) {
	for name, c := range map[string]struct {
		setup   func(*testing.T, *sshLaunch)
		spec    RunSpec
		refused string
		note    string
	}{
		"never approved": {func(*testing.T, *sshLaunch) {}, RunSpec{},
			"box.ssh in .agent/project.yaml is not what was approved\n\n  Review it: coop approve", ""},
		"edited after approval": {func(t *testing.T, l *sshLaunch) {
			l.approve(t, l.grant(t, project.SSHHost{Host: "github.com", Port: 22, User: "git"}))
		}, RunSpec{}, "not what was approved", ""},
		"offline": {func(t *testing.T, l *sshLaunch) { l.cfg.Egress = "none" }, RunSpec{}, "", sshOfflineNote},
		"offline --ssh": {func(t *testing.T, l *sshLaunch) { l.cfg.Egress = "none" },
			RunSpec{OneRunSSH: []networkstate.SSHGrant{{Host: "github.com", Port: 22}}}, "--ssh needs network access", ""},
		"apple runtime": {func(t *testing.T, l *sshLaunch) {
			l.approve(t, l.grant(t, l.project.Box.SSH[0]))
			l.rt = runtime.Runtime{Name: "/usr/local/bin/container"}
		}, RunSpec{}, "", "SSH: The container runtime isn't ready for box.ssh. This run has no SSH agent. Check the runtime with coop doctor."},
		"apple runtime --ssh": {func(t *testing.T, l *sshLaunch) {
			l.project.Box.SSH = nil
			l.rt = runtime.Runtime{Name: "/usr/local/bin/container"}
		}, RunSpec{OneRunSSH: []networkstate.SSHGrant{{Host: "github.com", Port: 22, UseKey: sshKeyA.Fingerprint, HostKeys: []string{"x"}}}},
			"the container runtime isn't ready for --ssh", ""},
		"remote session": {func(t *testing.T, l *sshLaunch) {
			writeCopyFixture(t, filepath.Join(l.repo, ".agent", "project.yaml"), sshProjectYAML)
		}, RunSpec{ControllerJob: true}, "", sshRemoteNote},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSSHLaunch(t, "open")
			c.setup(t, l)
			access, err := l.attach(c.spec)
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), c.refused) || access != nil {
					t.Fatalf("attach = %+v, %v; want refused with %q", access, err, c.refused)
				}
				return
			}
			if err != nil || access.active() || !slices.Equal(access.launchNotes(), []string{c.note}) || access.boxArgs() != nil {
				t.Fatalf("attach = %+v, %v; want no agent and the note %q", access, err, c.note)
			}
		})
	}
}

// A run that asks for nothing, a sign-in and a holding child get no access and no note.
func TestAttachProjectSSHLeavesOtherRunsAlone(t *testing.T) {
	l := newSSHLaunch(t, "open")
	l.project.Box.SSH = nil
	for name, spec := range map[string]RunSpec{
		"no box.ssh": {}, "sign-in": {Login: true, OneRunSSH: []networkstate.SSHGrant{{Host: "x"}}},
		"holding child":    {CapturedEgress: &CapturedEgress{Pending: &networkstate.PendingApproval{}}, OneRunSSH: []networkstate.SSHGrant{{Host: "x"}}},
		"reaching nothing": {CapturedEgress: &CapturedEgress{NoDestinations: true}, OneRunSSH: []networkstate.SSHGrant{{Host: "x"}}},
	} {
		if access, err := l.attach(spec); err != nil || access != nil {
			t.Errorf("%s: attach = %+v, %v", name, access, err)
		}
	}
}

func TestSSHAgentNotesSayWhyTheBoxHasNoKey(t *testing.T) {
	grants := []networkstate.SSHGrant{{Host: "github.com", Port: 22, UseKey: sshKeyB.Fingerprint}}
	fakeSSHAgent(t, nil, sshagent.ErrNoAgent)
	if got := sshAgentNotes("", grants); !slices.Equal(got, []string{sshNoAgentNote}) {
		t.Fatalf("no agent: %q", got)
	}
	fakeSSHAgent(t, nil, errors.New("connection refused"))
	if got := sshAgentNotes("/tmp/agent.sock", grants); !slices.Equal(got, []string{"co:op could not reach your SSH agent at /tmp/agent.sock: connection refused."}) {
		t.Fatalf("unreachable: %q", got)
	}
	fakeSSHAgent(t, []sshagent.AgentKey{sshKeyA}, nil)
	if got := sshAgentNotes("/tmp/agent.sock", grants); !slices.Equal(got, []string{"Your SSH agent does not hold " + sshKeyB.Fingerprint + " for github.com. Add it with ssh-add."}) {
		t.Fatalf("missing key: %q", got)
	}
	fakeSSHAgent(t, []sshagent.AgentKey{sshKeyA, sshKeyB}, nil)
	if got := sshAgentNotes("/tmp/agent.sock", grants); len(got) != 0 {
		t.Fatalf("held key: %q", got)
	}
}

func TestSSHKnownHostsAndConfig(t *testing.T) {
	github, deploy := sshTestHostKey(t), sshTestHostKey(t)
	grants := []networkstate.SSHGrant{
		{Host: "deploy.example.com", Port: 2222, UseKey: sshKeyA.Fingerprint, HostKeys: []string{deploy}},
		{Host: "github.com", Port: 22, UseKey: sshKeyA.Fingerprint, HostKeys: []string{github}},
	}
	known, err := sshKnownHosts(grants)
	if err != nil {
		t.Fatal(err)
	}
	if want := "[deploy.example.com]:2222 " + deploy + "\ngithub.com " + github + "\n"; known != want {
		t.Fatalf("known_hosts =\n%s\nwant\n%s", known, want)
	}
	open := "# Written by co:op for this run.\n" +
		"Host deploy.example.com github.com\n" +
		"  StrictHostKeyChecking yes\n  UserKnownHostsFile /dev/null\n  UpdateHostKeys no\n" +
		"Host *\n  ForwardAgent no\n  ServerAliveInterval 60\n"
	if got := sshConfig(grants, false); got != open {
		t.Fatalf("open config =\n%s", got)
	}
	if got := sshConfig(grants, true); got != open+"  ProxyCommand /usr/local/libexec/coop-ssh-proxy %h %p\n" {
		t.Fatalf("filtered config =\n%s", got)
	}
	if _, err := sshKnownHosts([]networkstate.SSHGrant{{Host: "x.example", Port: 22, HostKeys: []string{"not a key"}}}); err == nil {
		t.Fatal("an unparsable pin was written")
	}
}

// The box mounts the socket and both generated files read-only, and SSH_AUTH_SOCK names Coop's
// socket; the files come from the run's private artifacts.
func TestSSHAccessFilesAndBoxArgs(t *testing.T) {
	dir := t.TempDir()
	artifacts := compositionArtifactOps{parent: dir, writeFile: func(parent, content string) (string, error) {
		f, err := os.CreateTemp(parent, "gen-")
		if err != nil {
			return "", err
		}
		defer f.Close()
		_, err = f.WriteString(content)
		return f.Name(), err
	}}
	var none *sshAccess
	if files, err := none.writeFiles(artifacts); err != nil || files != nil || none.boxArgs() != nil || none.ownVolumes() != nil {
		t.Fatalf("a run without SSH generated %q, %v", files, err)
	}
	access := &sshAccess{volume: NewSSHChannelVolume(), grants: []networkstate.SSHGrant{
		{Host: "github.com", Port: 22, UseKey: sshKeyA.Fingerprint, HostKeys: []string{sshTestHostKey(t)}}}}
	files, err := access.writeFiles(artifacts)
	if err != nil || len(files) != 2 || filepath.Dir(files[0]) != dir || filepath.Dir(files[1]) != dir {
		t.Fatalf("files = %q, %v", files, err)
	}
	want := []string{"-v", access.volume + ":/coop/ssh:ro", "-e", "SSH_AUTH_SOCK=/coop/ssh/agent.sock",
		"-v", files[0] + ":/etc/ssh/ssh_known_hosts:ro", "-v", files[1] + ":/etc/ssh/ssh_config.d/coop.conf:ro"}
	if got := access.boxArgs(); !slices.Equal(got, want) {
		t.Fatalf("box args = %q\nwant %q", got, want)
	}
	if got := access.ownVolumes(); len(got) != 1 || !got[access.volume] {
		t.Fatalf("own volumes = %v", got)
	}
}

// Only the run's own SSH volume may be mounted, and only read-only; a project or operator mount of
// any other coop-ssh- volume is refused whichever way it is spelled.
func TestMountsRefuseAnotherRunsSSHVolume(t *testing.T) {
	own, other := NewSSHChannelVolume(), NewSSHChannelVolume()
	allow := map[string]bool{own: true}
	for name, c := range map[string]struct {
		options []string
		refused string
	}{
		"own, read-only":     {[]string{"-v", own + ":/coop/ssh:ro"}, ""},
		"own, writable":      {[]string{"-v", own + ":/coop/ssh"}, "must be mounted read-only"},
		"other, read-only":   {[]string{"-v", other + ":/x:ro"}, "another run's SSH agent socket"},
		"other, --mount":     {[]string{"--mount", "type=volume,src=" + other + ",dst=/x,readonly"}, "another run's SSH agent socket"},
		"other, writable":    {[]string{"-v", other + ":/x"}, "another run's SSH agent socket"},
		"not an SSH volume":  {[]string{"-v", "pgdata:/x"}, ""},
		"any prefix, no own": {[]string{"-v", "coop-ssh-anything:/x:ro"}, "another run's SSH agent socket"},
	} {
		plan, err := parseAuthorityMountPlan(c.options)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err = checkSSHChannelVolumes(plan, allow)
		if c.refused == "" && err != nil || c.refused != "" && (err == nil || !strings.Contains(err.Error(), c.refused)) {
			t.Errorf("%s: %v, want %q", name, err, c.refused)
		}
	}
	// Through the whole mount check, before any volume is inspected.
	spec := RunSpec{Repo: t.TempDir()}
	err := validateAuthorityMounts(t.Context(), spec, []string{"-v", other + ":/x:ro"}, "", func(context.Context, []string) (runtime.VolumeExposure, error) {
		t.Fatal("inspected a refused volume")
		return runtime.VolumeExposure{}, nil
	}, authorityMountAllowlist{volumes: allow})
	if err == nil || !strings.Contains(err.Error(), "another run's SSH agent socket") {
		t.Fatalf("validateAuthorityMounts = %v", err)
	}
}

func TestComposeRefusesSSHChannelVolumes(t *testing.T) {
	name := NewSSHChannelVolume()
	for label, doc := range map[string]string{
		"short source":      "services:\n  app:\n    image: x\n    volumes:\n      - " + name + ":/agent\nvolumes:\n  " + name + ":\n    external: true\n",
		"long source":       "services:\n  app:\n    image: x\n    volumes:\n      - type: volume\n        source: agent\n        target: /a\nvolumes:\n  agent:\n    external: true\n    name: " + name + "\n",
		"declared only":     "services:\n  app:\n    image: x\nvolumes:\n  " + name + ": {}\n",
		"undeclared source": "services:\n  app:\n    image: x\n    volumes:\n      - " + name + ":/agent\n",
	} {
		dir := t.TempDir()
		file := filepath.Join(dir, "compose.yaml")
		if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ValidateComposeFile(file, dir, false); err == nil || !strings.Contains(err.Error(), "SSH agent socket") {
			t.Errorf("%s: %v", label, err)
		}
	}
}

// The run's log: one line per decision with the run's identity, owner-only, never appended to
// again, bounded with a closing lost line, and nothing a signature or a session could be rebuilt from.
func TestRunLogRecordsDecisionsWithinItsBounds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ssh-runs")
	run := strings.Repeat("ab", 16)
	log, err := sshagent.OpenRunLog(dir, run, "/work/app", "open")
	if err != nil {
		t.Fatal(err)
	}
	log.Record(sshagent.Event{Conn: 1, Kind: sshagent.KindSign, Allowed: true, Host: "github.com", Port: 22, User: "git", Key: sshKeyA.Fingerprint})
	log.Record(sshagent.Event{Conn: 2, Kind: sshagent.KindRequest, Reason: sshagent.ReasonChangeRefused, Request: "remove_all_identities"})
	for range sshagent.MaxRunLogLines {
		log.Record(sshagent.Event{Conn: 3, Kind: sshagent.KindRequest, Reason: sshagent.ReasonLockRefused, Request: "lock"})
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	log.Record(sshagent.Event{Kind: sshagent.KindList}) // after close: dropped, not written
	if _, err := sshagent.OpenRunLog(dir, run, "/work/app", "open"); err == nil {
		t.Fatal("a second log opened over the first")
	}
	for _, bad := range []string{"../x", strings.Repeat("A", 32), "abc"} {
		if _, err := sshagent.OpenRunLog(dir, bad, "", "open"); err == nil {
			t.Errorf("OpenRunLog(%q) opened", bad)
		}
	}
	path := filepath.Join(dir, run+".jsonl")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("log mode = %v, %v", info, err)
	}
	if d, err := os.Stat(dir); err != nil || d.Mode().Perm() != 0o700 {
		t.Fatalf("log folder = %v, %v", d, err)
	}
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != sshagent.MaxRunLogLines+1 {
		t.Fatalf("log has %d lines, want %d plus the lost line", len(lines), sshagent.MaxRunLogLines)
	}
	var first, second, last sshagent.LogLine
	for i, into := range map[int]*sshagent.LogLine{0: &first, 1: &second, len(lines) - 1: &last} {
		if err := json.Unmarshal([]byte(lines[i]), into); err != nil {
			t.Fatal(err)
		}
	}
	if first.V != 1 || first.Run != run || first.Project != "/work/app" || first.Mode != "open" || first.Kind != "sign" || !first.Allowed ||
		first.Host != "github.com" || first.User != "git" || first.Key != sshKeyA.Fingerprint {
		t.Fatalf("first line = %s", lines[0])
	}
	if _, err := time.Parse(time.RFC3339, first.At); err != nil {
		t.Fatalf("at = %q", first.At)
	}
	if second.Allowed || second.Reason != "ssh_agent_change_refused" || second.Request != "remove_all_identities" {
		t.Fatalf("second line = %s", lines[1])
	}
	if last.Kind != sshagent.KindLost || last.Count != 2 { // the two over the bound; one after close is dropped unwritten
		t.Fatalf("last line = %s", lines[len(lines)-1])
	}
	for _, field := range []string{"signature", "session", "data"} {
		if strings.Contains(string(data), `"`+field) {
			t.Fatalf("the log has a %q field", field)
		}
	}
}

// A log goes once it is as old as a run record may be and no record is left under its name.
func TestPruneSSHRunLogs(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-networkstate.ExecutionRetention - time.Hour)
	for name, age := range map[string]time.Time{"aa.jsonl": old, "bb.jsonl": old, "cc.jsonl": now, "dd.txt": old} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, age, age); err != nil {
			t.Fatal(err)
		}
	}
	removed := pruneSSHRunLogs(dir, now, func(id string) bool { return id == "bb" })
	var left []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if removed != 1 || !slices.Equal(left, []string{"bb.jsonl", "cc.jsonl", "dd.txt"}) {
		t.Fatalf("removed %d, left %q", removed, left)
	}
}

// The started proxy writes to the run's log through the real channel: a box's ssh-add -D is
// refused there and recorded, and an allowed list is recorded too.
func TestSSHAccessStartRecordsThroughTheChannel(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "coop-sshacc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "agent.sock")
	rt, _ := fakeSSHChannelRuntime(t, sock)
	keyring := agent.NewKeyring()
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
	access := &sshAccess{volume: NewSSHChannelVolume(), upstream: upstream, grants: []networkstate.SSHGrant{
		{Host: "github.com", Port: 22, UseKey: sshKeyA.Fingerprint, HostKeys: []string{sshTestHostKey(t)}}}}
	logDir := filepath.Join(t.TempDir(), "ssh-runs")
	channel, log, err := access.startLogged(t.Context(), rt, "img", "", "", logDir, "", "/work/app")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	client := agent.NewClient(conn)
	if keys, err := client.List(); err != nil || len(keys) != 0 {
		t.Fatalf("list = %v, %v", keys, err)
	}
	if err := client.RemoveAll(); err == nil {
		t.Fatal("ssh-add -D was allowed")
	}
	_ = conn.Close()
	if err := channel.close(); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(logDir)
	if len(entries) != 1 {
		t.Fatalf("log folder holds %d files", len(entries))
	}
	data, _ := os.ReadFile(filepath.Join(logDir, entries[0].Name()))
	for _, want := range []string{`"kind":"list","allowed":true`, `"kind":"request","allowed":false,"reason":"ssh_agent_change_refused","request":"remove_all_identities"`, `"mode":"open"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("log lacks %s:\n%s", want, data)
		}
	}
}

// The box image carries an OpenSSH client and the filtered run's ProxyCommand. The command hands
// the connection to socat as a child, so on a refusal it is still there to say where to look.
func TestBaseImageCarriesTheSSHClientAndProxyCommand(t *testing.T) {
	df := baseDockerfile(t)
	if !strings.Contains(df, " socat openssh-client \\\n") {
		t.Fatal("the base image installs no openssh-client")
	}
	_, script, ok := strings.Cut(df, "COPY <<'SSHPROXY' "+sshProxyCommand+"\n")
	if !ok {
		t.Fatal("the base image installs no coop-ssh-proxy")
	}
	if script, _, ok = strings.Cut(script, "\nSSHPROXY\nRUN chmod +x "+sshProxyCommand+"\n"); !ok {
		t.Fatal("the base image installs no executable coop-ssh-proxy")
	}
	dir := t.TempDir()
	proxy := filepath.Join(dir, "coop-ssh-proxy")
	if err := os.WriteFile(proxy, []byte(script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// coop net blocked takes only a name, so a refused address literal is told SSH goes by name
	// instead of a hint that would fail.
	byName := "coop: SSH hosts are reached by name, as listed under box.ssh.\n"
	for _, c := range []struct{ host, status, want string }{
		{"github.com", "0", ""},
		{"github.com", "1", "coop: the gateway refused or could not reach github.com:22. See coop net blocked github.com on the host.\n"},
		{"37.187.159.59", "0", ""},
		{"37.187.159.59", "1", byName},
	} {
		socat := "#!/bin/sh\necho \"$*\" > " + filepath.Join(dir, "args") + "\nexit " + c.status + "\n"
		if err := os.WriteFile(filepath.Join(dir, "socat"), []byte(socat), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(proxy, c.host, "22")
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "bad=1"} // the script's own flag, not the caller's
		var stderr strings.Builder
		cmd.Stderr = &stderr
		err := cmd.Run()
		if code := cmd.ProcessState.ExitCode(); fmt.Sprint(code) != c.status || stderr.String() != c.want {
			t.Fatalf("%s, socat exit %s: proxy exit %d (%v), stderr %q", c.host, c.status, code, err, stderr.String())
		}
		if args, _ := os.ReadFile(filepath.Join(dir, "args")); string(args) != "- PROXY:127.0.0.1:"+c.host+":22,proxyport=15422\n" {
			t.Fatalf("socat got %q", args)
		}
	}
	// The host and port go into socat's address, so anything else is refused before socat runs.
	usage := "coop: coop-ssh-proxy takes a host name and a port number.\n"
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"github.com,fork", "22"}, byName}, {[]string{"evil:1.2.3.4", "22"}, byName},
		{[]string{"::1", "22"}, byName}, {[]string{"", "22"}, byName},
		{[]string{"github.com", "22,bind=0"}, usage}, {[]string{"github.com", ""}, usage},
		{[]string{"github.com", "-1"}, usage}, {[]string{"github.com"}, usage}, {[]string{"github.com", "22", "x"}, usage},
	} {
		args := c.args
		_ = os.Remove(filepath.Join(dir, "args"))
		cmd := exec.Command(proxy, args...)
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		_ = cmd.Run()
		if code := cmd.ProcessState.ExitCode(); code != 2 || stderr.String() != c.want {
			t.Fatalf("%q: exit %d, stderr %q", args, code, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "args")); !os.IsNotExist(err) {
			t.Fatalf("%q reached socat", args)
		}
	}
}

// This run's SSH channel volume is exempt like its task-channel volume, and it is the only one: a
// filtered box naming another run's coop-ssh- volume, or its own writable, is refused.
func TestFilteredMountsExemptOnlyTheRunsOwnSSHVolume(t *testing.T) {
	f, d := filteredFixture(t)
	f.sshVolume = NewSSHChannelVolume()
	if err := f.validateMounts([]string{"-v", f.sshVolume + ":/coop/ssh:ro"}, nil, nil); err != nil {
		t.Fatalf("the run's own SSH volume was refused: %v", err)
	}
	if slices.Contains(d.log, "volume-exposure") {
		t.Fatal("the exempt SSH volume was still sent to the daemon exposure inspection")
	}
	for _, options := range [][]string{{"-v", NewSSHChannelVolume() + ":/coop/ssh:ro"}, {"-v", f.sshVolume + ":/coop/ssh"}} {
		if err := f.validateMounts(options, nil, nil); err == nil {
			t.Fatalf("a filtered box mounted %q", options)
		}
	}
}

// The box's SSH arguments come after every extra argument, so SSH_AUTH_SOCK is Coop's socket even
// when COOP_RUN_ARGS or a project sets its own.
func TestAssembleArgsPutsTheSSHAgentLast(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir(), Egress: "open"}
	mounts := []Mount{{Kind: Bind, Source: "/repo", Target: "/workspace"}}
	access := &sshAccess{volume: NewSSHChannelVolume(), knownHosts: "/run/k", config: "/run/c"}
	spec := RunSpec{Image: "i", Repo: "/repo", ExtraArgs: []string{"-e", "SSH_AUTH_SOCK=/run/host-services/ssh-auth.sock"}, ssh: access}
	args := assembleArgs(cfg, true, spec, mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	theirs, ours := slices.Index(args, "SSH_AUTH_SOCK=/run/host-services/ssh-auth.sock"), slices.Index(args, "SSH_AUTH_SOCK=/coop/ssh/agent.sock")
	if theirs < 0 || ours < theirs || !slices.Contains(args, access.volume+":/coop/ssh:ro") {
		t.Fatalf("args = %q", args)
	}
	spec.ssh = nil
	if plain := assembleArgs(cfg, true, spec, mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", ""); slices.Contains(plain, "SSH_AUTH_SOCK=/coop/ssh/agent.sock") {
		t.Fatalf("a run without SSH got the socket: %q", plain)
	}
}

// A filtered run routes its SSH access through the gateway: every grant's host and port is a
// destination of the run's SSH route, and nothing says SSH cannot reach a server. An open run's
// box connects directly, so its gateway (if any) gets none.
func TestFilteredSSHAccessNamesTheGatewayDestinations(t *testing.T) {
	l := newSSHLaunch(t, "filtered", project.SSHHost{Host: "github.com", Port: 22, User: "git"})
	l.approve(t, l.grant(t, l.project.Box.SSH[0]))
	oneRun := l.grant(t, project.SSHHost{Host: "deploy.example.com", Port: 2222})
	access, err := l.attach(RunSpec{OneRunSSH: []networkstate.SSHGrant{oneRun}})
	if err != nil {
		t.Fatal(err)
	}
	want := []networkgateway.SSHDestination{{Name: "deploy.example.com", Port: 2222}, {Name: "github.com", Port: 22}}
	if !access.filtered || !slices.Equal(access.destinations(), want) || len(access.launchNotes()) != 0 {
		t.Fatalf("filtered access = %+v, destinations %+v, notes %q", access, access.destinations(), access.launchNotes())
	}
	policy, err := egress.Compile("test", egress.Filtered, []egress.Input{{Origin: egress.Origin{Kind: "operator"},
		Rules: []egress.Rule{{To: egress.Destination{Domain: "api.example.com"}, Protocol: "tls", Ports: []int{443}}}}}, nil, false, []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	launch := networkgateway.LaunchConfig{Version: 1, RunID: strings.Repeat("a", 32), Epoch: strings.Repeat("b", 32), AgentUID: 1000,
		Policy: policy, SSHDestinations: access.destinations()}
	if err := launch.Validate(); err != nil {
		t.Fatalf("the gateway refuses the run's SSH destinations: %v", err)
	}
	l.cfg.Egress = "open"
	if open, err := l.attach(RunSpec{}); err != nil || open.destinations() != nil {
		t.Fatalf("open run destinations = %+v, %v", open.destinations(), err)
	}
	var none *sshAccess
	if none.destinations() != nil {
		t.Fatal("a run without SSH access named destinations")
	}
}

// The network preflight never takes a project's box.ssh; only a host given for that run alone
// (which only a live test of the SSH route passes) rides along.
func TestNetworkSmokeTakesOnlyOneRunSSH(t *testing.T) {
	l := newSSHLaunch(t, "filtered", project.SSHHost{Host: "github.com", Port: 22})
	smoke := &networkSmokeLaunch{}
	if access, err := l.attach(RunSpec{networkSmoke: smoke}); err != nil || access != nil {
		t.Fatalf("the preflight took box.ssh: %+v, %v", access, err)
	}
	oneRun := l.grant(t, project.SSHHost{Host: "deploy.example.com", Port: 2222})
	access, err := l.attach(RunSpec{networkSmoke: smoke, OneRunSSH: []networkstate.SSHGrant{oneRun}})
	if err != nil || len(access.grants) != 1 || access.grants[0].Host != "deploy.example.com" {
		t.Fatalf("preflight with a one-run host = %+v, %v", access, err)
	}
}

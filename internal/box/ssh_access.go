package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Where the box finds what a run's SSH access generates. Debian's /etc/ssh/ssh_config includes
// ssh_config.d first, so the box's ssh reads Coop's settings before its own defaults.
const (
	sshKnownHostsPath = "/etc/ssh/ssh_known_hosts"
	sshConfigPath     = "/etc/ssh/ssh_config.d/coop.conf"
	sshProxyCommand   = "/usr/local/libexec/coop-ssh-proxy"
)

// Launch notes for a run that gets no agent, or one that cannot work fully.
const (
	sshOfflineNote = "SSH: offline runs reach no SSH host, so the box gets no agent."
	sshRemoteNote  = "box.ssh does not apply to remote sessions: the worker has no SSH agent of yours. Push over HTTPS with API secrets instead."
	sshNoAgentNote = "Your SSH agent is not running (SSH_AUTH_SOCK is not set), so ssh in the box has no key. Start ssh-agent and add your key with ssh-add."
)

// sshAccess is one run's SSH access: the grants its proxy enforces and how the box reaches it. A
// run with only notes (offline, another runtime, a remote session) gets no agent.
type sshAccess struct {
	grants         []networkstate.SSHGrant
	apple          bool
	appleSocketDir string
	server         SSHAgentServer
	volume         string // the run's coop-ssh- channel volume; "" for no agent
	filtered       bool
	upstream       string   // the person's agent, the SSH_AUTH_SOCK of this coop process
	notes          []string // launch cautions
	// knownHosts and config are the generated files the box mounts read-only.
	knownHosts, config string
	// probe is coop doctor's own agent server (RunSpec.SSHAgentProbe), served in place of a proxy
	// over grants; such a run writes no SSH files and no log.
	probe SSHAgentServer
}

func (a *sshAccess) active() bool { return a != nil && (a.volume != "" || a.apple) }

// ownVolumes is the mount allowlist's entry for this run's channel volume: the only coop-ssh-
// volume a box of this run may mount (validateAuthorityMounts).
func (a *sshAccess) ownVolumes() map[string]bool {
	if !a.active() || a.apple {
		return nil
	}
	return map[string]bool{a.volume: true}
}

func (a *sshAccess) volumeName() string {
	if !a.active() {
		return ""
	}
	return a.volume
}

// destinations are the hosts a filtered run's gateway may reach for this run's SSH access: every
// grant's host and port, and nothing for a run without an agent or an open run.
func (a *sshAccess) destinations() []networkgateway.SSHDestination {
	if !a.active() || !a.filtered {
		return nil
	}
	out := make([]networkgateway.SSHDestination, 0, len(a.grants))
	for _, grant := range a.grants {
		out = append(out, networkgateway.SSHDestination{Name: grant.Host, Port: grant.Port})
	}
	return out
}

func (a *sshAccess) launchNotes() []string {
	if a == nil {
		return nil
	}
	return a.notes
}

// attachProjectSSH decides a run's SSH access: the approved box.ssh grants plus the hosts the
// person allowed for this run alone (RunSpec.OneRunSSH). It reads the approval again, as secrets
// do, so an edit made since admission does not ride along. It contacts no server and starts
// nothing; the channel starts with the box (startSSHAccess).
func attachProjectSSH(cfg *config.Config, rt runtime.Runtime, spec RunSpec, p *project.Project, policyRepo string) (*sshAccess, error) {
	if spec.Login || spec.FormatCorrection || spec.HandshakeOnly {
		return nil, nil
	}
	if spec.SSHAgentProbe != nil {
		if !rt.SupportsRunLimits() && !rt.AppleReady() {
			return nil, fmt.Errorf("SSH access needs Docker; %s cannot run Coop's SSH agent helper", filepath.Base(rt.Name))
		}
		if rt.AppleReady() {
			return &sshAccess{apple: true, server: spec.SSHAgentProbe, probe: spec.SSHAgentProbe}, nil
		}
		return &sshAccess{volume: NewSSHChannelVolume(), probe: spec.SSHAgentProbe}, nil
	}
	requested := p.Box.SSH
	if spec.networkSmoke != nil {
		// The network preflight proves the gateway, not a project, so it never takes box.ssh. Only
		// a host given for that run alone rides along, which nothing but a live test of the SSH
		// route sets: the setup check passes none.
		requested = nil
	}
	if spec.ControllerJob {
		// The repository's box.ssh decides nothing for a remote session, as its box.secrets do not; it
		// is read here only to say so.
		if len(spec.OneRunSSH) != 0 {
			return nil, errors.New("--ssh does not apply to remote sessions: the worker has no SSH agent of yours")
		}
		if requested, err := project.Load(spec.Repo); err == nil && len(requested.Box.SSH) != 0 {
			return &sshAccess{notes: []string{sshRemoteNote}}, nil
		}
		return nil, nil
	}
	asked := len(requested) != 0 || len(spec.OneRunSSH) != 0
	if !asked || spec.CapturedEgress.HoldsOnly() || spec.CapturedEgress.reachesNothing() {
		return nil, nil
	}
	if cfg.Egress == "none" {
		if len(spec.OneRunSSH) != 0 {
			return nil, errors.New("--ssh needs network access. Use --egress filtered or open, or leave out --ssh")
		}
		return &sshAccess{notes: []string{sshOfflineNote}}, nil
	}
	if !rt.SupportsRunLimits() && !rt.AppleReady() {
		if len(spec.OneRunSSH) != 0 {
			return nil, fmt.Errorf("--ssh needs Docker; %s cannot run Coop's SSH agent helper. Set COOP_RUNTIME=docker, or leave out --ssh", filepath.Base(rt.Name))
		}
		return &sshAccess{notes: []string{fmt.Sprintf("SSH: box.ssh needs Docker, so this %s run has no SSH agent. Set COOP_RUNTIME=docker to use it.", filepath.Base(rt.Name))}}, nil
	}
	grants, err := approvedRunSSH(cfg, spec, requested, policyRepo)
	if err != nil {
		return nil, err
	}
	for _, one := range spec.OneRunSSH {
		// A host box.ssh already approves keeps its approval, user: included.
		if !slices.ContainsFunc(grants, func(g networkstate.SSHGrant) bool { return g.Host == one.Host && g.Port == one.Port }) {
			grants = append(grants, one)
		}
	}
	if grants, err = networkstate.CanonicalSSH(grants); err != nil {
		return nil, fmt.Errorf("SSH access: %w", err)
	}
	access := &sshAccess{grants: grants, volume: NewSSHChannelVolume(), filtered: cfg.Egress == "filtered",
		upstream: os.Getenv("SSH_AUTH_SOCK")}
	if rt.AppleReady() {
		access.apple = true
		access.volume = ""
	}
	access.notes = append(access.notes, sshAgentNotes(access.upstream, grants)...)
	return access, nil
}

// ApprovedSSH is the project's approved box.ssh grants, for a launch deciding which --ssh hosts it
// still has to ask about. It reads the file and the approval as the launch will.
func ApprovedSSH(cfg *config.Config, spec RunSpec) ([]networkstate.SSHGrant, error) {
	policyRepo := projectPolicyRepo(spec)
	p, err := project.Load(policyRepo)
	if err != nil {
		return nil, err
	}
	return approvedRunSSH(cfg, spec, p.Box.SSH, policyRepo)
}

// approvedRunSSH is the approved grants of the project's box.ssh, refused unless the file asks for
// exactly what was approved.
func approvedRunSSH(cfg *config.Config, spec RunSpec, requested []project.SSHHost, policyRepo string) ([]networkstate.SSHGrant, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	approved, matches, canonical, err := sshApproval(cfg, spec, requested, policyRepo)
	if err != nil {
		return nil, err
	}
	if !matches {
		return nil, fmt.Errorf("%s cannot start because box.ssh in %s is not what was approved\n\n  Review it: %s",
			networkLaunchName(spec), project.File, ApproveCommand(approvingProject(cfg), canonical))
	}
	return approved, nil
}

// sshApproval is the project's approved box.ssh grants and whether the file asks for exactly them.
func sshApproval(cfg *config.Config, spec RunSpec, requested []project.SSHHost, policyRepo string) (approved []networkstate.SSHGrant, matches bool, canonical string, err error) {
	if canonical, err = canonicalProjectDir(policyRepo); err != nil {
		return nil, false, "", err
	}
	exposed, err := networkExposureRoots(cfg, spec)
	if err != nil {
		return nil, false, "", err
	}
	root, err := NetworkStatePath()
	if err != nil {
		return nil, false, "", err
	}
	approval, err := priorApproval(root, canonical, exposed)
	if err != nil {
		return nil, false, "", err
	}
	if approval != nil {
		approved = approval.SSH
	}
	matches = len(approved) == len(requested)
	for _, host := range requested {
		want := networkstate.SSHRequest(host)
		matches = matches && slices.ContainsFunc(approved, func(g networkstate.SSHGrant) bool { return sameJSON(g.Request(), want) })
	}
	return slices.Clone(approved), matches, canonical, nil
}

// sshAgentNotes say why ssh in the box will find no key: no agent, an agent Coop cannot reach, or
// an approved key the agent does not hold. The run still starts, since the agent may start later.
func sshAgentNotes(upstream string, grants []networkstate.SSHGrant) []string {
	keys, err := sshAgentKeys()
	switch {
	case errors.Is(err, sshagent.ErrNoAgent):
		return []string{sshNoAgentNote}
	case err != nil:
		return []string{fmt.Sprintf("Coop could not reach your SSH agent at %s: %v.", upstream, err)}
	}
	var notes []string
	for _, grant := range grants {
		if !slices.ContainsFunc(keys, func(k sshagent.AgentKey) bool { return k.Fingerprint == grant.UseKey }) {
			notes = append(notes, fmt.Sprintf("Your SSH agent does not hold %s for %s. Add it with ssh-add.", grant.UseKey, grant.Host))
		}
	}
	return notes
}

// sshKnownHosts is the box's /etc/ssh/ssh_known_hosts: every pinned key of every approved host, so
// the box's ssh stops at a changed server key before it asks the agent for anything.
func sshKnownHosts(grants []networkstate.SSHGrant) (string, error) {
	var b strings.Builder
	for _, grant := range grants {
		address := knownhosts.Normalize(grant.Address())
		for _, line := range grant.HostKeys {
			key, err := networkstate.ParseHostKeyLine(line)
			if err != nil {
				return "", fmt.Errorf("box.ssh %s: %w", grant.Address(), err)
			}
			b.WriteString(knownhosts.Line([]string{address}, key) + "\n")
		}
	}
	return b.String(), nil
}

// sshConfig is the box's /etc/ssh/ssh_config.d/coop.conf: approved hosts are checked against the
// pinned keys only, no session forwards the agent by default, and in a filtered run every
// connection goes through the gateway's SSH route. ssh_config has no trailing comments, so the
// file carries none.
func sshConfig(grants []networkstate.SSHGrant, filtered bool) string {
	var hosts []string
	for _, grant := range grants {
		if !slices.Contains(hosts, grant.Host) {
			hosts = append(hosts, grant.Host)
		}
	}
	var b strings.Builder
	b.WriteString("# Written by Coop for this run.\n")
	b.WriteString("Host " + strings.Join(hosts, " ") + "\n")
	b.WriteString("  StrictHostKeyChecking yes\n  UserKnownHostsFile /dev/null\n  UpdateHostKeys no\n")
	b.WriteString("Host *\n  ForwardAgent no\n  ServerAliveInterval 60\n")
	if filtered {
		b.WriteString("  ProxyCommand " + sshProxyCommand + " %h %p\n")
	}
	return b.String()
}

// writeFiles generates the box's known_hosts and ssh config in the run's private artifacts, and
// returns them for the run's generated-file set.
func (a *sshAccess) writeFiles(artifacts compositionArtifactOps) ([]string, error) {
	if !a.active() || a.probe != nil {
		return nil, nil
	}
	known, err := sshKnownHosts(a.grants)
	if err != nil {
		return nil, err
	}
	if a.knownHosts, err = artifacts.writeFile(artifacts.parent, known); err != nil {
		return nil, fmt.Errorf("prepare the box's SSH known hosts: %w", err)
	}
	if a.config, err = artifacts.writeFile(artifacts.parent, sshConfig(a.grants, a.filtered)); err != nil {
		return []string{a.knownHosts}, fmt.Errorf("prepare the box's SSH settings: %w", err)
	}
	return []string{a.knownHosts, a.config}, nil
}

// boxArgs mount the run's agent socket and its SSH settings into the box, all read-only.
func (a *sshAccess) boxArgs() []string {
	if !a.active() {
		return nil
	}
	args := []string{"-v", sshChannelMount(a.volume), "-e", "SSH_AUTH_SOCK=" + networkgateway.SSHAgentSocketPath}
	if a.apple {
		args = []string{"-v", a.appleSocketDir + ":" + networkgateway.SSHAgentSocketDir + ":ro", "-e", "SSH_AUTH_SOCK=" + networkgateway.SSHAgentSocketPath}
	}
	if a.knownHosts != "" && a.config != "" {
		args = append(args, "-v", a.knownHosts+":"+sshKnownHostsPath+":ro", "-v", a.config+":"+sshConfigPath+":ro")
	}
	return args
}

// dial opens one connection to the person's own agent. Each box connection opens its own, lazily.
func (a *sshAccess) dial() (io.ReadWriteCloser, error) {
	if a.upstream == "" {
		return nil, sshagent.ErrNoAgent
	}
	return net.DialTimeout("unix", a.upstream, 5*time.Second)
}

// SSHRunLogDir is the owner-only folder of each run's SSH log, beside the network state, which no
// box may mount (protectRunPrivateState).
func SSHRunLogDir() (string, error) {
	root, err := NetworkStatePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(root), "ssh-runs"), nil
}

// start opens the run's SSH log and serves the box's agent socket through a proxy that enforces the
// grants and records every decision in it. logID is the filtered run's execution ID; an open run
// gets a fresh one. projectPath is the project's folder, recorded with the log.
func (a *sshAccess) start(ctx context.Context, rt runtime.Runtime, image, runID, owner, logID, projectPath string) (*helperChannel, *sshagent.RunLog, error) {
	if a.apple && a.probe != nil {
		return nil, nil, nil
	}
	if a.probe != nil {
		channel, err := startSSHChannel(ctx, rt, image, a.volume, runID, owner, a.probe)
		return channel, nil, err
	}
	dir, err := SSHRunLogDir()
	if err != nil {
		return nil, nil, err
	}
	if projectPath, err = canonicalProjectDir(projectPath); err != nil {
		return nil, nil, err
	}
	return a.startLogged(ctx, rt, image, runID, owner, dir, logID, projectPath)
}

func (a *sshAccess) startLogged(ctx context.Context, rt runtime.Runtime, image, runID, owner, dir, logID, projectPath string) (*helperChannel, *sshagent.RunLog, error) {
	mode := "open"
	if a.filtered {
		mode = "filtered"
	}
	if logID == "" {
		logID = randid.Hex(16)
	}
	log, err := sshagent.OpenRunLog(dir, logID, projectPath, mode)
	if err != nil {
		return nil, nil, fmt.Errorf("SSH log: %w", err)
	}
	proxy, err := sshagent.New(SSHGrants(a.grants), a.dial, log)
	if err == nil && a.apple {
		a.server = proxy
		return nil, log, nil
	}
	if err == nil {
		var channel *helperChannel
		if channel, err = startSSHChannel(ctx, rt, image, a.volume, runID, owner, proxy); err == nil {
			return channel, log, nil
		}
	}
	return nil, nil, errors.Join(err, log.Close())
}

// pruneSSHRunLogs removes the SSH logs retention lets go: older than a run record is kept, and
// with no run record left under their ID (an open run never has one). A log whose record still
// exists, or cannot be read, stays.
func pruneSSHRunLogs(dir string, now time.Time, recorded func(id string) bool) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) <= networkstate.ExecutionRetention || recorded(id) {
			continue
		}
		if os.Remove(filepath.Join(dir, entry.Name())) == nil {
			removed++
		}
	}
	return removed
}

// checkSSHChannelVolumes refuses every SSH channel volume but the run's own, and that one unless it
// is read-only. A box can read its own volume's name in /proc/mounts, so a name is no secret: what
// keeps another box off a run's agent socket is that no mount but its own box's may name it.
func checkSSHChannelVolumes(plan authorityMountPlan, own map[string]bool) error {
	for _, name := range plan.writableVolumes {
		if strings.HasPrefix(name, sshChannelVolumePrefix) && own[name] {
			return fmt.Errorf("runtime volume %q must be mounted read-only", name)
		}
	}
	for _, name := range append(slices.Clone(plan.writableVolumes), plan.readonlyVolumes...) {
		if strings.HasPrefix(name, sshChannelVolumePrefix) && !own[name] {
			return fmt.Errorf("a box cannot mount %s: it is another run's SSH agent socket", name)
		}
	}
	return nil
}

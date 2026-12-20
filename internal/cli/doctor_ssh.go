package cli

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// doctorSSHProbe runs in a box given Coop's SSH agent channel, served by a proxy over an agent
// doctor made itself: one throwaway key the proxy allows and one it must hide. The box reports its
// own OpenSSH client, what the agent lists, and whether it could empty the agent.
const doctorSSHProbe = `#!/bin/sh
echo "RESULT SSHV $(ssh -V 2>&1 | head -n 1)"
command -v ssh-add >/dev/null 2>&1 || exit 0
[ -S "$SSH_AUTH_SOCK" ] || { echo "RESULT FAIL ssh.socket"; exit 0; }
ssh-add -l 2>/dev/null | sed 's/^/KEY /'
if ssh-add -D >/dev/null 2>&1; then echo "RESULT FAIL ssh.remove_all"; else echo "RESULT PASS ssh.remove_all"; fi
`

// doctorSSHChecks is how many ordinary checks the SSH probe carries: the box's client, the keys it
// sees and the agent it cannot change.
const doctorSSHChecks = 3

// doctorSSHRun is what the SSH probe box reported, and what doctor's own agent saw afterwards.
type doctorSSHRun struct {
	failure  string   // why the box produced nothing usable; empty when it ran
	version  string   // the box's `ssh -V` line; empty when it has no client
	socket   bool     // the agent socket was there
	listed   []string // the fingerprints `ssh-add -l` printed
	allowed  string   // the key the proxy allows
	hidden   string   // the key it must not show
	removed  bool     // `ssh-add -D` succeeded in the box
	refused  bool     // the proxy recorded refusing it
	kept     bool     // doctor's agent still held both keys afterwards
	checked  bool     // the transport results above were measured
	answered bool     // the box answered at all
}

// openSSHVersion reads "OpenSSH_9.2p1 Debian-2+deb12u3, OpenSSL …" as 9 and 2.
var openSSHVersion = regexp.MustCompile(`^OpenSSH_(\d+)\.(\d+)`)

// record turns the probe's report into rows. A client older than OpenSSH 8.9 sends no
// session-bind, so the proxy refuses every sign-in it asks for; no client at all leaves the channel
// unchecked, since ssh-add came with it.
func (r doctorSSHRun) record(s *doctorSection) {
	if r.failure != "" || !r.answered {
		s.probeFailed("Could not run the SSH checks", r.failure, doctorSSHChecks)
		return
	}
	match := openSSHVersion.FindStringSubmatch(r.version)
	if match == nil {
		s.fail("The box has no OpenSSH client", "Without ssh in the box, box.ssh cannot sign in anywhere.", "Run coop build, then coop doctor.")
		s.unrun("The SSH agent channel could not be checked", doctorSSHChecks-1)
		return
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	version := fmt.Sprintf("OpenSSH %d.%d", major, minor)
	if major < 8 || major == 8 && minor < 9 {
		s.fail("The box's OpenSSH client is older than 8.9 ("+version+")",
			"It does not bind a sign-in to its server, so co:op refuses every sign-in it asks for.", "Run coop build, then coop doctor.")
	} else {
		s.pass("The box's OpenSSH client binds each sign-in to its server (" + version + ")")
	}
	switch {
	case !r.socket:
		s.probeFailed("The SSH agent socket is not mounted", "/coop/ssh/agent.sock", doctorSSHChecks-1)
		return
	case !r.checked:
		s.probeFailed("The box has no ssh-add", "Without it, the SSH agent channel cannot be checked.", doctorSSHChecks-1)
		return
	}
	switch {
	case slices.Contains(r.listed, r.hidden):
		s.fail("A box sees a key co:op's SSH agent must hide", "ssh-add -l listed a key no grant allows.", "")
	case !slices.Equal(r.listed, []string{r.allowed}):
		s.fail("A box does not see the key co:op's SSH agent allows", fmt.Sprintf("ssh-add -l listed %s.", ui.Count(len(r.listed), "key")), "")
	default:
		s.pass("A box sees only the keys co:op's SSH agent allows")
	}
	switch {
	case r.removed || !r.kept:
		s.fail("A box could remove keys from the SSH agent", "ssh-add -D reached the agent.", "")
	case !r.refused:
		s.fail("co:op's SSH agent did not record refusing ssh-add -D", "", "")
	default:
		s.pass("A box cannot remove keys from your SSH agent")
	}
}

// The SSH check needs a ready channel and a client image that includes ssh.
func doctorCheckSSH(s *doctorSection, channelReady, usingReal bool, runtimeName string, probe func() doctorSSHRun) {
	switch {
	case !channelReady:
		s.skip("SSH access not checked", fmt.Sprintf("%s isn't ready for SSH access.", runtimeTitle(runtimeName)), doctorSSHChecks)
	case !usingReal:
		s.skip("SSH access not checked", "", doctorSSHChecks)
	default:
		probe().record(s)
	}
}

// doctorSSHEvents is the proxy's record in the probe: only the refusals matter here.
type doctorSSHEvents struct {
	mu     sync.Mutex
	events []sshagent.Event
}

func (r *doctorSSHEvents) Record(ev sshagent.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *doctorSSHEvents) refused(request string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.events, func(ev sshagent.Event) bool {
		return !ev.Allowed && ev.Request == request && ev.Reason == sshagent.ReasonChangeRefused
	})
}

// runDoctorSSH serves the box the real SSH channel and proxy over an in-process agent holding two
// throwaway keys, and reads back what the box saw and what the agent still holds. Nothing touches
// the person's own agent.
func runDoctorSSH(a *app, fixture, img string) doctorSSHRun {
	keyring := agent.NewKeyring()
	var fingerprints [2]string
	for i := range fingerprints {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return doctorSSHRun{failure: sentence(err.Error())}
		}
		signer, err := ssh.NewSignerFromKey(key)
		if err != nil {
			return doctorSSHRun{failure: sentence(err.Error())}
		}
		if err := keyring.Add(agent.AddedKey{PrivateKey: key, Comment: "coop doctor"}); err != nil {
			return doctorSSHRun{failure: sentence(err.Error())}
		}
		fingerprints[i] = ssh.FingerprintSHA256(signer.PublicKey())
	}
	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return doctorSSHRun{failure: sentence(err.Error())}
	}
	host, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		return doctorSSHRun{failure: sentence(err.Error())}
	}
	events := &doctorSSHEvents{}
	dial := func() (io.ReadWriteCloser, error) {
		mine, theirs := net.Pipe()
		go func() {
			_ = agent.ServeAgent(keyring, theirs)
			_ = theirs.Close()
		}()
		return mine, nil
	}
	proxy, err := sshagent.New([]sshagent.Grant{{Host: "doctor.coop.invalid", Port: 22, UseKey: fingerprints[0],
		HostKeys: []string{networkstate.HostKeyLine(host.PublicKey())}}}, dial, events)
	if err != nil {
		return doctorSSHRun{failure: sentence(err.Error())}
	}
	probe, cleanup, err := writeProbeFile(doctorSSHProbe)
	if err != nil {
		return doctorSSHRun{failure: sentence(err.Error())}
	}
	defer cleanup()
	var out, errOut bytes.Buffer
	_, runErr := box.Run(a.cfg, a.rt, box.RunSpec{
		Image: img, Repo: fixture, Workdir: "/workspace", Cmd: []string{"sh", "/probe-ssh.sh"},
		Batch: true, Quiet: true, Stdout: &out, Stderr: &errOut,
		ExtraArgs:     []string{"-v", probe + ":/probe-ssh.sh:ro"},
		SSHAgentProbe: proxy,
	})
	keys, _ := keyring.List()
	run := readDoctorSSHProbe(out.String())
	run.allowed, run.hidden = fingerprints[0], fingerprints[1]
	run.refused, run.kept = events.refused("remove_all_identities"), len(keys) == len(fingerprints)
	if !run.answered {
		run.failure = probeReason(errOut.String(), runErr, "The SSH probe produced no output.")
	}
	return run
}

// readDoctorSSHProbe parses what the probe box printed.
func readDoctorSSHProbe(stdout string) doctorSSHRun {
	results := parseProbeResults(stdout)
	run := doctorSSHRun{version: results["SSHV"], socket: results["ssh.socket"] != "FAIL"}
	_, run.answered = results["SSHV"]
	switch results["ssh.remove_all"] {
	case "PASS":
		run.checked = true
	case "FAIL":
		run.checked, run.removed = true, true
	}
	for _, line := range strings.Split(stdout, "\n") {
		// "256 SHA256:… comment (ED25519)", as ssh-add -l prints each key.
		if fields := strings.Fields(strings.TrimPrefix(line, "KEY ")); strings.HasPrefix(line, "KEY ") && len(fields) >= 2 {
			run.listed = append(run.listed, fields[1])
		}
	}
	return run
}

// reportSSHHost adds, uncounted, why ssh in a box would find no key: no agent, one Coop cannot
// reach, or one holding no keys; and this project's box.ssh waiting for approval or naming a key
// the agent does not hold. SSH access is optional, so these warn and never fail.
func reportSSHHost(s *doctorSection, keys []sshagent.AgentKey, keysErr error, grants []networkstate.SSHGrant, pending, runs bool, projectErr error) {
	switch {
	case errors.Is(keysErr, sshagent.ErrNoAgent):
		s.add(doctorRow{outcome: doctorNote, label: "Your SSH agent is not running",
			reason: "SSH_AUTH_SOCK is not set, so ssh in a box finds no key.",
			footer: "SSH access is optional. To use it, start ssh-agent and add your key with ssh-add."})
	case keysErr != nil:
		s.add(doctorRow{outcome: doctorNote, label: "co:op could not reach your SSH agent",
			reason: "The agent at SSH_AUTH_SOCK did not answer: " + strings.TrimSuffix(ui.SafeInline(firstLine(keysErr)), ".") + "."})
	case len(keys) == 0:
		s.add(doctorRow{outcome: doctorNote, label: "Your SSH agent holds no keys",
			footer: "SSH access is optional. To use it, add your key with ssh-add."})
	}
	switch {
	case projectErr != nil:
		s.add(doctorRow{outcome: doctorNote, label: "Could not check whether box.ssh is approved", reason: sentence(firstLine(projectErr))})
	case pending && runs:
		s.add(doctorRow{outcome: doctorNote, label: "box.ssh in .agent/project.yaml waits for approval",
			reason: "Runs start with the hosts approved before, without the ones it adds.", footer: "Run coop approve."})
	case pending:
		s.add(doctorRow{outcome: doctorNote, label: "box.ssh in .agent/project.yaml waits for approval",
			reason: "Runs in this project stop until you approve it.", footer: "Run coop approve."})
	case keysErr == nil:
		for _, grant := range grants {
			if !slices.ContainsFunc(keys, func(k sshagent.AgentKey) bool { return k.Fingerprint == grant.UseKey }) {
				s.add(doctorRow{outcome: doctorNote, label: "Your SSH agent does not hold the key approved for " + grant.Host,
					details: []string{grant.UseKey}, footer: "Add it with ssh-add."})
			}
		}
	}
}

// doctorSSHHost reads the person's agent and this project's box.ssh for reportSSHHost.
func doctorSSHHost(s *doctorSection, cfg *config.Config, repo string) {
	keys, keysErr := sshagent.AgentKeys()
	var grants []networkstate.SSHGrant
	pending, runs, projectErr := false, false, error(nil)
	if repo != "" && cfg.Egress != "none" { // offline runs compare no box.ssh
		grants, pending, runs, projectErr = box.ProjectSSH(cfg, repo)
	}
	reportSSHHost(s, keys, keysErr, grants, pending, runs, projectErr)
}

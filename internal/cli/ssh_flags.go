package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/crypto/ssh"
)

// maxOneRunSSH is how many --ssh hosts one run takes, box.ssh's own bound.
const maxOneRunSSH = 16

// extractSSHFlags takes coop's --ssh values from a launch's options, before any `--`. Only coop
// run, coop shell and coop <agent> take it: a loop, an editor session or a fork runs where nobody
// answers its question, and uses box.ssh instead.
func extractSSHFlags(command string, args []string) ([]project.SSHHost, []string, error) {
	var hosts []project.SSHHost
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); {
		if args[i] == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		value, count, match, err := flagValue(args, i, "--ssh")
		if !match {
			rest = append(rest, args[i])
			i++
			continue
		}
		if err != nil {
			return nil, nil, ui.MissingRepeatableOptionValue("--ssh", command, command+" --ssh <host>[:<port>]", command+" --ssh github.com")
		}
		host, err := project.ParseSSHTarget(value)
		if err != nil {
			return nil, nil, ui.InvalidOptionValue(value, "--ssh", command, sentence(err.Error()), command+" --ssh github.com")
		}
		if !slices.ContainsFunc(hosts, func(h project.SSHHost) bool { return h.Address() == host.Address() }) {
			if len(hosts) == maxOneRunSSH {
				return nil, nil, ui.InvalidOptionValue(value, "--ssh", command,
					fmt.Sprintf("A run may use at most %d SSH hosts.", maxOneRunSSH), "List the rest under box.ssh in "+project.File)
			}
			hosts = append(hosts, host)
		}
		i += count
	}
	return hosts, rest, nil
}

// takeSSHFlags strips --ssh from a launch's options after its network flags were taken, so an
// offline run that asks for SSH is refused as the combination it is.
func (a *app) takeSSHFlags(args []string) ([]string, error) {
	command := a.launchCommand()
	hosts, rest, err := extractSSHFlags(command, args)
	if err != nil {
		return nil, err
	}
	if len(hosts) != 0 && a.network.Mode != nil && *a.network.Mode == egress.None {
		refused := ui.ConflictingOptions("--egress offline", "--ssh", command)
		refused.Cause = "--ssh needs network access. Use --egress filtered or open, or leave out --ssh."
		return nil, refused
	}
	a.ssh = hosts
	return rest, nil
}

// refuseSSHRuntime refuses --ssh before anything starts on a runtime that cannot run the agent's
// helper container.
func (a *app) refuseSSHRuntime() error {
	if len(a.ssh) == 0 || a.rt.SupportsRunLimits() || a.rt.AppleReady() {
		return nil
	}
	return &ui.UsageError{
		Headline: fmt.Sprintf("--ssh needs Docker; %s cannot run Coop's SSH agent helper", filepath.Base(a.rt.Name)),
		Cause:    "Set COOP_RUNTIME=docker, or leave out --ssh.",
	}
}

// approveOneRunSSH asks the person about each --ssh host box.ssh does not already approve, after
// admission and before any container. Typing the flag is consent to contact the server, so its host
// keys are read first and shown with the question. Nothing is saved.
func (a *app) approveOneRunSSH(spec box.RunSpec) ([]networkstate.SSHGrant, error) {
	if len(a.ssh) == 0 {
		return nil, nil
	}
	if a.cfg.Egress == "none" {
		return nil, &ui.UsageError{Headline: "--ssh needs network access",
			Cause: "This run is offline. Use --egress filtered or open, or leave out --ssh."}
	}
	approved, err := box.ApprovedSSH(a.cfg, spec)
	if err != nil {
		return nil, err
	}
	var ask []project.SSHHost
	for _, host := range a.ssh {
		if !slices.ContainsFunc(approved, func(g networkstate.SSHGrant) bool { return g.Host == host.Host && g.Port == host.Port }) {
			ask = append(ask, host)
		}
	}
	if len(ask) == 0 {
		return nil, nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	terminal := ui.IsTerminal(os.Stdin) && ui.IsTerminal(os.Stderr)
	return oneRunSSH{
		keys: sshagent.AgentKeys, scan: sshagent.ScanHostKeys, known: userKnownHosts, lookup: net.DefaultResolver.LookupHost,
		ask: func(prompt string) bool { return confirmTerminalPrompt(ctx, prompt) },
	}.approve(ctx, os.Stderr, ui.For(os.Stderr), launchSubjectName(spec.Agent), terminal, ask)
}

// launchSubjectName is how a refusal names what could not start: the agent, or the box of a raw run.
func launchSubjectName(agent string) string {
	if ag, ok := agents.Get(agent); ok && agent != "" {
		return ag.DisplayName()
	}
	return "This box"
}

// oneRunSSH is the --ssh question with its host-side reads, replaceable in tests.
type oneRunSSH struct {
	keys   func() ([]sshagent.AgentKey, error)
	scan   func(ctx context.Context, host string, port int) ([]ssh.PublicKey, error)
	known  func() (*sshagent.KnownHosts, error)
	lookup func(ctx context.Context, host string) ([]string, error) // nil: known_hosts by name only
	ask    func(string) bool
}

// oneRunScanTimeout bounds reading every --ssh host's keys; ScanHostKeys bounds each host itself.
const oneRunScanTimeout = 2 * time.Minute

func (o oneRunSSH) approve(ctx context.Context, out io.Writer, p ui.Palette, subject string, terminal bool, hosts []project.SSHHost) ([]networkstate.SSHGrant, error) {
	if !terminal {
		return nil, &ui.UsageError{
			Headline: fmt.Sprintf("%s cannot start because --ssh %s needs your answer in a terminal", subject, sshLabel(hosts[0])),
			Cause:    "Run it in a terminal, or list the host under box.ssh in " + project.File + " and run coop approve.",
		}
	}
	keys, agentErr := o.keys()
	chosen := make([]sshagent.AgentKey, len(hosts))
	for i, host := range hosts {
		key, problem := box.OneRunSSHKey(sshLabel(host), keys, agentErr)
		if problem != "" {
			return nil, &ui.UsageError{Headline: fmt.Sprintf("%s cannot start: --ssh %s has no key to use", subject, sshLabel(host)), Cause: problem}
		}
		chosen[i] = key
	}
	known, err := o.known()
	if err != nil {
		return nil, ui.CommandFailed(fmt.Sprintf("%s cannot start: Coop could not read your %s", subject, knownHostsShown), sentence(err.Error()))
	}
	scanCtx, cancel := context.WithTimeout(ctx, oneRunScanTimeout)
	defer cancel()
	var grants []networkstate.SSHGrant
	for i, host := range hosts {
		label := sshLabel(host)
		scanned, err := o.scan(scanCtx, host.Host, host.Port)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err != nil {
			return nil, ui.CommandFailed(fmt.Sprintf("Stopped: Coop could not read the host keys of %s", label), sentence(ui.SafeInline(err.Error())))
		}
		var b strings.Builder
		fmt.Fprintf(&b, "\n%s\n  %s\n", p.Bold(p.Cyan("SSH HOST KEYS")), host.Address())
		var addresses []string
		if o.lookup != nil {
			addresses, _ = o.lookup(scanCtx, host.Host) // unresolvable: known_hosts is checked by name only
		}
		offered := make([]scannedKey, 0, len(scanned))
		for _, key := range scanned {
			offered = append(offered, scannedKey{key: key, known: checkKnown(known, host.Host, addresses, host.Port, key)})
		}
		common := commonKnown(offered)
		if note := knownNote(common); note != "" {
			fmt.Fprintf(&b, "    %s\n", note)
		}
		var pins []string
		for _, k := range offered {
			key := k.key
			fmt.Fprintln(&b, scannedKeyLine(p, k, common))
			// For one run only the keys your known_hosts agrees with, or does not know, are pinned. A
			// key that differs from it needs coop approve's own question.
			if k.known.State == sshagent.KnownMatch || k.known.State == sshagent.KnownFirstUse {
				pins = append(pins, networkstate.HostKeyLine(key))
			}
		}
		fmt.Fprintf(&b, "  key  %s, as any user\n", sshKeyText(chosen[i], true))
		fmt.Fprintf(&b, "\n  %s\n", p.Dim(sshSessionReach))
		if _, err := io.WriteString(out, b.String()); err != nil {
			return nil, err
		}
		if len(pins) == 0 {
			return nil, ui.CommandFailed(fmt.Sprintf("Stopped: SSH to %s was not allowed.", label),
				"Its server offered no host key Coop can pin for one run. Review it with box.ssh and coop approve.")
		}
		if !o.ask(fmt.Sprintf("Allow SSH sign-ins to %s for this run?", label)) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, ui.CommandFailed(fmt.Sprintf("Stopped: SSH to %s was not allowed.", label), "")
		}
		grants = append(grants, networkstate.SSHGrant{Host: host.Host, Port: host.Port, UseKey: chosen[i].Fingerprint, HostKeys: pins})
	}
	return networkstate.CanonicalSSH(grants)
}

// sshLabel is how a question names a host: its name, with the port when it is not 22.
func sshLabel(host project.SSHHost) string {
	if host.Port == project.DefaultSSHPort {
		return host.Host
	}
	return host.Address()
}

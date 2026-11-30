package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/crypto/ssh"
)

// sshApproval is the box.ssh half of `coop approve`: the plan the review shows, then — only after
// the person's yes — reading the servers' host keys and asking to trust them. A host left unsettled
// stays out of the approval, so it stays pending.
type sshApproval struct {
	plan   box.SSHPlan
	grants []networkstate.SSHGrant // what a commit stores now
	use    func([]networkstate.SSHGrant) error
	ask    func(string) bool
	scan   func(ctx context.Context, host string, port int) ([]ssh.PublicKey, error)
	known  func() (*sshagent.KnownHosts, error)
	// unsettled is each host left out of the approval and why, for the closing line.
	unsettled []sshUnsettled
}

type sshUnsettled struct{ address, why string }

const (
	sshNeedsHostKey = "still needs a trusted host key"
	sshNeedsKey     = "needs key: in " + ".agent/project.yaml"
	sshSessionReach = "A sign-in opens a whole session: on a server, a shell and that server's network reach\n  (ssh -D, -L, -W, ProxyJump). Every server with the same host key is covered."
	sshTrustPrompt  = "Trust these host keys?"
	knownHostsShown = "~/.ssh/known_hosts"
)

// projectSSHApproval wires a real review to the person's terminal, their agent-free host key reads
// and their own known_hosts.
func projectSSHApproval(review *box.ProjectNetworkApproval, ask func(string) bool) *sshApproval {
	return &sshApproval{plan: review.SSHPlan(), grants: review.SSHGrants(), use: review.UseSSH, ask: ask,
		scan: sshagent.ScanHostKeys, known: userKnownHosts}
}

func userKnownHosts() (*sshagent.KnownHosts, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return sshagent.OpenKnownHosts(filepath.Join(home, ".ssh", "known_hosts"))
}

// writeSSHChange shows each box.ssh host before any question: where, as whom, with which client key,
// and whether its server's keys are still to be read; then, once, how far one sign-in reaches.
func writeSSHChange(w io.Writer, p ui.Palette, plan box.SSHPlan) {
	if len(plan.Entries) == 0 && len(plan.Removed) == 0 {
		return
	}
	var rows []netRuleRow
	for _, entry := range plan.Entries {
		rows = append(rows, netRuleRow{marker: sshMarker(entry)})
	}
	for range plan.Removed {
		rows = append(rows, netRuleRow{marker: "-"})
	}
	fmt.Fprintf(w, "\n%s%s\n", p.Bold(p.Cyan("SSH")), netRuleLegend(p, rows))
	for _, entry := range plan.Entries {
		head := "  " + sshMarker(entry) + " " + sshHostLine(entry.Request)
		if entry.Changed {
			head = p.Yellow(head)
		}
		fmt.Fprintln(w, head)
		if entry.KeyProblem != "" {
			fmt.Fprintln(w, p.Red(indentLines(entry.KeyProblem, "      ")))
			continue
		}
		fmt.Fprintf(w, "      key %s\n", sshKeyText(entry.Key, entry.Held))
		if entry.KeyNote != "" {
			fmt.Fprintln(w, indentLines(entry.KeyNote, "      "))
		}
		if entry.Request.Always {
			fmt.Fprintln(w, "      asks before every sign-in")
		}
		if entry.NeedsHostKeys() {
			fmt.Fprintln(w, "      host key: read from the server when you approve")
		}
	}
	for _, grant := range plan.Removed {
		fmt.Fprintln(w, p.Dim("  - "+sshHostLine(grant)))
	}
	if len(plan.Entries) != 0 {
		fmt.Fprintf(w, "  %s\n", sshSessionReach)
	}
}

func sshMarker(entry box.SSHPlanEntry) string {
	if entry.Changed {
		return "+"
	}
	return " "
}

func sshHostLine(grant networkstate.SSHGrant) string {
	user := "any user"
	if grant.User != "" {
		user = ui.SafeInline(grant.User)
	}
	return grant.Address() + " as " + user
}

func sshKeyText(key sshagent.AgentKey, held bool) string {
	if !held {
		return key.Fingerprint + " (not in your SSH agent now)"
	}
	return fmt.Sprintf("%s %s (%s)", key.Fingerprint, ui.SafeInline(key.Comment), key.Type)
}

func indentLines(text, pad string) string {
	return pad + strings.ReplaceAll(text, "\n", "\n"+pad)
}

// settle runs after the person approved the review. It offers each re-pick, then reads the host keys
// of the hosts that need them, shows them against known_hosts and asks to trust them; a key that
// differs from known_hosts needs its own yes. What it settles replaces the review's SSH grants.
func (s *sshApproval) settle(ctx context.Context, out io.Writer, p ui.Palette) error {
	byAddress := map[string]networkstate.SSHGrant{}
	for _, grant := range s.grants {
		byAddress[grant.Address()] = grant
	}
	changed := false
	var scan []box.SSHPlanEntry
	for _, entry := range s.plan.Entries {
		switch {
		case entry.KeyProblem != "":
			s.unsettled = append(s.unsettled, sshUnsettled{entry.Request.Address(), sshNeedsKey})
			continue
		case entry.KeyNote != "":
			fmt.Fprintln(out, indentLines(entry.KeyNote, ""))
		}
		if entry.Repick != nil && ctx.Err() == nil {
			prompt := fmt.Sprintf("%s uses %s, which your SSH agent no longer holds. Use %s (%s), the one key it holds now?",
				entry.Label(), entry.Key.Fingerprint, entry.Repick.Fingerprint, ui.SafeInline(entry.Repick.Comment))
			if s.ask(prompt) {
				if grant, ok := byAddress[entry.Request.Address()]; ok {
					grant.UseKey = entry.Repick.Fingerprint
					byAddress[entry.Request.Address()] = grant
				}
				entry.Key = *entry.Repick
				changed = true
			}
		}
		if entry.NeedsHostKeys() {
			scan = append(scan, entry)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(scan) != 0 {
		pinned, err := s.trustHostKeys(ctx, out, p, scan)
		if err != nil {
			return err
		}
		for _, entry := range scan {
			if keys := pinned[entry.Request.Address()]; len(keys) != 0 {
				byAddress[entry.Request.Address()] = entry.Grant(entry.Key.Fingerprint, keys)
				changed = true
			} else {
				s.unsettled = append(s.unsettled, sshUnsettled{entry.Request.Address(), sshNeedsHostKey})
			}
		}
	}
	if !changed {
		return nil
	}
	grants := make([]networkstate.SSHGrant, 0, len(byAddress))
	for _, grant := range byAddress {
		grants = append(grants, grant)
	}
	if err := s.use(grants); err != nil {
		return err
	}
	s.grants = grants
	return nil
}

// scannedKey is one host key read from a server, and how it compares with known_hosts.
type scannedKey struct {
	key   ssh.PublicKey
	known sshagent.KnownHostKey
}

// trustHostKeys reads each host's keys, prints them, and returns the keys the person trusted per
// host. A key matching known_hosts or new to it is covered by the one general question; a key that
// differs from known_hosts never is.
func (s *sshApproval) trustHostKeys(ctx context.Context, out io.Writer, p ui.Palette, entries []box.SSHPlanEntry) (map[string][]string, error) {
	known, err := s.known()
	if err != nil {
		fmt.Fprintf(out, "Coop could not read your %s, so it pinned no new host key: %v\n", knownHostsShown, err)
		return nil, nil
	}
	scanned := map[string][]scannedKey{}
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", p.Bold(p.Cyan("SSH HOST KEYS")))
	general, conflicts := false, []box.SSHPlanEntry{}
	for _, entry := range entries {
		address := entry.Request.Address()
		fmt.Fprintf(&b, "  %s\n", address)
		keys, err := s.scan(ctx, entry.Request.Host, entry.Request.Port)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err != nil {
			fmt.Fprintf(&b, "%s\n", p.Red("    "+ui.SafeInline(err.Error())))
			continue
		}
		var offered []scannedKey
		for _, key := range keys {
			if entry.Request.HostKey != "" && ssh.FingerprintSHA256(key) != entry.Request.HostKey {
				continue
			}
			offered = append(offered, scannedKey{key: key, known: known.Check(entry.Request.Host, entry.Request.Port, key)})
		}
		if len(offered) == 0 {
			fmt.Fprintf(&b, "%s\n", p.Red(fmt.Sprintf("    %s did not offer a host key with fingerprint %s — check host_key in %s with the server's owner",
				address, entry.Request.HostKey, ".agent/project.yaml")))
			continue
		}
		differs := false
		for _, k := range offered {
			fmt.Fprintln(&b, scannedKeyLine(p, k))
			switch k.known.State {
			case sshagent.KnownMatch, sshagent.KnownFirstUse:
				general = true
			case sshagent.KnownDifferent:
				differs = true
			}
		}
		if differs {
			conflicts = append(conflicts, entry)
		}
		scanned[address] = offered
	}
	if _, err := io.WriteString(out, b.String()); err != nil {
		return nil, err
	}
	pinned := map[string][]string{}
	if general {
		if !s.ask(sshTrustPrompt) || ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for address, keys := range scanned {
			for _, k := range keys {
				if k.known.State == sshagent.KnownMatch || k.known.State == sshagent.KnownFirstUse {
					pinned[address] = append(pinned[address], networkstate.HostKeyLine(k.key))
				}
			}
		}
	}
	for _, entry := range conflicts {
		address := entry.Request.Address()
		prompt := fmt.Sprintf("Pin the key that differs from your known_hosts for %s? Only if its owner told you it changed.", address)
		if !s.ask(prompt) || ctx.Err() != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			continue
		}
		for _, k := range scanned[address] {
			if k.known.State == sshagent.KnownDifferent {
				pinned[address] = append(pinned[address], networkstate.HostKeyLine(k.key))
			}
		}
	}
	return pinned, nil
}

func scannedKeyLine(p ui.Palette, k scannedKey) string {
	head := fmt.Sprintf("    %-9s%s  ", sshagent.KeyTypeName(k.key.Type()), ssh.FingerprintSHA256(k.key))
	switch k.known.State {
	case sshagent.KnownMatch:
		return head + "matches your " + knownHostsShown
	case sshagent.KnownFirstUse:
		return head + "first use: compare it with the fingerprint the server's owner publishes"
	case sshagent.KnownDifferent:
		return p.Red(fmt.Sprintf("%sDIFFERENT from the key in your %s (%s, line %d)", head, knownHostsShown, k.known.Want, k.known.Line))
	case sshagent.KnownOtherType:
		return p.Dim(head + "not pinned: your " + knownHostsShown + " knows this server by other keys")
	default:
		return p.Red(head + "not pinned: revoked in your " + knownHostsShown)
	}
}

// approvedExcept is the closing line when some box.ssh hosts were left out of the approval.
func approvedExcept(unsettled []sshUnsettled) []string {
	var lines []string
	for _, why := range []string{sshNeedsHostKey, sshNeedsKey} {
		var addresses []string
		for _, u := range unsettled {
			if u.why == why {
				addresses = append(addresses, u.address)
			}
		}
		if len(addresses) == 0 {
			continue
		}
		slices.Sort(addresses)
		text, object := why, "it"
		if len(addresses) > 1 {
			text, object = strings.Replace(why, "needs", "need", 1), "them"
		}
		lines = append(lines, fmt.Sprintf("Approved, except SSH to %s, which %s. Runs stop until you approve %s.", joinAnd(addresses), text, object))
	}
	return lines
}

func joinAnd(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

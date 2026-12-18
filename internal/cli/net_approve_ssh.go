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
	// lookup resolves a host name, so known_hosts entries made by IP address count too; nil skips it.
	lookup func(ctx context.Context, host string) ([]string, error)
	// unsettled is each host left out of the approval and why, for the closing line.
	unsettled []sshUnsettled
}

type sshUnsettled struct{ address, why string }

const (
	sshNeedsHostKey = "still needs a trusted host key"
	sshNeedsKey     = "needs key: in " + ".agent/project.yaml"
	sshSessionReach = "A sign-in opens a whole session: a shell on the server and its network reach\n  (ssh -D, -L, -W, ProxyJump). Every server with the same host key is covered too."
	sshTrustPrompt  = "Trust these host keys?"
	knownHostsShown = "~/.ssh/known_hosts"
)

// projectSSHApproval wires a real review to the person's terminal, their agent-free host key reads
// and their own known_hosts.
func projectSSHApproval(review *box.ProjectNetworkApproval, ask func(string) bool) *sshApproval {
	return &sshApproval{plan: review.SSHPlan(), grants: review.SSHGrants(), use: review.UseSSH, ask: ask,
		scan: sshScanHostKeys, known: sshKnownHosts, lookup: sshLookupHost}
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
		fmt.Fprintf(w, "      key  %s\n", sshKeyText(entry.Key, entry.Held))
		if entry.KeyNote != "" {
			fmt.Fprintln(w, indentLines(entry.KeyNote, "      "))
		}
		if entry.NeedsHostKeys() {
			fmt.Fprintln(w, "      host keys are read from the server after you approve")
		}
	}
	for _, grant := range plan.Removed {
		fmt.Fprintln(w, p.Dim("  - "+sshHostLine(grant)))
	}
	if len(plan.Entries) != 0 {
		fmt.Fprintf(w, "\n  %s\n", p.Dim(sshSessionReach))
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
	text := key.Type + " " + key.Fingerprint
	if comment := homeRelative(ui.SafeInline(key.Comment)); comment != "" {
		text += "  " + comment
	}
	return text
}

// homeRelative shortens a key comment that is a path in the person's home folder to ~/….
func homeRelative(comment string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rest, ok := strings.CutPrefix(comment, home+string(filepath.Separator)); ok {
			return "~/" + rest
		}
	}
	return comment
}

func indentLines(text, pad string) string {
	return pad + strings.ReplaceAll(text, "\n", "\n"+pad)
}

// sshAnswers is a person's answers to the box.ssh questions asked after the yes, by host address.
type sshAnswers struct {
	useAgentKey  map[string]bool // use the one key the SSH agent holds now
	trust        bool            // the host keys that match known_hosts or are new to it
	trustChanged map[string]bool // also the host keys that differ from known_hosts
}

// settle runs after the person approved the review. It offers each re-pick, then reads the host keys
// of the hosts that need them, shows them against known_hosts and asks to trust them; a key that
// differs from known_hosts needs its own yes. What it settles replaces the review's SSH grants.
func (s *sshApproval) settle(ctx context.Context, out io.Writer, p ui.Palette) error {
	answers := sshAnswers{useAgentKey: map[string]bool{}, trustChanged: map[string]bool{}}
	var scan []box.SSHPlanEntry
	for _, entry := range s.plan.Entries {
		switch {
		case entry.KeyProblem != "":
			continue
		case entry.KeyNote != "":
			fmt.Fprintln(out, indentLines(entry.KeyNote, ""))
		}
		if entry.Repick != nil && ctx.Err() == nil {
			prompt := fmt.Sprintf("%s uses %s, which your SSH agent no longer holds. Use %s (%s), the one key it holds now?",
				entry.Label(), entry.Key.Fingerprint, entry.Repick.Fingerprint, ui.SafeInline(entry.Repick.Comment))
			answers.useAgentKey[entry.Request.Address()] = s.ask(prompt)
		}
		if entry.NeedsHostKeys() {
			scan = append(scan, entry)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var hosts []sshHostKeys
	if len(scan) != 0 {
		var err error
		if hosts, err = s.trustHostKeys(ctx, out, p, scan, &answers); err != nil {
			return err
		}
	}
	return s.apply(hosts, answers)
}

// apply settles the plan with the person's answers and the host keys read for it, and replaces the
// review's SSH grants with the result. A host left unsettled stays out of the approval.
func (s *sshApproval) apply(hosts []sshHostKeys, answers sshAnswers) error {
	byAddress := map[string]networkstate.SSHGrant{}
	for _, grant := range s.grants {
		byAddress[grant.Address()] = grant
	}
	read := map[string]sshHostKeys{}
	for _, host := range hosts {
		read[host.entry.Request.Address()] = host
	}
	changed := false
	for _, entry := range s.plan.Entries {
		address := entry.Request.Address()
		if entry.KeyProblem != "" {
			s.unsettled = append(s.unsettled, sshUnsettled{address, sshNeedsKey})
			continue
		}
		if entry.Repick != nil && answers.useAgentKey[address] {
			if grant, ok := byAddress[address]; ok {
				grant.UseKey = entry.Repick.Fingerprint
				byAddress[address] = grant
			}
			entry.Key = *entry.Repick
			changed = true
		}
		if !entry.NeedsHostKeys() {
			continue
		}
		if keys := pinHostKeys(read[address], answers); len(keys) != 0 {
			byAddress[address] = entry.Grant(entry.Key.Fingerprint, keys)
			changed = true
		} else {
			s.unsettled = append(s.unsettled, sshUnsettled{address, sshNeedsHostKey})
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

// pinHostKeys is the keys of one server the answers trust: those that match known_hosts or are new to
// it with the general yes, then those that differ only with their own.
func pinHostKeys(host sshHostKeys, answers sshAnswers) []string {
	var pinned []string
	for _, k := range host.offered {
		if answers.trust && (k.known.State == sshagent.KnownMatch || k.known.State == sshagent.KnownFirstUse) {
			pinned = append(pinned, networkstate.HostKeyLine(k.key))
		}
	}
	for _, k := range host.offered {
		if answers.trustChanged[host.entry.Request.Address()] && k.known.State == sshagent.KnownDifferent {
			pinned = append(pinned, networkstate.HostKeyLine(k.key))
		}
	}
	return pinned
}

// scannedKey is one host key read from a server, and how it compares with known_hosts.
type scannedKey struct {
	key   ssh.PublicKey
	known sshagent.KnownHostKey
}

// sshHostKeys is what reading one server's host keys found: the keys it offered, each compared with
// known_hosts, or why none of its keys can be trusted.
type sshHostKeys struct {
	entry   box.SSHPlanEntry
	offered []scannedKey
	problem string
}

// readHostKeys reads the host keys of each entry's server. knownErr is why known_hosts could not be
// read; no server is then contacted, since no key could be compared with it.
func (s *sshApproval) readHostKeys(ctx context.Context, entries []box.SSHPlanEntry) (hosts []sshHostKeys, knownErr, err error) {
	known, knownErr := s.known()
	if knownErr != nil {
		return nil, knownErr, nil
	}
	for _, entry := range entries {
		host := sshHostKeys{entry: entry}
		keys, err := s.scan(ctx, entry.Request.Host, entry.Request.Port)
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if err != nil {
			host.problem = ui.SafeInline(err.Error())
			hosts = append(hosts, host)
			continue
		}
		var addresses []string
		if s.lookup != nil {
			addresses, _ = s.lookup(ctx, entry.Request.Host) // unresolvable: known_hosts is checked by name only
		}
		for _, key := range keys {
			if entry.Request.HostKey != "" && ssh.FingerprintSHA256(key) != entry.Request.HostKey {
				continue
			}
			host.offered = append(host.offered, scannedKey{key: key, known: checkKnown(known, entry.Request.Host, addresses, entry.Request.Port, key)})
		}
		if len(host.offered) == 0 {
			host.problem = fmt.Sprintf("%s did not offer a host key with fingerprint %s — check host_key in %s with the server's owner",
				entry.Request.Address(), entry.Request.HostKey, ".agent/project.yaml")
		}
		hosts = append(hosts, host)
	}
	return hosts, nil, nil
}

// trustHostKeys reads each host's keys, prints them, and asks which to trust. A key matching
// known_hosts or new to it is covered by the one general question; a key that differs from
// known_hosts never is.
func (s *sshApproval) trustHostKeys(ctx context.Context, out io.Writer, p ui.Palette, entries []box.SSHPlanEntry, answers *sshAnswers) ([]sshHostKeys, error) {
	hosts, knownErr, err := s.readHostKeys(ctx, entries)
	if err != nil {
		return nil, err
	}
	if knownErr != nil {
		fmt.Fprintf(out, "co:op could not read your %s, so it pinned no new host key: %v\n", knownHostsShown, knownErr)
		return nil, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", p.Bold(p.Cyan("SSH HOST KEYS")))
	general, conflicts := false, []string{}
	for _, host := range hosts {
		address := host.entry.Request.Address()
		fmt.Fprintf(&b, "  %s\n", address)
		if host.problem != "" {
			fmt.Fprintf(&b, "%s\n", p.Red("    "+host.problem))
			continue
		}
		differs := false
		common := commonKnown(host.offered)
		if note := knownNote(common); note != "" {
			fmt.Fprintf(&b, "    %s\n", note)
		}
		for _, k := range host.offered {
			fmt.Fprintln(&b, scannedKeyLine(p, k, common))
			switch k.known.State {
			case sshagent.KnownMatch, sshagent.KnownFirstUse:
				general = true
			case sshagent.KnownDifferent:
				differs = true
			}
		}
		if differs {
			conflicts = append(conflicts, address)
		}
	}
	if _, err := io.WriteString(out, b.String()); err != nil {
		return nil, err
	}
	if general {
		if answers.trust = s.ask(sshTrustPrompt); !answers.trust || ctx.Err() != nil {
			answers.trust = false
			return hosts, ctx.Err()
		}
	}
	for _, address := range conflicts {
		answers.trustChanged[address] = s.ask(sshChangedKeyPrompt(address))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return hosts, nil
}

func sshChangedKeyPrompt(address string) string {
	return fmt.Sprintf("Pin the key that differs from your known_hosts for %s? Only if its owner told you it changed.", address)
}

// checkKnown looks a scanned key up in known_hosts by the host name, then by each address the name
// resolves to: a server first reached by IP is known under that IP. A name entry decides first.
func checkKnown(known *sshagent.KnownHosts, host string, addresses []string, port int, key ssh.PublicKey) sshagent.KnownHostKey {
	result := known.Check(host, port, key)
	if result.State != sshagent.KnownFirstUse {
		return result
	}
	for _, address := range addresses {
		if byAddress := known.Check(address, port, key); byAddress.State != sshagent.KnownFirstUse {
			byAddress.Via = address
			return byAddress
		}
	}
	return result
}

// commonKnown is the state every offered key shares, so the host line says it once; ok is false when
// the keys differ.
type knownSummary struct {
	state sshagent.KnownState
	via   string
	ok    bool
}

func commonKnown(keys []scannedKey) knownSummary {
	if len(keys) == 0 {
		return knownSummary{}
	}
	first := keys[0].known
	for _, k := range keys[1:] {
		if k.known.State != first.State || k.known.Via != first.Via {
			return knownSummary{}
		}
	}
	return knownSummary{state: first.State, via: first.Via, ok: true}
}

func knownNote(common knownSummary) string {
	if !common.ok {
		return ""
	}
	switch common.state {
	case sshagent.KnownMatch:
		if common.via != "" {
			return "✓ match your " + knownHostsShown + " (as " + common.via + ")"
		}
		return "✓ match your " + knownHostsShown
	case sshagent.KnownFirstUse:
		return "New to your " + knownHostsShown + ": compare them with the fingerprints the server's owner publishes."
	}
	return ""
}

func scannedKeyLine(p ui.Palette, k scannedKey, common knownSummary) string {
	head := fmt.Sprintf("    %-9s%s", sshagent.KeyTypeName(k.key.Type()), ssh.FingerprintSHA256(k.key))
	if common.ok && (common.state == sshagent.KnownMatch || common.state == sshagent.KnownFirstUse) {
		return head
	}
	head += "  "
	via := ""
	if k.known.Via != "" {
		via = " (as " + k.known.Via + ")"
	}
	switch k.known.State {
	case sshagent.KnownMatch:
		return head + "matches your " + knownHostsShown + via
	case sshagent.KnownFirstUse:
		return head + "new to your " + knownHostsShown
	case sshagent.KnownDifferent:
		return p.Red(fmt.Sprintf("%sDIFFERENT from the key in your %s%s (%s, line %d)", head, knownHostsShown, via, k.known.Want, k.known.Line))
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

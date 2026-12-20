package box

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A denial has to explain itself where it happened. These bounds keep that
// explanation one screen, not a log: an agent can generate arbitrarily many
// distinct denied names, and the retained detail ring is bounded anyway.
const (
	maxSummaryDenials = 6
	maxSummaryAlerts  = 3
	maxNoteGrants     = 8
)

// NetworkReport is the end-of-run networking summary for one filtered run. It
// reports only what was observed: a missing counter is unknown, never zero, and
// an empty detail list is not proof that nothing was refused.
//
// It is exported because a run coop does not print for — a loop iteration, any
// batch embedding — still has to surface a refusal in ITS own output, through
// RunSpec.OnNetworkReport.
type NetworkReport struct {
	RunID   string
	Denials []NetworkDenial
	Omitted int
	Allowed string
	// RawPackets is the kernel's tally of refused raw packets (0 when nothing was
	// refused OR nothing was measured). They are counted, never attributed: the
	// filter drops them without recording a destination. Raw and RawAdvice say so
	// in the words `coop net inspect` uses.
	RawPackets uint64
	Raw        string
	RawAdvice  string
	// Gateway counts the refusals at Coop's OWN listeners — a connection dialed
	// straight at the guard, a frame its DNS listener could not read as a query.
	// They are kept apart from Denials because they name no destination: folding
	// them in would report Coop's own plumbing as somewhere the box could not
	// reach (networkreport.LocalRefusal).
	Gateway int
	Alerts  []string
	// Event is the evidence id `coop net blocked --run` can open, when one was retained. It is
	// never a slow sign-in read, which leaves a person nothing to change.
	Event    string
	Truncate bool
}

// NetworkDenial is one refused destination as the retained evidence recorded
// it: where the box tried to go, where the refusal was seen, and how many
// attempts that grouped. The count stays a number so a caller that aggregates
// across runs — the loop's closing summary — never has to parse a rendered line.
type NetworkDenial struct {
	Destination string
	// Name is the destination only when the evidence actually named it. A lookup
	// command built from a withheld or absent name cannot run, so a caller that
	// offers one uses this rather than Destination.
	Name  string
	Basis string // dns | tls | socket | admission | unknown
	Count int
	// SlowSignIn marks a destination whose every refusal came from Coop's credential broker while
	// the host was slow to read the agent's sign-in (slowSignInRead). No rule refused it and the
	// provider stays allowed, so a caller words it apart and offers nothing to look up or approve.
	SlowSignIn bool
}

func (d NetworkDenial) String() string {
	line := d.Destination + " (" + d.Basis + ")"
	if d.Count > 1 {
		line += " ×" + strconv.Itoa(d.Count)
	}
	return line
}

// Quiet reports a run that never reached the boundary. Nothing refused and no
// alert costs one dim line at most — never a block, and never a line per
// iteration in an overnight drain. A refused raw packet has no destination to
// list, but it IS the boundary being hit: reporting "nothing was refused" over
// a nonzero kernel counter would be the one thing this summary must never say.
func (r NetworkReport) Quiet() bool {
	return len(r.Denials) == 0 && len(r.Alerts) == 0 && r.RawPackets == 0 && r.Gateway == 0
}

// networkRunReport folds a run's retained evidence into the lines a human reads
// when their box could not reach something. Denials are grouped by destination
// and kind so one refused name that retried forty times is one line.
func networkRunReport(runID string, snapshot networkview.Snapshot) NetworkReport {
	out := NetworkReport{RunID: runID, Truncate: snapshot.Loss.DetailTruncated}
	groups := map[string]*NetworkDenial{}
	var ordered []*NetworkDenial // first-seen order, which is the order evidence arrived
	first, drafted := "", ""
	var remote []networkview.Denial
	for _, denial := range snapshot.Denials {
		if networkreport.LocalRefusal(denial) {
			out.Gateway++
			continue
		}
		remote = append(remote, denial)
		basis := denialBasis(denial.Kind)
		where := denial.Name
		if where == "" {
			where = denial.Peer
		}
		if where == "" {
			where = "name withheld"
		}
		slow := slowSignInRead(denial)
		// Event points at a refusal a person can act on, so never at a slow sign-in read.
		if first == "" && !slow {
			first = denial.ID
		}
		// An event that already carries a draft rule is the one worth opening:
		// it is the refusal a human could actually act on.
		if drafted == "" && denial.Candidate != nil {
			drafted = denial.ID
		}
		key := basis + "\x00" + where
		if existing, ok := groups[key]; ok {
			existing.Count++
			// One refusal for any other reason makes the destination a real block.
			existing.SlowSignIn = existing.SlowSignIn && slow
			continue
		}
		group := &NetworkDenial{Destination: where, Name: denial.Name, Basis: basis, Count: 1, SlowSignIn: slow}
		groups[key] = group
		ordered = append(ordered, group)
	}
	if out.Event = drafted; out.Event == "" {
		out.Event = first
	}
	shown := 0
	for _, g := range ordered {
		// Slow sign-in reads name only the broker's own provider origins, a short fixed list, so they
		// are always kept and never push a blocked destination out of the bound.
		if !g.SlowSignIn {
			if shown == maxSummaryDenials {
				out.Omitted++
				continue
			}
			shown++
		}
		out.Denials = append(out.Denials, *g)
	}
	out.Allowed = allowedTraffic(snapshot.Counters)
	if snapshot.Counters != nil && snapshot.Counters.DeniedPackets != nil {
		out.RawPackets = uint64(*snapshot.Counters.DeniedPackets)
		out.Raw, out.RawAdvice = networkreport.PacketTally(remote, out.RawPackets)
	}
	for i, alert := range snapshot.Alerts {
		if i >= maxSummaryAlerts {
			break
		}
		out.Alerts = append(out.Alerts, networkreport.AlertText(alert))
	}
	return out
}

// NetworkDenialBasis is denialBasis for the session evidence export, so a fleet
// controller groups refusals by the same words `coop net` prints.
func NetworkDenialBasis(kind string) string { return denialBasis(kind) }

// denialBasis translates one retained event kind into the word a human uses for
// where the refusal was seen. It never invents a transport the evidence did not
// carry: a refused DNS query observed no port and no connection.
func denialBasis(kind string) string {
	switch kind {
	case "tls_denied":
		return "tls"
	case "dns_denied":
		return "dns"
	case "ssh_denied":
		return "ssh"
	case "direct_tcp_attempt":
		return "socket"
	case "admission_failed":
		return "admission"
	default:
		return "unknown"
	}
}

// slowSignInRead reports a refusal the credential broker made only because a read of the agent's
// sign-in did not finish in time on a busy host (networkgateway's errNativeAccessUnsettled). The
// broker refuses just the requests that read overlaps and keeps the provider allowed.
func slowSignInRead(d networkview.Denial) bool {
	return d.Kind == "admission_failed" && d.Reason == "native_account_unavailable"
}

func allowedTraffic(counters *networkview.Counters) string {
	if counters == nil {
		return "allowed: UNKNOWN — nothing was recorded for this run"
	}
	return fmt.Sprintf("allowed: %s, %s sent, %s received",
		networkreport.ConnectionCount(counters.Connections), networkreport.ByteCount(counters.SentBytes), networkreport.ByteCount(counters.ReceivedBytes))
}

func (f *filteredExecution) started() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mainStarted
}

// All callers receive the retained evidence after cleanup. Only an
// interactive run that reached its workload prints the same projection as
// coop net inspect. The stop sentence requires confirmed removal.
func (s *launchSections) networkResult(record networkstate.Execution, policy egress.Snapshot, deliver func(NetworkReport), started bool, stopped string) {
	if record.ID == "" {
		return
	}
	if deliver != nil {
		snapshot := record.Snapshot
		if record.Receipt != nil {
			snapshot = record.Receipt.Snapshot
		}
		deliver(networkRunReport(record.ID, snapshot))
	}
	if !s.interactive || !started {
		return
	}
	s.stopped(stopped)
	inspection, err := networkstate.InspectExecution(record, time.Now(), true)
	if err != nil {
		ui.Warn("network run %s: %v — 'coop net inspect %s' reads the record", networkreport.ShortID(record.ID), err, networkreport.ShortID(record.ID))
		return
	}
	// The supervisor ran this policy, so its raw rows are named from it, as `coop net inspect` names
	// them from the stored copy.
	inspection.AddressRules = networkstate.AddressRules(policy)
	// One blank line separates the stop sentence from the stats block.
	fmt.Fprintln(os.Stderr)
	networkreport.WriteRun(os.Stderr, ui.For(os.Stderr), networkreport.View{ID: record.ID, Inline: true}, inspection)
}

// networkInstructionNote is the Network section every agent in a filtered box
// receives up front. Whatever the box may reach is fully known before it
// starts, so stating it costs a few lines once instead of a turn spent
// rediscovering the boundary by being refused. A controller job's rules come with the job alone,
// so its agent is not told to edit a project file or ask for an approval that cannot change them.
func networkInstructionNote(policy egress.Snapshot, controllerJob bool) string {
	if policy.Mode != egress.Filtered {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n# Network (coop restricted egress) — this list is the whole truth\n")
	b.WriteString("This box can reach ONLY these destinations. Everything else is refused at its boundary,\n")
	b.WriteString("and a refusal is that rule — not a broken tool, a dead host or a DNS fault. Don't work around it.\n")
	destinations, omitted := noteDestinations(policy)
	// A signed-in account's provider is reached through Coop's broker, not a rule, so no grant names
	// it; without this line the list can be empty and read as "nothing at all".
	if !slices.ContainsFunc(policy.Grants, func(grant egress.Grant) bool {
		return slices.ContainsFunc(grant.Origins, func(origin egress.Origin) bool { return origin.Kind == "provider" })
	}) {
		destinations = append([]string{"the agent's own provider, which co:op reaches for it"}, destinations...)
	}
	for _, line := range destinations {
		b.WriteString("- " + line + "\n")
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "- … and %d more allowed destination(s)\n", omitted)
	}
	if controllerJob {
		b.WriteString("These rules came with this job; nothing in here can allow another one.\n")
		return b.String()
	}
	b.WriteString("To ask for another one, add it under box.egress_rules in .agent/project.yaml and ask the\n")
	b.WriteString("human to run \"coop approve\" on the host — nothing in here can allow it.\n")
	return b.String()
}

// noteDestinations lists what the agent may reach in the words it would use: a
// named grant by name, a provider's maintained core bundle as one line. The
// exact hostnames of a provider bundle are the release's business, not context
// the agent pays for on every turn.
func noteDestinations(policy egress.Snapshot) ([]string, int) {
	var named, summarized []string
	for _, grant := range policy.Grants {
		text := NetworkGrantText(grant)
		switch {
		case text == "":
		case text == NetworkRuleText(grant.Rule):
			if !slices.Contains(named, text) {
				named = append(named, text)
			}
		case !slices.Contains(summarized, text):
			summarized = append(summarized, text)
		}
	}
	slices.Sort(named)
	slices.Sort(summarized)
	all := append(named, summarized...)
	if len(all) > maxNoteGrants {
		return all[:maxNoteGrants], len(all) - maxNoteGrants
	}
	return all, 0
}

// NetworkGrantText is the ONE renderer for a grant a human reads: an
// automatically derived grant by the name of what derived it, everything else
// as the rule it came from. Callers that hold a bare rule — a diff, a drafted
// suggestion — use NetworkRuleText directly.
func NetworkGrantText(grant egress.Grant) string {
	for _, origin := range grant.Origins {
		switch origin.Kind {
		case "provider":
			if origin.Provider != "" {
				return origin.Provider + " core endpoints"
			}
			return "provider core endpoints"
		case "mcp":
			return "the MCP servers coop set up for this box"
		}
	}
	return NetworkRuleText(grant.Rule)
}

// NetworkRuleText renders one rule the way its YAML reads, so what a human
// approves, what a box is told and what a suggestion drafts all say the same
// thing. Values are already normalized ASCII by the rule grammar.
func NetworkRuleText(rule egress.Rule) string {
	var b strings.Builder
	switch {
	case rule.To.Domain != "":
		b.WriteString(rule.To.Domain)
	case rule.To.IP != "":
		b.WriteString(rule.To.IP)
	case rule.To.CIDR != "":
		b.WriteString(rule.To.CIDR)
	case rule.To.Service != "":
		b.WriteString("service " + rule.To.Service)
	case rule.To.Provider != "":
		b.WriteString(rule.To.Provider)
		if len(rule.To.Features) != 0 {
			b.WriteString(" features " + strings.Join(rule.To.Features, ","))
		}
		return b.String()
	default:
		return "(no destination)"
	}
	if rule.Protocol != "" {
		b.WriteString(" " + rule.Protocol)
	}
	if len(rule.Ports) != 0 {
		ports := make([]string, 0, len(rule.Ports))
		for _, port := range rule.Ports {
			ports = append(ports, strconv.Itoa(port))
		}
		b.WriteString("/" + strings.Join(ports, ","))
	}
	if len(rule.Types) != 0 {
		names := make([]string, 0, len(rule.Types))
		for _, kind := range rule.Types {
			names = append(names, egress.ICMPTypeName(rule.Protocol, kind))
		}
		b.WriteString(" types " + strings.Join(names, ","))
	}
	if len(rule.Codes) != 0 {
		codes := make([]string, 0, len(rule.Codes))
		for _, code := range rule.Codes {
			codes = append(codes, strconv.Itoa(code))
		}
		b.WriteString(" codes " + strings.Join(codes, ","))
	}
	return b.String()
}

// awaitingAccess names what the project file asks for beyond its approval: the kinds of access a
// box that runs on the approval does not have yet. It is read when the box starts, from the file
// and the approval as they are then, so it is right for a box started long after its session was
// admitted and stops once the request is approved. Nothing is named without an approval, for a
// box that only holds a session, or when the comparison cannot be made.
func awaitingAccess(cfg *config.Config, spec RunSpec, p *project.Project, policyRepo string) []string {
	if p == nil || spec.ControllerJob || spec.Login || spec.FormatCorrection || spec.HandshakeOnly || spec.networkSmoke != nil ||
		spec.CapturedEgress.HoldsOnly() || cfg.Egress == "none" {
		return nil
	}
	canonical, err := canonicalProjectDir(policyRepo)
	if err != nil {
		return nil
	}
	exposed, err := networkExposureRoots(cfg, spec)
	if err != nil {
		return nil
	}
	root, err := NetworkStatePath()
	if err != nil {
		return nil
	}
	approval, err := priorApproval(root, canonical, exposed)
	if err != nil || approval == nil {
		return nil
	}
	var waits []string
	if cfg.Egress == string(egress.Filtered) {
		if p.Box.Egress == string(egress.Open) {
			waits = append(waits, "unrestricted network access")
		}
		if rules, err := egress.NormalizeRules(p.Box.EgressRules); err == nil {
			if add, _ := NetworkRuleDiff(approval.Envelope, rules); len(add) != 0 {
				waits = append(waits, "network rules")
			}
		}
	}
	for name := range p.Box.Secrets {
		if _, ok := approval.Secrets[name]; !ok {
			waits = append(waits, "API secrets")
			break
		}
	}
	for _, host := range p.Box.SSH {
		want := networkstate.SSHRequest(host)
		if !slices.ContainsFunc(approval.SSH, func(g networkstate.SSHGrant) bool { return sameJSON(g.Request(), want) }) {
			waits = append(waits, "SSH hosts")
			break
		}
	}
	return waits
}

// awaitingApprovalNote is the section the agent's instructions get when the project asks for more
// access than was approved and the box runs on the approval, so it names the wait instead of
// retrying what the change would add.
func awaitingApprovalNote(waits []string) string {
	if len(waits) == 0 {
		return ""
	}
	return "\n# Network change waiting for approval\n" +
		"The project's settings now add " + strings.Join(waits, ", ") + ", and nobody approved that yet.\n" +
		"This box has only the access approved before, so what the change adds is not available.\n" +
		"Don't retry it or work around it. Say what waits; the human approves it with \"coop approve\" on the host.\n"
}

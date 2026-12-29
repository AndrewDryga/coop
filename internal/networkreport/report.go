// Package networkreport renders the ONE human view of a recorded network run.
// Standalone `coop net inspect` writes it to stdout with no prefix; an
// interactive box writes the same body to stderr after cleanup sealed its
// receipt, under `Networking stats:` (View.Inline). It lives below both `internal/cli`
// and `internal/box` so neither has to reach into the other — and so there is
// exactly one projection, not a second formatter for the inline case.
//
// The view leads with TRAFFIC — which destinations the workload reached and
// how much each carried — and then says only what went wrong. Everything that
// went right is silent: every inspectable run is filtered by admission, so
// printing the mode, the policy fingerprint, four healthy layers, a sealed
// receipt and a finished cleanup makes a normal result long while burying the
// one thing anybody came for. A line on screen means something happened.
// `--json` keeps every field this view drops.
//
// The bounded `box.NetworkReport` is a different thing: the data a loop or a
// daemon folds into ITS own output. This package is what a person reads.
package networkreport

import (
	"cmp"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/ui"
)

// View is the heading context one projection is rendered in — standalone
// `coop net inspect` and the summary that follows a run share one body. Human
// output carries no tool prefix, after agent output as anywhere else.
type View struct {
	ID string
	// Inline is the summary a box prints after its own run, under `Networking
	// stats:` — the same body, with the destination totals on the destination
	// row, because the reader is looking at the run they just watched and not
	// at a record they chose. It never repeats an opaque run id in its heading.
	Inline bool
	// Cleanup is what coop's one bounded recovery attempt learned about a run
	// whose cleanup was still owed. Zero when nothing was owed or attempted.
	Cleanup Cleanup
	// Appendix, when set, writes what else the run recorded, after the network exceptions and
	// before the footer: `coop net inspect` shows the run's SSH agent there.
	Appendix func(io.Writer)
}

// Heading is what this view leads with: the run it identifies when a person
// selected it, and the stats heading when it follows the run itself.
func (v View) Heading() string {
	if v.Inline {
		return "Networking stats:"
	}
	return "Network run " + v.ID
}

// Cleanup is the outcome of that attempt in the operator's terms: the
// EXTERNAL blocker that stopped it and the one thing only they can do about
// it. Expected means a live supervisor still owns the run, so its cleanup is
// in progress rather than incomplete.
type Cleanup struct {
	Expected        bool
	Blocker, Remedy string
}

// WriteRun renders one run. The palette decides the styling for the stream it
// was made for; the bytes are the same with color off.
func WriteRun(w io.Writer, p ui.Palette, view View, inspection networkstate.Inspection) {
	observed := inspection.Observed
	fmt.Fprintf(w, "%s\n", p.Bold(p.Cyan(view.Heading())))
	// Totals under a live run are still moving, so they would otherwise read as
	// final. A terminal run needs no lifecycle line at all.
	switch {
	case RunLive(inspection):
		fmt.Fprintf(w, "%s\n", p.Dim("● Live — totals are still changing"))
	case runActive(view, inspection) && observed.Sequence == 0:
		fmt.Fprintf(w, "%s\n", p.Dim("● Live — nothing observed yet"))
	case runActive(view, inspection):
		fmt.Fprintf(w, "%s\n", p.Dim("● Live — last observed "+When(inspection.ReadAt, observed.AsOf)))
	}
	fmt.Fprintln(w)
	// The one labeled fact; every row beneath it is a destination or a peer.
	// The plain label is padded before it is dimmed, so the column holds.
	fmt.Fprintf(w, "  %s %s\n", p.Dim("Allowed  "), allowedAggregate(observed))
	for _, group := range WorkloadDestinations(observed) {
		// The inline summary carries each destination's own totals on its row:
		// the reader just watched this run, so the remote addresses beneath are
		// detail they can open with the full record.
		if view.Inline {
			row := group.Label()
			if totals := group.totals(); totals != "" {
				row += " · " + totals
			}
			fmt.Fprintf(w, "    %s\n", row)
			continue
		}
		fmt.Fprintf(w, "    %s\n", group.Label())
		for _, peer := range group.Peers[:min(len(group.Peers), listedPerGroup)] {
			fmt.Fprintf(w, "      %s\n", peer.row())
		}
		if more := moreRow(p, len(group.Peers), view.ID); more != "" {
			fmt.Fprintf(w, "      %s\n", more)
		}
	}
	writeOtherEndpoints(w, p, view, observed)
	writeRawTraffic(w, inspection)
	writeWarnings(w, p, runExceptions(p, view, inspection))
	if view.Appendix != nil {
		view.Appendix(w)
	}
	fmt.Fprintf(w, "\n%s\n", p.Dim("Full details: coop net inspect "+view.ID+" --json"))
}

// listedPerGroup bounds the rows one group lists: the gateway keeps up to 128 connections and 128
// refusals, and a group listing all of them pushes everything else off the screen.
const listedPerGroup = 10

// moreRow is the row that follows a group cut to listedPerGroup: how many rows it left out and the
// command that lists them. A group that fits gets none.
func moreRow(p ui.Palette, total int, id string) string {
	if total <= listedPerGroup {
		return ""
	}
	return p.Dim("+" + strconv.Itoa(total-listedPerGroup) + " more · coop net inspect " + id + " --json")
}

// RunLive reports whether this run is still being observed. A sealed receipt
// or a terminal epoch ends observation; a stale read does not prove the box
// stopped, but its totals are no longer "still changing" either.
func RunLive(inspection networkstate.Inspection) bool {
	return !runTerminal(inspection) && inspection.Freshness == networkstate.FreshnessFresh
}

func runTerminal(inspection networkstate.Inspection) bool {
	return inspection.Receipt != nil || inspection.Observed.Terminal
}

// runActive reports whether the run is still somebody's: it is being observed
// now, or the supervisor that owns it is still running — which coop's recovery
// attempt learned, since it never touches a live one. A run that is neither has
// stopped without sealing a record, and the view says so.
func runActive(view View, inspection networkstate.Inspection) bool {
	return RunLive(inspection) || view.Cleanup.Expected && !runTerminal(inspection)
}

// ---------------------------------------------------------- destinations ----

// allowedAggregate is what got through, in the units a person reads. A nil
// counter is UNKNOWN — a metric nobody measured is not a measured zero — and a
// measured zero says so in words instead of showing a row of zeroes.
func allowedAggregate(observed networkview.Snapshot) string {
	counters := observed.Counters
	switch {
	case counters == nil && observed.Sequence == 0:
		return "UNKNOWN — nothing was recorded for this run"
	case counters == nil:
		return "UNKNOWN — no totals were recorded for this run"
	case counters.Connections != nil && *counters.Connections == 0 && RawTraffic(observed):
		return "raw traffic only"
	case counters.Connections != nil && *counters.Connections == 0:
		return "no external connections"
	}
	return ConnectionCount(counters.Connections) + " · " + ByteCount(counters.SentBytes) +
		" sent · " + ByteCount(counters.ReceivedBytes) + " received"
}

// RawTraffic reports whether an address rule let any of this run's packets through. That traffic
// is counted per rule, never as a connection, so a run with no connection can still have reached
// the internet.
func RawTraffic(observed networkview.Snapshot) bool {
	return slices.ContainsFunc(observed.AddressGrants, func(grant networkview.AddressGrantObservation) bool {
		return grant.Packets != 0 || grant.Bytes != 0
	})
}

// WorkloadName identifies a proxy-observed flow by its validated TLS ClientHello.
const WorkloadName = "sni"

// RouteName is the name of a flow the gateway's SSH route admitted: the approved box.ssh host its
// CONNECT named, which the guard resolved itself. It is as proven as a TLS name.
const RouteName = "connect"

// BrokerName identifies an upstream selected by the broker on the workload's behalf.
const BrokerName = "broker"

// WorkloadNamed includes proven workload traffic. Resolver activity and socket
// samples alone cannot establish that a workload asked for a connection.
func WorkloadNamed(c networkview.Connection) bool {
	return c.NameSource == WorkloadName || c.NameSource == RouteName || c.NameSource == BrokerName
}

// DestinationGroup is one destination the workload reached: the name, port
// and transport a person recognizes, with every distinct peer beneath it.
type DestinationGroup struct {
	Name, Port, Transport, Service string
	Broker                         bool
	Peers                          []*PeerTotals
}

// Label is the destination row: `example.com:443 · TLS`.
func (g DestinationGroup) Label() string {
	label := g.Name
	if g.Port != "" {
		label = HostPort(label, g.Port)
	}
	label += " · " + TransportLabel(g.Transport)
	if g.Broker {
		label += " · broker"
	}
	if g.Service != "" {
		label += " · service " + g.Service
	}
	return label
}

// totals sums this destination's peers into one row: what it carried, in the
// same units and with the same UNKNOWN rules as the aggregate above it.
func (g DestinationGroup) totals() string {
	connections, failed, connecting := 0, 0, 0
	var sent, received total
	for _, peer := range g.Peers {
		connections += peer.Connections
		failed += peer.Failed
		connecting += peer.Connecting
		sent.addTotal(peer.sent)
		received.addTotal(peer.received)
	}
	var parts []string
	if connections != 0 {
		parts = append(parts, sent.String()+" sent · "+received.String()+" received")
	}
	if failed != 0 {
		parts = append(parts, ui.Count(failed, "attempt")+" failed")
	}
	if connecting != 0 {
		parts = append(parts, strconv.Itoa(connecting)+" connecting")
	}
	return strings.Join(parts, " · ")
}

// PeerTotals is what one peer saw: the connections that were established
// and what they carried, plus the attempts the policy allowed but the peer
// never answered, and the ones still being made.
type PeerTotals struct {
	Peer                            string
	Connections, Failed, Connecting int
	failure                         string // the first failed attempt's reason code
	sent, received                  total
}

// row states the peer's facts in one line. Established connections lead; a
// destination that only ever failed says so with the reason, because a policy
// that allowed it is not a host that answered.
func (t PeerTotals) row() string {
	var parts []string
	if t.Connections != 0 {
		parts = append(parts, ui.Count(t.Connections, "connection")+" · "+t.sent.String()+" sent · "+t.received.String()+" received")
	}
	if t.Failed != 0 {
		failed := ui.Count(t.Failed, "attempt") + " failed"
		if t.Connections == 0 {
			failed += " — " + refusalReasonText(t.failure)
		}
		parts = append(parts, failed)
	}
	if t.Connecting != 0 {
		parts = append(parts, strconv.Itoa(t.Connecting)+" connecting")
	}
	return t.Peer + " · " + strings.Join(parts, " · ")
}

// total keeps a byte sum honest. A group with one unmeasured member is UNKNOWN
// rather than a precise total that quietly counted it as zero, and a saturated
// counter stays an explicit lower bound.
type total struct {
	value          uint64
	unknown, bound bool
}

func (t *total) add(value *networkview.Count) {
	if value == nil {
		t.unknown = true
		return
	}
	count := networkview.Count(t.value)
	if !networkview.Add(&count, uint64(*value)) || uint64(*value) == ^uint64(0) {
		t.bound = true // saturated here, or already saturated upstream
	}
	t.value = uint64(count)
}

// addTotal folds one already-summed total into another, keeping UNKNOWN and
// the saturation bound sticky — a group with one unmeasured peer is unmeasured.
func (t *total) addTotal(other total) {
	t.unknown = t.unknown || other.unknown
	t.bound = t.bound || other.bound
	count := networkview.Count(t.value)
	if !networkview.Add(&count, other.value) {
		t.bound = true
	}
	t.value = uint64(count)
}

func (t total) String() string {
	switch {
	case t.unknown:
		return "UNKNOWN"
	case t.bound:
		return "≥ " + ui.Bytes(t.value)
	}
	return ui.Bytes(t.value)
}

// writeOtherEndpoints lists the sockets coop saw but could not attribute to
// anything — in their own block, after Allowed: an address appearing with no
// explanation is worse than one labeled row, yet nothing here reads as allowed
// workload traffic.
func writeOtherEndpoints(w io.Writer, p ui.Palette, view View, observed networkview.Snapshot) {
	others := otherEndpoints(observed)
	if len(others) == 0 {
		return
	}
	fmt.Fprintln(w, "\n  Other observed endpoints")
	for _, other := range others[:min(len(others), listedPerGroup)] {
		row := other.peer + " · " + TransportLabel(other.transport)
		if other.count > 1 {
			row += " ×" + strconv.Itoa(other.count)
		}
		fmt.Fprintf(w, "    %s · %s\n", row, p.Dim(other.reason))
	}
	if more := moreRow(p, len(others), view.ID); more != "" {
		fmt.Fprintf(w, "    %s\n", more)
	}
}

// writeRawTraffic shows what each raw rule carried. AddressGrants is per-RULE
// kernel accounting, not a host list: the filter counts what a grant passed
// without recording which address inside a CIDR it went to, so a row names the
// rule as it reads in the project file — never a host inside it — and a grant
// that carried nothing gets no row. Only a rule the run's policy no longer
// names falls back to its keyed ID.
func writeRawTraffic(w io.Writer, inspection networkstate.Inspection) {
	var grants []networkview.AddressGrantObservation
	for _, grant := range inspection.Observed.AddressGrants {
		if grant.Packets != 0 || grant.Bytes != 0 {
			grants = append(grants, grant)
		}
	}
	if len(grants) == 0 {
		return
	}
	fmt.Fprintln(w, "\n  Raw traffic — counted per rule, not per remote address")
	for _, grant := range grants {
		label := "rule " + ShortID(grant.RuleID)
		if rule, ok := inspection.AddressRules[grant.RuleID]; ok {
			label = RuleText(rule)
		}
		fmt.Fprintf(w, "    %s · %s · %s\n", label, Plural(uint64(grant.Packets), "packet"), ui.Bytes(uint64(grant.Bytes)))
	}
}

// RuleText renders a rule the way a destination row reads — the name or
// address, its ports, and the transport — so what a run reached, what a
// project may reach and what a raw row counted against look like the same thing.
func RuleText(rule egress.Rule) string {
	var target string
	switch {
	case rule.To.Domain != "":
		target = rule.To.Domain
	case rule.To.IP != "":
		target = rule.To.IP
	case rule.To.CIDR != "":
		target = rule.To.CIDR
		// A rule for one address, which the grammar stores as a /32, reads as the address it names.
		if prefix, err := netip.ParsePrefix(rule.To.CIDR); err == nil && prefix.IsSingleIP() {
			target = prefix.Addr().String()
		}
	case rule.To.Service != "":
		target = "service " + rule.To.Service
	case rule.To.Provider != "":
		target = rule.To.Provider + " provider access"
		if len(rule.To.Features) != 0 {
			target += " (" + strings.Join(rule.To.Features, ", ") + ")"
		}
		return target
	default:
		target = "(no remote address)"
	}
	if len(rule.Ports) != 0 {
		ports := make([]string, 0, len(rule.Ports))
		for _, port := range rule.Ports {
			ports = append(ports, strconv.Itoa(port))
		}
		target = HostPort(target, strings.Join(ports, ","))
	}
	if rule.Protocol != "" {
		target += " · " + TransportLabel(rule.Protocol)
	}
	if len(rule.Types) != 0 {
		names := make([]string, 0, len(rule.Types))
		for _, kind := range rule.Types {
			names = append(names, egress.ICMPTypeName(rule.Protocol, kind))
		}
		target += " " + strings.Join(names, ",")
	}
	return target
}

// WorkloadDestinations groups every proven workload connection by the
// destination a person recognizes, then by resolved peer, so a host retried
// twenty times is one row with a count instead of twenty. Distinct peers are
// never merged: one name behind two addresses is two facts. Order is the
// (name, port, transport) tuple, then the peer — stable whatever order the
// evidence arrived in.
func WorkloadDestinations(observed networkview.Snapshot) []DestinationGroup {
	index := map[string]*DestinationGroup{}
	var groups []*DestinationGroup
	for _, c := range observed.Connections {
		if !WorkloadNamed(c) {
			continue
		}
		key := destinationKey(c)
		group := index[key.Label()]
		if group == nil {
			group = &key
			index[key.Label()], groups = group, append(groups, group)
		}
		totals := peerOf(group, peerLabel(c.Peer, c.DestinationID))
		switch c.State {
		case "failed":
			totals.Failed++
			if totals.failure == "" {
				totals.failure = c.Reason
			}
		case "connecting":
			totals.Connecting++
		default:
			totals.Connections++
			totals.sent.add(c.SentBytes)
			totals.received.add(c.ReceivedBytes)
		}
	}
	slices.SortFunc(groups, func(x, y *DestinationGroup) int {
		return cmp.Or(strings.Compare(x.Name, y.Name), strings.Compare(x.Port, y.Port), strings.Compare(x.Transport, y.Transport), strings.Compare(x.Service, y.Service))
	})
	out := make([]DestinationGroup, 0, len(groups))
	for _, group := range groups {
		slices.SortFunc(group.Peers, func(x, y *PeerTotals) int { return strings.Compare(x.Peer, y.Peer) })
		out = append(out, *group)
	}
	return out
}

func peerOf(group *DestinationGroup, peer string) *PeerTotals {
	for _, existing := range group.Peers {
		if existing.Peer == peer {
			return existing
		}
	}
	totals := &PeerTotals{Peer: peer}
	group.Peers = append(group.Peers, totals)
	return totals
}

// peerLabel names a peer without inventing one: a withheld address keeps its
// opaque id so two withheld peers still read as two.
func peerLabel(peer, destinationID string) string {
	if peer == "" && destinationID != "" {
		return "address withheld (" + ShortID(destinationID) + ")"
	}
	return unknownIfEmpty(peer)
}

// destinationKey is the destination as the human asked for it: the observed
// hostname where there is one, the peer address where there legitimately is
// not. It never invents a name for an address.
func destinationKey(c networkview.Connection) DestinationGroup {
	name, port := c.Name, peerPort(c.Peer)
	if name == "" {
		if host, _, ok := SplitPeer(c.Peer); ok {
			name = host
		} else {
			name, port = peerLabel(c.Peer, c.DestinationID), ""
		}
	}
	return DestinationGroup{Name: name, Port: port, Transport: c.Transport, Service: c.Service, Broker: c.NameSource == BrokerName}
}

// SplitPeer splits a `host:port` peer the evidence recorded; ok is false for
// anything that is not one, so a caller never invents a port.
func SplitPeer(peer string) (host, port string, ok bool) {
	index := strings.LastIndex(peer, ":")
	if index <= 0 || index == len(peer)-1 {
		return "", "", false
	}
	host, port = peer[:index], peer[index+1:]
	if strings.Trim(port, "0123456789") != "" {
		return "", "", false
	}
	return strings.Trim(host, "[]"), port, true
}

func peerPort(peer string) string {
	_, port, _ := SplitPeer(peer)
	return port
}

// TransportLabel is a transport the way a person reads it: TLS, TCP, UDP, DNS.
func TransportLabel(transport string) string {
	switch transport {
	case "":
		return "UNKNOWN"
	case "tls", "tcp", "udp", "dns", "icmp", "ssh":
		return strings.ToUpper(transport)
	case "icmpv6":
		return "ICMPv6"
	}
	return transport
}

// otherEndpoint is a remote endpoint this run observed without proving what
// owned it. The reason is the point of the row.
type otherEndpoint struct {
	peer, transport, reason string
	count                   int
}

// otherEndpoints keeps the sockets nothing could attribute. Coop's own
// resolver connection (`trusted-maintenance`, metered in the maintenance
// counters) and an ownerless closing kernel control block (`socket-inventory`)
// are explained internals: they stay in --json and cost no line here.
func otherEndpoints(observed networkview.Snapshot) []otherEndpoint {
	index := map[string]*otherEndpoint{}
	var order []*otherEndpoint
	for _, c := range observed.Connections {
		if c.NameSource != "unattributed" && c.NameSource != "unattributed-history" {
			continue
		}
		peer, reason := peerLabel(c.Peer, c.DestinationID), endpointReason(c.Reason)
		key := peer + "\x00" + c.Transport + "\x00" + reason
		if index[key] == nil {
			row := &otherEndpoint{peer: peer, transport: c.Transport, reason: reason}
			index[key], order = row, append(order, row)
		}
		index[key].count++
	}
	slices.SortFunc(order, func(x, y *otherEndpoint) int {
		return cmp.Or(strings.Compare(x.peer, y.peer), strings.Compare(x.transport, y.transport), strings.Compare(x.reason, y.reason))
	})
	out := make([]otherEndpoint, 0, len(order))
	for _, row := range order {
		out = append(out, *row)
	}
	return out
}

// endpointReason says, in the operator's words, why coop saw this socket but
// cannot call it workload traffic. The codes are the collector's.
func endpointReason(reason string) string {
	switch reason {
	case "attribution_pending":
		return "not matched to a connection yet"
	case "unattributed_socket":
		return "never matched to a connection"
	case "agent_attempt_unverified":
		return "an agent connection attempt that could not be verified"
	case "unexpected_agent_connection":
		return "an agent connection outside the gateway's capture"
	case "unexpected_socket_owner":
		return "opened by a process co:op did not expect"
	case "socket_inode_unavailable":
		return "its owner could not be read"
	case "socket_join_capacity":
		return "too many sockets were waiting to be matched"
	case "":
		return "no connection detail was recorded"
	}
	return evidenceReasonText(reason)
}

// ------------------------------------------------------------ exceptions ----

// warning is one thing that actually happened. Sections with nothing to say
// print nothing at all: there are no placeholders in this view.
type warning struct {
	headline string
	rows     []string
	// footer is the action this exception leaves the reader with. It belongs to
	// no section, so its first line starts at column zero and anything after it
	// is that line's continuation.
	footer []string
}

// runExceptions appends only facts that occurred, in the order an operator
// acts on them: what was blocked, what was flagged, what was not observed, what
// did not run normally, and what is still owed.
func runExceptions(p ui.Palette, view View, inspection networkstate.Inspection) []warning {
	var out []warning
	if blocked := blockedWarning(p, view, inspection.Observed); blocked != nil {
		out = append(out, *blocked)
	}
	if gateway := gatewayRefusalWarning(inspection.Observed); gateway != nil {
		out = append(out, *gateway)
	}
	if alerts := alertWarning(inspection.Observed); alerts != nil {
		out = append(out, *alerts)
	}
	if gap := evidenceWarning(view, inspection); gap != nil {
		out = append(out, *gap)
	}
	out = append(out, healthWarnings(inspection)...)
	if cleanup := cleanupWarning(view, inspection); cleanup != nil {
		out = append(out, *cleanup)
	}
	return out
}

// RefusalGroup coalesces repeats from one service to one blocked destination. The exact
// event identity stays in the evidence and in --json; a human argues with the
// hostname they recognize.
type RefusalGroup struct {
	Name, Label string
	// Target and Detail split Label at its first " · ": where the attempt went,
	// and how and why it was refused there.
	Target, Detail string
	Count          int
	Candidate      bool // the evidence carries an exact rule that would have allowed it
}

// RefusalGroups groups denials by the row they would print as, in first-seen
// order, counting the repeats.
func RefusalGroups(denials []networkview.Denial) []RefusalGroup {
	index := map[string]*RefusalGroup{}
	var order []*RefusalGroup
	for _, denial := range denials {
		label := RefusalLabel(denial)
		if index[label] == nil {
			target, detail := refusalParts(denial)
			row := &RefusalGroup{Name: denial.Name, Label: label, Target: target, Detail: detail}
			index[label], order = row, append(order, row)
		}
		index[label].Count++
		index[label].Candidate = index[label].Candidate || denial.Candidate != nil
	}
	out := make([]RefusalGroup, 0, len(order))
	for _, row := range order {
		out = append(out, *row)
	}
	return out
}

// RefusalLabel is one blocked destination the way its row reads: the name
// (or address) with the port the attempt carried, the boundary that refused
// it, and the reason only when it is not the ordinary "no rule allows this".
func RefusalLabel(denial networkview.Denial) string {
	target, detail := refusalParts(denial)
	return target + " · " + detail
}

// refusalParts is RefusalLabel in its two halves: the destination with its port,
// and the boundary and reason.
func refusalParts(denial networkview.Denial) (target, detail string) {
	target = Destination(denial.Name, denial.Peer, denial.DestinationID)
	if denial.Name != "" && denial.Port != nil {
		target = HostPort(target, strconv.Itoa(*denial.Port))
	}
	detail = refusalKind(denial.Kind)
	if denial.Service != "" {
		detail += " · service " + denial.Service
	}
	if denial.Reason != "" && denial.Reason != "unapproved_name" {
		detail += " — " + refusalReasonText(denial.Reason)
	}
	return target, detail
}

func refusalKind(kind string) string {
	switch kind {
	case "dns_denied":
		return "DNS"
	case "tls_denied":
		return "TLS"
	case "ssh_denied":
		return "SSH"
	case "direct_tcp_attempt":
		return "direct connection"
	case "admission_failed":
		return "admission"
	}
	return kind
}

// refusalReasonText translates a retained reason code the way `explain`
// would, in one clause.
func refusalReasonText(reason string) string {
	switch reason {
	case "protected_destination", "unsafe_dns_answer":
		return "a protected address"
	case "fixed_egress_policy", "protocol_not_allowed", "port_not_allowed":
		return "no rule allows that protocol and port"
	case "tls_ech_unsupported":
		return "encrypted ClientHello is not supported"
	case "tls_name_missing", "tls_name_invalid":
		return "the connection carried no usable name"
	case "service_not_approved":
		return "no rule allows a project service with that name"
	case "dns_type_unsupported":
		return "a lookup for something other than an address"
	case "dns_query_invalid":
		return "a message the gateway could not read as a query"
	case "tls_direct_dial_refused":
		return "dialed straight at the gateway"
	case "ssh_host_unapproved":
		return "box.ssh does not list it"
	case "ssh_address_not_public":
		return "its name resolves to a private or protected address"
	case "upstream_unreachable", "upstream_connection_failed":
		return "the destination did not answer"
	case "upstream_establishment_exhausted":
		return "the destination could not be reached"
	case "observation_unavailable":
		return "it could not be observed"
	}
	// evidenceReasonText's clauses are written for health rows, where "it" is the gateway; on this
	// row "it" would read as the destination. So the explain sentence comes first.
	if networkstate.KnownReason(reason) {
		return reasonSentence(reason)
	}
	return evidenceReasonText(reason)
}

// reasonSentence is the sentence `coop net blocked` prints for a code, as a clause a row can carry.
func reasonSentence(reason string) string {
	return strings.TrimSuffix(networkstate.DiagnosticReason(reason), ".")
}

// LocalRefusal reports whether a denial is the gateway refusing something
// addressed to IT. A connection dialed straight at the guard declared no
// destination (nothing redirected it), and a frame the DNS listener could not
// read as a query carried no name either, nor did a request the SSH route could
// not read as a CONNECT — so none can be attributed to anywhere, and counting them as "traffic to a remote address" would teach a
// reader to skim the rows that ARE about the internet. It is not a claim about
// intent: a client whose DNS is merely malformed WAS trying to resolve a name.
func LocalRefusal(denial networkview.Denial) bool {
	if denial.Name != "" || denial.Peer != "" || denial.DestinationID != "" {
		return false
	}
	return denial.Kind == "tls_denied" && denial.Reason == "tls_direct_dial_refused" ||
		denial.Kind == "dns_denied" && denial.Reason == "dns_query_invalid" ||
		denial.Kind == "ssh_denied" && denial.Reason == "ssh_request_invalid"
}

func blockedWarning(p ui.Palette, view View, observed networkview.Snapshot) *warning {
	var remote []networkview.Denial
	for _, denial := range observed.Denials {
		if !LocalRefusal(denial) {
			remote = append(remote, denial)
		}
	}
	groups := RefusalGroups(remote)
	packets := uint64(0)
	if observed.Counters != nil && observed.Counters.DeniedPackets != nil {
		packets = uint64(*observed.Counters.DeniedPackets)
	}
	if len(groups) == 0 && packets == 0 {
		return nil
	}
	// One remote address refused for two reasons is still one address: it is
	// listed once, with each reason beneath it, so the count is the addresses
	// the reader sees. Raw packets are a kernel tally, never attributed: the
	// filter drops a refused datagram without recording where it was going.
	var destinations []string
	reasons := map[string][]RefusalGroup{}
	for _, group := range groups {
		destinations = appendUnique(destinations, group.Target)
		reasons[group.Target] = append(reasons[group.Target], group)
	}
	// "Traffic" is the subject, so the verb never changes with the count.
	out := &warning{headline: "Traffic to " + ui.Count(len(destinations), "remote address", "remote addresses") + " was blocked"}
	tally, advice := PacketTally(remote, packets)
	if len(groups) == 0 {
		out.headline = tally
		out.rows = append(out.rows, advice)
	}
	for _, destination := range destinations[:min(len(destinations), listedPerGroup)] {
		if same := reasons[destination]; len(same) > 1 {
			out.rows = append(out.rows, destination)
			for _, group := range same {
				out.rows = append(out.rows, "  "+Times(group.Detail, group.Count))
			}
			continue
		}
		group := reasons[destination][0]
		out.rows = append(out.rows, Times(group.Label, group.Count))
	}
	if more := moreRow(p, len(destinations), view.ID); more != "" {
		out.rows = append(out.rows, more)
	}
	if len(groups) != 0 && tally != "" {
		out.rows = append(out.rows, tally)
	}
	// The action names the thing a human recognizes. Approval guidance is
	// offered only when the evidence itself proves a rule that would have
	// allowed the attempt — a DNS refusal or a protected address proves none.
	named, candidate := "", false
	for _, group := range groups {
		if group.Name == "" {
			continue
		}
		if named == "" || group.Candidate && !candidate {
			named, candidate = group.Name, group.Candidate
		}
	}
	if named != "" {
		out.footer = append(out.footer, p.Dim("To see why: coop net blocked "+named+" --run "+ShortID(view.ID)))
	}
	if candidate {
		out.footer = append(out.footer, p.Dim("To allow it: add the rule shown by `coop net blocked`, then run `coop approve` on the host"))
	}
	return out
}

// PacketTally says what a run's packet tally means beside the denials the report lists for it, plus
// the one thing a reader can do when no denial explains the packets. `coop net inspect` and a loop's
// alert both use it, so they cannot disagree.
func PacketTally(remote []networkview.Denial, packets uint64) (sentence, advice string) {
	switch {
	case packets == 0:
		return "", ""
	case len(remote) == 0:
		return unrecordedPackets(packets, "packet"), "co:op only counts such packets. If a program failed because of this, check its own error for the address it wanted."
	case slices.ContainsFunc(remote, func(denial networkview.Denial) bool { return denial.Kind == "direct_tcp_attempt" }):
		// The filter counted a direct connection's own packets too, so beside its row the count
		// is a total: calling it packets with no address recorded would contradict the row above.
		return Plural(packets, "packet") + " " + was(int(min(packets, 2))) + " dropped in all, direct connections included", ""
	}
	return unrecordedPackets(packets, "other packet"), ""
}

// unrecordedPackets says what a tally means when nothing recorded it: the filter drops these without
// recording where they were going, so no report can say more about them.
func unrecordedPackets(packets uint64, noun string) string {
	where := "where they were going"
	if packets == 1 {
		where = "where it was going"
	}
	return Plural(packets, noun) + " " + was(int(min(packets, 2))) + " blocked, and co:op did not record " + where
}

// gatewayRefusalWarning is the local half of blockedWarning: what a client in the
// box sent to Coop's own listeners and the gateway would not answer. It names no
// destination because there was none, and offers no rule to add for the same
// reason — an approval could not have allowed it.
func gatewayRefusalWarning(observed networkview.Snapshot) *warning {
	total, dialed, unreadable := 0, 0, 0
	var sources []string
	for _, denial := range observed.Denials {
		if !LocalRefusal(denial) {
			continue
		}
		total++
		if denial.SourcePort != nil && *denial.SourcePort != 0 {
			sources = appendUnique(sources, strconv.Itoa(*denial.SourcePort))
		}
		if denial.Kind == "tls_denied" {
			dialed++
			continue
		}
		unreadable++ // dns_denied: LocalRefusal admits no other kind
	}
	if total == 0 {
		return nil
	}
	out := &warning{headline: "co:op's own gateway refused " + ui.Count(total, "request") + " from inside the box"}
	if dialed != 0 {
		out.rows = append(out.rows, Times("TLS — a connection made straight to the gateway's own port", dialed))
	}
	if unreadable != 0 {
		out.rows = append(out.rows, Times("DNS — a message the gateway could not read as a query", unreadable))
	}
	// The only handle on WHICH client: the port it sent from, inside the box. It
	// comes BEFORE the line about rules — it is the one thing a reader can act on,
	// and that line closes the section. Bounded, because a client that retries can
	// spend a great many ports.
	if len(sources) != 0 {
		shown := sources[:min(len(sources), MaxRefusalSources)]
		noun := "port"
		if len(sources) > 1 {
			noun = "ports"
		}
		row := "from " + noun + " " + strings.Join(shown, ", ")
		if len(sources) > len(shown) {
			row += ", and " + strconv.Itoa(len(sources)-len(shown)) + " more"
		}
		out.rows = append(out.rows, row+" inside the box")
	}
	out.rows = append(out.rows, "no destination was ever recorded, so no rule would have allowed these")
	return out
}

// MaxRefusalSources bounds the ports one row names. Six is the widest burst worth
// reading; past that the count is the fact, and `--json` keeps every one.
// MaxRefusalSources is exported so a test can build the overflow case from it.
const MaxRefusalSources = 6

// Times is one row with its repeat count, the way a refusal row carries it.
func Times(row string, count int) string {
	if count > 1 {
		return row + " ×" + strconv.Itoa(count)
	}
	return row
}

func alertWarning(observed networkview.Snapshot) *warning {
	suppressed := uint64(observed.Loss.SuppressedAlerts)
	if len(observed.Alerts) == 0 && suppressed == 0 {
		return nil
	}
	out := &warning{headline: ui.Count(len(observed.Alerts), "alert") + " " + was(len(observed.Alerts)) + " raised"}
	for _, alert := range observed.Alerts {
		out.rows = append(out.rows, AlertText(alert))
	}
	// A suppressed alert is not an absent one: say how many never made it into
	// the record rather than let the list read as the whole story.
	if suppressed != 0 {
		row := Plural(suppressed, "more alert") + " exceeded this run's alert budget and " + was(int(min(suppressed, 2))) + " not recorded"
		if len(observed.Alerts) == 0 {
			out.headline, row = Plural(suppressed, "alert")+" exceeded this run's alert budget and "+was(int(min(suppressed, 2)))+" not recorded", ""
		}
		if row != "" {
			out.rows = append(out.rows, row)
		}
	}
	return out
}

// AlertText states what the detector thresholded, in human units: the
// category as a phrase, the observed value, the window and the threshold. An
// encrypted byte count is not evidence of intent, so it is stated, not judged.
func AlertText(alert networkview.Alert) string {
	threshold := strconv.FormatUint(uint64(alert.Threshold.Value), 10)
	facts := alert.Facts
	var what, observed string
	switch alert.Category {
	case "protected_destination":
		what, observed = "traffic aimed at a protected address", Plural(uint64(facts.Packets), "packet")
	case "denial_burst_dns":
		what, observed = "a burst of blocked DNS lookups", strconv.FormatUint(uint64(facts.DNSQueries), 10)
	case "denial_burst_tls":
		what, observed = "a burst of blocked TLS connections", strconv.FormatUint(uint64(facts.DeniedTLS), 10)
	case "denial_burst_packets":
		what, observed = "a burst of blocked packets", strconv.FormatUint(uint64(facts.Packets), 10)
	case "new_connections":
		what, observed = "many new connections", strconv.FormatUint(uint64(facts.Connections), 10)
	case "outbound_volume":
		what, observed, threshold = "a large upload", ui.Bytes(uint64(facts.SentBytes))+" sent", ui.Bytes(uint64(alert.Threshold.Value))
	case "outbound_rate_rise":
		what, observed, threshold = "an upload rate rise", ui.Bytes(uint64(facts.SentBytes))+" sent", threshold+"× the earlier rate"
	case "health_enforcer", "health_gateway", "health_resolver", "health_collector":
		layer := layerName(strings.TrimPrefix(alert.Category, "health_"))
		// The window is the threshold that fired the alert, not a measured outage.
		row := layer + " was " + unknownIfEmpty(facts.HealthStatus)
		if alert.Threshold.Value != 0 {
			row += " for at least " + duration(uint64(alert.Threshold.Value))
		}
		row += " (" + alert.Severity + ")"
		if facts.Reason != "" {
			row += " — " + evidenceReasonText(facts.Reason)
		}
		return row
	default:
		what, observed = "an alert this co:op version cannot explain ("+ui.SafeInline(alert.Category)+")",
			strconv.FormatUint(uint64(facts.Packets), 10)+" "+ui.SafeInline(alert.Threshold.Unit)
	}
	row := what + " (" + alert.Severity + ") — " + observed
	if alert.WindowMillis != 0 {
		row += " in " + duration(uint64(alert.WindowMillis))
	}
	return row + ", over a threshold of " + threshold
}

// evidenceWarning is the one place a gap in the record is stated: the rows
// above may then be a lower bound, and the view must say so rather than let
// them read as an exhaustive host list.
func evidenceWarning(view View, inspection networkstate.Inspection) *warning {
	observed := inspection.Observed
	loss := observed.Loss
	var reasons []string
	add := func(text string) { reasons = appendUnique(reasons, text) }
	if !runTerminal(inspection) && !runActive(view, inspection) {
		// No receipt, no terminal marker, nothing observing now and no
		// supervisor alive: the run stopped without sealing a record.
		if observed.Sequence == 0 || observed.AsOf.IsZero() {
			add("nothing was observed for this run")
		} else {
			add("no final record was sealed — the last observation was at " + observed.AsOf.UTC().Format(time.RFC3339))
		}
	}
	if loss.Records != 0 {
		add(Plural(uint64(loss.Records), "observation record") + " " + was(int(min(uint64(loss.Records), 2))) + " lost")
	}
	if loss.Unknown {
		add("an unknown number of observations may have been lost")
	}
	if loss.DetailTruncated {
		text := "only part of the connection and blocked-attempt detail was kept"
		if loss.OmittedDetails != nil && *loss.OmittedDetails != 0 {
			text += " (" + Plural(uint64(*loss.OmittedDetails), "detail") + " dropped)"
		}
		add(text)
	}
	for _, reason := range loss.Reasons {
		add(evidenceReasonText(reason))
	}
	for _, gap := range coverageGaps(observed.Coverage) {
		add(gap)
	}
	if collector := observed.Health.Collector; collector.Status != "" && collector.Status != "ready" && collector.Status != "stopped" && len(reasons) == 0 {
		add("the observer was " + collector.Status + " — " + evidenceReasonText(collector.Reason))
	}
	if len(reasons) == 0 && inspection.Receipt != nil && inspection.Receipt.Completeness != "complete" {
		add("the record was sealed with " + unknownIfEmpty(inspection.Receipt.Completeness) + " evidence")
	}
	if len(reasons) == 0 {
		return nil
	}
	out := &warning{headline: "Some network activity may be missing"}
	if len(reasons) == 1 {
		out.headline += " — " + reasons[0]
		return out
	}
	out.rows = reasons
	return out
}

// coverageGaps names each measurement that is a lower bound or missing, in
// the operator's words. A retained total can be inexact while another source
// stays exact, so they are listed one by one rather than blurred into "partial".
func coverageGaps(coverage networkview.Coverage) []string {
	var out []string
	for _, metric := range []struct {
		name  string
		value networkview.MetricCoverage
	}{
		{"the byte totals", coverage.ProxyBytes}, {"the connection count", coverage.Connections},
		{"the upstream failure count", coverage.UpstreamFailures}, {"the packet counts", coverage.KernelPackets},
		{"the list of blocked attempts", coverage.GuardDenials}, {"co:op's own maintenance counts", coverage.MaintenanceQueries},
		{"co:op's own maintenance bytes", coverage.MaintenanceBytes}, {"the socket sample", coverage.SocketInventory},
		{"connection ownership", coverage.BoundaryAttribution},
	} {
		var text string
		switch metric.value.Status {
		case "", "exact":
			continue
		case "lower-bound":
			text = metric.name + " are a lower bound"
		default:
			text = metric.name + " could not be measured"
		}
		if metric.value.Reason != "" {
			text += " — " + evidenceReasonText(metric.value.Reason)
		}
		out = append(out, text)
	}
	return out
}

// evidenceReasonText translates the collector's loss and coverage codes. The
// codes are retained as they are in --json. A code with no clause here gets the
// sentence `coop net blocked` prints, which also speaks for a code this build
// does not know: a guess would be a worse answer than naming it.
func evidenceReasonText(reason string) string {
	switch reason {
	case "":
		return "the reason was not recorded"
	case "observation_gap":
		return "an observation was missed"
	case "unattributed_socket":
		return "a socket could not be matched to a connection"
	case "unexpected_agent_connection":
		return "the agent opened a connection outside the gateway's capture"
	case "agent_attempt_unverified":
		return "an agent connection attempt could not be verified"
	case "unexpected_socket_owner":
		return "a socket belonged to a process co:op did not expect"
	case "socket_inode_unavailable":
		return "a socket's owner could not be read"
	case "socket_inode_changed":
		return "a socket changed identity while it was being matched"
	case "socket_join_capacity":
		return "too many sockets were waiting to be matched"
	case "socket_history_identity_capacity":
		return "this run's socket history filled up"
	case "refused_attempt_capacity":
		return "connections were refused faster than co:op could record each one"
	case "socket_inventory_unavailable":
		return "the socket table could not be read"
	case "socket_inventory_truncated":
		return "the socket table was read only in part"
	case "kernel_counters_unavailable":
		return "the kernel counters could not be read"
	case "kernel_terminal_sample_unavailable":
		return "the final observation was not recorded"
	case "snapshot_detail_limit":
		return "the record's detail limit was reached"
	case "alert_sequence_or_suppression_saturated":
		return "the alert counter saturated"
	case "proxy_close_event_missing":
		return "a connection's close was never observed"
	case "gateway_not_ready":
		return "it never became ready"
	case "gateway_unavailable":
		return "it could not be reached"
	case "envoy_admin_timeout":
		return "the proxy readiness check repeatedly timed out"
	case "envoy_admin_not_ready":
		return "the proxy readiness check failed"
	case "envoy_clock_unavailable":
		return "the proxy readiness check could not verify elapsed time"
	case "envoy_process_exited":
		return "the proxy process exited"
	case "enforcement_unavailable":
		return "it was not ready"
	case "controller_observation_unavailable":
		return "the controller could not be observed"
	case "controller_request_refused":
		return "the controller refused a request"
	case "gateway_connection_capacity":
		return "it ran out of connection capacity"
	case "additional_proxy_gaps":
		return "the proxy's records had more gaps than co:op lists"
	case "connection_counter_saturated":
		return "the connection counter reached its limit"
	case "counter_saturated":
		return "a counter reached its limit"
	case "counter_overflow":
		return "a session total grew too large to count"
	case "duplicate_flow_registration":
		return "one connection was registered twice"
	case "flow_join_capacity":
		return "too many connections were waiting to be matched"
	case "kernel_counter_discontinuity":
		return "the kernel counters jumped between readings"
	case "last_lookup_answer_rejected":
		return "its last lookup got an answer co:op refused"
	case "last_lookup_exchange_failed":
		return "its last lookup failed"
	case "last_lookup_succeeded":
		return "its last lookup worked"
	case "maintenance_observation_gap":
		return "part of co:op's own maintenance traffic was missed"
	case "observation_sequence_saturated":
		return "the observer's event counter reached its limit"
	case "owned_run_set_incomplete":
		return "the session's list of runs is incomplete"
	case "proxy_connected_event_missing":
		return "the proxy never reported a connection opening"
	case "proxy_connection_identity_changed":
		return "a connection changed identity in the proxy's records"
	case "proxy_flow_owner_missing":
		return "a connection in the proxy's records had no known owner"
	case "proxy_flow_stale":
		return "the proxy stopped updating a connection"
	case "proxy_meter_discontinuity":
		return "a connection's byte count jumped between readings"
	case "proxy_observation_gap":
		return "part of the proxy's records was missed"
	case "proxy_peer_mismatch":
		return "the proxy and the gateway named different remote addresses"
	case "proxy_shutdown_unconfirmed":
		return "the proxy did not confirm it shut down"
	case "resolver_initialized":
		return "it had only just started"
	case "run_measurement_incomplete":
		return "one of the session's runs was only partly measured"
	case "run_observation_loss":
		return "one of the session's runs lost records"
	case "socket_join_pending":
		return "some sockets were still waiting to be matched"
	case "socket_join_expired":
		return "a socket was not matched to a connection in time"
	case "socket_join_terminal":
		return "the run ended before a socket was matched to a connection"
	case "socket_join_clock_unavailable":
		return "a socket could not be matched, because the clock could not be read"
	case "attribution_pending":
		return "a socket was not matched to a connection yet"
	case "kernel_closing_remnant":
		return "a connection the kernel was still closing"
	case "source_event_loss":
		return "the gateway lost some of its records"
	case "source_sequence_regressed":
		return "the gateway's record numbers went backwards"
	case "upstream_failure_counter_saturated":
		return "the failure counter reached its limit"
	}
	return reasonSentence(reason)
}

func layerName(layer string) string {
	switch layer {
	case "enforcer":
		return "the packet filter"
	case "gateway":
		return "the gateway"
	case "resolver":
		return "DNS resolution"
	case "collector":
		return "the observer"
	}
	return layer
}

// healthWarnings reports an enforcement layer that did not run normally. A
// gateway the ordinary teardown stopped is NOT unhealthy: reporting a terminal
// run's stopped layers would put a warning on every clean result. The observer
// is an evidence matter and is reported with the evidence gap instead.
func healthWarnings(inspection networkstate.Inspection) []warning {
	terminal := runTerminal(inspection)
	var out []warning
	for _, layer := range []struct {
		name  string
		value networkview.Health
	}{
		{"enforcer", inspection.Observed.Health.Enforcer},
		{"gateway", inspection.Observed.Health.Gateway},
		{"resolver", inspection.Observed.Health.Resolver},
	} {
		if layer.value.Status == "" || layer.value.Status == "ready" || layer.value.Status == "stopped" && terminal && layer.value.Reason == "" {
			continue
		}
		name := layerName(layer.name)
		headline := strings.ToUpper(name[:1]) + name[1:] + " was " + layer.value.Status
		if layer.value.Reason != "" {
			headline += " — " + evidenceReasonText(layer.value.Reason)
		}
		out = append(out, warning{headline: headline})
	}
	return out
}

// cleanupWarning reports cleanup ONLY when it is still owed after coop's own
// bounded recovery attempt. A live run's containers are supposed to exist, a
// supervisor that is still running owns its own cleanup, and a successful
// automatic recovery is silent.
func cleanupWarning(view View, inspection networkstate.Inspection) *warning {
	if inspection.Cleanup != "pending" || RunLive(inspection) || view.Cleanup.Expected {
		return nil
	}
	out := &warning{headline: "Cleanup incomplete"}
	if view.Cleanup.Blocker != "" {
		out.headline += " — " + view.Cleanup.Blocker
	}
	// The remedy names the external thing only the operator can fix; coop
	// retries the recovery itself, so it never asks for that — and a view that
	// made no attempt of its own still says who will.
	remedy := view.Cleanup.Remedy
	if remedy == "" {
		remedy = "co:op will retry automatically"
	}
	out.rows = append(out.rows, remedy)
	return out
}

// writeWarnings renders the exceptions a view collected. A section with
// nothing to say prints nothing: there are no placeholder rows here.
func writeWarnings(w io.Writer, p ui.Palette, warnings []warning) {
	for _, item := range warnings {
		fmt.Fprintf(w, "\n%s %s\n", p.Yellow("⚠"), p.Yellow(item.headline))
		for _, row := range item.rows {
			// Exactly two ASCII spaces, so the continuation aligns under the
			// warning text with the glyph and its space above it.
			fmt.Fprintf(w, "  %s\n", row)
		}
		for i, line := range item.footer {
			if i == 0 {
				fmt.Fprintf(w, "%s\n", line)
				continue
			}
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
}

// ---------------------------------------------------------------- units -----

// ShortIDLen is the display prefix of a random 32-hex identity: enough to
// name one run or rule on this host, short enough to read and retype. Every
// command that takes a run resolves any unique prefix; --json keeps the full id.
const ShortIDLen = 8

// ShortID is the first ShortIDLen characters of an identity, or all of a
// shorter one.
func ShortID(id string) string {
	if len(id) <= ShortIDLen {
		return id
	}
	return id[:ShortIDLen]
}

func was(n int) string {
	if n == 1 {
		return "was"
	}
	return "were"
}

// duration renders an observation window the way a person says it.
func duration(millis uint64) string {
	switch {
	case millis < 1000:
		return strconv.FormatUint(millis, 10) + "ms"
	case millis < 60_000:
		return strconv.FormatUint((millis+500)/1000, 10) + "s"
	}
	seconds := (millis + 500) / 1000
	if seconds%60 == 0 {
		return strconv.FormatUint(seconds/60, 10) + "m"
	}
	return strconv.FormatUint(seconds/60, 10) + "m " + strconv.FormatUint(seconds%60, 10) + "s"
}

// When says when a run started the way a person reads a clock: today's and
// yesterday's runs by time of day, older ones by date, all in the reader's
// zone.
func When(now, at time.Time) string { return when(now, at, " ") }

// WhenAt is the same clock in a sentence — "today at 16:03" — where the time
// follows a run id rather than sitting in a column of its own.
func WhenAt(now, at time.Time) string { return when(now, at, " at ") }

func when(now, at time.Time, join string) string {
	at, now = at.In(now.Location()), now.In(now.Location())
	day := func(t time.Time) string { return t.Format("2006-01-02") }
	switch day(at) {
	case day(now):
		return "today" + join + at.Format("15:04")
	case day(now.AddDate(0, 0, -1)):
		return "yesterday" + join + at.Format("15:04")
	}
	return at.Format("2006-01-02") + join + at.Format("15:04")
}

func unknownIfEmpty(value string) string {
	if value == "" {
		return "UNKNOWN"
	}
	return value
}

// Plural counts a stored counter without narrowing it to an int, so a total
// past the platform's int range still reads correctly.
func Plural(value uint64, noun string) string {
	if value == 1 {
		return "1 " + noun
	}
	return strconv.FormatUint(value, 10) + " " + noun + "s"
}

// ConnectionCount renders a retained connection counter. A nil counter is
// UNKNOWN — a metric nobody measured is not a measured zero.
func ConnectionCount(value *networkview.Count) string {
	if value == nil {
		return "UNKNOWN connections"
	}
	return Plural(uint64(*value), "connection")
}

// ByteCount renders a retained byte counter, UNKNOWN when nil.
func ByteCount(value *networkview.Count) string {
	if value == nil {
		return "UNKNOWN"
	}
	return ui.Bytes(uint64(*value))
}

// HostPort joins a host and its port for display. An IPv6 address goes in brackets, the standard
// form: 2606:4700::1:22 would read as a longer address.
func HostPort(host, port string) string {
	if addr, err := netip.ParseAddr(host); err == nil && addr.Is6() {
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}

// Destination names a destination the way the evidence knows it: the name,
// else the peer, else the withheld identity — never a guess.
func Destination(name, peer, id string) string {
	switch {
	case name != "":
		return name
	case peer != "":
		return peer
	case id != "":
		return "name withheld (" + ShortID(id) + ")"
	default:
		return "unknown destination"
	}
}

func appendUnique(out []string, value string) []string {
	if slices.Contains(out, value) {
		return out
	}
	return append(out, value)
}

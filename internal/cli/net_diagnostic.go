package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `check` and `blocked` answer two deliberately different questions. `check` is
// a hypothetical: can a NEW run in this project reach this — or, with --run,
// could that recorded run have — decided from policy alone, sending no packet
// and resolving no name. `blocked` reads a refusal that actually happened, with
// the policy of the day, and never reinterprets it under today's rules.

var netDiagnosticFlags = []string{"--run", "--json", "--protocol", "--port", "--icmp"}

type netDiagnosticOptions struct {
	run, query string
	json       bool
	policy     networkstate.PolicyQuery
	port       int // blocked: the port a host:port or URL named, 0 for any
	// hostKey is blocked's SHA256:… query: the host key of a server the SSH agent did not know,
	// which named no host.
	hostKey string
}

func parseNetDiagnosticArgs(verb string, args []string) (netDiagnosticOptions, error) {
	var opts netDiagnosticOptions
	command := "coop net " + verb
	icmp := false // --icmp is stored as the protocol, but a refusal names the option that was typed
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		switch {
		case name == "--run":
			if !inline {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return opts, ui.MissingOptionValue("--run", command, command+" "+netDiagnosticExample(verb)+" --run e644f07a")
				}
				i++
				value = args[i]
			}
			if value == "" {
				return opts, ui.MissingOptionValue("--run", command, command+" "+netDiagnosticExample(verb)+" --run e644f07a")
			}
			if opts.run != "" {
				return opts, ui.RepeatedOption("--run", command)
			}
			opts.run = value
		case name == "--json":
			if inline {
				return opts, ui.InvalidOptionValue(value, "--json", command, "This option takes no value.", command+" "+netDiagnosticExample(verb)+" --json")
			}
			opts.json = true
		case (name == "--protocol" || name == "--port") && verb == "check":
			if !inline {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					return opts, ui.MissingOptionValue(name, command, "coop net check 10.0.0.1 --run e644f07a --protocol tcp --port 5432")
				}
				i++
				value = args[i]
			}
			if name == "--protocol" {
				if value == "" {
					return opts, ui.MissingOptionValue(name, command, "coop net check example.com --protocol tls")
				}
				if icmp {
					return opts, ui.ConflictingOptions("--icmp", "--protocol", command)
				}
				if opts.policy.Protocol != "" {
					return opts, ui.RepeatedOption("--protocol", command)
				}
				opts.policy.Protocol = value
				continue
			}
			port, err := strconv.Atoi(value)
			if err != nil || port < 1 || port > 65535 {
				return opts, ui.InvalidOptionValue(value, "--port", command, "Use a port number from 1 to 65535.", "coop net check example.com --port 8443")
			}
			if opts.policy.Port != 0 {
				return opts, ui.RepeatedOption("--port", command)
			}
			opts.policy.Port = port
		case name == "--icmp" && verb == "check":
			if inline {
				return opts, ui.InvalidOptionValue(value, "--icmp", command, "This option takes no value.", "coop net check 10.0.0.1 --run e644f07a --icmp")
			}
			if icmp {
				return opts, ui.RepeatedOption("--icmp", command)
			}
			if opts.policy.Protocol != "" {
				return opts, ui.ConflictingOptions("--icmp", "--protocol", command)
			}
			icmp, opts.policy.Protocol = true, "icmp"
		case strings.HasPrefix(args[i], "-"):
			valid := netDiagnosticFlags
			if verb == "blocked" {
				valid = valid[:2]
			}
			return opts, ui.UnknownOptionAmong(args[i], command, valid)
		case opts.query != "":
			return opts, ui.UnexpectedArgument(args[i], command, command+" "+netDiagnosticUsage(verb))
		default:
			opts.query = args[i]
		}
	}
	if opts.query == "" {
		name := "host"
		if verb == "check" {
			name = "address"
		}
		return opts, ui.MissingArgument(name, command, command+" "+netDiagnosticUsage(verb))
	}
	if verb == "check" {
		return netCheckQuery(opts)
	}
	// An exact event id is kept for disambiguation and automation; it names
	// one run's refusal, so it needs that run. The ordinary argument is a host.
	if netEvidenceID(opts.query) {
		if opts.run == "" {
			return opts, &ui.UsageError{
				Headline: "An event ID names one run's blocked attempt",
				Cause:    "Add the run it was recorded in.",
				Rows:     [][2]string{{"Usage:", "coop net blocked <event> --run <run>"}, {"Help:", ui.HelpCommand(command)}},
			}
		}
		return opts, nil
	}
	if strings.HasPrefix(opts.query, "SHA256:") {
		if !project.ValidSSHFingerprint(opts.query) {
			return opts, netInvalidAddress(command)
		}
		opts.hostKey = opts.query
		return opts, nil
	}
	// A connection the box made to an address with no name it looked up is recorded by that address.
	if address, port, ok := netAddressQuery(opts.query); ok {
		opts.query, opts.port = address, port
		return opts, nil
	}
	host, port, err := netSplitQuery(opts.query)
	if err != nil {
		return opts, netInvalidAddress(command)
	}
	name, err := egress.NormalizeDomain(host, false)
	if err != nil {
		// A refused lookup of a project service is recorded under the service's one label.
		if name, err = egress.NormalizeLabel(host); err != nil {
			return opts, netInvalidAddress(command)
		}
	}
	opts.query, opts.port = name, port
	return opts, nil
}

// netAddressQuery reads an IPv4 address, with or without a port, in the form a record keeps it.
func netAddressQuery(value string) (string, int, bool) {
	host, port := value, 0
	if h, p, ok := networkreport.SplitPeer(value); ok {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", 0, false
		}
		host, port = h, n
	}
	address, err := netip.ParseAddr(host)
	if err != nil || !address.Is4() || address.String() != host {
		return "", 0, false
	}
	return host, port, true
}

// netDiagnosticUsage and netDiagnosticExample are each verb's own syntax, so a
// refusal shows the command the reader typed rather than a family template.
func netDiagnosticUsage(verb string) string {
	if verb == "check" {
		return "<url-or-host> [<options>]"
	}
	return "<host> [--run <run>] [--json]"
}

func netDiagnosticExample(verb string) string {
	if verb == "check" {
		return "example.com"
	}
	return "registry.npmjs.org"
}

// netInvalidAddress refuses something that is not a destination coop can reason
// about: a wildcard, a path, a scheme a filtered run cannot use.
func netInvalidAddress(command string) error {
	return &ui.UsageError{
		Headline: fmt.Sprintf("Invalid network address for %q", command),
		Cause:    "Use an HTTPS URL or an exact hostname, such as example.com.",
		Rows:     [][2]string{{"Help:", ui.HelpCommand(command)}},
	}
}

// netCheckQuery decides which hypothetical the user asked for. A URL or name is
// TLS on its port — 443 unless the URL or --port says otherwise; an address
// carries no implied transport, so it requires the operator to say which one
// they mean, and is checked against a recorded run because a run's protected
// ranges are part of the answer.
func netCheckQuery(opts netDiagnosticOptions) (netDiagnosticOptions, error) {
	if address, err := netip.ParseAddr(opts.query); err == nil {
		if opts.policy.Protocol == "" || opts.run == "" {
			return opts, &ui.UsageError{
				Headline: "An IP address needs a run and connection type",
				Rows: [][2]string{
					{"Usage:", "coop net check <ip> --run <run> --protocol <tcp|udp> --port <n>"},
					{ui.Continuation, "coop net check <ip> --run <run> --icmp"},
					{"Help:", "coop help net check"},
				},
			}
		}
		opts.policy.Address = address
		if err := opts.policy.Validate(); err != nil {
			return opts, netCheckValueErr()
		}
		return opts, nil
	}
	if opts.policy.Protocol != "" && opts.policy.Protocol != "tls" {
		return opts, &ui.UsageError{
			Headline: fmt.Sprintf("Cannot check %q as %s", opts.query, strings.ToUpper(opts.policy.Protocol)),
			Cause:    "A hostname is checked as TLS. --protocol tcp|udp and --icmp apply to an IP address.",
			Rows:     [][2]string{{"Example:", "coop net check " + opts.query}, {"Help:", "coop help net check"}},
		}
	}
	host, port, err := netQueryHost(opts.query)
	if err != nil {
		return opts, netInvalidAddress("coop net check")
	}
	if opts.policy.Port != 0 {
		port = opts.policy.Port
	}
	if port == 0 {
		port = 443
	}
	opts.query, opts.policy = host, networkstate.PolicyQuery{Domain: host, Protocol: "tls", Port: port}
	if err := opts.policy.Validate(); err != nil {
		return opts, netCheckValueErr()
	}
	return opts, nil
}

// netCheckValueErr refuses a query the policy validator will not evaluate — an
// address family it cannot check, a transport that does not go with it. The
// cause states the whole accepted shape, because which half was wrong is
// exactly what the reader is missing.
func netCheckValueErr() error {
	return &ui.UsageError{
		Headline: "Invalid network address for \"coop net check\"",
		Cause:    "Check a hostname as TLS, or an IPv4 address with --protocol tcp|udp --port <n>, or --icmp.",
		Rows:     [][2]string{{"Help:", "coop help net check"}},
	}
}

// netQueryHost reduces what a person pastes to the normalized hostname and the
// port it names (0 when it names none).
func netQueryHost(value string) (string, int, error) {
	host, port, err := netSplitQuery(value)
	if err != nil {
		return "", 0, err
	}
	name, err := egress.NormalizeDomain(host, false)
	if err != nil {
		return "", 0, err
	}
	return name, port, nil
}

// netSplitQuery is the host, as typed, and port of an https:// URL, a host:port or a
// bare name. Only https is a filtered destination: a box reaches TLS.
func netSplitQuery(value string) (string, int, error) {
	host, port := value, 0
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
			return "", 0, errors.New("only https:// URLs are supported for filtered network access")
		}
		host = parsed.Hostname()
		if text := parsed.Port(); text != "" {
			port, _ = strconv.Atoi(text)
		}
	} else if h, p, ok := networkreport.SplitPeer(value); ok {
		host = h
		port, _ = strconv.Atoi(p)
	}
	return host, port, nil
}

func netEvidenceID(value string) bool {
	return len(value) == 32 && strings.Trim(value, "0123456789abcdef") == ""
}

func (a *app) netDiagnostic(verb string, args []string) (int, error) {
	opts, err := parseNetDiagnosticArgs(verb, args)
	if err != nil {
		return 2, err
	}
	if verb == "check" && opts.run == "" {
		return a.netCheckCurrent(opts)
	}
	if verb == "blocked" && !netEvidenceID(opts.query) {
		return a.netBlocked(opts)
	}
	evidence, err := openNetRunEvidence(opts.run)
	if err != nil {
		return netRunExit(err), err
	}
	defer evidence.Close()
	page, err := netExecutionsOf(evidence)
	if err != nil {
		return 1, err
	}
	p := ui.For(os.Stdout)
	if verb == "check" {
		runID, err := netResolveRun(page, opts.run, "coop net check")
		if err != nil {
			return netRunExit(err), err
		}
		// The local operator view: this is the host, not an outbound export, so
		// the name the caller just typed is not withheld from them.
		result, err := evidence.Why(runID, opts.policy, true)
		if err != nil {
			err = netRunErr(runID, err)
			return netRunExit(err), err
		}
		if opts.json {
			err = netWriteJSON(os.Stdout, result)
		} else {
			err = netRender(os.Stdout, func(b *bytes.Buffer) { writeNetHistoricalCheck(b, p, result) })
		}
		if err != nil {
			return 1, err
		}
		return netCheckExit(result.Allowed), nil
	}
	return a.netExplain(evidence, page, opts)
}

// netCheckExit is a check's answer as its exit status, documented on its help page: 0 when the
// rules allow the connection, 3 when they block it or new runs wait for approval. 1 stays "the
// check could not finish" and 2 rejected input, so a script can tell a refusal from a failure.
func netCheckExit(allowed bool) int {
	if allowed {
		return 0
	}
	return 3
}

// ----------------------------------------------------------------- check ----

// netCheckJSON is the machine form of a current-policy answer. It keeps the
// full identity of what was decided and how, so a script never parses prose.
type netCheckJSON struct {
	Version  int      `json:"version"`
	Kind     string   `json:"kind"`
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Protocol string   `json:"protocol"`
	Allowed  bool     `json:"allowed_by_policy"`
	Pending  bool     `json:"approval_pending"`
	Agents   []string `json:"agents,omitempty"`
	Verdict  string   `json:"verdict"`
	Cause    string   `json:"cause"`
}

// netCheckCurrent answers for a normal new run in this project: the approved
// project rules first, then the provider access each agent brings with it.
// Operator flags and MCP servers are per-launch inputs and are not assumed.
func (a *app) netCheckCurrent(opts netDiagnosticOptions) (int, error) {
	access, bundles, err := a.netCheckPolicy()
	if err != nil {
		return 1, err
	}
	answer := netCurrentCheck(access, opts.policy.Domain, opts.policy.Port, bundles)
	if opts.json {
		err = netWriteJSON(os.Stdout, netCheckJSON{Version: networkview.Version, Kind: "current", Host: opts.policy.Domain,
			Port: opts.policy.Port, Protocol: "tls", Allowed: answer.Allowed, Pending: answer.Pending, Agents: answer.Agents,
			Verdict: answer.Verdict, Cause: answer.Cause})
	} else {
		p := ui.For(os.Stdout)
		err = netRender(os.Stdout, func(b *bytes.Buffer) { writeNetCheck(b, p, answer) })
	}
	if err != nil {
		return 1, err
	}
	return netCheckExit(answer.Allowed), nil
}

// Read the project and accounts once for all destinations in a desktop refresh.
func (a *app) netCheckPolicy() (box.NetworkAccess, map[string]egress.Bundle, error) {
	repo, err := netProject(a.cfg.RepoOverride)
	if err != nil {
		return box.NetworkAccess{}, nil, ui.CommandFailed("\"coop net check\" needs a project", "Run it inside a project, or pass --run <run> for a recorded run.",
			[2]string{"Help:", "coop help net check"})
	}
	access, err := box.ProjectNetworkAccess(context.Background(), a.cfg, repo)
	if err != nil {
		return box.NetworkAccess{}, nil, err
	}
	bundles := map[string]egress.Bundle{}
	for _, name := range agents.Names() {
		// The hosts an agent brings depend on its account's sign-in method. An agent whose access
		// cannot be derived brings none; it simply does not answer here.
		if rules, err := box.ProviderAccessRules(context.Background(), a.cfg, name, egress.ClientCLI); err == nil {
			bundles[name] = egress.Bundle{Core: rules}
		}
	}
	return access, bundles, nil
}

func desktopProviderHosts(access box.NetworkAccess, bundles map[string]egress.Bundle, hosts []string) []string {
	allowed := make([]string, 0, len(hosts))
	for _, host := range hosts {
		if answer := netCurrentCheck(access, host, 443, bundles); answer.Allowed && len(answer.Agents) > 0 {
			allowed = append(allowed, host)
		}
	}
	return allowed
}

type netCheckAnswer struct {
	Allowed, Pending bool
	Verdict, Cause   string
	Agents           []string
	// Rule is the draft that would allow this destination, set only when nothing allows it today.
	// It is a rule to review, never a grant: `coop approve` is what turns one into authority.
	Rule egress.Rule
}

func netCurrentCheck(access box.NetworkAccess, host string, port int, bundles map[string]egress.Bundle) netCheckAnswer {
	target := networkreport.HostPort(host, strconv.Itoa(port))
	if access.Pending != nil && !access.Pending.Additive {
		// Answering against a policy that cannot launch would be a fiction.
		if access.Refused != nil {
			return netCheckAnswer{Pending: true, Verdict: netRefusedHeadline, Cause: access.Pending.Sentence() + " " + netRefusedFix}
		}
		return netCheckAnswer{Pending: true, Verdict: netPendingHeadline,
			Cause: netPendingReview}
	}
	switch access.Mode {
	case egress.Open:
		return netCheckAnswer{Allowed: true, Verdict: target + " is allowed — network access is unrestricted."}
	case egress.None:
		return netCheckAnswer{Verdict: target + " is blocked — network access is disabled."}
	}
	if access.Approval != nil && netRulesAllow(access.Approval.Envelope, host, port) {
		return netCheckAnswer{Allowed: true, Verdict: target + " is allowed by an approved project rule."}
	}
	var names []string
	for name, bundle := range bundles {
		if netRulesAllow(bundle.Core, host, port) {
			names = append(names, titleName(name))
		}
	}
	slices.Sort(names)
	switch len(names) {
	case 0:
		// A rule in the file that would allow it waits for approval while runs use the last one.
		if access.Pending != nil && access.Pending.Additive && netRulesAllow(access.Add, host, port) {
			return netCheckAnswer{Verdict: target + " is blocked — the rule that allows it is not approved yet.", Cause: netPendingReview}
		}
		// Telling someone to "add a rule" without the rule leaves them to derive the YAML from the
		// page. `coop net blocked` prints the smallest rule that would have allowed the destination;
		// a check for the same destination knows exactly as much, so it prints the same draft.
		return netCheckAnswer{Verdict: target + " is blocked — no approved rule allows it.",
			Rule: egress.Rule{To: egress.Destination{Domain: host}, Protocol: "tls", Ports: []int{port}}}
	case 1:
		return netCheckAnswer{Allowed: true, Agents: names, Verdict: target + " is allowed by " + names[0] + "'s provider access."}
	}
	return netCheckAnswer{Allowed: true, Agents: names,
		Verdict: target + " is allowed for " + ui.List(names, "and") + ".",
		Cause:   "Their provider access is included automatically."}
}

// netRulesAllow is the domain match the policy compiler performs, on the rules
// a person can see: exact or wildcard TLS names on the ports the rule names.
func netRulesAllow(rules []egress.Rule, host string, port int) bool {
	for _, rule := range rules {
		if rule.To.Domain != "" && rule.Protocol == "tls" && egress.MatchesDomain(rule.To.Domain, host) && slices.Contains(rule.Ports, port) {
			return true
		}
	}
	return false
}

// writeNetCheck is the whole answer: one sentence, and a second line only where
// the design gives one — the action for a destination no rule allows, or the
// shared note that several providers bring their own access. Nothing else is
// appended: no disclaimer, no fingerprint, no reason code; the command is
// documented as read-only and --json carries the technical detail.
func writeNetCheck(w io.Writer, p ui.Palette, answer netCheckAnswer) {
	glyph := p.Red("✗")
	if answer.Allowed {
		glyph = p.Green("✓")
	}
	fmt.Fprintf(w, "%s %s\n", glyph, answer.Verdict)
	if answer.Cause != "" {
		fmt.Fprintf(w, "  %s\n", answer.Cause)
	}
	if rule := netRuleYAML(answer.Rule); rule != "" {
		fmt.Fprintf(w, "\nAdd this rule under box.egress_rules in .agent/project.yaml:\n\n%s\nThen run:\n  %s\n", rule, p.Cyan("coop approve"))
	}
}

// writeNetHistoricalCheck names the run whose frozen rules answered, because
// that is what makes the answer different from a current one. It is the same
// one sentence: what the destination was, what decided it, and which run.
func writeNetHistoricalCheck(w io.Writer, p ui.Palette, result networkstate.PolicyExplanation) {
	destination := "the withheld remote address"
	switch {
	case !result.Withheld && result.Domain != "":
		destination = result.Domain
	case !result.Withheld && result.Peer != "":
		destination = result.Peer
	}
	transport := ""
	switch {
	case result.Port != 0:
		destination = networkreport.HostPort(destination, strconv.Itoa(result.Port))
		if result.Protocol != "tls" {
			transport = " over " + strings.ToUpper(result.Protocol)
		}
	case result.Protocol == "icmp":
		transport = " with an ICMP echo request"
	}
	run := " in run " + networkreport.ShortID(result.RunID) + "."
	subject := destination + transport
	if result.Allowed {
		writeNetCheck(w, p, netCheckAnswer{Allowed: true, Verdict: subject + " would be allowed by " + netCheckOrigin(result) + run})
		return
	}
	// A refusal with a compact name for its boundary says it in the verdict; any
	// other reason keeps its own retained sentence on the line beneath.
	if clause := netBlockedClause(result.Reason); clause != "" {
		writeNetCheck(w, p, netCheckAnswer{Verdict: subject + " would be blocked as " + clause + run})
		return
	}
	writeNetCheck(w, p, netCheckAnswer{Verdict: subject + " would be blocked" + run, Cause: sentence(result.Message)})
}

// netBlockedClause names the boundary that refused a recorded attempt as a noun
// phrase, for the one-sentence verdict. Only reasons with an exact short name
// are here; everything else keeps its full retained sentence, which is the
// point — a guessed clause would be a worse answer than the reason itself.
func netBlockedClause(reason string) string {
	switch reason {
	case "protected_destination", "unsafe_dns_answer":
		return "a protected address"
	case "unapproved_name":
		return "an unapproved remote address"
	case "address_not_allowed":
		return "an unapproved address"
	case "protocol_not_allowed":
		return "an unapproved connection type"
	case "port_not_allowed":
		return "an unapproved port"
	}
	return ""
}

// netCheckOrigin says where the grant came from in the operator's own words —
// their flag, the project's approved request, or a provider's bundle.
func netCheckOrigin(result networkstate.PolicyExplanation) string {
	for _, origin := range result.Origins {
		return netOriginText(origin)
	}
	if result.Rule != nil {
		return "a rule that run started with"
	}
	return "that run's rules"
}

// netOriginText says where a grant came from in the operator's own vocabulary —
// their flag, the repo's request, or a maintained provider bundle. A bundle
// version is technical detail: it belongs in --json, not in the sentence.
func netOriginText(origin networkstate.PolicyOrigin) string {
	switch origin.Kind {
	case "operator":
		return "your " + origin.Name + " flag"
	case "project":
		return "an approved project rule"
	case "provider":
		return titleName(origin.Provider) + "'s provider access"
	case "mcp":
		return "the MCP server " + origin.Name + " coop set up for that box"
	default:
		return origin.Kind
	}
}

// --------------------------------------------------------------- blocked ----

// netExplanation is one blocked host as a person asks about it: the run it was
// found in, and each materially different reason it was blocked there, with
// how often each repeated.
type netExplanation struct {
	Version int               `json:"version"`
	RunID   string            `json:"run_id"`
	Host    string            `json:"host"`
	Causes  []netExplainCause `json:"causes"`
	// SSH is what the run's SSH agent refused this host (or this host key) for, grouped by cause.
	SSH []netSSHCause `json:"ssh,omitempty"`
	// Fix is the entry the person view prints to allow this, when the record proves one.
	Fix *netFix `json:"fix,omitempty"`
	// NoFix is why there is no Fix, where the person view says why.
	NoFix string `json:"no_fix,omitempty"`
	// lossy: the run's record lost or trimmed refusals, so an absence here proves nothing.
	lossy bool
	// port is the one the query named, 0 for any: the port a likely fix for a lookup allows.
	port int
}

type netExplainCause struct {
	Count       int                           `json:"count"`
	Explanation networkstate.EventExplanation `json:"explanation"`
}

// netEventNotRetained is a refusal ID its run does not have. A run keeps only its newest refusals, so
// absence does not say whether this one aged out or never happened there, and the block says both.
func netEventNotRetained(runID string) error {
	short := networkreport.ShortID(runID)
	return ui.CommandFailed("Network run "+short+" has no record of that refusal",
		"A run keeps only its newest refusals, so this one may be too old, or the ID may be from another run.",
		[2]string{"What it kept:", "coop net inspect " + short})
}

func (a *app) netExplain(evidence *networkstate.Evidence, page networkstate.ExecutionPage, opts netDiagnosticOptions) (int, error) {
	p := ui.For(os.Stdout)
	runID, err := netResolveRun(page, opts.run, "coop net blocked")
	if err != nil {
		return netRunExit(err), err
	}
	result, err := evidence.Explain(runID, opts.query, true)
	if err != nil {
		if errors.Is(err, networkstate.ErrEventNotRetained) {
			return 1, netEventNotRetained(runID)
		}
		err = netRunErr(runID, err)
		return netRunExit(err), err
	}
	explanation := netExplanation{Version: networkview.Version, RunID: runID, Host: networkreport.Destination(result.Event.Name, result.Event.Peer, result.Event.DestinationID),
		Causes: []netExplainCause{{Count: 1, Explanation: result}}}
	if opts.json {
		return 0, netWriteJSON(os.Stdout, explanation)
	}
	return 0, netRender(os.Stdout, func(b *bytes.Buffer) { writeNetExplanation(b, p, time.Now(), explanation) })
}

// netBlockedRun is one run `coop net blocked` searches: a recorded run, its SSH log when it used
// SSH, or a run that has only its SSH log (an open run).
type netBlockedRun struct {
	id      string
	started time.Time
	network bool
	ssh     *sshagent.RunLogFile
}

// netBlocked finds the newest refusal of a host, or of an SSH server by its host key, in one run
// when named, otherwise in this project's runs newest first — never a refusal from some other
// project's box. A run's gateway refusals and its SSH agent's refusals are one answer.
func (a *app) netBlocked(opts netDiagnosticOptions) (int, error) {
	evidence, err := openNetEvidence()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		evidence = nil // a host that ran only open boxes has SSH logs and no network state
	case err != nil:
		return 1, err
	default:
		defer evidence.Close()
	}
	var page networkstate.ExecutionPage
	if evidence != nil {
		if page, err = netExecutionsOf(evidence); err != nil {
			return 1, err
		}
	}
	logs, unreadable, err := netSSHLogs()
	if err != nil {
		return 1, err
	}
	if evidence == nil && len(logs) == 0 {
		_, err := openNetRunEvidence(opts.run) // says that nothing was recorded here yet
		return netRunExit(err), err
	}
	var runs []netBlockedRun
	if opts.run != "" {
		open, err := a.netSSHOnlyRun(logs, page, opts.run, "coop net blocked")
		if err != nil {
			return 1, err
		}
		if open != nil {
			runs = []netBlockedRun{{id: open.Run, ssh: open}}
		} else {
			if evidence == nil {
				return 2, netUnknownRunErr(opts.run)
			}
			runID, err := netResolveRun(page, opts.run, "coop net blocked")
			if err != nil {
				return netRunExit(err), err
			}
			runs = []netBlockedRun{{id: runID, network: true, ssh: netSSHLogFor(logs, runID)}}
		}
	} else {
		repo, err := netProject(a.cfg.RepoOverride)
		if err != nil {
			return 1, &ui.UsageError{
				Headline: "Could not select a network run",
				Cause:    "Run this inside a project, or name the run it was blocked in.",
				Rows:     [][2]string{{"Usage:", "coop net blocked <host> --run <run>"}, {"Help:", "coop help net blocked"}},
			}
		}
		project := netResolvedPath(repo)
		byRun := netSSHByRun(logs)
		for _, run := range netFilterProject(page.Executions, project) {
			runs = append(runs, netBlockedRun{id: run.ID, started: run.StartedAt, network: true, ssh: byRun[run.ID]})
		}
		for _, log := range netSSHOnly(logs, page.Executions, project) {
			runs = append(runs, netBlockedRun{id: log.Run, started: log.Started, ssh: &log})
		}
		slices.SortStableFunc(runs, func(x, y netBlockedRun) int { return y.started.Compare(x.started) })
	}
	p := ui.For(os.Stdout)
	lossy := false
	for _, run := range runs {
		explanation := netExplanation{Version: networkview.Version, RunID: run.id, Host: opts.query, port: opts.port}
		if run.network && opts.hostKey == "" {
			if explanation, err = netExplainHost(evidence, run.id, opts.query, opts.port); err != nil {
				err = netRunErr(run.id, err)
				if opts.run == "" {
					return 1, err // the person named no run; one of the project's went away meanwhile
				}
				return netRunExit(err), err
			}
		}
		if explanation.Causes == nil {
			explanation.Causes = []netExplainCause{}
		}
		explanation.SSH = netSSHCauses(run.ssh, opts.query, opts.port, opts.hostKey)
		if len(explanation.Causes) == 0 && len(explanation.SSH) == 0 {
			lossy = lossy || explanation.lossy || run.ssh != nil && (run.ssh.Lost != 0 || run.ssh.Unreadable != 0)
			continue
		}
		if opts.json {
			explanation.Fix = netExplanationFix(explanation)
			if explanation.Fix == nil {
				explanation.NoFix = netExplanationNoFix(explanation)
			}
			return 0, netWriteJSON(os.Stdout, explanation)
		}
		return 0, netRender(os.Stdout, func(b *bytes.Buffer) { writeNetBlocked(b, p, time.Now(), explanation, opts.hostKey) })
	}
	// No match exits 1, as grep does, so a script can tell it from a recorded block without
	// reading the answer.
	if opts.json {
		return 1, netWriteJSON(os.Stdout, netExplanation{Version: networkview.Version, Host: opts.query, Causes: []netExplainCause{}})
	}
	// Absence is stated only over a complete search: a partial read means the
	// block may simply be in a record coop could not open.
	scope := "in this project's runs"
	if opts.run != "" {
		scope = "in run " + networkreport.ShortID(runs[0].id)
	}
	// A run that trimmed its oldest refusals (or lost records) may have dropped this one.
	complete := !page.Incomplete && page.Unreadable == 0 && unreadable == 0 && !lossy
	if opts.hostKey != "" {
		// A host key is no destination coop net check could answer for.
		return 1, netRender(os.Stdout, func(b *bytes.Buffer) {
			if !complete {
				fmt.Fprintf(b, "%s %s\n\n", p.Yellow("⚠"), p.Yellow(netIncompleteRecording))
			}
			fmt.Fprintf(b, "No recorded block for the server with host key %s %s.\n", opts.hostKey, scope)
		})
	}
	asked := opts.query
	if opts.port != 0 {
		asked = networkreport.HostPort(asked, strconv.Itoa(opts.port))
	}
	return 1, netRender(os.Stdout, func(b *bytes.Buffer) { writeNetNoBlock(b, p, asked, scope, complete) })
}

// writeNetBlocked is one run's answer: the gateway's explanation of the host, with the SSH agent's
// refusals of it under it, or the SSH agent's alone.
func writeNetBlocked(w io.Writer, p ui.Palette, now time.Time, explanation netExplanation, hostKey string) {
	if len(explanation.Causes) == 0 {
		writeNetSSHBlocked(w, p, now, explanation.RunID, explanation.Host, hostKey, explanation.SSH)
		return
	}
	writeNetExplanation(w, p, now, explanation)
	if len(explanation.SSH) != 0 {
		writeNetSSHAlso(w, explanation.SSH)
	}
}

// writeNetNoBlock answers "nothing blocked this here" — and only says it as an
// absence when the search was complete.
func writeNetNoBlock(w io.Writer, p ui.Palette, host, scope string, complete bool) {
	if !complete {
		fmt.Fprintf(w, "%s %s\n\n", p.Yellow("⚠"), p.Yellow(netIncompleteRecording))
	}
	fmt.Fprintf(w, "No recorded block for %s %s.\n", host, scope)
	if !strings.Contains(host, ".") {
		return // coop net check takes no service name
	}
	fmt.Fprintf(w, "\nCheck current access\n  %s\n", p.Cyan("coop net check "+host))
}

// netIncompleteRecording is the one warning that goes before any next action:
// what follows is a lower bound, not the whole story.
const netIncompleteRecording = "Recording is incomplete; some blocked attempts may be missing"

// netExplainHost reads one run for every refusal of one host and groups the
// repeats by what actually differed — the boundary, the reason, the port, the service — so
// a name refused forty times reads as one cause, and two different refusals
// of it read as two. A port other than 0 keeps the refusals on that port and the
// ones that record none, such as a DNS lookup, which may have been for it.
func netExplainHost(evidence *networkstate.Evidence, runID, host string, port int) (netExplanation, error) {
	inspection, err := evidence.Inspect(runID, time.Now(), true)
	if err != nil {
		return netExplanation{}, err
	}
	loss := inspection.Observed.Loss
	out := netExplanation{Version: networkview.Version, RunID: runID, Host: host, port: port,
		lossy: loss.Unknown || loss.Records != 0 || loss.DetailTruncated}
	type group struct {
		newest networkview.Denial
		count  int
	}
	index := map[string]*group{}
	var order []string
	for _, denial := range inspection.Observed.Denials {
		address, _, _ := networkreport.SplitPeer(denial.Peer)
		if denial.Name != host && (denial.Name != "" || address != host) || port != 0 && denial.Port != nil && *denial.Port != port {
			continue
		}
		key := networkreport.RefusalLabel(denial) + " " + denial.Request // two refused requests are two causes
		if index[key] == nil {
			index[key] = &group{newest: denial}
			order = append(order, key)
		}
		index[key].count++
		if denial.At.After(index[key].newest.At) {
			index[key].newest = denial
		}
	}
	for _, key := range order {
		result, err := evidence.Explain(runID, index[key].newest.ID, true)
		if err != nil {
			return netExplanation{}, err
		}
		out.Causes = append(out.Causes, netExplainCause{Count: index[key].count, Explanation: result})
	}
	return out, nil
}

// writeNetExplanation states the blocked destination, which run and when, and
// each cause in plain words. When the retained evidence itself proves the
// hostname, transport and port, the smallest rule that would allow it is shown
// ready to paste; DNS-only, protected or thin evidence gets no rule at all —
// never an invented one — and incomplete recording is said before any action.
func writeNetExplanation(w io.Writer, p ui.Palette, now time.Time, explanation netExplanation) {
	first := explanation.Causes[0].Explanation.Event
	title := explanation.Host
	if port := netTitlePort(explanation.Causes); port != 0 && first.Name != "" {
		title = networkreport.HostPort(title, strconv.Itoa(port))
	}
	fmt.Fprintf(w, "%s\n", p.Bold(p.Cyan(title+" "+netBlockedVerb(first.Reason))))
	detail := "Run " + networkreport.ShortID(explanation.RunID) + " · " + networkreport.WhenAt(now, first.At)
	if len(explanation.Causes) == 1 && first.Service != "" {
		detail += " · service " + first.Service
	}
	// A name beside a recorded peer is the run's own lookup attributing a direct connection: the
	// address it was seen going to stays on screen, so it never reads as a connection made by name.
	if host, _, ok := networkreport.SplitPeer(first.Peer); ok && len(explanation.Causes) == 1 && first.Name != "" {
		detail += " · address " + host
	}
	if len(explanation.Causes) == 1 && first.Request != "" {
		detail += " · request " + first.Request
	}
	fmt.Fprintf(w, "  %s\n", p.Dim(detail))
	var candidate *networkview.Candidate
	if len(explanation.Causes) == 1 {
		cause := explanation.Causes[0]
		line := netBlockedCause(cause.Explanation, false)
		if cause.Count > 1 {
			line += " It happened " + strconv.Itoa(cause.Count) + " times."
		}
		fmt.Fprintf(w, "\n%s\n", line)
		candidate = cause.Explanation.Event.Candidate
	} else {
		// Two different refusals of one name are two facts: each says what was
		// tried, how often, and why, under its own row.
		fmt.Fprintln(w)
		for _, cause := range explanation.Causes {
			event := cause.Explanation.Event
			fmt.Fprintf(w, "  %s\n    %s\n", netCauseLabel(event, cause.Count), netBlockedCause(cause.Explanation, true))
			if candidate == nil && event.Candidate != nil {
				candidate = event.Candidate
			}
		}
	}
	// Incomplete evidence is a warning about everything above AND a reason not
	// to print a rule: a record that lost detail cannot prove the smallest one.
	if explanation.Causes[0].Explanation.DetailTruncated {
		fmt.Fprintf(w, "\n%s %s\n", p.Yellow("⚠"), p.Yellow(netIncompleteRecording))
		return
	}
	if entry := netSSHEntry(explanation); entry != "" {
		// SSH is asked for in one place, box.ssh, never as a network rule.
		fmt.Fprintf(w, "\nAdd this host under box.ssh in .agent/project.yaml:\n\n%s\nThen run:\n  %s\n", entry, p.Cyan("coop approve"))
		return
	}
	if candidate != nil {
		fmt.Fprintf(w, "\nAdd this rule under box.egress_rules in .agent/project.yaml:\n\n%s\nThen run:\n  %s\n", netRuleYAML(candidate.Rule), p.Cyan("coop approve"))
		return
	}
	if rule, assumption, ok := netLikelyRule(explanation); ok {
		fmt.Fprintf(w, "\nLikely fix: %s, add this rule under box.egress_rules in .agent/project.yaml:\n\n%s\nThen run:\n  %s\n",
			assumption, netRuleYAML(rule), p.Cyan("coop approve"))
		return
	}
	if rule, ok := netAddressRule(explanation); ok {
		fmt.Fprintf(w, "\nAdd this rule under box.egress_rules in .agent/project.yaml:\n\n%s\n%s\n\nThen run:\n  %s\n",
			netRuleYAML(rule), netAddressRuleNote, p.Cyan("coop approve"))
		return
	}
	lines, hosts := netSecretLines(explanation), netSecretHostRules(explanation)
	if len(lines) == 0 && len(hosts) == 0 {
		if reason := netExplanationNoFix(explanation); reason != "" {
			fmt.Fprintf(w, "\n%s\n", reason)
		}
		return
	}
	if len(lines) != 0 {
		fmt.Fprintf(w, "\nTo use the secret on this request, add this line under the secret's name in box.secrets in .agent/project.yaml:\n\n")
		for _, line := range lines {
			fmt.Fprintf(w, "  - %s\n", line)
		}
		if slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "/*") }) {
			fmt.Fprintln(w, "\nA * stands for a part of the path co:op did not record, because it may hold a value.")
			fmt.Fprintln(w, "It matches any one part. Write the exact part instead to allow less.")
		}
	}
	for _, rule := range hosts {
		fmt.Fprintf(w, "\nTo allow a request that carries no secret, add this rule under box.egress_rules in .agent/project.yaml:\n\n%s", netRuleYAML(rule))
		fmt.Fprintf(w, "\nIt allows every request to %s.\n", rule.To.Domain)
	}
	fmt.Fprintf(w, "\nThen run:\n  %s\n", p.Cyan("coop approve"))
}

// netFix is an entry to add to File under Key, then approve with Then. Likely is set when the
// record shows only a lookup, so the rule assumes how the name was used.
type netFix struct {
	File   string `json:"file"`
	Key    string `json:"key"`
	YAML   string `json:"yaml"`
	Likely bool   `json:"likely,omitempty"`
	Then   string `json:"then"`
}

// netExplanationFix is the entry writeNetExplanation prints, as data: none for incomplete records,
// and none where the person view lists secret lines instead.
func netExplanationFix(explanation netExplanation) *netFix {
	if len(explanation.Causes) == 0 || explanation.Causes[0].Explanation.DetailTruncated {
		return nil
	}
	fix := func(key, yaml string, likely bool) *netFix {
		return &netFix{File: project.File, Key: key, YAML: yaml, Likely: likely, Then: "coop approve"}
	}
	if entry := netSSHEntry(explanation); entry != "" {
		return fix("box.ssh", entry, false)
	}
	for _, cause := range explanation.Causes {
		if candidate := cause.Explanation.Event.Candidate; candidate != nil {
			return fix("box.egress_rules", netRuleYAML(candidate.Rule), false)
		}
	}
	if rule, _, ok := netLikelyRule(explanation); ok {
		return fix("box.egress_rules", netRuleYAML(rule), true)
	}
	if rule, ok := netAddressRule(explanation); ok {
		return fix("box.egress_rules", netRuleYAML(rule), false)
	}
	return nil
}

// netAddressNoDraftReason is why direct connections to one address with no name get no rule
// (netAddressRule): the address is not public, or every port tried is one the gateway uses.
// A protected address already says so in its cause.
func netAddressNoDraftReason(explanation netExplanation) string {
	host, gateway := "", true
	for _, cause := range explanation.Causes {
		event := cause.Explanation.Event
		address, _, ok := networkreport.SplitPeer(event.Peer)
		if event.Kind != "direct_tcp_attempt" || event.Reason != "fixed_egress_policy" || event.Name != "" || !ok ||
			event.Port == nil || host != "" && address != host {
			return ""
		}
		host = address
		gateway = gateway && (*event.Port == 443 || *event.Port == 53)
	}
	ip, err := netip.ParseAddr(host)
	switch {
	case err != nil || !ip.Is4():
		return ""
	case !egress.PublicAnswer(ip, nil):
		return "co:op offers rules for public addresses only."
	case gateway:
		return "No rule is offered for ports 443 and 53. The gateway uses them itself."
	}
	return ""
}

// netAddressRuleNote is what a rule for an address allows, said wherever one is drafted or reviewed.
const netAddressRuleNote = "A rule for an address allows every service at that address on its ports. co:op cannot check a name or what is sent."

// netAddressRule is the raw TCP rule that would have let direct connections to one address through,
// when the record has no name for it: the record proves the address, the port and TCP. Ports 443 and
// 53 belong to the gateway, so they join no draft. A private or shared address gets none, because
// coop net settings adds rules for public addresses only.
func netAddressRule(explanation netExplanation) (egress.Rule, bool) {
	host := ""
	var ports []int
	for _, cause := range explanation.Causes {
		event := cause.Explanation.Event
		address, _, ok := networkreport.SplitPeer(event.Peer)
		if event.Kind != "direct_tcp_attempt" || event.Reason != "fixed_egress_policy" || event.Name != "" || !ok ||
			event.Port == nil || host != "" && address != host {
			return egress.Rule{}, false
		}
		host = address
		if *event.Port != 443 && *event.Port != 53 {
			ports = append(ports, *event.Port)
		}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() || !egress.PublicAnswer(ip, nil) || len(ports) == 0 {
		return egress.Rule{}, false
	}
	rules, err := egress.NormalizeRules([]egress.Rule{{To: egress.Destination{IP: host}, Protocol: "tcp", Ports: ports}})
	if err != nil {
		return egress.Rule{}, false
	}
	return rules[0], true
}

// netSSHEntry is the box.ssh entry that would have let the gateway's SSH route take these
// refusals, when every one of them is an SSH host box.ssh did not list: its host, and its port
// when that is not 22. Anything else (a private address, a bad request) is no entry to add.
func netSSHEntry(explanation netExplanation) string {
	name, port := "", 0
	for _, cause := range explanation.Causes {
		event := cause.Explanation.Event
		if event.Kind != "ssh_denied" || event.Reason != "ssh_host_unapproved" || event.Name == "" || event.Port == nil ||
			name != "" && (event.Name != name || *event.Port != port) {
			return ""
		}
		name, port = event.Name, *event.Port
	}
	if name == "" {
		return ""
	}
	entry := fmt.Sprintf("  - host: %s\n", name)
	if port != 22 {
		entry += fmt.Sprintf("    port: %d\n", port)
	}
	return entry
}

// netSecretHostRules are the network rules that would have let a request through a secret's host
// when it carried no secret and no box.secrets line matched it: the broker then allows what the
// network rules allow on port 443. A box.secrets line could allow less, but only on a plain path,
// which the record cannot prove, so the rule is the one fix it names.
func netSecretHostRules(explanation netExplanation) []egress.Rule {
	var out []egress.Rule
	for _, cause := range explanation.Causes {
		event := cause.Explanation.Event
		if event.Reason != "secret_host_request_refused" || event.Name == "" ||
			slices.ContainsFunc(out, func(rule egress.Rule) bool { return rule.To.Domain == event.Name }) {
			continue
		}
		out = append(out, egress.Rule{To: egress.Destination{Domain: event.Name}, Protocol: "tls", Ports: []int{443}})
	}
	return out
}

// netSecretLines are the box.secrets lines that would have let a secret be used on the requests it
// was refused on because no line lists them. The record keeps the request's method and path with
// every part that could hold a value shown as "*", which a line reads as any one part, so the line
// is never narrower than the request. A request whose class lost its end ("…") or names a method a
// line cannot gets no line: a guessed one could allow the wrong thing.
func netSecretLines(explanation netExplanation) []string {
	var out []string
	for _, cause := range explanation.Causes {
		event := cause.Explanation.Event
		if event.Reason != "secret_request_refused" || event.Request == "" {
			continue
		}
		method, path, ok := strings.Cut(event.Request, " ")
		if !ok || strings.Contains(path, "…") {
			continue
		}
		path, _, _ = strings.Cut(path, "?") // a line matches every query
		if path != "/" {
			path = strings.TrimSuffix(path, "/")
		}
		line, err := egress.ParseRequestLine(method + " https://" + event.Name + path)
		if err != nil {
			continue
		}
		if text := line.String(); !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	return out
}

// netTitlePort is the port the title names: the first cause's, unless another cause recorded a
// different one, when no single port describes what was blocked.
func netTitlePort(causes []netExplainCause) int {
	first := causes[0].Explanation.Event.Port
	if first == nil {
		return 0
	}
	for _, cause := range causes[1:] {
		if port := cause.Explanation.Event.Port; port != nil && *port != *first {
			return 0
		}
	}
	return *first
}

// netLikelyRule is the one draft a record that cannot prove a rule earns, with what it assumes. A
// lookup refused only because no rule names the host proves the name, not the port, so TLS on 443
// — what most lookups are for — is offered as the likely fix rather than as something the record
// proved. A direct connection to a name the run resolved proves the name and port but not TLS, the
// one thing a rule for a name allows, so TLS on its port is the likely fix — except on port 80,
// where plain HTTP is what it almost surely was, so that port joins no draft but leaves the other
// ports' draft standing. Any other cause beside these (a protected answer, a connection the gateway
// refused) leaves the decision to that evidence. A lookup's draft takes the port the query named.
func netLikelyRule(explanation netExplanation) (egress.Rule, string, bool) {
	name, lookups, plain, asked := "", 0, 0, 0
	var ports []int
	for _, cause := range explanation.Causes {
		event := cause.Explanation.Event
		if event.Name == "" || name != "" && event.Name != name {
			return egress.Rule{}, "", false
		}
		name = event.Name
		switch {
		case event.Kind == "tls_denied" && event.Reason == "unapproved_name" && event.Port != nil && *event.Port == 443:
			// The gateway drafts a rule only for a port the run's policy already carries TLS
			// on. A run with no TLS rule at all has none, and a program that goes through the
			// box's proxy is refused there by name: it asked for this name on the HTTPS port.
			asked++
		case event.Kind == "dns_denied" && event.Reason == "unapproved_name":
			lookups++
		case event.Kind == "direct_tcp_attempt" && event.Reason == "fixed_egress_policy" && event.Port != nil && *event.Port == 80:
			plain++
		case event.Kind == "direct_tcp_attempt" && event.Reason == "fixed_egress_policy" && event.Port != nil:
			ports = append(ports, *event.Port)
		default:
			return egress.Rule{}, "", false
		}
	}
	switch {
	case name == "" || lookups != 0 && (len(ports) != 0 || plain != 0):
		return egress.Rule{}, "", false
	case asked != 0 && len(ports) == 0 && plain == 0:
		return egress.Rule{To: egress.Destination{Domain: name}, Protocol: "tls", Ports: []int{443}}, "if the program used TLS, as https:// does", true
	case asked != 0:
		return egress.Rule{}, "", false
	case lookups != 0 && explanation.port != 0 && explanation.port != 443:
		return egress.Rule{To: egress.Destination{Domain: name}, Protocol: "tls", Ports: []int{explanation.port}}, "if the program looked up this name to connect over TLS on that port", true
	case lookups != 0:
		return egress.Rule{To: egress.Destination{Domain: name}, Protocol: "tls", Ports: []int{443}}, "most programs look up a name to connect over HTTPS on port 443.\nIf this one did", true
	case len(ports) == 0:
		return egress.Rule{}, "", false
	}
	slices.Sort(ports)
	return egress.Rule{To: egress.Destination{Domain: name}, Protocol: "tls", Ports: slices.Compact(ports)}, "if the program used TLS, as https:// does", true
}

// netBlockedCause is the sentence one refusal reads as. The retained reason
// mapping in internal/networkstate answers for every code; the cases here are
// the ones this view says more precisely, because it knows what was tried —
// a DNS lookup and a TLS connection refused for the same reason are not the
// same sentence, and under a cause row the kind is already in the row above.
// grouped selects that shorter form.
func netBlockedCause(explanation networkstate.EventExplanation, grouped bool) string {
	event := explanation.Event
	switch event.Reason {
	case "unapproved_name":
		what := "connection"
		if netCauseKind(event.Kind) == "dns" {
			what = "lookup"
		}
		if grouped {
			return "No approved rule allowed the " + what + "."
		}
		if what == "lookup" {
			return "No approved rule allowed this DNS lookup."
		}
		return "No approved rule allowed this TLS connection."
	case "protected_destination", "unsafe_dns_answer":
		return "This address is protected. Project rules cannot allow it."
	case "fixed_egress_policy":
		// A direct connection skips the gateway: TCP to an address on a port the gateway does not
		// capture, which a rule for the name it resolved from covers only as TLS on a listed port.
		// That is the surprise when the name is approved.
		if grouped {
			return "No approved rule allowed the direct connection."
		}
		if event.Name != "" {
			return "No approved rule allowed this direct connection. A rule for a hostname covers TLS only, on the ports it lists."
		}
		return "No approved rule allowed this direct connection."
	case "tls_ech_unsupported":
		return "This connection uses encrypted TLS names, which filtered networking does not support."
	case "upstream_unreachable":
		return "The upstream connection failed."
	case "observation_unavailable":
		return "co:op could not record enough information to explain this attempt."
	}
	return sentence(explanation.Message)
}

// netBlockedVerb keeps three different things apart in the title: a policy
// refusal, an attempt that never reached its destination, and an attempt coop
// could not record enough about to explain.
func netBlockedVerb(reason string) string {
	switch reason {
	case "observation_unavailable", "unknown_reason":
		return "could not be checked"
	case "tls_ech_unsupported", "tls_malformed", "tls_hello_too_large", "tls_inspection_timeout",
		"tls_inspection_unavailable", "upstream_unreachable", "unsupported_capability",
		"gateway_connection_capacity", "gateway_lease_capacity", "gateway_lease_refused", "gateway_unavailable",
		"enforcement_unavailable", "clock_unavailable", "clock_deadline_invalid", "dns_unavailable", "dns_no_address",
		"dns_ttl_expired", "dns_capacity_exceeded", "dns_upstream_invalid",
		"gateway_admission_invalid", "gateway_destination_unknown",
		"controller_message_invalid", "controller_socket_unavailable", "controller_stopped",
		"secret_broker_upstream_unavailable":
		return "could not be reached"
	}
	return "was blocked"
}

// netCauseLabel is one cause's own row: what was tried, on which port when the
// evidence recorded one, and how many attempts it groups.
func netCauseLabel(event networkview.Denial, count int) string {
	label := networkreport.TransportLabel(netCauseKind(event.Kind))
	if event.Port != nil {
		label += " on port " + strconv.Itoa(*event.Port)
	}
	if event.Service != "" {
		label += " · service " + event.Service
	}
	if event.Request != "" {
		label += " · request " + event.Request
	}
	return label + " · " + ui.Count(count, "attempt")
}

func netCauseKind(kind string) string {
	switch kind {
	case "dns_denied":
		return "dns"
	case "tls_denied":
		return "tls"
	case "ssh_denied":
		return "ssh"
	case "direct_tcp_attempt":
		return "direct connection"
	case "admission_failed":
		return "admission"
	}
	return kind
}

// netRuleYAML is the smallest valid `egress_rules` list item for one rule, in
// the shape a person pastes under the named key. It is a draft to review, never
// a grant: only `coop approve` turns it into authority.
func netRuleYAML(rule egress.Rule) string {
	var b strings.Builder
	switch {
	case rule.To.Domain != "":
		fmt.Fprintf(&b, "  - to: {domain: %q}\n", rule.To.Domain)
	case rule.To.IP != "":
		fmt.Fprintf(&b, "  - to: {ip: %q}\n", rule.To.IP)
	case rule.To.CIDR != "":
		fmt.Fprintf(&b, "  - to: {cidr: %q}\n", rule.To.CIDR)
	case rule.To.Service != "":
		fmt.Fprintf(&b, "  - to: {service: %q}\n", rule.To.Service)
	}
	if rule.Protocol != "" {
		fmt.Fprintf(&b, "    protocol: %s\n", rule.Protocol)
	}
	if len(rule.Ports) != 0 {
		fmt.Fprintf(&b, "    ports: [%s]\n", netPortList(rule.Ports))
	}
	if len(rule.Types) != 0 {
		fmt.Fprintf(&b, "    types: [%s]\n", strings.Join(rule.Types, ", "))
	}
	return b.String()
}

// netExplanationNoFix is why the person view offers no entry, for an explanation that has none: ""
// when it has nothing to say, and always "" for a record that lost detail, which says that instead
// and so cannot prove why no rule fits. The person view and --json both ask it.
func netExplanationNoFix(explanation netExplanation) string {
	if len(explanation.Causes) == 0 || explanation.Causes[0].Explanation.DetailTruncated ||
		len(netSecretLines(explanation)) != 0 || len(netSecretHostRules(explanation)) != 0 {
		return ""
	}
	return netNoDraftReason(explanation)
}

// netNoDraftReason says why this refusal comes with no rule to copy, and says
// it ONLY where a rule is the kind of thing that could have helped. A protected
// address, an unsupported capability or a connection that failed on its own
// already said so in its cause; repeating it as rule advice would imply the
// destination should be allowed. So did the agent's sign-in broker: it refused
// a request to a provider the run may reach, and no rule changes what a
// sign-in may carry. What is left is the honest case: the record names no
// transport or port, so there is nothing exact to write down. A connection to an
// address with no name gets a rule only where coop net settings adds one, so it
// says which of those limits it met.
func netNoDraftReason(explanation netExplanation) string {
	if reason := netAddressNoDraftReason(explanation); reason != "" {
		return reason
	}
	event := explanation.Causes[0].Explanation.Event
	if netBlockedVerb(event.Reason) != "was blocked" || event.Port != nil {
		return ""
	}
	switch event.Reason {
	case "service_not_approved":
		if event.Name == "" {
			return ""
		}
		return fmt.Sprintf("If %q is a service of this project, add a rule with to: {service: %q}, its protocol and its port under box.egress_rules in %s. Then run coop approve.",
			event.Name, event.Name, project.File)
	case "protected_destination", "unsafe_dns_answer", "tls_name_missing", "tls_name_invalid", "dns_type_unsupported",
		"native_account_unavailable", "native_broker_revoked", "native_broker_request_refused",
		"native_broker_account_refused", "native_broker_origin_refused", "native_broker_connect_refused",
		"native_broker_model_refused", "native_broker_body_refused",
		"secret_request_refused", "secret_path_refused", "secret_upgrade_refused", "secret_method_override_refused",
		"secret_host_request_refused", "secret_broker_connect_refused",
		"secret_broker_origin_refused", "secret_broker_encoding_refused":
		return ""
	}
	return "The record has no connection type or port to use in a rule."
}

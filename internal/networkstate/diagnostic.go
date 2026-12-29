package networkstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/randid"
)

const retainedIntegrity = "retained-evidence-only"

// Absence from a bounded detail ring does not prove that this particular event
// existed or expired. Keep that distinction in both human and machine output.
var ErrEventNotRetained = errors.New("that refusal is not recorded for this run")

// PolicyExplanation is hypothetical admission, not an observed connection or
// launch capability. The owner-private policy itself never crosses this API.
type PolicyExplanation struct {
	Version           int         `json:"version"`
	Kind              string      `json:"kind"`
	RunID             string      `json:"run_id"`
	PolicyFingerprint string      `json:"policy_fingerprint"`
	Integrity         string      `json:"integrity"`
	Mode              egress.Mode `json:"mode"`
	Domain            string      `json:"domain,omitempty"`
	Peer              string      `json:"peer,omitempty"`
	Protocol          string      `json:"protocol"`
	Port              int         `json:"port,omitempty"`
	// ProtectedScope says whether this run's host address inventory was
	// available to the check. "not-retained" means the permanent denials were
	// evaluated from the fixed ranges alone, so this verdict is narrower.
	ProtectedScope string         `json:"protected_scope,omitempty"`
	Allowed        bool           `json:"allowed_by_policy"`
	Reason         string         `json:"reason"`
	Message        string         `json:"message"`
	Resolution     string         `json:"resolution"`
	CurrentPolicy  string         `json:"current_policy"`
	RuleID         string         `json:"rule_id,omitempty"`
	Rule           *PolicyRule    `json:"rule,omitempty"`
	Origins        []PolicyOrigin `json:"origins,omitempty"`
	Withheld       bool           `json:"destination_withheld"`
}

// PolicyQuery is the hypothetical this check evaluates. Exactly one of Domain
// or Address is set. A domain is TLS on the port asked about, 443 unless the
// operator names another. An address needs an explicit transport: a bare IP
// does not imply TLS, and guessing one would answer a question nobody asked.
type PolicyQuery struct {
	Domain   string
	Address  netip.Addr
	Protocol string
	Port     int
}

// Validate is the one place a hypothetical is checked, so the CLI refuses a
// nonsense transport before opening any evidence.
func (q PolicyQuery) Validate() error {
	invalid := errors.New("a policy query takes one exact domain (checked as TLS on 443, unless --port says otherwise), or one IPv4 address with --protocol tcp|udp --port <n>, or --icmp")
	switch {
	case q.Domain != "" && q.Address.IsValid():
		return invalid
	case q.Domain != "":
		if q.Protocol != "tls" || q.Port < 1 || q.Port > 65535 {
			return invalid
		}
	case !q.Address.IsValid() || q.Address.Is4In6() || q.Address.Zone() != "":
		return invalid
	case q.Protocol == "icmp":
		if q.Port != 0 || !q.Address.Is4() {
			return invalid
		}
	case q.Protocol == "tcp" || q.Protocol == "udp":
		if q.Port < 1 || q.Port > 65535 {
			return invalid
		}
	default:
		return invalid
	}
	return nil
}

// Diagnostic-owned projections deliberately do not embed authority types.
// Extending a private rule or origin must not silently extend public output.
type PolicyRule struct {
	To       PolicyDestination `json:"to"`
	Protocol string            `json:"protocol"`
	Ports    []int             `json:"ports,omitempty"`
	Types    []string          `json:"types,omitempty"`
}

type PolicyDestination struct {
	Domain  string `json:"domain,omitempty"`
	CIDR    string `json:"cidr,omitempty"`
	Service string `json:"service,omitempty"`
}

type PolicyOrigin struct {
	Kind          string        `json:"kind"`
	Name          string        `json:"name,omitempty"`
	Version       string        `json:"version,omitempty"`
	Feature       string        `json:"feature,omitempty"`
	Provider      string        `json:"provider,omitempty"`
	Client        egress.Client `json:"client,omitempty"`
	Backend       string        `json:"backend,omitempty"`
	AuthMode      string        `json:"auth_mode,omitempty"`
	BundleVersion string        `json:"bundle_version,omitempty"`
}

type EventExplanation struct {
	Version           int                `json:"version"`
	Kind              string             `json:"kind"`
	RunID             string             `json:"run_id"`
	Epoch             string             `json:"gateway_epoch"`
	PolicyFingerprint string             `json:"policy_fingerprint"`
	Integrity         string             `json:"integrity"`
	Event             networkview.Denial `json:"event"`
	Message           string             `json:"message"`
	CurrentPolicy     string             `json:"current_policy"`
	CandidateState    string             `json:"candidate_state"`
	DetailTruncated   bool               `json:"detail_truncated"`
}

func (e *Evidence) Why(runID string, query PolicyQuery, exportDestinations bool) (PolicyExplanation, error) {
	if err := query.Validate(); err != nil {
		return PolicyExplanation{}, err
	}
	name := ""
	if query.Domain != "" {
		var err error
		if name, err = egress.NormalizeDomain(query.Domain, false); err != nil {
			return PolicyExplanation{}, errors.New("a policy query takes one exact domain, checked as TLS on the port it names")
		}
	}
	record, err := e.Execution(runID)
	if err != nil {
		return PolicyExplanation{}, err
	}
	policy, err := e.recordedPolicy(record)
	if err != nil {
		return PolicyExplanation{}, err
	}
	var decision egress.Decision
	if name != "" {
		decision = policy.Domain(name, query.Port)
	} else {
		// Echo-request is the one qualified ICMP message, so the hypothetical
		// uses exactly it rather than inventing a type the grammar would refuse.
		kind := 0
		if query.Protocol == "icmp" {
			kind = 8
		}
		decision = policy.Address(query.Address, query.Protocol, query.Port, kind, 0, record.Protected)
		if !decision.Allowed {
			if id := serviceGrant(policy, record.Services, query); id != "" {
				decision = egress.Decision{Allowed: true, Reason: "rule_allowed", RuleID: id}
			}
		}
	}
	out := PolicyExplanation{Version: networkview.Version, Kind: "hypothetical", RunID: record.ID,
		PolicyFingerprint: policy.Fingerprint, Integrity: retainedIntegrity, Mode: policy.Mode,
		Protocol: query.Protocol, Port: query.Port, Allowed: decision.Allowed, Reason: decision.Reason,
		Message: DiagnosticReason(decision.Reason), Resolution: "not_evaluated", CurrentPolicy: "not_evaluated", Withheld: !exportDestinations}
	if name == "" {
		out.ProtectedScope = "run-host-inventory"
		if len(record.Protected) == 0 {
			out.ProtectedScope = "not-retained"
		}
	}
	if !exportDestinations {
		return out, nil
	}
	out.RuleID = decision.RuleID
	if name != "" {
		out.Domain = name
	} else {
		out.Peer = query.Address.String()
	}
	for _, grant := range policy.Grants {
		if grant.ID != decision.RuleID {
			continue
		}
		r := grant.Rule
		out.Rule = &PolicyRule{To: PolicyDestination{Domain: r.To.Domain, CIDR: r.To.CIDR, Service: r.To.Service},
			Protocol: r.Protocol, Ports: slices.Clone(r.Ports), Types: slices.Clone(r.Types)}
		for _, origin := range grant.Origins {
			out.Origins = append(out.Origins, PolicyOrigin{Kind: origin.Kind, Name: origin.Name, Version: origin.Version,
				Feature: origin.Feature, Provider: origin.Provider, Client: origin.Client, Backend: origin.Backend,
				AuthMode: origin.AuthMode, BundleVersion: origin.BundleVersion})
		}
		break
	}
	return out, nil
}

// serviceGrant is the approved `service:` rule that admits an address query: the
// query names the address the run's launch bound to that rule, on one of its
// ports and in its protocol. policy.Address cannot see it, because the rule
// names no address; the gateway grants the bound one before the protected drop
// (networkgateway addressGrants), and its socket inventory matches it the same
// way (serviceGranted).
func serviceGrant(policy egress.Snapshot, services []ServiceAddress, query PolicyQuery) string {
	for _, binding := range services {
		if binding.Address != query.Address {
			continue
		}
		for _, grant := range policy.Grants {
			rule := grant.Rule
			if grant.ID == binding.RuleID && rule.To.Service == binding.Name && rule.Protocol == query.Protocol &&
				(rule.Protocol == "tcp" || rule.Protocol == "udp") && slices.Contains(rule.Ports, query.Port) {
				return grant.ID
			}
		}
	}
	return ""
}

// This private reader is deliberately not Store.LoadSnapshot: it cannot recover
// a key, authenticate authority, recapture policy, or hand a launcher a permit.
func (e *Evidence) recordedPolicy(record Execution) (egress.Snapshot, error) {
	bad := errors.New("captured policy evidence is unavailable or invalid; no current policy was substituted")
	data, err := e.files.read(snapshotRecord(record.Snapshot.PolicyFingerprint))
	if err != nil {
		return egress.Snapshot{}, bad
	}
	var policy egress.Snapshot
	if json.Unmarshal(data, &policy) != nil || policy.ValidateRecorded() != nil ||
		policy.Fingerprint != record.Snapshot.PolicyFingerprint || policy.Scope != record.Scope || policy.Mode != record.Snapshot.Mode {
		return egress.Snapshot{}, bad
	}
	canonical, err := json.Marshal(policy)
	if err != nil || !bytes.Equal(data, canonical) {
		return egress.Snapshot{}, bad
	}
	return policy, nil
}

func (e *Evidence) Explain(runID, eventID string, exportDestinations bool) (EventExplanation, error) {
	if !randid.IsHex(eventID, 32) {
		return EventExplanation{}, errors.New("invalid network evidence id")
	}
	record, err := e.Execution(runID)
	if err != nil {
		return EventExplanation{}, err
	}
	var found *networkview.Denial
	for _, denial := range record.Snapshot.Denials {
		if denial.ID == eventID {
			if found != nil {
				return EventExplanation{}, errors.New("ambiguous retained network evidence id")
			}
			found = &denial
		}
	}
	if found == nil {
		return EventExplanation{}, ErrEventNotRetained
	}
	if err := validateDiagnosticDenial(*found, record.Snapshot.PolicyFingerprint); err != nil {
		return EventExplanation{}, err
	}
	// The shared allowlist owns the destination/candidate privacy projection.
	projected := (networkview.Snapshot{Denials: []networkview.Denial{*found}}).Project(exportDestinations).Denials[0]
	message, known := diagnosticMessage(projected.Reason)
	if !known {
		// A code this build has no sentence for keeps its own text in the
		// message and is retagged, so nothing downstream reads it as a reason
		// it understands.
		projected.Reason = "unknown_reason"
	}
	state := "none"
	if found.Candidate != nil {
		state = "draft_not_approved"
		if !exportDestinations {
			state = "withheld"
		}
	}
	return EventExplanation{Version: networkview.Version, Kind: "observed", RunID: record.ID, Epoch: record.Epoch,
		PolicyFingerprint: record.Snapshot.PolicyFingerprint, Integrity: retainedIntegrity, Event: projected,
		Message: message, CurrentPolicy: "not_evaluated", CandidateState: state, DetailTruncated: record.Snapshot.Loss.DetailTruncated}, nil
}

func validateDiagnosticDenial(d networkview.Denial, fingerprint string) error {
	bad := errors.New("invalid retained network decision")
	if d.Sequence == 0 || d.At.IsZero() || d.DestinationID != "" && !randid.IsHex(d.DestinationID, 32) {
		return bad
	}
	// The client's own port is a source inside the box, not a destination, so it is
	// admitted for any kind — but it is still a port, and a retained one that is not
	// is not evidence.
	if d.SourcePort != nil && (*d.SourcePort < 1 || *d.SourcePort > 65535) {
		return bad
	}
	// A request class is printed as it is, so it holds only what the broker's classifier writes.
	if d.Request != "" && (d.Kind != "admission_failed" || len(d.Request) > networkview.MaxRequestClass ||
		strings.Trim(d.Request, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789 /*?&-_.…") != "") {
		return bad
	}
	switch d.Source {
	case "guard":
		if d.Basis != "observed" || !slices.Contains([]string{"tls_denied", "dns_denied", "ssh_denied", "admission_failed"}, d.Kind) {
			return bad
		}
		if d.Kind == "tls_denied" || d.Kind == "ssh_denied" {
			// The port is the kernel's redirect record, so a refused attempt the
			// capture chain delivered has one — and an attempt whose record could
			// not be read has none at all rather than an invented 443. An SSH
			// refusal's port is the one its CONNECT named, when it named one.
			if d.Port != nil && (*d.Port < 1 || *d.Port > 65535) {
				return bad
			}
		} else if d.Port != nil {
			return bad // DNS and availability evidence did not observe a transport port.
		}
	case "kernel", "socket-inventory":
		// The filter records each IPv4 connection it refuses; a socket caught connecting is the record for the rest.
		if d.Basis != "observed-socket-and-captured-policy" || d.Kind != "direct_tcp_attempt" || d.Port == nil || *d.Port < 1 || *d.Port > 65535 {
			return bad
		}
	default:
		return bad
	}
	if d.Name != "" {
		name, err := egress.NormalizeDomain(d.Name, false)
		if err != nil && d.Kind == "dns_denied" {
			name, err = egress.NormalizeLabel(d.Name) // the gateway records a refused service's name too
		}
		if err != nil || name != d.Name {
			return bad
		}
	}
	if d.Peer != "" {
		peer, err := netip.ParseAddrPort(d.Peer)
		if err != nil || peer.String() != d.Peer || d.Port != nil && int(peer.Port()) != *d.Port {
			return bad
		}
	}
	if c := d.Candidate; c != nil {
		if d.Port == nil {
			return bad // a draft names the observed port, so it needs one
		}
		expected := egress.Rule{To: egress.Destination{Domain: d.Name}, Protocol: "tls", Ports: []int{*d.Port}}
		if d.Source != "guard" || d.Kind != "tls_denied" || d.Reason != "unapproved_name" || d.Name == "" ||
			!randid.IsHex(c.ID, 32) || c.EvidenceID != d.ID || c.PolicyFingerprint != fingerprint || c.AppliesTo != "next_run" || !equalJSON(c.Rule, expected) {
			return bad
		}
	}
	return nil
}

// diagnosticReasons is the ONE mapping from a retained reason code to the
// sentence a person reads. It is DATA, not a renderer: every code the evidence
// can carry has its own exact cause here, so a resolver, transport or recording
// failure is never relabeled as a missing project approval — and nothing has to
// guess a Docker, provider or firewall remedy it cannot prove.
//
// The codes themselves are the machine contract and never change. These
// sentences are human copy and may.
var diagnosticReasons = map[string]string{
	"open":                                    "This run allowed unrestricted network access.",
	"rule_allowed":                            "Allowed by a rule this run started with.",
	"unapproved_name":                         "This run had no approved rule for this destination.",
	"service_not_approved":                    "This run had no approved rule for a project service with this name.",
	"apple_direct_secret_route_unsupported":   "Direct secret listeners require Docker. Apple Container cannot run them.",
	"apple_provider_relay_unsupported":        "Remote model relays require Docker. Apple Container cannot run them.",
	"apple_local_inference_unsupported":       "This run has no link to the inference server on this computer.",
	"invalid_destination":                     "The requested network address is invalid.",
	"host_addresses_unavailable":              "co:op could not check the Mac's network addresses, so it blocked the connection.",
	"no_public_destination":                   "co:op could not connect to a permitted public address for this destination.",
	"protected_destination":                   "co:op blocks access to this protected destination.",
	"unsafe_dns_answer":                       "The hostname resolved to an address co:op blocks for safety.",
	"protocol_not_allowed":                    "This run had no approved rule for this protocol.",
	"port_not_allowed":                        "This run had no approved rule for this port.",
	"address_not_allowed":                     "This run had no approved rule for this address.",
	"fixed_egress_policy":                     "This connection is blocked by the run's network policy.",
	"tls_name_missing":                        "The connection did not provide the server name needed to check a domain rule.",
	"tls_name_invalid":                        "The connection provided an invalid server name.",
	"tls_ech_unsupported":                     "The connection hid its server name, so co:op could not check the domain rule.",
	"tls_malformed":                           "The connection's TLS handshake was invalid.",
	"tls_hello_too_large":                     "The connection's TLS handshake was too large to check safely.",
	"tls_inspection_timeout":                  "Checking the connection's TLS handshake timed out.",
	"tls_inspection_unavailable":              "co:op could not inspect the connection's TLS handshake.",
	"tls_direct_dial_refused":                 "The connection was made straight to co:op's gateway instead of to a destination.",
	"tls_name_mismatch":                       "The connection's TLS server name was not the one its proxy request named.",
	"tls_proxy_request_invalid":               "The request to co:op's service proxy was invalid.",
	"dns_name_invalid":                        "The requested hostname was invalid.",
	"dns_query_invalid":                       "The DNS request was invalid.",
	"dns_type_unsupported":                    "This lookup asked for something other than an address. Filtered networking answers only address lookups, so a rule cannot allow it.",
	"dns_answer_invalid":                      "The DNS response was invalid.",
	"dns_cname_limit":                         "Resolving this hostname required too many redirects.",
	"dns_answer_limit":                        "The DNS response contained too many addresses.",
	"dns_upstream_invalid":                    "The upstream DNS response failed validation.",
	"dns_unavailable":                         "DNS resolution was unavailable.",
	"dns_no_address":                          "DNS returned no usable address for this hostname.",
	"dns_ttl_expired":                         "The resolved address expired before the connection could use it.",
	"dns_capacity_exceeded":                   "co:op's DNS resolver reached its capacity limit.",
	"gateway_connection_capacity":             "co:op's network gateway reached its connection limit.",
	"gateway_lease_capacity":                  "co:op's network gateway reached its capacity limit.",
	"gateway_lease_refused":                   "co:op's network gateway could not authorize this connection.",
	"gateway_unavailable":                     "co:op's network gateway was unavailable.",
	"gateway_admission_invalid":               "co:op's network gateway could not prepare this connection.",
	"gateway_destination_unknown":             "co:op could not tell where this connection was going.",
	"controller_message_invalid":              "co:op's network controller sent a reply the gateway could not read.",
	"controller_socket_unavailable":           "The gateway could not reach co:op's network controller.",
	"controller_stopped":                      "co:op's network controller had stopped.",
	"service_proxy_client_unrecognized":       "The request to co:op's service proxy came from an address that is not one of this run's services.",
	"enforcement_unavailable":                 "Network enforcement became unavailable.",
	"clock_unavailable":                       "co:op could not verify the time needed to authorize this connection.",
	"clock_deadline_invalid":                  "co:op could not set a time limit for this connection.",
	"observation_unavailable":                 "Connection recording was unavailable.",
	"upstream_unreachable":                    "The destination could not be reached.",
	"upstream_connection_failed":              "The destination did not accept the connection.",
	"upstream_establishment_exhausted":        "Every attempt to connect to the destination failed.",
	"upstream_reset":                          "The destination reset the connection.",
	"upstream_outcome_unavailable":            "co:op could not tell how the connection to the destination ended.",
	"local_reset":                             "The gateway reset the connection.",
	"normal_close":                            "The connection closed normally.",
	"proxy_end_missing":                       "The proxy never reported how this connection ended.",
	"socket_absent":                           "The connection's socket had already closed when co:op looked.",
	"socket_observation_unavailable":          "co:op could not read the connection's socket.",
	"credential_broker_request_refused":       "co:op's credential broker refused this request.",
	"credential_broker_credential_refused":    "co:op's credential broker refused a download that carried its own credential.",
	"credential_broker_redirect_refused":      "co:op's credential broker refused to follow a redirect.",
	"credential_broker_upstream_unavailable":  "co:op's credential broker could not reach the destination.",
	"credential_broker_address_unavailable":   "co:op's credential broker could not get an address.",
	"credential_broker_configuration_invalid": "The settings of co:op's credential broker were invalid.",
	"credential_broker_listener_unavailable":  "co:op's credential broker could not start listening.",
	"credential_broker_stopped":               "co:op's credential broker had stopped.",
	"credential_broker_unavailable":           "co:op's credential broker was unavailable.",
	"native_account_unavailable":              "co:op could not confirm the agent's sign-in in time, so it refused this request to the agent's provider. A busy host can do this.",
	"native_broker_revoked":                   "co:op stopped passing the agent's sign-in for the rest of this run, so it refused this request to the agent's provider.",
	"native_broker_request_refused":           "co:op refused this request to the agent's provider because it was not one the sign-in may carry.",
	"native_broker_account_refused":           "co:op refused this request to the agent's provider because it asked for another account than the one co:op signed in.",
	"native_broker_origin_refused":            "co:op refused this request because it named another host than the provider connection it was sent on.",
	"native_broker_connect_refused":           "co:op refused this connection to the agent's provider because it was not a plain tunnel to port 443.",
	"native_broker_model_refused":             "co:op refused this request because it asked for a model the account does not list.",
	"native_broker_body_refused":              "co:op refused this request because its body was compressed, over 32 MiB or cut short.",
	"secret_request_refused":                  "co:op refused to use a project secret on this request because box.secrets does not list it.",
	"secret_path_refused":                     "co:op refused to use a project secret on this path because it has an encoded slash, backslash, dot or semicolon, or an empty or dot segment.",
	"secret_upgrade_refused":                  "co:op refused to use a project secret on a WebSocket or other upgraded connection.",
	"secret_method_override_refused":          "co:op refused to use a project secret on a request whose _method parameter changes its method.",
	"secret_host_request_refused":             "co:op refused this request because neither box.secrets nor the network rules allow it.",
	"secret_broker_connect_refused":           "co:op refused this connection to a secret's host because it was not a plain tunnel to port 443.",
	"secret_broker_origin_refused":            "co:op refused this request because it named another host than the connection it was sent on.",
	"secret_broker_upstream_unavailable":      "co:op's secret broker could not reach the destination.",
	"secret_broker_encoding_refused":          "co:op refused a compressed response it could not check for a project secret.",
	"ssh_host_unapproved":                     "co:op refused SSH to this host because box.ssh does not list it.",
	"ssh_address_not_public":                  "co:op refused SSH to this host because its name resolves to a private or protected address, which a filtered run never reaches. Use an open run for a server on your own network.",
	"ssh_address_literal":                     "co:op refused SSH to an address. Filtered runs reach SSH servers only by a host name box.ssh lists.",
	"ssh_request_invalid":                     "The request to co:op's SSH route was invalid.",
	"ssh_agent_socket_unavailable":            "co:op's SSH agent helper could not open the box's agent socket.",
	"ssh_agent_relay_closed":                  "The link between co:op and the box's SSH agent helper broke.",
	"local_inference_socket_unavailable":      "co:op's inference helper could not open its socket.",
	"local_inference_relay_closed":            "The link between co:op and its inference helper broke.",
	"clock_namespace_mismatch":                "The gateway ran under a different clock than this run expected.",
	"clock_unsupported":                       "This system has no clock the gateway can use.",
	"collector_configuration_invalid":         "The network observer's settings were invalid.",
	"collector_unavailable":                   "The network observer was unavailable.",
	"enforcement_shutdown_unconfirmed":        "co:op could not confirm that network enforcement shut down.",
	"gateway_configuration_invalid":           "The settings of co:op's network gateway were invalid.",
	"gateway_generation_used":                 "co:op's network gateway refused to start twice from the same settings.",
	"service_port_invalid":                    "The job service requested an invalid TCP port.",
	"service_unavailable":                     "The worker could not connect to the job service.",
	"service_stream_closed":                   "The connection to the job service closed unexpectedly.",
	"service_stream_expired":                  "The job service connection reached its time limit.",
	"gateway_role_invalid":                    "co:op's network gateway was started in a role it does not have.",
	"gateway_listener_stopped":                "co:op's network gateway had stopped listening.",
	"gateway_listener_unavailable":            "co:op's network gateway could not start listening.",
	"gateway_shutdown_unconfirmed":            "co:op could not confirm that its network gateway shut down.",
	"gateway_socket_occupied":                 "The socket co:op's network gateway needs was already in use.",
	"gateway_start_timeout":                   "co:op's network gateway did not start in time.",
	"kernel_counters_invalid":                 "The kernel's network counters could not be understood.",
	"maintenance_shutdown_unconfirmed":        "co:op could not confirm that its background network work shut down.",
	"observation_generation_used":             "The network observer refused to start twice from the same settings.",
	"observation_invalid":                     "A network record could not be understood.",
	"observation_limit":                       "A network record was larger than co:op allows.",
	"observation_storage_unavailable":         "The network observer could not write its records.",
	"observer_end_after_workload_unproven":    "co:op could not prove the network observer outlived the workload.",
	"outside_host_proxy":                      "The Apple Container host proxy cannot measure activity inside the guest.",
	"counter_saturated":                       "An activity counter reached its reporting limit.",
	"socket_inventory_invalid":                "The list of open connections could not be understood.",
	"terminal_clock_unavailable":              "co:op could not read the clock for the run's final record.",
	"terminal_observation_unavailable":        "The run's final network record is unavailable.",
	"unsupported_capability":                  "This connection needs a network capability co:op does not support.",

	// A run's SSH agent proxy (internal/sshagent) records these in the run's SSH log.
	"ssh_agent_frame_invalid":     "The box sent co:op's SSH agent a message it could not read, so co:op closed that connection.",
	"ssh_agent_request_refused":   "co:op's SSH agent does not answer this request for a box.",
	"ssh_agent_change_refused":    "co:op's SSH agent refused to add or remove keys: a box may not change your SSH agent.",
	"ssh_agent_lock_refused":      "co:op's SSH agent refused to lock or unlock your SSH agent: a box may not lock you out or try passphrases.",
	"ssh_agent_extension_refused": "co:op's SSH agent refused an agent extension it does not allow.",
	"ssh_agent_unavailable":       "co:op could not reach your SSH agent, so the box saw no keys.",
	"ssh_agent_refused":           "Your SSH agent refused to sign: it may be locked, or a confirmation or key touch was declined.",
	"ssh_connection_spent":        "co:op's SSH agent refused this because the connection's session binding was refused earlier.",
	"ssh_connection_limit":        "co:op's SSH agent refused a connection because the box already had 16 open.",
	"ssh_bind_repeated":           "co:op's SSH agent refused a second session binding on one connection.",
	"ssh_bind_replayed":           "co:op's SSH agent refused a session binding it had already seen, as a forwarded or replayed connection sends.",
	"ssh_bind_limit":              "co:op's SSH agent refused a session binding because this run reached its limit of 4,096 sign-in sessions.",
	"ssh_forwarding_refused":      "co:op's SSH agent refused a forwarded connection: it never signs for a server the box reached through another.",
	"ssh_bind_signature_invalid":  "co:op's SSH agent refused a session binding that the server's host key had not signed.",
	"ssh_host_key_unknown":        "The server presented a host key no approved box.ssh host has. If its owner changed keys, set host_key: under box.ssh to the new fingerprint, then run coop approve.",
	"ssh_sign_unbound":            "co:op's SSH agent refused to sign before the connection named its server. The box's ssh may be older than OpenSSH 8.9; if so, run coop build.",
	"ssh_sign_not_userauth":       "co:op's SSH agent refused to sign something other than an SSH sign-in, such as a commit or arbitrary data.",
	"ssh_sign_session_mismatch":   "co:op's SSH agent refused to sign for another session than the one the connection was bound to.",
	"ssh_sign_host_key_mismatch":  "co:op's SSH agent refused a sign-in that named another server than the one the connection was bound to.",
	"ssh_sign_key_mismatch":       "co:op's SSH agent refused a request whose key was not the one in the sign-in it asked to sign.",
	"ssh_key_not_allowed":         "co:op's SSH agent refused to sign with a key box.ssh does not approve for this host.",
	"ssh_user_not_approved":       "co:op's SSH agent refused to sign in as a user box.ssh does not approve for this host.",
}

// KnownReason reports whether this build has a sentence of its own for a reason code.
func KnownReason(reason string) bool {
	_, known := diagnosticReasons[reason]
	return known
}

// DiagnosticReason is the human cause for one retained reason code, for a
// renderer that holds a reason without an explanation around it.
func DiagnosticReason(reason string) string {
	message, _ := diagnosticMessage(reason)
	return message
}

// diagnosticMessage returns that sentence and whether this build knows the
// code. An unknown code is shown as itself — terminal-safe, since the reason
// grammar is a fixed lowercase identifier — because a guess would be a worse
// answer than the code.
func diagnosticMessage(reason string) (string, bool) {
	if message, ok := diagnosticReasons[reason]; ok {
		return message, true
	}
	return "This co:op version cannot explain the recorded reason: " + safeReasonCode(reason) + ".", false
}

// safeReasonCode keeps an unrecognized code printable: the retained grammar is
// lowercase letters, digits, underscores and hyphens, and anything else is replaced
// rather than passed to a terminal.
func safeReasonCode(reason string) string {
	if reason == "" {
		return "(none)"
	}
	var b strings.Builder
	for i, r := range reason {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('?')
		}
		if i >= 63 {
			break
		}
	}
	return b.String()
}

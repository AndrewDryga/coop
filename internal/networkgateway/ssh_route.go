package networkgateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/randid"
)

// A filtered run reaches an approved box.ssh host by name: the box's ssh sends `CONNECT host:port`
// to this loopback listener (its ProxyCommand), and the guard pipes an admitted connection through
// Envoy's guarded_ssh listener. Nothing about it is a network rule: the agent's own traffic still
// cannot reach the server, and the box's DNS never learns its address.
const (
	SSHProxyPort    = 15422
	GuardSSHAddress = "127.0.0.1:15422"
	EnvoySSHSocket  = "/private/ssh.sock"
	// MaxSSHDestinations matches box.ssh's own bound of 16 hosts.
	MaxSSHDestinations = 16
	// MaxSSHFlows bounds the SSH route's open connections on its own, so a box opening SSH
	// connections cannot use up the TLS listener's slots, nor the other way round.
	MaxSSHFlows = 64
)

// SSHDestination is one host and port a run's approved SSH access may reach: a box.ssh grant or a
// host the person allowed for that run alone.
type SSHDestination struct {
	Name string `json:"name"`
	Port int    `json:"port"`
}

// ruleID names the flows of one destination in the run's evidence; no egress rule has this form.
func (d SSHDestination) ruleID() string { return "ssh:" + d.Name + ":" + strconv.Itoa(d.Port) }

// validSSHDestinations holds each destination to one canonical host name (never an address or a
// wildcard) on a TCP port, once.
func validSSHDestinations(destinations []SSHDestination) bool {
	if len(destinations) > MaxSSHDestinations {
		return false
	}
	for i, destination := range destinations {
		name, err := egress.NormalizeDomain(destination.Name, false)
		if err != nil || name != destination.Name || destination.Port < 1 || destination.Port > 65535 || slices.Contains(destinations[:i], destination) {
			return false
		}
	}
	return true
}

// sshResolvers gives every destination name its own private resolver, as a secret's origin has:
// the name is admitted there and nowhere else, so an SSH grant never widens what the box's DNS
// answers.
func sshResolvers(destinations []SSHDestination, protected []netip.Prefix, clock *BootClock, exchange Exchange) (map[string]*Resolver, error) {
	resolvers := map[string]*Resolver{}
	for _, destination := range destinations {
		if resolvers[destination.Name] != nil {
			continue
		}
		var key [32]byte
		_, _ = rand.Read(key[:])
		// The rule only admits the name in this private resolver; its protocol and port mean nothing here.
		rule := egress.Rule{To: egress.Destination{Domain: destination.Name}, Protocol: "tls", Ports: []int{443}}
		policy, err := egress.Compile("ssh-route", egress.Filtered, []egress.Input{{Rules: []egress.Rule{rule}, Origin: egress.Origin{Kind: "broker", Name: destination.Name}}}, nil, false, key[:])
		if err != nil {
			return nil, err
		}
		resolver, err := NewResolver(policy, protected, nil, clock, exchange)
		if err != nil {
			return nil, err
		}
		resolvers[destination.Name] = resolver
	}
	return resolvers, nil
}

// readConnect reads one proxy client's CONNECT request within MaxServiceProxyHeader bytes, and
// returns it with the reader holding any bytes the client sent after it. A request with a body, or
// any method but CONNECT, is not one.
func readConnect(client net.Conn) (*http.Request, *bufio.Reader, bool) {
	limited := &io.LimitedReader{R: client, N: MaxServiceProxyHeader + 1}
	reader := bufio.NewReaderSize(limited, 4096)
	request, err := http.ReadRequest(reader)
	if err != nil || request.Method != http.MethodConnect || request.ContentLength > 0 || len(request.TransferEncoding) != 0 {
		return nil, nil, false
	}
	_ = request.Body.Close()
	return request, reader, true
}

// sshProxy serves one connection on the SSH route. The CONNECT must name an approved destination
// by its host name and port; the guard then resolves the name itself, keeps only public answers,
// and asks the controller for a lease that holds only for this run's SSH destinations. Every
// refusal is recorded as ssh_denied and answered before any byte reaches a server.
func (g *Guard) sshProxy(ctx context.Context, client net.Conn) {
	admission, cancel := context.WithTimeout(ctx, admissionTimeout)
	defer cancel()
	deadline, _ := admission.Deadline()
	_ = client.SetReadDeadline(deadline)
	refuse := func(name string, port int, reason, status string) {
		g.events.emit(GuardEvent{Kind: "ssh_denied", Name: name, Port: port, Reason: reason})
		proxyStatus(client, status)
	}
	request, reader, ok := readConnect(client)
	if !ok {
		refuse("", 0, "ssh_request_invalid", "400 Bad Request")
		return
	}
	host, portText, err := net.SplitHostPort(request.Host)
	port, portErr := strconv.Atoi(portText)
	if err != nil || portErr != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portText {
		refuse("", 0, "ssh_request_invalid", "400 Bad Request")
		return
	}
	name, err := egress.NormalizeDomain(host, false)
	if err != nil {
		if _, literal := netip.ParseAddr(host); literal == nil {
			// An address names no host box.ssh could list, so it is refused as one: the gateway
			// reaches SSH servers by name, and never one the box picked by address.
			refuse("", port, "ssh_address_literal", "403 coop: SSH hosts are reached by name")
			return
		}
		refuse("", port, "ssh_request_invalid", "400 Bad Request")
		return
	}
	destination := SSHDestination{Name: name, Port: port}
	if !slices.Contains(g.sshDestinations, destination) {
		refuse(name, port, "ssh_host_unapproved", "403 coop: "+net.JoinHostPort(name, portText)+" is not in box.ssh")
		return
	}
	resolver := g.sshResolvers[name]
	if resolver == nil {
		refuse(name, port, "ssh_host_unapproved", "403 coop: "+net.JoinHostPort(name, portText)+" is not in box.ssh")
		return
	}
	resolution, err := resolver.Resolve(admission, name)
	if err == Failure("unsafe_dns_answer") {
		refuse(name, port, "ssh_address_not_public", "403 coop: "+name+" resolves only to private addresses")
		return
	}
	if err != nil || len(resolution.Addresses) == 0 {
		reason := safeReason(err)
		if err == nil {
			reason = "dns_no_address"
		}
		g.events.emit(GuardEvent{Kind: "admission_failed", Name: name, Port: port, Reason: reason})
		proxyStatus(client, "502 Bad Gateway")
		return
	}
	// The resolver already refuses an answer it would not lease; the guard keeps only public
	// addresses again, and the controller checks the leased one a third time.
	resolution.Addresses = slices.DeleteFunc(resolution.Addresses, func(address netip.Addr) bool {
		return !egress.PublicAnswer(address, g.resolver.protected)
	})
	if len(resolution.Addresses) == 0 {
		refuse(name, port, "ssh_address_not_public", "403 coop: "+name+" resolves only to private addresses")
		return
	}
	resolution, peer, until, err := admitLease(admission, resolver, &g.peerCursor, resolution, port, g.controller.AdmitSSH)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", Name: name, Port: port, Reason: safeReason(err)})
		proxyStatus(client, "502 Bad Gateway")
		return
	}
	flowID := randid.Hex(16)
	header, err := ProxyHeader(netip.AddrPortFrom(peer, uint16(port)), flowID)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", Name: name, Port: port, Reason: safeReason(err)})
		proxyStatus(client, "502 Bad Gateway")
		return
	}
	private, err := (&net.Dialer{}).DialContext(admission, "unix", g.sshSocket)
	if err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", Name: name, Port: port, Reason: "gateway_unavailable"})
		proxyStatus(client, "502 Bad Gateway")
		return
	}
	defer private.Close()
	stop := context.AfterFunc(ctx, func() { _ = private.Close() })
	defer stop()
	g.events.emit(GuardEvent{Kind: "flow_registered", FlowID: flowID, Name: name, RuleID: destination.ruleID(), Peer: peer, Port: port})
	defer g.events.emit(GuardEvent{Kind: "private_flow_closed", FlowID: flowID})
	pending, _ := reader.Peek(reader.Buffered())
	if err := g.replay(admission, private, header, pending, minTime(until, resolution.Expires)); err != nil {
		g.events.emit(GuardEvent{Kind: "admission_failed", FlowID: flowID, Name: name, Port: port, Reason: safeReason(err)})
		proxyStatus(client, "502 Bad Gateway")
		return
	}
	_ = client.SetReadDeadline(time.Time{})
	if !proxyStatus(client, "200 Connection Established") {
		return
	}
	pipeBoth(client, private)
}

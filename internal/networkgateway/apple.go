package networkgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// ServeAppleProxy keeps the native account authority on the Mac. The only
// entrance is a private stream from one VM, never a host TCP listener.
func ServeAppleProxy(ctx context.Context, listener net.Listener, directory, usage string, policy *egress.Snapshot, channels AppleChannels, ready func()) error {
	read := func(ctx context.Context, name string, dst any) error {
		return decodeNativeDocument(ctx, dst, func() ([]byte, error) {
			root, err := safefile.OpenRoot(directory)
			if err != nil {
				return nil, err
			}
			defer root.Close()
			return safefile.ReadRegular(root, name, 1<<20)
		})
	}
	var plan NativeRunConfig
	if directory != "" {
		if err := read(ctx, "config.json", &plan); err != nil {
			return err
		}
		if err := validateNativeRunConfig(plan, "", nil); err != nil {
			return err
		}
	}
	if len(plan.SecretPins) != 0 && channels.Direct == nil {
		return Failure("apple_direct_secret_route_unsupported")
	}
	ordinary := newNativeOrdinaryProxy(ctx, nil)
	defer ordinary.close()
	ordinary.meter = channels.Meter
	ordinary.transport.DialContext = channels.Meter.dial
	ordinary.policy = policy
	if channels.Meter != nil {
		ordinary.events = channels.Meter.events
	} else {
		ordinary.events = NewGuardEvents(nil)
	}
	r := &nativeRunRuntime{
		config: plan, read: read, usageDir: usage, fallback: ordinary,
		listen: func() (net.Listener, error) { return listener, nil },
		dial:   make(map[string]func(context.Context, string, string) (net.Conn, error)),
	}
	if channels.Meter != nil {
		r.events = ordinary.events
	}
	r.relayDial, r.localDial = channels.Relay, channels.Local
	if channels.Direct != nil {
		r.secretListen = func() (net.Listener, error) { return channels.Direct, nil }
	}
	if policy != nil {
		r.ordinary = policy.Domain
	}
	for _, a := range plan.Accounts {
		if a.Relay && channels.Relay == nil {
			return Failure("apple_provider_relay_unsupported")
		}
		for _, o := range a.Origins {
			if o.Local && channels.Local == nil {
				return Failure("apple_local_inference_unsupported")
			}
			if !o.Refused {
				r.dial[o.Host] = channels.Meter.brokerDial(o.Host)
			}
		}
	}
	for _, d := range plan.Downloads {
		r.dial[d.Upstream] = channels.Meter.brokerDial(d.Upstream)
	}
	r.secretDial = func(pattern, host string) func(context.Context, string, string) (net.Conn, error) {
		if !egress.MatchesDomain(pattern, host) {
			return nil
		}
		return channels.Meter.brokerDial(host)
	}
	return r.serve(ctx, ready)
}

// A broker on the host must never become a path to a host service. Resolve
// once, check against the current interfaces and dial the numeric IP only.
func dialApplePublic(ctx context.Context, network, address string) (net.Conn, error) {
	return dialAppleResolved(ctx, network, address, nil)
}

func dialAppleResolved(ctx context.Context, network, address string, r *Resolver) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, GuardAdmissionTimeout)
	defer cancel()
	host, port, err := net.SplitHostPort(address)
	if err != nil || network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, Failure("invalid_destination")
	}
	// An exact host grant must not grow a macOS DNS search suffix.
	if _, err := netip.ParseAddr(host); err != nil && !strings.HasSuffix(host, ".") {
		host += "."
	}
	var ips []netip.Addr
	if numeric, e := netip.ParseAddr(host); e == nil {
		ips = []netip.Addr{numeric}
	} else if r != nil {
		name := strings.TrimSuffix(host, ".")
		lookup := r.lookup
		if r.policy.AdmitsName(name) {
			lookup = r.Resolve
		}
		answer, e := lookup(ctx, name)
		ips, err = answer.Addresses, e
	} else {
		ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
	if err != nil {
		return nil, err
	}
	interfaces, err := net.InterfaceAddrs()
	if err != nil || len(interfaces) == 0 {
		return nil, Failure("host_addresses_unavailable")
	}
	var protected []netip.Prefix
	for _, a := range interfaces {
		p, err := netip.ParsePrefix(a.String())
		if err != nil {
			return nil, err
		}
		protected = append(protected, p)
	}
	for _, ip := range ips {
		if !egress.PublicAnswer(ip.Unmap(), protected) {
			return nil, Failure("no_public_destination")
		}
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
	}
	return nil, Failure("no_public_destination")
}

// ServeAppleSSH gives the networkless guest an SSH route to exact approved
// endpoints. The separate signing proxy enforces the key and user grants.
func ServeAppleSSH(ctx context.Context, client net.Conn, hosts []SSHDestination, meter *AppleMeter) {
	_ = client.SetDeadline(time.Now().Add(GuardAdmissionTimeout))
	request, reader, ok := readConnect(client)
	if !ok || !validSSHDestinations(hosts) {
		proxyStatus(client, "400 Bad Request")
		return
	}
	host, text, err := net.SplitHostPort(request.Host)
	port, parseErr := strconv.Atoi(text)
	name, nameErr := egress.NormalizeDomain(host, false)
	if err != nil || parseErr != nil || strconv.Itoa(port) != text || nameErr != nil || !slices.Contains(hosts, SSHDestination{Name: name, Port: port}) {
		proxyStatus(client, "403 coop: SSH host is not approved")
		return
	}
	upstream, err := meter.dial(ctx, "tcp", net.JoinHostPort(name, text))
	if err != nil {
		proxyStatus(client, "502 Bad Gateway")
		return
	}
	defer upstream.Close()
	stop := context.AfterFunc(ctx, func() { _ = upstream.Close() })
	defer stop()
	if !proxyStatus(client, "200 Connection Established") {
		return
	}
	_ = client.SetDeadline(time.Time{})
	pending, _ := reader.Peek(reader.Buffered())
	pipeBoth(&prefixedConn{Conn: client, prefix: pending}, upstream)
}

// AppleChannels provides in-process endpoints instead of a helper VM.
// Neither an endpoint nor its upstream is selected by the guest.
type AppleChannels struct {
	Meter  *AppleMeter
	Direct net.Listener
	Relay  func(context.Context) (net.Conn, error)
	// Local reaches the host's handler for its own inference server.
	Local func(context.Context) (net.Conn, error)
}

func StartAppleMCP(ctx context.Context, plan OpenBrokerConfig, creds CredentialBrokerSecrets, listeners []net.Listener, meter *AppleMeter, usageDir string, workers *sync.WaitGroup) error {
	if err := plan.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	defer clear(data)
	verified, err := readBrokerSecrets(bytes.NewReader(data), plan.RunID, plan.Epoch, plan.Brokers)
	if err != nil || len(listeners) != len(plan.Brokers) {
		return Failure("credential_broker_configuration_invalid")
	}
	brokers := make([]*credentialBroker, len(listeners))
	for i, route := range plan.Brokers {
		broker, err := newOpenCredentialBroker(route, netip.MustParseAddr("127.0.0.1"), i, verified.Routes[i])
		if err != nil {
			return err
		}
		broker.address = CredentialBrokerAddress(i)
		broker.setTransport(meter.brokerDial(route.Upstream))
		brokers[i] = broker
	}
	if write := countMCP(plan.RunID, usageDir, brokers); write != nil {
		workers.Go(func() { write(ctx) }) // the caller waits, so the last counts are written
	}
	for i, b := range brokers {
		go func() { _ = b.serveListener(ctx, nil, listeners[i]) }()
	}
	return nil
}

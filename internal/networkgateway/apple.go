package networkgateway

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// ServeAppleProxy keeps the native account authority on the Mac. The only
// entrance is a private stream from one VM, never a host TCP listener.
func ServeAppleProxy(ctx context.Context, listener net.Listener, directory, usage string, policy *egress.Snapshot, ready func()) error {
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
	if len(plan.SecretPins) != 0 {
		return Failure("apple_direct_secret_route_unsupported")
	}
	ordinary := newNativeOrdinaryProxy(ctx, nil)
	defer ordinary.close()
	ordinary.transport.DialContext = dialApplePublic
	ordinary.policy = policy
	ordinary.events = NewGuardEvents(nil)
	r := &nativeRunRuntime{
		config: plan, read: read, usageDir: usage, fallback: ordinary,
		listen: func() (net.Listener, error) { return listener, nil },
		dial:   make(map[string]func(context.Context, string, string) (net.Conn, error)),
	}
	if policy != nil {
		r.ordinary = policy.Domain
	}
	for _, a := range plan.Accounts {
		if a.Relay {
			return Failure("apple_provider_relay_unsupported")
		}
		for _, o := range a.Origins {
			if !o.Refused {
				r.dial[o.Host] = dialApplePublic
			}
		}
	}
	for _, d := range plan.Downloads {
		r.dial[d.Upstream] = dialApplePublic
	}
	r.secretDial = func(pattern, host string) func(context.Context, string, string) (net.Conn, error) {
		if !egress.MatchesDomain(pattern, host) {
			return nil
		}
		return dialApplePublic
	}
	return r.serve(ctx, ready)
}

// A broker on the host must never become a path to a host service. Resolve
// once, check against the current interfaces and dial the numeric IP only.
func dialApplePublic(ctx context.Context, network, address string) (net.Conn, error) {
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
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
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

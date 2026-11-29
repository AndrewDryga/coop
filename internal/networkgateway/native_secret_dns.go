package networkgateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// An open run pins each exact secret host to the broker in the namespace's /etc/hosts, so clients
// that ignore HTTPS_PROXY reach it too. The broker shares that file, so it resolves its own upstream
// names with a DNS query straight to the namespace's name servers, never through /etc/hosts, or it
// would connect to itself.

const resolvConfPath = "/etc/resolv.conf"

// dnsPort is the name servers' port; only tests change it.
var dnsPort uint16 = 53

// dialSkippingHosts returns a dialer that resolves its host by DNS alone, using the name servers in
// resolvConf.
func dialSkippingHosts(resolvConf string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addresses, err := lookupSkippingHosts(ctx, resolvConf, host)
		if err != nil {
			return nil, err
		}
		var dialer net.Dialer
		var last error
		for _, address := range addresses {
			conn, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(address.String(), port))
			if err == nil {
				return conn, nil
			}
			last = err
		}
		return nil, last
	}
}

func nameServers(resolvConf string) []string {
	file, err := os.Open(resolvConf)
	if err != nil {
		return nil
	}
	defer file.Close()
	var servers []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if address, err := netip.ParseAddr(fields[1]); err == nil {
				servers = append(servers, netip.AddrPortFrom(address, dnsPort).String())
			}
		}
	}
	return servers
}

// lookupSkippingHosts asks each name server in turn for host's IPv4 addresses.
func lookupSkippingHosts(ctx context.Context, resolvConf, host string) ([]netip.Addr, error) {
	name, err := dnsmessage.NewName(strings.TrimSuffix(host, ".") + ".")
	if err != nil {
		return nil, err
	}
	servers := nameServers(resolvConf)
	if len(servers) == 0 {
		return nil, errors.New("no name server")
	}
	var last error = errors.New("no address")
	for _, server := range servers {
		addresses, err := queryA(ctx, server, name)
		if err == nil && len(addresses) != 0 {
			return addresses, nil
		}
		if err != nil {
			last = err
		}
	}
	return nil, last
}

func queryA(ctx context.Context, server string, name dnsmessage.Name) ([]netip.Addr, error) {
	var idBytes [2]byte
	_, _ = rand.Read(idBytes[:])
	id := binary.BigEndian.Uint16(idBytes[:])
	query, err := (&dnsmessage.Message{Header: dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}}).Pack()
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp", server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buffer := make([]byte, 4096)
	for {
		n, err := conn.Read(buffer)
		if err != nil {
			return nil, err
		}
		var response dnsmessage.Message
		if response.Unpack(buffer[:n]) != nil || response.ID != id || !response.Response {
			continue // not our answer; keep waiting until the deadline
		}
		if response.RCode != dnsmessage.RCodeSuccess {
			return nil, errors.New("name server refused " + name.String())
		}
		var addresses []netip.Addr
		for _, answer := range response.Answers {
			if a, ok := answer.Body.(*dnsmessage.AResource); ok && !ownAddress(netip.AddrFrom4(a.A)) {
				addresses = append(addresses, netip.AddrFrom4(a.A))
			}
		}
		return addresses, nil
	}
}

// ownAddress reports an answer that would send the broker to its own namespace, which now owns the
// secret host locally: loopback, unspecified, or an address of one of its own interfaces.
func ownAddress(address netip.Addr) bool {
	if address.IsLoopback() || address.IsUnspecified() {
		return true
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		return true // cannot tell: never dial what might be this namespace
	}
	for _, item := range local {
		if prefix, err := netip.ParsePrefix(item.String()); err == nil && prefix.Addr().Unmap() == address {
			return true
		}
	}
	return false
}

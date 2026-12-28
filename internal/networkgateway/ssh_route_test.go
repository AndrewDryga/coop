package networkgateway

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// sshRouteFixture is a guard serving the SSH route in front of a real controller (its kernel
// transactions counted, not applied) and a unix listener standing in for Envoy's guarded_ssh.
type sshRouteFixture struct {
	guard      *Guard
	controller *Controller
	address    string // the route's listener
	private    *net.UnixListener
	leases     *atomic.Int32 // lease transactions the controller committed
	rules      string        // the controller's initial rules
}

var routeDestinations = []SSHDestination{
	{Name: "github.com", Port: 22}, {Name: "deploy.example.com", Port: 2222},
	{Name: "private.example.com", Port: 22}, {Name: "loopback.example.com", Port: 22},
	{Name: "mixed.example.com", Port: 22}, {Name: "fenced.example.com", Port: 22},
}

// routeAnswers is what the route's DNS says for each name. fenced.example.com answers a public
// address inside the run's protected ranges (guardProtected), which only the guard's own filter
// knows here: the route's resolvers and the controller are given no protected ranges, so that
// refusal is the guard's alone.
var routeAnswers = map[string][]string{
	"github.com": {"93.184.216.34"}, "deploy.example.com": {"93.184.216.35"},
	"private.example.com": {"10.0.0.5"}, "loopback.example.com": {"127.0.0.1"},
	"mixed.example.com": {"93.184.216.36", "10.0.0.6"}, "fenced.example.com": {"93.184.217.9"},
}

var guardProtected = []netip.Prefix{netip.MustParsePrefix("93.184.217.0/24")}

func startSSHRoute(t *testing.T) sshRouteFixture {
	t.Helper()
	var leases atomic.Int32
	f := sshRouteFixture{leases: &leases}
	c := newTestController(t, testPolicy(t), func(_ context.Context, rules string) error {
		if strings.HasPrefix(rules, "flush set inet coop_net leases4") {
			leases.Add(1)
		} else if strings.HasPrefix(rules, "table inet coop_net") {
			f.rules = rules
		}
		return nil
	})
	c.sshDestinations = slices.Clone(routeDestinations)
	if err := c.Initialize(context.Background(), netip.MustParseAddr("1.1.1.1")); err != nil {
		t.Fatal(err)
	}
	control, _, _ := startControlFixture(t, c, func(*net.UnixConn) bool { return true })
	exchange := answerExchange(t, func(name string) []dnsmessage.Resource {
		var records []dnsmessage.Resource
		for _, address := range routeAnswers[name] {
			records = append(records, aRecord(name, address, 60))
		}
		return records
	})
	r, err := NewResolver(c.policy, guardProtected, nil, c.clock, exchange)
	if err != nil {
		t.Fatal(err)
	}
	g, err := NewGuard(c.agentUID, c.policy, c.clock, r, control, NewGuardEvents(c.clock))
	if err != nil {
		t.Fatal(err)
	}
	g.sshDestinations = slices.Clone(routeDestinations)
	if g.sshResolvers, err = sshResolvers(routeDestinations, nil, c.clock, exchange); err != nil {
		t.Fatal(err)
	}
	if f.private, err = net.ListenUnix("unix", &net.UnixAddr{Name: shortControlPath(t), Net: "unix"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.private.Close() })
	g.sshSocket = f.private.Addr().String()
	listen := func() net.Listener {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		return listener
	}
	tlsListener, dnsListener, sshListener := listen(), listen(), listen()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	done, ready := make(chan error, 1), make(chan struct{})
	go func() {
		done <- g.serve(ctx, tlsListener, dnsListener, udp, nil, sshListener, shortControlPath(t)+"/unused", func() { close(ready) })
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(wait.Deadline):
			t.Error("SSH route fixture leaked")
		}
	})
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("guard startup: %v", err)
	case <-time.After(wait.Deadline):
		t.Fatal("guard did not start")
	}
	f.guard, f.controller, f.address = g, c, sshListener.Addr().String()
	return f
}

// connect sends one request on the SSH route and reads the status line it is answered with.
func (f sshRouteFixture) connect(t *testing.T, request string) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	client := guardClient(t, f.address)
	go func() { _, _ = io.WriteString(client, request) }() // an oversized header is refused before it is all read
	reader := bufio.NewReader(client)
	status, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("no answer to %q: %v", request[:min(len(request), 60)], err)
	}
	return client, reader, strings.TrimSuffix(status, "\r\n")
}

// events drains the guard's events until one of kind arrives, and returns them all.
func (f sshRouteFixture) events(t *testing.T, kind string) []GuardEvent {
	t.Helper()
	var events []GuardEvent
	wait.For(t, kind+" event", func() bool {
		batch, _ := f.guard.events.Drain(MaxGuardEvents)
		events = append(events, batch...)
		return slices.ContainsFunc(events, func(e GuardEvent) bool { return e.Kind == kind })
	})
	return events
}

func connectRequest(target string) string {
	return "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n\r\n"
}

// An approved host and port is resolved by the guard, leased by the controller for the route alone,
// and piped to Envoy behind a PROXY header that names the resolved public address and the port the
// CONNECT asked for. Bytes the client sent behind its request reach the server first.
func TestSSHRouteConnectsAnApprovedHostThroughEnvoy(t *testing.T) {
	f := startSSHRoute(t)
	client := guardClient(t, f.address)
	if _, err := io.WriteString(client, "CONNECT github.com:22 HTTP/1.0\r\n\r\nSSH-2.0-early\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.private.SetDeadline(time.Now().Add(wait.Deadline))
	private, err := f.private.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = private.Close() })
	_ = private.SetDeadline(time.Now().Add(wait.Deadline))
	header := make([]byte, 63)
	if _, err := io.ReadFull(private, header); err != nil {
		t.Fatal(err)
	}
	flowID := string(header[31:])
	if want, err := ProxyHeader(netip.MustParseAddrPort("93.184.216.34:22"), flowID); err != nil || string(header) != string(want) {
		t.Fatalf("PROXY header does not name the resolved address and the approved port: %q", header)
	}
	early := make([]byte, len("SSH-2.0-early\r\n"))
	if _, err := io.ReadFull(private, early); err != nil || string(early) != "SSH-2.0-early\r\n" {
		t.Fatalf("bytes sent behind the CONNECT = %q, %v", early, err)
	}
	response, err := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: http.MethodConnect})
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answer = %v, %v", response, err)
	}
	exchangeBothWays(t, client, private)
	events := f.events(t, "flow_registered")
	if !slices.ContainsFunc(events, func(e GuardEvent) bool {
		return e.Kind == "flow_registered" && e.Name == "github.com" && e.Port == 22 && e.RuleID == "ssh:github.com:22" &&
			e.Peer == netip.MustParseAddr("93.184.216.34") && e.FlowID == flowID
	}) {
		t.Fatalf("no SSH flow registration: %+v", events)
	}
	if _, ok := f.controller.leases["github.com\x0093.184.216.34:22"]; !ok || f.leases.Load() != 1 {
		t.Fatalf("leases = %v after %d transactions", f.controller.leases, f.leases.Load())
	}
	if !strings.Contains(f.rules, "tcp sport { 22, 443, 2222 } ct state established accept") {
		t.Fatalf("an approved SSH host's replies are not let back in:\n%s", f.rules)
	}
}

// Everything but an approved host name on its approved port is refused before any lease or Envoy
// connection, answered with a status socat shows, and recorded as ssh_denied with the cause.
func TestSSHRouteRefusesAllButAnApprovedPublicHost(t *testing.T) {
	f := startSSHRoute(t)
	for _, c := range []struct {
		label, request, status, reason, name string
		port                                 int
	}{
		{"unlisted name", connectRequest("gitlab.com:22"), "HTTP/1.1 403 coop: gitlab.com:22 is not in box.ssh", "ssh_host_unapproved", "gitlab.com", 22},
		{"approved name, other port", connectRequest("github.com:443"), "HTTP/1.1 403 coop: github.com:443 is not in box.ssh", "ssh_host_unapproved", "github.com", 443},
		{"approved name, another entry's port", connectRequest("github.com:2222"), "HTTP/1.1 403 coop: github.com:2222 is not in box.ssh", "ssh_host_unapproved", "github.com", 2222},
		{"name in another case still unlisted", connectRequest("GITLAB.com:22"), "HTTP/1.1 403 coop: gitlab.com:22 is not in box.ssh", "ssh_host_unapproved", "gitlab.com", 22},
		{"public address literal", connectRequest("93.184.216.34:22"), "HTTP/1.1 403 coop: SSH hosts are reached by name", "ssh_address_literal", "", 22},
		{"loopback literal", connectRequest("127.0.0.1:22"), "HTTP/1.1 403 coop: SSH hosts are reached by name", "ssh_address_literal", "", 22},
		{"IPv6 literal", connectRequest("[::1]:22"), "HTTP/1.1 403 coop: SSH hosts are reached by name", "ssh_address_literal", "", 22},
		{"a single-label name", connectRequest("localhost:22"), "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 22},
		{"no port", connectRequest("github.com"), "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 0},
		{"port zero", connectRequest("github.com:0"), "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 0},
		{"port out of range", connectRequest("github.com:65558"), "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 0},
		{"port not in canonical form", connectRequest("github.com:022"), "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 0},
		{"not a CONNECT", "GET http://github.com:22/ HTTP/1.1\r\nHost: github.com:22\r\n\r\n", "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 0},
		{"raw SSH", "SSH-2.0-OpenSSH_9.2\r\n\r\n", "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 0},
		{"a body", "CONNECT github.com:22 HTTP/1.1\r\nHost: github.com:22\r\nContent-Length: 4\r\n\r\nabcd", "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 0},
		{"oversized header", "CONNECT github.com:22 HTTP/1.1\r\nHost: github.com:22\r\nX-Pad: " + strings.Repeat("a", MaxServiceProxyHeader) + "\r\n\r\n", "HTTP/1.1 400 Bad Request", "ssh_request_invalid", "", 0},
		{"private answer", connectRequest("private.example.com:22"), "HTTP/1.1 403 coop: private.example.com resolves only to private addresses", "ssh_address_not_public", "private.example.com", 22},
		{"loopback answer", connectRequest("loopback.example.com:22"), "HTTP/1.1 403 coop: loopback.example.com resolves only to private addresses", "ssh_address_not_public", "loopback.example.com", 22},
		// The resolver refuses an answer with any address it would not lease, as it does for TLS.
		{"mixed answer", connectRequest("mixed.example.com:22"), "HTTP/1.1 403 coop: mixed.example.com resolves only to private addresses", "ssh_address_not_public", "mixed.example.com", 22},
		{"answer in the run's protected ranges", connectRequest("fenced.example.com:22"), "HTTP/1.1 403 coop: fenced.example.com resolves only to private addresses", "ssh_address_not_public", "fenced.example.com", 22},
	} {
		t.Run(c.label, func(t *testing.T) {
			_, _, status := f.connect(t, c.request)
			if status != c.status {
				t.Fatalf("status = %q, want %q", status, c.status)
			}
			events := f.events(t, "ssh_denied")
			if !slices.ContainsFunc(events, func(e GuardEvent) bool {
				return e.Kind == "ssh_denied" && e.Reason == c.reason && e.Name == c.name && e.Port == c.port
			}) {
				t.Fatalf("refusal not recorded as %s %q:%d: %+v", c.reason, c.name, c.port, events)
			}
			if f.leases.Load() != 0 || len(f.controller.leases) != 0 {
				t.Fatalf("a refused request was leased: %v", f.controller.leases)
			}
			_ = f.private.SetDeadline(time.Now().Add(50 * time.Millisecond))
			if conn, err := f.private.Accept(); err == nil {
				_ = conn.Close()
				t.Fatal("a refused request reached Envoy")
			}
		})
	}
	_, totals := f.guard.events.Drain(0)
	if totals.DeniedSSH == 0 {
		t.Fatalf("SSH refusals are not counted: %+v", totals)
	}
}

// A client that never finishes its request is answered and closed when the admission budget ends.
func TestSSHRouteClosesAStalledRequestOnTime(t *testing.T) {
	shortAdmission(t, 200*time.Millisecond)
	f := startSSHRoute(t)
	client := guardClient(t, f.address)
	if _, err := io.WriteString(client, "CONNECT github.com:22 HTTP/1.1\r\n"); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	status, err := bufio.NewReader(client).ReadString('\n')
	if err != nil || status != "HTTP/1.1 400 Bad Request\r\n" || time.Since(started) > 5*time.Second {
		t.Fatalf("stalled request answer = %q, %v after %v", status, err, time.Since(started))
	}
	if _, err := io.Copy(io.Discard, client); err != nil {
		t.Fatalf("stalled request was not closed: %v", err)
	}
}

// An SSH session lives far longer than admission: only the guard's own lifetime closes it.
func TestSSHRouteFlowOutlivesTheAdmissionBudget(t *testing.T) {
	shortAdmission(t, 200*time.Millisecond)
	f := startSSHRoute(t)
	client, reader, status := f.connect(t, connectRequest("deploy.example.com:2222"))
	if status != "HTTP/1.1 200 Connection Established" {
		t.Fatalf("status = %q", status)
	}
	for line, _ := reader.ReadString('\n'); line != "\r\n"; line, _ = reader.ReadString('\n') {
	}
	_ = f.private.SetDeadline(time.Now().Add(wait.Deadline))
	private, err := f.private.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = private.Close() })
	_ = private.SetDeadline(time.Now().Add(wait.Deadline))
	if _, err := io.ReadFull(private, make([]byte, 63)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	exchangeBothWays(t, client, private)
}

// The route holds at most MaxSSHFlows connections; the next is closed at once and counted, and
// the TLS listener's own slots are untouched by it.
func TestSSHRouteBoundsItsConnections(t *testing.T) {
	f := startSSHRoute(t)
	for range MaxSSHFlows {
		guardClient(t, f.address) // each sends nothing and holds its slot for the admission budget
	}
	extra := guardClient(t, f.address)
	_ = extra.SetReadDeadline(time.Now().Add(wait.Deadline))
	if n, err := extra.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatalf("connection past the bound was served: %d %v", n, err)
	}
	events := f.events(t, "admission_failed")
	if !slices.ContainsFunc(events, func(e GuardEvent) bool { return e.Reason == "gateway_connection_capacity" }) {
		t.Fatalf("capacity refusal not recorded: %+v", events)
	}
}

// The controller leases an SSH destination only for the route, only for a listed host and port,
// and only to a public address outside the run's protected ranges. The TLS path cannot lease one.
func TestControllerAdmitsSSHOnlyForApprovedPublicDestinations(t *testing.T) {
	c := testController(t, func(context.Context, string) error { return nil })
	c.sshDestinations = []SSHDestination{{Name: "github.com", Port: 22}, {Name: "deploy.example.com", Port: 2222}}
	c.protected = []netip.Prefix{netip.MustParsePrefix("93.184.217.0/24")}
	if err := c.Initialize(context.Background(), netip.MustParseAddr("1.1.1.1")); err != nil {
		t.Fatal(err)
	}
	now := c.now()
	lease := func(name, peer string, port int) Lease {
		return Lease{Name: name, Peer: netip.MustParseAddr(peer), Port: port, Expires: now.Add(time.Minute)}
	}
	for _, allowed := range []Lease{lease("github.com", "93.184.216.34", 22), lease("deploy.example.com", "93.184.216.35", 2222)} {
		if _, err := c.AdmitSSH(context.Background(), allowed); err != nil {
			t.Fatalf("approved %+v refused: %v", allowed, err)
		}
	}
	for label, refused := range map[string]Lease{
		"unlisted name":           lease("gitlab.com", "93.184.216.34", 22),
		"listed name, other port": lease("github.com", "93.184.216.34", 2222),
		"other entry's port":      lease("deploy.example.com", "93.184.216.35", 22),
		"name not canonical":      lease("GitHub.com", "93.184.216.34", 22),
		"private peer":            lease("github.com", "10.0.0.5", 22),
		"loopback peer":           lease("github.com", "127.0.0.1", 22),
		"metadata peer":           lease("github.com", "169.254.169.254", 22),
		"protected peer":          lease("github.com", "93.184.217.9", 22),
		"IPv6 peer":               lease("github.com", "2606:4700::1", 22),
		"a TLS grant is not SSH":  lease("api.example.com", "93.184.216.34", 443),
	} {
		if _, err := c.AdmitSSH(context.Background(), refused); err != Failure("gateway_lease_refused") {
			t.Errorf("%s: AdmitSSH = %v", label, err)
		}
	}
	if _, err := c.Admit(context.Background(), lease("github.com", "93.184.216.34", 22)); err != Failure("gateway_lease_refused") {
		t.Fatalf("the TLS path leased an SSH destination: %v", err)
	}
	if _, err := c.AdmitBroker(context.Background(), lease("github.com", "93.184.216.34", 22)); err != Failure("gateway_lease_refused") {
		t.Fatalf("the broker path leased an SSH destination: %v", err)
	}
}

// The route's lease travels over the controller's private socket as its own operation.
func TestControlProtocolCarriesSSHLeases(t *testing.T) {
	c := testController(t, func(context.Context, string) error { return nil })
	c.sshDestinations = []SSHDestination{{Name: "github.com", Port: 22}}
	if err := c.Initialize(context.Background(), netip.MustParseAddr("1.1.1.1")); err != nil {
		t.Fatal(err)
	}
	client, _, _ := startControlFixture(t, c, func(*net.UnixConn) bool { return true })
	expires := c.now().Add(time.Minute)
	if _, err := client.AdmitSSH(context.Background(), Lease{Name: "github.com", Peer: netip.MustParseAddr("93.184.216.34"), Port: 22, Expires: expires}); err != nil {
		t.Fatalf("approved SSH lease: %v", err)
	}
	if _, err := client.AdmitSSH(context.Background(), Lease{Name: "gitlab.com", Peer: netip.MustParseAddr("93.184.216.34"), Port: 22, Expires: expires}); err != Failure("gateway_lease_refused") {
		t.Fatalf("unlisted SSH lease: %v", err)
	}
	if _, err := client.Admit(context.Background(), Lease{Name: "github.com", Peer: netip.MustParseAddr("93.184.216.34"), Port: 22, Expires: expires}); err != Failure("gateway_lease_refused") {
		t.Fatalf("an SSH destination leased as TLS: %v", err)
	}
}

func TestLaunchConfigHoldsSSHDestinationsToCanonicalNames(t *testing.T) {
	valid := testLaunch(t)
	valid.SSHDestinations = []SSHDestination{{Name: "github.com", Port: 22}, {Name: "github.com", Port: 443}, {Name: "deploy.example.com", Port: 2222}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid SSH destinations refused: %v", err)
	}
	many := make([]SSHDestination, MaxSSHDestinations+1)
	for i := range many {
		many[i] = SSHDestination{Name: "github.com", Port: 1000 + i}
	}
	for label, destinations := range map[string][]SSHDestination{
		"address":       {{Name: "93.184.216.34", Port: 22}},
		"wildcard":      {{Name: "*.example.com", Port: 22}},
		"upper case":    {{Name: "GitHub.com", Port: 22}},
		"trailing dot":  {{Name: "github.com.", Port: 22}},
		"single label":  {{Name: "localhost", Port: 22}},
		"port zero":     {{Name: "github.com", Port: 0}},
		"port too high": {{Name: "github.com", Port: 65536}},
		"twice":         {{Name: "github.com", Port: 22}, {Name: "github.com", Port: 22}},
		"too many":      many,
	} {
		config := testLaunch(t)
		config.SSHDestinations = destinations
		if config.Validate() == nil {
			t.Errorf("%s accepted", label)
		}
	}
	clash := testLaunch(t)
	clash.SSHDestinations, clash.Serve, clash.Ingress = []SSHDestination{{Name: "github.com", Port: 22}}, []int{SSHProxyPort}, netip.MustParseAddr("172.17.0.1")
	if clash.Validate() == nil {
		t.Fatal("a served port on the SSH route's listener was accepted")
	}
}

// guarded_ssh takes the guard's PROXY header like guarded_tls, sends to the same validated cluster
// and logs with the same line, but has no TLS inspection, which SSH bytes would fail.
func TestEnvoySSHListenerIsAPlainProxiedPipe(t *testing.T) {
	var bootstrap struct {
		StaticResources struct {
			Listeners []struct {
				Name    string `yaml:"name"`
				Address struct {
					Pipe struct {
						Path string `yaml:"path"`
					} `yaml:"pipe"`
				} `yaml:"address"`
				ListenerFilters []struct {
					Name        string         `yaml:"name"`
					TypedConfig map[string]any `yaml:"typed_config"`
				} `yaml:"listener_filters"`
				FilterChains []struct {
					Match   map[string]any `yaml:"filter_chain_match"`
					Filters []struct {
						Name        string         `yaml:"name"`
						TypedConfig map[string]any `yaml:"typed_config"`
					} `yaml:"filters"`
				} `yaml:"filter_chains"`
			} `yaml:"listeners"`
		} `yaml:"static_resources"`
	}
	if err := yaml.Unmarshal([]byte(EnvoyBootstrap), &bootstrap); err != nil {
		t.Fatal(err)
	}
	listeners := bootstrap.StaticResources.Listeners
	if len(listeners) != 2 || listeners[0].Name != "guarded_tls" || listeners[1].Name != "guarded_ssh" {
		t.Fatalf("listeners = %+v", listeners)
	}
	tls, ssh := listeners[0], listeners[1]
	if ssh.Address.Pipe.Path != EnvoySSHSocket || tls.Address.Pipe.Path != EnvoyDataSocket {
		t.Fatalf("listener sockets = %q, %q", tls.Address.Pipe.Path, ssh.Address.Pipe.Path)
	}
	if len(ssh.ListenerFilters) != 1 || ssh.ListenerFilters[0].Name != "envoy.filters.listener.proxy_protocol" ||
		ssh.ListenerFilters[0].TypedConfig["allow_requests_without_proxy_protocol"] != false {
		t.Fatalf("guarded_ssh must take only the guard's PROXY header: %+v", ssh.ListenerFilters)
	}
	if len(ssh.FilterChains) != 1 || ssh.FilterChains[0].Match != nil || len(ssh.FilterChains[0].Filters) != 1 {
		t.Fatalf("guarded_ssh filter chains = %+v", ssh.FilterChains)
	}
	sshProxy, tlsProxy := ssh.FilterChains[0].Filters[0].TypedConfig, tls.FilterChains[0].Filters[0].TypedConfig
	if sshProxy["cluster"] != "validated_destination" || sshProxy["max_connect_attempts"] != 1 {
		t.Fatalf("guarded_ssh tcp_proxy = %+v", sshProxy)
	}
	// Envoy ends a connection that carries no byte either way for this long: a shell left open, a
	// WebSocket, a tool call that answers only when it is done.
	for name, proxy := range map[string]map[string]any{"guarded_tls": tlsProxy, "guarded_ssh": sshProxy} {
		if proxy["idle_timeout"] != "3600s" {
			t.Errorf("%s ends a quiet connection after %v, want one hour", name, proxy["idle_timeout"])
		}
	}
	sshLog, _ := yaml.Marshal(sshProxy["access_log"])
	tlsLog, _ := yaml.Marshal(tlsProxy["access_log"])
	if len(sshLog) < 100 || string(sshLog) != string(tlsLog) {
		t.Fatalf("SSH flows are not logged like TLS flows:\n%s\nvs\n%s", sshLog, tlsLog)
	}
}

func TestSocketInventoryAccountsForTheSSHRouteListener(t *testing.T) {
	b := boundary{agentUID: 1000}
	peer := netip.MustParseAddrPort("127.0.0.1:40000")
	if !b.captured(65532, netip.MustParseAddrPort("127.0.0.1:15422"), peer) {
		t.Fatal("the SSH route's accepted leg is not the gateway's own")
	}
	if b.captured(65532, netip.MustParseAddrPort("127.0.0.1:15423"), peer) || b.captured(1000, netip.MustParseAddrPort("172.17.0.2:15422"), netip.MustParseAddrPort("93.184.216.34:22")) {
		t.Fatal("a socket beside the SSH route's listener was accounted for")
	}
}

// An SSH route flow is a proxied connection named by its approved host; an SSH refusal keeps the
// port its CONNECT named.
func TestCollectorRecordsSSHRouteFlowsAndRefusals(t *testing.T) {
	c, now := collectorFixture(t)
	flow := strings.Repeat("e", 32)
	allowed := GuardEvent{Sequence: 1, BootAt: *now, At: time.Unix(100, 0), Kind: "flow_registered", FlowID: flow, Name: "github.com",
		RuleID: "ssh:github.com:22", Peer: netip.MustParseAddr("93.184.216.34"), Port: 22}
	denied := GuardEvent{Sequence: 2, BootAt: *now, At: time.Unix(101, 0), Kind: "ssh_denied", Name: "gitlab.com", Port: 22, Reason: "ssh_host_unapproved"}
	c.ingest([]GuardEvent{allowed, denied}, GuardTotals{Sequence: 2, DeniedSSH: 1}, nil, EnvoyTotals{})
	row := c.flows[flow].row
	if row.Transport != "ssh" || row.NameSource != "connect" || row.Name != "github.com" || row.Peer != "93.184.216.34:22" || row.RuleID != "ssh:github.com:22" {
		t.Fatalf("SSH flow row = %+v", row)
	}
	if len(c.denials) != 1 || c.denials[0].Kind != "ssh_denied" || c.denials[0].Reason != "ssh_host_unapproved" || c.denials[0].Name != "gitlab.com" ||
		c.denials[0].Port == nil || *c.denials[0].Port != 22 || c.denials[0].Candidate != nil {
		t.Fatalf("SSH refusal = %+v", c.denials)
	}
}

// A box that sends invalid CONNECTs as fast as it can fills the event queue with refusals, yet a
// flow admitted after them is still registered, and each refusal still counts.
func TestRefusalsLeaveRoomForFlowEvents(t *testing.T) {
	events := NewGuardEvents(nil)
	for range MaxGuardEvents {
		events.emit(GuardEvent{Kind: "ssh_denied", Name: "nowhere.example", Port: 22, Reason: "ssh_destination_not_allowed"})
	}
	events.emit(GuardEvent{Kind: "flow_registered", FlowID: "flow-1", Name: "github.com", RuleID: "ssh:github.com:22", Port: 22})
	drained, totals := events.Drain(MaxGuardEvents)
	if len(drained) == 0 || drained[len(drained)-1].Kind != "flow_registered" {
		t.Fatalf("the admitted flow's registration was dropped behind %d refusals", len(drained))
	}
	if totals.DeniedSSH != MaxGuardEvents || totals.Lost != guardFlowReserve {
		t.Fatalf("totals = %+v", totals)
	}
}

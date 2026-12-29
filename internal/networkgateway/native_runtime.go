package networkgateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
)

const (
	NativeProxyAddress     = "127.0.0.1:15445"
	NativePrivateDirectory = "/run/coop-native"
	NativePublicCA         = "/run/coop-native-ca.pem"
)

// NativeRunConfig is guard-only. No canonical or refresh credential belongs here;
// current access travels in separately atomic, expiring snapshot files.
type NativeRunConfig struct {
	Version   int
	RunID     string
	Accounts  []NativeAccountConfig
	Downloads []CredentialBrokerRoute
	// Secrets and SecretOrigins are the run's approved box.secrets; their values travel in the
	// separate NativeSecretsFile.
	Secrets       []NativeSecretConfig `json:",omitempty"`
	SecretOrigins []NativeSecretOrigin `json:",omitempty"`
	// SecretPins are the exact secret hosts the box's /etc/hosts sends to NativeSecretAddress.
	SecretPins []string `json:",omitempty"`
}

type NativeAccountConfig struct {
	Slot    string `json:",omitempty"`
	Relay   bool
	Binding NativeBrokerBinding
	Origins []NativeOriginConfig
}

func (a NativeAccountConfig) SnapshotFile() string {
	if a.Slot != "" {
		return a.Binding.Provider + "-" + a.Slot + ".json"
	}
	return a.Binding.Provider + ".json"
}

type NativeOriginConfig struct {
	Host                 string
	Certificate, Key     []byte
	Requests             []NativeBrokerRequestLine
	AccountHeaders       map[string]string
	ClientAccountHeaders map[string]string
	// Local marks the host's own inference server: its requests go to the host relay socket.
	Local bool `json:",omitempty"`
	// Refused is a host the broker refuses outright; it carries no certificate, key or request.
	Refused bool `json:",omitempty"`
}

func readNativeDocument(ctx context.Context, name string, value any) error {
	return decodeNativeDocument(ctx, value, func() ([]byte, error) {
		root, err := safefile.OpenRoot(NativePrivateDirectory)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		return safefile.ReadRegular(root, name, 1<<20)
	})
}

type nativeDocumentFailure struct {
	reason   string
	attempts int
}

func (*nativeDocumentFailure) Error() string { return "native_broker_configuration_invalid" }

func decodeNativeDocument(ctx context.Context, value any, read func() ([]byte, error)) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	reason, attempts := "document_canceled", 0
	fail := func() error { return &nativeDocumentFailure{reason: reason, attempts: attempts} }
	for {
		if ctx.Err() != nil {
			break
		}
		attempts++
		raw, err := read()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			reason = "document_io"
			break
		}
		if ctx.Err() != nil {
			reason = "document_canceled"
			break
		}
		// VM bind mounts can briefly miss a leaf or expose a truncated prefix after an atomic
		// host rename. Reopen, never decode partial fields or reuse a prior grant.
		if err != nil || !json.Valid(raw) {
			reason = "document_incomplete"
			if err != nil {
				reason = "document_missing"
			}
			// Use the existing load deadline rather than an attempt cutoff: the
			// VM's rename view can outlast the previous two-delay retry window.
			timer := time.NewTimer(50 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return fail()
			case <-timer.C:
				continue
			}
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(value) != nil || decoder.Decode(new(any)) != io.EOF || ctx.Err() != nil {
			reason = "document_schema"
			if ctx.Err() != nil {
				reason = "document_canceled"
			}
			break
		}
		return nil
	}
	return fail()
}

func readNativeRunConfig(runID string, origins []string) (NativeRunConfig, error) {
	var config NativeRunConfig
	if readNativeDocument(context.Background(), "config.json", &config) != nil {
		return config, Failure("native_broker_configuration_invalid")
	}
	return config, validateNativeRunConfig(config, runID, origins)
}

// MaxNativeAccounts bounds per-client homes and their provider origins.
const MaxNativeAccounts = 16

func validateNativeRunConfig(config NativeRunConfig, runID string, origins []string) error {
	// A run with no agent account still brokers its project secrets (coop run, coop shell).
	if config.Version != 1 ||
		!randid.IsHex(config.RunID, 32) || runID != "" && config.RunID != runID || len(config.Accounts) == 0 && len(config.Secrets) == 0 || len(config.Accounts) > 3+MaxNativeAccounts {
		return Failure("native_broker_configuration_invalid")
	}
	var seen []string
	files := map[string]bool{}
	byProvider := map[string]map[string]bool{}
	shared := map[string]string{}
	for _, account := range config.Accounts {
		binding := account.Binding
		accounts := byProvider[binding.Provider]
		if binding.RunID != config.RunID || binding.Epoch == 0 || binding.Account == "" || files[account.SnapshotFile()] ||
			accounts[binding.Account] || len(accounts) >= MaxNativeAccounts ||
			(account.Slot != "" && (!randid.IsHex(account.Slot, 24) || account.Relay || accounts == nil)) ||
			binding.Provider == "" || strings.Trim(binding.Provider, "abcdefghijklmnopqrstuvwxyz") != "" || len(account.Origins) == 0 {
			return Failure("native_broker_configuration_invalid")
		}
		files[account.SnapshotFile()] = true
		if accounts == nil {
			if len(byProvider) >= 4 {
				return Failure("native_broker_configuration_invalid")
			}
			accounts = map[string]bool{}
			byProvider[binding.Provider] = accounts
		}
		accounts[binding.Account] = true
		own := map[string]bool{}
		for _, origin := range account.Origins {
			host, err := egress.NormalizeDomain(origin.Host, false)
			declared := len(origin.Requests) > 0 && len(origin.Requests) <= 128
			if origin.Refused {
				declared = len(origin.Requests) == 0 && len(origin.Certificate) == 0 && len(origin.Key) == 0 &&
					len(origin.AccountHeaders) == 0 && len(origin.ClientAccountHeaders) == 0
			}
			repeat := slices.Contains(seen, host)
			shareable := !account.Relay && !origin.Local && !origin.Refused
			if err != nil || host != origin.Host || own[host] || repeat && (shared[host] != binding.Provider || !shareable) || !declared {
				return Failure("native_broker_configuration_invalid")
			}
			// A refused host counts among the plan's hosts, and a filtered launch names none, so a
			// filtered plan that carried one would not match it: there the policy keeps the host out.
			own[host] = true
			if shareable {
				shared[host] = binding.Provider
			}
			if !repeat {
				seen = append(seen, host)
			}
		}
	}
	accountHosts := slices.Clone(seen) // before the download upstreams join: a secret may share one
	if len(config.Downloads) > 4 {
		return Failure("native_broker_configuration_invalid")
	}
	lines := map[BrokerRequestLine]bool{}
	for _, download := range config.Downloads {
		if download.Kind != CredentialBrokerDownload || !download.valid() {
			return Failure("native_broker_configuration_invalid")
		}
		for _, line := range download.Allow {
			if lines[line] {
				return Failure("native_broker_configuration_invalid")
			}
			lines[line] = true
		}
		if !slices.Contains(seen, download.Upstream) {
			seen = append(seen, download.Upstream)
		}
	}
	if err := validateNativeSecrets(config, accountHosts); err != nil {
		return err
	}
	if origins != nil {
		slices.Sort(seen)
		expected := slices.Clone(origins)
		slices.Sort(expected)
		if !slices.Equal(seen, expected) {
			return Failure("native_broker_configuration_invalid")
		}
	}
	return nil
}

type nativeRunRuntime struct {
	config NativeRunConfig
	dial   map[string]func(context.Context, string, string) (net.Conn, error)
	// secretDial reaches one exact host a secret origin pattern covers; nil when the run has none.
	secretDial func(pattern, host string) func(context.Context, string, string) (net.Conn, error)
	// secretRoots is the secret broker's upstream trust; nil is the system roots, and only tests set it.
	secretRoots *x509.CertPool
	// usageDir is where the secret broker writes its counts for the host: NativeUsageDirectory in a
	// run, "" to keep them in memory.
	usageDir string
	// secretListen opens NativeSecretAddress; nil binds it. Tests bind an ephemeral port.
	relayDial    func(context.Context) (net.Conn, error)
	localDial    func(context.Context) (net.Conn, error) // the host relay for its own inference server; nil dials the socket
	secretListen func() (net.Listener, error)
	fallback     http.Handler
	ordinary     func(string, int) egress.Decision
	events       *GuardEvents // nil in an open run, which keeps no gateway record
	// read loads one access document; nil is readNativeDocument. Tests point it away from the
	// fixed private directory.
	read func(context.Context, string, any) error
	// listen opens the proxy's listener; nil binds NativeProxyAddress. Tests bind an ephemeral
	// loopback port, since a brokered box's own broker already holds the fixed one.
	listen func() (net.Listener, error)
}

// Only colliding origins need a run-owned CONNECT listener. Different
// requests on one HTTP/2 connection can belong to different accounts.
func sharedNativeEndpoint(ctx context.Context, brokers []*NativeBroker, next http.Handler) (*NativeBroker, error) {
	hosts := map[string][]*NativeBroker{}
	for _, b := range brokers {
		for h := range b.origins {
			hosts[h] = append(hosts[h], b)
		}
	}
	var front *NativeBroker
	for host, all := range hosts {
		if len(all) < 2 {
			continue
		}
		if front == nil {
			front = nativeEndpoint(ctx, next)
			front.events = all[0].events
			front.shared = map[string]sharedOrigin{}
		}
		choices := sharedOrigin{selectors: map[string]*NativeBroker{}}
		for _, account := range all {
			origin := account.origins[host]
			if !origin.publicOnly || len(choices.selectors) == 0 {
				front.origins[host] = origin
			}
			for _, route := range origin.routes {
				line := route.line
				if line.CredentialFree {
					if !slices.Contains(choices.public, account) {
						choices.public = append(choices.public, account)
					}
					continue
				}
				key := line.ClientPrefix + line.ClientMarker
				if !strings.EqualFold(line.ClientHeader, "Authorization") || line.ClientMarker == "" || choices.selectors[key] != nil && choices.selectors[key] != account {
					front.cancel()
					return nil, Failure("native_broker_configuration_invalid")
				}
				choices.selectors[key] = account
			}
		}
		front.shared[host] = choices
	}
	if front == nil {
		return nil, nil
	}
	return front.listen()
}

func (r *nativeRunRuntime) serve(ctx context.Context, ready func()) error {
	var handler http.Handler = r.fallback
	if len(r.config.Downloads) != 0 {
		// A download refusal is the run's evidence like any other. An open run keeps no gateway
		// record, so there its brokers write to a sink nobody reads.
		events := r.events
		if events == nil {
			events = NewGuardEvents(nil)
		}
		var downloads []*credentialBroker
		for _, route := range r.config.Downloads {
			if !route.valid() || route.Kind != CredentialBrokerDownload || r.dial[route.Upstream] == nil {
				return Failure("native_broker_configuration_invalid")
			}
			broker := &credentialBroker{route: route, address: NativeProxyAddress, events: events, slots: make(chan struct{}, maxCredentialBrokerFlows), lifecycle: ctx}
			broker.setTransport(r.dial[route.Upstream])
			defer broker.transport.CloseIdleConnections()
			downloads = append(downloads, broker)
		}
		ordinary := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.Host != NativeProxyAddress {
				ordinary.ServeHTTP(w, request)
				return
			}
			for _, broker := range downloads {
				if broker.route.Admits(request.Method, request.URL) {
					broker.handler().ServeHTTP(w, request)
					return
				}
			}
			events.emit(GuardEvent{Kind: "admission_failed", Reason: "credential_broker_request_refused"})
			http.Error(w, "native download refused", http.StatusForbidden)
		})
	}
	if len(r.config.Secrets) != 0 {
		read := r.read
		if read == nil {
			read = readNativeDocument
		}
		values, err := readNativeSecretValues(ctx, read, r.config)
		if err != nil {
			return err
		}
		if r.secretDial == nil {
			return Failure("native_broker_configuration_invalid")
		}
		secrets, err := newSecretBroker(ctx, r.config, values, r.secretDial, handler)
		clear(values)
		if err != nil {
			return err
		}
		defer secrets.Close()
		secrets.ordinary, secrets.events, secrets.roots = r.ordinary, r.events, r.secretRoots
		secrets.trackUsage(r.config.RunID, r.usageDir)
		if len(r.config.SecretPins) != 0 {
			listen := r.secretListen
			if listen == nil {
				listen = func() (net.Listener, error) { return net.Listen("tcp4", NativeSecretAddress) }
			}
			// Without it, proxy-aware clients still reach the broker; the pinned ones fail to connect,
			// which is the same as before pins existed.
			if listener, err := listen(); err == nil {
				secrets.serveDirect(listener)
			} else {
				log.Printf("secret_broker_direct_unavailable")
			}
		}
		handler = secrets
	}
	var brokers []*NativeBroker
	defer func() {
		for _, broker := range brokers {
			_ = broker.Close()
		}
	}()
	for _, account := range r.config.Accounts {
		var origins []NativeBrokerOrigin
		for _, origin := range account.Origins {
			if origin.Refused {
				origins = append(origins, NativeBrokerOrigin{Host: origin.Host, Refused: true})
				continue
			}
			certificate, err := tls.X509KeyPair(origin.Certificate, origin.Key)
			if err != nil {
				return Failure("native_broker_configuration_invalid")
			}
			host := origin.Host
			var ordinaryDecision func(int) egress.Decision
			if r.ordinary != nil {
				ordinaryDecision = func(port int) egress.Decision { return r.ordinary(host, port) }
			}
			var relay http.RoundTripper
			if account.Relay {
				relay = &nativeRelayTransport{dial: r.relayDial, provider: account.Binding.Provider, upstream: host}
			}
			if origin.Local {
				if account.Relay {
					return Failure("native_broker_configuration_invalid")
				}
				relay = &nativeLocalTransport{dial: r.localDial}
			}
			origins = append(origins, NativeBrokerOrigin{Relay: relay, Host: host, Certificate: certificate, Requests: origin.Requests,
				AccountHeaders: origin.AccountHeaders, ClientAccountHeaders: origin.ClientAccountHeaders,
				DialContext: r.dial[host], OrdinaryDecision: ordinaryDecision})
		}
		broker, err := NewNativeBroker(ctx, account.Binding, origins, func(ctx context.Context) (NativeAccessSnapshot, error) {
			if err := ctx.Err(); err != nil {
				return NativeAccessSnapshot{}, err
			}
			var snapshot NativeAccessSnapshot
			read := readNativeDocument
			if r.read != nil {
				read = r.read
			}
			err := read(ctx, account.SnapshotFile(), &snapshot)
			return snapshot, err
		}, handler)
		if err != nil {
			return err
		}
		broker.events = r.events // before the listener below exists, so no request races it
		brokers = append(brokers, broker)
		handler = broker
	}
	front, err := sharedNativeEndpoint(ctx, brokers, handler)
	if err != nil {
		return err
	}
	if front != nil {
		defer front.Close()
		handler = front
	}
	listen := r.listen
	if listen == nil {
		listen = func() (net.Listener, error) { return net.Listen("tcp4", NativeProxyAddress) }
	}
	listener, err := listen()
	if err != nil {
		return Failure("native_broker_listener_unavailable")
	}
	defer listener.Close()
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: MaxServiceProxyHeader,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	stop := context.AfterFunc(ctx, func() { _ = server.Close(); _ = listener.Close() })
	defer stop()
	defer server.Close()
	if ready != nil {
		ready()
	}
	err = server.Serve(listener)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Ordinary CONNECT traffic stays opaque. The native run namespace, not an
// exported bearer or an externally reachable listener, owns this entrance.
type nativeOrdinaryProxy struct {
	service   string
	meter     *AppleMeter
	ctx       context.Context
	cancel    context.CancelFunc
	guard     *Guard
	policy    *egress.Snapshot
	events    *GuardEvents
	slots     chan struct{}
	workers   sync.WaitGroup
	mu        sync.Mutex
	closing   bool
	transport *http.Transport
}

func newNativeOrdinaryProxy(ctx context.Context, guard *Guard) *nativeOrdinaryProxy {
	ctx, cancel := context.WithCancel(ctx)
	p := &nativeOrdinaryProxy{ctx: ctx, cancel: cancel, guard: guard, slots: make(chan struct{}, MaxGuardFlows),
		transport: &http.Transport{Proxy: nil, MaxConnsPerHost: 32, MaxIdleConns: 32, IdleConnTimeout: time.Minute,
			ResponseHeaderTimeout: credentialBrokerTimeout}}
	if guard != nil {
		p.policy, p.events = &guard.policy, guard.events
	}
	return p
}

func (p *nativeOrdinaryProxy) close() {
	p.mu.Lock()
	p.closing = true
	p.mu.Unlock()
	p.cancel()
	p.transport.CloseIdleConnections()
	p.workers.Wait()
}

func (p *nativeOrdinaryProxy) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		http.Error(w, "proxy stopped", http.StatusServiceUnavailable)
		return
	}
	p.workers.Add(1)
	p.mu.Unlock()
	defer p.workers.Done()
	ctx, cancel := context.WithCancel(request.Context())
	stopRequest := context.AfterFunc(p.ctx, cancel)
	defer func() { stopRequest(); cancel() }()
	request = request.WithContext(ctx)
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		http.Error(w, "proxy busy", http.StatusServiceUnavailable)
		return
	}
	if request.Method != http.MethodConnect {
		if p.policy != nil {
			// Every HTTPS client in a filtered box comes through here, so its refusals are recorded
			// as the guard's service proxy records them: nothing else sees these names.
			p.events.emit(GuardEvent{Service: p.service, Kind: "tls_denied", Reason: "tls_proxy_request_invalid"})
			refuseProxied(w, "403 coop: this proxy carries only HTTPS")
			return
		}
		if request.URL == nil || request.URL.Scheme != "http" || request.URL.Host == "" ||
			request.URL.User != nil || request.Header.Get("Proxy-Authorization") != "" {
			http.Error(w, "proxy request refused", http.StatusForbidden)
			return
		}
		proxy := httputil.ReverseProxy{Transport: p.transport, Rewrite: func(r *httputil.ProxyRequest) { r.Out.Header.Del("Proxy-Authorization") },
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				http.Error(w, "upstream unavailable", http.StatusBadGateway)
			}}
		proxy.ServeHTTP(w, request)
		return
	}
	host, portText, err := net.SplitHostPort(request.Host)
	port, portErr := strconv.Atoi(portText)
	name := host
	var nameErr error
	if p.policy != nil {
		name, nameErr = egress.NormalizeDomain(host, false)
	}
	invalid := err != nil || portErr != nil || nameErr != nil || host == "" || strings.ContainsAny(host, "/\\\x00\r\n \t") || port < 1 || port > 65535 || request.URL == nil ||
		request.URL.Host != request.Host || request.URL.Path != "" || request.ContentLength > 0 ||
		len(request.TransferEncoding) != 0 || request.Header.Get("Proxy-Authorization") != ""
	if invalid || p.policy != nil && !p.policy.Domain(name, port).Allowed {
		reason, status := "tls_proxy_request_invalid", "403 coop: proxy request refused"
		if !invalid {
			reason, status = "unapproved_name", refusedDestination(name, port)
		}
		if p.policy != nil {
			p.events.emit(GuardEvent{Service: p.service, Kind: "tls_denied", Name: name, Port: port, Reason: reason})
		}
		refuseProxied(w, status)
		return
	}
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(p.ctx, func() { _ = conn.Close() })
	defer stop()
	pending := make([]byte, buffered.Reader.Buffered())
	if _, err = io.ReadFull(buffered.Reader, pending); err != nil {
		return
	}
	stream := &prefixedConn{Conn: conn, prefix: pending}
	admission, cancel := context.WithTimeout(p.ctx, GuardAdmissionTimeout)
	defer cancel()
	if p.policy != nil {
		if !proxyStatus(conn, "200 Connection Established") {
			return
		}
		hello, err := Inspect(admission, stream, (*p.policy), port)
		if err != nil || hello.Name != name {
			reason := safeReason(err)
			if err == nil {
				reason = "tls_name_mismatch"
			}
			p.events.emit(GuardEvent{Service: p.service, Kind: "tls_denied", Name: hello.Name, Port: port, Reason: reason})
			return
		}
		if p.guard != nil {
			p.guard.forwardTLS(p.ctx, admission, stream, EnvoyDataSocket, port, hello, "")
			return
		}
		// The Apple guest has no NIC. Only the host connects, after the
		// frozen policy and the actual ClientHello agree with CONNECT.
		upstream, err := p.meter.dialService(admission, p.service, "tcp", net.JoinHostPort(name, portText))
		if err != nil {
			return
		}
		defer upstream.Close()
		stopUpstream := context.AfterFunc(p.ctx, func() { _ = upstream.Close() })
		defer stopUpstream()
		if writeAll(upstream, hello.Bytes) == nil {
			pipeBoth(stream, upstream)
		}
		return
	}
	dial := p.transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	upstream, err := dial(admission, "tcp", net.JoinHostPort(name, portText))
	if err != nil {
		_ = proxyStatus(conn, "502 Bad Gateway")
		return
	}
	defer upstream.Close()
	stopUpstream := context.AfterFunc(p.ctx, func() { _ = upstream.Close() })
	defer stopUpstream()
	if proxyStatus(conn, "200 Connection Established") {
		pipeBoth(stream, upstream)
	}
}

// refuseProxied answers a refused proxy request with text as its status line and as its body.
// net/http writes only the standard phrase in a status line, so this takes the connection over.
// HTTP/2 has no status line: there the body carries the text.
func refuseProxied(w http.ResponseWriter, status string) {
	text := strings.TrimPrefix(status, "403 ")
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, text, http.StatusForbidden)
		return
	}
	defer conn.Close()
	if conn.SetWriteDeadline(time.Now().Add(GuardAdmissionTimeout)) != nil {
		return
	}
	response := http.Response{Status: status, StatusCode: http.StatusForbidden, ProtoMajor: 1, ProtoMinor: 1, Close: true,
		Header:        http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
		ContentLength: int64(len(text) + 1), Body: io.NopCloser(strings.NewReader(text + "\n"))}
	_ = response.Write(conn)
}

func (g *GuardRuntime) prepareNative(config LaunchConfig, clock *BootClock, controller ControllerClient) ([]*Resolver, error) {
	if len(config.NativeOrigins) == 0 && len(config.SecretOrigins) == 0 {
		return nil, nil
	}
	// Compare even an empty provider list: a secrets-only run must not carry provider origins.
	plan, err := readNativeRunConfig(config.RunID, append([]string{}, config.NativeOrigins...))
	if err != nil {
		return nil, err
	}
	planned := make([]string, 0, len(plan.SecretOrigins))
	for _, origin := range plan.SecretOrigins {
		planned = append(planned, origin.Host)
	}
	if !slices.Equal(slices.Sorted(slices.Values(planned)), slices.Sorted(slices.Values(config.SecretOrigins))) {
		return nil, Failure("native_broker_configuration_invalid")
	}
	g.native = &nativeRunRuntime{config: plan, events: g.GuardEvents, usageDir: NativeUsageDirectory,
		dial: map[string]func(context.Context, string, string) (net.Conn, error){}}
	var resolvers []*Resolver
	// A secret origin is reached the way a provider's is: through its own protected resolver and a
	// controller lease, never a grant the agent's own traffic could use.
	secretResolvers := map[string]*Resolver{}
	for _, pattern := range config.SecretOrigins {
		var key [32]byte
		_, _ = rand.Read(key[:])
		rule := egress.Rule{To: egress.Destination{Domain: pattern}, Protocol: "tls", Ports: []int{443}}
		policy, err := egress.Compile("secret-broker", egress.Filtered, []egress.Input{{Rules: []egress.Rule{rule}, Origin: egress.Origin{Kind: "broker", Name: pattern}}}, nil, false, key[:])
		if err != nil {
			return nil, err
		}
		resolver, err := NewResolver(policy, config.Protected, nil, clock, g.doh.Exchange)
		if err != nil {
			return nil, err
		}
		secretResolvers[pattern] = resolver
		resolvers = append(resolvers, resolver)
	}
	if len(secretResolvers) != 0 {
		g.native.secretDial = func(pattern, host string) func(context.Context, string, string) (net.Conn, error) {
			resolver := secretResolvers[pattern]
			if resolver == nil || !egress.MatchesDomain(pattern, host) {
				return nil
			}
			dialer := &credentialBroker{route: CredentialBrokerRoute{Upstream: host, Port: 443}, clock: clock, resolver: resolver, controller: controller, events: g.GuardEvents}
			return dialer.dial
		}
	}
	for _, host := range config.NativeOrigins {
		var key [32]byte
		_, _ = rand.Read(key[:])
		rule := egress.Rule{To: egress.Destination{Domain: host}, Protocol: "tls", Ports: []int{443}}
		policy, err := egress.Compile("native-broker", egress.Filtered, []egress.Input{{Rules: []egress.Rule{rule}, Origin: egress.Origin{Kind: "broker", Name: host}}}, nil, false, key[:])
		if err != nil {
			return nil, err
		}
		resolver, err := NewResolver(policy, config.Protected, nil, clock, g.doh.Exchange)
		if err != nil {
			return nil, err
		}
		// Reuse the existing protected resolver, controller lease and recorded
		// Envoy flow; native access does not grant agent-direct egress.
		dialer := &credentialBroker{route: CredentialBrokerRoute{Upstream: host, Port: 443}, clock: clock, resolver: resolver, controller: controller, events: g.GuardEvents}
		g.native.dial[host] = dialer.dial
		resolvers = append(resolvers, resolver)
	}
	return resolvers, nil
}

// RunNativeBroker owns an open run's private namespace. The workload joins its
// exact container ID, while only this capless owner mounts the private state.
func RunNativeBroker(ctx context.Context, in io.Reader, out io.Writer) error {
	if verifyServiceRole("broker") != nil {
		return Failure("gateway_role_invalid")
	}
	plan, err := readNativeRunConfig("", nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if in != nil {
		go func() { _, _ = io.Copy(io.Discard, in); cancel() }()
	}
	ordinary := newNativeOrdinaryProxy(ctx, nil)
	defer func() { cancel(); ordinary.close() }()
	runtime := &nativeRunRuntime{config: plan, fallback: ordinary, usageDir: NativeUsageDirectory,
		dial: map[string]func(context.Context, string, string) (net.Conn, error){}}
	for _, account := range plan.Accounts {
		for _, origin := range account.Origins {
			if !origin.Refused {
				runtime.dial[origin.Host] = (&net.Dialer{}).DialContext
			}
		}
	}
	for _, download := range plan.Downloads {
		runtime.dial[download.Upstream] = (&net.Dialer{}).DialContext
	}
	if len(plan.SecretOrigins) != 0 {
		runtime.secretDial = func(pattern, host string) func(context.Context, string, string) (net.Conn, error) {
			if !egress.MatchesDomain(pattern, host) {
				return nil
			}
			return dialSkippingHosts(resolvConfPath)
		}
	}
	return runtime.serve(ctx, func() { _, _ = io.WriteString(out, "ready\n") })
}

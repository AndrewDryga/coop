package networkgateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
)

// A project secret reaches the box only as a decoy under its own name. The secret broker sits in the
// run's proxy chain and terminates TLS for every host a box.secrets line names. On a request a line
// of that secret approves, it puts the real value in place of the decoy in the headers; a decoy on
// any other request is refused with the line that would allow it. The real value never travels back:
// responses carry the decoy wherever they repeat it.

const (
	maxRunSecrets       = 16
	maxSecretOrigins    = 32
	maxSecretHosts      = 64 // concrete names a run's wildcard origins may reach
	maxSecretDecoyBytes = 128
	maxSecretValueBytes = 32 << 10
	secretDecoyPrefix   = "coop_decoy_"
	NativeSecretsFile   = "secrets.json"
	// NativeSecretAddress is where the broker also answers TLS for the exact secret hosts a box's
	// /etc/hosts pins to it, for clients that ignore HTTPS_PROXY.
	NativeSecretAddress  = "127.0.0.1:443"
	nativeSecretsVersion = 1
)

// NativeSecretConfig is one approved box.secrets entry as the broker enforces it: the variable, the
// decoy the box holds under it and the requests the value may be used on. The value itself is only
// in the separate secrets document.
type NativeSecretConfig struct {
	Name  string
	Decoy string
	Lines []egress.RequestLine
}

// NativeSecretOrigin is one host pattern the secret lines name ("api.github.com" or
// "*.github.com"), with the leaf certificate the host minted for it from the run CA.
type NativeSecretOrigin struct {
	Host             string
	Certificate, Key []byte
}

// NativeSecretValues is the guard-only document of each secret's real value, bound to one run.
type NativeSecretValues struct {
	Version int
	RunID   string
	Values  map[string]string
}

func validateNativeSecrets(config NativeRunConfig, provider []string) error {
	invalid := Failure("native_broker_configuration_invalid")
	if len(config.Secrets) > maxRunSecrets || len(config.SecretOrigins) > maxSecretOrigins || len(config.Secrets) == 0 != (len(config.SecretOrigins) == 0) {
		return invalid
	}
	var origins []string
	for _, origin := range config.SecretOrigins {
		host, err := egress.NormalizeDomain(origin.Host, true)
		if err != nil || host != origin.Host || slices.Contains(origins, host) || len(origin.Certificate) == 0 || len(origin.Key) == 0 {
			return invalid
		}
		// A provider's own host stays its broker's: a secret line could otherwise intercept it.
		for _, name := range provider {
			if egress.MatchesDomain(host, name) {
				return invalid
			}
		}
		origins = append(origins, host)
	}
	for i, pin := range config.SecretPins {
		// A pin is an exact origin: a hosts file cannot hold a wildcard.
		if strings.HasPrefix(pin, "*.") || !slices.Contains(origins, pin) || slices.Contains(config.SecretPins[:i], pin) {
			return invalid
		}
	}
	names := map[string]bool{}
	for _, secret := range config.Secrets {
		if !validSecretName(secret.Name) || names[secret.Name] || len(secret.Lines) == 0 || len(secret.Lines) > 64 ||
			!strings.HasPrefix(secret.Decoy, secretDecoyPrefix) || len(secret.Decoy) > maxSecretDecoyBytes ||
			strings.Trim(secret.Decoy, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") != "" {
			return invalid
		}
		names[secret.Name] = true
		for _, line := range secret.Lines {
			parsed, err := egress.ParseRequestLine(line.String())
			if err != nil || parsed != line || !slices.Contains(origins, line.Host) {
				return invalid
			}
		}
	}
	for i, secret := range config.Secrets {
		for _, other := range config.Secrets[i+1:] {
			if strings.Contains(secret.Decoy, other.Decoy) || strings.Contains(other.Decoy, secret.Decoy) {
				return invalid
			}
		}
	}
	return nil
}

func validSecretName(name string) bool {
	if name == "" || len(name) > 128 || name[0] >= '0' && name[0] <= '9' || strings.HasPrefix(name, "COOP_") {
		return false
	}
	return strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// readNativeSecretValues reads the run's values and refuses a document that does not hold exactly
// one usable value per configured secret.
func readNativeSecretValues(ctx context.Context, read func(context.Context, string, any) error, config NativeRunConfig) (map[string]string, error) {
	var values NativeSecretValues
	if read(ctx, NativeSecretsFile, &values) != nil || values.Version != nativeSecretsVersion || values.RunID != config.RunID || len(values.Values) != len(config.Secrets) {
		return nil, Failure("native_broker_configuration_invalid")
	}
	for _, secret := range config.Secrets {
		value, ok := values.Values[secret.Name]
		if !ok || len(value) < 8 || len(value) > maxSecretValueBytes || strings.ContainsAny(value, "\x00\r\n") ||
			strings.Contains(value, secretDecoyPrefix) {
			return nil, Failure("native_broker_configuration_invalid")
		}
	}
	return values.Values, nil
}

type runSecret struct {
	name, decoy, value string
	lines              []egress.RequestLine
}

func (s *runSecret) allows(method, host, path string) bool {
	return slices.ContainsFunc(s.lines, func(line egress.RequestLine) bool { return line.Matches(method, host, path) })
}

type secretOrigin struct {
	pattern     string
	certificate tls.Certificate
}

// secretBroker is the CONNECT handler for secret hosts; every other CONNECT and request goes to its
// fallback, the next handler in the run's chain.
type secretBroker struct {
	ctx      context.Context
	cancel   context.CancelFunc
	secrets  []*runSecret
	origins  []secretOrigin
	dial     func(pattern, host string) func(context.Context, string, string) (net.Conn, error)
	ordinary func(host string, port int) egress.Decision // nil in an open run, where any host is reachable
	fallback http.Handler
	events   *GuardEvents   // nil in an open run, which keeps no gateway record
	roots    *x509.CertPool // upstream trust; nil is the system roots, and only tests set it

	server *http.Server
	input  *nativeBrokerListener
	conns  chan struct{}

	usage      atomic.Pointer[usageCounter] // per secret (native_secret_usage.go)
	mu         sync.Mutex
	transports map[string]*http.Transport
	active     map[*nativeBrokerConn]struct{}
	direct     net.Listener // NativeSecretAddress, when the run pins hosts
	workers    sync.WaitGroup
}

func newSecretBroker(parent context.Context, config NativeRunConfig, values map[string]string,
	dial func(pattern, host string) func(context.Context, string, string) (net.Conn, error), fallback http.Handler) (*secretBroker, error) {
	ctx, cancel := context.WithCancel(parent)
	b := &secretBroker{ctx: ctx, cancel: cancel, dial: dial, fallback: fallback, transports: map[string]*http.Transport{},
		input:  &nativeBrokerListener{accepted: make(chan net.Conn, maxCredentialBrokerFlows), done: make(chan struct{}), ready: make(chan struct{})},
		conns:  make(chan struct{}, MaxGuardFlows), // every connection to a secret host passes here, not just those with a decoy
		active: map[*nativeBrokerConn]struct{}{}}
	for _, origin := range config.SecretOrigins {
		certificate, err := tls.X509KeyPair(origin.Certificate, origin.Key)
		if err != nil {
			cancel()
			return nil, Failure("native_broker_configuration_invalid")
		}
		leaf, err := x509.ParseCertificate(certificate.Certificate[0])
		if err != nil || !slices.Equal(leaf.DNSNames, []string{origin.Host}) {
			cancel()
			return nil, Failure("native_broker_configuration_invalid")
		}
		b.origins = append(b.origins, secretOrigin{pattern: origin.Host, certificate: certificate})
	}
	for _, secret := range config.Secrets {
		b.secrets = append(b.secrets, &runSecret{name: secret.Name, decoy: secret.Decoy, value: values[secret.Name], lines: slices.Clone(secret.Lines)})
	}
	b.server = &http.Server{Handler: http.HandlerFunc(b.serveSecret), BaseContext: func(net.Listener) context.Context { return b.ctx },
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}},
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 1 << 20}
	b.workers.Go(func() { _ = b.server.Serve(b.input) })
	select {
	case <-b.input.ready:
		return b, nil
	case <-ctx.Done():
		_ = b.Close()
		return nil, Failure("native_broker_unavailable")
	}
}

func (b *secretBroker) Close() error {
	b.cancel()
	_ = b.server.Close()
	_ = b.input.Close()
	b.mu.Lock()
	if b.direct != nil {
		_ = b.direct.Close()
	}
	conns := make([]*nativeBrokerConn, 0, len(b.active))
	for conn := range b.active {
		conns = append(conns, conn)
	}
	transports := make([]*http.Transport, 0, len(b.transports))
	for _, transport := range b.transports {
		transports = append(transports, transport)
	}
	b.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	for _, transport := range transports {
		transport.CloseIdleConnections()
	}
	b.workers.Wait()
	return nil
}

// origin is the secret origin that covers host, a name the client sent.
func (b *secretBroker) origin(host string) (secretOrigin, bool) {
	for _, origin := range b.origins {
		if egress.MatchesDomain(origin.pattern, host) {
			return origin, true
		}
	}
	return secretOrigin{}, false
}

func (b *secretBroker) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodConnect {
		b.fallback.ServeHTTP(w, request)
		return
	}
	rawHost, port, err := net.SplitHostPort(request.Host)
	host, nameErr := egress.NormalizeDomain(rawHost, false)
	origin, ok := b.origin(host)
	if err != nil || nameErr != nil || !ok || port != "443" {
		b.fallback.ServeHTTP(w, request)
		return
	}
	if request.RequestURI != request.Host || request.URL.Host != request.Host || request.ContentLength > 0 ||
		len(request.TransferEncoding) != 0 || request.Header.Get("Proxy-Authorization") != "" {
		b.record(host, "secret_broker_connect_refused", request)
		http.Error(w, "coop: refused a CONNECT that was not a plain tunnel to port 443", http.StatusForbidden)
		return
	}
	select {
	case b.conns <- struct{}{}:
	default:
		http.Error(w, "coop: too many connections to "+host, http.StatusServiceUnavailable)
		return
	}
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		<-b.conns
		http.Error(w, "coop: CONNECT unavailable", http.StatusInternalServerError)
		return
	}
	pending := make([]byte, buffered.Reader.Buffered())
	if _, err = io.ReadFull(buffered.Reader, pending); err != nil {
		_ = conn.Close()
		<-b.conns
		return
	}
	tracked := &nativeBrokerConn{Conn: conn}
	tracked.closed = func() { b.mu.Lock(); delete(b.active, tracked); b.mu.Unlock(); <-b.conns }
	b.mu.Lock()
	if b.ctx.Err() != nil {
		b.mu.Unlock()
		_ = conn.Close()
		<-b.conns
		return
	}
	b.active[tracked] = struct{}{}
	b.mu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(GuardAdmissionTimeout))
	if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || buffered.Flush() != nil {
		_ = tracked.Close()
		return
	}
	_ = conn.SetWriteDeadline(time.Time{})
	secure := tls.Server(&prefixedConn{Conn: tracked, prefix: pending}, &tls.Config{
		MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if name, err := egress.NormalizeDomain(hello.ServerName, false); err != nil || name != host {
				return nil, Failure("native_broker_tls_name_mismatch")
			}
			return &origin.certificate, nil
		},
	})
	handshake, done := context.WithTimeout(b.ctx, GuardAdmissionTimeout)
	err = secure.HandshakeContext(handshake)
	done()
	if err != nil {
		_ = tracked.Close()
		return
	}
	select {
	case b.input.accepted <- secure:
	case <-b.ctx.Done():
		_ = tracked.Close()
	}
}

// serveDirect answers TLS on listener for clients that reach a pinned secret host without the proxy:
// the box's /etc/hosts sends the name to this namespace's NativeSecretAddress. Each connection gets
// the secret host's own certificate by its server name, then the same handling as a CONNECT.
func (b *secretBroker) serveDirect(listener net.Listener) {
	b.mu.Lock()
	b.direct = listener
	b.mu.Unlock()
	b.workers.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case b.conns <- struct{}{}:
			default:
				_ = conn.Close()
				continue
			}
			tracked := &nativeBrokerConn{Conn: conn}
			tracked.closed = func() { b.mu.Lock(); delete(b.active, tracked); b.mu.Unlock(); <-b.conns }
			b.mu.Lock()
			if b.ctx.Err() != nil {
				b.mu.Unlock()
				_ = conn.Close()
				<-b.conns
				return
			}
			b.active[tracked] = struct{}{}
			b.mu.Unlock()
			go b.acceptDirect(tracked)
		}
	})
}

func (b *secretBroker) acceptDirect(conn *nativeBrokerConn) {
	secure := tls.Server(conn, &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name, err := egress.NormalizeDomain(hello.ServerName, false)
			origin, ok := b.origin(name)
			if err != nil || !ok {
				return nil, Failure("native_broker_tls_name_mismatch")
			}
			return &origin.certificate, nil
		}})
	handshake, done := context.WithTimeout(b.ctx, GuardAdmissionTimeout)
	err := secure.HandshakeContext(handshake)
	done()
	if err != nil {
		_ = conn.Close()
		return
	}
	select {
	case b.input.accepted <- secure:
	case <-b.ctx.Done():
		_ = conn.Close()
	}
}

func (b *secretBroker) serveSecret(w http.ResponseWriter, request *http.Request) {
	if request.TLS == nil {
		http.Error(w, "coop: TLS required", http.StatusForbidden)
		return
	}
	host, err := egress.NormalizeDomain(request.TLS.ServerName, false)
	if err != nil {
		http.Error(w, "coop: refused a connection without a host name", http.StatusForbidden)
		return
	}
	if named := strings.ToLower(request.Host); named != host && named != host+":443" {
		// A client reusing this connection for another host must open one for it.
		b.record(host, "secret_broker_origin_refused", request)
		http.Error(w, "coop: this connection is for "+host, http.StatusMisdirectedRequest)
		return
	}
	path := request.URL.EscapedPath()
	clean := request.URL.Host == "" && request.URL.User == nil && egress.CleanRequestPath(path)
	carried := b.carried(request.Header)
	for _, secret := range carried {
		switch {
		case !clean:
			b.counted(true, secret)
			b.refuse(w, request, host, "secret_path_refused", fmt.Sprintf(
				"coop: %s can be used only on a plain path. This one has an encoded slash, backslash, dot or semicolon, or an empty or dot segment.\n", secret.name))
			return
		case !secret.allows(request.Method, host, path):
			line := requestLineFor(request.Method, host, path)
			b.counted(true, secret)
			b.refuse(w, request, host, "secret_request_refused", fmt.Sprintf(
				"coop: %s is not approved for %s.\nTo allow it, add this line under box.secrets.%s in .agent/project.yaml, then run coop approve on the host:\n  - %s\n",
				secret.name, line, secret.name, line))
			return
		case request.Header.Get("Upgrade") != "":
			// Coop cannot read what comes back on an upgraded connection, so it could not keep the value out.
			b.counted(true, secret)
			b.refuse(w, request, host, "secret_upgrade_refused", fmt.Sprintf(
				"coop: %s cannot be used on a WebSocket or other upgraded connection.\n", secret.name))
			return
		case overridesMethod(request.URL) && !secret.allowsEveryMethod(host, path):
			// A server that honors _method would run another method than the line approved.
			b.counted(true, secret)
			b.refuse(w, request, host, "secret_method_override_refused", fmt.Sprintf(
				"coop: %s cannot be used on a request whose _method parameter changes its method.\n", secret.name))
			return
		}
	}
	if len(carried) == 0 && !(clean && slices.ContainsFunc(b.secrets, func(s *runSecret) bool { return s.allows(request.Method, host, path) })) &&
		b.ordinary != nil && !b.ordinary(host, 443).Allowed {
		remedy := "add a line for it under box.secrets in .agent/project.yaml, or a network rule for " + host
		if !clean {
			remedy = "add a network rule for " + host + " to .agent/project.yaml, since a box.secrets line matches only plain paths"
		}
		b.refuse(w, request, host, "secret_host_request_refused", fmt.Sprintf(
			"coop: %s is not approved.\nTo allow it, %s, then run coop approve on the host.\n", requestLineFor(request.Method, host, path), remedy))
		return
	}
	transport, ok := b.transport(host)
	if !ok {
		http.Error(w, "coop: too many hosts for this run's secrets", http.StatusServiceUnavailable)
		return
	}
	b.counted(false, carried...)
	// pairs are what a response must not carry back: each value, and each header token this request
	// sent upstream re-encoded with one, so an echo of the header returns what the box sent.
	pairs := b.scrubPairs()
	proxy := &httputil.ReverseProxy{Transport: transport, FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host, p.Out.Host = "https", host, host
			// Asking for no encoding lets the transport take gzip and hand back plain bytes, which the
			// response scrub can read. The client gets an unencoded body, which every client accepts.
			// A range would return a value in pieces no scrub could recognize, so the box gets it whole.
			for _, name := range []string{"Accept-Encoding", "Range", "If-Range"} {
				p.Out.Header.Del(name)
			}
			if len(carried) != 0 {
				// Headers a server may honor to run another method or path than the approved line.
				for _, name := range []string{"X-Http-Method-Override", "X-Http-Method", "X-Method-Override", "X-Original-Url", "X-Rewrite-Url"} {
					p.Out.Header.Del(name)
				}
			}
			for name, values := range p.Out.Header {
				encoded := name == "Authorization" // where Basic and encoded bearer credentials go
				for i, value := range values {
					values[i] = swapDecoys(value, carried, encoded, &pairs)
				}
			}
		},
		ModifyResponse: func(response *http.Response) error {
			if response.StatusCode == http.StatusSwitchingProtocols || response.Body == nil || response.Body == http.NoBody {
				return nil
			}
			if encoding := response.Header.Get("Content-Encoding"); len(carried) != 0 && encoding != "" && !strings.EqualFold(encoding, "identity") {
				return Failure("secret_broker_encoding_refused") // compressed bytes the scrub cannot read
			}
			response.Body = newScrubReader(response.Body, pairs)
			response.ContentLength = -1
			response.Header.Del("Content-Length")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, request *http.Request, err error) {
			if request.Context().Err() != nil {
				return
			}
			if safeReason(err) == "secret_broker_encoding_refused" {
				b.record(host, "secret_broker_encoding_refused", request)
				http.Error(w, "coop: "+host+" sent a compressed response co:op cannot check for the secret", http.StatusBadGateway)
				return
			}
			b.record(host, "secret_broker_upstream_unavailable", request)
			http.Error(w, "coop: could not reach "+host, http.StatusBadGateway)
		}}
	// The writer scrubs every header block it sends, an interim 1xx included, and the trailers a
	// response sets once its body is copied.
	scrubbing := &scrubbingWriter{ResponseWriter: w, pairs: &pairs}
	proxy.ServeHTTP(scrubbing, request)
	scrubHeader(w.Header(), pairs)
}

// overridesMethod reports a _method query parameter, which some frameworks honor over the request's
// own method.
func overridesMethod(target *url.URL) bool {
	for name := range target.Query() {
		if strings.EqualFold(name, "_method") {
			return true
		}
	}
	return false
}

func (s *runSecret) allowsEveryMethod(host, path string) bool {
	return slices.ContainsFunc(s.lines, func(line egress.RequestLine) bool {
		return line.Method == "ANY" && line.Matches("ANY", host, path)
	})
}

type scrubPair struct{ needle, with []byte }

func (b *secretBroker) scrubPairs() []scrubPair {
	pairs := make([]scrubPair, 0, len(b.secrets))
	for _, secret := range b.secrets {
		pairs = append(pairs, scrubPair{needle: []byte(secret.value), with: []byte(secret.decoy)})
	}
	return pairs
}

func scrubHeader(header http.Header, pairs []scrubPair) {
	for _, values := range header {
		for i, value := range values {
			for _, pair := range pairs {
				value = strings.ReplaceAll(value, string(pair.needle), string(pair.with))
			}
			values[i] = value
		}
	}
}

// scrubbingWriter scrubs the response headers each time they are written. Unwrap keeps flushing
// and an upgrade's hijack working through http.ResponseController.
type scrubbingWriter struct {
	http.ResponseWriter
	pairs *[]scrubPair
	wrote bool
}

func (w *scrubbingWriter) WriteHeader(code int) {
	scrubHeader(w.ResponseWriter.Header(), *w.pairs)
	if code >= 200 {
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *scrubbingWriter) Write(data []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
		scrubHeader(w.ResponseWriter.Header(), *w.pairs)
	}
	return w.ResponseWriter.Write(data)
}

func (w *scrubbingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// requestLineFor is the box.secrets line that would allow exactly this request.
func requestLineFor(method, host, path string) string {
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		path = "/"
	}
	if len(path) > 200 {
		path = path[:200] + "…"
	}
	return method + " https://" + host + strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, path)
}

func (b *secretBroker) refuse(w http.ResponseWriter, request *http.Request, host, reason, message string) {
	b.record(host, reason, request)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, message)
}

func (b *secretBroker) record(host, reason string, request *http.Request) {
	if b.events != nil {
		b.events.emit(GuardEvent{Kind: "admission_failed", Name: host, Reason: reason, Request: NativeRequestClass(request)})
	}
}

// transport is the one upstream client for an exact host, created on its first request.
func (b *secretBroker) transport(host string) (*http.Transport, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if transport := b.transports[host]; transport != nil {
		return transport, true
	}
	origin, ok := b.origin(host)
	if !ok || len(b.transports) >= maxSecretHosts {
		return nil, false
	}
	dial := b.dial(origin.pattern, host)
	if dial == nil {
		return nil, false
	}
	transport := &http.Transport{Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != net.JoinHostPort(host, "443") || network != "tcp" && network != "tcp4" && network != "tcp6" {
				return nil, Failure("native_broker_request_refused")
			}
			admission, done := context.WithTimeout(ctx, GuardAdmissionTimeout)
			defer done()
			return dial(admission, network, address)
		},
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: b.roots},
		ForceAttemptHTTP2: true, MaxConnsPerHost: maxCredentialBrokerFlows, MaxIdleConnsPerHost: maxCredentialBrokerFlows,
		MaxIdleConns: maxCredentialBrokerFlows, IdleConnTimeout: time.Minute, TLSHandshakeTimeout: credentialBrokerTimeout,
		MaxResponseHeaderBytes: 1 << 20,
		// A request on a path that sleep or a network change cut would never end. gRPC servers close
		// a client that pings more often than every five minutes.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 6 * time.Minute, PingTimeout: 2 * time.Minute}}
	b.transports[host] = transport
	return transport, true
}

// carried is every secret whose decoy a request header holds, as text or inside a base64 token.
func (b *secretBroker) carried(header http.Header) []*runSecret {
	var out []*runSecret
	for _, secret := range b.secrets {
		for _, values := range header {
			if slices.ContainsFunc(values, func(value string) bool { return holdsDecoy(value, secret.decoy) }) {
				out = append(out, secret)
				break
			}
		}
	}
	return out
}

// The encodings a header token may hide a decoy in, tried in this order: a token decodes under at most
// one of padded and unpadded, and the URL alphabets differ from the standard one only in two symbols.
var headerEncodings = []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}

func decodeToken(token string) ([]byte, *base64.Encoding) {
	if len(token) < 8 || len(token) > maxSecretValueBytes*2 {
		return nil, nil
	}
	for _, encoding := range headerEncodings {
		if decoded, err := encoding.DecodeString(token); err == nil {
			return decoded, encoding
		}
	}
	return nil, nil
}

func holdsDecoy(value, decoy string) bool {
	if strings.Contains(value, decoy) {
		return true
	}
	for _, token := range strings.Fields(value) {
		if decoded, _ := decodeToken(token); decoded != nil && bytes.Contains(decoded, []byte(decoy)) {
			return true
		}
	}
	return false
}

// swapDecoys puts each carried secret's value in place of its decoy in one header value, as text in
// any header. In the Authorization header it also swaps inside a base64 token, encoded again the way
// it came (Basic user:secret, Bearer base64(id:secret)), and adds the pair to pairs so an echo of that
// token is scrubbed back. No other header is decoded: the broker must not encode a value on demand.
func swapDecoys(value string, secrets []*runSecret, encoded bool, pairs *[]scrubPair) string {
	if len(secrets) == 0 {
		return value
	}
	for _, secret := range secrets {
		value = strings.ReplaceAll(value, secret.decoy, secret.value)
	}
	if !encoded {
		return value
	}
	fields := strings.Split(value, " ")
	for i, token := range fields {
		decoded, encoding := decodeToken(token)
		if decoded == nil {
			continue
		}
		replaced := decoded
		for _, secret := range secrets {
			replaced = bytes.ReplaceAll(replaced, []byte(secret.decoy), []byte(secret.value))
		}
		if !bytes.Equal(replaced, decoded) {
			fields[i] = encoding.EncodeToString(replaced)
			*pairs = append(*pairs, scrubPair{needle: []byte(fields[i]), with: []byte(token)})
		}
	}
	return strings.Join(fields, " ")
}

// scrubReader streams a body with every secret value replaced by its decoy. It holds back only the
// bytes that could still begin a value, so a streamed response is not delayed for anything else.
type scrubReader struct {
	source        io.ReadCloser
	needles, with [][]byte
	starts        [256]bool
	pending, out  []byte
	scrubbed      []byte // what out is a rest of, reused by the next scan
	buffer        []byte
	err           error
}

func newScrubReader(source io.ReadCloser, pairs []scrubPair) *scrubReader {
	r := &scrubReader{source: source, buffer: make([]byte, 32<<10)}
	for _, pair := range pairs {
		if len(pair.needle) == 0 {
			continue
		}
		r.needles = append(r.needles, pair.needle)
		r.with = append(r.with, pair.with)
		r.starts[pair.needle[0]] = true
	}
	return r
}

func (r *scrubReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		n, err := r.source.Read(r.buffer)
		r.pending = append(r.pending, r.buffer[:n]...)
		r.err = err
		r.scan()
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

func (r *scrubReader) Close() error { return r.source.Close() }

// scan runs only when out is empty.
func (r *scrubReader) scan() {
	data, done, out := r.pending, r.err != nil, r.scrubbed[:0]
	plain, i := 0, 0 // data[plain:i] holds no value and is not in out yet
scanning:
	for i < len(data) {
		if !r.starts[data[i]] {
			i++
			continue
		}
		for k, needle := range r.needles {
			if bytes.HasPrefix(data[i:], needle) {
				out = append(append(out, data[plain:i]...), r.with[k]...)
				i += len(needle)
				plain = i
				continue scanning
			}
		}
		if !done {
			for _, needle := range r.needles {
				if rest := data[i:]; len(rest) < len(needle) && bytes.HasPrefix(needle, rest) {
					break scanning // the next read decides whether this is a value
				}
			}
		}
		i++
	}
	out = append(out, data[plain:i]...)
	r.scrubbed, r.out = out, out
	r.pending = append(r.pending[:0], data[i:]...)
}

// Package sshagent is the host side of a box's SSH agent: a proxy that reads the box's agent
// requests and passes to the person's own SSH agent only what an approved box.ssh grant allows. It
// lists only approved keys and signs only an SSH sign-in to a server whose host key is pinned, on a
// connection bound to that server's session with session-bind@openssh.com. Every refusal is
// recorded, and no refused request reaches the person's agent.
//
// It has its own message loop rather than agent.ServeAgent, which logs refusals with log.Printf
// (onto the person's terminal), parses the private keys an add request carries, and answers v1
// messages itself. The protocol is small enough to read here.
package sshagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/safetext"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// Reason codes, recorded with every refusal. Each names the rule that refused, so the views can
// explain it and a test can tell one refusal from another.
const (
	ReasonFrameInvalid      = "ssh_agent_frame_invalid"
	ReasonRequestRefused    = "ssh_agent_request_refused"
	ReasonChangeRefused     = "ssh_agent_change_refused"
	ReasonLockRefused       = "ssh_agent_lock_refused"
	ReasonExtensionRefused  = "ssh_agent_extension_refused"
	ReasonAgentUnavailable  = "ssh_agent_unavailable"
	ReasonAgentRefused      = "ssh_agent_refused"
	ReasonConnectionSpent   = "ssh_connection_spent"
	ReasonConnectionLimit   = "ssh_connection_limit"
	ReasonBindRepeated      = "ssh_bind_repeated"
	ReasonBindReplayed      = "ssh_bind_replayed"
	ReasonBindLimit         = "ssh_bind_limit"
	ReasonForwardingRefused = "ssh_forwarding_refused"
	ReasonBindSignature     = "ssh_bind_signature_invalid"
	ReasonHostKeyUnknown    = "ssh_host_key_unknown"
	ReasonSignUnbound       = "ssh_sign_unbound"
	ReasonSignNotUserAuth   = "ssh_sign_not_userauth"
	ReasonSignSession       = "ssh_sign_session_mismatch"
	ReasonSignHostKey       = "ssh_sign_host_key_mismatch"
	ReasonSignKey           = "ssh_sign_key_mismatch"
	ReasonKeyNotAllowed     = "ssh_key_not_allowed"
	ReasonUserNotApproved   = "ssh_user_not_approved"
	ReasonPromptDeclined    = "ssh_prompt_declined"
	ReasonPromptTimeout     = "ssh_prompt_timeout"
	ReasonPromptUnattended  = "ssh_prompt_unattended"
	ReasonPromptBusy        = "ssh_prompt_busy"
	ReasonPromptUserUnsafe  = "ssh_prompt_user_unsafe" // the user name cannot be shown as sent
)

// Event kinds.
const (
	KindBind       = "bind"
	KindSign       = "sign"
	KindRequest    = "request"    // a refused or unreadable request
	KindList       = "list"       // once per connection, and each list a spent connection asks for
	KindConnection = "connection" // a connection refused over the run's limit
)

const (
	maxFrame       = 256 << 10 // OpenSSH's own agent message limit
	maxSessionID   = 64        // SHA-512, the longest exchange hash
	maxRunSessions = 4096      // successful binds remembered per run, never forgotten
	maxRecordedLen = 64
	maxConns       = 16 // open connections per run

	// idleTimeout closes a connection whose box sends nothing for this long after a reply. A real
	// ssh asks its agent within moments of connecting and between requests; only a stalled or
	// hostile client waits longer, and it would hold one of the run's 16 connections forever.
	idleTimeout = 2 * time.Minute

	// Agent protocol message numbers (PROTOCOL.agent).
	msgFailure           = 5
	msgSuccess           = 6
	msgRequestIdentities = 11
	msgIdentitiesAnswer  = 12
	msgSignRequest       = 13
	msgSignResponse      = 14
	msgExtension         = 27

	// The only sign flags a user-auth signature needs: which RSA hash to use (PROTOCOL.agent).
	signFlags = agent.SignatureFlagRsaSha256 | agent.SignatureFlagRsaSha512

	sessionBindExtension     = "session-bind@openssh.com"
	userAuthRequest          = 50 // SSH_MSG_USERAUTH_REQUEST
	methodPublicKey          = "publickey"
	methodPublicKeyHostbound = "publickey-hostbound-v00@openssh.com"
)

// refusedTypes are the requests refused by their number alone: their bodies are never parsed, so
// key material the box sends with an add request is never read in the host process.
var refusedTypes = map[byte]struct{ name, reason string }{
	1:  {"request_rsa_identities", ReasonRequestRefused},
	9:  {"remove_all_rsa_identities", ReasonRequestRefused},
	17: {"add_identity", ReasonChangeRefused},
	18: {"remove_identity", ReasonChangeRefused},
	19: {"remove_all_identities", ReasonChangeRefused},
	20: {"add_smartcard_key", ReasonChangeRefused},
	21: {"remove_smartcard_key", ReasonChangeRefused},
	22: {"lock", ReasonLockRefused},
	23: {"unlock", ReasonLockRefused},
	25: {"add_identity_constrained", ReasonChangeRefused},
	26: {"add_smartcard_key_constrained", ReasonChangeRefused},
}

// Grant is one approved box.ssh host with what coop approve resolved for it.
type Grant struct {
	Host     string   // canonical host name, for records and questions
	Port     int      // for records and questions
	User     string   // the only user a sign-in may name; "" means any user
	UseKey   string   // SHA256 fingerprint of the client key this host may use
	HostKeys []string // the server's pinned host keys, authorized_keys form ("ssh-ed25519 AAAA…")
	Always   bool     // ask the person before every sign-in
}

// Answer is a person's answer to a sign-in question. The zero value refuses.
type Answer int

const (
	Declined Answer = iota
	Allowed
	TimedOut
)

// Question is what a Prompter asks before a sign-in to an approve: always host.
type Question struct {
	Host string
	Port int
	User string // sanitized for display
	Key  string // client key fingerprint
}

// Prompter asks the person on the host. The proxy asks one question at a time per run.
type Prompter interface {
	Ask(ctx context.Context, q Question) Answer
}

// Recorder keeps the run's SSH events. Connections are served concurrently, so it must be safe
// for concurrent use. Events carry no signatures, session IDs or signed data.
type Recorder interface {
	Record(Event)
}

// Event is one recorded agent decision.
type Event struct {
	Conn      int    // connection number within the run, from 1
	Kind      string // bind, sign, request (a refused message type), list or connection
	Allowed   bool
	Reason    string // the refusing rule's code; "" when allowed
	Cause     string // for ssh_connection_spent: the reason the connection's bind was refused
	Request   string // the refused message type's name, such as remove_all_identities
	Extension string // a refused extension's name, sanitized
	Host      string
	Port      int
	User      string // sanitized
	Key       string // client key fingerprint
	HostKey   string // server host key fingerprint
	Prompt    string // the answer to an approve: always question: yes, no, timeout, busy, unattended
	Count     int    // for list: how many keys were shown
}

// Proxy serves one run's agent connections. Its replay set and its one open question are shared
// by every connection of the run.
type Proxy struct {
	grants   []grant
	dial     func() (io.ReadWriteCloser, error)
	prompter Prompter
	recorder Recorder

	mu          sync.Mutex
	sessions    map[[sha256.Size]byte]struct{} // hashes of successfully bound session IDs
	maxSessions int
	conns       int // connections served so far, for their numbers
	open        int // connections open now
	idle        time.Duration
	asking      atomic.Bool
}

type grant struct {
	Grant
	hostKeys [][]byte // wire form of HostKeys
}

// New returns a proxy for the run's approved grants. dial opens a new connection to the person's
// own agent; it is called lazily, once per box connection that needs it. A nil prompter means
// nobody can answer, so an approve: always grant never signs. The recorder is required: no
// decision goes unrecorded.
func New(grants []Grant, dial func() (io.ReadWriteCloser, error), prompter Prompter, recorder Recorder) (*Proxy, error) {
	if dial == nil || recorder == nil {
		return nil, errors.New("sshagent: an agent dialer and a recorder are required")
	}
	p := &Proxy{dial: dial, prompter: prompter, recorder: recorder,
		sessions: map[[sha256.Size]byte]struct{}{}, maxSessions: maxRunSessions, idle: idleTimeout}
	for _, g := range grants {
		if g.UseKey == "" || len(g.HostKeys) == 0 {
			return nil, fmt.Errorf("sshagent: grant for %s names no client key or no host key", g.Host)
		}
		pinned := grant{Grant: g}
		for _, line := range g.HostKeys {
			key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
			if err != nil || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
				return nil, fmt.Errorf("sshagent: grant for %s has a host key that does not parse", g.Host)
			}
			if _, ok := key.(*ssh.Certificate); ok {
				return nil, fmt.Errorf("sshagent: grant for %s pins a certificate; pins are plain host keys", g.Host)
			}
			pinned.hostKeys = append(pinned.hostKeys, key.Marshal())
		}
		p.grants = append(p.grants, pinned)
	}
	return p, nil
}

// Serve answers one box connection until it closes, idles, a frame is invalid or ctx ends.
func (p *Proxy) Serve(ctx context.Context, conn io.ReadWriteCloser) error {
	defer conn.Close()
	c, err := p.openConn()
	if err != nil {
		return err
	}
	// connCtx ends with the connection, whatever ends it, so a question asked for it does not
	// outlive it. Ending it closes both sides: a request stuck in the person's agent (an ssh-add -c
	// confirmation, an untouched security key, a wedged agent) cannot hold Serve open.
	connCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(connCtx, func() { conn.Close(); c.closeUpstream() })
	frames, readErr := make(chan []byte), make(chan error, 1)
	var reading sync.WaitGroup
	defer func() {
		cancel()
		stop()
		conn.Close()
		c.closeUpstream()
		reading.Wait()
		p.closeConn()
	}()
	// The box is read while a request is answered, so a hang-up is seen even then.
	reading.Go(func() {
		defer cancel()
		for {
			body, err := readFrame(conn)
			if errors.Is(err, errFrameLength) {
				c.record(Event{Kind: KindRequest, Reason: ReasonFrameInvalid})
			}
			if err != nil {
				readErr <- err
				return
			}
			select {
			case frames <- body:
			case <-connCtx.Done():
				return
			}
		}
	})

	// Only time spent waiting for the box counts as idle, not time spent answering it. Serve keeps
	// its own timer rather than a read deadline: the relay's connections have none, and an idle box
	// connection would otherwise hold its slot, its upstream agent connection and its bound
	// sessions for as long as the run lasts.
	idle := time.NewTimer(p.idle)
	defer idle.Stop()
	for {
		var body []byte
		select {
		case body = <-frames:
		case <-idle.C:
			return os.ErrDeadlineExceeded
		case err := <-readErr:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		idle.Stop()
		reply, ok := c.handle(connCtx, body)
		if !ok {
			c.record(Event{Kind: KindRequest, Reason: ReasonFrameInvalid})
			return errors.New("sshagent: agent request does not parse")
		}
		frame := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(reply)), uint32(len(reply)))
		if _, err := conn.Write(append(frame, reply...)); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		idle.Reset(p.idle)
	}
}

// openConn numbers a new connection, or refuses it past the run's limit.
func (p *Proxy) openConn() (*connection, error) {
	p.mu.Lock()
	p.conns++
	c := &connection{proxy: p, id: p.conns}
	full := p.open >= maxConns
	if !full {
		p.open++
	}
	p.mu.Unlock()
	if full {
		c.record(Event{Kind: KindConnection, Reason: ReasonConnectionLimit})
		return nil, errors.New("sshagent: too many open agent connections")
	}
	return c, nil
}

func (p *Proxy) closeConn() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open--
}

var errFrameLength = errors.New("sshagent: agent frame of invalid length")

// readFrame reads one length-prefixed agent message.
func readFrame(r io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > maxFrame {
		return nil, errFrameLength
	}
	// The body grows as its bytes arrive, so a header alone cannot make the host hold 256 KiB.
	body, err := io.ReadAll(io.LimitReader(r, int64(n)))
	if err == nil && len(body) < int(n) {
		err = io.ErrUnexpectedEOF
	}
	return body, err
}

// connection is one box agent connection. It gets one bind attempt: after a refused one it lists
// nothing and refuses everything, so a forwarded connection, which OpenSSH binds with
// is_forwarding set, can never be bound again by the far server.
type connection struct {
	proxy      *Proxy
	id         int
	bindTried  bool
	bindReason string   // why the bind was refused; set means the connection is spent
	binding    *binding // set after a successful bind
	listed     bool
	reportedUp bool

	upMu     sync.Mutex // the connection's end closes upstream from another goroutine
	upstream agent.ExtendedAgent
	upConn   io.Closer
	closed   bool
}

type binding struct {
	hostKey   []byte
	hostKeyFP string
	session   []byte
	grants    []*grant
}

// handle answers one request. It returns ok false for a body that does not parse, which closes
// the connection.
func (c *connection) handle(ctx context.Context, body []byte) ([]byte, bool) {
	switch body[0] {
	case msgRequestIdentities:
		if len(body) != 1 {
			return nil, false
		}
		return c.list(), true
	case msgSignRequest:
		var req struct {
			KeyBlob []byte `sshtype:"13"`
			Data    []byte
			Flags   uint32
		}
		if ssh.Unmarshal(body, &req) != nil {
			return nil, false
		}
		return c.sign(ctx, req.KeyBlob, req.Data, req.Flags), true
	case msgExtension:
		var ext struct {
			Name     string `sshtype:"27"`
			Contents []byte `ssh:"rest"`
		}
		if ssh.Unmarshal(body, &ext) != nil {
			return nil, false
		}
		if ext.Name == sessionBindExtension {
			return c.bind(ext.Contents)
		}
		return c.refuse(Event{Kind: KindRequest, Request: "extension", Extension: clean(ext.Name)}, ReasonExtensionRefused), true
	}
	refused, ok := refusedTypes[body[0]]
	if !ok {
		refused = struct{ name, reason string }{fmt.Sprintf("type_%d", body[0]), ReasonRequestRefused}
	}
	return c.refuse(Event{Kind: KindRequest, Request: refused.name}, refused.reason), true
}

// refuse records a refusal and answers failure. A spent connection's refusals all say so.
func (c *connection) refuse(ev Event, reason string) []byte {
	ev.Reason = reason
	if c.bindReason != "" && ev.Kind != KindBind {
		ev.Reason, ev.Cause = ReasonConnectionSpent, c.bindReason
	}
	c.record(ev)
	return []byte{msgFailure}
}

func (c *connection) record(ev Event) {
	ev.Conn = c.id
	c.proxy.recorder.Record(ev)
}

// allowedGrants are the grants whose keys this connection may see and use.
func (c *connection) allowedGrants() []*grant {
	switch {
	case c.bindReason != "":
		return nil
	case c.binding != nil:
		return c.binding.grants
	}
	all := make([]*grant, len(c.proxy.grants))
	for i := range c.proxy.grants {
		all[i] = &c.proxy.grants[i]
	}
	return all
}

// list answers REQUEST_IDENTITIES with the person's keys that the connection's grants use, each
// commented with the hosts it is for, so the box learns nothing about the agent's other keys.
func (c *connection) list() []byte {
	if c.bindReason != "" {
		c.refuse(Event{Kind: KindList}, ReasonConnectionSpent)
		return []byte{msgIdentitiesAnswer, 0, 0, 0, 0}
	}
	grants := c.allowedGrants()
	var keys []*agent.Key
	if len(grants) > 0 {
		up, err := c.agent()
		if err == nil {
			keys, err = up.List()
		}
		if err != nil {
			keys = nil
			c.dropUpstream()
			if !c.reportedUp {
				c.reportedUp = true
				c.record(Event{Kind: KindList, Reason: ReasonAgentUnavailable})
			}
		}
	}
	reply := []byte{msgIdentitiesAnswer, 0, 0, 0, 0}
	count := 0
	for _, key := range keys {
		fp, ok := fingerprint(key.Blob)
		if !ok {
			continue
		}
		var hosts []string
		for _, g := range grants {
			if g.UseKey == fp && !slices.Contains(hosts, g.Host) {
				hosts = append(hosts, g.Host)
			}
		}
		if len(hosts) == 0 {
			continue
		}
		count++
		reply = appendString(reply, key.Blob)
		reply = appendString(reply, []byte("coop: "+strings.Join(hosts, ", ")))
	}
	binary.BigEndian.PutUint32(reply[1:5], uint32(count))
	if !c.listed {
		c.listed = true
		c.record(Event{Kind: KindList, Allowed: true, Count: count})
	}
	return reply
}

// bindPayload is session-bind@openssh.com's body (PROTOCOL.agent).
type bindPayload struct {
	HostKey      []byte
	SessionID    []byte
	Signature    []byte
	IsForwarding bool
}

// bind applies the binding rules. Any attempt, refused or accepted, uses up the connection's bind.
func (c *connection) bind(contents []byte) ([]byte, bool) {
	var p bindPayload
	if ssh.Unmarshal(contents, &p) != nil {
		return nil, false
	}
	ev := Event{Kind: KindBind}
	if key, err := ssh.ParsePublicKey(p.HostKey); err == nil {
		ev.HostKey = ssh.FingerprintSHA256(key)
	}
	if c.bindTried {
		// A second bind spends even a bound connection: a real ssh binds its connection once.
		if c.bindReason == "" {
			c.bindReason, c.binding = ReasonBindRepeated, nil
		}
		return c.refuse(ev, ReasonBindRepeated), true
	}
	c.bindTried = true
	grants, reason := c.proxy.checkBind(p)
	if reason != "" {
		c.bindReason = reason
		return c.refuse(ev, reason), true
	}
	c.binding = &binding{hostKey: p.HostKey, hostKeyFP: ev.HostKey, session: p.SessionID, grants: grants}
	ev.Allowed = true
	ev.Host, ev.Port = where(grants)
	c.record(ev)
	// Forward the verified bind so an OpenSSH agent applies its own checks and names the server in
	// ssh-add -c confirmations. Its answer does not matter: agents without the extension refuse it,
	// and the binding above is what decides.
	if up, err := c.agent(); err == nil {
		_, _ = up.Extension(sessionBindExtension, ssh.Marshal(bindPayload{p.HostKey, p.SessionID, p.Signature, false}))
	}
	return []byte{msgSuccess}, true
}

// checkBind applies binding rules 2 to 5 and, on success, remembers the session ID for the run.
func (p *Proxy) checkBind(b bindPayload) ([]*grant, string) {
	if len(b.SessionID) == 0 || len(b.SessionID) > maxSessionID {
		return nil, ReasonBindSignature // no key exchange yields such an ID, so nothing signed it
	}
	sum := sha256.Sum256(b.SessionID)
	if reason := p.sessionFree(sum); reason != "" {
		return nil, reason
	}
	if b.IsForwarding {
		return nil, ReasonForwardingRefused
	}
	hostKey, err := ssh.ParsePublicKey(b.HostKey)
	if err != nil {
		return nil, ReasonBindSignature
	}
	var sig ssh.Signature
	if ssh.Unmarshal(b.Signature, &sig) != nil || len(sig.Rest) != 0 || hostKey.Verify(b.SessionID, &sig) != nil {
		return nil, ReasonBindSignature
	}
	// OpenSSH no longer signs a key exchange with SHA-1 RSA, so such a bind is weaker than any real one.
	if hostKey.Type() == ssh.KeyAlgoRSA && sig.Format != ssh.KeyAlgoRSASHA256 && sig.Format != ssh.KeyAlgoRSASHA512 {
		return nil, ReasonBindSignature
	}
	// Pins are plain keys, so a certificate host key never equals one.
	var grants []*grant
	for i := range p.grants {
		for _, pinned := range p.grants[i].hostKeys {
			if bytes.Equal(pinned, b.HostKey) {
				grants = append(grants, &p.grants[i])
				break
			}
		}
	}
	if len(grants) == 0 {
		return nil, ReasonHostKeyUnknown
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if reason := p.sessionFreeLocked(sum); reason != "" {
		return nil, reason // another connection bound the same session meanwhile
	}
	p.sessions[sum] = struct{}{}
	return grants, ""
}

func (p *Proxy) sessionFree(sum [sha256.Size]byte) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessionFreeLocked(sum)
}

// sessionFreeLocked refuses a session ID already bound in this run, and every new one once the
// run's set is full: forgetting old IDs would let them be replayed.
func (p *Proxy) sessionFreeLocked(sum [sha256.Size]byte) string {
	if _, seen := p.sessions[sum]; seen {
		return ReasonBindReplayed
	}
	if len(p.sessions) >= p.maxSessions {
		return ReasonBindLimit
	}
	return ""
}

// sign applies the signing rules and, when they all pass, has the person's agent sign.
func (c *connection) sign(ctx context.Context, keyBlob, data []byte, flags uint32) []byte {
	ev := Event{Kind: KindSign}
	if c.bindReason != "" {
		return c.refuse(ev, ReasonConnectionSpent)
	}
	b := c.binding
	if b == nil {
		return c.refuse(ev, ReasonSignUnbound)
	}
	ev.HostKey = b.hostKeyFP
	ev.Host, ev.Port = where(b.grants)
	auth, ok := parseUserAuth(data)
	if !ok {
		return c.refuse(ev, ReasonSignNotUserAuth)
	}
	ev.User = clean(string(auth.user))
	if !bytes.Equal(auth.session, b.session) {
		return c.refuse(ev, ReasonSignSession)
	}
	if auth.hostbound && !bytes.Equal(auth.serverHostKey, b.hostKey) {
		return c.refuse(ev, ReasonSignHostKey)
	}
	if !bytes.Equal(keyBlob, auth.keyBlob) {
		return c.refuse(ev, ReasonSignKey)
	}
	fp, ok := fingerprint(keyBlob)
	if !ok {
		return c.refuse(ev, ReasonKeyNotAllowed)
	}
	ev.Key = fp
	var matching []*grant
	for _, g := range b.grants {
		if g.UseKey == fp {
			matching = append(matching, g)
		}
	}
	if len(matching) == 0 {
		return c.refuse(ev, ReasonKeyNotAllowed)
	}
	ev.Host, ev.Port = where(matching)
	var approved []*grant
	always := false
	for _, g := range matching {
		if g.User == "" || g.User == string(auth.user) {
			approved = append(approved, g)
		}
		always = always || g.Always
	}
	if len(approved) == 0 {
		return c.refuse(ev, ReasonUserNotApproved)
	}
	ev.Host, ev.Port = where(approved)
	if always {
		// The person must see the user exactly as the server will get it, not a cleaned stand-in.
		if ev.User != string(auth.user) {
			return c.refuse(ev, ReasonPromptUserUnsafe)
		}
		var reason string
		ev.Prompt, reason = c.proxy.ask(ctx, Question{Host: ev.Host, Port: ev.Port, User: ev.User, Key: fp})
		if reason != "" {
			return c.refuse(ev, reason)
		}
	}
	key, err := ssh.ParsePublicKey(keyBlob)
	if err != nil {
		return c.refuse(ev, ReasonKeyNotAllowed)
	}
	up, err := c.agent()
	if err != nil {
		return c.refuse(ev, ReasonAgentUnavailable)
	}
	sig, err := up.SignWithFlags(key, data, agent.SignatureFlags(flags)&signFlags)
	if err != nil {
		c.dropUpstream()
		return c.refuse(ev, ReasonAgentRefused)
	}
	ev.Allowed = true
	c.record(ev)
	return appendString([]byte{msgSignResponse}, ssh.Marshal(sig))
}

// ask puts an approve: always question to the person, one at a time per run. It returns the
// recorded answer and, unless the person said yes, the refusal reason.
func (p *Proxy) ask(ctx context.Context, q Question) (string, string) {
	if p.prompter == nil {
		return "unattended", ReasonPromptUnattended
	}
	if !p.asking.CompareAndSwap(false, true) {
		return "busy", ReasonPromptBusy
	}
	defer p.asking.Store(false)
	switch p.prompter.Ask(ctx, q) {
	case Allowed:
		return "yes", ""
	case TimedOut:
		return "timeout", ReasonPromptTimeout
	default:
		return "no", ReasonPromptDeclined
	}
}

// where names the hosts a bind or sign is for: several grants may pin one host key, and naming only
// the first would hide the others. The port is 0 when they differ.
func where(grants []*grant) (string, int) {
	var hosts []string
	port := grants[0].Port
	for _, g := range grants {
		if !slices.Contains(hosts, g.Host) {
			hosts = append(hosts, g.Host)
		}
		if g.Port != port {
			port = 0
		}
	}
	return strings.Join(hosts, ", "), port
}

var errConnClosed = errors.New("sshagent: connection closed")

// agent returns this connection's upstream client, dialing on first use. A failed dial is tried
// again next time, since the person's agent may start later.
func (c *connection) agent() (agent.ExtendedAgent, error) {
	c.upMu.Lock()
	up, closed := c.upstream, c.closed
	c.upMu.Unlock()
	if closed {
		return nil, errConnClosed
	}
	if up != nil {
		return up, nil
	}
	conn, err := c.proxy.dial()
	if err != nil {
		return nil, err
	}
	c.upMu.Lock()
	defer c.upMu.Unlock()
	if c.closed { // the connection ended while dialing
		_ = conn.Close()
		return nil, errConnClosed
	}
	c.upstream, c.upConn = agent.NewClient(conn), conn
	return c.upstream, nil
}

// dropUpstream closes the upstream connection after an error, which may have left it out of step,
// so the next request dials afresh.
func (c *connection) dropUpstream() { c.shutUpstream(false) }

// closeUpstream closes the upstream connection for good when the box connection ends.
func (c *connection) closeUpstream() { c.shutUpstream(true) }

func (c *connection) shutUpstream(final bool) {
	c.upMu.Lock()
	defer c.upMu.Unlock()
	if c.upConn != nil {
		_ = c.upConn.Close()
	}
	c.upstream, c.upConn = nil, nil
	c.closed = c.closed || final
}

// userAuth is the RFC 4252 publickey user-auth request a sign-in signs.
type userAuth struct {
	session, user, keyBlob, serverHostKey []byte
	hostbound                             bool
}

// parseUserAuth accepts only an exact publickey user-auth request with nothing left over:
// string session_id, byte 50, string user, string "ssh-connection", string method, bool TRUE,
// string algorithm, string key_blob, and string server_hostkey exactly for the hostbound method.
func parseUserAuth(data []byte) (userAuth, bool) {
	r := wire(data)
	var a userAuth
	var service, method []byte
	ok := r.str(&a.session) && r.byte() == userAuthRequest && r.str(&a.user) && r.str(&service) &&
		string(service) == "ssh-connection" && r.str(&method) && r.byte() == 1 && r.str(nil) && r.str(&a.keyBlob)
	if !ok {
		return userAuth{}, false
	}
	switch string(method) {
	case methodPublicKey:
	case methodPublicKeyHostbound:
		a.hostbound = true
		if !r.str(&a.serverHostKey) {
			return userAuth{}, false
		}
	default:
		return userAuth{}, false
	}
	return a, len(r) == 0
}

// wire reads SSH wire fields. A short read leaves it failed.
type wire []byte

func (r *wire) byte() int {
	if len(*r) == 0 {
		return -1
	}
	b := (*r)[0]
	*r = (*r)[1:]
	return int(b)
}

func (r *wire) str(out *[]byte) bool {
	if len(*r) < 4 {
		return false
	}
	n := binary.BigEndian.Uint32(*r)
	if uint64(n) > uint64(len(*r)-4) {
		return false
	}
	if out != nil {
		*out = (*r)[4 : 4+n]
	}
	*r = (*r)[4+n:]
	return true
}

func appendString(b, s []byte) []byte {
	return append(binary.BigEndian.AppendUint32(b, uint32(len(s))), s...)
}

// fingerprint is a key's SHA256 fingerprint, or its certified key's for a certificate, since a
// certificate for an approved key counts as that key.
func fingerprint(blob []byte) (string, bool) {
	key, err := ssh.ParsePublicKey(blob)
	if err != nil {
		return "", false
	}
	if cert, ok := key.(*ssh.Certificate); ok {
		key = cert.Key
	}
	return ssh.FingerprintSHA256(key), true
}

// clean makes box-chosen text safe to record and show: hidden characters and invalid UTF-8 become
// '?', and it is cut to a bounded length on a character boundary.
func clean(s string) string {
	var b strings.Builder
	previous := rune(-1)
	for _, r := range s {
		shown := r
		if r == utf8.RuneError || safetext.Hidden(previous, r) {
			shown = '?'
		}
		previous = r
		if b.Len()+utf8.RuneLen(shown) > maxRecordedLen {
			break
		}
		b.WriteRune(shown)
	}
	return b.String()
}

package sshagent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// memRecorder keeps events in memory for tests.
type memRecorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *memRecorder) Record(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *memRecorder) all() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *memRecorder) last(t *testing.T) Event {
	t.Helper()
	events := r.all()
	if len(events) == 0 {
		t.Fatal("no event recorded")
	}
	return events[len(events)-1]
}

// upstream is the person's agent in tests: a real keyring that notes every request it receives
// and, when bindSupported, accepts session-bind like OpenSSH's agent.
type upstream struct {
	agent.ExtendedAgent
	bindSupported bool

	mu    sync.Mutex
	calls []string
	binds [][]byte
}

func (u *upstream) note(call string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, call)
}

func (u *upstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.calls)
}

func (u *upstream) List() ([]*agent.Key, error) {
	u.note("list")
	return u.ExtendedAgent.List()
}

func (u *upstream) Add(k agent.AddedKey) error {
	u.note("add")
	return u.ExtendedAgent.Add(k)
}

func (u *upstream) Remove(k ssh.PublicKey) error {
	u.note("remove")
	return u.ExtendedAgent.Remove(k)
}

func (u *upstream) RemoveAll() error {
	u.note("remove_all")
	return u.ExtendedAgent.RemoveAll()
}

func (u *upstream) Lock(p []byte) error {
	u.note("lock")
	return u.ExtendedAgent.Lock(p)
}

func (u *upstream) Unlock(p []byte) error {
	u.note("unlock")
	return u.ExtendedAgent.Unlock(p)
}

func (u *upstream) Sign(k ssh.PublicKey, d []byte) (*ssh.Signature, error) {
	return u.SignWithFlags(k, d, 0)
}

func (u *upstream) SignWithFlags(k ssh.PublicKey, d []byte, f agent.SignatureFlags) (*ssh.Signature, error) {
	u.note("sign")
	return u.ExtendedAgent.SignWithFlags(k, d, f)
}

func (u *upstream) Extension(name string, contents []byte) ([]byte, error) {
	u.note("extension:" + name)
	if name == sessionBindExtension && u.bindSupported {
		u.mu.Lock()
		u.binds = append(u.binds, contents)
		u.mu.Unlock()
		return nil, nil
	}
	return nil, agent.ErrExtensionUnsupported
}

// testKey is a generated ed25519 key, with its private half so a keyring can hold it.
type testKey struct {
	ssh.Signer
	priv ed25519.PrivateKey
}

func newKey(t testing.TB) *testKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return &testKey{signer, priv}
}

func authorized(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func fp(key ssh.PublicKey) string { return ssh.FingerprintSHA256(key) }

// fixture is one run: github.com and deploy.example.com with pinned host keys, the person's agent
// holding the client key each uses plus one unlisted key, and a proxy in front of it.
type fixture struct {
	t                    *testing.T
	proxy                *Proxy
	up                   *upstream
	rec                  *memRecorder
	hostA, hostB, rogue  *testKey
	keyA, keyB, unlisted *testKey
	dialErr              error
	grants               []Grant
	prompter             Prompter
}

func newFixture(t *testing.T, edit func(f *fixture)) *fixture {
	t.Helper()
	f := &fixture{t: t, rec: &memRecorder{}}
	f.hostA, f.hostB, f.rogue = newKey(t), newKey(t), newKey(t)
	f.keyA, f.keyB, f.unlisted = newKey(t), newKey(t), newKey(t)
	f.up = &upstream{ExtendedAgent: agent.NewKeyring().(agent.ExtendedAgent)}
	for _, k := range []*testKey{f.keyA, f.keyB, f.unlisted} {
		if err := f.up.ExtendedAgent.Add(agent.AddedKey{PrivateKey: k.priv}); err != nil {
			t.Fatal(err)
		}
	}
	f.grants = []Grant{
		{Host: "github.com", Port: 22, UseKey: fp(f.keyA.PublicKey()), HostKeys: []string{authorized(f.hostA.PublicKey())}},
		{Host: "deploy.example.com", Port: 2222, User: "deploy", UseKey: fp(f.keyB.PublicKey()), HostKeys: []string{authorized(f.hostB.PublicKey())}},
	}
	if edit != nil {
		edit(f)
	}
	proxy, err := New(f.grants, f.dial, f.prompter, f.rec)
	if err != nil {
		t.Fatal(err)
	}
	f.proxy = proxy
	return f
}

func (f *fixture) dial() (io.ReadWriteCloser, error) {
	if f.dialErr != nil {
		return nil, f.dialErr
	}
	client, server := net.Pipe()
	go func() { _ = agent.ServeAgent(f.up, server) }()
	return client, nil
}

// conn opens one box connection to the proxy.
func (f *fixture) conn() *boxConn {
	f.t.Helper()
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- f.proxy.Serve(context.Background(), server) }()
	f.t.Cleanup(func() { client.Close(); <-done })
	return &boxConn{t: f.t, conn: client, done: done}
}

type boxConn struct {
	t    *testing.T
	conn net.Conn
	done chan error
}

// call sends one raw request and returns the raw reply body.
func (b *boxConn) call(body []byte) []byte {
	b.t.Helper()
	reply, err := b.try(body)
	if err != nil {
		b.t.Fatalf("agent call: %v", err)
	}
	return reply
}

func (b *boxConn) try(body []byte) ([]byte, error) {
	_ = b.conn.SetDeadline(time.Now().Add(10 * time.Second))
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	if _, err := b.conn.Write(append(frame, body...)); err != nil {
		return nil, err
	}
	var header [4]byte
	if _, err := io.ReadFull(b.conn, header[:]); err != nil {
		return nil, err
	}
	reply := make([]byte, binary.BigEndian.Uint32(header[:]))
	_, err := io.ReadFull(b.conn, reply)
	return reply, err
}

// list returns the keys the box sees.
func (b *boxConn) list() []*agent.Key {
	b.t.Helper()
	reply := b.call([]byte{msgRequestIdentities})
	if reply[0] != msgIdentitiesAnswer || len(reply) < 5 {
		b.t.Fatalf("list answered %v", reply)
	}
	n := binary.BigEndian.Uint32(reply[1:5])
	r := wire(reply[5:])
	var keys []*agent.Key
	for range n {
		var blob, comment []byte
		if !r.str(&blob) || !r.str(&comment) {
			b.t.Fatal("identities answer does not parse")
		}
		keys = append(keys, &agent.Key{Blob: blob, Comment: string(comment)})
	}
	if len(r) != 0 {
		b.t.Fatal("identities answer has trailing bytes")
	}
	return keys
}

func (b *boxConn) bind(payload []byte) []byte {
	b.t.Helper()
	return b.call(extension(sessionBindExtension, payload))
}

func (b *boxConn) sign(key ssh.PublicKey, data []byte) []byte {
	b.t.Helper()
	return b.call(signRequest(key.Marshal(), data))
}

func signRequest(keyBlob, data []byte) []byte {
	return ssh.Marshal(struct {
		KeyBlob []byte `sshtype:"13"`
		Data    []byte
		Flags   uint32
	}{keyBlob, data, 0})
}

func extension(name string, contents []byte) []byte {
	return ssh.Marshal(struct {
		Name     string `sshtype:"27"`
		Contents []byte `ssh:"rest"`
	}{name, contents})
}

func newSession(t testing.TB) []byte {
	session := make([]byte, 32)
	if _, err := rand.Read(session); err != nil {
		t.Fatal(err)
	}
	return session
}

// bindFor is the session-bind a client of the server holding host sends for session.
func bindFor(t testing.TB, host ssh.Signer, session []byte, forwarding bool) []byte {
	t.Helper()
	sig, err := host.Sign(rand.Reader, session)
	if err != nil {
		t.Fatal(err)
	}
	return ssh.Marshal(bindPayload{host.PublicKey().Marshal(), session, ssh.Marshal(sig), forwarding})
}

// userAuthData is the RFC 4252 data an ssh client asks its agent to sign. A nil hostKey makes the
// plain publickey method; otherwise publickey-hostbound-v00@openssh.com.
func userAuthData(session []byte, user string, key ssh.PublicKey, hostKey []byte) []byte {
	method := methodPublicKey
	if hostKey != nil {
		method = methodPublicKeyHostbound
	}
	data := appendString(nil, session)
	data = append(data, userAuthRequest)
	data = appendString(data, []byte(user))
	data = appendString(data, []byte("ssh-connection"))
	data = appendString(data, []byte(method))
	data = append(data, 1)
	data = appendString(data, []byte(key.Type()))
	data = appendString(data, key.Marshal())
	if hostKey != nil {
		data = appendString(data, hostKey)
	}
	return data
}

func wantRefused(t *testing.T, f *fixture, reply []byte, reason string) Event {
	t.Helper()
	if len(reply) != 1 || reply[0] != msgFailure {
		t.Fatalf("reply = %v, want failure (%s)", reply, reason)
	}
	ev := f.rec.last(t)
	if ev.Allowed || ev.Reason != reason {
		t.Fatalf("recorded %+v, want refusal %s", ev, reason)
	}
	return ev
}

func wantSuccess(t *testing.T, reply []byte) {
	t.Helper()
	if len(reply) != 1 || reply[0] != msgSuccess {
		t.Fatalf("reply = %v, want success", reply)
	}
}

// signed checks a sign response and returns its signature.
func signed(t *testing.T, reply []byte) *ssh.Signature {
	t.Helper()
	if len(reply) == 0 || reply[0] != msgSignResponse {
		t.Fatalf("sign reply = %v, want a signature", reply)
	}
	r := wire(reply[1:])
	var blob []byte
	if !r.str(&blob) || len(r) != 0 {
		t.Fatal("sign response does not parse")
	}
	var sig ssh.Signature
	if err := ssh.Unmarshal(blob, &sig); err != nil {
		t.Fatal(err)
	}
	return &sig
}

// fixedPrompter answers every question the same way and remembers what it was asked.
type fixedPrompter struct {
	answer Answer
	mu     sync.Mutex
	asked  []Question
}

func (p *fixedPrompter) Ask(_ context.Context, q Question) Answer {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, q)
	return p.answer
}

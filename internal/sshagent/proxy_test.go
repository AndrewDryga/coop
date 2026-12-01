package sshagent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func TestNewRefusesUnsafeSetups(t *testing.T) {
	host, ca := newKey(t), newKey(t)
	cert := &ssh.Certificate{Key: host.PublicKey(), CertType: ssh.HostCert, ValidPrincipals: []string{"github.com"}, ValidBefore: ssh.CertTimeInfinity}
	if err := cert.SignCert(rand.Reader, ca); err != nil {
		t.Fatal(err)
	}
	dial := func() (io.ReadWriteCloser, error) { return nil, errors.New("no agent") }
	good := Grant{Host: "github.com", Port: 22, UseKey: "SHA256:x", HostKeys: []string{authorized(host.PublicKey())}}
	for name, tc := range map[string]struct {
		grant    Grant
		dial     func() (io.ReadWriteCloser, error)
		recorder Recorder
	}{
		"no recorder":      {good, dial, nil},
		"no dialer":        {good, nil, &memRecorder{}},
		"no client key":    {Grant{Host: "a", HostKeys: good.HostKeys}, dial, &memRecorder{}},
		"no host key":      {Grant{Host: "a", UseKey: "SHA256:x"}, dial, &memRecorder{}},
		"junk host key":    {Grant{Host: "a", UseKey: "SHA256:x", HostKeys: []string{"ssh-ed25519 junk"}}, dial, &memRecorder{}},
		"certificate pin":  {Grant{Host: "a", UseKey: "SHA256:x", HostKeys: []string{authorized(cert)}}, dial, &memRecorder{}},
		"two keys on line": {Grant{Host: "a", UseKey: "SHA256:x", HostKeys: []string{good.HostKeys[0] + "\n" + good.HostKeys[0]}}, dial, &memRecorder{}},
		"pin with options": {Grant{Host: "a", UseKey: "SHA256:x", HostKeys: []string{"cert-authority " + good.HostKeys[0]}}, dial, &memRecorder{}},
	} {
		if _, err := New([]Grant{tc.grant}, tc.dial, nil, tc.recorder); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
	if _, err := New([]Grant{good}, dial, nil, &memRecorder{}); err != nil {
		t.Fatalf("a good grant was refused: %v", err)
	}
}

// Every request that would change, lock or probe the person's agent is refused by its type, and
// nothing reaches the person's agent.
func TestRefusedRequestsNeverReachTheAgent(t *testing.T) {
	for _, tc := range []struct {
		name, request, reason string
		body                  []byte
	}{
		{"add", "add_identity", ReasonChangeRefused, []byte{17, 0, 0, 0, 11, 's', 's', 'h', '-', 'e', 'd', '2', '5', '5', '1', '9'}},
		{"add constrained", "add_identity_constrained", ReasonChangeRefused, []byte{25, 1, 2, 3}},
		{"remove", "remove_identity", ReasonChangeRefused, []byte{18, 0, 0, 0, 0}},
		{"remove all", "remove_all_identities", ReasonChangeRefused, []byte{19}},
		{"add smartcard", "add_smartcard_key", ReasonChangeRefused, []byte{20}},
		{"remove smartcard", "remove_smartcard_key", ReasonChangeRefused, []byte{21}},
		{"add smartcard constrained", "add_smartcard_key_constrained", ReasonChangeRefused, []byte{26}},
		{"lock", "lock", ReasonLockRefused, []byte{22, 0, 0, 0, 2, 'p', 'w'}},
		{"unlock", "unlock", ReasonLockRefused, []byte{23, 0, 0, 0, 2, 'p', 'w'}},
		{"v1 identities", "request_rsa_identities", ReasonRequestRefused, []byte{1}},
		{"v1 remove all", "remove_all_rsa_identities", ReasonRequestRefused, []byte{9}},
		{"unknown type", "type_200", ReasonRequestRefused, []byte{200}},
		{"query extension", "extension", ReasonExtensionRefused, extension("query", nil)},
		{"other extension", "extension", ReasonExtensionRefused, extension("add-smartcard@x", []byte{1})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			f.up.bindSupported = true
			c := f.conn()
			ev := wantRefused(t, f, c.call(tc.body), tc.reason)
			if ev.Request != tc.request || ev.Kind != KindRequest {
				t.Fatalf("recorded %+v, want request %s", ev, tc.request)
			}
			if calls := f.up.seen(); len(calls) != 0 {
				t.Fatalf("the person's agent received %v", calls)
			}
			if keys, _ := f.up.ExtendedAgent.List(); len(keys) != 3 {
				t.Fatalf("the person's agent holds %d keys, want 3", len(keys))
			}
			if got := len(c.list()); got != 2 {
				t.Fatalf("connection lists %d keys after a refusal, want 2", got)
			}
		})
	}
}

func TestRefusedExtensionNameIsSanitizedAndBounded(t *testing.T) {
	f := newFixture(t, nil)
	c := f.conn()
	name := "evil\x1b[2J\u202e" + string(bytes.Repeat([]byte("a"), 200))
	ev := wantRefused(t, f, c.call(extension(name, nil)), ReasonExtensionRefused)
	if len(ev.Extension) > 64 || bytes.ContainsAny([]byte(ev.Extension), "\x1b\u202e") {
		t.Fatalf("recorded extension name %q", ev.Extension)
	}
	if ev.Extension[:6] != "evil?[" {
		t.Fatalf("recorded extension name %q", ev.Extension)
	}
}

func TestUnreadableRequestsCloseTheConnection(t *testing.T) {
	f0 := newFixture(t, nil)
	validBind := bindFor(t, f0.hostA, newSession(t), false)
	for name, raw := range map[string][]byte{
		"zero length":         {0, 0, 0, 0},
		"over the limit":      {0, 4, 0, 1},
		"short sign request":  append([]byte{0, 0, 0, 5}, 13, 0, 0, 0, 9),
		"sign trailing bytes": frame(append(signRequest([]byte("k"), []byte("d")), 0)),
		"list with a body":    frame([]byte{msgRequestIdentities, 0}),
		"short extension":     frame([]byte{msgExtension, 0, 0, 0, 50}),
		"bind trailing bytes": frame(extension(sessionBindExtension, append(validBind, 0))),
		"bind short":          frame(extension(sessionBindExtension, validBind[:20])),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, nil)
			c := f.conn()
			_ = c.conn.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := c.conn.Write(raw); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(c.conn, make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("read after an unreadable request: %v, want the connection closed", err)
			}
			if err := <-c.done; err == nil {
				t.Fatal("Serve returned no error")
			}
			c.done <- nil // for the cleanup
			if ev := f.rec.last(t); ev.Reason != ReasonFrameInvalid {
				t.Fatalf("recorded %+v", ev)
			}
			if calls := f.up.seen(); len(calls) != 0 {
				t.Fatalf("the person's agent received %v", calls)
			}
		})
	}
}

func frame(body []byte) []byte {
	return append([]byte{byte(len(body) >> 24), byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
}

func TestVerifiedBindIsForwardedWithoutForwardingFlag(t *testing.T) {
	f := newFixture(t, nil)
	f.up.bindSupported = true
	session := newSession(t)
	c := f.conn()
	wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
	ev := f.rec.last(t)
	if !ev.Allowed || ev.Kind != KindBind || ev.Host != "github.com" || ev.HostKey != fp(f.hostA.PublicKey()) {
		t.Fatalf("recorded %+v", ev)
	}
	f.up.mu.Lock()
	binds := slices.Clone(f.up.binds)
	f.up.mu.Unlock()
	if len(binds) != 1 {
		t.Fatalf("the person's agent got %d binds, want 1", len(binds))
	}
	var forwarded bindPayload
	if err := ssh.Unmarshal(binds[0], &forwarded); err != nil {
		t.Fatal(err)
	}
	if forwarded.IsForwarding || !bytes.Equal(forwarded.SessionID, session) || !bytes.Equal(forwarded.HostKey, f.hostA.PublicKey().Marshal()) {
		t.Fatalf("forwarded bind %+v", forwarded)
	}
}

// An agent without session-bind (1Password, Secretive, x/crypto's keyring) refuses it; the proxy's
// own binding still decides, so the sign-in works.
func TestUnsupportedUpstreamBindIsIgnored(t *testing.T) {
	f := newFixture(t, nil)
	session := newSession(t)
	c := f.conn()
	wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
	if !slices.Contains(f.up.seen(), "extension:"+sessionBindExtension) {
		t.Fatalf("the bind was not forwarded: %v", f.up.seen())
	}
	data := userAuthData(session, "git", f.keyA.PublicKey(), nil)
	sig := signed(t, c.sign(f.keyA.PublicKey(), data))
	if err := f.keyA.PublicKey().Verify(data, sig); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
}

func TestBindRefusals(t *testing.T) {
	cases := map[string]struct {
		payload func(f *fixture) []byte
		reason  string
	}{
		"forwarding": {func(f *fixture) []byte { return bindFor(t, f.hostA, newSession(t), true) }, ReasonForwardingRefused},
		"unknown host key": {func(f *fixture) []byte {
			return bindFor(t, f.rogue, newSession(t), false)
		}, ReasonHostKeyUnknown},
		"signature over other data": {func(f *fixture) []byte {
			sig, _ := f.hostA.Sign(rand.Reader, []byte("other"))
			return ssh.Marshal(bindPayload{f.hostA.PublicKey().Marshal(), newSession(t), ssh.Marshal(sig), false})
		}, ReasonBindSignature},
		"signature by another key": {func(f *fixture) []byte {
			session := newSession(t)
			sig, _ := f.rogue.Sign(rand.Reader, session)
			return ssh.Marshal(bindPayload{f.hostA.PublicKey().Marshal(), session, ssh.Marshal(sig), false})
		}, ReasonBindSignature},
		"signature with trailing bytes": {func(f *fixture) []byte {
			session := newSession(t)
			sig, _ := f.hostA.Sign(rand.Reader, session)
			return ssh.Marshal(bindPayload{f.hostA.PublicKey().Marshal(), session, append(ssh.Marshal(sig), 0), false})
		}, ReasonBindSignature},
		"signature junk": {func(f *fixture) []byte {
			return ssh.Marshal(bindPayload{f.hostA.PublicKey().Marshal(), newSession(t), []byte("junk"), false})
		}, ReasonBindSignature},
		"host key junk": {func(f *fixture) []byte {
			return ssh.Marshal(bindPayload{[]byte("junk"), newSession(t), []byte("junk"), false})
		}, ReasonBindSignature},
		"empty session": {func(f *fixture) []byte { return bindFor(t, f.hostA, []byte{}, false) }, ReasonBindSignature},
		"long session":  {func(f *fixture) []byte { return bindFor(t, f.hostA, make([]byte, 65), false) }, ReasonBindSignature},
		"certificate host key against a plain pin": {func(f *fixture) []byte {
			ca := newKey(t)
			cert := &ssh.Certificate{Key: f.hostA.PublicKey(), CertType: ssh.HostCert, ValidPrincipals: []string{"github.com"}, ValidBefore: ssh.CertTimeInfinity}
			if err := cert.SignCert(rand.Reader, ca); err != nil {
				t.Fatal(err)
			}
			signer, err := ssh.NewCertSigner(cert, f.hostA)
			if err != nil {
				t.Fatal(err)
			}
			return bindFor(t, signer, newSession(t), false)
		}, ReasonHostKeyUnknown},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, nil)
			f.up.bindSupported = true
			c := f.conn()
			ev := wantRefused(t, f, c.bind(tc.payload(f)), tc.reason)
			if ev.Kind != KindBind {
				t.Fatalf("recorded %+v", ev)
			}
			if slices.Contains(f.up.seen(), "extension:"+sessionBindExtension) {
				t.Fatal("a refused bind was forwarded to the person's agent")
			}
			// The connection is spent: it lists nothing, without asking the person's agent, and
			// refuses a sign naming the bind's own refusal as the cause.
			if keys := c.list(); len(keys) != 0 {
				t.Fatalf("a spent connection lists %d keys", len(keys))
			}
			if slices.Contains(f.up.seen(), "list") {
				t.Fatal("a spent connection asked the person's agent for its keys")
			}
			if ev := f.rec.last(t); ev.Kind != KindList || ev.Allowed || ev.Reason != ReasonConnectionSpent || ev.Cause != tc.reason {
				t.Fatalf("a spent connection's list recorded %+v", ev)
			}
			ev = wantRefused(t, f, c.sign(f.keyA.PublicKey(), userAuthData(newSession(t), "git", f.keyA.PublicKey(), nil)), ReasonConnectionSpent)
			if ev.Cause != tc.reason {
				t.Fatalf("spent refusal cause %q, want %q", ev.Cause, tc.reason)
			}
			wantRefused(t, f, c.call([]byte{19}), ReasonConnectionSpent)
		})
	}
}

// OpenSSH binds a forwarded connection itself with is_forwarding set and carries on when that
// fails. The far server's own bind must then be refused too, or a forwarded agent could sign.
func TestForwardedConnectionNeverSigns(t *testing.T) {
	f := newFixture(t, nil)
	f.up.bindSupported = true
	c := f.conn()
	wantRefused(t, f, c.bind(bindFor(t, f.hostA, newSession(t), true)), ReasonForwardingRefused)
	session := newSession(t)
	wantRefused(t, f, c.bind(bindFor(t, f.hostA, session, false)), ReasonBindRepeated)
	if keys := c.list(); len(keys) != 0 {
		t.Fatalf("lists %d keys", len(keys))
	}
	ev := wantRefused(t, f, c.sign(f.keyA.PublicKey(), userAuthData(session, "git", f.keyA.PublicKey(), nil)), ReasonConnectionSpent)
	if ev.Cause != ReasonForwardingRefused {
		t.Fatalf("cause %q", ev.Cause)
	}
	if calls := f.up.seen(); len(calls) != 0 {
		t.Fatalf("the person's agent received %v", calls)
	}
	// A refused bind does not remember its session: a fresh connection may still bind it.
	wantSuccess(t, f.conn().bind(bindFor(t, f.hostA, session, false)))
}

func TestSecondBindSpendsABoundConnection(t *testing.T) {
	f := newFixture(t, nil)
	c := f.conn()
	session := newSession(t)
	wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
	wantRefused(t, f, c.bind(bindFor(t, f.hostA, newSession(t), false)), ReasonBindRepeated)
	ev := wantRefused(t, f, c.sign(f.keyA.PublicKey(), userAuthData(session, "git", f.keyA.PublicKey(), nil)), ReasonConnectionSpent)
	if ev.Cause != ReasonBindRepeated {
		t.Fatalf("cause %q", ev.Cause)
	}
}

func TestBindReplayAcrossConnections(t *testing.T) {
	f := newFixture(t, nil)
	session := newSession(t)
	payload := bindFor(t, f.hostA, session, false)
	wantSuccess(t, f.conn().bind(payload))
	wantRefused(t, f, f.conn().bind(payload), ReasonBindReplayed)
}

func TestRefusedBindDoesNotFillTheReplaySet(t *testing.T) {
	f := newFixture(t, nil)
	session := newSession(t)
	wantRefused(t, f, f.conn().bind(bindFor(t, f.rogue, session, false)), ReasonHostKeyUnknown)
	wantRefused(t, f, f.conn().bind(bindFor(t, f.hostA, session, true)), ReasonForwardingRefused)
	wantSuccess(t, f.conn().bind(bindFor(t, f.hostA, session, false)))
}

func TestReplaySetCapRefusesNewBinds(t *testing.T) {
	f := newFixture(t, nil)
	f.proxy.maxSessions = 2
	first := newSession(t)
	wantSuccess(t, f.conn().bind(bindFor(t, f.hostA, first, false)))
	wantSuccess(t, f.conn().bind(bindFor(t, f.hostA, newSession(t), false)))
	wantRefused(t, f, f.conn().bind(bindFor(t, f.hostA, newSession(t), false)), ReasonBindLimit)
	wantRefused(t, f, f.conn().bind(bindFor(t, f.hostA, first, false)), ReasonBindReplayed)
}

func TestReplaySetDefaultCap(t *testing.T) {
	f := newFixture(t, nil)
	if f.proxy.maxSessions != 4096 {
		t.Fatalf("replay set holds %d sessions, want 4096", f.proxy.maxSessions)
	}
}

func keyBlobs(keys []*agent.Key) map[string]string {
	out := map[string]string{}
	for _, k := range keys {
		out[string(k.Blob)] = k.Comment
	}
	return out
}

func TestListShowsOnlyApprovedKeys(t *testing.T) {
	f := newFixture(t, func(f *fixture) {
		f.grants = append(f.grants, Grant{Host: "gitlab.com", Port: 22, UseKey: f.grants[0].UseKey, HostKeys: []string{authorized(f.rogue.PublicKey())}})
	})
	c := f.conn()
	got := keyBlobs(c.list())
	want := map[string]string{
		string(f.keyA.PublicKey().Marshal()): "coop: github.com, gitlab.com",
		string(f.keyB.PublicKey().Marshal()): "coop: deploy.example.com",
	}
	if len(got) != len(want) || got[string(f.keyA.PublicKey().Marshal())] != want[string(f.keyA.PublicKey().Marshal())] ||
		got[string(f.keyB.PublicKey().Marshal())] != want[string(f.keyB.PublicKey().Marshal())] {
		t.Fatalf("listed %v", got)
	}
	ev := f.rec.last(t)
	if ev.Kind != KindList || !ev.Allowed || ev.Count != 2 {
		t.Fatalf("recorded %+v", ev)
	}
}

func TestListAfterBindShowsOnlyThatBindingsKeys(t *testing.T) {
	f := newFixture(t, nil)
	c := f.conn()
	wantSuccess(t, c.bind(bindFor(t, f.hostB, newSession(t), false)))
	keys := c.list()
	if len(keys) != 1 || !bytes.Equal(keys[0].Blob, f.keyB.PublicKey().Marshal()) || keys[0].Comment != "coop: deploy.example.com" {
		t.Fatalf("listed %v", keyBlobs(keys))
	}
}

func TestListWhenTheAgentIsUnreachable(t *testing.T) {
	f := newFixture(t, func(f *fixture) { f.dialErr = errors.New("no agent") })
	c := f.conn()
	for range 2 {
		if keys := c.list(); len(keys) != 0 {
			t.Fatalf("listed %d keys", len(keys))
		}
	}
	var unavailable int
	for _, ev := range f.rec.all() {
		if ev.Reason == ReasonAgentUnavailable {
			unavailable++
		}
	}
	if unavailable != 1 {
		t.Fatalf("recorded unavailable %d times, want once per connection", unavailable)
	}
}

// A certificate for an approved key counts as that key: listed and usable.
func TestCertificateForApprovedKeyCounts(t *testing.T) {
	f := newFixture(t, nil)
	ca := newKey(t)
	cert := &ssh.Certificate{Key: f.keyA.PublicKey(), CertType: ssh.UserCert, ValidPrincipals: []string{"git"}, ValidBefore: ssh.CertTimeInfinity}
	if err := cert.SignCert(rand.Reader, ca); err != nil {
		t.Fatal(err)
	}
	if err := f.up.ExtendedAgent.Remove(f.keyA.PublicKey()); err != nil {
		t.Fatal(err)
	}
	if err := f.up.ExtendedAgent.Add(agent.AddedKey{PrivateKey: f.keyA.priv, Certificate: cert}); err != nil {
		t.Fatal(err)
	}
	c := f.conn()
	if _, ok := keyBlobs(c.list())[string(cert.Marshal())]; !ok {
		t.Fatal("the certificate was not listed")
	}
	session := newSession(t)
	wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
	signed(t, c.sign(cert, userAuthData(session, "git", cert, nil)))
}

func TestAllowedSignIns(t *testing.T) {
	for name, tc := range map[string]struct {
		host, user string
		hostbound  bool
	}{
		"publickey":           {"github.com", "git", false},
		"hostbound":           {"github.com", "git", true},
		"approved user":       {"deploy.example.com", "deploy", false},
		"approved user bound": {"deploy.example.com", "deploy", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, nil)
			host, key := f.hostA, f.keyA
			if tc.host != "github.com" {
				host, key = f.hostB, f.keyB
			}
			var serverKey []byte
			if tc.hostbound {
				serverKey = host.PublicKey().Marshal()
			}
			c := f.conn()
			session := newSession(t)
			wantSuccess(t, c.bind(bindFor(t, host, session, false)))
			data := userAuthData(session, tc.user, key.PublicKey(), serverKey)
			if err := key.PublicKey().Verify(data, signed(t, c.sign(key.PublicKey(), data))); err != nil {
				t.Fatal(err)
			}
			ev := f.rec.last(t)
			if !ev.Allowed || ev.Kind != KindSign || ev.Host != tc.host || ev.User != tc.user || ev.Key != fp(key.PublicKey()) || ev.HostKey != fp(host.PublicKey()) || ev.Prompt != "" {
				t.Fatalf("recorded %+v", ev)
			}
		})
	}
}

func sshsig(t *testing.T) []byte {
	data := []byte("SSHSIG")
	data = appendString(data, []byte("git"))
	data = appendString(data, nil)
	data = appendString(data, []byte("sha512"))
	return appendString(data, make([]byte, 64))
}

func TestSignRefusals(t *testing.T) {
	type env struct {
		f       *fixture
		session []byte
	}
	cases := map[string]struct {
		host    func(f *fixture) *testKey // the bound server; github.com when nil
		request func(e env) ([]byte, []byte)
		reason  string
	}{
		"sshsig": {nil, func(e env) ([]byte, []byte) { return e.f.keyA.PublicKey().Marshal(), sshsig(t) }, ReasonSignNotUserAuth},
		"arbitrary data": {nil, func(e env) ([]byte, []byte) {
			return e.f.keyA.PublicKey().Marshal(), []byte("sign this token")
		}, ReasonSignNotUserAuth},
		"user-auth with trailing bytes": {nil, func(e env) ([]byte, []byte) {
			return e.f.keyA.PublicKey().Marshal(), append(userAuthData(e.session, "git", e.f.keyA.PublicKey(), nil), 0)
		}, ReasonSignNotUserAuth},
		"hostbound without server key": {nil, func(e env) ([]byte, []byte) {
			data := userAuthData(e.session, "git", e.f.keyA.PublicKey(), e.f.hostA.PublicKey().Marshal())
			return e.f.keyA.PublicKey().Marshal(), data[:len(data)-4-len(e.f.hostA.PublicKey().Marshal())]
		}, ReasonSignNotUserAuth},
		"other method": {nil, func(e env) ([]byte, []byte) {
			data := bytes.Replace(userAuthData(e.session, "git", e.f.keyA.PublicKey(), nil), []byte("\x00\x00\x00\x09publickey"), []byte("\x00\x00\x00\x09xublickey"), 1)
			return e.f.keyA.PublicKey().Marshal(), data
		}, ReasonSignNotUserAuth},
		"other service": {nil, func(e env) ([]byte, []byte) {
			data := bytes.Replace(userAuthData(e.session, "git", e.f.keyA.PublicKey(), nil), []byte("ssh-connection"), []byte("ssh-userauth!!"), 1)
			return e.f.keyA.PublicKey().Marshal(), data
		}, ReasonSignNotUserAuth},
		"other session": {nil, func(e env) ([]byte, []byte) {
			return e.f.keyA.PublicKey().Marshal(), userAuthData(newSession(t), "git", e.f.keyA.PublicKey(), nil)
		}, ReasonSignSession},
		"hostbound to another server": {nil, func(e env) ([]byte, []byte) {
			return e.f.keyA.PublicKey().Marshal(), userAuthData(e.session, "git", e.f.keyA.PublicKey(), e.f.rogue.PublicKey().Marshal())
		}, ReasonSignHostKey},
		"key blob differs from data": {nil, func(e env) ([]byte, []byte) {
			return e.f.keyB.PublicKey().Marshal(), userAuthData(e.session, "git", e.f.keyA.PublicKey(), nil)
		}, ReasonSignKey},
		"unlisted key": {nil, func(e env) ([]byte, []byte) {
			return e.f.unlisted.PublicKey().Marshal(), userAuthData(e.session, "git", e.f.unlisted.PublicKey(), nil)
		}, ReasonKeyNotAllowed},
		"another host's key": {nil, func(e env) ([]byte, []byte) {
			return e.f.keyB.PublicKey().Marshal(), userAuthData(e.session, "git", e.f.keyB.PublicKey(), nil)
		}, ReasonKeyNotAllowed},
		"wrong user": {func(f *fixture) *testKey { return f.hostB }, func(e env) ([]byte, []byte) {
			return e.f.keyB.PublicKey().Marshal(), userAuthData(e.session, "root", e.f.keyB.PublicKey(), nil)
		}, ReasonUserNotApproved},
		"user with a longer name": {func(f *fixture) *testKey { return f.hostB }, func(e env) ([]byte, []byte) {
			return e.f.keyB.PublicKey().Marshal(), userAuthData(e.session, "deploy2", e.f.keyB.PublicKey(), nil)
		}, ReasonUserNotApproved},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, nil)
			host := f.hostA
			if tc.host != nil {
				host = tc.host(f)
			}
			c := f.conn()
			session := newSession(t)
			wantSuccess(t, c.bind(bindFor(t, host, session, false)))
			keyBlob, data := tc.request(env{f, session})
			if ev := wantRefused(t, f, c.call(signRequest(keyBlob, data)), tc.reason); ev.Kind != KindSign {
				t.Fatalf("recorded %+v", ev)
			}
			if slices.Contains(f.up.seen(), "sign") {
				t.Fatal("a refused sign reached the person's agent")
			}
		})
	}
}

func TestSignWithoutBind(t *testing.T) {
	f := newFixture(t, nil)
	c := f.conn()
	wantRefused(t, f, c.sign(f.keyA.PublicKey(), userAuthData(newSession(t), "git", f.keyA.PublicKey(), nil)), ReasonSignUnbound)
	if slices.Contains(f.up.seen(), "sign") {
		t.Fatal("an unbound sign reached the person's agent")
	}
}

func TestSignUpstreamErrors(t *testing.T) {
	t.Run("agent refuses", func(t *testing.T) {
		f := newFixture(t, nil)
		c := f.conn()
		session := newSession(t)
		wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
		if err := f.up.ExtendedAgent.Remove(f.keyA.PublicKey()); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, f, c.sign(f.keyA.PublicKey(), userAuthData(session, "git", f.keyA.PublicKey(), nil)), ReasonAgentRefused)
	})
	t.Run("agent unreachable", func(t *testing.T) {
		f := newFixture(t, func(f *fixture) { f.dialErr = errors.New("no agent") })
		c := f.conn()
		session := newSession(t)
		wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
		wantRefused(t, f, c.sign(f.keyA.PublicKey(), userAuthData(session, "git", f.keyA.PublicKey(), nil)), ReasonAgentUnavailable)
	})
}

func alwaysGitHub(prompter Prompter) func(f *fixture) {
	return func(f *fixture) {
		f.grants[0].Always = true
		f.prompter = prompter
	}
}

func signGitHub(t *testing.T, f *fixture) []byte {
	t.Helper()
	c := f.conn()
	session := newSession(t)
	wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
	return c.sign(f.keyA.PublicKey(), userAuthData(session, "git", f.keyA.PublicKey(), nil))
}

func TestAlwaysPrompts(t *testing.T) {
	for name, tc := range map[string]struct {
		prompter Prompter
		reason   string
		prompt   string
	}{
		"yes":            {&fixedPrompter{answer: Allowed}, "", "yes"},
		"no":             {&fixedPrompter{answer: Declined}, ReasonPromptDeclined, "no"},
		"timeout":        {&fixedPrompter{answer: TimedOut}, ReasonPromptTimeout, "timeout"},
		"unknown answer": {&fixedPrompter{answer: Answer(42)}, ReasonPromptDeclined, "no"},
		"nil prompter":   {nil, ReasonPromptUnattended, "unattended"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, alwaysGitHub(tc.prompter))
			reply := signGitHub(t, f)
			if tc.reason == "" {
				signed(t, reply)
			} else {
				wantRefused(t, f, reply, tc.reason)
				if slices.Contains(f.up.seen(), "sign") {
					t.Fatal("a refused sign reached the person's agent")
				}
			}
			if ev := f.rec.last(t); ev.Prompt != tc.prompt {
				t.Fatalf("recorded prompt %q, want %q", ev.Prompt, tc.prompt)
			}
			if p, ok := tc.prompter.(*fixedPrompter); ok {
				want := Question{Host: "github.com", Port: 22, User: "git", Key: fp(f.keyA.PublicKey())}
				if len(p.asked) != 1 || p.asked[0] != want {
					t.Fatalf("asked %+v, want %+v", p.asked, want)
				}
			}
		})
	}
}

func TestNoPromptWithoutAlways(t *testing.T) {
	p := &fixedPrompter{answer: Declined}
	f := newFixture(t, func(f *fixture) { f.prompter = p })
	signed(t, signGitHub(t, f))
	if len(p.asked) != 0 {
		t.Fatalf("asked %v", p.asked)
	}
}

type blockingPrompter struct {
	asked   chan struct{}
	release chan struct{}
}

func (p *blockingPrompter) Ask(context.Context, Question) Answer {
	p.asked <- struct{}{}
	<-p.release
	return Allowed
}

func TestOnePromptAtATime(t *testing.T) {
	p := &blockingPrompter{asked: make(chan struct{}), release: make(chan struct{})}
	f := newFixture(t, alwaysGitHub(p))
	first := make(chan []byte, 1)
	var wg sync.WaitGroup
	wg.Go(func() { first <- signGitHub(t, f) })
	<-p.asked
	wantRefused(t, f, signGitHub(t, f), ReasonPromptBusy)
	close(p.release)
	wg.Wait()
	signed(t, <-first)
}

// bindingSigner plays OpenSSH's ssh client against a real x/crypto handshake: before its first
// signature it sends session-bind for the session being authenticated, signed by the server's host
// key as the server signed the key exchange.
type bindingSigner struct {
	ssh.Signer
	agent agent.ExtendedAgent
	host  ssh.Signer
	t     *testing.T
}

func (b *bindingSigner) Sign(r io.Reader, data []byte) (*ssh.Signature, error) {
	w := wire(data)
	var session []byte
	if !w.str(&session) {
		b.t.Error("user-auth data has no session ID")
	}
	_, _ = b.agent.Extension(sessionBindExtension, bindFor(b.t, b.host, session, false))
	return b.Signer.Sign(r, data)
}

func handshake(t *testing.T, f *fixture, serverHost *testKey) error {
	t.Helper()
	box := f.conn()
	client := agent.NewClient(box.conn)
	serverConfig := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() == "git" && bytes.Equal(key.Marshal(), f.keyA.PublicKey().Marshal()) {
			return nil, nil
		}
		return nil, errors.New("unknown key")
	}}
	serverConfig.AddHostKey(serverHost)
	clientConfig := &ssh.ClientConfig{
		User:            "git",
		HostKeyCallback: ssh.FixedHostKey(serverHost.PublicKey()),
		Auth: []ssh.AuthMethod{ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
			signers, err := client.Signers()
			out := make([]ssh.Signer, len(signers))
			for i, s := range signers {
				out[i] = &bindingSigner{Signer: s, agent: client, host: serverHost, t: t}
			}
			return out, err
		})},
		Timeout: 10 * time.Second,
	}
	// A real socket, not net.Pipe: both SSH sides send their version line before reading.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	b, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	a, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	_ = a.SetDeadline(time.Now().Add(20 * time.Second))
	_ = b.SetDeadline(time.Now().Add(20 * time.Second))
	serverErr := make(chan error, 1)
	go func() {
		conn, _, _, err := ssh.NewServerConn(a, serverConfig)
		if err == nil {
			conn.Close()
		}
		serverErr <- err
	}()
	conn, _, _, err := ssh.NewClientConn(b, "github.com:22", clientConfig)
	if err == nil {
		conn.Close()
	}
	b.Close()
	<-serverErr
	return err
}

// The whole flow through a real x/crypto SSH handshake: the list, the bind with the genuine
// session ID, and the user-auth data the client builds itself.
func TestRealHandshakeSignsIn(t *testing.T) {
	f := newFixture(t, nil)
	f.up.bindSupported = true
	if err := handshake(t, f, f.hostA); err != nil {
		t.Fatalf("sign-in failed: %v (events %+v)", err, f.rec.all())
	}
	ev := f.rec.last(t)
	if !ev.Allowed || ev.Kind != KindSign || ev.Host != "github.com" || ev.User != "git" {
		t.Fatalf("recorded %+v", ev)
	}
}

func TestRealHandshakeToAnUnpinnedServerFails(t *testing.T) {
	f := newFixture(t, nil)
	if err := handshake(t, f, f.rogue); err == nil {
		t.Fatal("signed in to a server whose host key is not pinned")
	}
	if slices.Contains(f.up.seen(), "sign") {
		t.Fatal("the person's agent signed")
	}
	var reasons []string
	for _, ev := range f.rec.all() {
		reasons = append(reasons, ev.Reason)
	}
	if !slices.Contains(reasons, ReasonHostKeyUnknown) || !slices.Contains(reasons, ReasonConnectionSpent) {
		t.Fatalf("recorded %v", reasons)
	}
}

func TestServeStopsWithItsContext(t *testing.T) {
	f := newFixture(t, nil)
	client, server := net.Pipe()
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.proxy.Serve(ctx, server) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve outlived its context")
	}
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"git":                                 "git",
		"a\x1bb":                              "a?b",
		"a\u202eb":                            "a?b",
		"\xff":                                "?",
		string(bytes.Repeat([]byte("é"), 40)): string(bytes.Repeat([]byte("é"), 32)),
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}

// pipeDialer dials the fixture's agent and keeps each upstream connection's agent side, so a test
// can break one.
type pipeDialer struct {
	f     *fixture
	mu    sync.Mutex
	conns []net.Conn
}

func (d *pipeDialer) dial() (io.ReadWriteCloser, error) {
	client, server := net.Pipe()
	d.mu.Lock()
	d.conns = append(d.conns, server)
	d.mu.Unlock()
	go func() { _ = agent.ServeAgent(d.f.up, server) }()
	return client, nil
}

func (d *pipeDialer) breakFirst() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.conns[0].Close()
}

// An upstream error drops the upstream connection, so the next request dials a fresh one rather
// than reuse a client left out of step.
func TestUpstreamErrorRedials(t *testing.T) {
	setup := func(t *testing.T) (*fixture, *boxConn, *pipeDialer) {
		f := newFixture(t, nil)
		d := &pipeDialer{f: f}
		proxy, err := New(f.grants, d.dial, nil, f.rec)
		if err != nil {
			t.Fatal(err)
		}
		f.proxy = proxy
		return f, f.conn(), d
	}
	t.Run("list", func(t *testing.T) {
		_, c, d := setup(t)
		if got := len(c.list()); got != 2 {
			t.Fatalf("listed %d keys", got)
		}
		d.breakFirst()
		if got := len(c.list()); got != 0 {
			t.Fatalf("listed %d keys through a broken agent connection", got)
		}
		if got := len(c.list()); got != 2 {
			t.Fatalf("listed %d keys after the agent connection broke, want 2 from a new one", got)
		}
	})
	t.Run("sign", func(t *testing.T) {
		f, c, d := setup(t)
		session := newSession(t)
		wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
		d.breakFirst()
		data := userAuthData(session, "git", f.keyA.PublicKey(), nil)
		wantRefused(t, f, c.sign(f.keyA.PublicKey(), data), ReasonAgentRefused)
		signed(t, c.sign(f.keyA.PublicKey(), data))
	})
}

// A request stuck in the person's agent (an ssh-add -c confirmation, an untouched key, a wedged
// agent) must not keep Serve running once the box hangs up or the run ends.
func TestStuckAgentDoesNotHoldServe(t *testing.T) {
	for _, end := range []string{"context ends", "box hangs up"} {
		t.Run(end, func(t *testing.T) {
			f := newFixture(t, nil)
			dialed := make(chan struct{}, 1)
			stuck := func() (io.ReadWriteCloser, error) {
				client, server := net.Pipe()
				t.Cleanup(func() { server.Close() })
				go func() { _, _ = io.Copy(io.Discard, server) }() // reads requests, never answers
				dialed <- struct{}{}
				return client, nil
			}
			proxy, err := New(f.grants, stuck, nil, f.rec)
			if err != nil {
				t.Fatal(err)
			}
			client, server := net.Pipe()
			defer client.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- proxy.Serve(ctx, server) }()
			if _, err := client.Write(frame([]byte{msgRequestIdentities})); err != nil {
				t.Fatal(err)
			}
			<-dialed
			if end == "context ends" {
				cancel()
			} else {
				client.Close()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Serve waits on the person's agent after the connection ended")
			}
		})
	}
}

// A run holds at most 16 agent connections open; the 17th is refused and recorded, and a closed
// connection frees its place.
func TestConnectionLimit(t *testing.T) {
	f := newFixture(t, nil)
	var open []*boxConn
	for range 16 {
		c := f.conn()
		c.list() // Serve has counted it
		open = append(open, c)
	}
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan error, 1)
	go func() { done <- f.proxy.Serve(context.Background(), server) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the 17th connection was served")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the 17th connection was served")
	}
	if ev := f.rec.last(t); ev.Allowed || ev.Reason != ReasonConnectionLimit || ev.Kind != KindConnection {
		t.Fatalf("recorded %+v", ev)
	}
	open[0].conn.Close()
	<-open[0].done
	open[0].done <- nil // for the cleanup
	if got := len(f.conn().list()); got != 2 {
		t.Fatalf("a connection after one closed lists %d keys", got)
	}
}

// A frame's header alone must not make the host allocate the 256 KiB it claims.
func TestFrameBodyGrowsWithItsBytes(t *testing.T) {
	in := append(binary.BigEndian.AppendUint32(nil, maxFrame), make([]byte, 16)...)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := readFrame(bytes.NewReader(in))
	runtime.ReadMemStats(&after)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("readFrame = %v, want unexpected EOF", err)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew >= maxFrame/2 {
		t.Fatalf("a 16-byte body allocated %d bytes", grew)
	}
}

func TestIdleConnectionCloses(t *testing.T) {
	f := newFixture(t, nil)
	f.proxy.idle = 50 * time.Millisecond
	c := f.conn()
	select {
	case err := <-c.done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Serve returned %v", err)
		}
		c.done <- nil // for the cleanup
	case <-time.After(5 * time.Second):
		t.Fatal("an idle connection stayed open")
	}
}

type slowPrompter struct{ wait time.Duration }

func (p slowPrompter) Ask(context.Context, Question) Answer {
	time.Sleep(p.wait)
	return Allowed
}

// The idle limit counts only time spent waiting for the box, never time spent answering it.
func TestIdleLimitSparesALongAnswer(t *testing.T) {
	f := newFixture(t, alwaysGitHub(slowPrompter{300 * time.Millisecond}))
	f.proxy.idle = 100 * time.Millisecond
	signed(t, signGitHub(t, f))
}

type ctxPrompter struct{ asked, ended chan struct{} }

func (p ctxPrompter) Ask(ctx context.Context, _ Question) Answer {
	p.asked <- struct{}{}
	<-ctx.Done()
	close(p.ended)
	return TimedOut
}

// A question ends when the box that asked it hangs up, not only when the run ends.
func TestQuestionEndsWithItsConnection(t *testing.T) {
	p := ctxPrompter{asked: make(chan struct{}), ended: make(chan struct{})}
	f := newFixture(t, alwaysGitHub(p))
	c := f.conn()
	session := newSession(t)
	wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
	request := frame(signRequest(f.keyA.PublicKey().Marshal(), userAuthData(session, "git", f.keyA.PublicKey(), nil)))
	if _, err := c.conn.Write(request); err != nil {
		t.Fatal(err)
	}
	<-p.asked
	c.conn.Close()
	select {
	case <-p.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the question outlived its connection")
	}
}

// The person must see the user name exactly as the server gets it, so a name that sanitizing
// would change is refused rather than asked about.
func TestPromptRefusesAUserItCannotShow(t *testing.T) {
	for name, user := range map[string]string{
		"control characters": "git\x1b[2J",
		"too long":           strings.Repeat("g", 65),
	} {
		t.Run(name, func(t *testing.T) {
			p := &fixedPrompter{answer: Allowed}
			f := newFixture(t, alwaysGitHub(p))
			c := f.conn()
			session := newSession(t)
			wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
			wantRefused(t, f, c.sign(f.keyA.PublicKey(), userAuthData(session, user, f.keyA.PublicKey(), nil)), ReasonPromptUserUnsafe)
			if len(p.asked) != 0 {
				t.Fatalf("asked %+v", p.asked)
			}
		})
	}
}

// Only the RSA hash flags reach the person's agent.
func TestSignFlagsAreMasked(t *testing.T) {
	f := newFixture(t, nil)
	c := f.conn()
	session := newSession(t)
	wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
	req := ssh.Marshal(struct {
		KeyBlob []byte `sshtype:"13"`
		Data    []byte
		Flags   uint32
	}{f.keyA.PublicKey().Marshal(), userAuthData(session, "git", f.keyA.PublicKey(), nil), ^uint32(agent.SignatureFlagRsaSha256 | agent.SignatureFlagRsaSha512)})
	signed(t, c.call(req))
}

// Several grants may pin one host key: the bind names them all, a sign the ones that approved it.
func TestSharedHostKeyNamesEveryHost(t *testing.T) {
	f := newFixture(t, func(f *fixture) {
		f.grants = append(f.grants, Grant{Host: "ssh.github.com", Port: 443, User: "deploy", UseKey: f.grants[0].UseKey, HostKeys: f.grants[0].HostKeys})
	})
	c := f.conn()
	session := newSession(t)
	wantSuccess(t, c.bind(bindFor(t, f.hostA, session, false)))
	if ev := f.rec.last(t); ev.Host != "github.com, ssh.github.com" || ev.Port != 0 {
		t.Fatalf("bind recorded %+v", ev)
	}
	signed(t, c.sign(f.keyA.PublicKey(), userAuthData(session, "git", f.keyA.PublicKey(), nil)))
	if ev := f.rec.last(t); ev.Host != "github.com" || ev.Port != 22 {
		t.Fatalf("sign recorded %+v", ev)
	}
}

// OpenSSH signs no key exchange with SHA-1 RSA, so a bind signed that way is refused.
func TestRSAHostKeyBindNeedsSHA2(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, func(f *fixture) { f.grants[0].HostKeys = []string{authorized(host.PublicKey())} })
	bind := func(alg string) []byte {
		session := newSession(t)
		sig, err := host.(ssh.AlgorithmSigner).SignWithAlgorithm(rand.Reader, session, alg)
		if err != nil {
			t.Fatal(err)
		}
		return f.conn().bind(ssh.Marshal(bindPayload{host.PublicKey().Marshal(), session, ssh.Marshal(sig), false}))
	}
	wantRefused(t, f, bind(ssh.KeyAlgoRSA), ReasonBindSignature)
	wantSuccess(t, bind(ssh.KeyAlgoRSASHA256))
	wantSuccess(t, bind(ssh.KeyAlgoRSASHA512))
}

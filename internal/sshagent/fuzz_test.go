package sshagent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"testing"

	"golang.org/x/crypto/ssh"
)

func fuzzSigner(t testing.TB, seed byte) ssh.Signer {
	signer, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func FuzzParseUserAuth(f *testing.F) {
	key, host := fuzzSigner(f, 1), fuzzSigner(f, 2)
	f.Add(userAuthData([]byte("session"), "git", key.PublicKey(), nil))
	f.Add(userAuthData([]byte("session"), "git", key.PublicKey(), host.PublicKey().Marshal()))
	f.Add([]byte("SSHSIG"))
	f.Fuzz(func(t *testing.T, data []byte) {
		a, ok := parseUserAuth(data)
		if !ok {
			return
		}
		if a.hostbound != (a.serverHostKey != nil) {
			t.Fatalf("hostbound %v with server key %v", a.hostbound, a.serverHostKey)
		}
		if !bytes.HasPrefix(data, appendString(nil, a.session)) {
			t.Fatalf("accepted %x without its session ID first", data)
		}
	})
}

type fuzzRecorder struct{}

func (fuzzRecorder) Record(Event) {}

func fuzzProxy(t testing.TB) *Proxy {
	host, key := fuzzSigner(t, 2), fuzzSigner(t, 1)
	p, err := New([]Grant{{Host: "github.com", Port: 22, UseKey: fp(key.PublicKey()), HostKeys: []string{authorized(host.PublicKey())}}},
		func() (io.ReadWriteCloser, error) { return nil, errors.New("no agent") }, nil, fuzzRecorder{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func FuzzBind(f *testing.F) {
	host := fuzzSigner(f, 2)
	f.Add(bindFor(f, host, []byte("session"), false))
	f.Add(bindFor(f, host, []byte("session"), true))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, payload []byte) {
		c := &connection{proxy: fuzzProxy(t), id: 1}
		reply, ok := c.bind(payload)
		if ok && (reply[0] == msgSuccess) != (c.binding != nil) {
			t.Fatalf("reply %v with binding %v", reply, c.binding)
		}
	})
}

// stream feeds a fixed byte stream to Serve and discards its answers.
type stream struct {
	io.Reader
	io.Writer
}

func (stream) Close() error { return nil }

func FuzzServe(f *testing.F) {
	host, key := fuzzSigner(f, 2), fuzzSigner(f, 1)
	session := []byte("session")
	f.Add(frame([]byte{msgRequestIdentities}))
	f.Add(append(frame(extension(sessionBindExtension, bindFor(f, host, session, false))),
		frame(signRequest(key.PublicKey().Marshal(), userAuthData(session, "git", key.PublicKey(), nil)))...))
	f.Add(frame([]byte{19}))
	f.Add([]byte{0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, in []byte) {
		_ = fuzzProxy(t).Serve(context.Background(), stream{bytes.NewReader(in), io.Discard})
	})
}

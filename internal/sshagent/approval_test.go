package sshagent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// keyscanServer is an SSH server that holds the given host keys and counts the sign-ins it is
// asked for; a key scan must ask for none.
type keyscanServer struct {
	addr  *net.TCPAddr
	auths atomic.Int32
}

func startKeyscanServer(t *testing.T, hostKeys ...ssh.Signer) *keyscanServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	s := &keyscanServer{addr: listener.Addr().(*net.TCPAddr)}
	config := &ssh.ServerConfig{
		// Every sign-in attempt, the "none" method included, is logged here.
		AuthLogCallback: func(ssh.ConnMetadata, string, error) { s.auths.Add(1) },
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			s.auths.Add(1)
			return nil, net.ErrClosed
		},
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			s.auths.Add(1)
			return nil, net.ErrClosed
		},
	}
	for _, key := range hostKeys {
		config.AddHostKey(key)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				_, _, _, _ = ssh.NewServerConn(conn, config)
			}()
		}
	}()
	return s
}

func ecdsaSigner(t *testing.T, curve elliptic.Curve) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestScanHostKeysReadsEveryKeyAndSignsInNowhere(t *testing.T) {
	ed := newKey(t)
	ec := ecdsaSigner(t, elliptic.P256())
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	server := startKeyscanServer(t, ed, ec, rs)
	keys, err := ScanHostKeys(t.Context(), "127.0.0.1", server.addr.Port)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, key := range keys {
		got = append(got, authorized(key))
	}
	want := []string{authorized(ed.PublicKey()), authorized(ec.PublicKey()), authorized(rs.PublicKey())}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("scanned %q, want %q", got, want)
	}
	if n := server.auths.Load(); n != 0 {
		t.Fatalf("the scan asked the server for %d sign-ins; it must send none", n)
	}
}

func TestScanHostKeysReportsAnUnreachableServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	if _, err := ScanHostKeys(t.Context(), "127.0.0.1", port); err == nil || !strings.Contains(err.Error(), "could not read the host keys of 127.0.0.1:") {
		t.Fatalf("scan of a closed port = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ScanHostKeys(ctx, "127.0.0.1", port); err == nil {
		t.Fatal("a cancelled scan succeeded")
	}
}

func TestKnownHostsStates(t *testing.T) {
	known, differs, otherType, revoked, fresh := newKey(t), newKey(t), ecdsaSigner(t, elliptic.P256()), newKey(t), newKey(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "known_hosts")
	hashed := knownhosts.HashHostname("hashed.example.com")
	lines := []string{
		knownhosts.Line([]string{"github.com"}, known.PublicKey()),
		knownhosts.Line([]string{"[deploy.example.com]:2222"}, differs.PublicKey()),
		hashed + " " + authorized(known.PublicKey()),
		"@revoked * " + authorized(revoked.PublicKey()),
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := OpenKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		host  string
		port  int
		key   ssh.PublicKey
		state KnownState
	}{
		"match":             {"github.com", 22, known.PublicKey(), KnownMatch},
		"hashed match":      {"hashed.example.com", 22, known.PublicKey(), KnownMatch},
		"first use":         {"new.example.com", 22, fresh.PublicKey(), KnownFirstUse},
		"other port is new": {"github.com", 2222, fresh.PublicKey(), KnownFirstUse},
		"different":         {"deploy.example.com", 2222, fresh.PublicKey(), KnownDifferent},
		"other type":        {"github.com", 22, otherType.PublicKey(), KnownOtherType},
		"revoked":           {"new.example.com", 22, revoked.PublicKey(), KnownRevoked},
	} {
		got := k.Check(tc.host, tc.port, tc.key)
		if got.State != tc.state {
			t.Errorf("%s: state %d, want %d", name, got.State, tc.state)
		}
		if tc.state == KnownDifferent && (got.Want != fp(differs.PublicKey()) || got.Line != 2) {
			t.Errorf("%s: names %s line %d, want the known key and its line", name, got.Want, got.Line)
		}
	}
	missing, err := OpenKnownHosts(filepath.Join(dir, "absent"))
	if err != nil || missing.Check("github.com", 22, known.PublicKey()).State != KnownFirstUse {
		t.Fatalf("a missing known_hosts = %v; want every host new", err)
	}
}

func TestDistinctKeysFoldsCertificatesIntoTheirKey(t *testing.T) {
	user, other := newKey(t), newKey(t)
	authority := newKey(t)
	cert := &ssh.Certificate{Key: user.PublicKey(), CertType: ssh.UserCert, ValidPrincipals: []string{"me"}, ValidBefore: ssh.CertTimeInfinity}
	if err := cert.SignCert(rand.Reader, authority); err != nil {
		t.Fatal(err)
	}
	keyring := agent.NewKeyring()
	for _, added := range []agent.AddedKey{
		{PrivateKey: user.priv, Certificate: cert, Comment: "cert"},
		{PrivateKey: user.priv, Comment: "laptop"},
		{PrivateKey: other.priv, Comment: "work\x1b[31m"},
	} {
		if err := keyring.Add(added); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := keyring.List()
	if err != nil {
		t.Fatal(err)
	}
	keys := DistinctKeys(listed)
	if len(keys) != 2 {
		t.Fatalf("keys = %+v; want the certificate folded into its key", keys)
	}
	for _, key := range keys {
		if key.Type != "ED25519" || strings.ContainsRune(key.Comment, '\x1b') {
			t.Errorf("key %+v: want type ED25519 and a sanitized comment", key)
		}
	}
	if !slices.ContainsFunc(keys, func(k AgentKey) bool { return k.Fingerprint == fp(user.PublicKey()) }) {
		t.Fatalf("keys = %+v; want the certified key's fingerprint", keys)
	}
}

func TestKeyTypeNames(t *testing.T) {
	for algorithm, want := range map[string]string{
		ssh.KeyAlgoED25519: "ED25519", ssh.KeyAlgoSKED25519: "ED25519-SK", ssh.KeyAlgoSKECDSA256: "ECDSA-SK",
		ssh.KeyAlgoECDSA256: "ECDSA", ssh.KeyAlgoECDSA521: "ECDSA", ssh.KeyAlgoRSA: "RSA",
	} {
		if got := KeyTypeName(algorithm); got != want {
			t.Errorf("KeyTypeName(%s) = %s, want %s", algorithm, got, want)
		}
	}
}

func TestAgentKeysWithoutAnAgent(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	if _, err := AgentKeys(); err != ErrNoAgent {
		t.Fatalf("AgentKeys without SSH_AUTH_SOCK = %v, want ErrNoAgent", err)
	}
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "absent.sock"))
	if _, err := AgentKeys(); err == nil {
		t.Fatal("AgentKeys reached an agent that does not exist")
	}
}

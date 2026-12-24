package sshagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// What `coop approve` reads on the host: the person's agent keys, to choose the client key a
// box.ssh host uses, and a server's host keys, to pin them. Only SignIn signs anything.

// AgentKey is one key the person's agent holds, as ssh-add -l shows it.
type AgentKey struct {
	Fingerprint string // SHA256:…; a certificate's certified key's
	Type        string // ED25519, RSA, ECDSA, ED25519-SK, ECDSA-SK
	Comment     string
}

// ErrNoAgent is SSH_AUTH_SOCK not being set: there is no agent to ask.
var ErrNoAgent = errors.New("SSH_AUTH_SOCK is not set")

// AgentKeys lists the keys of the agent at SSH_AUTH_SOCK. A certificate counts as the key it
// certifies, so a key and its certificate are one key. ErrNoAgent means no agent is set.
func AgentKeys() ([]AgentKey, error) {
	path := os.Getenv("SSH_AUTH_SOCK")
	if path == "" {
		return nil, ErrNoAgent
	}
	conn, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	keys, err := agent.NewClient(conn).List()
	if err != nil {
		return nil, err
	}
	return DistinctKeys(keys), nil
}

// DistinctKeys is the agent's list with each certificate folded into the key it certifies, in the
// agent's order.
func DistinctKeys(keys []*agent.Key) []AgentKey {
	var out []AgentKey
	for _, key := range keys {
		public, err := ssh.ParsePublicKey(key.Marshal())
		if err != nil {
			continue
		}
		if cert, ok := public.(*ssh.Certificate); ok {
			public = cert.Key
		}
		fingerprint := ssh.FingerprintSHA256(public)
		if i := slices.IndexFunc(out, func(k AgentKey) bool { return k.Fingerprint == fingerprint }); i >= 0 {
			if out[i].Comment == "" {
				out[i].Comment = clean(key.Comment)
			}
			continue
		}
		out = append(out, AgentKey{Fingerprint: fingerprint, Type: KeyTypeName(public.Type()), Comment: clean(key.Comment)})
	}
	return out
}

// KeyFiles is the names of the private keys in dir whose public half beside them is no key the agent
// holds. It reads only the .pub files.
func KeyFiles(dir string, held []AgentKey) []string {
	var out []string
	names, _ := filepath.Glob(filepath.Join(dir, "*.pub"))
	for _, name := range names {
		private := strings.TrimSuffix(name, ".pub")
		if info, err := os.Stat(private); err != nil || !info.Mode().IsRegular() {
			continue
		}
		file, err := os.Open(name)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(file, 16<<10))
		file.Close()
		public, _, _, _, parseErr := ssh.ParseAuthorizedKey(data)
		if err != nil || parseErr != nil {
			continue
		}
		if _, isCert := public.(*ssh.Certificate); isCert {
			continue
		}
		fingerprint := ssh.FingerprintSHA256(public)
		if !slices.ContainsFunc(held, func(k AgentKey) bool { return k.Fingerprint == fingerprint }) {
			out = append(out, filepath.Base(private))
		}
	}
	return out
}

// KeyTypeName is a key type in the words ssh-add -l prints, such as ED25519 or ECDSA-SK.
func KeyTypeName(algorithm string) string {
	switch {
	case algorithm == ssh.KeyAlgoED25519:
		return "ED25519"
	case algorithm == ssh.KeyAlgoSKED25519:
		return "ED25519-SK"
	case algorithm == ssh.KeyAlgoSKECDSA256:
		return "ECDSA-SK"
	case strings.HasPrefix(algorithm, "ecdsa-sha2-"):
		return "ECDSA"
	case algorithm == ssh.KeyAlgoRSA:
		return "RSA"
	default:
		return strings.ToUpper(clean(algorithm))
	}
}

const signInTimeout = 30 * time.Second // a key in hardware waits for a touch

// SignIn signs in to a server once, as user with the agent's key of this fingerprint, and leaves: the
// app's test of an approved server. It accepts only the pinned host keys and runs nothing there.
func SignIn(ctx context.Context, host string, port int, user, fingerprint string, pinned []ssh.PublicKey) error {
	path := os.Getenv("SSH_AUTH_SOCK")
	if path == "" {
		return ErrNoAgent
	}
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	var dialer net.Dialer
	upstream, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return errors.New("co:op could not reach your SSH agent")
	}
	defer upstream.Close()
	defer context.AfterFunc(ctx, func() { upstream.Close() })()
	signers, err := agent.NewClient(upstream).Signers()
	if err != nil {
		return errors.New("your SSH agent did not list its keys")
	}
	signers = slices.DeleteFunc(signers, func(s ssh.Signer) bool {
		public := s.PublicKey()
		if parsed, err := ssh.ParsePublicKey(public.Marshal()); err == nil {
			public = parsed // the agent's own type does not say it is a certificate
		}
		if cert, ok := public.(*ssh.Certificate); ok {
			public = cert.Key
		}
		return ssh.FingerprintSHA256(public) != fingerprint
	})
	if len(signers) == 0 {
		return errors.New("your SSH agent does not hold this key; add it with ssh-add")
	}
	var algorithms []string
	for _, key := range pinned {
		if key.Type() == ssh.KeyAlgoRSA {
			algorithms = append(algorithms, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		} else {
			algorithms = append(algorithms, key.Type())
		}
	}
	if len(algorithms) == 0 {
		return errors.New("the server showed no identity co:op can use")
	}
	address := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return errors.New("co:op could not reach the server")
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	other := false
	client, channels, requests, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signers...)}, HostKeyAlgorithms: algorithms,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			other = !slices.ContainsFunc(pinned, func(k ssh.PublicKey) bool { return string(k.Marshal()) == string(key.Marshal()) })
			if other {
				return errors.New("another host key")
			}
			return nil
		},
	})
	switch {
	case other:
		return errors.New("the server showed another identity than the one co:op expects")
	case err != nil && ctx.Err() != nil:
		return errors.New("the server did not finish the sign-in in time")
	case err != nil && strings.Contains(err.Error(), "unable to authenticate"):
		return fmt.Errorf("the server did not accept the key for %s", clean(user))
	case err != nil:
		return errors.New("the server ended the connection before the sign-in")
	}
	go ssh.DiscardRequests(requests)
	go func() {
		for channel := range channels {
			_ = channel.Reject(ssh.Prohibited, "")
		}
	}()
	return client.Close()
}

// scanAlgorithms are the host key algorithms ScanHostKeys asks for, one handshake each, like
// ssh-keyscan.
var scanAlgorithms = []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512}

// scanTimeout bounds the whole scan of one host.
const scanTimeout = 10 * time.Second

var errScanned = errors.New("host key read")

// ScanHostKeys reads a server's host keys the way ssh-keyscan does: one handshake per algorithm,
// each stopped as soon as the server has proved it holds the key, so no sign-in is ever sent. An
// algorithm the server does not offer is skipped; a server that offers none is an error.
func ScanHostKeys(ctx context.Context, host string, port int) ([]ssh.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	address := net.JoinHostPort(host, strconv.Itoa(port))
	var keys []ssh.PublicKey
	var firstErr error
	for _, algorithm := range scanAlgorithms {
		key, err := scanOne(ctx, address, algorithm)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("could not read the host keys of %s in %s: %w", address, scanTimeout, ctx.Err())
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if _, ok := key.(*ssh.Certificate); ok {
			continue // pins are plain host keys
		}
		if !slices.ContainsFunc(keys, func(k ssh.PublicKey) bool { return string(k.Marshal()) == string(key.Marshal()) }) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		if firstErr == nil {
			firstErr = errors.New("it offered no host key co:op can pin")
		}
		return nil, fmt.Errorf("could not read the host keys of %s: %w", address, firstErr)
	}
	return keys, nil
}

func scanOne(ctx context.Context, address, algorithm string) (ssh.PublicKey, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var found ssh.PublicKey
	config := &ssh.ClientConfig{
		User:              "coop-keyscan",
		HostKeyAlgorithms: []string{algorithm},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			found = key
			return errScanned
		},
	}
	_, _, _, err = ssh.NewClientConn(conn, address, config)
	if found != nil {
		return found, nil
	}
	if err == nil {
		err = errors.New("the handshake finished without a host key")
	}
	return nil, err
}

// KnownState is how a scanned host key compares with the person's own known_hosts.
type KnownState int

const (
	// KnownFirstUse: known_hosts has no key for this host.
	KnownFirstUse KnownState = iota
	// KnownMatch: known_hosts holds exactly this key for this host.
	KnownMatch
	// KnownDifferent: known_hosts holds another key of the same type for this host. Shown in red
	// and pinned only on its own explicit yes.
	KnownDifferent
	// KnownOtherType: known_hosts knows this host by keys of other types only. Never pinned: a
	// server the person already trusts is pinned by the keys they trust.
	KnownOtherType
	// KnownRevoked: known_hosts marks this key @revoked. Never pinned.
	KnownRevoked
)

// KnownHostKey is a scanned key's place in known_hosts.
type KnownHostKey struct {
	State KnownState
	// Want is the differing key's fingerprint and Line its line, for KnownDifferent.
	Want string
	Line int
	// Via is the address known_hosts knows the server by, when it is not the host name.
	Via string
}

// KnownHosts checks scanned keys against one known_hosts file. A missing file knows no host.
type KnownHosts struct {
	check ssh.HostKeyCallback
}

// OpenKnownHosts reads path; a missing file is an empty one.
func OpenKnownHosts(path string) (*KnownHosts, error) {
	check, err := knownhosts.New(path)
	if errors.Is(err, os.ErrNotExist) {
		return &KnownHosts{}, nil
	}
	if err != nil {
		return nil, err
	}
	return &KnownHosts{check: check}, nil
}

// Check compares key, read from host:port, with the file.
func (k *KnownHosts) Check(host string, port int, key ssh.PublicKey) KnownHostKey {
	if k == nil || k.check == nil {
		return KnownHostKey{State: KnownFirstUse}
	}
	address := net.JoinHostPort(host, strconv.Itoa(port))
	err := k.check(address, &net.TCPAddr{IP: net.IPv4zero, Port: port}, key)
	var keyErr *knownhosts.KeyError
	var revoked *knownhosts.RevokedError
	switch {
	case err == nil:
		return KnownHostKey{State: KnownMatch}
	case errors.As(err, &revoked):
		return KnownHostKey{State: KnownRevoked}
	case errors.As(err, &keyErr) && len(keyErr.Want) == 0:
		return KnownHostKey{State: KnownFirstUse}
	case errors.As(err, &keyErr):
		for _, want := range keyErr.Want {
			if want.Key.Type() == key.Type() {
				return KnownHostKey{State: KnownDifferent, Want: ssh.FingerprintSHA256(want.Key), Line: want.Line}
			}
		}
		return KnownHostKey{State: KnownOtherType}
	default:
		return KnownHostKey{State: KnownRevoked} // unreadable: never pinned on a general yes
	}
}

package sshagent

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// The app's test signs in as the user with the approved key alone, and only to the pinned server.
func TestSignInUsesOnlyTheApprovedKeyAndServer(t *testing.T) {
	approved, other, host, stranger := newKey(t), newKey(t), newKey(t), newKey(t)
	keyring := agent.NewKeyring()
	for _, key := range []*testKey{other, approved} {
		if err := keyring.Add(agent.AddedKey{PrivateKey: key.priv}); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.MkdirTemp("", "ssh") // a socket path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock, err := net.Listen("unix", filepath.Join(dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sock.Close() })
	go func() {
		for {
			conn, err := sock.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, conn); conn.Close() }()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock.Addr().String())
	var tried atomic.Int32
	config := &ssh.ServerConfig{PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if fp(key) != fp(approved.PublicKey()) {
			tried.Add(1)
		}
		if conn.User() != "deploy" {
			return nil, os.ErrPermission
		}
		return nil, nil
	}}
	config.AddHostKey(host)
	server, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	go func() {
		for {
			conn, err := server.Accept()
			if err != nil {
				return
			}
			go func() {
				if c, _, _, err := ssh.NewServerConn(conn, config); err == nil {
					_ = c.Wait()
				}
				conn.Close()
			}()
		}
	}()
	port := server.Addr().(*net.TCPAddr).Port
	pinned := []ssh.PublicKey{host.PublicKey()}
	key := fp(approved.PublicKey())
	if err := SignIn(t.Context(), "127.0.0.1", port, "deploy", key, pinned); err != nil {
		t.Fatal(err)
	}
	for want, try := range map[string]func() error{
		"did not accept the key": func() error { return SignIn(t.Context(), "127.0.0.1", port, "root", key, pinned) },
		"another identity": func() error {
			return SignIn(t.Context(), "127.0.0.1", port, "deploy", key, []ssh.PublicKey{stranger.PublicKey()})
		},
		"does not hold": func() error {
			return SignIn(t.Context(), "127.0.0.1", port, "deploy", fp(stranger.PublicKey()), pinned)
		},
	} {
		if err := try(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	if tried.Load() != 0 {
		t.Error("another key of the agent was offered")
	}
}

func TestKeyFilesLeavesOutHeldKeys(t *testing.T) {
	dir, held, free := t.TempDir(), newKey(t), newKey(t)
	for name, data := range map[string]string{
		"held": "x", "held.pub": string(ssh.MarshalAuthorizedKey(held.PublicKey())),
		"free": "x", "free.pub": string(ssh.MarshalAuthorizedKey(free.PublicKey())),
		"alone.pub": string(ssh.MarshalAuthorizedKey(free.PublicKey())), "bad": "x", "bad.pub": "no key",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := KeyFiles(dir, []AgentKey{{Fingerprint: fp(held.PublicKey())}}); !slices.Equal(got, []string{"free"}) {
		t.Errorf("files = %q", got)
	}
}

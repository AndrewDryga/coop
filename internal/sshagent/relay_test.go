package sshagent

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
)

// serveThroughRelay serves the proxy behind the real box relay, as a launch does: the helper on a
// unix socket, the host side handing each connection to Serve. It returns the socket's path.
func serveThroughRelay(t *testing.T, p *Proxy) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "coop-sshagent-relay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	toHelper, helperStdin := io.Pipe()
	fromHelper, helperStdout := io.Pipe()
	helperDone, hostDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(helperDone)
		_ = networkgateway.RunSSHAgentRelay(context.Background(), socket, toHelper, helperStdout)
		_ = helperStdout.Close()
	}()
	ready := make(chan struct{})
	go func() {
		defer close(hostDone)
		_ = networkgateway.ServeSSHAgentRelay(context.Background(), fromHelper, helperStdin, func() { close(ready) },
			func(ctx context.Context, conn io.ReadWriteCloser) { _ = p.Serve(ctx, conn) })
	}()
	t.Cleanup(func() { _ = helperStdin.Close(); <-helperDone; <-hostDone })
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay never reported ready")
	}
	return socket
}

// A box that opens every connection the run allows and then sends nothing loses them to the idle
// limit, through the real relay whose connections have no read deadline, and the next connection
// is served.
func TestIdleRelayConnectionsCloseAndFreeTheirSlots(t *testing.T) {
	f := newFixture(t, nil)
	f.proxy.idle = 100 * time.Millisecond
	socket := serveThroughRelay(t, f.proxy)
	dial := func() *boxConn {
		conn, err := net.DialTimeout("unix", socket, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return &boxConn{t: t, conn: conn}
	}
	var held []*boxConn
	for range maxConns {
		c := dial()
		c.list()
		held = append(held, c)
	}
	for i, c := range held {
		_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if n, err := c.conn.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("idle connection %d was not closed: %d, %v", i, n, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.proxy.mu.Lock()
		open := f.proxy.open
		f.proxy.mu.Unlock()
		if open == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connection slots stayed taken after their connections idled out", open)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if keys := dial().list(); len(keys) == 0 {
		t.Fatal("a fresh connection after the idle ones was not served")
	}
}

package box

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type gateClient struct {
	net.Conn
	stop func()
}

func requestGate(t *testing.T, ctx context.Context, g *projectGate, want byte) gateClient {
	t.Helper()
	host, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer host.Close()
		g.serve(ctx, host)
	}()
	stop := sync.OnceFunc(func() {
		client.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("gate failed to retire on EOF")
		}
	})
	t.Cleanup(stop)
	c := gateClient{client, stop}
	c.expect(t, want)
	return c
}

func (c gateClient) expect(t *testing.T, want byte) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var reply [1]byte
	if _, err := io.ReadFull(c, reply[:]); err != nil || reply[0] != want {
		t.Fatalf("slot response %q, want %c: %v", reply, want, err)
	}
}

func TestProjectGatePrefersWaitingSiblings(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "coop-cache-example")
	a, b, c := newProjectGate(cache), newProjectGate(cache), newProjectGate(cache)
	ctx := t.Context()
	first := requestGate(t, ctx, a, 'G')
	second := requestGate(t, ctx, a, 'G')
	third := requestGate(t, ctx, a, 'W')
	// Even a burst of requests only reserves one place in the queue.
	requestGate(t, ctx, a, 'B').stop()
	sibling := requestGate(t, ctx, b, 'W')
	last := requestGate(t, ctx, c, 'W')
	first.stop()
	sibling.expect(t, 'G')
	sibling.stop()
	last.expect(t, 'G')
	second.stop()
	third.expect(t, 'G')
}

func TestProjectGateCancelsQueuedAndRunningLeases(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "coop-cache-example")
	a, b := newProjectGate(cache), newProjectGate(cache)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	requestGate(t, ctx, a, 'G')
	requestGate(t, ctx, a, 'G')
	requestGate(t, t.Context(), b, 'W').stop()
	waiter := requestGate(t, t.Context(), b, 'W')
	cancel()
	waiter.expect(t, 'G')
	requestGate(t, t.Context(), b, 'G')
}

// Leave a live slot and a waiting ticket in a different controller, then
// exit with both files open. Only kernel lock release can let us proceed.
func TestProjectGateControllerExit(t *testing.T) {
	const childKey = "COOP_TEST_GATE_CACHE"
	if cache := os.Getenv(childKey); cache != "" {
		g := newProjectGate(cache)
		var active, queued gateTicket
		dir := g.base + "-queue"
		if err := g.try(t.Context(), dir, &active); err != nil || active.slot == nil {
			t.Fatalf("active: %v", err)
		}
		if err := g.try(t.Context(), dir, &queued); err != nil || queued.file == nil || queued.slot != nil {
			t.Fatalf("queued: %v", err)
		}
		fmt.Print("ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
		// Keep file descriptors live through subprocess exit.
		runtime.KeepAlive(active)
		runtime.KeepAlive(queued)
		os.Exit(0)
	}
	cache := filepath.Join(t.TempDir(), "coop-cache-example")
	g := newProjectGate(cache)
	requestGate(t, t.Context(), g, 'G')
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProjectGateControllerExit$")
	cmd.Env = append(os.Environ(), childKey+"="+cache)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var ready [5]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil || string(ready[:]) != "ready" {
		_ = in.Close()
		t.Fatalf("controller did not start: %q %v %v", ready, err, cmd.Wait())
	}
	sibling := requestGate(t, t.Context(), newProjectGate(cache), 'W')
	_ = in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	sibling.expect(t, 'G')
	sibling.stop()
	entries, err := os.ReadDir(g.base + "-queue")
	if err != nil || len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), g.launch) {
		t.Fatalf("abandoned tickets: %v %v", entries, err)
	}
}

// Exercise the mounted client with a real socket. Stream transports may
// deliver the wait and the grant together, or close before a grant arrives.
func TestAppleGateSlotQueueClient(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Apple gate client requires Node")
	}
	for _, reply := range []string{"WG", "W"} {
		t.Run(reply, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			// Loopback avoids the Unix socket path length limit under t.TempDir.
			server, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			bridge := fmt.Sprintf("{host:'127.0.0.1',port:%d}", server.Addr().(*net.TCPAddr).Port)
			script := strings.Replace(appleGateScript, "'/tmp/coop-gate.sock'", bridge, 1)
			if err := os.WriteFile(filepath.Join(dir, "gate.js"), []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			go func() {
				conn, err := server.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				if _, err := io.WriteString(conn, reply); err == nil && reply == "WG" {
					_, _ = io.Copy(io.Discard, conn)
				}
			}()
			file := filepath.Join(dir, "gate.js")
			cmd := exec.CommandContext(ctx, node, file, node, file, "sh", "-c", `test "$COOP_GATE_SLOT_HELD" = 1 && touch "$1" && exit 17`, "sh", filepath.Join(dir, "ran"))
			cmd.Env = append(os.Environ(), "COOP_GATE_SLOT_HELD=")
			out, err := cmd.CombinedOutput()
			_, ran := os.Stat(filepath.Join(dir, "ran"))
			if reply == "WG" {
				if endedWith(err) != 17 || ran != nil || !strings.Contains(string(out), "Got a gate slot") {
					t.Fatalf("nested gate: %v, marker %v: %s", err, ran, out)
				}
			} else if endedWith(err) != 1 || !os.IsNotExist(ran) || !strings.Contains(string(out), "did not start") {
				t.Fatalf("interrupted wait: %v, marker %v: %s", err, ran, out)
			}
		})
	}
}

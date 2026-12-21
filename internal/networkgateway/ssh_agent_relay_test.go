package networkgateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func relayFrame(conn uint32, op byte, length uint32, payload []byte) []byte {
	frame := binary.BigEndian.AppendUint32(nil, conn)
	frame = append(frame, op)
	frame = binary.BigEndian.AppendUint32(frame, length)
	return append(frame, payload...)
}

// countingReader records how many bytes the codec consumed, so a test can tell a bound checked
// before the payload from one checked after reading it.
type countingReader struct {
	r    io.Reader
	read int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += n
	return n, err
}

func TestSSHRelayFrameCodec(t *testing.T) {
	var buf bytes.Buffer
	full := bytes.Repeat([]byte{7}, maxSSHRelayPayload)
	for _, f := range []sshRelayFrame{{0, sshRelayReady, nil}, {3, sshRelayOpen, nil}, {3, sshRelayData, []byte("x")}, {3, sshRelayData, full}, {3, sshRelayClose, nil}} {
		if err := writeSSHRelayFrame(&buf, f.conn, f.op, f.payload); err != nil {
			t.Fatal(err)
		}
		got, err := readSSHRelayFrame(&buf)
		if err != nil || got.conn != f.conn || got.op != f.op || !bytes.Equal(got.payload, f.payload) {
			t.Fatalf("round trip of %d/%d (%d bytes) = %v, %v", f.conn, f.op, len(f.payload), got, err)
		}
	}
	if err := writeSSHRelayFrame(&buf, 1, sshRelayData, make([]byte, maxSSHRelayPayload+1)); !errors.Is(err, errSSHRelayFrame) || buf.Len() != 0 {
		t.Fatalf("an oversized write = %v, %d bytes written", err, buf.Len())
	}
	if _, err := readSSHRelayFrame(bytes.NewReader(nil)); !errors.Is(err, io.EOF) {
		t.Fatalf("an empty stream = %v, want io.EOF", err)
	}

	for name, raw := range map[string][]byte{
		"oversized payload":  relayFrame(1, sshRelayData, maxSSHRelayPayload+1, make([]byte, maxSSHRelayPayload+1)),
		"huge payload":       relayFrame(1, sshRelayData, ^uint32(0), nil),
		"unknown op":         relayFrame(1, 4, 0, nil),
		"ready on a conn":    relayFrame(1, sshRelayReady, 0, nil),
		"ready with payload": relayFrame(0, sshRelayReady, 1, []byte("x")),
		"data on conn 0":     relayFrame(0, sshRelayData, 1, []byte("x")),
		"empty data":         relayFrame(1, sshRelayData, 0, nil),
		"open on conn 0":     relayFrame(0, sshRelayOpen, 0, nil),
		"open with payload":  relayFrame(1, sshRelayOpen, 1, []byte("x")),
		"close with payload": relayFrame(1, sshRelayClose, 1, []byte("x")),
	} {
		reader := &countingReader{r: bytes.NewReader(raw)}
		if _, err := readSSHRelayFrame(reader); !errors.Is(err, errSSHRelayFrame) {
			t.Errorf("%s: err = %v, want a frame error", name, err)
		}
		if reader.read > sshRelayHeaderSize {
			t.Errorf("%s: read %d bytes past the header before refusing", name, reader.read-sshRelayHeaderSize)
		}
	}
	for name, raw := range map[string][]byte{
		"short header":  relayFrame(1, sshRelayData, 4, nil)[:5],
		"short payload": relayFrame(1, sshRelayData, 4, []byte("ab")),
	} {
		if _, err := readSSHRelayFrame(bytes.NewReader(raw)); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s: err = %v, want io.ErrUnexpectedEOF", name, err)
		}
	}
}

// relayPair runs both ends in process: the helper on a real unix socket, the host serving each
// connection with handle. Closing the returned stdin is coop going away.
type relayPair struct {
	socket      string
	helperStdin *io.PipeWriter
	helperDone  chan error
	hostDone    chan error
}

func startRelayPair(t *testing.T, handle func(context.Context, io.ReadWriteCloser)) *relayPair {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "coop-sshrelay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p := &relayPair{socket: filepath.Join(dir, "agent.sock"), helperDone: make(chan error, 1), hostDone: make(chan error, 1)}
	toHelper, helperStdin := io.Pipe()
	fromHelper, helperStdout := io.Pipe()
	p.helperStdin = helperStdin
	go func() {
		err := RunSSHAgentRelay(t.Context(), p.socket, toHelper, helperStdout)
		_ = helperStdout.Close()
		p.helperDone <- err
	}()
	ready := make(chan struct{})
	go func() {
		p.hostDone <- ServeSSHAgentRelay(context.Background(), fromHelper, helperStdin, func() { close(ready) }, handle)
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the helper never reported ready")
	}
	t.Cleanup(func() { _ = helperStdin.Close() })
	return p
}

func (p *relayPair) dial(t *testing.T) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("unix", p.socket, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	return conn
}

func echo(_ context.Context, rw io.ReadWriteCloser) { _, _ = io.Copy(rw, rw) }

// A message far larger than one frame crosses intact both ways, on two connections at once: the
// bound is per frame, never per connection.
func TestSSHRelayCarriesEachConnectionsBytesBothWays(t *testing.T) {
	p := startRelayPair(t, echo)
	info, err := os.Stat(p.socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o666 {
		t.Fatalf("socket = %v, %v; want a 0666 socket", info, err)
	}
	a, b := p.dial(t), p.dial(t)
	big := bytes.Repeat([]byte("0123456789abcdef"), 20<<10) // 320 KiB, five frames at least
	errs := make(chan error, 2)
	go func() { _, err := a.Write(big); errs <- err }()
	go func() { _, err := b.Write([]byte("short")); errs <- err }()
	got := make([]byte, 5)
	if _, err := io.ReadFull(b, got); err != nil || string(got) != "short" {
		t.Fatalf("b read %q, %v", got, err)
	}
	gotBig := make([]byte, len(big))
	if _, err := io.ReadFull(a, gotBig); err != nil || !bytes.Equal(gotBig, big) {
		t.Fatalf("a's echo differs (%v)", err)
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

// When coop goes away (EOF on the helper's stdin) every connection closes, the socket is removed,
// and both ends return cleanly.
func TestSSHRelayEndsEveryConnectionAndTheSocketOnEOF(t *testing.T) {
	p := startRelayPair(t, echo)
	conns := []net.Conn{p.dial(t), p.dial(t)}
	for _, c := range conns {
		if _, err := c.Write([]byte("hi")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, make([]byte, 2)); err != nil {
			t.Fatal(err)
		}
	}
	_ = p.helperStdin.Close()
	for _, done := range []chan error{p.helperDone, p.hostDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("an end returned %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("an end did not return after EOF")
		}
	}
	for _, c := range conns {
		if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil {
			t.Fatalf("a client still reads after the relay ended: %d, %v", n, err)
		}
	}
	if _, err := os.Lstat(p.socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket outlived the relay: %v", err)
	}
	if _, err := net.DialTimeout("unix", p.socket, time.Second); err == nil {
		t.Fatal("the socket still accepts after the relay ended")
	}
}

// A handler that hangs up closes its client; a client that hangs up ends its handler.
func TestSSHRelayCloseTravelsBothWays(t *testing.T) {
	ended := make(chan struct{}, 1)
	p := startRelayPair(t, func(_ context.Context, rw io.ReadWriteCloser) {
		line := make([]byte, 4)
		if _, err := io.ReadFull(rw, line); err != nil {
			ended <- struct{}{}
			return
		}
		if string(line) == "quit" {
			_ = rw.Close()
			return
		}
		_, _ = io.Copy(io.Discard, rw)
		ended <- struct{}{}
	})
	hungUp := p.dial(t)
	if _, err := hungUp.Write([]byte("quit")); err != nil {
		t.Fatal(err)
	}
	if n, err := hungUp.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("the client was not hung up on: %d, %v", n, err)
	}
	leaving := p.dial(t)
	if _, err := leaving.Write([]byte("stay")); err != nil {
		t.Fatal(err)
	}
	_ = leaving.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not see its client leave")
	}
}

// At most 16 connections are open at once; the next is closed at accept, and a slot frees when one
// closes.
func TestSSHRelayCapsOpenConnections(t *testing.T) {
	p := startRelayPair(t, echo)
	var open []net.Conn
	for range maxSSHRelayConns {
		c := p.dial(t)
		if _, err := c.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		open = append(open, c)
	}
	over := p.dial(t)
	_, _ = over.Write([]byte("x"))
	if n, err := over.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatalf("connection %d was served: %d, %v", maxSSHRelayConns+1, n, err)
	}
	_ = open[0].Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("unix", p.socket, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Write([]byte("y"))
		n, _ := c.Read(make([]byte, 1))
		_ = c.Close()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a freed slot was never reused")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The helper's own cap holds whatever the host does: it never opens a 17th connection at once.
func TestSSHRelayHelperCapsConnectionsOnItsOwn(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "coop-sshrelay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	toHelper, helperStdin := io.Pipe()
	fromHelper, helperStdout := io.Pipe()
	t.Cleanup(func() { _ = helperStdin.Close() })
	go func() {
		_ = RunSSHAgentRelay(t.Context(), socket, toHelper, helperStdout)
		_ = helperStdout.Close()
	}()
	opens := make(chan uint32, 2*maxSSHRelayConns)
	go func() {
		for {
			f, err := readSSHRelayFrame(fromHelper)
			if err != nil {
				return
			}
			if f.op == sshRelayOpen {
				opens <- f.conn
			}
		}
	}()
	dial := func() net.Conn {
		t.Helper()
		var conn net.Conn
		deadline := time.Now().Add(5 * time.Second)
		for conn == nil {
			if conn, err = net.DialTimeout("unix", socket, time.Second); err != nil && time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	for range maxSSHRelayConns {
		dial()
		<-opens
	}
	over := dial()
	_ = over.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := over.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("connection %d was not closed at accept: %d, %v", maxSSHRelayConns+1, n, err)
	}
	select {
	case id := <-opens:
		t.Fatalf("the helper opened connection %d past its cap", id)
	case <-time.After(100 * time.Millisecond):
	}
}

// The host end refuses a broken helper stream rather than guessing: bytes before ready, an id it
// never saw opened, a reused id, an oversized frame. Each ends the relay with an error.
func TestSSHRelayHostRefusesABrokenHelperStream(t *testing.T) {
	ready := relayFrame(0, sshRelayReady, 0, nil)
	open1 := relayFrame(1, sshRelayOpen, 0, nil)
	for name, stream := range map[string][]byte{
		"open before ready":    open1,
		"data before ready":    relayFrame(1, sshRelayData, 1, []byte("x")),
		"data on unopened id":  append(slicesConcat(ready, open1), relayFrame(2, sshRelayData, 1, []byte("x"))...),
		"close on unopened id": append(slicesConcat(ready), relayFrame(5, sshRelayClose, 0, nil)...),
		"reused id":            slicesConcat(ready, open1, relayFrame(1, sshRelayClose, 0, nil), open1),
		"oversized frame":      slicesConcat(ready, open1, relayFrame(1, sshRelayData, maxSSHRelayPayload+1, make([]byte, maxSSHRelayPayload+1))),
		"cut off mid-frame":    slicesConcat(ready, open1, relayFrame(1, sshRelayData, 4, []byte("ab"))),
	} {
		t.Run(name, func(t *testing.T) {
			err := ServeSSHAgentRelay(t.Context(), bytes.NewReader(stream), io.Discard, nil, func(_ context.Context, rw io.ReadWriteCloser) {
				_, _ = io.Copy(io.Discard, rw)
			})
			if err == nil {
				t.Fatal("a broken stream was accepted")
			}
		})
	}
}

func slicesConcat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// The host serves no more than 16 connections at once even if the helper opens more, and tells the
// helper to close the extra one.
func TestSSHRelayHostCapsConnections(t *testing.T) {
	stream := relayFrame(0, sshRelayReady, 0, nil)
	for id := uint32(1); id <= maxSSHRelayConns+1; id++ {
		stream = append(stream, relayFrame(id, sshRelayOpen, 0, nil)...)
	}
	from, feed := io.Pipe()
	var to syncBuffer
	served := make(chan uint32, maxSSHRelayConns+1)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- ServeSSHAgentRelay(t.Context(), from, &to, nil, func(_ context.Context, rw io.ReadWriteCloser) {
			served <- rw.(*sshRelayConn).id
			<-release
		})
	}()
	if _, err := feed.Write(stream); err != nil {
		t.Fatal(err)
	}
	for range maxSSHRelayConns {
		<-served
	}
	deadline := time.Now().Add(5 * time.Second)
	for !bytes.Equal(to.Bytes(), relayFrame(maxSSHRelayConns+1, sshRelayClose, 0, nil)) {
		if time.Now().After(deadline) {
			t.Fatalf("the extra connection was not refused; host wrote %x", to.Bytes())
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case id := <-served:
		t.Fatalf("connection %d was served past the cap", id)
	default:
	}
	close(release)
	_ = feed.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The helper never takes an open or a ready from the host: either ends the relay.
func TestSSHRelayHelperRefusesHostOpens(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "coop-sshrelay-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, op := range []byte{sshRelayOpen, sshRelayReady} {
		conn := uint32(1)
		if op == sshRelayReady {
			conn = 0
		}
		err := RunSSHAgentRelay(t.Context(), filepath.Join(dir, "agent.sock"), bytes.NewReader(relayFrame(conn, op, 0, nil)), io.Discard)
		if err == nil {
			t.Fatalf("op %d from the host was accepted", op)
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

// A client that stops reading is hung up on once its backlog passes the bound, without holding
// the other connections meanwhile.
func TestSSHRelayHangsUpOnAClientThatStopsReading(t *testing.T) {
	p := startRelayPair(t, echo)
	stalled := p.dial(t)
	_ = stalled.SetDeadline(time.Now().Add(20 * time.Second))
	wrote := make(chan error, 1)
	go func() {
		_, err := stalled.Write(make([]byte, 3*maxSSHRelayBacklog))
		wrote <- err
	}()
	live := p.dial(t)
	if _, err := live.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(live, got); err != nil || string(got) != "ping" {
		t.Fatalf("a live connection waited on a stalled one: %q, %v", got, err)
	}
	select {
	case err := <-wrote:
		if err == nil {
			t.Fatal("the stalled client's whole write went through without its reading a byte")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the stalled client was never hung up on")
	}
}

// On the host, a handler busy with one request (a sign waiting on a question) holds neither the
// other connections nor more than the bound of its own client's bytes.
func TestSSHRelayHostDoesNotWaitOnABusyHandler(t *testing.T) {
	from, feed := io.Pipe()
	var to syncBuffer
	busy := make(chan struct{})
	t.Cleanup(func() { close(busy) })
	go func() {
		_ = ServeSSHAgentRelay(t.Context(), from, &to, nil, func(_ context.Context, rw io.ReadWriteCloser) {
			if rw.(*sshRelayConn).id == 1 {
				<-busy
				return
			}
			echo(context.Background(), rw)
		})
	}()
	write := func(b []byte) {
		t.Helper()
		if _, err := feed.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	write(slicesConcat(relayFrame(0, sshRelayReady, 0, nil), relayFrame(1, sshRelayOpen, 0, nil)))
	chunk := make([]byte, maxSSHRelayPayload)
	for range maxSSHRelayBacklog / maxSSHRelayPayload {
		write(relayFrame(1, sshRelayData, maxSSHRelayPayload, chunk))
	}
	write(slicesConcat(relayFrame(2, sshRelayOpen, 0, nil), relayFrame(2, sshRelayData, 2, []byte("hi"))))
	waitForBytes(t, &to, relayFrame(2, sshRelayData, 2, []byte("hi")))
	if bytes.Contains(to.Bytes(), relayFrame(1, sshRelayClose, 0, nil)) {
		t.Fatal("the busy connection was hung up on within its bound")
	}
	// One more byte for the busy connection passes its bound: the host hangs up on it.
	write(relayFrame(1, sshRelayData, 1, []byte("x")))
	waitForBytes(t, &to, relayFrame(1, sshRelayClose, 0, nil))
	_ = feed.Close()
}

func waitForBytes(t *testing.T, b *syncBuffer, want []byte) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !bytes.Contains(b.Bytes(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("the host never wrote %x; it wrote %x", want, b.Bytes())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A model request is often larger than the relay's backlog, and its reader may start late. The
// inference relay waits for the reader both ways, so nothing is cut off; the SSH agent relay
// would have hung up on this connection.
func TestLocalInferenceRelayWaitsForASlowReader(t *testing.T) {
	const size = 6 << 20 // six times the backlog
	body := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	dir, err := os.MkdirTemp("/tmp", "coop-infrelay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "relay.sock")
	toHelper, helperStdin := io.Pipe()
	fromHelper, helperStdout := io.Pipe()
	t.Cleanup(func() { _ = helperStdin.Close() })
	go func() {
		_ = runRelay(t.Context(), socket, toHelper, helperStdout, true, "local_inference_socket_unavailable", "local_inference_relay_closed")
		_ = helperStdout.Close()
	}()
	ready := make(chan struct{})
	handled := make(chan error, 1)
	go func() {
		_ = ServeLocalInferenceRelay(context.Background(), fromHelper, helperStdin, func() { close(ready) }, func(_ context.Context, rw io.ReadWriteCloser) {
			time.Sleep(200 * time.Millisecond) // the whole request is waiting by now
			got := make([]byte, size)
			if _, err := io.ReadFull(rw, got); err != nil || !bytes.Equal(got, body) {
				handled <- fmt.Errorf("the request did not arrive whole: %v", err)
				return
			}
			handled <- nil
			_, _ = rw.Write(body) // waits for the client, which reads late
		})
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the helper never reported ready")
	}
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := conn.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := <-handled; err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the answer waits in the helper for this reader
	got := make([]byte, size)
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("the answer did not arrive whole: %v", err)
	}
}

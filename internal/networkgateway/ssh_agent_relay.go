package networkgateway

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// The SSH agent relay carries a box's agent connections to coop on the host. A socket made on the
// host does not work when bind-mounted into a box on a VM-backed runtime, so a helper container
// owns the listener on a run-private volume the box mounts read-only, and passes each
// connection's bytes over its stdio. It never reads them: the host's agent proxy decides
// everything. The helper has no network, no capabilities and no other mount.
const (
	SSHAgentSocketDir  = "/coop/ssh"
	SSHAgentSocketPath = SSHAgentSocketDir + "/agent.sock"

	maxSSHRelayPayload = 64 << 10 // one frame; a connection's total is never bounded
	maxSSHRelayConns   = 16       // open at once; more are closed at accept
	sshRelayHeaderSize = 9        // uint32 connection, uint8 op, uint32 length

	// maxSSHRelayBacklog bounds the bytes held for one connection that its reader has not taken
	// yet: four of the largest agent messages. Each connection has its own, so one that stops
	// reading never holds the others; past the bound it is closed.
	maxSSHRelayBacklog = 1 << 20
)

// Frame operations, both ways: uint32 connection, uint8 op, uint32 length, payload.
const (
	sshRelayReady byte = iota // helper → host, connection 0: the socket is listening
	sshRelayOpen              // helper → host: a new connection, ids strictly increasing
	sshRelayData              // both ways: 1..64 KiB of the connection's bytes
	sshRelayClose             // both ways: the connection is done
)

var errSSHRelayFrame = errors.New("ssh agent relay: invalid frame")

type sshRelayFrame struct {
	conn    uint32
	op      byte
	payload []byte
}

// writeSSHRelayFrame writes one frame in a single call, so frames from concurrent writers sharing
// a lock never interleave.
func writeSSHRelayFrame(w io.Writer, conn uint32, op byte, payload []byte) error {
	if len(payload) > maxSSHRelayPayload {
		return errSSHRelayFrame
	}
	frame := make([]byte, sshRelayHeaderSize, sshRelayHeaderSize+len(payload))
	binary.BigEndian.PutUint32(frame[0:4], conn)
	frame[4] = op
	binary.BigEndian.PutUint32(frame[5:9], uint32(len(payload)))
	_, err := w.Write(append(frame, payload...))
	return err
}

// readSSHRelayFrame reads and checks one frame. io.EOF means the stream ended cleanly between
// frames; anything malformed is errSSHRelayFrame and ends the relay. The length is checked before
// a payload byte is read, so a bad frame costs no memory.
func readSSHRelayFrame(r io.Reader) (sshRelayFrame, error) {
	var header [sshRelayHeaderSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return sshRelayFrame{}, err
	}
	f := sshRelayFrame{conn: binary.BigEndian.Uint32(header[0:4]), op: header[4]}
	n := binary.BigEndian.Uint32(header[5:9])
	switch {
	case n > maxSSHRelayPayload,
		f.op > sshRelayClose,
		f.op == sshRelayReady && (f.conn != 0 || n != 0),
		f.op == sshRelayData && (f.conn == 0 || n == 0),
		(f.op == sshRelayOpen || f.op == sshRelayClose) && (f.conn == 0 || n != 0):
		return sshRelayFrame{}, errSSHRelayFrame
	}
	if n > 0 {
		f.payload = make([]byte, n)
		if _, err := io.ReadFull(r, f.payload); err != nil {
			return sshRelayFrame{}, io.ErrUnexpectedEOF
		}
	}
	return f, nil
}

// relayBuffer holds one connection's bytes in one direction until its single reader takes them,
// so the shared stream never waits on one slow connection.
//
// The inference relay's buffers wait instead: a model request is often larger than the backlog,
// and its reader is a server on this computer, so a full buffer holds the shared stream until the
// reader takes some. Its few connections all go to that one server, so they wait together anyway.
type relayBuffer struct {
	mu     sync.Mutex
	wake   chan struct{} // the reader's signal; it rechecks the state after each
	space  chan struct{} // the pusher's signal when it waits for room; nil when it never waits
	data   []byte
	eof    bool // nothing more will be pushed
	closed bool // the reader is gone
}

func newRelayBuffer(wait bool) *relayBuffer {
	b := &relayBuffer{wake: make(chan struct{}, 1)}
	if wait {
		b.space = make(chan struct{}, 1)
	}
	return b
}

// room tells a waiting pusher to look again.
func (b *relayBuffer) room() {
	select {
	case b.space <- struct{}{}:
	default:
	}
}

func (b *relayBuffer) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// push adds p, or reports false when the reader is gone, the writer has ended, or the backlog
// would pass its bound. A buffer that waits blocks at the bound until its reader takes some or
// goes away.
func (b *relayBuffer) push(p []byte) bool {
	for {
		b.mu.Lock()
		gone := b.closed || b.eof
		fits := len(b.data)+len(p) <= maxSSHRelayBacklog
		if !gone && fits {
			b.data = append(b.data, p...)
		}
		b.mu.Unlock()
		b.signal()
		if gone || fits || b.space == nil {
			return !gone && fits
		}
		<-b.space
	}
}

func (b *relayBuffer) Read(p []byte) (int, error) {
	for {
		b.mu.Lock()
		switch {
		case b.closed:
			b.mu.Unlock()
			return 0, io.ErrClosedPipe
		case len(b.data) > 0:
			n := copy(p, b.data)
			if b.data = b.data[n:]; len(b.data) == 0 {
				b.data = nil
			}
			b.mu.Unlock()
			b.room()
			return n, nil
		case b.eof:
			b.mu.Unlock()
			return 0, io.EOF
		}
		b.mu.Unlock()
		<-b.wake
	}
}

// closeWrite lets the reader drain what is held, then read EOF.
func (b *relayBuffer) closeWrite() {
	b.mu.Lock()
	b.eof = true
	b.mu.Unlock()
	b.signal()
	b.room()
}

// closeRead drops what is held and fails the reader's reads.
func (b *relayBuffer) closeRead() {
	b.mu.Lock()
	b.closed, b.data = true, nil
	b.mu.Unlock()
	b.signal()
	b.room()
}

// RunSSHAgentRelay is the helper side: it listens on socketPath, reports ready, and relays every
// connection over in and out until in ends (coop closed it, or coop is gone), then closes every
// connection and removes the socket.
func RunSSHAgentRelay(ctx context.Context, socketPath string, in io.Reader, out io.Writer) error {
	return runRelay(ctx, socketPath, in, out, false, "ssh_agent_socket_unavailable", "ssh_agent_relay_closed")
}

// RunLocalInferenceRelay is the same helper on the local inference socket. Its buffers wait for
// their reader, so a request or an answer of any size crosses whole.
func RunLocalInferenceRelay(ctx context.Context, in io.Reader, out io.Writer) error {
	return runRelay(ctx, LocalInferenceSocketPath, in, out, true, "local_inference_socket_unavailable", "local_inference_relay_closed")
}

func runRelay(ctx context.Context, socketPath string, in io.Reader, out io.Writer, wait bool, noSocket, closed string) error {
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return Failure(noSocket)
	}
	defer listener.Close() // also unlinks the socket
	// The box's agent user is not the helper's; the run-private, read-only-mounted volume is the
	// boundary, not the socket's mode.
	if err := os.Chmod(socketPath, 0o666); err != nil {
		return Failure(noSocket)
	}
	h := &sshRelayHelper{out: out, wait: wait, conns: map[uint32]*relayClient{}}
	if err := h.send(0, sshRelayReady, nil); err != nil {
		return Failure(closed)
	}
	accepting := make(chan struct{})
	go func() {
		defer close(accepting)
		h.accept(listener)
	}()
	done := make(chan error, 1)
	go func() { done <- h.readHost(in) }()
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	_ = listener.Close()
	<-accepting
	h.closeAll()
	if err != nil && !errors.Is(err, io.EOF) {
		return Failure(closed)
	}
	return nil
}

type sshRelayHelper struct {
	writeMu sync.Mutex
	out     io.Writer
	wait    bool // buffers wait for their reader

	mu      sync.Mutex
	conns   map[uint32]*relayClient
	next    uint32
	closed  bool
	workers sync.WaitGroup
}

// relayClient is one box client: its socket and the host's bytes waiting for it.
type relayClient struct {
	conn    net.Conn
	pending *relayBuffer
}

func (h *sshRelayHelper) send(conn uint32, op byte, payload []byte) error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	return writeSSHRelayFrame(h.out, conn, op, payload)
}

func (h *sshRelayHelper) accept(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond) // out of descriptors: let a connection finish
			continue
		}
		h.mu.Lock()
		if h.closed || len(h.conns) >= maxSSHRelayConns || h.next == ^uint32(0) {
			h.mu.Unlock()
			_ = conn.Close()
			continue
		}
		h.next++
		id := h.next
		client := &relayClient{conn: conn, pending: newRelayBuffer(h.wait)}
		h.conns[id] = client
		h.workers.Add(2)
		h.mu.Unlock()
		// The open frame goes out before any of the client's bytes, so the host always sees a
		// connection open first; this goroutine is the only one sending opens, in id order.
		if h.send(id, sshRelayOpen, nil) != nil {
			h.hangUp(id, false)
			h.workers.Add(-2)
			continue
		}
		go h.fromClient(id, client)
		go h.toClient(id, client)
	}
}

// fromClient carries one client's bytes to the host until the client hangs up.
func (h *sshRelayHelper) fromClient(id uint32, client *relayClient) {
	defer h.workers.Done()
	buffer := make([]byte, 32<<10)
	for {
		n, err := client.conn.Read(buffer)
		if n > 0 && h.send(id, sshRelayData, buffer[:n]) != nil {
			break
		}
		if err != nil {
			break
		}
	}
	h.hangUp(id, true)
}

// toClient writes the host's bytes to one client as fast as it reads them.
func (h *sshRelayHelper) toClient(id uint32, client *relayClient) {
	defer h.workers.Done()
	buffer := make([]byte, 32<<10)
	for {
		n, err := client.pending.Read(buffer)
		if err != nil {
			if errors.Is(err, io.EOF) {
				h.hangUp(id, false) // the host closed, and the client has everything it sent
			}
			return
		}
		if _, err := client.conn.Write(buffer[:n]); err != nil {
			h.hangUp(id, true)
			return
		}
	}
}

// hangUp forgets and closes a client once; tell sends the host a close for it.
func (h *sshRelayHelper) hangUp(id uint32, tell bool) {
	h.mu.Lock()
	client, ok := h.conns[id]
	delete(h.conns, id)
	h.mu.Unlock()
	if !ok {
		return
	}
	_ = client.conn.Close()
	client.pending.closeRead()
	if tell {
		_ = h.send(id, sshRelayClose, nil)
	}
}

// readHost applies the host's frames: data to its client, close to end one. The host never opens
// a connection or reports ready, so either is a broken stream.
func (h *sshRelayHelper) readHost(in io.Reader) error {
	for {
		f, err := readSSHRelayFrame(in)
		if err != nil {
			return err
		}
		switch f.op {
		case sshRelayData:
			h.mu.Lock()
			client := h.conns[f.conn]
			h.mu.Unlock()
			if client != nil && !client.pending.push(f.payload) {
				h.hangUp(f.conn, true) // a client that stopped reading
			}
		case sshRelayClose:
			h.mu.Lock()
			client := h.conns[f.conn]
			h.mu.Unlock()
			if h.wait && client != nil {
				// An answer may still wait here for its client: it gets all of it before the close.
				client.pending.closeWrite()
			} else {
				h.hangUp(f.conn, false)
			}
		default:
			return errSSHRelayFrame
		}
	}
}

func (h *sshRelayHelper) closeAll() {
	h.mu.Lock()
	h.closed = true
	ids := make([]uint32, 0, len(h.conns))
	for id := range h.conns {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		h.hangUp(id, false)
	}
	h.workers.Wait()
}

// ServeSSHAgentRelay is the host side: it reads the helper's frames from from, writes its own to
// to, calls ready once the helper's socket listens, and serves each connection with its own handle
// call. It returns when from ends, on a broken frame, or when ctx is done; every connection is
// closed and every handle call has returned by then.
func ServeSSHAgentRelay(ctx context.Context, from io.Reader, to io.Writer, ready func(), handle func(context.Context, io.ReadWriteCloser)) error {
	return serveRelay(ctx, from, to, ready, handle, false)
}

// ServeLocalInferenceRelay is the host side of RunLocalInferenceRelay.
func ServeLocalInferenceRelay(ctx context.Context, from io.Reader, to io.Writer, ready func(), handle func(context.Context, io.ReadWriteCloser)) error {
	return serveRelay(ctx, from, to, ready, handle, true)
}

func serveRelay(ctx context.Context, from io.Reader, to io.Writer, ready func(), handle func(context.Context, io.ReadWriteCloser), wait bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &sshRelayHost{to: to, wait: wait, conns: map[uint32]*sshRelayConn{}}
	done := make(chan error, 1)
	go func() { done <- s.read(ctx, from, ready, handle) }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	cancel()
	s.closeAll()
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

type sshRelayHost struct {
	writeMu sync.Mutex
	to      io.Writer
	wait    bool // buffers wait for their reader

	mu       sync.Mutex
	conns    map[uint32]*sshRelayConn
	last     uint32 // the newest connection the helper opened
	closing  bool
	handlers sync.WaitGroup
}

func (s *sshRelayHost) send(conn uint32, op byte, payload []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return writeSSHRelayFrame(s.to, conn, op, payload)
}

func (s *sshRelayHost) read(ctx context.Context, from io.Reader, ready func(), handle func(context.Context, io.ReadWriteCloser)) error {
	isReady := false
	for {
		f, err := readSSHRelayFrame(from)
		if err != nil {
			return err
		}
		// Only a ready frame may come first, and a connection id never seen opened is a broken
		// stream: the helper numbers connections in order and never reuses one.
		if (!isReady && f.op != sshRelayReady) || (f.op != sshRelayOpen && f.conn > s.last) {
			return errSSHRelayFrame
		}
		switch f.op {
		case sshRelayReady:
			if !isReady {
				isReady = true
				if ready != nil {
					ready()
				}
			}
		case sshRelayOpen:
			if f.conn <= s.last {
				return errSSHRelayFrame
			}
			s.last = f.conn
			s.open(ctx, f.conn, handle)
		case sshRelayData:
			if c := s.conn(f.conn); c != nil && !c.in.push(f.payload) {
				_ = c.Close() // its handler stopped reading
			}
		case sshRelayClose:
			if c := s.conn(f.conn); c != nil {
				c.in.closeWrite() // the handler reads what is left, then EOF
			}
		}
	}
}

func (s *sshRelayHost) conn(id uint32) *sshRelayConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns[id]
}

func (s *sshRelayHost) open(ctx context.Context, id uint32, handle func(context.Context, io.ReadWriteCloser)) {
	s.mu.Lock()
	if s.closing || len(s.conns) >= maxSSHRelayConns {
		s.mu.Unlock()
		_ = s.send(id, sshRelayClose, nil)
		return
	}
	c := &sshRelayConn{host: s, id: id, in: newRelayBuffer(s.wait)}
	s.conns[id] = c
	s.handlers.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.handlers.Done()
		defer c.Close()
		handle(ctx, c)
	}()
}

func (s *sshRelayHost) closeAll() {
	s.mu.Lock()
	s.closing = true
	conns := make([]*sshRelayConn, 0, len(s.conns))
	for _, c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	s.handlers.Wait()
}

// sshRelayConn is one box connection as its handler sees it.
type sshRelayConn struct {
	host *sshRelayHost
	id   uint32
	in   *relayBuffer // what the box sent
	once sync.Once
}

func (c *sshRelayConn) Read(p []byte) (int, error) { return c.in.Read(p) }

func (c *sshRelayConn) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), maxSSHRelayPayload)
		if err := c.host.send(c.id, sshRelayData, p[:n]); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// Close ends the connection: the handler's reads fail, and the helper hangs up on the client —
// unless the whole relay is going down, when the helper is gone or about to be and a write it
// will never read must not hold the teardown.
func (c *sshRelayConn) Close() error {
	c.once.Do(func() {
		c.in.closeRead()
		s := c.host
		s.mu.Lock()
		delete(s.conns, c.id)
		closing := s.closing
		s.mu.Unlock()
		if !closing {
			_ = s.send(c.id, sshRelayClose, nil)
		}
	})
	return nil
}

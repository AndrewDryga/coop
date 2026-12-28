package networkgateway

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
)

const (
	MaxSocketInventory = 4096
	// MaxSocketBytes bounds the table a sample reads, one row at a time: room for the kernel's usual
	// ceiling of 262,144 TIME_WAIT rows, which a busy local test suite leaves by the ten thousand.
	MaxSocketBytes = 64 << 20
)

type SocketTuple struct{ Local, Peer netip.AddrPort }
type SocketRow struct {
	Tuple SocketTuple
	UID   uint32
	Inode uint64
	State string
}

type socketTable struct {
	reader io.Reader
	ipv6   bool
}

type inventoryTruncated struct{ omitted uint64 }

func (*inventoryTruncated) Error() string { return "socket_inventory_truncated" }

// The qualified upstream envelope is IPv4 TCP. /proc queue lengths are not
// transferred-byte counters and are deliberately absent from this model.
func readSocketInventory(b boundary) ([]SocketRow, error) {
	file, err := os.Open("/proc/net/tcp")
	if err != nil {
		return nil, Failure("socket_inventory_unavailable")
	}
	defer file.Close()
	tables := []socketTable{{reader: file}}
	v6, err := os.Open("/proc/net/tcp6")
	if err == nil {
		defer v6.Close()
		tables = append(tables, socketTable{reader: v6, ipv6: true})
	} else {
		return nil, Failure("socket_inventory_unavailable")
	}
	return parseSocketTables(tables, b)
}

func parseSocketTables(tables []socketTable, b boundary) ([]SocketRow, error) {
	var retained [3][]SocketRow
	var omitted uint64
	for _, table := range tables {
		rows, lost, err := parseSocketTable(table, b, retained)
		if err != nil {
			return nil, err
		}
		retained = rows
		omitted += lost
	}
	rows := append(retained[0], retained[1]...)
	rows = append(rows, retained[2]...)
	if omitted != 0 {
		return rows, &inventoryTruncated{omitted: omitted}
	}
	return rows, nil
}

func parseSocketTable(table socketTable, b boundary, retained [3][]SocketRow) ([3][]SocketRow, uint64, error) {
	limited := &io.LimitedReader{R: table.reader, N: MaxSocketBytes + 1}
	reader := bufio.NewReader(limited)
	// next is one whole row. A last row without its newline, or a table past the bound, was cut short.
	next := func() (string, bool, error) {
		line, err := reader.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 && limited.N > 0 {
			return "", false, nil
		}
		if err != nil {
			return "", false, Failure("socket_inventory_invalid")
		}
		return string(line), true, nil
	}
	header, _, err := next()
	if err != nil || !strings.Contains(header, "local_address") || !strings.Contains(header, "inode") {
		return retained, 0, Failure("socket_inventory_invalid")
	}
	var omitted uint64
	for {
		line, more, err := next()
		if err != nil {
			return retained, 0, err
		}
		if !more {
			return retained, omitted, nil
		}
		var fields [10]string
		count := 0
		for field := range strings.FieldsSeq(line) {
			fields[count] = field
			if count++; count == len(fields) {
				break
			}
		}
		if count < len(fields) {
			return retained, 0, Failure("socket_inventory_invalid")
		}
		local, err := procSocketAddress(fields[1], table.ipv6)
		if err != nil {
			return retained, 0, err
		}
		peer, err := procSocketAddress(fields[2], table.ipv6)
		if err != nil {
			return retained, 0, err
		}
		uid, err := strconv.ParseUint(fields[7], 10, 32)
		if err != nil {
			return retained, 0, Failure("socket_inventory_invalid")
		}
		inode, err := strconv.ParseUint(fields[9], 10, 64)
		if err != nil {
			return retained, 0, Failure("socket_inventory_invalid")
		}
		state := ""
		switch fields[3] {
		case "01":
			state = "open"
		case "02", "03", "0C":
			state = "connecting"
		case "04", "05", "08", "09", "0B":
			state = "closing"
		case "06", "07", "0A":
			continue // TIME_WAIT, CLOSED, LISTEN are not live external flows
		default:
			return retained, 0, Failure("socket_inventory_invalid")
		}
		if peer.Addr().IsLoopback() || peer.Addr().IsUnspecified() || peer.Port() == 0 {
			continue
		}
		// /proc retains a NAT-captured socket's original public peer. Exclude
		// only the fixed REDIRECT predicate; unexpected agent sockets remain
		// visible as unknown attempts, not silently attributed external flows.
		if b.captured(uint32(uid), local, peer) {
			continue
		}
		row := SocketRow{Tuple: SocketTuple{Local: local, Peer: peer}, UID: uint32(uid), Inode: inode, State: state}
		priority := 2
		if uid == 65532 {
			priority = 1
			if inode != 0 {
				priority = 0
			}
		}
		if len(retained[0])+len(retained[1])+len(retained[2]) == MaxSocketInventory {
			omitted++
			evict := len(retained) - 1
			for evict > priority && len(retained[evict]) == 0 {
				evict--
			}
			if evict <= priority {
				continue
			}
			retained[evict] = retained[evict][:len(retained[evict])-1]
		}
		retained[priority] = append(retained[priority], row)
	}
}

// boundary is everything the inventory needs to recognize a socket this
// gateway EXPECTS: the permanent denials, plus the frozen policy that says
// which raw destinations this run may dial without passing through the guard.
type boundary struct {
	agentUID            uint32
	protected           []netip.Prefix
	policy              egress.Snapshot
	serviceProxyClients []ServiceProxyClient
	// services bind approved service rules to their launch addresses (addressGrants).
	services []ServiceBinding
	// tlsPorts is the policy's TLS port set — what the capture chain redirects —
	// held here because the inventory asks about it once per row per sample.
	tlsPorts []int
	// serve and ingress are the published serve ports and the bridge gateway address host traffic
	// to them arrives from: the pair the controller's ingress rule admits.
	serve   []int
	ingress netip.Addr
	// usesProducers and usesConsumers are the uses: routes the controller admits (uses_routes.go).
	usesProducers, usesConsumers []UsesRoute
}

// captured reports a socket the boundary accounts for. An agent socket the
// gateway redirects (a granted TLS port, DNS 53) is one; so is an agent socket
// an address grant permits directly — a raw grant has no proxied leg to
// correlate, so treating it as an unattributed flow would report an allowed
// connection as an evidence gap and, mid-handshake, as a denial that never happened.
// So is a host browser's connection to a published serve port: the server's accepted socket has
// the served port as its local port and the ingress address as its peer, exactly what the
// controller admits. That is ingress the operator asked for, not an agent connection. So is a uses:
// route: the agent's connection to a producer's mapped port, or a consumer's to a mapped serve port.
// So is an approved service: its rule names the service, not an address, so the policy alone cannot
// match it, and the controller grants the address the launch bound to it.
func (b boundary) captured(uid uint32, local, peer netip.AddrPort) bool {
	if uid == b.agentUID && b.ingress.IsValid() && peer.Addr() == b.ingress && slices.Contains(b.serve, int(local.Port())) {
		return true
	}
	if uid == b.agentUID && usesCaptured(b.usesProducers, b.usesConsumers, local, peer) {
		return true
	}
	if uid == b.agentUID && peer.Addr().Is4() {
		// The run's own namespace loopback is permitted, not a protected host
		// surface: an agent's `npm test` server is its own business, and
		// reporting it as an attempt on a protected destination would be a false
		// alert about traffic that never left the box.
		if peer.Addr().IsLoopback() {
			return true
		}
		if peer.Port() == 53 || slices.Contains(b.tlsPorts, int(peer.Port())) && !protectedSocketPeer(peer.Addr(), b.protected) {
			return true
		}
		if b.policy.Address(peer.Addr(), "tcp", int(peer.Port()), 0, 0, b.protected).Allowed {
			return true
		}
		if b.serviceGranted(peer) {
			return true
		}
	}
	// The accepted guard-side leg is local even with a namespace peer IP. The
	// service proxy listens on the internal bridge instead of loopback, so its
	// accepted legs are matched to the exact prepared service addresses.
	return uid == 65532 && (local.Addr() == netip.AddrFrom4([4]byte{127, 0, 0, 1}) && (local.Port() == 15443 || local.Port() == 15353 || local.Port() == SSHProxyPort) ||
		local.Port() == ServiceProxyPort && slices.ContainsFunc(b.serviceProxyClients, func(client ServiceProxyClient) bool { return client.Address == peer.Addr() }))
}

// serviceGranted reports a TCP peer that is the bound address of an approved service rule, on one of
// that rule's ports: exactly the grant addressGrants renders, which sits before the protected drop
// because a service lives inside the runtime's protected subnets.
func (b boundary) serviceGranted(peer netip.AddrPort) bool {
	for _, binding := range b.services {
		if binding.Address != peer.Addr() {
			continue
		}
		for _, grant := range b.policy.Grants {
			rule := grant.Rule
			if grant.ID == binding.RuleID && rule.To.Service == binding.Name && rule.Protocol == "tcp" && slices.Contains(rule.Ports, int(peer.Port())) {
				return true
			}
		}
	}
	return false
}

func protectedSocketPeer(peer netip.Addr, protected []netip.Prefix) bool {
	for _, prefix := range egress.ProtectedRanges(protected) {
		if prefix.Contains(peer) {
			return true
		}
	}
	return false
}

func procAddress(text string) (netip.AddrPort, error) {
	if len(text) != 13 || text[8] != ':' {
		return netip.AddrPort{}, Failure("socket_inventory_invalid")
	}
	address, err := strconv.ParseUint(text[:8], 16, 32)
	if err != nil {
		return netip.AddrPort{}, Failure("socket_inventory_invalid")
	}
	port, err := strconv.ParseUint(text[9:], 16, 16)
	if err != nil {
		return netip.AddrPort{}, Failure("socket_inventory_invalid")
	}
	var raw [4]byte
	binary.NativeEndian.PutUint32(raw[:], uint32(address))
	return netip.AddrPortFrom(netip.AddrFrom4(raw), uint16(port)), nil
}

func procSocketAddress(text string, ipv6 bool) (netip.AddrPort, error) {
	if !ipv6 {
		return procAddress(text)
	}
	if len(text) != 37 || text[32] != ':' {
		return netip.AddrPort{}, Failure("socket_inventory_invalid")
	}
	var raw [16]byte
	for i := range 4 {
		word, err := strconv.ParseUint(text[i*8:i*8+8], 16, 32)
		if err != nil {
			return netip.AddrPort{}, Failure("socket_inventory_invalid")
		}
		binary.NativeEndian.PutUint32(raw[i*4:i*4+4], uint32(word))
	}
	port, err := strconv.ParseUint(text[33:], 16, 16)
	if err != nil {
		return netip.AddrPort{}, Failure("socket_inventory_invalid")
	}
	return netip.AddrPortFrom(netip.AddrFrom16(raw).Unmap(), uint16(port)), nil
}

type maintenanceSocket struct {
	ID             uint64
	Tuple          SocketTuple
	StartedAt      time.Time
	Sent, Received uint64
}

// releasedMaintenance is a resolver socket the registry watched close: its exact tuple, the inode
// read from its own fd when it was tracked, and the boot-clock instant it was released. The
// collector retires it like an identity a sample bound, so a connection dialed and released
// between two samples still explains its own remnant — by tuple AND inode, never by peer.
type releasedMaintenance struct {
	Tuple    SocketTuple
	Inode    uint64
	Released BootInstant
}

// maxReleasedMaintenance bounds the releases one sample hands over; the oldest, closest to expiry,
// goes first.
const maxReleasedMaintenance = 2 * MaxDNSInFlight

type maintenanceSockets struct {
	mu              sync.Mutex
	next            uint64
	active          map[uint64]*maintenanceConn
	released        []releasedMaintenance
	clock           *BootClock // the collector's; a release it cannot time explains nothing
	sent, received  atomic.Uint64
	partial         atomic.Bool
	closed          bool
	ioActive, dials int
	changed         chan struct{}
}

type maintenanceConn struct {
	net.Conn
	owner          *maintenanceSockets
	id             uint64
	tuple          SocketTuple
	inode          uint64
	started        time.Time
	sent, received atomic.Uint64
	once           sync.Once
}

// socketInode is the kernel inode behind a socket, read from its own fd — the number
// /proc/net/tcp lists for it. 0 when conn exposes no fd or the read fails.
func socketInode(conn net.Conn) uint64 {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return 0
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return 0
	}
	var inode uint64
	_ = raw.Control(func(fd uintptr) {
		var st syscall.Stat_t
		if syscall.Fstat(int(fd), &st) == nil {
			inode = uint64(st.Ino)
		}
	})
	return inode
}

func (m *maintenanceSockets) track(conn net.Conn) net.Conn {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = conn.Close()
		return conn
	}
	defer m.mu.Unlock()
	local, localOK := conn.LocalAddr().(*net.TCPAddr)
	peer, peerOK := conn.RemoteAddr().(*net.TCPAddr)
	if !localOK || !peerOK || len(m.active) >= 2*MaxDNSInFlight || m.next == ^uint64(0) {
		m.partial.Store(true)
		return conn // observation loss never cancels a legitimate query
	}
	if m.active == nil {
		m.active = make(map[uint64]*maintenanceConn)
	}
	m.next++
	localAddr, peerAddr := local.AddrPort(), peer.AddrPort()
	c := &maintenanceConn{Conn: conn, owner: m, id: m.next, tuple: SocketTuple{
		Local: netip.AddrPortFrom(localAddr.Addr().Unmap(), localAddr.Port()), Peer: netip.AddrPortFrom(peerAddr.Addr().Unmap(), peerAddr.Port())},
		inode: socketInode(conn), started: time.Now().UTC()}
	m.active[c.id] = c
	return c
}

func addAtomic(value *atomic.Uint64, n uint64, partial *atomic.Bool) {
	for {
		old := value.Load()
		next := old + n
		if n > ^uint64(0)-old {
			next = ^uint64(0)
			partial.Store(true)
		}
		if value.CompareAndSwap(old, next) {
			return
		}
	}
}

func (c *maintenanceConn) Read(p []byte) (int, error) {
	if !c.owner.beginIO() {
		return 0, net.ErrClosed
	}
	defer c.owner.endIO()
	n, err := c.Conn.Read(p)
	addAtomic(&c.received, uint64(n), &c.owner.partial)
	addAtomic(&c.owner.received, uint64(n), &c.owner.partial)
	return n, err
}
func (c *maintenanceConn) Write(p []byte) (int, error) {
	if !c.owner.beginIO() {
		return 0, net.ErrClosed
	}
	defer c.owner.endIO()
	n, err := c.Conn.Write(p)
	addAtomic(&c.sent, uint64(n), &c.owner.partial)
	addAtomic(&c.owner.sent, uint64(n), &c.owner.partial)
	return n, err
}

func (m *maintenanceSockets) signalLocked() {
	if m.changed == nil {
		m.changed = make(chan struct{}, 1)
	}
	select {
	case m.changed <- struct{}{}:
	default:
	}
}
func (m *maintenanceSockets) beginIO() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.ioActive++
	return true
}
func (m *maintenanceSockets) endIO() { m.mu.Lock(); m.ioActive--; m.signalLocked(); m.mu.Unlock() }
func (m *maintenanceSockets) beginDial() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.dials++
	return true
}
func (m *maintenanceSockets) endDial() { m.mu.Lock(); m.dials--; m.signalLocked(); m.mu.Unlock() }

func (m *maintenanceSockets) shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	connections := make([]*maintenanceConn, 0, len(m.active))
	for _, c := range m.active {
		connections = append(connections, c)
	}
	m.signalLocked()
	m.mu.Unlock()
	for _, c := range connections {
		_ = c.Close()
	}
	for {
		m.mu.Lock()
		settled := m.ioActive == 0 && m.dials == 0 && len(m.active) == 0
		changed := m.changed
		m.mu.Unlock()
		if settled {
			if m.partial.Load() {
				return Failure("maintenance_shutdown_unconfirmed")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			m.partial.Store(true)
			return Failure("maintenance_shutdown_unconfirmed")
		case <-changed:
		}
	}
}
func (c *maintenanceConn) Close() error {
	// Retire identity before releasing the kernel tuple. A concurrent scan
	// must not attribute a reused tuple to this connection after Close; only
	// the released record's exact inode can still explain its own remnant.
	c.once.Do(func() {
		c.owner.mu.Lock()
		delete(c.owner.active, c.id)
		c.owner.releaseLocked(c)
		c.owner.mu.Unlock()
	})
	return c.Conn.Close()
}

func (m *maintenanceSockets) releaseLocked(c *maintenanceConn) {
	at := m.clock.instant()
	if c.inode == 0 || !at.Valid() {
		return // an identity no fd gave, or no clock timed, explains nothing about a later socket
	}
	if len(m.released) == maxReleasedMaintenance {
		m.released = m.released[1:]
	}
	m.released = append(m.released, releasedMaintenance{Tuple: c.tuple, Inode: c.inode, Released: at})
}

// drainReleased hands the collector every release since its last sample.
func (m *maintenanceSockets) drainReleased() []releasedMaintenance {
	m.mu.Lock()
	defer m.mu.Unlock()
	released := m.released
	m.released = nil
	return released
}
func (m *maintenanceSockets) snapshot() []maintenanceSocket {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]maintenanceSocket, 0, len(m.active))
	for _, c := range m.active {
		result = append(result, maintenanceSocket{ID: c.id, Tuple: c.tuple, StartedAt: c.started, Sent: c.sent.Load(), Received: c.received.Load()})
	}
	return result
}
func (m *maintenanceSockets) stillOwned(s maintenanceSocket) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.active[s.ID]
	return c != nil && c.tuple == s.Tuple
}

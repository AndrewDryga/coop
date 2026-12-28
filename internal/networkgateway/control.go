package networkgateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	PrivateProtocolVersion = 2
	ControlTimeout         = 2 * time.Second
	HeartbeatInterval      = time.Second
	HeartbeatTimeout       = 4 * time.Second
	GuardStartTimeout      = 30 * time.Second
	maxControlBytes        = 4096
	// A counters reply carries every grant counter and refused connection, so it is bounded like
	// the kernel output it is read from rather than like a request.
	maxControlReplyBytes = MaxKernelCounterBytes
	maxControlClients    = 64
)

type controlRequest struct {
	Identity  Identity    `json:"identity"`
	Version   int         `json:"version"`
	Operation string      `json:"operation"`
	Lease     *Lease      `json:"lease,omitempty"`
	AfterBoot BootInstant `json:"after_boot,omitempty"`
}

type controlReply struct {
	Identity   Identity      `json:"identity"`
	Version    int           `json:"version"`
	Ready      bool          `json:"ready"`
	Reason     string        `json:"reason,omitempty"`
	ValidUntil BootInstant   `json:"valid_until_boot_ns,omitempty"`
	Kernel     *KernelSample `json:"kernel,omitempty"`
}

// ServeControl exposes no policy mutation, path, command or arbitrary address
// operation. The private filesystem socket and kernel UID check are independent
// of the untrusted shared network namespace. The caller owns its private parent.
func (c *Controller) ServeControl(ctx context.Context, path string) error {
	return c.serveControl(ctx, path, servicePeer)
}

func (c *Controller) serveControl(ctx context.Context, path string, authenticate func(*net.UnixConn) bool) (result error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var workers sync.WaitGroup
	// Closing admission blocks already-established forwarding too. It is a
	// one-way kernel transition, not merely expiry of new-connection leases.
	defer func() {
		cancel()
		shutdown, done := context.WithTimeout(context.Background(), ControlTimeout)
		defer done()
		if err := c.CloseAdmission(shutdown); err != nil {
			result = Failure("enforcement_shutdown_unconfirmed")
		}
		workers.Wait()
	}()
	leaseListener, err := controlListener(path)
	if err != nil {
		return err
	}
	defer leaseListener.Close()
	healthListener, err := controlListener(path + ".health")
	if err != nil {
		return err
	}
	defer healthListener.Close()
	observeListener, err := controlListener(path + ".observe")
	if err != nil {
		return err
	}
	defer observeListener.Close()
	stop := context.AfterFunc(ctx, func() { _ = leaseListener.Close(); _ = healthListener.Close(); _ = observeListener.Close() })
	defer stop()
	var heartbeatMu sync.Mutex
	deadline := c.now().Add(GuardStartTimeout)
	heartbeat := func() { heartbeatMu.Lock(); deadline = c.now().Add(HeartbeatTimeout); heartbeatMu.Unlock() }
	failed := make(chan error, 3)
	workers.Go(func() { failed <- c.controlConnections(ctx, leaseListener, "lease", authenticate, heartbeat) })
	workers.Go(func() { failed <- c.controlConnections(ctx, healthListener, "health", authenticate, heartbeat) })
	workers.Go(func() { _ = c.controlConnections(ctx, observeListener, "observe", authenticate, heartbeat) })
	workers.Go(func() { c.kernel.run(ctx, c.clock) })
	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return Failure("controller_stopped")
		case err := <-failed:
			return err
		case <-ticker.C:
			heartbeatMu.Lock()
			expired := !c.now().Before(deadline)
			heartbeatMu.Unlock()
			if expired || !c.Ready() {
				return Failure("controller_stopped")
			}
		}
	}
}

func controlListener(path string) (*net.UnixListener, error) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, Failure("controller_socket_unavailable")
	}
	if err := os.Chmod(path, 0660); err != nil {
		_ = listener.Close()
		return nil, Failure("controller_socket_unavailable")
	}
	return listener, nil
}

func (c *Controller) controlConnections(ctx context.Context, listener *net.UnixListener, endpoint string, authenticate func(*net.UnixConn) bool, heartbeat func()) error {
	// Slow frames and lease application have separate bounded resources from
	// liveness. Agent-driven connection bursts cannot masquerade as guard death.
	capacity := maxControlClients
	if endpoint != "lease" {
		capacity = 8
	}
	slots := make(chan struct{}, capacity)
	updates := make(chan struct{}, 1)
	var workers sync.WaitGroup
	defer workers.Wait()
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return Failure("controller_stopped")
			}
			return Failure("controller_socket_unavailable")
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		workers.Go(func() {
			defer func() { <-slots; _ = conn.Close() }()
			requestCtx, cancel := context.WithTimeout(ctx, ControlTimeout)
			defer cancel()
			deadline, _ := requestCtx.Deadline()
			if err := conn.SetDeadline(deadline); err != nil || !authenticate(conn) {
				return
			}
			var request controlRequest
			if err := readControl(conn, &request); err != nil {
				return
			}
			reply := controlReply{Identity: c.identity, Version: PrivateProtocolVersion, Reason: "controller_request_refused"}
			if request.Version == PrivateProtocolVersion && request.Identity.matchesPeer(c.identity) {
				switch {
				case endpoint == "health" && request.Operation == "heartbeat" && request.Lease == nil && request.AfterBoot == 0:
					if c.Ready() {
						heartbeat()
						reply.Ready, reply.Reason = true, ""
					}
				case endpoint == "health" && request.Operation == "ready" && request.Lease == nil && request.AfterBoot == 0:
					reply.Ready = c.Ready()
					if reply.Ready {
						reply.Reason = ""
					}
				case endpoint == "observe" && request.Operation == "counters" && request.Lease == nil:
					sample := c.kernel.snapshot()
					if request.AfterBoot.Valid() {
						if request.AfterBoot.After(c.now()) {
							break
						}
						sample = c.kernel.after(requestCtx, request.AfterBoot)
					}
					sample.EnforcerReady = c.Ready()
					reply.Ready, reply.Reason, reply.Kernel = true, "", &sample
				case endpoint == "lease" && (request.Operation == "lease" || request.Operation == "broker_lease" || request.Operation == "ssh_lease") && request.Lease != nil && request.AfterBoot == 0:
					select {
					case updates <- struct{}{}:
					default:
						reply.Reason = "gateway_lease_capacity"
						_ = json.NewEncoder(conn).Encode(reply)
						return
					}
					var until BootInstant
					var err error
					switch request.Operation {
					case "broker_lease":
						until, err = c.AdmitBroker(requestCtx, *request.Lease)
					case "ssh_lease":
						until, err = c.AdmitSSH(requestCtx, *request.Lease)
					default:
						until, err = c.Admit(requestCtx, *request.Lease)
					}
					<-updates // only the kernel transaction owns the slot, not reply I/O
					if err != nil {
						var reason Failure
						if errors.As(err, &reason) {
							reply.Reason = string(reason)
						}
					} else {
						reply.Ready, reply.Reason = true, ""
						reply.ValidUntil = until
					}
				}
			}
			_ = json.NewEncoder(conn).Encode(reply)
		})
	}
}

// ControllerClient uses one bounded request per filesystem-socket connection.
// There is no TCP listener, proxy environment, DNS or caller-selected URL.
type ControllerClient struct {
	Path     string
	Identity Identity
	Clock    *BootClock
	// turn queues this process's lease requests, one at a time as the controller commits them. Each
	// copy of the client shares it. Without one, a busy controller refuses and the caller asks again.
	turn chan struct{}
}

func (c ControllerClient) Admit(ctx context.Context, lease Lease) (BootInstant, error) {
	return c.lease(ctx, "lease", lease)
}

func (c ControllerClient) AdmitBroker(ctx context.Context, lease Lease) (BootInstant, error) {
	return c.lease(ctx, "broker_lease", lease)
}

func (c ControllerClient) AdmitSSH(ctx context.Context, lease Lease) (BootInstant, error) {
	return c.lease(ctx, "ssh_lease", lease)
}

func (c ControllerClient) lease(ctx context.Context, operation string, lease Lease) (BootInstant, error) {
	if c.turn != nil {
		select {
		case c.turn <- struct{}{}:
			defer func() { <-c.turn }()
		case <-ctx.Done():
			return 0, Failure("gateway_lease_capacity")
		}
	}
	return c.call(ctx, controlRequest{Version: PrivateProtocolVersion, Operation: operation, Lease: &lease})
}

func (c ControllerClient) Ready(ctx context.Context) error {
	_, err := c.call(ctx, controlRequest{Version: PrivateProtocolVersion, Operation: "ready"})
	return err
}

// Heartbeat is independent of host/Responder observation traffic. The guard
// must stop forwarding as soon as this loop returns, including controller EOF.
func (c ControllerClient) Heartbeat(ctx context.Context) error {
	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		if _, err := c.call(ctx, controlRequest{Version: PrivateProtocolVersion, Operation: "heartbeat"}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (c ControllerClient) call(ctx context.Context, request controlRequest) (BootInstant, error) {
	path := c.Path
	if request.Operation == "heartbeat" || request.Operation == "ready" {
		path += ".health"
	}
	return c.callPath(ctx, request, path)
}

func (c ControllerClient) callPath(ctx context.Context, request controlRequest, path string) (BootInstant, error) {
	reply, err := c.exchange(ctx, request, path)
	return reply.ValidUntil, err
}

func (c ControllerClient) countersAfter(ctx context.Context, cutoff BootInstant) (KernelSample, error) {
	reply, err := c.exchange(ctx, controlRequest{Version: PrivateProtocolVersion, Operation: "counters", AfterBoot: cutoff}, c.Path+".observe")
	if err != nil || reply.Kernel == nil {
		return KernelSample{}, Failure("kernel_counters_unavailable")
	}
	if cutoff.Valid() && (!reply.Kernel.StartedBoot.Valid() || reply.Kernel.StartedBoot.Before(cutoff)) {
		return KernelSample{}, Failure("kernel_terminal_sample_unavailable")
	}
	return *reply.Kernel, nil
}

func (c ControllerClient) exchange(ctx context.Context, request controlRequest, path string) (controlReply, error) {
	var empty controlReply
	if !c.Identity.Valid() || c.Clock.Domain() != c.Identity.Clock {
		return empty, Failure("enforcement_unavailable")
	}
	request.Identity = c.Identity
	started := c.Clock.instant()
	if !started.Valid() {
		return empty, Failure("enforcement_unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, ControlTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return empty, exchangeFailure(ctx, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return empty, Failure("enforcement_unavailable")
	}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return empty, exchangeFailure(ctx, err)
	}
	var reply controlReply
	if err := readFrame(conn, &reply, maxControlReplyBytes); err != nil {
		return empty, exchangeFailure(ctx, err)
	}
	if reply.Version != PrivateProtocolVersion || !reply.Identity.matchesPeer(c.Identity) {
		return empty, Failure("enforcement_unavailable")
	}
	if !reply.Ready {
		// Replies are private trusted data, but even a damaged peer cannot
		// inject arbitrary terminal text through an error channel.
		switch reply.Reason {
		case "gateway_lease_refused", "dns_ttl_expired", "gateway_lease_capacity":
			return empty, Failure(reply.Reason)
		default:
			return empty, Failure("enforcement_unavailable")
		}
	}
	completed := c.Clock.instant()
	if !completed.Valid() || completed.Before(started) {
		return empty, Failure("enforcement_unavailable")
	}
	if completed.Sub(started) > ControlTimeout {
		return empty, controlUnanswered{Failure("enforcement_unavailable")}
	}
	if (request.Operation == "lease" || request.Operation == "broker_lease" || request.Operation == "ssh_lease") && (!completed.Before(reply.ValidUntil) || reply.ValidUntil.After(request.Lease.Expires)) {
		return empty, Failure("dns_ttl_expired")
	}
	return reply, nil
}

// controlUnanswered is a control exchange that ran out of time: the peer neither answered within
// ControlTimeout nor refused. It reads and unwraps as enforcement_unavailable, so every caller that
// needs an answer still fails closed. Only the liveness watch tells it apart, because a loaded host
// can hold a live guard's reply back for seconds.
type controlUnanswered struct{ Failure }

func (e controlUnanswered) Unwrap() error { return e.Failure }

// ControlUnanswered reports whether err is a control exchange that timed out, rather than one the
// peer refused: no socket, a closed connection, a not-ready or foreign reply.
func ControlUnanswered(err error) bool {
	var unanswered controlUnanswered
	return errors.As(err, &unanswered)
}

// exchangeFailure is the failure of an exchange step that err ended: a timeout once the exchange's
// deadline or its caller's cancellation has passed, a refusal otherwise. The socket's deadline is
// the context's, and either can fire first, so the deadline itself is read too.
func exchangeFailure(ctx context.Context, err error) error {
	deadline, bounded := ctx.Deadline()
	if ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded) || bounded && !time.Now().Before(deadline) {
		return controlUnanswered{Failure("enforcement_unavailable")}
	}
	return Failure("enforcement_unavailable")
}

func readControl(reader io.Reader, target any) error {
	return readFrame(reader, target, maxControlBytes)
}

func readFrame(reader io.Reader, target any, limit int) error {
	line, err := bufio.NewReaderSize(io.LimitReader(reader, int64(limit)+1), limit+1).ReadSlice('\n')
	if err != nil || len(line) > limit {
		return Failure("controller_message_invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return Failure("controller_message_invalid")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return Failure("controller_message_invalid")
	}
	return nil
}

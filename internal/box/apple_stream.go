package box

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
)

// acceptedStream keeps the bridge's connection slot charged until the
// broker (including a hijacked stream) gives it back.
type acceptedStream struct {
	net.Conn
	done chan struct{}
	once sync.Once
}

func (s *acceptedStream) Close() error {
	s.once.Do(func() { close(s.done) })
	return s.Conn.Close()
}

// appleListener connects a guest-only listener to the existing broker
// servers. No port is opened on the Mac.
type appleListener struct {
	ctx      context.Context
	cancel   context.CancelFunc
	incoming chan net.Conn
}

func newAppleListener(ctx context.Context) *appleListener {
	ctx, cancel := context.WithCancel(ctx)
	return &appleListener{ctx: ctx, cancel: cancel, incoming: make(chan net.Conn)}
}

func (l *appleListener) Addr() net.Addr { return &net.UnixAddr{Net: "unix", Name: "apple-guest"} }
func (l *appleListener) Close() error   { l.cancel(); return nil }
func (l *appleListener) Accept() (net.Conn, error) {
	select {
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	case c := <-l.incoming:
		return c, nil
	}
}

func (l *appleListener) offer(c net.Conn) {
	stream := &acceptedStream{Conn: c, done: make(chan struct{})}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case l.incoming <- stream:
		select {
		case <-stream.done:
		case <-l.ctx.Done():
		}
	case <-l.ctx.Done():
	case <-timer.C:
	}
}

func (l *appleListener) dial(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.incoming <- server:
		return client, nil
	case <-l.ctx.Done():
	case <-ctx.Done():
	}
	_ = client.Close()
	_ = server.Close()
	return nil, errors.Join(net.ErrClosed, ctx.Err())
}

func (b *appleBridge) listener(routes map[string]any, kind byte, port int) net.Listener {
	l := newAppleListener(b.ctx)
	routes[strconv.Itoa(int(kind))] = port
	b.routes[kind] = l.offer
	return l
}

// The Apple guest uses the same substituted MCP config as the filtered
// gateway. Register one listener per route, with credentials kept on Mac.
func (b *appleBridge) mcpListeners(routes map[string]any, open *openBroker, meter *networkgateway.AppleMeter, parent string) error {
	if open == nil {
		return nil
	}
	plan, credentials := open.brokerConfig()
	if err := plan.Validate(); err != nil {
		return err
	}
	listeners := make([]net.Listener, len(plan.Brokers))
	for i := range listeners {
		listeners[i] = b.listener(routes, byte(128+i), networkgateway.CredentialBrokerPort+i)
	}
	// This process is the broker, so the folder stays owner-only. It lasts as long as the box, in the
	// run's own folder: a killed run's goes with that.
	usageDir, err := os.MkdirTemp(parent, "coop-mcp-usage-")
	if err != nil {
		return err
	}
	open.dir = usageDir
	open.usage.start(usageDir)
	return networkgateway.StartAppleMCP(b.ctx, plan, credentials, listeners, meter, usageDir, &b.workers)
}

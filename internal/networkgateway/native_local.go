package networkgateway

import (
	"context"
	"net"
	"net/http"
	"time"
)

// A run whose account is bound to the host's own inference server reaches it through this socket.
// It is on a run-private volume mounted only in the trusted hop, never in the box. The host end
// serves one request line and forwards it to one fixed loopback port, so the socket is no general
// way to the host.
const (
	LocalInferenceSocketDir  = "/coop/inference"
	LocalInferenceSocketPath = LocalInferenceSocketDir + "/relay.sock"
)

// nativeLocalTransport sends an admitted request to the host's relay. The outgoing request is
// built from the method and path the request line already matched and two content headers: no
// credential, cookie or routing header of the box's request crosses to the host.
type nativeLocalTransport struct {
	dial func(context.Context) (net.Conn, error)
}

func (t *nativeLocalTransport) RoundTrip(in *http.Request) (*http.Response, error) {
	out, err := http.NewRequestWithContext(in.Context(), in.Method, "http://localhost"+in.URL.Path, in.Body)
	if err != nil {
		return nil, err
	}
	out.ContentLength = in.ContentLength
	for _, name := range []string{"Content-Type", "Accept"} {
		if value := in.Header.Get(name); value != "" {
			out.Header.Set(name, value)
		}
	}
	// A connection per request: teardown and a cancelled stream never depend on an idle pool.
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		if t.dial != nil {
			return t.dial(ctx)
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", LocalInferenceSocketPath)
	}}
	return transport.RoundTrip(out)
}

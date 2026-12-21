package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// A run of an account bound to this computer's own inference server reaches it through a relay
// this file owns. The box never gets a route to the host: its request ends at the run's trusted
// hop, which passes the one admitted request line over a run-private socket to the handler here,
// and the handler forwards it to one fixed loopback port. Nothing in a request chooses where it goes.
const (
	// LabelInferenceChannel is the LabelKey value on the relay's helper container and volume.
	LabelInferenceChannel = "inference-channel"

	inferenceVolumePrefix = "coop-inference-"
	// localInferenceAddress is the only address the relay ever dials: Ollama's default port on
	// this computer's loopback interface.
	localInferenceAddress = "127.0.0.1:11434"
	// localInferencePlaceholder stands where a credential would be in the trusted hop's snapshot of
	// an account on this computer's server. The relay drops it.
	localInferencePlaceholder = "keyless"
	localInferencePath        = "/v1/responses"
	maxLocalInferenceBody     = 64 << 20
)

// localInferenceDial is the relay's upstream dial, replaced only by tests.
var localInferenceDial = func(ctx context.Context) (net.Conn, error) {
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp4", localInferenceAddress)
}

// localBackend is the run's account that uses this computer's own server, if any, and its key.
func (r *nativeRun) localBackend() (*nativeRunAccount, bool) {
	if r == nil {
		return nil, false
	}
	for _, account := range r.accounts {
		if account.backend != nil && account.backend.Loopback {
			return account, true
		}
	}
	return nil, false
}

// localMount binds the relay's socket volume into the trusted hop, read-only: it can connect to
// the socket and never replace it.
func (r *nativeRun) localMount() []string {
	if r == nil || r.localVolume == "" {
		return nil
	}
	return []string{"--mount", networkMount("volume", r.localVolume, networkgateway.LocalInferenceSocketDir, true)}
}

// localInferenceHandler serves the relay's host end for one run. key is the account's own key for
// its server, or empty. Every request that is not exactly the Responses call is refused before
// anything is sent; a server that cannot be reached, or answers with a redirect, is an error the
// client sees, never a reason to try another server.
func localInferenceHandler(run context.Context, key string) http.Handler {
	client := &http.Client{
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true, ResponseHeaderTimeout: 30 * time.Minute,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return localInferenceDial(ctx) }},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, in *http.Request) {
		if in.Method != http.MethodPost || in.RequestURI != localInferencePath || in.URL.Path != localInferencePath || in.URL.RawQuery != "" ||
			in.Host != "localhost" || in.Header.Get("Upgrade") != "" || len(in.Trailer) != 0 {
			http.Error(w, "local inference request refused", http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithCancel(in.Context())
		defer cancel()
		stop := context.AfterFunc(run, cancel)
		defer stop()
		out, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+localInferenceAddress+localInferencePath, http.MaxBytesReader(w, in.Body, maxLocalInferenceBody))
		if err != nil {
			http.Error(w, "local inference request refused", http.StatusForbidden)
			return
		}
		out.ContentLength = in.ContentLength
		for _, name := range []string{"Content-Type", "Accept"} {
			if value := in.Header.Get(name); value != "" {
				out.Header.Set(name, value)
			}
		}
		if key != "" {
			out.Header.Set("Authorization", "Bearer "+key)
		}
		response, err := client.Do(out)
		if err != nil {
			http.Error(w, "the inference server on this computer ("+localInferenceAddress+") did not answer", http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			http.Error(w, "the inference server on this computer answered with a redirect", http.StatusBadGateway)
			return
		}
		if value := response.Header.Get("Content-Type"); value != "" {
			w.Header().Set("Content-Type", value)
		}
		w.WriteHeader(response.StatusCode)
		flusher := http.NewResponseController(w)
		buffer := make([]byte, 32<<10)
		for {
			n, err := response.Body.Read(buffer)
			if n > 0 {
				if _, werr := w.Write(buffer[:n]); werr != nil {
					return
				}
				_ = flusher.Flush()
			}
			if err != nil {
				return
			}
		}
	})
}

// relayConn makes one relayed byte stream a net.Conn for the HTTP server. Deadlines do nothing:
// the stream ends when either side closes it or the run ends.
type relayConn struct{ io.ReadWriteCloser }

func (relayConn) LocalAddr() net.Addr              { return &net.UnixAddr{Net: "unix", Name: "inference-relay"} }
func (relayConn) RemoteAddr() net.Addr             { return &net.UnixAddr{Net: "unix", Name: "trusted-hop"} }
func (relayConn) SetDeadline(time.Time) error      { return nil }
func (relayConn) SetReadDeadline(time.Time) error  { return nil }
func (relayConn) SetWriteDeadline(time.Time) error { return nil }

// serveLocalInference serves handler on connections offered to the returned listener until ctx ends.
func serveLocalInference(ctx context.Context, handler http.Handler) *appleListener {
	listener := newAppleListener(ctx)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 64 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() { _ = server.Serve(listener) }()
	context.AfterFunc(ctx, func() { _ = server.Close() })
	return listener
}

func validInferenceVolume(name string) bool {
	nonce, ok := strings.CutPrefix(name, inferenceVolumePrefix)
	return ok && len(nonce) == 16 && strings.Trim(nonce, "0123456789abcdef") == ""
}

// startLocalInference gives the run its relay. On Apple Container the broker already runs in this
// process, so the handler is reached in memory and nothing is started. On Docker a helper from the
// gateway image owns the socket on a new volume that only the run's trusted hop mounts; the helper
// has no network, no capability and no other mount, and only carries bytes. When the run ends, or
// its coop dies, the helper sees EOF and removes the socket; close removes the volume.
//
// The returned function ends the relay; call it once the trusted hop is gone.
func (r *nativeRun) startLocalInference(parent context.Context, rt runtime.Runtime, image, runID, owner string) (func() error, error) {
	account, ok := r.localBackend()
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(parent)
	listener := serveLocalInference(ctx, localInferenceHandler(ctx, account.backendKey))
	if rt.AppleReady() {
		r.appleLocal = listener
		return func() error { cancel(); return nil }, nil
	}
	if !rt.SupportsRunLimits() || image == "" {
		cancel()
		return nil, errors.New("local inference: this needs Docker or Apple Container")
	}
	volume := inferenceVolumePrefix + randid.Hex(8)
	if !validInferenceVolume(volume) {
		cancel()
		return nil, fmt.Errorf("local inference: invalid channel %q", volume)
	}
	args := []string{"run", "--rm", "-i", "--network", "none", "--user", "0:0",
		"--name", volume, "--label", LabelKey + "=" + LabelInferenceChannel}
	if runID != "" {
		args = append(args, "--label", LabelRun+"="+runID)
	}
	// Root inside its own namespace only to make the socket in the fresh volume, which root owns.
	args = append(args, "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--memory", "32m", "--pids-limit", "16", "-e", "GOMAXPROCS=2",
		"-v", volume+":"+networkgateway.LocalInferenceSocketDir,
		"--entrypoint", "/usr/local/bin/coop-net", image, "inference-relay")
	channel, err := startHelperChannel(ctx, rt, "local inference", volume, channelVolumeLabels(LabelInferenceChannel, runID, owner), args,
		func(ctx context.Context, helper *runtime.Helper, ready func()) error {
			return networkgateway.ServeLocalInferenceRelay(ctx, helper.Stdout, helper.Stdin, ready, func(_ context.Context, conn io.ReadWriteCloser) {
				listener.offer(relayConn{conn})
			})
		})
	if err != nil {
		cancel()
		return nil, err
	}
	r.localVolume = volume
	return func() error { err := channel.close(); cancel(); return err }, nil
}

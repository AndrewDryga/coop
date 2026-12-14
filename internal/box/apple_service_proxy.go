package box

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// Filtered service VMs have a host-only network. The only path out is
// through private sockets tied to the owning run's TLS policy.
type appleServiceScope struct {
	protected       []netip.Prefix
	closeProxies    func()
	launch, project string
	disposable      bool
	addresses       map[string]string
	approval        *networkstate.Approval
	policy          egress.Snapshot
	meter           *networkgateway.AppleMeter
	shutdown        []func()
	cleanup         func() error
}

func (scope *appleServiceScope) own(rt runtime.Runtime, project string, disposable bool) {
	scope.project = project
	scope.disposable = disposable
	scope.launch = newAppleLaunchID()
	scope.addresses = map[string]string{}
	scope.closeProxies = sync.OnceFunc(func() {
		for _, closeProxy := range scope.shutdown {
			closeProxy()
		}
	})
	scope.cleanup = func() error {
		scope.closeProxies()
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		return removeAppleStack(ctx, rt, project, scope.launch)
	}
}

// Commit cleanup only after the private VMs and network are gone. Only
// disposable volumes carry both labels. Session data outlives a launch.
func removeAppleStack(ctx context.Context, rt runtime.Runtime, project, launch string) error {
	if !coopComposeProjectName.MatchString(project) || !strings.Contains(project, "-run-") || len(launch) != 32 {
		return errors.New("missing private service identity")
	}
	labels := map[string]string{composeProjectLabel: project, appleStackLaunch: launch}
	if _, err := rt.RemoveByLabels(ctx, labels); err != nil {
		return err
	}
	_, netErr := rt.RemoveAppleResources(ctx, "network", labels)
	_, volumeErr := rt.RemoveAppleResources(ctx, "volume", labels)
	return errors.Join(netErr, volumeErr)
}

func (scope *appleServiceScope) attach(ctx context.Context, name string, guard *appleAdmission, env []string, peers []string) ([]string, error) {
	if err := guard.update("ProxyPort", 41443); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("/private/tmp", "coop-tls-")
	if err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, "proxy.sock")
	life, cancel := context.WithCancel(ctx)
	l := &appleBridge{ctx: life, cancel: cancel, addr: &net.UnixAddr{Net: "unix", Name: socket}, proxy: true, proxySlots: make(chan struct{}, 128)}
	if len(scope.policy.TLSPorts()) > 0 {
		if err := guard.update("Direct", true); err != nil {
			cancel()
			os.RemoveAll(dir)
			return nil, err
		}
		guard.options = append(guard.options, l.direct(dir, scope.meter, name)...)
	}
	stop := scope.meter.ServiceProxy(ctx, l, name, scope.policy)
	scope.shutdown = append(scope.shutdown, func() { cancel(); stop(); l.workers.Wait(); os.RemoveAll(dir) })
	guard.options = append(guard.options, "--publish-socket", socket+":/.coop-filtered.sock")
	bypass := strings.Join(append([]string{"localhost", "127.0.0.1", "::1"}, peers...), ",")
	result := env[:0]
	for _, v := range env {
		k, _, _ := strings.Cut(v, "=")
		switch strings.ToLower(k) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			continue
		}
		result = append(result, v)
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		result = append(result, k+"=http://127.0.0.1:41443")
	}
	return append(result, "NO_PROXY="+bypass, "no_proxy="+bypass), nil
}

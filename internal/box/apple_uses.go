package box

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// The producer publishes a capability for each approved pair, mapped
// to its guest socket. Never connect to a host TCP port by number: an
// unrelated process could have taken the port while the producer was down.
type appleUse struct {
	rt          runtime.Runtime
	key         string
	host, guest int
}

func appleUseLabel(consumer, producer string, host, guest int) string {
	return fmt.Sprintf("coop.apple.uses.%s.%d.%d", usesNetworkName(consumer, producer), host, guest)
}

func publisherIdentity(dir string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("unsafe development endpoint directory")
	}
	return fmt.Sprintf("%s:%d:%d", filepath.Base(dir), st.Dev, st.Ino), nil
}

func (p *applePublisher) grantUses(a *appleAdmission, repo string, filtered bool) error {
	identity, err := publisherIdentity(p.dir)
	if err != nil {
		return err
	}
	consumers, err := usesConsumersOf(repo)
	if err != nil {
		return err
	}
	for _, port := range p.ports {
		if port.host != project.HostPort(repo, port.guest) || port.guest == 53 {
			continue
		}
		grant := func(consumer string) {
			key := appleUseLabel(consumer, repo, port.host, port.guest)
			a.options = append(a.options, "--label", key+"="+identity)
		}
		for _, mode := range ownServeModes(filtered) {
			grant(ownServeConsumer(repo, mode))
		}
		for _, c := range consumers {
			if slices.Contains(c.hostPorts, port.host) && slices.Contains(c.servePorts, port.guest) {
				grant(c.path)
			}
		}
	}
	return nil
}

func (u appleUse) socket(ctx context.Context) (string, error) {
	host := applePortLabel + strconv.Itoa(u.host)
	rows, err := u.rt.AppleResources(ctx, "container", false, map[string]string{host: strconv.Itoa(u.guest)})
	if err != nil || len(rows) != 1 {
		return "", errors.New("no unique development server")
	}
	label := rows[0].Configuration.Labels
	dir, _, _ := strings.Cut(label[u.key], ":")
	_, invalid := hex.DecodeString(label[appleLaunchLabel])
	if !strings.HasPrefix(dir, applePortsDirPrefix) || filepath.Base(dir) != dir || invalid != nil || len(label[appleLaunchLabel]) != 32 {
		return "", errors.New("development server has no matching grant")
	}
	path := filepath.Join(appleSocketRoot, dir, strconv.Itoa(u.guest)+".sock")
	identity, err := publisherIdentity(filepath.Dir(path))
	if err != nil || identity != label[u.key] {
		return "", errors.New("development endpoint directory changed")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return "", errors.New("development socket changed")
	}
	info, err := os.Lstat(real)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return "", errors.New("invalid development socket")
	}
	return path, nil
}

func (u appleUse) forward(ctx context.Context, client net.Conn) {
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	path, err := u.socket(lookup)
	if err != nil {
		return
	}
	prior, err := os.Lstat(path)
	if err != nil {
		return
	}
	peer, err := new(net.Dialer).DialContext(lookup, "unix", path)
	if err != nil {
		return
	}
	defer peer.Close()
	check, err := u.socket(lookup)
	if err != nil || check != path {
		return
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(prior, after) {
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = peer.Close() })
	defer stop()
	go func() { _, _ = io.Copy(peer, client); _ = peer.(*net.UnixConn).CloseWrite() }()
	_, _ = io.Copy(client, peer)
}

func planAppleUses(ctx context.Context, rt runtime.Runtime, env UsesEnvironment, repo string, links *usesLinks) ([]appleUse, error) {
	own := &links.own
	if len(own.reach)+len(env.Reach) == 0 {
		return nil, nil
	}
	bound, err := rt.FreezeCompose(ctx)
	if err != nil {
		return nil, err
	}
	var routes []appleUse
	add := func(consumer, producer string, p UsePort) (appleUse, error) {
		u := appleUse{bound, appleUseLabel(consumer, producer, p.HostPort, p.Port), p.HostPort, p.Port}
		if u.guest == 53 || u.host < 1 || u.host > 65535 || u.host != project.HostPort(producer, u.guest) {
			return u, errors.New("invalid approved development port")
		}
		for _, prior := range routes {
			if prior.host == u.host {
				if prior.key != u.key {
					return u, errors.New("conflicting development ports")
				}
				return u, nil
			}
		}
		if len(routes) >= 64 {
			return u, errors.New("too many development ports")
		}
		routes = append(routes, u)
		return u, nil
	}
	for _, p := range own.reach {
		if p.Port == 53 {
			continue
		}
		u, e := add(ownServeConsumer(repo, own.filtered), repo, p)
		if e != nil {
			return nil, e
		}
		links.appleOwn = append(links.appleOwn, p)
		own.reached = true
		if _, e = u.socket(ctx); e == nil {
			own.running = true
		}
	}
	if len(env.Reach) > networkgateway.MaxUsesRoutes {
		return nil, errors.New("too many development servers")
	}
	for _, r := range env.Reach {
		for _, p := range r.Ports {
			if p.Port == 53 {
				continue
			}
			if _, e := add(env.Consumer, r.Producer, p); e != nil {
				return nil, e
			}
			links.appleReached = append(links.appleReached, r.Name)
		}
	}
	return routes, nil
}

func (b *appleBridge) useRoutes(routes map[string]any, links []appleUse) {
	for i, u := range links {
		kind := byte(i + 2)
		routes[strconv.Itoa(int(kind))] = u.host
		b.routes[kind] = func(c net.Conn) { u.forward(b.ctx, c) }
	}
}

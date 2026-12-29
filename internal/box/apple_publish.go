package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const ApplePublishCommand = "__apple-publish"
const applePortLabel = "coop.apple.port."

type applePort struct {
	host, guest int
	socket      string
	listener    *net.TCPListener
}
type applePublisher struct {
	dir      string
	ports    []applePort
	detached bool
}

func (p *applePublisher) close() {
	for _, port := range p.ports {
		_ = port.listener.Close()
	}
	if !p.detached && p.dir != "" {
		os.RemoveAll(p.dir)
	}
}

func (a *appleAdmission) publisher(mappings []applePort) (*applePublisher, error) {
	if a == nil {
		return nil, errors.New("published ports require VM admission")
	}
	dir, err := newOwnedTempDir(appleSocketRoot, applePortsDirPrefix)
	if err != nil {
		return nil, err
	}
	p := &applePublisher{dir: dir}
	ready := false
	defer func() {
		if !ready {
			p.close()
		}
	}()
	var ports []int
	for _, m := range mappings {
		if m.host < 0 || m.host > 65535 || m.guest < 1 || m.guest > 65535 {
			return nil, errors.New("invalid published port")
		}
		addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: m.host}
		l, err := net.ListenTCP("tcp4", addr)
		if err != nil {
			return nil, err
		}
		m.host = l.Addr().(*net.TCPAddr).Port
		m.listener = l
		m.socket = filepath.Join(dir, strconv.Itoa(m.guest)+".sock")
		p.ports = append(p.ports, m)
		if !slices.Contains(ports, m.guest) {
			ports = append(ports, m.guest)
			a.options = append(a.options, "--publish-socket", m.socket+":/.coop-"+strconv.Itoa(m.guest))
		}
		a.options = append(a.options, "--label", applePortLabel+strconv.Itoa(m.host)+"="+strconv.Itoa(m.guest))
	}
	a.policy.Ports = ports
	ready = true
	return p, nil
}

// A published socket accepts only local clients and forwards to its one
// preselected guest port. A full listener never allocates unbounded workers.
func (p *applePublisher) serve(ctx context.Context) {
	slots := make(chan struct{}, 256)
	var wg sync.WaitGroup
	for _, port := range p.ports {
		wg.Go(func() {
			stop := context.AfterFunc(ctx, func() { _ = port.listener.Close() })
			defer stop()
			for {
				c, err := port.listener.AcceptTCP()
				if err != nil {
					return
				}
				select {
				case slots <- struct{}{}:
				default:
					c.Close()
					continue
				}
				wg.Go(func() {
					defer func() { <-slots }()
					defer c.Close()
					dial := net.Dialer{Timeout: 4 * time.Second}
					peer, err := dial.DialContext(ctx, "unix", port.socket)
					if err != nil {
						return
					}
					defer peer.Close()
					halt := context.AfterFunc(ctx, func() { _ = c.Close(); _ = peer.Close() })
					defer halt()
					go func() { _, _ = io.Copy(peer, c); _ = peer.(*net.UnixConn).CloseWrite() }()
					_, _ = io.Copy(c, peer)
				})
			}
		})
	}
	wg.Wait()
}

// A development stack outlives coop up. Hand off the sockets we already
// own, avoiding any unbound interval between the probe and publication.
func (p *applePublisher) detach() error {
	self, err := lifelineExecutable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, ApplePublishCommand)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	for _, port := range p.ports {
		f, err := port.listener.File()
		if err != nil {
			return err
		}
		defer f.Close()
		cmd.ExtraFiles = append(cmd.ExtraFiles, f)
		cmd.Args = append(cmd.Args, port.socket)
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	p.detached = true
	// The sockets are the publisher's from here. A record of this command, which ends soon, would let
	// a sweep remove them under a running service; with none, only a reboot does.
	_ = os.Remove(filepath.Join(p.dir, runOwnerFile))
	recordRunOwner(p.dir, tempDirOwner(p.dir, cmd.Process.Pid))
	go func() { _ = cmd.Wait() }()
	return nil
}

func RunApplePublisher(args []string) int {
	if len(args) == 0 || len(args) > 128 {
		return 1
	}
	p := &applePublisher{}
	var identities []os.FileInfo
	for i, socket := range args {
		dir := filepath.Dir(socket)
		if !strings.HasPrefix(filepath.Base(dir), applePortsDirPrefix) || filepath.Dir(dir) != appleSocketRoot || p.dir != "" && p.dir != dir {
			return 1
		}
		p.dir = dir
		info, err := os.Lstat(socket)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			return 1
		}
		identities = append(identities, info)
		file := os.NewFile(uintptr(i+3), "listener")
		l, err := net.FileListener(file)
		file.Close()
		if err != nil {
			return 1
		}
		tcp, ok := l.(*net.TCPListener)
		if !ok || !tcp.Addr().(*net.TCPAddr).IP.IsLoopback() {
			return 1
		}
		p.ports = append(p.ports, applePort{listener: tcp, socket: socket})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			for i, path := range args {
				st, err := os.Lstat(path)
				if err != nil || !os.SameFile(st, identities[i]) {
					cancel()
					return
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	p.serve(ctx)
	// Apple's tool may still be removing the other sockets. The folder then goes with a later sweep,
	// by the record that names this process.
	if left, err := os.ReadDir(p.dir); err == nil && !slices.ContainsFunc(left, func(e os.DirEntry) bool { return e.Name() != runOwnerFile }) {
		_ = os.RemoveAll(p.dir)
	}
	return 0
}

func serviceMappings(p appleStep, ports []ServicePort) ([]applePort, error) {
	var out []applePort
	for _, port := range ports {
		if port.Service == p.name {
			out = append(out, applePort{host: port.HostPort, guest: port.ContainerPort})
		}
	}
	for _, v := range p.service.Ports {
		var spec string
		switch x := v.(type) {
		case string:
			spec = x
		case map[string]any:
			published := x["published"]
			if published == nil {
				published = 0
			}
			spec = fmt.Sprintf("%v:%v:%v", x["host_ip"], published, x["target"])
			if x["protocol"] != nil && x["protocol"] != "tcp" {
				return nil, errors.New("invalid publication protocol")
			}
		}
		parts := strings.Split(strings.TrimSuffix(spec, "/tcp"), ":")
		if len(parts) != 3 || parts[0] != "127.0.0.1" {
			return nil, errors.New("expected a loopback TCP port")
		}
		host, e := strconv.Atoi(parts[1])
		guest, err := strconv.Atoi(parts[2])
		if e != nil || err != nil {
			return nil, errors.New("invalid service port")
		}
		out = append(out, applePort{host: host, guest: guest})
	}
	return out, nil
}

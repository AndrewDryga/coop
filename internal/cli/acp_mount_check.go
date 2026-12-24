package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
)

// A parked child is already running when its supervisor lends it. Only
// that child has the exact covers used at admission. The host processes
// exchange one question and one answer, separate from the provider wire.
const acpMountCheckEnv = "COOP_ACP_MOUNT_CHECK_FD"
const acpMountCheckTimeout = 3 * time.Second

func acpMountPair(cmd *exec.Cmd, env *[]string) (net.Conn, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	host := os.NewFile(uintptr(fds[0]), "parked host")
	child := os.NewFile(uintptr(fds[1]), "parked child")
	conn, err := net.FileConn(host)
	_ = host.Close()
	if err != nil {
		_ = child.Close()
		return nil, nil, err
	}
	*env = append(*env, acpMountCheckEnv+"="+strconv.Itoa(3+len(cmd.ExtraFiles)))
	cmd.ExtraFiles = append(cmd.ExtraFiles, child)
	return conn, child, nil
}

func currentParkedMounts(host net.Conn) bool {
	defer host.Close()
	if host.SetDeadline(time.Now().Add(acpMountCheckTimeout)) != nil {
		return false
	}
	if _, err := host.Write([]byte{'?'}); err != nil {
		return false
	}
	var reply [1]byte
	_, err := io.ReadFull(host, reply[:])
	return err == nil && reply[0] == 'Y'
}

type parkedMounts struct {
	check atomic.Pointer[func(context.Context) error]
}

func (p *parkedMounts) register(check func(context.Context) error) {
	p.check.Store(&check)
}

func (p *parkedMounts) serve(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	var request [1]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil || request[0] != '?' {
		return
	}
	// A child still preparing its mounts must pass final admission
	// before launch. The kernel backend has no fallback covers to scan.
	if check := p.check.Load(); check != nil {
		checkCtx, cancel := context.WithTimeout(ctx, acpMountCheckTimeout)
		defer cancel()
		if (*check)(checkCtx) != nil || checkCtx.Err() != nil {
			return
		}
	}
	if ctx.Err() == nil {
		_, _ = conn.Write([]byte{'Y'})
	}
}

func (p *parkedMounts) listen() (func(), error) {
	fd, err := strconv.Atoi(os.Getenv(acpMountCheckEnv))
	if err != nil || fd < 3 || strconv.Itoa(fd) == os.Getenv(acpLaunchWaitEnv) {
		return nil, errors.New("missing mount check for the parked editor box")
	}
	syscall.CloseOnExec(fd)
	file := os.NewFile(uintptr(fd), "parked child")
	conn, err := net.FileConn(file)
	_ = file.Close()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	go p.serve(ctx, conn)
	return func() {
		cancel()
		_ = conn.Close()
	}, nil
}

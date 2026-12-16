package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

const desktopRecoveryFD = "COOP_DESKTOP_ACP_RECOVERY_FD"

// The desktop keeps one helper on a private stream. Only recovery of the
// host's retained Docker runs is shared. There is no project, command, token
// or launch decision on this wire. EOF ends the helper with the app.
func desktopACPHost(in io.Reader, out io.Writer) int {
	var completed networkstate.CompletedRuns
	var request [1]byte
	for {
		if _, err := io.ReadFull(in, request[:]); err != nil {
			return 0
		}
		if request[0] != 'D' {
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
		err := box.RecoverDesktopRuns(ctx, runtime.Runtime{Name: "docker"}, &completed)
		answer := byte('-')
		var unreadable *box.UnreadableNetworkRuns
		switch {
		case err == nil && ctx.Err() == nil:
			answer = '+'
		case errors.As(err, &unreadable) || ctx.Err() != nil:
			// This request already got its best-effort pass. A later one must
			// look again, even if it was queued while this scan ran.
			answer = '~'
		}
		cancel()
		if _, err := out.Write([]byte{answer}); err != nil {
			return 1
		}
	}
}

// Take the private reply channel before starting any subprocess. A failed
// handoff, an older desktop or a different runtime uses local recovery.
func desktopACPChannel() net.Conn {
	raw, ok := os.LookupEnv(desktopRecoveryFD)
	if !ok {
		return nil
	}
	_ = os.Unsetenv(desktopRecoveryFD)
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return nil
	}
	if kind, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_TYPE); err != nil || kind != syscall.SOCK_STREAM {
		return nil
	}
	syscall.CloseOnExec(fd)
	file := os.NewFile(uintptr(fd), "desktop recovery")
	defer file.Close()
	conn, err := net.FileConn(file)
	if err != nil {
		return nil
	}
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		conn.Close()
		return nil
	}
	return unix
}

func (a *app) recoverDesktopACP() {
	if a.settledNetworkRuns {
		return
	}
	a.settledNetworkRuns = true
	ctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	conn := a.desktopRecovery
	if conn != nil && a.rt.Name == "docker" {
		if requestDesktopRecovery(conn, deadline) {
			return
		}
	}
	// A lost helper must not add a second timeout to the launch.
	if time.Now().Before(deadline) {
		_, _ = recoverNetworkRuns(ctx, a.rt, "")
	}
}

func requestDesktopRecovery(conn net.Conn, deadline time.Time) bool {
	defer conn.Close()
	if conn.SetDeadline(deadline) != nil {
		return false
	}
	if _, err := conn.Write([]byte{'D'}); err != nil {
		return false
	}
	var reply [1]byte
	_, err := io.ReadFull(conn, reply[:])
	return err == nil && (reply[0] == '+' || reply[0] == '~')
}

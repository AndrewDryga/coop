package cli

import (
	"context"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// readerGoneEvery is how often a watch checks that someone still reads it.
const readerGoneEvery = 2 * time.Second

// untilReaderGone ends ctx when no one is left to read a watch: its parent exited, or the read end
// of its stdout closed. A watch writes only when something changes, so a failed write alone could
// leave it running for hours after the program that started it went away.
func untilReaderGone(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	parent := os.Getppid()
	go func() {
		tick := time.NewTicker(readerGoneEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if os.Getppid() != parent || readerClosed(int(os.Stdout.Fd())) {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

// readerClosed reports that fd is a pipe or socket whose other end has closed. poll reports
// POLLERR or POLLHUP on such a write end without anything being written.
func readerClosed(fd int) bool {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
	if n, err := unix.Poll(fds, 0); err != nil || n == 0 {
		return false
	}
	return fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0
}

package ui

import (
	"os"

	"golang.org/x/sys/unix"
)

// ReaderClosed reports whether the other end of out, a pipe or socket, is closed. A terminal or a
// file never reports it, and neither does an out that cannot be polled.
func ReaderClosed(out *os.File) bool {
	// Darwin reports a closed pipe only when some event was asked for.
	fds := []unix.PollFd{{Fd: int32(out.Fd()), Events: unix.POLLOUT}}
	n, err := unix.Poll(fds, 0)
	return err == nil && n > 0 && fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
}

package forkctl

import (
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// followParent is os.Getppid, replaced in tests.
var followParent = os.Getppid

// followEnd says when a log follow has nobody left to print for. A follow waits for new lines
// forever, and a write is the only thing that tells it its reader left: a follower of a quiet log
// stayed for days after the program that started it had quit (six of them, 33 hours, 2026-12-20).
// So each idle wait asks three things that need no new line.
type followEnd struct {
	parent int
	out    *os.File
	// toFile says the output is a regular file: a capture someone left running on purpose
	// (`nohup coop fork logs -f x > out.log &`), which outlives the shell that started it.
	toFile bool
}

func newFollowEnd(w io.Writer) followEnd {
	out, _ := w.(*os.File)
	end := followEnd{parent: followParent(), out: out}
	if out != nil {
		if info, err := out.Stat(); err == nil {
			end.toFile = info.Mode().IsRegular()
		}
	}
	return end
}

// ended reports whether the follow of log should stop: the process that started it is gone (this
// one has a new parent) and the output is not a file, the log was removed with its fork, or the
// reader of the output closed it.
func (e followEnd) ended(log *os.File) bool {
	if !e.toFile && followParent() != e.parent {
		return true
	}
	if info, err := log.Stat(); err == nil {
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink == 0 {
			return true
		}
	}
	return e.out != nil && readerClosed(e.out)
}

// readerClosed reports whether the other end of out, a pipe or socket, is closed. A terminal or a
// file never reports it, and neither does an out that cannot be polled.
func readerClosed(out *os.File) bool {
	// Darwin reports a closed pipe only when some event was asked for.
	fds := []unix.PollFd{{Fd: int32(out.Fd()), Events: unix.POLLOUT}}
	n, err := unix.Poll(fds, 0)
	return err == nil && n > 0 && fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
}

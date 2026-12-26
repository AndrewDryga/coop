package box

import (
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Directory notifications cover atomic replacements and moves. An editor
// writing an existing file in place needs the short reconciliation timer.
const sourceRecheck = 450 * time.Millisecond

// Leave descriptors for Git and concurrent sessions. Reaching the budget
// only disables the optimization.
var sourceDirSlots atomic.Int32

type sourceEvents struct {
	fd    int
	dirs  []int
	limit uint64
}

func newSourceEvents() *sourceEvents {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil || limit.Cur <= 64 {
		return nil
	}
	fd, err := unix.Kqueue()
	if err != nil {
		return nil
	}
	unix.CloseOnExec(fd)
	return &sourceEvents{fd: fd, limit: limit.Cur - 64}
}

func (e *sourceEvents) add(dir *os.File) bool {
	if sourceDirSlots.Add(1) > 512 {
		sourceDirSlots.Add(-1)
		return false
	}
	fd, err := unix.FcntlInt(dir.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		sourceDirSlots.Add(-1)
		return false
	}
	if uint64(fd) >= e.limit {
		unix.Close(fd)
		sourceDirSlots.Add(-1)
		return false
	}
	e.dirs = append(e.dirs, fd)
	var event unix.Kevent_t
	unix.SetKevent(&event, fd, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_CLEAR)
	event.Fflags = unix.NOTE_WRITE | unix.NOTE_RENAME | unix.NOTE_DELETE | unix.NOTE_REVOKE
	_, err = unix.Kevent(e.fd, []unix.Kevent_t{event}, nil, nil)
	return err == nil
}

func (e *sourceEvents) changed() bool {
	var event [1]unix.Kevent_t
	n, err := unix.Kevent(e.fd, nil, event[:], &unix.Timespec{})
	return err != nil || n != 0
}

func (e *sourceEvents) close() {
	unix.Close(e.fd)
	for _, fd := range e.dirs {
		unix.Close(fd)
	}
	sourceDirSlots.Add(-int32(len(e.dirs)))
}

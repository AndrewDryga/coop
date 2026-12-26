package box

import (
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

const sourceRecheck = 2 * time.Second

type sourceEvents struct {
	fd   int
	dirs int
}

func newSourceEvents() *sourceEvents {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil
	}
	return &sourceEvents{fd: fd}
}

func (e *sourceEvents) add(dir *os.File) bool {
	if e.dirs >= 4096 {
		return false
	}
	e.dirs++
	// Watch the pinned directory, even if a component was just renamed.
	_, err := unix.InotifyAddWatch(e.fd, "/proc/self/fd/"+strconv.Itoa(int(dir.Fd())), unix.IN_ONLYDIR|unix.IN_MODIFY|unix.IN_ATTRIB|unix.IN_CREATE|unix.IN_DELETE|unix.IN_MOVE|unix.IN_MOVE_SELF|unix.IN_DELETE_SELF)
	return err == nil
}

func (e *sourceEvents) changed() bool {
	// Any event (including overflow), invalidation or error ends this
	// idle interval. The scanner never consumes paths from the kernel.
	var buf [512]byte
	_, err := unix.Read(e.fd, buf[:])
	return err != unix.EAGAIN
}

func (e *sourceEvents) close() { unix.Close(e.fd) }

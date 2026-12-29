package processidentity

import (
	"errors"
	"syscall"
	"time"
)

// GroupAlive reports whether any process of group pgid still runs. Only the kernel's "no such
// group" or, on Linux, a group of nothing but zombies proves it gone. Linux keeps a zombie in its
// group until its parent reaps it, and an orphan's parent is PID 1: when that is Coop itself (a
// worker container started without an init), nothing ever reaps it, so kill(-pgid, 0) alone would
// count a dead member forever. A zombie holds no files and no descriptors, so it is not left to
// clean up.
func GroupAlive(pgid int) bool {
	if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
		return false
	}
	return platformGroupRuns(pgid)
}

// WaitGroupGone waits up to timeout for every process of group pgid to end, and reports whether
// they did.
func WaitGroupGone(pgid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for GroupAlive(pgid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return !GroupAlive(pgid)
}

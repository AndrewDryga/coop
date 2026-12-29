//go:build darwin

package processidentity

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

const platformTokenPrefix = "darwin-kinfo-v1:"

var nativePrefixes = []string{platformTokenPrefix}

func platformStartToken(pid int) string {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		return ""
	}
	start := kp.Proc.P_starttime
	return fmt.Sprintf("%s%d:%d", platformTokenPrefix, start.Sec, start.Usec)
}

// platformExited reports a zombie: sys/proc.h's SZOMB, which unix does not name.
func platformExited(pid int) bool {
	const zombie = 5
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && int(kp.Proc.P_pid) == pid && kp.Proc.P_stat == zombie
}

// macOS has no PID namespaces: every process on the host sees the same pids.
func platformPIDNamespace() (string, bool) { return "", true }

func platformParent(pid int) int {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		return 0
	}
	return int(kp.Eproc.Ppid)
}

func platformCommand(pid int) string {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		return ""
	}
	return unix.ByteSliceToString(kp.Proc.P_comm[:])
}

func platformBootTime() (time.Time, bool) {
	boot, err := unix.SysctlTimeval("kern.boottime")
	if err != nil || boot.Sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(boot.Sec, int64(boot.Usec)*1000), true
}

//go:build linux

package processidentity

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
)

// platformGroupRuns reports whether a process of group pgid other than a zombie still runs, once
// kill(-pgid, 0) has found the group. Whatever /proc cannot answer counts as running: an unreadable
// /proc, a stat line that does not parse, or a group it does not show at all (hidepid).
func platformGroupRuns(pgid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	seen := false
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		dir := filepath.Join("/proc", entry.Name())
		stat, err := os.ReadFile(filepath.Join(dir, "stat"))
		if err != nil {
			continue // exited and reaped meanwhile
		}
		state, group, ok := procStatStateAndGroup(stat)
		if !ok {
			return true
		}
		if group != pgid {
			continue
		}
		seen = true
		if !exitedState(state, dir) {
			return true
		}
	}
	return !seen
}

// platformExited reports a zombie. What /proc cannot answer counts as running.
func platformExited(pid int) bool {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return false
	}
	state, _, ok := procStatStateAndGroup(stat)
	return ok && exitedState(state, dir)
}

// exitedState reports whether the process of the /proc folder dir, in state, has no thread left. A
// leader whose main thread exited reads Z while its other threads still run.
func exitedState(state byte, dir string) bool {
	if state != 'Z' && state != 'X' {
		return false
	}
	tasks, err := os.ReadDir(filepath.Join(dir, "task"))
	return err != nil || len(tasks) <= 1
}

// procStatStateAndGroup reads the state (field 3) and process group (field 5) of /proc/<pid>/stat.
// comm may hold spaces or ')', so the fields start after the last ')'.
func procStatStateAndGroup(stat []byte) (byte, int, bool) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, 0, false
	}
	fields := bytes.Fields(stat[end+1:])
	if len(fields) < 3 || len(fields[0]) != 1 {
		return 0, 0, false
	}
	group, err := strconv.Atoi(string(fields[2]))
	if err != nil {
		return 0, 0, false
	}
	return fields[0][0], group, true
}

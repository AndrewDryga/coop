//go:build linux

package sessionsvc

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
)

// sessionACPGroupRuns reports whether a process of group pgid still runs, once kill(-pgid, 0) has
// found the group. Linux keeps a zombie in its group until its parent reaps it, and an orphan's
// parent is PID 1: when that is Coop itself (a worker container started without an init), nothing
// ever reaps it, so the group check would count a dead member forever. A zombie holds no files and
// no descriptors, so it is not left to clean up. A group /proc does not show at all (hidepid) still
// counts as running.
func sessionACPGroupRuns(pgid int) bool {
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
		if state != 'Z' && state != 'X' {
			return true
		}
		// A leader whose main thread exited reads Z while its other threads still run.
		if tasks, err := os.ReadDir(filepath.Join(dir, "task")); err == nil && len(tasks) > 1 {
			return true
		}
	}
	return !seen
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

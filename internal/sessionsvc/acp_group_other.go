//go:build !linux

package sessionsvc

// sessionACPGroupRuns trusts kill(-pgid, 0) here: Coop is never PID 1 on these systems, so the
// system's own init reaps an orphaned member's zombie.
func sessionACPGroupRuns(int) bool { return true }

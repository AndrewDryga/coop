//go:build darwin

package processidentity

// platformGroupRuns trusts kill(-pgid, 0) here: Coop is never PID 1 on macOS, so launchd reaps an
// orphaned member's zombie.
func platformGroupRuns(int) bool { return true }

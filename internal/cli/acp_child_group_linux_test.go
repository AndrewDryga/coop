//go:build linux

package cli

import (
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/testutil/zombiegroup"
)

// An inner ACP child may leave a member in its group that, under a Coop running as PID 1 without an
// init, stays a zombie for good once killed. The proxy must still see that child gone, or it waits
// out its full cleanup and keeps the session's services for a child that no longer runs.
func TestACPChildGroupIgnoresAnUnreapedZombie(t *testing.T) {
	if !zombiegroup.InSubreaper(t) {
		return
	}
	cmd, member := zombiegroup.Command(t)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	memberPID := member()
	var children acpChildGroups
	children.add("session", pgid)

	stopACPChild(pgid, 0)
	_ = cmd.Wait()
	if !processidentity.WaitGroupGone(pgid, 5*time.Second) {
		t.Fatal("a group of only a zombie never read as gone")
	}
	zombiegroup.RequireZombie(t, memberPID, pgid)
	if children.running("session") {
		t.Fatal("a child whose group holds only a zombie still holds its session's services")
	}
}

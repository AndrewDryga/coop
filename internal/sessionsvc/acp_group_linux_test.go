//go:build linux

package sessionsvc

import (
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/testutil/zombiegroup"
)

// A worker container started without an init runs Coop as PID 1, which inherits every orphan and
// reaps only the processes it started. A member the child leaves in its group is killed by cleanup
// and stays a zombie for good, and cleanup must still prove the group gone: failing it failed the
// janitor's every retry and every close of that session too.
func TestSessionACPStopIgnoresAnUnreapedZombieOfItsGroup(t *testing.T) {
	if !zombiegroup.InSubreaper(t) {
		return
	}
	cmd, member := zombiegroup.Command(t)
	process, err := startSessionACPProcess(cmd)
	if err != nil {
		t.Fatal(err)
	}
	process.stopGrace = time.Second
	memberPID := member()

	if err := process.stop(); err != nil {
		t.Fatalf("stop ACP process with a zombie in its group: %v", err)
	}
	zombiegroup.RequireZombie(t, memberPID, cmd.Process.Pid)
	if processidentity.GroupAlive(cmd.Process.Pid) {
		t.Fatal("a group of only a zombie reads as alive")
	}
}

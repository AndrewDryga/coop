//go:build linux

package processidentity

import (
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/testutil/zombiegroup"
)

// A member a killed group leaves behind stays a zombie for good under a PID 1 that reaps only its
// own children; the group is gone all the same. A live member still counts.
func TestGroupAliveIgnoresAnUnreapedZombie(t *testing.T) {
	if !zombiegroup.InSubreaper(t) {
		return
	}
	cmd, member := zombiegroup.Command(t)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	memberPID := member()
	if !GroupAlive(pgid) {
		t.Fatal("a running group reads as gone")
	}
	_ = stdin.Close()
	_ = cmd.Wait()
	if !GroupAlive(pgid) {
		t.Fatal("a group whose leader exited but whose member runs reads as gone")
	}
	if err := syscall.Kill(memberPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	wait.For(t, "the killed member turning zombie", func() bool { return zombiegroup.Zombie(memberPID, pgid) })
	zombiegroup.RequireZombie(t, memberPID, pgid)
	if GroupAlive(pgid) {
		t.Fatal("a group of only a zombie reads as alive")
	}
}

func TestProcStatStateAndGroupReadsPastAnOddCommand(t *testing.T) {
	state, group, ok := procStatStateAndGroup([]byte("42 (a) b (c)) Z 1 77 77 0 -1"))
	if !ok || state != 'Z' || group != 77 {
		t.Fatalf("state, group = %q, %d, %v; want Z, 77", state, group, ok)
	}
	if _, _, ok := procStatStateAndGroup([]byte("42 (a) S")); ok {
		t.Fatal("a short stat line parsed")
	}
}

//go:build linux

package runtime

import (
	"testing"

	"github.com/AndrewDryga/coop/internal/testutil/zombiegroup"
)

// A cancelled run's group may leave a member that, under a Coop running as PID 1 without an init,
// stays a zombie for good once killed; the teardown still ends, without calling the group a
// survivor.
func TestKillGroupIgnoresAnUnreapedZombieOfItsGroup(t *testing.T) {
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
	memberPID := member()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	if err := killGroup(cmd.Process.Pid, done); err != nil {
		t.Fatalf("kill a group that leaves a zombie: %v", err)
	}
	zombiegroup.RequireZombie(t, memberPID, cmd.Process.Pid)
}

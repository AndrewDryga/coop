//go:build linux

package sessionsvc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// A worker container started without an init runs Coop as PID 1, which inherits every orphan and
// reaps only the processes it started. A member the child leaves in its group is killed by cleanup
// and stays a zombie for good, and cleanup must still prove the group gone: failing it failed the
// janitor's every retry and every close of that session too.
func TestSessionACPStopIgnoresAnUnreapedZombieOfItsGroup(t *testing.T) {
	const env = "COOP_TEST_SESSION_ACP_SUBREAPER"
	if os.Getenv(env) != "1" {
		// The subreaper is process-wide: give it a process of its own.
		cmd := exec.Command(os.Args[0], "-test.run=^TestSessionACPStopIgnoresAnUnreapedZombieOfItsGroup$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), env+"=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
			t.Fatalf("subreaper run: %v\n%s", err, out)
		}
		return
	}
	// Inherit orphans as PID 1 does; Go, like Coop, reaps only what it starts.
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatalf("become a subreaper: %v", err)
	}
	memberFile := filepath.Join(t.TempDir(), "member")
	cmd := exec.Command("sh", "-c", `
		sleep 60 </dev/null >/dev/null 2>&1 &
		echo $! > "$1"
		exec cat >/dev/null
	`, "fixture", memberFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process, err := startSessionACPProcess(cmd)
	if err != nil {
		t.Fatal(err)
	}
	process.stopGrace = time.Second
	wait.ForFile(t, memberFile)
	data, err := os.ReadFile(memberFile)
	if err != nil {
		t.Fatal(err)
	}
	member, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("member pid %q: %v", data, err)
	}
	defer func() { _, _ = syscall.Wait4(member, nil, 0, nil) }()

	if err := process.stop(); err != nil {
		t.Fatalf("stop ACP process with a zombie in its group: %v", err)
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(member), "stat"))
	if err != nil {
		t.Fatalf("the killed member must stay an unreaped zombie: %v", err)
	}
	state, group, ok := procStatStateAndGroup(stat)
	if !ok || state != 'Z' || group != cmd.Process.Pid {
		t.Fatalf("member stat = %q; want a zombie of group %d", stat, cmd.Process.Pid)
	}
	if syscall.Kill(-cmd.Process.Pid, 0) != nil {
		t.Fatal("kill(-pgid, 0) no longer sees the zombie; this test proves nothing")
	}
	if sessionACPGroupAlive(cmd.Process.Pid) {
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

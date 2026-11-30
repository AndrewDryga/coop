//go:build linux

package zombiegroup

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

const subreaperEnv = "COOP_TEST_ZOMBIEGROUP_SUBREAPER"

// InSubreaper re-runs the calling test in a process of its own that inherits orphans as PID 1
// does (the subreaper flag is process-wide), and reports whether this is that process. On false the
// caller returns at once: the re-run passed, or this test has failed with its output.
func InSubreaper(t *testing.T) bool {
	t.Helper()
	if os.Getenv(subreaperEnv) == "1" {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			t.Fatalf("become a subreaper: %v", err)
		}
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), subreaperEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
		t.Fatalf("subreaper run: %v\n%s", err, out)
	}
	return false
}

// Command returns an unstarted shell that leads a new process group, starts one more member in it,
// and then reads its stdin until that closes. Once the shell runs, member returns the member's pid.
func Command(t *testing.T) (cmd *exec.Cmd, member func() int) {
	t.Helper()
	memberFile := filepath.Join(t.TempDir(), "member")
	cmd = exec.Command("sh", "-c", `
		sleep 60 </dev/null >/dev/null 2>&1 &
		echo $! > "$1"
		exec cat >/dev/null
	`, "fixture", memberFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, func() int {
		t.Helper()
		wait.ForFile(t, memberFile)
		data, err := os.ReadFile(memberFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatalf("member pid %q: %v", data, err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			_, _ = syscall.Wait4(pid, nil, 0, nil)
		})
		return pid
	}
}

// RequireZombie fails the test unless member is an unreaped zombie of group pgid that
// kill(-pgid, 0) still finds, so a check that then reads the group gone has ignored it.
func RequireZombie(t *testing.T, member, pgid int) {
	t.Helper()
	if !Zombie(member, pgid) {
		stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(member), "stat"))
		t.Fatalf("member stat = %q (%v); want an unreaped zombie of group %d", stat, err, pgid)
	}
	if syscall.Kill(-pgid, 0) != nil {
		t.Fatal("kill(-pgid, 0) no longer sees the zombie; this test proves nothing")
	}
}

// Zombie reports whether member is a zombie of group pgid.
func Zombie(member, pgid int) bool {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(member), "stat"))
	if err != nil {
		return false
	}
	// comm may hold spaces or ')', so the fields start after the last ')'.
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	return len(fields) >= 3 && string(fields[0]) == "Z" && string(fields[2]) == strconv.Itoa(pgid)
}

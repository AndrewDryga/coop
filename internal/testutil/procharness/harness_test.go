package procharness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func TestLayoutCacheMatchesUserCacheDirContract(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(layout.Root, "xdg", "cache")
	if runtime.GOOS == "darwin" {
		want = filepath.Join(layout.Home, "Library", "Caches")
	}
	if layout.XDGCache != want {
		t.Fatalf("cache root = %q, want %q", layout.XDGCache, want)
	}
}

func TestEnvironmentStartsEmptyAndOwnsState(t *testing.T) {
	t.Setenv("COOP_AMBIENT_SENTINEL", "must-not-leak")
	t.Setenv("OPENAI_API_KEY", "must-not-leak")

	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env, err := Environment(layout, map[string]string{
		"PATH":         layout.Bin,
		"COOP_RUNTIME": filepath.Join(layout.Bin, "runtime"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := envMap(env)
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "TMPDIR", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM"} {
		if got[key] == "" {
			t.Errorf("%s is not test-owned", key)
		}
	}
	for _, key := range []string{"COOP_AMBIENT_SENTINEL", "OPENAI_API_KEY", "SSH_AUTH_SOCK", "HTTPS_PROXY"} {
		if _, ok := got[key]; ok {
			t.Errorf("ambient %s leaked into isolated environment", key)
		}
	}
	if got["HOME"] != layout.Home || got["TMPDIR"] != layout.Tmp {
		t.Fatalf("state roots = HOME %q TMPDIR %q, want %q and %q", got["HOME"], got["TMPDIR"], layout.Home, layout.Tmp)
	}
	// The daily sweep is stamped done where Coop reads it (its state folder), so no child starts
	// one; a stamp in the config folder works only while Coop still moves old records across.
	for _, marker := range []string{"temp-reap", "temp-reap-apple"} {
		if _, err := os.Stat(filepath.Join(layout.XDGState, "coop", marker)); err != nil {
			t.Errorf("a daily sweep marker is not in the state folder: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(layout.XDGConfig, "coop", "temp-reap")); !os.IsNotExist(err) {
		t.Errorf("a daily sweep marker sits in the config folder (stat err %v)", err)
	}
}

// A child's commit starts no git maintenance: since git 2.47 it runs in the background after the
// commit returns and keeps writing in the repository a test then reads.
func TestChildCommitsStartNoMaintenance(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env, err := Environment(layout, map[string]string{"PATH": os.Getenv("PATH")})
	if err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(t.TempDir(), "trace")
	env = append(env, "GIT_TRACE="+trace)
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=T", "commit", "-q", "--allow-empty", "-m", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = layout.Repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "commit") {
		t.Fatalf("GIT_TRACE recorded no commit, so this check proves nothing:\n%s", data)
	}
	if strings.Contains(string(data), "maintenance") {
		t.Fatalf("a child's commit started git maintenance:\n%s", data)
	}
}

func TestEnvironmentRejectsUnlistedExtensions(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"OPENAI_API_KEY", "HTTPS_PROXY", "GIT_CONFIG_COUNT", "COOP_UNSCOPED_TEST_KNOB"} {
		if _, err := Environment(layout, map[string]string{key: "must-not-enter"}); err == nil {
			t.Errorf("Environment accepted unlisted key %s", key)
		}
	}
}

func TestCanonicalUnderRootRejectsEscapesAndSymlinks(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	owned := filepath.Join(layout.State, "owned.json")
	if err := os.WriteFile(owned, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := CanonicalUnderRoot(layout.Root, owned); err != nil || got != owned {
		t.Fatalf("owned path = (%q, %v), want (%q, nil)", got, err, owned)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("no\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := CanonicalUnderRoot(layout.Root, outside); err == nil {
		t.Fatal("outside path was accepted")
	}
	link := filepath.Join(layout.State, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := CanonicalUnderRoot(layout.Root, link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink error = %v, want explicit rejection", err)
	}
}

func TestRunDeadlineReapsTheProcessGroup(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pids := filepath.Join(layout.State, "pids")
	script := fmt.Sprintf("trap '' TERM; sleep 30 & child=$!; printf '%%s %%s\\n' $$ $child > %s; wait", shellQuote(pids))
	process, err := Start(Command{
		Path:      "/bin/sh",
		Args:      []string{"-c", script},
		Dir:       layout.Root,
		Env:       []string{"PATH=/usr/bin:/bin"},
		KillGrace: 50 * time.Millisecond,
		MaxOutput: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	// Wait for the trap and the background sleep to actually be set up before cancelling: a
	// fixed wall-clock budget for shell startup itself can slip under host contention (the pids
	// file silently never gets written, which is the flake this hardens), so key off the file
	// the script writes once it's ready instead of a duration.
	data := awaitFileContent(t, pids)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := process.Wait(ctx)
	if result.Err == nil || ctx.Err() == nil {
		t.Fatalf("Run deadline = %v (context %v), want cancellation", result.Err, ctx.Err())
	}
	for _, field := range strings.Fields(data) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		awaitGone(t, pid)
	}
}

// A deadline says what was still running when it struck: the stalled step is the finding, and the
// kill that follows erases it. A deliberate cancellation explains nothing.
func TestRunDeadlineNamesWhatWasStillRunning(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A provider's argv can carry a whole prompt: the row names the process without pasting it.
	prompt := strings.Repeat("p", 4096)
	command := Command{Path: "/bin/sh", Args: []string{"-c", "sleep 30; :", prompt}, Dir: layout.Root,
		Env: []string{"PATH=/usr/bin:/bin"}, KillGrace: 50 * time.Millisecond, MaxOutput: 1024}
	const heading = "still running at the deadline (pid ppid pgid stat elapsed command)"
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	result := Run(ctx, command)
	if !errors.Is(result.Err, context.DeadlineExceeded) || !strings.Contains(result.Err.Error(), heading) ||
		!strings.Contains(result.Err.Error(), "sleep 30") || strings.Contains(result.Err.Error(), prompt) {
		t.Fatalf("deadline result = %.2000v, want the deadline and what was still running, cut short", result.Err)
	}
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if result := Run(cancelled, command); result.Err == nil || strings.Contains(result.Err.Error(), heading) {
		t.Fatalf("cancelled result = %v, want the cancellation alone", result.Err)
	}
}

// A provider started under setsid leaves the run's process group, and a stalled step can be waiting
// on exactly it (a pipe it still holds open). The deadline report names the run's descendants in
// other groups too, and nothing outside the run.
func TestDescribeGroupNamesDescendantsThatLeftTheGroup(t *testing.T) {
	if os.Getenv("PROCHARNESS_OWN_GROUP") == "1" {
		// The helper: leave the group, then wait to be listed. Outside the group no kill aimed at it
		// reaches it, so it leaves when its parent does: a test that fails early leaks nothing.
		parent := os.Getppid()
		if err := syscall.Setpgid(0, 0); err != nil {
			os.Exit(2)
		}
		for end := time.Now().Add(time.Minute); time.Now().Before(end) && os.Getppid() == parent; {
			time.Sleep(20 * time.Millisecond)
		}
		os.Exit(0)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "child")
	leader := exec.Command("/bin/sh", "-c", `"$1" -test.run='^TestDescribeGroupNamesDescendantsThatLeftTheGroup$' & printf '%s\n' "$!" > "$2"; wait`,
		"sh", self, ready)
	leader.Env = append(os.Environ(), "PROCHARNESS_OWN_GROUP=1")
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	pid, child := leader.Process.Pid, 0
	t.Cleanup(func() {
		if child > 0 {
			_ = syscall.Kill(-child, syscall.SIGKILL)
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = leader.Process.Wait()
	})
	child, err = strconv.Atoi(strings.TrimSpace(awaitFileContent(t, ready)))
	if err != nil || child <= 0 || child == pid {
		t.Fatalf("invalid helper PID %d (%v)", child, err)
	}
	const heading = "still running"
	listed := func(report string, p int) bool {
		for _, row := range strings.Split(report, "\n") {
			if fields := strings.Fields(row); len(fields) > 0 && fields[0] == strconv.Itoa(p) {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		group, err := syscall.Getpgid(child)
		if err == nil && group == child {
			break // the helper has left the leader's group
		}
		if time.Now().After(deadline) {
			t.Fatalf("the helper never left the group: pgid %d, %v", group, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	report := describeGroup(pid, heading)
	if !listed(report, pid) || !listed(report, child) {
		t.Fatalf("report = %q, want the leader %d and its departed child %d", report, pid, child)
	}
	if listed(report, os.Getpid()) {
		t.Fatalf("report = %q names the test process, which is not part of the run", report)
	}
}

func TestStartSignalGroupAndWait(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(layout.State, "ready")
	script := fmt.Sprintf("trap 'exit 130' INT; : > %s; while :; do sleep 1; done", shellQuote(ready))
	process, err := Start(Command{
		Path: "/bin/sh", Args: []string{"-c", script}, Dir: layout.Root,
		Env: []string{"PATH=/usr/bin:/bin"}, KillGrace: 50 * time.Millisecond, MaxOutput: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("managed process did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := process.SignalGroup(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := process.Wait(ctx)
	if result.Err != nil || result.ExitCode != 130 {
		t.Fatalf("signaled managed process = exit %d, err %v", result.ExitCode, result.Err)
	}
	if again := process.Cleanup(); again.ExitCode != result.ExitCode || again.Err != result.Err {
		t.Fatalf("idempotent cleanup = %#v, want %#v", again, result)
	}
	if ProcessAlive(process.PID()) {
		t.Fatalf("managed process %d survived Wait", process.PID())
	}
}

func TestRunDeadlineKillsDescendantAfterLeaderExits(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pids := filepath.Join(layout.State, "leader-first-pids")
	childScript := "trap '' TERM; while :; do sleep 1; done"
	script := fmt.Sprintf("trap 'exit 0' TERM; /bin/sh -c %s & child=$!; printf '%%s %%s\\n' $$ $child > %s; while :; do sleep 1; done", shellQuote(childScript), shellQuote(pids))
	process, err := Start(Command{
		Path: "/bin/sh", Args: []string{"-c", script}, Dir: layout.Root,
		Env: []string{"PATH=/usr/bin:/bin"}, KillGrace: 50 * time.Millisecond, MaxOutput: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer process.Cleanup()
	// Wait for the leader's trap and its descendant to actually be set up before cancelling:
	// a fixed wall-clock budget for shell startup itself can slip under host contention (the
	// pids file silently never gets written) — the same flake TestRunDeadlineReapsTheProcessGroup
	// hardened, just with a larger 200ms budget that makes it rarer, not immune. Key off the file
	// the script writes once it's ready instead of a duration.
	data := awaitFileContent(t, pids)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := process.Wait(ctx)
	if result.Err == nil || ctx.Err() == nil {
		t.Fatalf("Run deadline = %v (context %v), want cancellation", result.Err, ctx.Err())
	}
	for _, field := range strings.Fields(data) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		awaitGone(t, pid)
	}
}

func TestRunWithEmptyEnvironmentDoesNotInherit(t *testing.T) {
	t.Setenv("COOP_AMBIENT_SENTINEL", "leaked")
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	result := Run(context.Background(), Command{
		Path: "/bin/sh", Args: []string{"-c", `printf '%s' "${COOP_AMBIENT_SENTINEL-unset}"`},
		Dir: layout.Root, Env: nil, MaxOutput: 1024,
	})
	if result.Err != nil || result.ExitCode != 0 || result.Stdout != "unset" {
		t.Fatalf("empty environment run = exit %d err %v stdout %q", result.ExitCode, result.Err, result.Stdout)
	}
}

// A Terminal command reads a terminal and still has its output captured; any other reads none.
func TestRunGivesATerminalInputOnlyWhenAsked(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, terminal := range []bool{true, false} {
		result := Run(context.Background(), Command{
			Path: "/bin/sh", Args: []string{"-c", `if [ -t 0 ]; then printf terminal; else printf none; fi`},
			Dir: layout.Root, MaxOutput: 1024, Terminal: terminal,
		})
		want := map[bool]string{true: "terminal", false: "none"}[terminal]
		if result.Err != nil || result.ExitCode != 0 || result.Stdout != want {
			t.Fatalf("Terminal=%v run = exit %d err %v stdout %q, want %q", terminal, result.ExitCode, result.Err, result.Stdout, want)
		}
	}
}

func TestRunRejectsSuccessfulLeaderThatLeavesAChild(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(layout.State, "orphan-pid")
	childScript := fmt.Sprintf("trap '' HUP TERM; echo $$ > %s; while :; do sleep 1; done", shellQuote(pidFile))
	parentScript := fmt.Sprintf("/bin/sh -c %s & while [ ! -s %s ]; do sleep 0.01; done", shellQuote(childScript), shellQuote(pidFile))
	result := Run(context.Background(), Command{
		Path: "/bin/sh", Args: []string{"-c", parentScript}, Dir: layout.Root,
		Env: []string{"PATH=/usr/bin:/bin"}, MaxOutput: 1024,
	})
	if result.Err == nil || !strings.Contains(result.Err.Error(), "survived leader exit") {
		t.Fatalf("Run orphan result = exit %d, err %v", result.ExitCode, result.Err)
	}
	// The survivor's identity is the whole finding: a bare "the group survived" sent one real
	// investigation home empty-handed, because the straggler is gone by the time anyone looks.
	// The row must name the process AND its parent, so an orphan reads as one.
	for _, want := range []string{
		"survivors (pid ppid pgid stat elapsed command)",
		strconv.Itoa(result.PID), // the row is filtered by group, so the leader's pid must appear in it
		"sleep",
	} {
		if !strings.Contains(result.Err.Error(), want) {
			t.Errorf("survivor diagnostic %q does not report %q", result.Err, want)
		}
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	awaitGone(t, pid)
}

func TestOpenRegularFileRejectsSymlinksAndHardlinks(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	owned := filepath.Join(layout.State, "owned")
	if err := os.WriteFile(owned, []byte("owned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := OpenRegularFile(layout.Root, owned, os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	link := filepath.Join(layout.State, "symlink")
	if err := os.Symlink(owned, link); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenRegularFile(layout.Root, link, os.O_RDONLY); err == nil {
		f.Close()
		t.Fatal("symlinked control file was accepted")
	}
	hardlink := filepath.Join(layout.State, "hardlink")
	if err := os.Link(owned, hardlink); err != nil {
		t.Skipf("hardlink unavailable: %v", err)
	}
	if f, err := OpenRegularFile(layout.Root, hardlink, os.O_RDONLY); err == nil {
		f.Close()
		t.Fatal("multiply-linked control file was accepted")
	}
}

func TestRunBoundsCapturedOutput(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	result := Run(context.Background(), Command{
		Path: "/bin/sh", Args: []string{"-c", "printf 1234567890; printf abcdefghij >&2"},
		Dir: layout.Root, Env: []string{"PATH=/usr/bin:/bin"}, MaxOutput: 8,
	})
	if result.Err != nil || result.ExitCode != 0 {
		t.Fatalf("Run = exit %d, err %v", result.ExitCode, result.Err)
	}
	if len(result.Stdout) != 8 || len(result.Stderr) != 8 || !result.StdoutTruncated || !result.StderrTruncated {
		t.Fatalf("bounded output = stdout %q/%v stderr %q/%v", result.Stdout, result.StdoutTruncated, result.Stderr, result.StderrTruncated)
	}
}

func envMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, item := range env {
		key, value, ok := strings.Cut(item, "=")
		if ok {
			out[key] = value
		}
	}
	return out
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func awaitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for ProcessAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ProcessAlive(pid) {
		t.Errorf("process %d survived group cleanup", pid)
	}
}

// awaitFileContent polls for a file a fixture writes once some earlier setup (e.g. installing a
// trap) has actually happened, so a deadline test can key off that event instead of guessing how
// long setup takes — a fixed wall-clock budget for it is exactly what host contention can blow
// through, racing the fixture against the deadline it's supposed to trigger. Existing-but-still-
// empty (its writer's open/truncate having outrun its write) isn't ready either, so this polls
// for non-empty content and returns it.
func awaitFileContent(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not written in time", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The live probes remove Config and publish a credential vault there by rename, so the layout must
// leave that directory empty; the mandatory conf file lives with the other state files instead.
func TestNewLayoutKeepsConfigEmptyForVaultPublication(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(layout.Config); err != nil || len(entries) != 0 {
		t.Fatalf("Config after NewLayout = %v, %v; want an empty directory", entries, err)
	}
	if err := os.Remove(layout.Config); err != nil {
		t.Fatalf("Config must be removable for vault publication: %v", err)
	}
	if info, err := os.Stat(layout.Conf); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("Conf = %v, %v; want an existing regular file", info, err)
	}
	env, err := Environment(layout, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "COOP_CONF=" + layout.Conf
	found := false
	for _, kv := range env {
		found = found || kv == want
	}
	if !found {
		t.Fatalf("environment lacks %s: %v", want, env)
	}
}

// A leader that exits cleanly, leaving nothing behind, must never be reported as a leak. A leader
// is a member of its own group and remains there as a zombie until it is reaped, so asking in two
// steps whether the group survived and then who survived can get two different answers.
//
// That is a CLEANUP assertion, so the same race could equally report success while a descendant
// genuinely survived. Repeats because a race proven once is proven by luck.
func TestRunDoesNotReportALeakWhenTheLeaderSimplyExits(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		result := Run(context.Background(), Command{
			Path: "/bin/sh", Args: []string{"-c", "exit 0"}, Dir: layout.Root,
			Env: []string{"PATH=/usr/bin:/bin"}, MaxOutput: 1024,
		})
		if result.ExitCode != 0 || result.Err != nil {
			t.Fatalf("run %d of a leader that left nothing behind: exit %d, err %v", i+1, result.ExitCode, result.Err)
		}
	}
}

// The survivor listing excludes the leader, because the leader being in its own group makes it no
// survivor. Proven on a real group leader with a real child, so neither side of the comparison is
// hypothetical.
func TestGroupSurvivorsExcludeTheLeaderItself(t *testing.T) {
	// Publish the one child before listing. A second foreground sleep can start between
	// the two snapshots and hide the removed leader in their row counts.
	ready := filepath.Join(t.TempDir(), "child")
	leader := exec.Command("/bin/sh", "-c", `sleep 300 & printf '%s\n' "$!" > "$1"; wait`, "sh", ready)
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	pid := leader.Process.Pid
	defer func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = leader.Process.Wait()
	}()

	child := strings.TrimSpace(awaitFileContent(t, ready))
	if childPID, err := strconv.Atoi(child); err != nil || childPID <= 0 || childPID == pid {
		t.Fatalf("invalid fixture child PID %q", child)
	}
	table, err := readProcesses()
	if err != nil {
		t.Fatal(err)
	}
	withLeader := boundedRows(table.group(pid, true))
	withoutLeader, err := groupSurvivors(pid, readProcesses, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		rows []string
		want []string
	}{
		{"with leader", withLeader, []string{strconv.Itoa(pid), child}},
		{"without leader", withoutLeader, []string{child}},
	} {
		if len(tc.rows) != len(tc.want) {
			t.Errorf("%s = %v, want exactly PIDs %v", tc.name, tc.rows, tc.want)
		}
		for _, want := range tc.want {
			found := false
			for _, row := range tc.rows {
				fields := strings.Fields(row)
				found = found || len(fields) > 0 && fields[0] == want
			}
			if !found {
				t.Errorf("%s = %v, missing PID %s", tc.name, tc.rows, want)
			}
		}
	}
}

// The stat column is how the survivor check tells a process on its way out from one that is running.
// `?E` and `?NE` are what macOS printed for the survivors that once failed a gate while they were
// still exiting; Z is a zombie on both systems.
func TestExitingIsReadFromTheStatColumn(t *testing.T) {
	for stat, want := range map[string]bool{
		"Z": true, "Z+": true, "?E": true, "?NE": true,
		"S": false, "Ss": false, "S+": false, "Ss+": false, "Sl": false, "SN": false, "S<": false,
		"R": false, "R+": false, "U": false, "I": false, "T": false,
	} {
		if got := (processRow{stat: stat}).exiting(); got != want {
			t.Errorf("stat %q: exiting = %v, want %v", stat, got, want)
		}
	}
}

// groupRow is a process in the group led by pgid, as one reading of the process table shows it.
func groupRow(pid, pgid int, stat string) processRow {
	return processRow{pid: pid, ppid: 1, pgid: pgid, stat: stat, line: fmt.Sprintf("%d 1 %d %s 00:01 docker", pid, pgid, stat)}
}

// stagedTables returns a table reader that plays back one table per reading, the last again once they
// run out, and counts the readings. It is how the table changes while a survivor check waits, which
// no real process can be made to do on cue.
func stagedTables(tables ...processTable) (read func() (processTable, error), reads *int) {
	reads = new(int)
	return func() (processTable, error) {
		table := tables[min(*reads, len(tables)-1)]
		*reads++
		return table, nil
	}, reads
}

// A survivor that is only exiting is a process leaving, not a leak: the leader can exit before the rest
// of its group has finished, and a host under heavy load once showed the survivor check the ?E rows
// below, mid-exit. It waits for those, for a bounded time. A process that is alive is a survivor on
// the first reading, with no wait: the grace is never a delay on a real leak.
func TestGroupSurvivorsWaitForExitingProcessesOnly(t *testing.T) {
	const leader = 71054
	exiting := processTable{groupRow(leader, leader, "Z"), groupRow(71111, leader, "?E"), groupRow(71118, leader, "?NE")}
	gone := processTable{groupRow(leader, leader, "Z")} // the leader is no survivor, whatever its state
	running := processTable{groupRow(71111, leader, "?E"), groupRow(71200, leader, "S")}
	const patient = 10 * time.Second // never used up: each case that has it returns long before

	t.Run("exiting processes that leave are no survivors", func(t *testing.T) {
		read, reads := stagedTables(exiting, exiting, gone)
		survivors, err := groupSurvivors(leader, read, patient)
		if err != nil || len(survivors) != 0 || *reads != 3 {
			t.Fatalf("survivors = %q, err %v after %d readings; want none, found by waiting for the third", survivors, err, *reads)
		}
	})

	t.Run("exiting processes that stay are reported when the wait is over", func(t *testing.T) {
		const grace = 50 * time.Millisecond
		read, _ := stagedTables(exiting)
		start := time.Now()
		survivors, err := groupSurvivors(leader, read, grace)
		if err != nil || len(survivors) != 2 || time.Since(start) < grace {
			t.Fatalf("survivors = %q, err %v after %v; want both exiting processes, after the whole %v", survivors, err, time.Since(start), grace)
		}
		for _, want := range []string{"71111 1 71054 ?E", "71118 1 71054 ?NE"} {
			if !strings.Contains(strings.Join(survivors, "\n"), want) {
				t.Errorf("survivors %q do not report %q", survivors, want)
			}
		}
	})

	t.Run("a running process is reported on the first reading", func(t *testing.T) {
		read, reads := stagedTables(running, gone)
		survivors, err := groupSurvivors(leader, read, patient)
		if err != nil || len(survivors) != 2 || *reads != 1 {
			t.Fatalf("survivors = %q, err %v after %d readings; want the exiting and the running process from one reading", survivors, err, *reads)
		}
		if !strings.Contains(survivors[1], "71200 1 71054 S") {
			t.Errorf("survivors %q do not report the running process", survivors)
		}
	})

	t.Run("an unreadable table is reported, not waited out", func(t *testing.T) {
		readings := 0
		read := func() (processTable, error) {
			readings++
			if readings == 1 {
				return exiting, nil
			}
			return nil, errors.New("ps failed")
		}
		survivors, err := groupSurvivors(leader, read, patient)
		if err == nil || len(survivors) != 0 || readings != 2 {
			t.Fatalf("survivors = %q, err %v after %d readings; want the read error at the second", survivors, err, readings)
		}
	})
}

// listedRow is pid's row in a fresh reading of the process table.
func listedRow(t *testing.T, pid int) (processRow, bool) {
	t.Helper()
	table, err := readProcesses()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range table {
		if row.pid == pid {
			return row, true
		}
	}
	return processRow{}, false
}

// The same case with real processes, through Run: a child that has exited and not yet been reaped is a
// zombie in the leader's group, and the leader exiting first must not read as a leak while the child is
// being reaped. This test is the child's parent, so the zombie stays until the test reaps it. The
// leader is the running process, and is not exiting.
func TestRunWaitsForAnExitingProcessToBeReaped(t *testing.T) {
	layout, err := NewLayout(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	leader, err := Start(Command{
		Path: "/bin/sh", Args: []string{"-c", "exec sleep 30"}, Dir: layout.Root,
		Env: []string{"PATH=/usr/bin:/bin"}, KillGrace: 50 * time.Millisecond, MaxOutput: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Cleanup()
	child := exec.Command("/bin/sh", "-c", "exit 0")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: leader.PID()} // born into the leader's group
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Wait() }()
	wait.For(t, "the finished child to be listed in the leader's group as exiting", func() bool {
		row, listed := listedRow(t, child.Process.Pid)
		return listed && row.pgid == leader.PID() && row.exiting()
	})
	if row, listed := listedRow(t, leader.PID()); !listed || row.exiting() {
		t.Fatalf("running leader %d is listed = %v with stat %q, want a listed process that is not exiting", leader.PID(), listed, row.stat)
	}

	if err := leader.SignalGroup(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
	defer cancel()
	results := make(chan Result, 1)
	go func() { results <- leader.Wait(ctx) }()
	// Hold the zombie while the leader goes, then reap it. A check that looked once, as this one used
	// to, finds it and reports a leak. A host too slow to look within the hold passes without proving
	// the wait, which is the only way this test can pass wrongly.
	time.Sleep(300 * time.Millisecond)
	_ = child.Wait()
	if result := <-results; result.Err != nil {
		t.Fatalf("a leader that exited before its child was reaped = %v, want no survivors", result.Err)
	}
}

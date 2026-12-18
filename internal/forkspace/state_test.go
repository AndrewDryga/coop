package forkspace

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/testutil/starttoken"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

func TestForkStateRootAndFilesAreOwnerOnly(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(LockPath(repo, "perf"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(LockPath(repo, "perf"), 0o644); err != nil {
		t.Fatal(err)
	}

	unlock, err := LockState(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := WriteWorkerState(repo, "perf", WorkerState{Pid: 2147483646, Token: starttoken.Stale(), Generation: testWorkerGeneration}); err != nil {
		t.Fatal(err)
	}
	assertForkStatePerm(t, StateDir(repo), 0o700)
	assertForkStatePerm(t, LockPath(repo, "perf"), 0o600)
	assertForkStatePerm(t, PidPath(repo, "perf"), 0o600)
}

// coop fork stop prints the note a detached start leaves, for a person to paste, so only a one-line
// command that continues this fork's loop is ever read back. A start whose note cannot be written
// leaves no note at all: the stop must not repeat an earlier run's command.
func TestWorkerContinueNoteHoldsOnlyThisForksCommand(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	const command = "coop fork perf claude --loop --tasks /repo/web/.agent/tasks --egress filtered"
	if err := WriteWorkerContinue(repo, "perf", command); err != nil {
		t.Fatal(err)
	}
	assertForkStatePerm(t, filepath.Join(StateDir(repo), "perf.continue"), 0o600)
	if got := ReadWorkerContinue(repo, "perf"); got != command {
		t.Fatalf("ReadWorkerContinue = %q, want %q", got, command)
	}
	if got := ReadWorkerContinue(repo, "other"); got != "" {
		t.Errorf("another fork read the note %q", got)
	}
	for _, planted := range []string{"coop fork other claude --loop\n", "coop fork perf claude --loop\x1b[2J\n", "rm -rf ~\n"} {
		if err := os.WriteFile(filepath.Join(StateDir(repo), "perf.continue"), []byte(planted), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := ReadWorkerContinue(repo, "perf"); got != "" {
			t.Errorf("ReadWorkerContinue over %q = %q, want nothing", planted, got)
		}
	}
	if err := WriteWorkerContinue(repo, "perf", command); err != nil {
		t.Fatal(err)
	}
	if err := WriteWorkerContinue(repo, "perf", ""); err == nil {
		t.Error("WriteWorkerContinue took an empty command")
	}
	if got := ReadWorkerContinue(repo, "perf"); got != "" {
		t.Errorf("a refused note left the earlier one, %q", got)
	}
	if err := RemoveWorkerContinue(repo, "perf"); err != nil {
		t.Errorf("removing a note that is not there = %v", err)
	}
}

func TestForkStateRootRefusesUnsafeEntries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, string)
	}{
		{
			name: "symlink",
			setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Symlink(t.TempDir(), path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "regular file",
			setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("not a directory\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "project")
			if err := os.MkdirAll(filepath.Dir(recordsPath(repo)), 0o700); err != nil {
				t.Fatal(err)
			}
			// At the records folder's name, which a first look would otherwise make.
			tc.setup(t, recordsPath(repo))
			if _, err := LockState(repo, "perf"); err == nil {
				t.Fatal("unsafe fork state root was accepted")
			}
		})
	}
}

func assertForkStatePerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %04o, want %04o", path, got, want)
	}
}

// Fork records live in coop's private state folder, one folder per project keyed by its real path,
// never in the forks folder a box can reach.
func TestForkStatePaths(t *testing.T) {
	root, err := PrivateStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	repo := "/home/me/proj"
	want := filepath.Join(root, "forks", fmt.Sprintf("%x", sha256.Sum256([]byte(repo))))
	if got := StateDir(repo); got != want {
		t.Errorf("StateDir = %q, want %q", got, want)
	}
	if got := LogPath(repo, "perf"); got != filepath.Join(want, "perf.log") {
		t.Errorf("LogPath = %q", got)
	}
	if got := PidPath(repo, "perf"); got != filepath.Join(want, "perf.pid") {
		t.Errorf("PidPath = %q", got)
	}
	if StateDir("/home/me/other") == want {
		t.Error("two projects share one record folder")
	}
}

func TestForkRunningPid(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	// No pidfile → 0, and nothing holds the fork.
	if got := RunningPid(repo, "perf"); got != 0 {
		t.Errorf("RunningPid(no file) = %d, want 0", got)
	}
	if NeedsStop(repo, "perf") {
		t.Error("a fork without a lifecycle record must not need stop")
	}
	if pid, held := StateOwner(repo, "perf"); pid != 0 || held {
		t.Errorf("StateOwner(no file) = (%d, %v), want (0, false)", pid, held)
	}
	// Unsupported state is retained as lifecycle authority but never decoded into a running PID.
	unsupported := []byte(strconv.Itoa(os.Getpid()))
	if err := os.WriteFile(PidPath(repo, "perf"), unsupported, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := RunningPid(repo, "perf"); got != 0 {
		t.Errorf("RunningPid(malformed state) = %d, want 0", got)
	}
	if !NeedsStop(repo, "perf") {
		t.Error("unsupported state must keep the destructive-operation guard held")
	}
	if pid, held := StateOwner(repo, "perf"); pid != 0 || !held {
		t.Errorf("StateOwner(malformed state) = (%d, %v), want (0, true)", pid, held)
	}
	if got, err := os.ReadFile(PidPath(repo, "perf")); err != nil || string(got) != string(unsupported) {
		t.Fatalf("unsupported state changed = %q, %v; want exact %q", got, err, unsupported)
	}
	// A record with no start token holds the fork too, even though its pid is missing here: without
	// the token nothing says which kernel that pid was read on.
	tokenless := []byte(testOwnerHeader + "2147483646\n")
	if err := os.WriteFile(PidPath(repo, "tokenless"), tokenless, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := RunningPid(repo, "tokenless"); got != 0 {
		t.Errorf("RunningPid(no start token) = %d, want 0", got)
	}
	if pid, held := StateOwner(repo, "tokenless"); pid != 0 || !held {
		t.Errorf("StateOwner(no start token) = (%d, %v), want (0, true)", pid, held)
	}
	if got, err := os.ReadFile(PidPath(repo, "tokenless")); err != nil || !bytes.Equal(got, tokenless) || !NeedsStop(repo, "tokenless") {
		t.Fatalf("a record with no start token changed = %q, %v, or stopped needing stop; want exact %q", got, err, tokenless)
	}
	// A dead/out-of-range pid → 0, but its state remains until forkStop reaps any orphaned box.
	if err := os.WriteFile(PidPath(repo, "dead"), []byte(testOwnerHeader+"2147483646\n"+starttoken.Stale()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := RunningPid(repo, "dead"); got != 0 {
		t.Errorf("RunningPid(dead) = %d, want 0", got)
	}
	if !NeedsStop(repo, "dead") {
		t.Error("a dead worker's record must keep the destructive-operation guard held")
	}
	if pid, held := StateOwner(repo, "dead"); pid != 2147483646 || held {
		t.Errorf("StateOwner(dead) = (%d, %v), want (2147483646, false)", pid, held)
	}
	if !pathExists(PidPath(repo, "dead")) {
		t.Error("dead worker state must remain as the exact-label reap handle")
	}
	// A record naming this live process: running, held, and still in need of stop.
	if err := WritePid(repo, "live", os.Getpid(), testWorkerGeneration); err != nil {
		t.Fatal(err)
	}
	if got := RunningPid(repo, "live"); got != os.Getpid() {
		t.Errorf("RunningPid(live) = %d, want %d", got, os.Getpid())
	}
	if !NeedsStop(repo, "live") {
		t.Error("a live worker must keep the destructive-operation guard held")
	}
	if pid, held := StateOwner(repo, "live"); pid != os.Getpid() || !held {
		t.Errorf("StateOwner(live) = (%d, %v), want (%d, true)", pid, held, os.Getpid())
	}
}

// plantSocket leaves a Unix socket at path. t.TempDir holds the long test name, past Darwin's
// 104-byte socket path limit, so the socket is bound in a short folder and moved into place.
func plantSocket(path string) error {
	dir, err := os.MkdirTemp("", "coop-sock-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	bound := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", bound)
	if err != nil {
		return err
	}
	defer listener.Close()
	return os.Rename(bound, path)
}

// A box whose mount holds a fork's .coop folder can put anything at a lifecycle record's name. Every
// reader of the record refuses what Coop never writes there, at once, and says what it found: none
// waits on a FIFO, reads a device or reads past the limit, and the fork stays held until
// `coop fork stop`.
func TestWorkerStateReadersRefuseWhatIsNotARecord(t *testing.T) {
	for _, tc := range []struct {
		name  string
		found string
		plant func(path string) error
	}{
		{name: "FIFO with no writer", found: "a named pipe", plant: func(path string) error { return syscall.Mkfifo(path, 0o600) }},
		{name: "link to dev zero", found: "a link", plant: func(path string) error { return os.Symlink("/dev/zero", path) }},
		{name: "dangling link", found: "a link", plant: func(path string) error { return os.Symlink(path+".gone", path) }},
		{name: "folder", found: "a folder", plant: func(path string) error { return os.Mkdir(path, 0o700) }},
		{name: "socket", found: "a socket", plant: plantSocket},
		{name: "oversized file", found: fmt.Sprintf("%d bytes, larger than any record", workerStateLimit+1), plant: func(path string) error {
			record := testOwnerHeader + "2147483646\nlinux-proc-v1:1:2\n"
			return os.WriteFile(path, []byte(record+strings.Repeat(" ", workerStateLimit+1-len(record))), 0o600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "proj")
			if err := EnsureStateDir(repo); err != nil {
				t.Fatal(err)
			}
			path := PidPath(repo, "perf")
			if err := tc.plant(path); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if _, err := ReadWorkerState(repo, "perf"); !errors.Is(err, ErrNotAStateFile) || err.Error() != path+" is "+tc.found {
					t.Errorf("ReadWorkerState = %v, want %s is %s", err, path, tc.found)
				}
				if pid := RunningPid(repo, "perf"); pid != 0 {
					t.Errorf("RunningPid = %d, want 0", pid)
				}
				if pid, held := StateOwner(repo, "perf"); pid != 0 || !held {
					t.Errorf("StateOwner = (%d, %v), want (0, true)", pid, held)
				}
				if !NeedsStop(repo, "perf") {
					t.Error("a record co:op cannot read must keep the destructive-operation guard held")
				}
				if _, err := ConfirmWorker(repo, "perf"); !errors.Is(err, ErrNotAStateFile) {
					t.Errorf("ConfirmWorker = %v, want %s is %s", err, path, tc.found)
				}
				ClearPidIfMine(repo, "perf", testWorkerGeneration)
			}()
			select {
			case <-done:
			case <-time.After(wait.Deadline):
				t.Fatalf("the readers of a %s did not return within %v", tc.name, wait.Deadline)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) || after.Mode() != before.Mode() || after.Size() != before.Size() {
				t.Fatalf("the refused record changed: %v, %v", after, err)
			}
		})
	}
}

// A box whose mount holds a fork's .coop folder can plant anything at a lock's or a log's name.
// Taking the lock and opening the log refuse what is not their file at once and say what they
// found; neither follows a link to create, empty or tighten a file outside the forks tree.
func TestLockAndLogRefuseWhatIsNotTheirFile(t *testing.T) {
	for _, w := range []struct {
		name, file string
		quiet      bool // TryLockState reports no reason
		open       func(repo string) error
	}{
		{name: "LockState", file: "perf.lock", open: lockState},
		{name: "TryLockState", file: "perf.lock", quiet: true, open: tryLock},
		{name: "OpenLog", file: "perf.log", open: openLog},
	} {
		for _, p := range []struct {
			name, found string
			plant       func(path, outside string) error
		}{
			{name: "link to a file outside", found: "a link", plant: func(path, outside string) error { return os.Symlink(outside, path) }},
			{name: "link to a new file outside", found: "a link", plant: func(path, outside string) error { return os.Symlink(outside+".new", path) }},
			{name: "FIFO with no reader", found: "a named pipe", plant: func(path, _ string) error { return syscall.Mkfifo(path, 0o600) }},
			{name: "folder", found: "a folder", plant: func(path, _ string) error { return os.Mkdir(path, 0o700) }},
			{name: "socket", found: "a socket", plant: func(path, _ string) error { return plantSocket(path) }},
		} {
			t.Run(w.name+"/"+p.name, func(t *testing.T) {
				repo := filepath.Join(t.TempDir(), "proj")
				if err := EnsureStateDir(repo); err != nil {
					t.Fatal(err)
				}
				outside := filepath.Join(t.TempDir(), "user-file")
				writeModeFile(t, outside, "keep\n")
				untouched := treeState(t, filepath.Dir(outside))
				path := filepath.Join(StateDir(repo), w.file)
				if err := p.plant(path, outside); err != nil {
					t.Fatal(err)
				}
				planted, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- w.open(repo) }()
				select {
				case err = <-done:
				case <-time.After(wait.Deadline):
					t.Fatalf("%s over a %s did not return within %v", w.name, p.name, wait.Deadline)
				}
				if want := path + " is " + p.found; err == nil || (!w.quiet && (!errors.Is(err, ErrNotAStateFile) || err.Error() != want)) {
					t.Fatalf("%s over a %s = %v, want the refusal %s", w.name, p.name, err, want)
				}
				if after, err := os.Lstat(path); err != nil || !os.SameFile(planted, after) || after.Mode() != planted.Mode() || after.Size() != planted.Size() {
					t.Fatalf("the planted %s changed: %v, %v", p.name, after, err)
				}
				if after := treeState(t, filepath.Dir(outside)); !reflect.DeepEqual(after, untouched) {
					t.Fatalf("%s changed files outside the forks tree:\nbefore %v\nafter  %v", w.name, untouched, after)
				}
			})
		}
	}
}

// A restart keeps what the earlier runs printed, so coop fork logs still shows them, and starts its
// own with a plain line that says where it begins. The first run has no line to open with. The log
// is owner-only, whatever mode it had.
func TestOpenLogKeepsEarlierRunsAndTightensTheLog(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	if err := EnsureStateDir(repo); err != nil {
		t.Fatal(err)
	}
	run := func(output string) {
		t.Helper()
		f, err := OpenLog(repo, "perf")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(output); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	run("first run\n")
	if got, err := os.ReadFile(LogPath(repo, "perf")); err != nil || string(got) != "first run\n" {
		t.Fatalf("log after the first run = %q, %v; want its output alone", got, err)
	}
	if err := os.Chmod(LogPath(repo, "perf"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("second run\n")
	assertForkStatePerm(t, LogPath(repo, "perf"), 0o600)
	got, err := os.ReadFile(LogPath(repo, "perf"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != 4 || lines[0] != "first run" || lines[1] != "" || lines[3] != "second run" ||
		!IsLogRunStart(lines[2]) || !strings.HasPrefix(lines[2], "── Fork perf started again at ") {
		t.Fatalf("log = %q; want the first run, a blank line, the line that starts the second run, then its output", got)
	}
	if IsLogRunStart("Fork perf is ready to merge") || IsLogRunStart("✗ Fork perf started again") {
		t.Error("an ordinary loop line reads as the start of a run")
	}
}

// A fork made new has no log, so a loop that restarts never shows the output of an earlier fork of the
// same name as its own. A log that is not there is no error.
func TestRemoveLogLeavesANewForkWithoutOne(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	if err := RemoveLog(repo, "perf"); err != nil {
		t.Fatalf("RemoveLog with no records folder = %v, want none", err)
	}
	if err := EnsureStateDir(repo); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLog(repo, "perf"); err != nil {
		t.Fatalf("RemoveLog with no log = %v, want none", err)
	}
	writeModeFile(t, LogPath(repo, "perf"), "an earlier fork's output\n")
	writeModeFile(t, AttemptMarksPath(LogPath(repo, "perf")), `{"offset":0,"task":"old-task"}`+"\n")
	writeModeFile(t, LogPath(repo, "other"), "another fork's output\n")
	if err := RemoveLog(repo, "perf"); err != nil {
		t.Fatal(err)
	}
	if pathExists(LogPath(repo, "perf")) {
		t.Error("RemoveLog left the log")
	}
	if pathExists(AttemptMarksPath(LogPath(repo, "perf"))) {
		t.Error("RemoveLog left the log's attempt marks")
	}
	if got, err := os.ReadFile(LogPath(repo, "other")); err != nil || string(got) != "another fork's output\n" {
		t.Errorf("RemoveLog changed another fork's log: %q, %v", got, err)
	}
	f, err := OpenLog(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("new fork\n"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(LogPath(repo, "perf")); err != nil || string(got) != "new fork\n" {
		t.Fatalf("log of the new fork = %q, %v; want only its own output", got, err)
	}
}

// A child whose start died before its record still writes through that start's open of the log.
// Its refusal must land after a newer start's output, not over it.
func TestOpenLogEarlierOpenAppendsAfterANewerStart(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	earlier, err := OpenLog(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	defer earlier.Close()
	newer, err := OpenLog(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Close()
	if _, err := newer.WriteString("newer start output\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := earlier.WriteString("refused\n"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(LogPath(repo, "perf")); err != nil || string(got) != "newer start output\nrefused\n" {
		t.Fatalf("log = %q, %v; want the refusal after the newer start's output", got, err)
	}
}

func lockState(repo string) error {
	unlock, err := LockState(repo, "perf")
	if err == nil {
		unlock()
	}
	return err
}

func tryLock(repo string) error {
	unlock, ok := TryLockState(repo, "perf")
	if !ok {
		return errors.New("TryLockState did not take the lock")
	}
	unlock()
	return nil
}

func openLog(repo string) error {
	f, err := OpenLog(repo, "perf")
	if err != nil {
		return err
	}
	return f.Close()
}

// writeModeFile writes a 0644 file, whatever the umask.
func writeModeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

// swapAtCheck swaps path for a link to target the nth time Coop checks the folder checked, as a box
// could between Coop's check of that folder and its writes there, and reports whether it did. What
// was at path moves to path+".pinned".
func swapAtCheck(t *testing.T, checked string, nth int, path, target string) *bool {
	t.Helper()
	previous := folderChecked
	t.Cleanup(func() { folderChecked = previous })
	seen, swapped := 0, false
	folderChecked = func(folder string) {
		if filepath.Clean(folder) == filepath.Clean(checked) {
			if seen++; seen == nth {
				if err := os.Rename(path, path+".pinned"); err != nil {
					t.Error(err)
					return
				}
				if err := os.Symlink(target, path); err != nil {
					t.Error(err)
					return
				}
				swapped = true
			}
		}
	}
	return &swapped
}

// treeState records every entry under root with its type, mode, inode and bytes, so a file created,
// removed, replaced, emptied or chmodded anywhere under it shows as a difference.
func treeState(t *testing.T, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		var data []byte
		if info.Mode().IsRegular() {
			if data, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		state[rel] = fmt.Sprintf("%v inode %d %q", info.Mode(), info.Sys().(*syscall.Stat_t).Ino, data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestParsePidfileBody(t *testing.T) {
	if pid, tok := parsePidfile("123\n"); pid != 123 || tok != "" {
		t.Errorf("parsePidfile(pid only) = %d,%q want 123,\"\"", pid, tok)
	}
	if pid, tok := parsePidfile("456\nlinux-proc-v1:boot:123\n"); pid != 456 || tok != "linux-proc-v1:boot:123" {
		t.Errorf("parsePidfile(with token) = %d,%q", pid, tok)
	}
	if pid, _ := parsePidfile("nonsense"); pid != 0 {
		t.Errorf("parsePidfile(junk) pid = %d, want 0", pid)
	}
}

func TestForkWorkerStateWireFormat(t *testing.T) {
	generation := Generation("0123456789abcdef0123456789abcdef")
	cases := []struct {
		name   string
		raw    string
		want   WorkerState
		wantIs error
		bad    bool
	}{
		// Written by Coop v8.1.0 and earlier for a worker that served no generation. It is refused by
		// name, never read as no worker, so stop reports it unchanged.
		{name: "owner-v1 record", raw: "owner-v1\n42\nlinux-proc-v1:boot:123\n", wantIs: ErrOldWorkerState},
		{name: "owner-v1 header missing newline", raw: "owner-v1", wantIs: ErrOldWorkerState},
		{name: "generation scoped running", raw: OwnerStateV2 + GenerationTag + string(generation) + "\n42\n" + starttoken.Stale() + "\n", want: WorkerState{Pid: 42, Token: starttoken.Stale(), Generation: generation}},
		{name: "headerless worker", raw: "42\nlinux-proc-v1:boot:123\n", bad: true},
		// Earlier Coop builds also wrote start reservations and cleanup markers. Nothing writes
		// them now, and they never become an identity: stop and start refuse them unchanged.
		{name: "retired start reservation", raw: testOwnerHeader + "start-claim\n42\nlinux-proc-v1:boot:123\n", bad: true},
		{name: "retired launched reservation", raw: OwnerStateV2 + GenerationTag + string(generation) + "\nstart-launched\n42\nlinux-proc-v1:boot:123\n", bad: true},
		{name: "retired cleanup marker", raw: OwnerStateV2 + GenerationTag + string(generation) + "\nreap-pending\n", bad: true},
		{name: "unknown owner version", raw: "owner-v3\n42\ntoken\n", wantIs: ErrUnsupportedWorkerStateVersion},
		{name: "empty", bad: true},
		{name: "pid one", raw: testOwnerHeader + "1\ntoken\n", bad: true},
		// Without a start token of a known shape no kernel can say the pid was the worker, or that
		// it is gone, so stop could never act on the record.
		{name: "no start token", raw: testOwnerHeader + "42\n", bad: true},
		{name: "start token of no known shape", raw: OwnerStateV2 + GenerationTag + string(generation) + "\n42\nhomemade-v9:1\n", bad: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseWorkerState(tc.raw)
			wantErr := tc.bad || tc.wantIs != nil
			if (err != nil) != wantErr {
				t.Fatalf("ParseWorkerState(%q) error = %v, wantErr %v", tc.raw, err, wantErr)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("ParseWorkerState(%q) error = %v, want errors.Is(_, %v)", tc.raw, err, tc.wantIs)
			}
			if wantErr {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseWorkerState(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
			encoded, err := got.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			if string(encoded) != tc.raw {
				t.Fatalf("Marshal(%+v) = %q, want exact current bytes %q", got, encoded, tc.raw)
			}
			roundTrip, err := ParseWorkerState(string(encoded))
			if err != nil || !reflect.DeepEqual(roundTrip, got) {
				t.Fatalf("state round trip = %+v, %v; want %+v", roundTrip, err, got)
			}
		})
	}
	// Marshal refuses the same records, so no writer publishes one every reader refuses.
	for _, token := range []string{"", "homemade-v9:1"} {
		if data, err := (WorkerState{Pid: 42, Token: token, Generation: testWorkerGeneration}).Marshal(); err == nil {
			t.Errorf("Marshal(pid 42, token %q) = %q, want the refusal ParseWorkerState gives", token, data)
		}
	}
}

// A pidfile whose stable start-time token no longer matches the pid's process means the pid was
// reused by an unrelated process after the worker crashed → not running, but still cleanup-pending.
// A matching token (a genuinely live worker) is still reported running.
func TestForkRunningPidReusedPid(t *testing.T) {
	if ProcStartToken(os.Getpid()) == "" {
		t.Skip("kernel process identity unavailable — can't test start-time corroboration")
	}
	repo := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	// Our own (live) pid, but recorded with a start time from a different process → reused → 0.
	if err := os.WriteFile(PidPath(repo, "reused"), []byte(fmt.Sprintf("%s%d\n%s\n", testOwnerHeader, os.Getpid(), starttoken.Stale())), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := RunningPid(repo, "reused"); got != 0 {
		t.Errorf("RunningPid(reused pid) = %d, want 0", got)
	}
	if !pathExists(PidPath(repo, "reused")) {
		t.Error("reused-pid state must remain for exact-label cleanup")
	}
	// The same pid recorded with its real start time (WritePid round-trip) → genuinely running.
	if err := WritePid(repo, "live", os.Getpid(), testWorkerGeneration); err != nil {
		t.Fatal(err)
	}
	if got := RunningPid(repo, "live"); got != os.Getpid() {
		t.Errorf("RunningPid(live, matching token) = %d, want %d", got, os.Getpid())
	}
}

// A record another operating system wrote (a coop in a Linux container sharing this folder with
// macOS, or the reverse) names a pid this kernel cannot check. Whether that pid is missing here or
// held by this very process, the worker is not running as far as status goes, but the fork stays
// held, the record is never provably dead, and no pid here is even asked.
func TestForkRecordFromAnotherSystemStaysHeld(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	if err := EnsureStateDir(repo); err != nil {
		t.Fatal(err)
	}
	oldSignal := SignalPID
	SignalPID = func(pid int, sig syscall.Signal) error {
		t.Errorf("signal %v sent to pid %d for another system's record", sig, pid)
		return nil
	}
	t.Cleanup(func() { SignalPID = oldSignal })
	for _, pid := range []int{2147483646, os.Getpid()} {
		name := "foreign-" + strconv.Itoa(pid)
		state := WorkerState{Pid: pid, Token: starttoken.Foreign(), Generation: testWorkerGeneration}
		if err := WriteWorkerState(repo, name, state); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(PidPath(repo, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := ProcessIdentityOf(pid, state.Token); got != ProcessIdentityForeign || OwnerProvablyDead(got) {
			t.Errorf("ProcessIdentityOf(%d, %q) = %v, want foreign and not provably dead", pid, state.Token, got)
		}
		if got := RunningPid(repo, name); got != 0 {
			t.Errorf("RunningPid(%s) = %d, want 0", name, got)
		}
		if got, held := StateOwner(repo, name); got != pid || !held {
			t.Errorf("StateOwner(%s) = (%d, %v), want (%d, true)", name, got, held, pid)
		}
		if !NeedsStop(repo, name) {
			t.Errorf("%s must keep the destructive-operation guard held", name)
		}
		if after, err := os.ReadFile(PidPath(repo, name)); err != nil || !bytes.Equal(after, before) {
			t.Errorf("%s record changed = (%q, %v), want %q", name, after, err, before)
		}
	}
}

// ProcessIdentityOf is processidentity.Inspect through this package's seams, so stubbing SignalPID
// and ReadProcStartToken decides what every lifecycle probe sees. A pid of 1 or below and a token of
// no known shape are Unknown and never provably dead, and no pid is asked about them: a missing pid
// proves nothing when the record cannot say which kernel it was read on.
func TestProcessIdentityOfAsksThroughTheForkSeams(t *testing.T) {
	const pid = 2147483646 // no process has it, so only the stubs can make it live
	token := starttoken.Stale()
	oldSignal, oldRead := SignalPID, ReadProcStartToken
	t.Cleanup(func() { SignalPID, ReadProcStartToken = oldSignal, oldRead })
	for _, tc := range []struct {
		name    string
		pid     int
		token   string
		answer  error  // what the stubbed kill(pid, 0) returns
		current string // the stubbed start token of pid now
		want    ProcessIdentity
		asked   bool
	}{
		{name: "the recorded process", pid: pid, token: token, current: token, want: ProcessIdentityMatch, asked: true},
		{name: "a reused pid", pid: pid, token: token, current: token + "0", want: processidentity.Mismatch, asked: true},
		{name: "a missing pid", pid: pid, token: token, answer: syscall.ESRCH, want: processidentity.Gone, asked: true},
		{name: "a live pid whose start token cannot be read", pid: pid, token: token, want: ProcessIdentityUnknown, asked: true},
		{name: "pid 1", pid: 1, token: token, answer: syscall.ESRCH, want: ProcessIdentityUnknown},
		{name: "pid -1", pid: -1, token: token, answer: syscall.ESRCH, want: ProcessIdentityUnknown},
		{name: "no start token, pid missing", pid: pid, answer: syscall.ESRCH, want: ProcessIdentityUnknown},
		{name: "start token of no known shape, pid missing", pid: pid, token: "homemade-v9:1", answer: syscall.ESRCH, want: ProcessIdentityUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := false
			SignalPID = func(got int, sig syscall.Signal) error {
				if got != tc.pid || sig != 0 {
					t.Errorf("kill(%d, %d), want kill(%d, 0)", got, sig, tc.pid)
				}
				asked = true
				return tc.answer
			}
			ReadProcStartToken = func(int) string { return tc.current }
			got := ProcessIdentityOf(tc.pid, tc.token)
			if got != tc.want || asked != tc.asked {
				t.Fatalf("ProcessIdentityOf(%d, %q) = %v, asked the kernel: %v; want %v, %v", tc.pid, tc.token, got, asked, tc.want, tc.asked)
			}
			if dead := tc.want == processidentity.Gone || tc.want == processidentity.Mismatch; OwnerProvablyDead(got) != dead {
				t.Fatalf("OwnerProvablyDead(%v) = %v, want %v", got, !dead, dead)
			}
		})
	}
}

func TestWriteForkPidRejectsMissingStableToken(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	oldRead := ReadProcStartToken
	ReadProcStartToken = func(int) string { return "" }
	t.Cleanup(func() { ReadProcStartToken = oldRead })

	if err := WritePid(repo, "live", os.Getpid(), testWorkerGeneration); err == nil || !strings.Contains(err.Error(), "no stable process identity") {
		t.Fatalf("WritePid without a stable token = %v, want fail-closed error", err)
	}
	if pathExists(PidPath(repo, "live")) {
		t.Fatal("failed identity publication left a pidfile")
	}
}

// A detached worker continues only when the record its parent wrote names this exact process, pid
// and start token. Any other record, or none, refuses and leaves what is on disk as it was.
func TestConfirmWorkerAcceptsOnlyItsOwnRecord(t *testing.T) {
	if !StableProcToken(ProcStartToken(os.Getpid())) {
		t.Skip("kernel process identity unavailable")
	}
	generation := Generation("0123456789abcdef0123456789abcdef")
	mine := WorkerState{Pid: os.Getpid(), Token: ProcStartToken(os.Getpid()), Generation: generation}
	for _, tc := range []struct {
		name, raw, wantErr string
	}{
		{name: "own record"},
		{name: "missing", wantErr: "no lifecycle record names this process"},
		{name: "another pid", raw: OwnerStateV2 + GenerationTag + string(generation) + "\n2147483646\n" + starttoken.Stale() + "\n", wantErr: "names another process"},
		{name: "same pid different token", raw: fmt.Sprintf("%s%s%s\n%d\n%s\n", OwnerStateV2, GenerationTag, generation, os.Getpid(), starttoken.Stale()), wantErr: "names another process"},
		{name: "malformed", raw: testOwnerHeader + "broken\n", wantErr: "invalid detached worker pid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "repo")
			if tc.wantErr == "" {
				if err := WritePid(repo, "perf", os.Getpid(), generation); err != nil {
					t.Fatal(err)
				}
				if got, err := ConfirmWorker(repo, "perf"); err != nil || got != mine {
					t.Fatalf("ConfirmWorker(own record) = (%+v, %v), want %+v", got, err, mine)
				}
				return
			}
			if err := EnsureStateDir(repo); err != nil {
				t.Fatal(err)
			}
			if tc.raw != "" {
				if err := os.WriteFile(PidPath(repo, "perf"), []byte(tc.raw), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ConfirmWorker(repo, "perf"); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ConfirmWorker = %v, want a refusal containing %q", err, tc.wantErr)
			}
			got, readErr := os.ReadFile(PidPath(repo, "perf"))
			if tc.raw == "" {
				if !errors.Is(readErr, os.ErrNotExist) {
					t.Fatalf("a refused confirmation created a record: %q, %v", got, readErr)
				}
			} else if readErr != nil || string(got) != tc.raw {
				t.Fatalf("a refused confirmation changed the record = (%q, %v), want %q", got, readErr, tc.raw)
			}
		})
	}
}

// The parent holds the lifecycle lock from before its child starts until the child's record is
// written, so a child that confirms before then waits for the record instead of finding none.
func TestConfirmWorkerWaitsForTheParentsRecord(t *testing.T) {
	if !StableProcToken(ProcStartToken(os.Getpid())) {
		t.Skip("kernel process identity unavailable")
	}
	repo := filepath.Join(t.TempDir(), "repo")
	unlock, err := LockState(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	t.Cleanup(func() { release.Do(unlock) })
	result := make(chan error, 1)
	go func() {
		_, err := ConfirmWorker(repo, "perf")
		result <- err
	}()
	// Observe the confirmation blocked on the held lock rather than inferring it from a delay.
	wait.For(t, "the confirmation to wait on the held lifecycle lock", func() bool {
		select {
		case err := <-result:
			t.Fatalf("confirmation ran without the lifecycle lock: %v", err)
		default:
		}
		buf := make([]byte, 1<<20)
		for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(stack, "internal/forkspace.ConfirmWorker") && strings.Contains(stack, "internal/forkspace.LockStateContext") {
				return true
			}
		}
		return false
	})
	if err := WritePid(repo, "perf", os.Getpid(), testWorkerGeneration); err != nil {
		t.Fatal(err)
	}
	release.Do(unlock)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("confirmation after the parent's record = %v, want it accepted", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation stayed blocked after the lifecycle unlock")
	}
}

func TestProcStartTokenIgnoresCallerTimezoneAndLocale(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	t.Setenv("LC_ALL", "C")
	first := ProcStartToken(os.Getpid())
	t.Setenv("TZ", "Asia/Tokyo")
	t.Setenv("LC_ALL", "POSIX")
	second := ProcStartToken(os.Getpid())
	if first == "" || first != second || !StableProcToken(first) {
		t.Fatalf("stable process tokens = %q and %q", first, second)
	}
}

func TestWorkerCleanupDoesNotWaitForStopLock(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	if err := WritePid(repo, "perf", os.Getpid(), testWorkerGeneration); err != nil {
		t.Fatal(err)
	}
	unlock, err := LockState(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	cleared := make(chan struct{})
	go func() {
		ClearPidIfMine(repo, "perf", testWorkerGeneration)
		close(cleared)
	}()
	select {
	case <-cleared:
	case <-time.After(2 * time.Second):
		unlock()
		t.Fatal("worker cleanup waited behind stop's lifecycle lock")
	}
	if !pathExists(PidPath(repo, "perf")) {
		unlock()
		t.Fatal("worker cleanup must leave stop's state marker alone while stop owns the lock")
	}
	unlock()
}

// A fork's removal unlinks its lock file while it holds it. A command that was waiting on that file
// then holds it, sees the path no longer names it, and locks the file there now, so a later command
// cannot take the fork's lock beside it.
func TestLockTakenAgainWhenARemovalUnlinkedIt(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	unlock, err := LockState(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan func(), 1)
	go func() {
		unlockWaiter, err := LockState(repo, "perf")
		if err != nil {
			t.Error(err)
			unlockWaiter = func() {}
		}
		waited <- unlockWaiter
	}()
	time.Sleep(200 * time.Millisecond) // the waiter has opened the old file and polls its lock
	RemoveLockLocked(repo, "perf")
	if pathExists(LockPath(repo, "perf")) {
		t.Fatal("the removal left the lock file")
	}
	unlock()
	var unlockWaiter func()
	select {
	case unlockWaiter = <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never took the lock")
	}
	defer unlockWaiter()
	if other, ok := TryLockState(repo, "perf"); ok {
		other()
		t.Fatal("a later command took the fork's lock while the waiter held it")
	}
}

// ClearPidIfMine removes the pidfile only when it names THIS process — never one a different
// live worker owns (the orphan-cascade guard).
func TestClearForkPidIfMine(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(StateDir(repo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WritePid(repo, "mine", os.Getpid(), testWorkerGeneration); err != nil {
		t.Fatal(err)
	}
	ClearPidIfMine(repo, "mine", testWorkerGeneration)
	if pathExists(PidPath(repo, "mine")) {
		t.Error("ClearPidIfMine should remove a pidfile that names us")
	}
	// A pidfile owned by another pid must be left alone.
	if err := os.WriteFile(PidPath(repo, "other"), []byte(testOwnerHeader+"424242\n"+starttoken.Stale()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ClearPidIfMine(repo, "other", testWorkerGeneration)
	if !pathExists(PidPath(repo, "other")) {
		t.Error("ClearPidIfMine must NOT remove a pidfile owned by another process")
	}
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{name: "same pid different token", raw: []byte(fmt.Sprintf("%s%d\nlinux-proc-v1:replacement:1\n", testOwnerHeader, os.Getpid()))},
		{name: "malformed", raw: []byte(testOwnerHeader + "broken\n")},
		{name: "unsupported", raw: []byte("owner-v3\nfuture\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := PidPath(repo, strings.ReplaceAll(tc.name, " ", "-"))
			if err := os.WriteFile(path, tc.raw, 0o644); err != nil {
				t.Fatal(err)
			}
			ClearPidIfMine(repo, strings.ReplaceAll(tc.name, " ", "-"), "")
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, tc.raw) {
				t.Fatalf("replacement changed = (%q, %v), want %q", got, err, tc.raw)
			}
		})
	}
}

// On a disk that ignores letter case, two spellings of one project share one record folder; on a
// disk that keeps case they are two projects with two folders. The test asks the disk which it is.
func TestForkRecordsShareAFolderAcrossSpellings(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, other := filepath.Join(root, "Project"), filepath.Join(root, "project")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	a, err := os.Lstat(repo)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Lstat(other)
	folds := err == nil && os.SameFile(a, b)
	if !folds {
		if err := os.Mkdir(other, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if shared := StateDir(repo) == StateDir(other); shared != folds {
		t.Fatalf("records of %s and %s shared = %v; want %v where the disk folds case", repo, other, shared, folds)
	}
}

// Concurrent readonly snapshot creation exposed a Darwin openat(O_CREAT) race:
// the kernel returned ENOENT for a stable directory even though no thread removed
// a file. Lock creation must converge on one inode without retrying real I/O loss.
func TestConcurrentStateFileCreationKeepsOneLockInode(t *testing.T) {
	root, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const workers = 8
	for iteration := 0; iteration < 100; iteration++ {
		name := fmt.Sprintf("lock-%d", iteration)
		start := make(chan struct{})
		type outcome struct {
			info os.FileInfo
			err  error
		}
		results := make(chan outcome, workers)
		for range workers {
			go func() {
				<-start
				f, err := openStateFile(int(root.Fd()), name, filepath.Join(root.Name(), name), os.O_RDWR|os.O_CREATE)
				var info os.FileInfo
				if err == nil {
					info, err = f.Stat()
					err = errors.Join(err, f.Close())
				}
				results <- outcome{info, err}
			}()
		}
		close(start)
		var first os.FileInfo
		var problem error
		for range workers {
			result := <-results
			if result.err != nil {
				problem = errors.Join(problem, result.err)
				continue
			}
			if first == nil {
				first = result.info
			} else if !os.SameFile(first, result.info) {
				problem = errors.Join(problem, errors.New("concurrent opens selected different inodes"))
			}
		}
		if problem != nil {
			t.Fatalf("first creation lost stable lock at iteration%d: %v", iteration, problem)
		}
	}
}

// testWorkerGeneration and testOwnerHeader stand for the generation a current worker record names.
const (
	testWorkerGeneration Generation = "0123456789abcdef0123456789abcdef"
	testOwnerHeader                 = OwnerStateV2 + GenerationTag + string(testWorkerGeneration) + "\n"
)

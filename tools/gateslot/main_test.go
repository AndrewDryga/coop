package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMain runs the tests' gates outside any slot: make check runs these tests inside its own gate,
// which marks every process under it. With GATESLOT_TEST_GATE set, this binary is a gateslot on two
// slots in that folder instead, so a test can start one gate inside another.
func TestMain(m *testing.M) {
	if dir := os.Getenv("GATESLOT_TEST_GATE"); dir != "" {
		os.Exit(gate(dir, "", 0, 2, 10*time.Millisecond, os.Stderr, os.Args[1:]))
	}
	os.Unsetenv(held)
	os.Exit(m.Run())
}

// TestGateInsideAGateTakesNoSecondSlot runs a gate inside a gate, as the fork merge gate's
// coop-gate-slot runs this repo's make check: the inner gate runs in the outer gate's slot and
// leaves the other slot free.
func TestGateInsideAGateTakesNoSecondSlot(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	started, release := filepath.Join(scratch, "started"), filepath.Join(scratch, "release")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// The outer gate's command is a second gate, which runs the shell.
	outer, out := startGate(ctx, t, dir, os.Args[0],
		"sh", "-c", `touch "$1"; while [ ! -e "$2" ]; do sleep 0.01; done`, "sh", started, release)
	waitFor(t, started)
	if first, second := busy(t, dir, 0), busy(t, dir, 1); !first || second {
		t.Errorf("first slot taken %v, second %v; want only the outer gate's", first, second)
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := outer.Wait(); err != nil {
		t.Fatalf("gates exit = %v\n%s", err, out)
	}
}

// TestTwoGatesWithGatesInsideFinishOnTwoSlots is the deadlock of two fork merges at once: each
// merge's coop-gate-slot took one of the two slots, and the make check inside each waited for a
// slot of its own, forever. Here each outer gate starts its inner gate only once both outer gates
// hold a slot, and both finish.
func TestTwoGatesWithGatesInsideFinishOnTwoSlots(t *testing.T) {
	dir, scratch := t.TempDir(), t.TempDir()
	a, b := filepath.Join(scratch, "a"), filepath.Join(scratch, "b")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	inside := `touch "$1"; while [ ! -e "$2" ]; do sleep 0.01; done; exec "$3" true`
	first, firstOut := startGate(ctx, t, dir, "sh", "-c", inside, "sh", a, b, os.Args[0])
	second, secondOut := startGate(ctx, t, dir, "sh", "-c", inside, "sh", b, a, os.Args[0])
	for i, run := range []struct {
		gate *exec.Cmd
		out  *bytes.Buffer
	}{{first, firstOut}, {second, secondOut}} {
		err := run.gate.Wait()
		if ctx.Err() != nil {
			t.Fatalf("the gates inside waited for the slots their outer gates held until the test stopped them:\n%s", run.out)
		}
		if err != nil {
			t.Fatalf("gate %d exit = %v\n%s", i+1, err, run.out)
		}
	}
}

// startGate starts this test binary as a gateslot on dir that runs argv, in a process group of its
// own: when ctx ends, the gate is killed with every gate it started.
func startGate(ctx context.Context, t *testing.T, dir string, argv ...string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, os.Args[0], argv...)
	cmd.Env = append(os.Environ(), "GATESLOT_TEST_GATE="+dir)
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, &out
}

// busy reports whether a running gate holds slot i under dir.
func busy(t *testing.T, dir string, i int) bool {
	t.Helper()
	file, err := os.Open(filepath.Join(dir, fmt.Sprintf("slot-%d", i)))
	if errors.Is(err, os.ErrNotExist) {
		return false
	} else if err != nil {
		t.Fatal(err)
	}
	defer file.Close() // closing drops the lock if this probe got it
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	return err != nil
}

// TestSecondGateWaitsForTheFirst runs two gates on one slot: the second says it waits, starts only
// once the first has finished, and then runs.
func TestSecondGateWaitsForTheFirst(t *testing.T) {
	dir := t.TempDir()
	slotDir := filepath.Join(dir, "slots")
	release, started, second := filepath.Join(dir, "release"), filepath.Join(dir, "started"), filepath.Join(dir, "second")
	first := make(chan int, 1)
	go func() {
		first <- gate(slotDir, "", 0, 1, 10*time.Millisecond, &bytes.Buffer{},
			[]string{"sh", "-c", `touch "$1"; while [ ! -e "$2" ]; do sleep 0.01; done`, "sh", started, release})
	}()
	waitFor(t, started)

	var mu sync.Mutex
	var out bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- gate(slotDir, "", 0, 1, 10*time.Millisecond, &lockedWriter{&mu, &out}, []string{"touch", second})
	}()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(out.String(), "Waiting for another gate to finish: 1 already running on this host")
	})
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(second); err == nil {
		t.Fatal("the second gate ran while the first held the only slot")
	}

	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := <-first; code != 0 {
		t.Fatalf("first gate exit = %d", code)
	}
	if code := <-done; code != 0 {
		t.Fatalf("second gate exit = %d", code)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatal("the second gate never ran after the first finished")
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(out.String(), "Got a gate slot after") {
		t.Errorf("the second gate did not say when it got its slot:\n%s", out.String())
	}
}

// TestGatesUpToTheLimitDoNotWait holds one of two slots: another gate starts at once, silently.
func TestGatesUpToTheLimitDoNotWait(t *testing.T) {
	dir := t.TempDir()
	held, err := acquire(dir, 2, time.Millisecond, func() { t.Fatal("the first slot waited") })
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	var out bytes.Buffer
	if code := gate(dir, "", 0, 2, time.Hour, &out, []string{"true"}); code != 0 || out.Len() != 0 {
		t.Fatalf("exit = %d, output %q; want 0 and no wait", code, out.String())
	}
}

// TestGateReturnsTheCommandsStatus keeps a failed gate failed.
func TestGateReturnsTheCommandsStatus(t *testing.T) {
	if code := gate(t.TempDir(), "", 0, 1, time.Millisecond, &bytes.Buffer{}, []string{"sh", "-c", "exit 3"}); code != 3 {
		t.Fatalf("exit = %d, want 3", code)
	}
}

// gateTemps runs a gate on a fresh slot with tmp as the box's memory folder, and returns the TMPDIR
// and GOTMPDIR its command saw, and its exit status. The command leaves a file in its TMPDIR, and
// exits 97 if it cannot.
func gateTemps(t *testing.T, tmp string, need uint64, exit int) (tmpdir, gotmpdir string, code int) {
	t.Helper()
	seen := filepath.Join(t.TempDir(), "seen")
	script := fmt.Sprintf(`printf '%%s\n%%s\n' "${TMPDIR-}" "${GOTMPDIR-}" > "$1"; [ -z "${TMPDIR-}" ] || touch "$TMPDIR/left" || exit 97; exit %d`, exit)
	code = gate(t.TempDir(), tmp, need, 1, time.Millisecond, &bytes.Buffer{}, []string{"sh", "-c", script, "sh", seen})
	data, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	tmpdir, gotmpdir, _ = strings.Cut(strings.TrimSuffix(string(data), "\n"), "\n")
	return tmpdir, gotmpdir, code
}

// In a box, a gate with no TMPDIR keeps its temp files and Go's in a folder of its own in the memory
// folder, gone when it ends with its exit status kept. A folder a killed gate left hours ago goes;
// another gate's current one stays.
func TestGateKeepsItsTempFilesInTheMemoryFolder(t *testing.T) {
	tmp := t.TempDir()
	stale, current := filepath.Join(tmp, "run.stale"), filepath.Join(tmp, "run.current")
	for _, dir := range []string{stale, current} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-5 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "")
	t.Setenv("GOTMPDIR", "")

	// The current gate may be compiling for hours without touching its top directory.
	env, finish := gateTmpEnv(tmp, "", "", 0, time.Now())
	if len(env) == 0 {
		t.Fatal("no scratch directory")
	}
	active := strings.TrimPrefix(env[0], "TMPDIR=")
	if err := os.Chtimes(active, old, old); err != nil {
		finish()
		t.Fatal(err)
	}

	tmpdir, gotmpdir, code := gateTemps(t, tmp, 0, 3)
	if code != 3 {
		t.Errorf("exit = %d, want the command's 3", code)
	}
	if filepath.Dir(tmpdir) != tmp || !strings.HasPrefix(filepath.Base(tmpdir), "run.") || gotmpdir != tmpdir {
		t.Errorf("TMPDIR %q, GOTMPDIR %q; want one run. folder in %s for both", tmpdir, gotmpdir, tmp)
	}
	if _, err := os.Stat(active); err != nil {
		t.Errorf("sibling removed active scratch: %v", err)
	}
	finish()
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "run.current" {
		t.Errorf("memory folder holds %v after the gate; want only the other gate's run.current", entries)
	}
}

// A gate that has a TMPDIR keeps it, a GOTMPDIR it set stays its own, and where the box has no
// memory folder, such as on a host, the gate's temp folders are what they were.
func TestGateKeepsTheTempFoldersItWasGiven(t *testing.T) {
	tmp, given := t.TempDir(), t.TempDir()
	t.Run("a TMPDIR", func(t *testing.T) {
		t.Setenv("TMPDIR", given)
		t.Setenv("GOTMPDIR", "")
		if tmpdir, gotmpdir, _ := gateTemps(t, tmp, 0, 0); tmpdir != given || gotmpdir != "" {
			t.Errorf("TMPDIR %q, GOTMPDIR %q; want %s and none", tmpdir, gotmpdir, given)
		}
	})
	t.Run("a GOTMPDIR", func(t *testing.T) {
		t.Setenv("TMPDIR", "")
		t.Setenv("GOTMPDIR", given)
		if tmpdir, gotmpdir, _ := gateTemps(t, tmp, 0, 0); filepath.Dir(tmpdir) != tmp || gotmpdir != given {
			t.Errorf("TMPDIR %q, GOTMPDIR %q; want a folder in %s and %s", tmpdir, gotmpdir, tmp, given)
		}
	})
	t.Run("no memory folder", func(t *testing.T) {
		t.Setenv("COOP_BOX", "")
		t.Setenv("TMPDIR", "")
		t.Setenv("GOTMPDIR", "")
		if tmpdir, gotmpdir, code := gateTemps(t, filepath.Join(tmp, "missing"), 0, 0); tmpdir != "" || gotmpdir != "" || code != 0 {
			t.Errorf("TMPDIR %q, GOTMPDIR %q, exit %d; want both unset and 0", tmpdir, gotmpdir, code)
		}
	})
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("memory folder holds %v; want nothing left", entries)
	}
}

// A memory folder with less free space than the gate needs is left alone, so the gate runs on disk
// instead of failing for space; one with room is used. Its free space is never above its size.
func TestGateUsesOnlyAMemoryFolderWithRoom(t *testing.T) {
	t.Setenv("COOP_BOX", "")
	tmp := t.TempDir()
	var fs syscall.Statfs_t
	if err := syscall.Statfs(tmp, &fs); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "")
	t.Setenv("GOTMPDIR", "")
	if tmpdir, _, _ := gateTemps(t, tmp, uint64(fs.Blocks)*uint64(fs.Bsize)+1, 0); tmpdir != "" {
		t.Errorf("TMPDIR %q in a folder too small for the gate; want none", tmpdir)
	}
	if tmpdir, _, _ := gateTemps(t, tmp, 1, 0); filepath.Dir(tmpdir) != tmp {
		t.Errorf("TMPDIR %q in a folder with room; want a folder in %s", tmpdir, tmp)
	}
}

// TestKilledGateFreesItsSlot kills a process holding the only slot with SIGKILL: no cleanup runs,
// and the next gate still gets the slot.
func TestKilledGateFreesItsSlot(t *testing.T) {
	if dir := os.Getenv("GATESLOT_TEST_HOLD"); dir != "" {
		if _, err := acquire(dir, 1, time.Millisecond, func() {}); err != nil {
			os.Exit(1)
		}
		os.Stdout.WriteString("held\n")
		select {}
	}
	dir := t.TempDir()
	holder := exec.Command(os.Args[0], "-test.run=^TestKilledGateFreesItsSlot$")
	holder.Env = append(os.Environ(), "GATESLOT_TEST_HOLD="+dir)
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 5)
	if _, err := stdout.Read(line); err != nil || string(line) != "held\n" {
		t.Fatalf("holder did not take the slot: %q %v", line, err)
	}
	probe, err := os.Open(filepath.Join(dir, "slot-0"))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("the holder's slot was free before it was killed")
	}
	if err := holder.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	free := make(chan error, 1)
	go func() {
		file, err := acquire(dir, 1, 10*time.Millisecond, func() {})
		if err == nil {
			file.Close()
		}
		free <- err
	}()
	select {
	case err := <-free:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the killed holder's slot was never freed")
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	waitUntil(t, func() bool { _, err := os.Stat(path); return err == nil })
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func TestAcquisitionDeadlineLeavesHoldersAlone(t *testing.T) {
	dir := t.TempDir()
	first, err := acquire(dir, 2, time.Millisecond, func() { t.Fatal("first slot waited") })
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := acquire(dir, 2, time.Millisecond, func() { t.Fatal("second slot waited") })
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	var notes int
	third, err := acquireUntil(dir, 2, time.Millisecond, time.Now().Add(10*time.Millisecond), func() { notes++ })
	if err == nil || third != nil || !strings.Contains(err.Error(), "did not start") || notes != 1 {
		t.Fatalf("wait: %v, %d notes", err, notes)
	}
	if !busy(t, dir, 0) || !busy(t, dir, 1) {
		t.Fatal("waiter released an active slot")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := acquireUntil(dir, 2, time.Millisecond, time.Now().Add(time.Second), func() { t.Fatal("released slot still busy") })
	if err != nil {
		t.Fatal(err)
	}
	got.Close()
}

// Put a new caller in the exact interval between a release and the older
// waiter's next poll. It must leave the free slot to that waiter.
func TestGateWaiterKeepsTheNextFreeSlot(t *testing.T) {
	dir := t.TempDir()
	holder, err := acquire(dir, 1, time.Millisecond, func() { t.Fatal("first gate waited") })
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	waiting, resume := make(chan struct{}), make(chan struct{})
	admitted := make(chan error, 1)
	go func() {
		slot, err := acquireUntil(dir, 1, time.Millisecond, time.Now().Add(10*time.Second), func() {
			close(waiting)
			<-resume
		})
		if err == nil {
			slot.Close()
		}
		admitted <- err
	}()
	select {
	case <-waiting:
	case err := <-admitted:
		t.Fatalf("gate did not wait: %v", err)
	case <-time.After(10 * time.Second):
		close(resume)
		t.Fatal("no waiting gate")
	}
	holder.Close()
	notes := 0
	late, err := acquireUntil(dir, 1, time.Millisecond, time.Now().Add(25*time.Millisecond), func() { notes++ })
	close(resume)
	if late != nil {
		late.Close()
		t.Fatal("new caller took the waiting gate's slot")
	}
	if err == nil || !strings.Contains(err.Error(), "no free slot") || notes != 1 {
		t.Errorf("late caller: %v, %d notes", err, notes)
	}
	if err := <-admitted; err != nil {
		t.Fatal(err)
	}
	next, err := acquire(dir, 1, time.Millisecond, func() { t.Fatal("turn survived a gate") })
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}

func TestGateUsesPrivateDiskWhenMemoryIsTight(t *testing.T) {
	t.Setenv("COOP_BOX", "1")
	t.Setenv("TMPDIR", "")
	for _, given := range []string{"", t.TempDir()} {
		t.Setenv("GOTMPDIR", given)
		tmp, goTmp, code := gateTemps(t, t.TempDir(), ^uint64(0), 17)
		if given == "" {
			given = tmp
		}
		if !strings.HasPrefix(tmp, "/tmp/coop-gate-run.") || goTmp != given || code != 17 {
			t.Fatalf("TMPDIR %q GOTMPDIR %q exit %d", tmp, goTmp, code)
		}
		if _, err := os.Stat(tmp); !os.IsNotExist(err) {
			t.Fatalf("disk scratch remained: %v", err)
		}
	}
}

func TestDiskSpaceNotePreservesTheGateResult(t *testing.T) {
	t.Setenv("COOP_BOX", "1")
	for _, tc := range []struct {
		tmp  string
		code int
		warn bool
	}{{"", 17, true}, {"", 0, false}, {t.TempDir(), 17, false}} {
		t.Setenv("TMPDIR", tc.tmp)
		var note bytes.Buffer
		// Request more than any disk can provide. Never fill a real one.
		code := gate(t.TempDir(), t.TempDir(), ^uint64(0), 1, time.Millisecond, &note, []string{"sh", "-c", fmt.Sprintf("exit %d", tc.code)})
		if code != tc.code || strings.Contains(note.String(), "MiB free in /tmp") != tc.warn {
			t.Fatalf("%+v: %q, exit %d", tc, note.String(), code)
		}
	}
}

func TestGateScratchChecksTheBoxBudget(t *testing.T) {
	t.Run("v2", func(t *testing.T) { testGateScratchChecksTheBoxBudget(t, false) })
	t.Run("v1", func(t *testing.T) { testGateScratchChecksTheBoxBudget(t, true) })
}

func testGateScratchChecksTheBoxBudget(t *testing.T, legacy bool) {
	t.Setenv("COOP_BOX", "1")
	t.Setenv("TMPDIR", "")
	t.Setenv("GOTMPDIR", "")
	// Keep the threshold small enough for the test runner's actual disk.
	for _, tc := range []struct {
		max, used, inactive, available string
		disk                           bool
	}{
		{"8192", "5120", "0", "", true},
		{"8192", "5120", "1024", "", false},
		{"8192", "4096", "0", "", false},
		{"8192", "unknown", "0", "", false},
		{"8192", "5120", "5120", "", true},
		{"8192", "5120", "6144", "", true},
		{"8192", "9000", "0", "", true},
		{"max", "5120", "0", "", false},
		{"unknown", "5120", "0", "", false},
		{"max", "0", "0", "3 kB", true},
		{"max", "0", "0", "4 kB", false},
		{"max", "0", "0", "1 MB", false},
		{"max", "0", "0", "unknown kB", false},
	} {
		group, tmp := t.TempDir(), t.TempDir()
		meminfo := filepath.Join(group, "meminfo")
		if tc.available != "" {
			if err := os.WriteFile(meminfo, []byte("MemFree: 0 kB\nMemAvailable:    "+tc.available+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		controller := group
		files := map[string]string{"max": tc.max, "current": tc.used, "stat": "inactive_file " + tc.inactive}
		if legacy {
			controller = filepath.Join(group, "memory")
			if err := os.Mkdir(controller, 0700); err != nil {
				t.Fatal(err)
			}
			files = map[string]string{"limit_in_bytes": tc.max, "usage_in_bytes": tc.used, "stat": "inactive_file 0\ntotal_inactive_file " + tc.inactive}
		}
		for key, value := range files {
			if err := os.WriteFile(filepath.Join(controller, "memory."+key), []byte(value+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		env, finish := gateTmpEnv(tmp, group, meminfo, 4096, time.Now())
		finish()
		if len(env) != 2 {
			t.Fatalf("no scratch: %v", env)
		}
		dir := strings.TrimPrefix(env[0], "TMPDIR=")
		if strings.HasPrefix(dir, "/tmp/coop-gate-run.") != tc.disk || !tc.disk && filepath.Dir(dir) != tmp || env[1] != "GOTMPDIR="+dir {
			t.Fatalf("memory %+v: %v", tc, env)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("gate scratch survived exit", err)
		}
	}
}

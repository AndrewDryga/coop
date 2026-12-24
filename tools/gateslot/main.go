// Command gateslot runs a command once it holds one of a few gate slots on this host, so only that
// many full gates run at once.
//
// A main loop and a few fork loops each run `make check` in their own box. All of them at once
// pushed a 12-core Mac to a load of 40, the scripted suites hit their timeouts, and audits reopened
// good work. Every box of a project mounts the project's cache volume as ~/.cache, so a flock on a file
// there is seen by the project's boxes and its forks; each slot is one file, held for the whole gate. The kernel drops a
// flock when its holder dies, so a crashed or killed gate frees its slot with no cleanup.
//
// The command starts only after the slot is taken, so the time spent waiting never counts against
// the gate's own timeouts. A gate inside another, such as this repo's make check under the fork
// merge gate's coop-gate-slot, runs at once in the outer gate's slot.
//
// With -tmp, a gate keeps its temp files in that folder, as coop-gate-slot does in a box's memory
// folder, when it has at least -tmp-min MiB free: see gateTmpEnv.
//
//	go run ./tools/gateslot [-tmp DIR [-tmp-min MIB]] SLOTDIR COMMAND [ARG...]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// slots is how many full gates may run at once on one host. The coop-gate-slot helper every box
// mounts (internal/box/gateslot.go) takes the same slot files and must keep the same count.
const slots = 2

const isolatedSlots = "/coop/gate-slots"

// Allow two long (roughly 40 minute) checks plus headroom. This bounds only
// waiting for a slot. A running gate keeps its own deadlines and exit status.
const slotWait = 90 * time.Minute

// held is set for every process a gate starts. A gate that finds it set already runs in a slot:
// waiting for a second one would let two merges, each holding one slot, wait for each other
// forever. The coop-gate-slot helper sets and reads the same variable.
const held = "COOP_GATE_SLOT_HELD"

func main() {
	tmp := flag.String("tmp", "", "keep the gate's temp files in a folder of its own in `DIR` when it exists")
	tmpMin := flag.Uint64("tmp-min", 0, "use the -tmp folder only when it has at least `MIB` mebibytes free")
	flag.Parse()
	if flag.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "usage: gateslot [-tmp DIR [-tmp-min MIB]] SLOTDIR COMMAND [ARG...]")
		os.Exit(2)
	}
	dir := flag.Arg(0)
	if os.Getenv("COOP_BOX") == "1" {
		if info, err := os.Stat(isolatedSlots); err == nil && info.IsDir() {
			dir = isolatedSlots
		}
	}
	os.Exit(gate(dir, *tmp, *tmpMin<<20, slots, time.Second, os.Stderr, flag.Args()[1:]))
}

// gate waits for one of n slots under dir, then runs argv with the slot held and returns its exit
// status. Inside another gate it runs argv at once, in that gate's slot. tmp, when not empty, is
// the folder for its temp files if it has tmpMin bytes free (gateTmpEnv).
func gate(dir, tmp string, tmpMin uint64, n int, poll time.Duration, stderr io.Writer, argv []string) int {
	if os.Getenv(held) == "" {
		start := time.Now()
		slot, err := acquire(dir, n, poll, func() {
			fmt.Fprintf(stderr, "Waiting for another gate to finish: %d already running on this host (slots in %s)\n", n, dir)
		})
		if err != nil {
			fmt.Fprintf(stderr, "gateslot: %v\n", err)
			return 1
		}
		defer slot.Close()
		if waited := time.Since(start); waited >= poll {
			fmt.Fprintf(stderr, "Got a gate slot after %s\n", waited.Round(time.Second))
		}
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	env, cleanup := gateTmpEnv(tmp, "/sys/fs/cgroup", "/proc/meminfo", tmpMin, time.Now())
	defer cleanup()
	cmd.Env = append(append(os.Environ(), env...), held+"=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "gateslot: %v\n", err)
		return 1
	}
	// Pass a stop on to the gate, and keep the slot until the gate has really exited.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	go func() {
		for s := range signals {
			_ = cmd.Process.Signal(s)
		}
	}()
	err := cmd.Wait()
	if err != nil && cmd.ProcessState != nil && cmd.ProcessState.Exited() && len(env) > 0 && strings.HasPrefix(env[0], "TMPDIR=/tmp/coop-gate-run.") {
		var fs syscall.Statfs_t
		if syscall.Statfs("/tmp", &fs) == nil {
			if free := uint64(fs.Bavail) * uint64(fs.Bsize); free < tmpMin {
				fmt.Fprintf(stderr, "gateslot: %d MiB free in /tmp. If the build ran out of space, free space or set TMPDIR to a larger folder.\n", free>>20)
			}
		}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	if err != nil {
		fmt.Fprintf(stderr, "gateslot: %v\n", err)
		return 1
	}
	return 0
}

// A tmpfs reports free space even when the box cannot charge that much
// memory. Match coop-gate-slot on both cgroup versions. With no usable
// memory figures the filesystem check still applies. Inactive cache can be reclaimed.
func gateMemoryRoom(group, meminfo string, need uint64) bool {
	if need == 0 || os.Getenv("COOP_BOX") != "1" {
		return true
	}
	// A sibling box can be using most of the VM even when this box has
	// no limit. MemAvailable already accounts for reclaimable memory.
	data, _ := os.ReadFile(meminfo)
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		if fields := strings.Fields(line); len(fields) == 3 && fields[0] == "MemAvailable:" && fields[2] == "kB" {
			if kib, err := strconv.ParseUint(fields[1], 10, 64); err == nil && kib < (need-1)/1024+1 {
				return false
			}
		}
		break
	}
	read := func(name string) (uint64, error) {
		data, err := os.ReadFile(filepath.Join(group, name))
		if err != nil {
			return 0, err
		}
		return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	}
	usage, inactive := "memory.current", "inactive_file "
	limit, err := read("memory.max")
	if errors.Is(err, os.ErrNotExist) {
		group = filepath.Join(group, "memory")
		usage, inactive = "memory.usage_in_bytes", "total_inactive_file "
		limit, err = read("memory.limit_in_bytes")
	}
	if err != nil {
		return true // includes "max" for an unlimited group
	}
	used, err := read(usage)
	if err != nil {
		return true
	}
	stats, _ := os.ReadFile(filepath.Join(group, "memory.stat"))
	for line := range strings.SplitSeq(string(stats), "\n") {
		if raw, ok := strings.CutPrefix(line, inactive); ok {
			if cache, err := strconv.ParseUint(raw, 10, 64); err == nil && cache < used {
				used -= cache
			}
			break
		}
	}
	return used <= limit && limit-used >= need
}

// gateTmpEnv returns the variables that keep a gate's temp files in a folder of its own in tmp, and
// the cleanup that removes it, as coop-gate-slot does: TMPDIR, and GOTMPDIR unless the gate set
// one. A gate with a TMPDIR keeps it. A box with insufficient room or no writable memory
// folder uses a private directory on disk. A host keeps its normal temporary directory. Free
// space decides, once as the gate starts, so a gate running beside it or one killed before its
// cleanup sends this one to disk instead of into a full folder. Folders a killed gate left over four
// hours ago are removed first, provided no gate holds their lock.
func gateTmpEnv(tmp, group, meminfo string, need uint64, now time.Time) ([]string, func()) {
	nothing := func() {}
	if tmp == "" || os.Getenv("TMPDIR") != "" {
		return nil, nothing
	}
	entries, _ := os.ReadDir(tmp) // a missing folder lists nothing, and Statfs below fails
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "run.") {
			continue
		}
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > 4*time.Hour {
			dir := filepath.Join(tmp, entry.Name())
			if lock := lockScratch(dir); lock != nil {
				if locked, err := lock.Stat(); err == nil && os.SameFile(info, locked) && now.Sub(locked.ModTime()) > 4*time.Hour {
					_ = os.RemoveAll(dir)
				}
				lock.Close()
			}
		}
	}
	var fs syscall.Statfs_t
	var run string
	var lock *os.File
	if syscall.Statfs(tmp, &fs) == nil && uint64(fs.Bavail)*uint64(fs.Bsize) >= need && gateMemoryRoom(group, meminfo, need) {
		if dir, err := os.MkdirTemp(tmp, "run."); err == nil {
			if lock = lockScratch(dir); lock != nil {
				run = dir
			} else {
				_ = os.Remove(dir)
			}
		}
	}
	if run == "" {
		if os.Getenv("COOP_BOX") != "1" {
			return nil, nothing
		}
		// The box's disk lasts until teardown. Clean our own directory
		// on exit, but never scan or remove other folders in /tmp.
		var err error
		run, err = os.MkdirTemp("/tmp", "coop-gate-run.")
		if err != nil {
			fmt.Fprintf(os.Stderr, "gateslot: cannot create private scratch: %v\n", err)
			return nil, nothing
		}
	}
	env := []string{"TMPDIR=" + run}
	if os.Getenv("GOTMPDIR") == "" {
		env = append(env, "GOTMPDIR="+run)
	}
	return env, func() {
		_ = os.RemoveAll(run)
		if lock != nil {
			lock.Close()
		}
	}
}

// Both gate helpers lock the directory itself. An idle top level can belong
// to a busy compiler, so age alone never establishes that a gate exited.
func lockScratch(dir string) *os.File {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil
	}
	return f
}

// acquire returns the open file of the first free slot of n under dir, trying again every poll. It
// calls waiting once, when every slot is first found busy.
func acquire(dir string, n int, poll time.Duration, waiting func()) (*os.File, error) {
	return acquireUntil(dir, n, poll, time.Now().Add(slotWait), waiting)
}

func acquireUntil(dir string, n int, poll time.Duration, deadline time.Time, waiting func()) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW
	if dir != isolatedSlots {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		flags |= os.O_CREATE
	}
	// An older waiter keeps the next free slot while repeat callers wait
	// here. The directory needs no writable state, even on a read-only bind.
	turn, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer turn.Close()
	admitted, retried := false, false
	for told := false; time.Now().Before(deadline); {
		if !admitted {
			err := syscall.Flock(int(turn.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if errors.Is(err, syscall.EWOULDBLOCK) {
				// Simultaneous launches may both fit. Give the first one
				// a moment to take its slot before reporting a wait.
				if !retried {
					retried = true
					time.Sleep(min(poll, 50*time.Millisecond, time.Until(deadline)))
					continue
				}
				if !told {
					told = true
					waiting()
				}
				time.Sleep(min(poll, time.Until(deadline)))
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("wait for gate slots in %s: %w", dir, err)
			}
			admitted = true
		}
		for i := range n {
			file, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("slot-%d", i)), flags, 0o644)
			if err != nil {
				return nil, err
			}
			info, statErr := file.Stat()
			if statErr != nil || !info.Mode().IsRegular() {
				file.Close()
				return nil, fmt.Errorf("cannot use gate slot %d in %s as a regular file", i, dir)
			}
			err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				if !time.Now().Before(deadline) {
					file.Close()
					break
				}
				return file, nil
			}
			file.Close()
			if !errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, err
			}
		}
		if !told {
			told = true
			waiting()
		}
		time.Sleep(min(poll, time.Until(deadline)))
	}
	return nil, fmt.Errorf("no free slot in %s after %s. The gate did not start. Check running gates and retry", dir, slotWait)
}

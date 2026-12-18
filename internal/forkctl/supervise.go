package forkctl

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// forkStopReapTimeout bounds each exact-label box removal in fork stop. It guards a wedged runtime,
// not speed: a busy Docker answers ps and rm in seconds (3 s failed under make check, 2026-10-02),
// and a timeout here fails the stop with "fix the container runtime", which a slow daemon isn't.
const forkStopReapTimeout = 30 * time.Second

// forkStopSettleTimeout bounds the settling of one stopped fork's filtered runs: a gateway pair, two
// volumes and a filesystem helper are a few dozen Docker calls, each of which a busy host answers in
// seconds. Like forkStopReapTimeout it guards a wedged runtime, not speed.
const forkStopSettleTimeout = 2 * time.Minute

// ForkContainerOwner scopes runtime cleanup to one parent repo, fork name, and the immutable
// workspace generation.
func ForkContainerOwner(repo, name string, generation forkspace.Generation) string {
	canonical := repo
	if resolved, err := filepath.EvalSymlinks(repo); err == nil {
		canonical = resolved
	} else if absolute, absErr := filepath.Abs(repo); absErr == nil {
		canonical = absolute
	}
	sum := sha256.Sum256([]byte(canonical + "\x00" + name + "\x00" + string(generation)))
	return fmt.Sprintf("v2-%x", sum[:12])
}

// forkLoopStopSteps tells a person how to stop fork name's background loop when Coop cannot. The
// worker's command line names no repository, so the check is by its working directory.
func forkLoopStopSteps(name string) string {
	return fmt.Sprintf("list this fork's loops with: pgrep -fl -- '[f]ork %s .*--_detached'; stop only one whose working directory is this repository (lsof -a -d cwd -p <pid>) with: kill -TERM -<pid>, or kill -KILL -<pid> if it stays", name)
}

func workerStateFormatError(repo, name string, err error) error {
	path := forkspace.PidPath(repo, name)
	// A record Coop cannot own may be a start or cleanup record of Coop 11.3.0 or earlier, or whatever
	// replaced a real one. Either can leave a worker that still runs, so the file may go only once no
	// loop for the fork remains. The worker's command line names no repository, so the check is by
	// its working directory.
	recovery := fmt.Sprintf("To clear it, %s; then remove the file: %s; then run: coop fork stop %s", forkLoopStopSteps(name), removeCommand(path), name)
	switch {
	case errors.Is(err, forkspace.ErrOldWorkerState):
		// Its worker may still run and hold boxes under the old owner label, which this Coop no longer
		// derives, so it cannot be stopped here; the file is not touched until no loop for the fork remains.
		return fmt.Errorf("fork %s has a detached-worker record from co:op v8.1.0 or earlier (owner-v1) at %q, which this co:op no longer reads — co:op left it unchanged. %s", name, path, recovery)
	case errors.Is(err, forkspace.ErrUnsupportedWorkerStateVersion):
		return fmt.Errorf("fork %s uses an unsupported detached-worker state version at %q — co:op left the exact file unchanged; use the co:op version that wrote it and do not edit its header", name, path)
	case errors.Is(err, forkspace.ErrNotAStateFile):
		// sed would wait forever on a named pipe and never finish a device, and ls -l lists a
		// folder's contents, so the inspection is ls -ld.
		return fmt.Errorf("fork %s state: %w — co:op left it unchanged (inspect it with: %s). %s", name, err, ui.ShellLine([]string{"ls", "-ld", path}), recovery)
	default:
		return fmt.Errorf("fork %s state at %q is malformed (%v) — co:op left the exact file unchanged and will not infer a process identity from it (inspect it with: %s). %s", name, path, err, ui.ShellLine([]string{"sed", "-n", "1,4p", path}), recovery)
	}
}

// CheckWorkerStateFormat rejects state this Coop cannot own without locking or touching it. Command
// paths call it before runtime probes, prompts, or workspace/metadata changes; locked start and stop
// still parse again so a state replacement after this read cannot bypass the lifecycle authority.
func CheckWorkerStateFormat(repo, name string) error {
	_, err := forkspace.ReadWorkerState(repo, name)
	var pathErr *os.PathError
	switch {
	case err == nil || errors.Is(err, os.ErrNotExist):
		return nil
	case errors.As(err, &pathErr):
		return fmt.Errorf("read fork %s state: %w", name, err)
	default:
		return workerStateFormatError(repo, name, err)
	}
}

// requireNoWorkerLocked refuses a detached start while the fork has a lifecycle record: a live
// worker is already looping, and any other record names a worker Coop cannot confirm (gone, or
// alive but unverifiable) that may have left a box behind, so `coop fork stop` deals with it first.
// The caller holds the lifecycle lock.
func requireNoWorkerLocked(repo, name string) error {
	state, err := forkspace.ReadWorkerState(repo, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return fmt.Errorf("read fork %s state: %w", name, err)
		}
		return workerStateFormatError(repo, name, err)
	}
	switch identity := forkspace.ProcessIdentityOf(state.Pid, state.Token); {
	case identity == forkspace.ProcessIdentityMatch:
		return fmt.Errorf("fork %s already has a loop running (pid %d) — stop it first: coop fork stop %s", name, state.Pid, name)
	case forkspace.OwnerProvablyDead(identity):
		return fmt.Errorf("fork %s has a leftover record from an earlier background loop — clean it up first: coop fork stop %s", name, name)
	case identity == forkspace.ProcessIdentityForeign:
		return forkForeignWorker(repo, name, state)
	default: // a live pid whose start token cannot be read: stop prints how to check it by hand
		return fmt.Errorf("fork %s still has a background loop record — clean it up first: coop fork stop %s", name, name)
	}
}

func forkWorkerRecovery(name string, pid int) string {
	return fmt.Sprintf("inspect it with: ps -p %d -o pid=,lstart=,command=; after verifying it is this fork's worker, run: kill -TERM -%d; if it remains, run: kill -KILL -%d; then retry: coop fork stop %s", pid, pid, pid, name)
}

// forkForeignWorker refuses a record another operating system wrote, as when a coop in a Linux
// container shares this folder with macOS. Its pid is not this kernel's, so the record stays; a coop
// on the system that wrote it can check that pid and stop the loop. When that system is gone, as a
// deleted container is, only the person can tell, so the refusal ends with the guarded removal.
func forkForeignWorker(repo, name string, state forkspace.WorkerState) error {
	system := forkspace.ProcTokenSystem(state.Token)
	return fmt.Errorf("fork %s's background loop (pid %d) was started on %s, so co:op cannot tell from here whether it is still running and keeps its record — stop it on %s: coop fork stop %s. If no coop on %s can reach this folder any more, check that no box of this fork is running, then remove the record: %s; then run: coop fork stop %s",
		name, state.Pid, system, system, name, system, removeCommand(forkspace.PidPath(repo, name)), name)
}

// forkForeignActivity refuses a detached worker's activity record that another operating system
// wrote, the way forkForeignWorker refuses its worker record: it names the system and, for when that
// system is gone, the guarded removal of the record's own file.
func forkForeignActivity(name string, observation forkspace.ExecutionObservation) error {
	system := forkspace.ProcTokenSystem(observation.Record.Token)
	return fmt.Errorf("fork %s's background loop (pid %d) was started on %s, so co:op cannot tell from here whether it is still running and keeps its activity record — stop it on %s: coop fork stop %s. If no coop on %s can reach this folder any more, check that no box of this fork is running, then remove the record: %s; then run: coop fork stop %s",
		name, observation.Record.PID, system, system, name, system, removeCommand(observation.Path()), name)
}

// runningForkNames returns the subset that still needs stop, in order — a live worker, or a leftover
// record whose exact-label cleanup has not run. Merge/rm share this guard so they strand neither.
func runningForkNames(repo string, names []string) []string {
	var live []string
	for _, n := range names {
		if forkspace.NeedsStop(repo, n) {
			live = append(live, n)
		}
	}
	return live
}

// recordStartedFork writes the child's record while detach still holds the lifecycle lock. If that
// fails, the child is killed and reaped before returning: it would find no record and exit on its
// own, but no loop may run, even briefly, without a stop handle.
func recordStartedFork(repo, name string, cmd *exec.Cmd, generation forkspace.Generation) error {
	if err := forkspace.WritePid(repo, name, cmd.Process.Pid, generation); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	return nil
}

// DetachForkLoop re-execs coop as a session-leader background worker whose stdio is
// the fork's log, records its pid, and returns immediately. The worker's command line is
// detachedWorkerArgs. continueCmd is the command that continues this loop as it was started, noted
// beside the record for coop fork stop to repeat (forkspace.WriteWorkerContinue).
func (c *Control) DetachForkLoop(repo, name, agent string, tasks []string, credential, model, effort, presetName string, peers, flags []string, continueCmd string, identity forkspace.Identity) (int, error) {
	if identity.Name != name || !forkspace.ValidGeneration(identity.Generation) {
		return -1, errors.New("detached fork received an invalid generation identity")
	}
	// Hold the per-fork lock that stop uses from this check until the child's record exists. The
	// child's first act is to take the same lock and confirm the record names it, so a start that
	// fails, or a parent that dies, before the record is written leaves a child that exits untouched.
	// Two starts, or a start and a stop, cannot interleave; unrelated forks are not serialized.
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		return -1, forkLockError(repo, name, err, "retry the original coop fork command")
	}
	defer unlock()
	if _, refusal := ForkWorkspace(repo, name); refusal != nil {
		return 1, fmt.Errorf("fork %s was removed before its detached worker could start", name)
	}
	if err := requireNoWorkerLocked(repo, name); err != nil {
		return 1, err
	}
	logf, err := forkspace.OpenLog(repo, name)
	if err != nil {
		return -1, forkLogError(repo, name, err)
	}
	defer logf.Close()
	self, err := os.Executable()
	if err != nil {
		return -1, fmt.Errorf("locate coop binary: %w", err)
	}
	// The worker re-parses the who-runs positional, so forward ONE token: a preset name (the worker
	// re-loads it), or the composed target (composeTarget round-trips the fork's one-off
	// model/account). A fork picks one, so a preset means no target to compose.
	who := presetName
	if who == "" {
		who, err = composeTarget(agent, model, effort, credential)
		if err != nil {
			return -1, err
		}
	}
	reExec := detachedWorkerArgs(name, who, tasks, peers, flags)
	cmd := exec.Command(self, reExec...)
	cmd.Dir = repo // ResolveRepo finds the parent repo, then the worker resumes the fork
	cmd.Stdout, cmd.Stderr, cmd.Stdin = logf, logf, nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	if err := recordStartedFork(repo, name, cmd, identity.Generation); err != nil {
		return -1, fmt.Errorf("record fork %s worker state: %w — the worker was stopped; fix %s, then retry the original coop fork command", name, err, forkspace.StateDir(repo))
	}
	_ = forkspace.WriteWorkerContinue(repo, name, continueCmd) // a hint: without it, stop names only the agent
	// The worker launched. That is all this confirms — the task work itself has not started yet,
	// so the lines below are the two commands that watch and end it, not a result.
	ui.OK("Started fork %s in the background", name)
	ui.Note("")
	ui.Note("  Agent: %s", who) // the target the worker runs, model included, as coop fork ls shows it
	ui.Note("  Logs:  coop fork logs %s --follow", name)
	ui.Note("  Stop:  coop fork stop %s", name)
	return 0, nil
}

// detachedWorkerArgs is the command line a detached start re-executes coop with. The who-runs slot
// (a preset name or the composed target) and each --peer are forwarded, so the worker re-loads the
// same recipe and scope, as is each --tasks queue (absolute, resolved by the caller) in its order; no
// --tasks lets the worker derive the project's queues itself. flags carries the launch's other loop
// flags and its egress flags verbatim, because the worker re-parses them and admits its own policy at
// loop start.
func detachedWorkerArgs(name, who string, tasks, peers, flags []string) []string {
	args := []string{"fork", name, who, "--loop", "--_detached"}
	for _, queue := range tasks {
		args = append(args, "--tasks", queue)
	}
	for _, peer := range peers {
		args = append(args, "--peer", peer)
	}
	return append(args, flags...)
}

func (c *Control) ForkLogs(args []string) (int, error) {
	follow, all, task, words, err := LogsOptions(args, "coop fork logs", "coop fork logs myfork --task my-task")
	if err != nil {
		return 2, err
	}
	var pos []string
	for _, x := range words {
		if strings.HasPrefix(x, "-") {
			return 2, ui.UnknownOptionAmong(x, "coop fork logs", []string{"--follow", "-f", "--all", "--task"})
		}
		pos = append(pos, x)
	}
	name, err := oneForkName("logs", "coop fork logs [<name>] [--follow] [--all]", pos)
	if err != nil {
		return 2, err
	}
	if name != "" && !forkspace.ValidExistingName(name) {
		return 2, InvalidForkName(name, "coop fork logs")
	}
	if task != "" && name == "" {
		return 2, ui.MissingArgument("fork name", "coop fork logs", "coop fork logs <name> --task <id> [--follow]")
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	if err := forkspace.EnsureStateDir(repo); err != nil {
		return -1, fmt.Errorf("prepare fork log state: %w", err)
	}
	var mu sync.Mutex
	if name != "" {
		if _, refusal := ForkWorkspace(repo, name); refusal != nil {
			return 2, refusal // not a silent exit 0
		}
		if task != "" {
			return c.forkTaskLog(repo, name, task, follow)
		}
		opened, err := streamLog(forkspace.LogPath(repo, name), "", follow, follow && !all, os.Stdout, &mu)
		if err != nil {
			return 1, forkLogError(repo, name, err)
		}
		if !opened {
			ui.Note("Fork %s has no log output yet.", name)
		}
		return 0, nil
	}
	names, err := forkspace.Names(repo)
	if err != nil {
		return -1, err
	}
	if len(names) == 0 {
		ui.Note("No forks yet.")
		return 0, nil
	}
	if !follow {
		var failures []error
		for _, n := range names {
			opened, err := streamLog(forkspace.LogPath(repo, n), n, false, false, os.Stdout, &mu)
			if err != nil {
				failures = append(failures, forkLogError(repo, n, err))
			} else if !opened {
				ui.Note("Fork %s has no log output yet.", n)
			}
		}
		if len(failures) > 0 {
			return 1, fmt.Errorf("read fork logs: %w", errors.Join(failures...))
		}
		return 0, nil
	}
	// Follow every fork at once, prefixed (compose-style). Followers never return,
	// so this blocks until Ctrl-C.
	var wg sync.WaitGroup
	results := make(chan error, len(names))
	for _, n := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			opened, err := streamLog(forkspace.LogPath(repo, name), name, true, !all, os.Stdout, &mu)
			if err != nil {
				err = forkLogError(repo, name, err)
				mu.Lock()
				ui.Error("%v", err)
				mu.Unlock()
			} else if !opened {
				mu.Lock()
				ui.Note("Fork %s has no log output yet.", name)
				mu.Unlock()
			}
			results <- err
		}(n)
	}
	wg.Wait()
	close(results)
	failed := 0
	for err := range results {
		if err != nil {
			failed++
		}
	}
	if failed > 0 {
		return 1, fmt.Errorf("%s failed; see the errors above, fix the log paths, and retry", ui.Count(failed, "fork log stream"))
	}
	return 0, nil
}

// forkLockError says why a fork's lifecycle lock could not be taken, then how to retry. A lock file
// holds nothing, and no Coop process holds a lock through a name it refused, so whatever Coop found
// there can go.
func forkLockError(repo, name string, err error, retry string) error {
	if errors.Is(err, forkspace.ErrNotAStateFile) {
		return fmt.Errorf("lock fork %s state: %w — remove it: %s, then %s", name, err, removeCommand(forkspace.LockPath(repo, name)), retry)
	}
	return fmt.Errorf("lock fork %s state: %w — check permissions on %s, then %s", name, err, forkspace.StateDir(repo), retry)
}

// forkLogError says why a fork's log could not be opened, for reading or for a loop's output.
func forkLogError(repo, name string, err error) error {
	path := forkspace.LogPath(repo, name)
	if errors.Is(err, forkspace.ErrNotAStateFile) {
		// No permission change turns it into a log, and a log only holds a worker's output, so
		// removing whatever is there loses nothing Coop needs.
		return fmt.Errorf("fork %s log: %w — remove it: %s, then retry", name, err, removeCommand(path))
	}
	return fmt.Errorf("fork %s log %s: %w — fix ownership or permissions under %s and retry", name, path, err, forkspace.StateDir(repo))
}

// removeCommand is the shell command that removes what is at path; rm refuses a folder.
func removeCommand(path string) string {
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		return ui.ShellLine([]string{"rmdir", "--", path})
	}
	return ui.ShellLine([]string{"rm", "--", path})
}

// StreamLog prints one log to w, following it when follow, and reports whether there was one: the
// way coop fork logs prints a single fork's, for coop loop logs. A follow starts at the latest run
// unless all.
func StreamLog(path string, follow, all bool, w io.Writer) (bool, error) {
	var mu sync.Mutex
	return streamLog(path, "", follow, follow && !all, w, &mu)
}

// logChunkLimit bounds how much of one log line streamLog holds. A longer line prints in pieces, so
// a line that never ends cannot use up memory.
const logChunkLimit = 64 << 10

// streamLog prints a log file (optionally prefixed and followed) to w under mu, and reports whether
// there was a log; a missing one is not an error. forkspace.OpenStateFile opens it, and its size is
// not capped: a log is printed as it is read. With a prefix, a piece that does not end its line
// gets a newline, so another fork's output never starts mid-line. With latestRun it starts at the
// line that began the log's latest run: a log keeps every run, and a follow is for the current one.
func streamLog(path, prefix string, follow, latestRun bool, w io.Writer, mu *sync.Mutex) (bool, error) {
	f, err := forkspace.OpenStateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // no output yet
	}
	if err != nil {
		return true, err
	}
	defer f.Close()
	if latestRun {
		if err := seekLatestRun(f); err != nil {
			return true, err
		}
	}
	r := bufio.NewReaderSize(f, logChunkLimit)
	for {
		line, err := r.ReadSlice('\n')
		if len(line) > 0 {
			mu.Lock()
			if prefix != "" {
				end := ""
				if line[len(line)-1] != '\n' {
					end = "\n"
				}
				fmt.Fprintf(w, "%s | %s%s", prefix, line, end)
			} else {
				_, _ = w.Write(line)
			}
			mu.Unlock()
		}
		switch {
		case err == nil || errors.Is(err, bufio.ErrBufferFull):
		case err == io.EOF:
			if !follow {
				return true, nil
			}
			time.Sleep(300 * time.Millisecond)
		default:
			return true, err
		}
	}
}

// seekLatestRun moves f to the start of the last line that began a run (forkspace.IsLogRunStart),
// or leaves it at the start when the log holds one run. A run is not cut, so the whole log is read
// to find the line.
func seekLatestRun(f *os.File) error {
	r := bufio.NewReaderSize(f, logChunkLimit)
	var pos, latest int64
	lineStart := true
	for {
		line, err := r.ReadSlice('\n')
		if lineStart && err == nil && forkspace.IsLogRunStart(strings.TrimRight(string(line), "\r\n")) {
			latest = pos
		}
		pos += int64(len(line))
		lineStart = err == nil
		if err == io.EOF {
			break
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}
	_, err := f.Seek(latest, io.SeekStart)
	return err
}

func (c *Control) ForkStop(args []string) (int, error) { return c.forkStop(args, true) }

// StopBeforeDestroy stops fork name for coop fork rm --force and --fresh, which delete or recreate
// it next: the stop prints its own lines, but not the hint to continue a fork about to go.
func (c *Control) StopBeforeDestroy(name string) (int, error) {
	return c.forkStop([]string{name}, false)
}

func (c *Control) forkStop(args []string, continueHint bool) (int, error) {
	const usage = "coop fork stop <name>"
	if len(args) == 0 || args[0] == "" {
		return 2, ui.MissingArgument("fork name", "coop fork stop", usage)
	}
	name, err := oneForkName("stop", usage, args)
	if err != nil {
		return 2, err
	}
	if !forkspace.ValidExistingName(name) {
		return 2, InvalidForkName(name, "coop fork stop")
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	workspaceExists := pathExists(forkspace.Workspace(repo, name))
	stateExists := pathExists(forkspace.PidPath(repo, name))
	generationExists := pathExists(forkspace.GenerationPath(repo, name))
	if !workspaceExists && !stateExists && !generationExists {
		return 2, NoSuchFork(name) // not "not running"
	}
	if err := CheckWorkerStateFormat(repo, name); err != nil {
		return 1, err
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		return -1, forkLockError(repo, name, err, "retry: coop fork stop "+name)
	}
	defer unlock()
	workspaceExists = pathExists(forkspace.Workspace(repo, name))
	forkIdentity, hasGeneration, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return 1, fmt.Errorf("read fork %s generation before stop: %w", name, err)
	}
	state, err := forkspace.ReadWorkerState(repo, name)
	if errors.Is(err, os.ErrNotExist) {
		// Stop owns detached workers, not live foreground/ACP sessions. It does, however, own stale
		// cleanup evidence for this exact generation: a dead foreground supervisor cannot reap its
		// own runtime or activity record, and retaining that proof forever would make rm/merge/fresh
		// permanently impossible. Reap only provably-dead records by their exact execution label.
		needsWorkerReap := hasGeneration && !workspaceExists
		var stale []forkspace.ExecutionObservation
		if hasGeneration {
			observations, problems := forkspace.Executions(repo)
			if len(problems) > 0 {
				return 1, fmt.Errorf("fork %s activity registry is unreadable: %w", name, errors.Join(problems...))
			}
			for _, observation := range observations {
				if observation.Record.Fork == nil || *observation.Record.Fork != forkIdentity {
					continue
				}
				if observation.Record.Role == forkspace.ExecutionRoleDetachedWorker && !observation.Stale {
					if observation.Foreign {
						return 1, forkForeignActivity(name, observation)
					}
					return 1, fmt.Errorf("fork %s has detached-worker activity %s without worker state; its process identity is still live or unverified. To stop it, %s; then run: coop fork stop %s", name, observation.Record.ID, forkLoopStopSteps(name), name)
				}
				if observation.Stale {
					stale = append(stale, observation)
					if observation.Record.Role == forkspace.ExecutionRoleDetachedWorker {
						needsWorkerReap = true
					}
				}
			}
		}
		if needsWorkerReap || len(stale) > 0 {
			if err := c.ensureRuntime(); err != nil {
				return -1, fmt.Errorf("fork %s orphan cleanup needs its container runtime: %w", name, err)
			}
			removed := 0
			for _, observation := range stale {
				labels := map[string]string{
					box.LabelForkOwner:      ForkContainerOwner(repo, name, forkIdentity.Generation),
					box.LabelForkGeneration: string(forkIdentity.Generation),
					box.LabelExecution:      observation.Record.ID,
				}
				reapCtx, cancelReap := context.WithTimeout(context.Background(), forkStopReapTimeout)
				n, reapErr := c.rt.RemoveByLabels(reapCtx, labels)
				cancelReap()
				if reapErr != nil {
					return 1, fmt.Errorf("fork %s stale sandbox %s cleanup failed: %w", name, observation.Record.ID, reapErr)
				}
				removed += n
				if err := forkspace.EndExecution(repo, observation.Record); err != nil {
					return 1, fmt.Errorf("fork %s runtime is gone, but stale activity %s could not be retired: %w", name, observation.Record.ID, err)
				}
			}
			if removed > 0 {
				ui.Detail("removed %s", ui.Count(removed, "orphaned box container"))
			}
		}
		if needsWorkerReap {
			labels := map[string]string{
				box.LabelForkOwner:      ForkContainerOwner(repo, name, forkIdentity.Generation),
				box.LabelForkGeneration: string(forkIdentity.Generation),
				box.LabelForkWorker:     box.LabelOn,
			}
			reapCtx, cancelReap := context.WithTimeout(context.Background(), forkStopReapTimeout)
			n, reapErr := c.rt.RemoveByLabels(reapCtx, labels)
			cancelReap()
			if reapErr != nil {
				return 1, fmt.Errorf("fork %s has no worker state, but exact-generation box cleanup failed: %w", name, reapErr)
			}
			if n > 0 {
				ui.Detail("removed %s", ui.Count(n, "orphaned box container"))
			}
			if err := forkspace.RemoveDeadForkExecutionsLocked(repo, forkIdentity, forkspace.ExecutionRoleDetachedWorker); err != nil {
				return 1, fmt.Errorf("fork %s runtime is gone, but its activity record cleanup failed: %w", name, err)
			}
		}
		if needsWorkerReap || len(stale) > 0 {
			c.settleForkRuns(name, forkspace.Workspace(repo, name))
		}
		if hasGeneration && (needsWorkerReap || len(stale) > 0) {
			handed, err := tasks.PauseForkAssignments(repo, forkIdentity)
			PrintForkTaskCopiesDiffer(name, handed...)
			if err != nil {
				return 1, fmt.Errorf("fork %s stopped, but pausing its task assignment failed: %w", name, err)
			}
		}
		_ = forkspace.RemoveWorkerContinue(repo, name) // the note of a worker that ended by itself
		ui.Note("Fork %s is not running.", name)
		return 0, nil
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return -1, fmt.Errorf("read fork %s state: %w — check permissions on %s, then retry: coop fork stop %s", name, err, forkspace.PidPath(repo, name), name)
	}
	if err != nil {
		return 1, workerStateFormatError(repo, name, err)
	}
	if !hasGeneration || forkIdentity.Generation != state.Generation {
		return 1, fmt.Errorf("fork %s worker state generation does not match host generation authority", name)
	}
	resume := forkspace.ReadWorkerContinue(repo, name) // read before the cleanup below removes it with the record
	pid, token := state.Pid, state.Token
	identity := forkspace.ProcessIdentityOf(pid, token)
	switch identity {
	case forkspace.ProcessIdentityUnknown:
		return 1, fmt.Errorf("fork %s worker identity for pid %d could not be verified — %s", name, pid, forkWorkerRecovery(name, pid))
	case forkspace.ProcessIdentityForeign:
		return 1, forkForeignWorker(repo, name, state)
	}
	// From here a worker really is being signalled, so the narration starts — a "stopping" line
	// above a refusal would describe work that never happened.
	ui.Note("Stopping fork %s", name)
	// The record stays as it is until the box is gone. If anything below fails, a dead worker's
	// record is what the next stop retries with, and it keeps a new start from stranding an orphan.
	if err := c.ensureRuntime(); err != nil {
		return -1, fmt.Errorf("fork %s cleanup needs its container runtime: %w — fix the runtime, then retry: coop fork stop %s", name, err, name)
	}
	// The worker is a session leader (Setsid); signal its whole group, falling back to the single
	// pid. Revalidate the start token immediately before every signal so PID reuse cannot target an
	// unrelated same-user process.
	killGroup := func(sig syscall.Signal) error {
		if pid <= 1 {
			return fmt.Errorf("refuse invalid detached worker pid %d", pid)
		}
		switch identity := forkspace.ProcessIdentityOf(pid, token); {
		case forkspace.OwnerProvablyDead(identity):
			return nil
		case identity != forkspace.ProcessIdentityMatch:
			return errors.New("worker identity became unreadable")
		}
		if forkspace.SignalPID(-pid, sig) != nil {
			_ = forkspace.SignalPID(pid, sig)
		}
		return nil
	}
	// An unreadable activity registry stops the cleanup below, so refuse before any signal: a stop
	// that kills the worker and then refuses leaves the fork half stopped.
	if hasGeneration {
		if _, problems := forkspace.Executions(repo); len(problems) > 0 {
			return 1, fmt.Errorf("fork %s activity registry is unreadable: %w — nothing was stopped; resolve the reported registry error, then retry: coop fork stop %s", name, errors.Join(problems...), name)
		}
	}
	if identity == forkspace.ProcessIdentityMatch {
		if err := killGroup(syscall.SIGTERM); err != nil {
			return 1, fmt.Errorf("fork %s was not signaled because %w — %s", name, err, forkWorkerRecovery(name, pid))
		}
		exited, err := waitForExit(pid, token, 3*time.Second)
		if err != nil {
			return 1, fmt.Errorf("fork %s stop paused because %w — %s", name, err, forkWorkerRecovery(name, pid))
		}
		if !exited {
			if err := killGroup(syscall.SIGKILL); err != nil {
				return 1, fmt.Errorf("fork %s was not killed because %w — %s", name, err, forkWorkerRecovery(name, pid))
			}
			exited, err = waitForExit(pid, token, 2*time.Second)
			if err != nil {
				return 1, fmt.Errorf("fork %s stop paused because %w — %s", name, err, forkWorkerRecovery(name, pid))
			}
		}
		if !exited {
			return 1, fmt.Errorf("fork %s (pid %d) did not exit after SIGKILL — retry: coop fork stop %s", name, pid, name)
		}
	}
	// Tear down the loop's box if a SIGKILL'd `docker run` client orphaned it (--rm never fires on
	// SIGKILL): the box has a repo-scoped owner label, so remove exactly this fork's container(s).
	// rm -f (not just kill) so the orphan doesn't linger Exited — its run client is dead and won't.
	reapCtx, cancelReap := context.WithTimeout(context.Background(), forkStopReapTimeout)
	labels := map[string]string{
		box.LabelForkOwner:      ForkContainerOwner(repo, name, state.Generation),
		box.LabelForkGeneration: string(state.Generation),
		box.LabelForkWorker:     box.LabelOn,
	}
	n, reapErr := c.rt.RemoveByLabels(reapCtx, labels)
	cancelReap()
	if reapErr != nil {
		return 1, fmt.Errorf("fork %s worker stopped, but its box reap failed: %w — fix the container runtime, then retry: coop fork stop %s", name, reapErr, name)
	}
	if hasGeneration {
		// A killed loop can leave its child supervisor's sandbox record behind. Retire only dead
		// loop children after verifying their exact runtime is gone; live editor sessions stay held.
		observations, problems := forkspace.Executions(repo)
		if len(problems) > 0 {
			return 1, fmt.Errorf("fork %s activity registry is unreadable: %w — cleanup state is kept; resolve the reported registry error, then retry: coop fork stop %s", name, errors.Join(problems...), name)
		}
		for _, observation := range observations {
			record := observation.Record
			if !observation.Stale || record.Fork == nil || *record.Fork != forkIdentity ||
				record.Kind != forkspace.ExecutionForkLoop || record.Role != forkspace.ExecutionRoleSandbox {
				continue
			}
			labels := map[string]string{
				box.LabelForkOwner:      ForkContainerOwner(repo, name, forkIdentity.Generation),
				box.LabelForkGeneration: string(forkIdentity.Generation),
				box.LabelExecution:      record.ID,
			}
			reapCtx, cancelReap := context.WithTimeout(context.Background(), forkStopReapTimeout)
			removed, reapErr := c.rt.RemoveByLabels(reapCtx, labels)
			cancelReap()
			if reapErr != nil {
				return 1, fmt.Errorf("fork %s stale loop sandbox %s cleanup failed: %w — fix the container runtime, then retry: coop fork stop %s", name, record.ID, reapErr, name)
			}
			n += removed
			if err := forkspace.EndExecution(repo, record); err != nil {
				return 1, fmt.Errorf("fork %s runtime is gone, but stale loop activity %s could not be retired: %w — cleanup state is kept; resolve the reported registry error, then retry: coop fork stop %s", name, record.ID, err, name)
			}
		}
		if err := forkspace.RemoveDeadForkExecutionsLocked(repo, forkIdentity, forkspace.ExecutionRoleDetachedWorker); err != nil {
			return 1, fmt.Errorf("fork %s worker and box are gone, but its activity record cleanup failed: %w", name, err)
		}
	}
	if n > 0 {
		ui.Detail("removed %s", ui.Count(n, "orphaned box container"))
	}
	c.settleForkRuns(name, forkspace.Workspace(repo, name))
	if err := forkspace.RemoveWorkerState(repo, name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 1, fmt.Errorf("fork %s box is gone, but its cleanup state could not be cleared: %w — inspect it and its parent with: %s; remove any obstruction or restore parent write permission, then retry: coop fork stop %s", name, err, ui.ShellLine([]string{"ls", "-ld", forkspace.PidPath(repo, name), forkspace.StateDir(repo)}), name)
	}
	_ = forkspace.RemoveWorkerContinue(repo, name)
	if hasGeneration {
		handed, err := tasks.PauseForkAssignments(repo, forkIdentity)
		PrintForkTaskCopiesDiffer(name, handed...)
		if err != nil {
			return 1, fmt.Errorf("fork %s worker and box stopped, but pausing its task assignment failed: %w", name, err)
		}
	}
	ui.Note("")
	ui.OK("Fork %s stopped", name)
	// The start noted the command with the loop's own queues and network flags. A worker started
	// without that note resumes as a bare coop fork does: the fork's saved target, in the background.
	// Naming only its agent here would switch the fork to that agent's default model and account.
	if resume == "" && ReadForkAgent(forkspace.Workspace(repo, name)) != "" {
		resume = fmt.Sprintf("coop fork %s --loop -d", name)
	}
	if continueHint && resume != "" {
		ui.Note("")
		ui.Note("  Continue: %s", resume)
	}
	return 0, nil
}

// settleForkRuns finishes what the fork's coop left at the runtime once it is gone. A worker that was
// killed, by a person or by this stop's own escalation, cannot tear down its filtered runs, and the
// box reap above finds only the agent's box: the gateway pair, the volumes and the filesystem helper of
// each run carry the run's own labels, not the fork's, so they would run until the next launch settled
// them. It never fails the stop: what it could not finish stays pending for the next launch, and
// refusing to stop would hold a fork that nothing else can free. A run it could not finish is named
// with the command that finishes it.
func (c *Control) settleForkRuns(name, workspace string) {
	settle := c.settleRuns
	if settle == nil {
		settle = box.RecoverWorkspaceRuns
	}
	ctx, cancel := context.WithTimeout(context.Background(), forkStopSettleTimeout)
	defer cancel()
	settled, err := settle(ctx, c.rt, workspace)
	if settled > 0 {
		ui.Detail("recovered %s whose coop process is gone (coop net runs --all-projects)", ui.Count(settled, "interrupted filtered run"))
	}
	if err != nil {
		ui.Warning("co:op could not finish removing the network containers of fork "+name,
			err.Error(), "Remove them with: coop net recover")
	}
}

// waitForExit polls until the recorded worker is gone or timeout elapses; a reused PID is not the
// worker and therefore counts as exited.
func waitForExit(pid int, token string, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		switch identity := forkspace.ProcessIdentityOf(pid, token); {
		case forkspace.OwnerProvablyDead(identity):
			return true, nil
		case identity != forkspace.ProcessIdentityMatch:
			return false, errors.New("worker identity became unreadable")
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

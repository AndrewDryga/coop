package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A background loop (coop loop -d) is the same loop run by a re-executed coop with no terminal: its
// output goes to the project's loop log, its execution record (local-loop, detached-worker) is how
// coop status --json, coop loop stop and a second start find it, and it notes how it ended for
// coop status --json. It shares the one-loop-per-checkout lock with a foreground loop.

// workerOption marks the re-executed worker; only detachLoop passes it.
const workerOption = "--_detached"

const (
	loopLogsUsage = "coop loop logs [--follow] [--all] [--task <id>]"
	loopStopUsage = "coop loop stop"
)

// loopWorkerRegistration bounds how long a background start waits for its worker's record: the
// worker writes it first, so this guards a stalled exec, not the loop's own start.
var loopWorkerRegistration = 10 * time.Second

// loopStopWait bounds how long coop loop stop waits for the loop to tear down its box and services
// after SIGTERM, past the minute another loop start waits for one that is stopping.
var loopStopWait = 90 * time.Second

// takeDetachOptions removes -d/--detach and the worker's own option from a loop's arguments.
func takeDetachOptions(args []string) (rest []string, detach, worker bool) {
	for _, arg := range args {
		switch arg {
		case "-d", "--detach":
			detach = true
		case workerOption:
			worker = true
		default:
			rest = append(rest, arg)
		}
	}
	return rest, detach, worker
}

// detachLoop starts the checked loop in the background. It refuses where the command was typed
// what the worker would refuse in its log: another loop in this checkout, and network access or
// build files no person approved. Then it re-executes coop as a session leader whose output is the
// loop log, waits until the worker's record is there for coop status and coop loop stop to find,
// and returns.
func (a *app) detachLoop(repo string, check box.RunSpec, workerArgs []string) (int, error) {
	if err := refuseBackgroundLoop(repo); err != nil {
		return 1, err
	}
	if err := loop.CheckCheckoutFree(a.cfg, repo); err != nil {
		return 1, err
	}
	if err := box.CheckNetworkApproval(a.cfg.Clone(), check, a.network.admission()); err != nil {
		return 1, err
	}
	if err := box.CheckProjectBuild(a.cfg.Clone(), a.rt, check, a.network.admission()); err != nil {
		return 1, err
	}
	logf, err := forkspace.OpenLoopLog(repo)
	if err != nil {
		return 1, fmt.Errorf("open the loop log %s: %w", forkspace.LoopLogPath(repo), err)
	}
	defer logf.Close()
	self, err := os.Executable()
	if err != nil {
		return -1, fmt.Errorf("locate coop binary: %w", err)
	}
	dir, err := os.Getwd() // the worker resolves the project and any relative --tasks as this command did
	if err != nil {
		return -1, err
	}
	reExec := append(append([]string{"loop"}, workerArgs...), workerOption)
	cmd := exec.Command(self, reExec...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr, cmd.Stdin = logf, logf, nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 1, fmt.Errorf("start the background loop: %w", err)
	}
	pid := cmd.Process.Pid
	exited := make(chan int, 1)
	go func() {
		_ = cmd.Wait()
		exited <- cmd.ProcessState.ExitCode()
	}()
	deadline := time.Now().Add(loopWorkerRegistration)
	for registered := false; !registered && time.Now().Before(deadline); {
		select {
		case code := <-exited:
			return 1, ui.CommandFailed("The background loop stopped before it started",
				fmt.Sprintf("Its process ended with exit status %d.", code),
				[2]string{"Read its output:", "coop loop logs"})
		case <-time.After(50 * time.Millisecond):
		}
		loops, _ := forkspace.BackgroundLoops(repo)
		for _, observation := range loops {
			registered = registered || (observation.Running && observation.Record.PID == pid)
		}
		if !registered && !time.Now().Before(deadline) {
			// Without its record nothing could find or stop it later, so it is stopped now.
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			return 1, ui.CommandFailed("The background loop did not start",
				fmt.Sprintf("Its process wrote no activity record within %s, so co:op stopped it.", loopWorkerRegistration),
				[2]string{"Read its output:", "coop loop logs"})
		}
	}
	ui.OK("Started the loop in the background")
	ui.Note("")
	ui.Note("  Logs:  coop loop logs --follow")
	ui.Note("  Stop:  coop loop stop")
	return 0, nil
}

// refuseBackgroundLoop refuses a start while a background loop of this checkout runs, or has a
// record whose process cannot be checked. A worker still starting holds no checkout lock yet, so
// its record is what keeps a second start out. Records of workers that are provably gone are
// retired on the way.
func refuseBackgroundLoop(repo string) error {
	loops, problems := forkspace.BackgroundLoops(repo)
	if len(problems) > 0 {
		return fmt.Errorf("read the project's activity records: %w", errors.Join(problems...))
	}
	for _, observation := range loops {
		record := observation.Record
		switch {
		case observation.Running:
			return ui.CommandFailed(fmt.Sprintf("A background loop is already running in %s (pid %d)", repo, record.PID),
				"Two loops in one checkout reject each other's work.",
				[2]string{"Follow it:", "coop loop logs --follow"}, [2]string{"Stop it:", "coop loop stop"})
		case observation.Stale:
			_ = forkspace.EndExecution(repo, record)
		default:
			return unverifiedLoopWorker(observation)
		}
	}
	return nil
}

func unverifiedLoopWorker(observation forkspace.ExecutionObservation) error {
	pid := observation.Record.PID
	if observation.Foreign {
		return fmt.Errorf("the background loop (pid %d) was started on %s, so co:op cannot tell from here whether it still runs — stop it there with: coop loop stop; if that system is gone, remove its record: %s",
			pid, forkspace.ProcTokenSystem(observation.Record.Token), "rm -- "+shellword.Quote(observation.Path()))
	}
	return fmt.Errorf("the background loop (pid %d) could not be checked — inspect it with: ps -p %d -o pid=,lstart=,command=; if it is gone, remove its record: %s",
		pid, pid, "rm -- "+shellword.Quote(observation.Path()))
}

// runLoopWorker is the re-executed background loop. Its first act is its record, so the start that
// launched it can return; it ends the record last, after the note of how it ended.
func (a *app) runLoopWorker(args []string) (code int, err error) {
	repo, err := box.ResolveBoxRepo(a.cfg)
	if err != nil {
		return -1, err
	}
	record, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionLocalLoop, Role: forkspace.ExecutionRoleDetachedWorker, Workspace: repo,
		SourceID: "background-loop",
	})
	if err != nil {
		return 1, fmt.Errorf("record the background loop: %w", err)
	}
	defer func() {
		_ = forkspace.WriteLoopExit(repo, forkspace.LoopExit{
			PID: record.PID, StartedAt: record.StartedAt, EndedAt: time.Now().UTC(), ExitCode: code, Error: loopExitReason(err),
		})
		_ = forkspace.EndExecution(repo, record)
	}()
	// Two starts that raced past each other's check: the later one leaves.
	loops, _ := forkspace.BackgroundLoops(repo)
	for _, other := range loops {
		if other.Running && other.Record.ID != record.ID && other.Record.StartedAt.Before(record.StartedAt) {
			return 1, fmt.Errorf("a background loop is already running in %s (pid %d) — follow it: coop loop logs --follow; stop it: coop loop stop", repo, other.Record.PID)
		}
	}
	_ = forkspace.RemoveLoopExit(repo)
	return a.startLoop(args, false, attemptMarks(repo, forkspace.LoopLogPath(repo), os.Stderr))
}

// attemptMarks is a loop's RunSpec.MarkLog for the log at logPath, which log is open on, so coop
// loop logs --task and coop fork logs --task can print one task's attempts. A run whose marks
// cannot be written goes on, and a warning says its log cannot be read task by task.
func attemptMarks(repo, logPath string, log *os.File) func(string) {
	marker, err := forkspace.OpenAttemptMarker(repo, logPath, log)
	if err != nil {
		ui.Warn("Task attempts are not marked in %s: %v", logPath, err)
		return nil
	}
	failed := false
	return func(task string) {
		var err error
		// Held, no ui line can land between the log's size the mark reads and the mark itself.
		ui.HoldStderr(func() { err = marker.Mark(task) })
		if err != nil && !failed {
			failed = true
			ui.Warn("Task attempts are no longer marked in %s: %v", logPath, err)
		}
	}
}

// loopExitReason is what the exit note keeps of a failure: a refusal block's headline and cause,
// else the error's first line, bounded.
func loopExitReason(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var usage *ui.UsageError
	if errors.As(err, &usage) {
		msg = strings.TrimSpace(usage.Headline + ". " + usage.Cause)
	}
	msg, _, _ = strings.Cut(msg, "\n")
	if r := []rune(strings.TrimSpace(msg)); len(r) > 300 {
		msg = string(r[:299]) + "…"
	}
	return strings.TrimSpace(msg)
}

// cmdLoopLogs prints the background loop's log, and with --follow keeps printing it until Ctrl-C.
func (a *app) cmdLoopLogs(args []string) (int, error) {
	follow, all, task, rest, err := forkctl.LogsOptions(args, "coop loop logs", "coop loop logs --task my-task")
	if err != nil {
		return 2, err
	}
	if len(rest) > 0 {
		return 2, ui.ExtraArgument(rest[0], "coop loop logs", loopLogsUsage, []string{"--follow", "-f", "--all", "--task"})
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	log := forkspace.LoopLogPath(repo)
	var opened, attempts bool
	if task == "" {
		opened, err = forkctl.StreamLog(log, follow, all, os.Stdout)
	} else {
		attempts, err = forkctl.LogTaskAttempts(a.cfg, repo, log, task, "coop loop logs")
		if usage := (*ui.UsageError)(nil); errors.As(err, &usage) {
			return 2, err
		} else if err != nil {
			return 1, err
		}
		opened, err = forkctl.StreamTaskLog(log, task, follow, os.Stdout)
	}
	switch {
	case err != nil:
		return 1, fmt.Errorf("read the loop log %s: %w", log, err)
	case !opened:
		ui.Note("No background loop has run in this project yet.")
	case task != "" && !attempts:
		ui.Note("The loop log has no attempt of task %s yet.", task)
	}
	return 0, nil
}

// cmdLoopStop stops the background loop: SIGTERM, which every loop treats as a stop that removes the
// box and the run's services first, then SIGKILL to its process group if that teardown does not
// finish. A killed loop cannot end its record, so stop does; the next loop start removes a box it left.
func (a *app) cmdLoopStop(args []string) (int, error) {
	if len(args) > 0 {
		return 2, ui.ExtraArgument(args[0], "coop loop stop", loopStopUsage, nil)
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	loops, problems := forkspace.BackgroundLoops(repo)
	if len(problems) > 0 {
		return 1, fmt.Errorf("read the project's activity records: %w", errors.Join(problems...))
	}
	var live []forkspace.ExecutionRecord
	for _, observation := range loops {
		switch {
		case observation.Running:
			live = append(live, observation.Record)
		case observation.Stale:
			_ = forkspace.EndExecution(repo, observation.Record)
		default:
			return 1, unverifiedLoopWorker(observation)
		}
	}
	if len(live) == 0 {
		ui.Note("No background loop is running in this project.")
		return 0, nil
	}
	for _, record := range live {
		if err := stopLoopWorker(repo, record); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func stopLoopWorker(repo string, record forkspace.ExecutionRecord) error {
	pid, token := record.PID, record.Token
	signal := func(sig syscall.Signal) error {
		switch identity := forkspace.ProcessIdentityOf(pid, token); {
		case forkspace.OwnerProvablyDead(identity):
			return nil
		case identity != forkspace.ProcessIdentityMatch:
			return fmt.Errorf("the background loop's identity (pid %d) became unreadable — inspect it with: ps -p %d -o pid=,lstart=,command=", pid, pid)
		}
		// The worker leads its own session (Setsid): signal its group, or the pid alone.
		if forkspace.SignalPID(-pid, sig) != nil {
			_ = forkspace.SignalPID(pid, sig)
		}
		return nil
	}
	ui.Note("Stopping the background loop (pid %d)", pid)
	if err := signal(syscall.SIGTERM); err != nil {
		return err
	}
	if waitForLoopExit(pid, token, loopStopWait) {
		ui.OK("Stopped the background loop")
		return nil
	}
	if err := signal(syscall.SIGKILL); err != nil {
		return err
	}
	if !waitForLoopExit(pid, token, 5*time.Second) {
		return fmt.Errorf("the background loop (pid %d) did not exit after SIGKILL — retry: coop loop stop", pid)
	}
	if err := forkspace.EndExecution(repo, record); err != nil {
		return fmt.Errorf("the background loop was killed, but its record could not be removed: %w", err)
	}
	ui.Warn("The background loop did not stop within %s and was killed. The next coop loop removes any box it left.", loopStopWait)
	return nil
}

// waitForLoopExit polls until the worker is provably gone or timeout passes; a pid now held by
// another process counts as gone.
func waitForLoopExit(pid int, token string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if forkspace.OwnerProvablyDead(forkspace.ProcessIdentityOf(pid, token)) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

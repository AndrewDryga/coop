package loop

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestCustomWorkerFailuresKeepLoopExitContract(t *testing.T) {
	// os/signal owns a permanent receiver. Start it outside virtual time so only
	// this run's bounded retry waits live in the synctest bubble.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	signal.Stop(signals)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("TERM", "dumb")
	for _, tc := range []struct {
		name, diagnostic, outcome string
		exit, attempts            int
		stop                      string // the headline that ends the run
	}{
		{"make failure is not usage", "", "process_failure", 2, maxLoopFailures, "Stopped after 5 failed attempts"},
		{"worker failure is not blocked", "", "process_failure", 3, maxLoopFailures, "Stopped after 5 failed attempts"},
		{"authentication failure is not usage", "Not logged in · Please run /login", "authentication", 2, 1, "No configured agent could sign in"},
		{"output limit is not blocked", "finish_reason: length", "output_limit", 3, maxOutputRetries + 1, "Stopped after the model reached its response limit 6 times"},
		{"rate limit is not usage", "rate limit exceeded", "rate_limit", 2, maxLimitWaits + 1, "Stopped after 100 usage-limit waits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
			git("add", ".gitignore")
			git("commit", "-m", "base")
			const id = "worker-failure"
			writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, id, "task.md"), "# Worker failure\n- [ ] Implement and verify the result\n")
			writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), "mcp: false\nwork:\n  command: [make, loop-iter]\n")
			c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}), runtime.Runtime{Name: "true"}, "test", Host{})
			attempts := 0
			var code int
			var runErr error
			// Captured outside the bubble: the capture's pipe reader would stop virtual time.
			output := captureStderr(t, func() {
				synctest.Test(t, func(t *testing.T) {
					c.boxRun = func(spec box.RunSpec) (int, error) {
						attempts++
						if attempts > tc.attempts || spec.AgentCommand || strings.Join(spec.Cmd, " ") != "make loop-iter" {
							t.Fatalf("unexpected attempt %d: agent command=%v argv=%q", attempts, spec.AgentCommand, spec.Cmd)
						}
						writeTaskFile(t, filepath.Join(repo, "result.txt"), "incomplete work\n")
						if tc.diagnostic != "" {
							if _, err := io.WriteString(spec.Stderr, tc.diagnostic+"\n"); err != nil {
								t.Fatal(err)
							}
						}
						return tc.exit, nil
					}
					code, runErr = c.Run(RunSpec{
						Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
						Rotation: ladder.NewRotation([]agents.Target{{Provider: "claude"}}),
					})
				})
			})
			if code != 1 || runErr == nil || attempts != tc.attempts {
				t.Errorf("failed worker: exit=%d error=%v attempts=%d; want loop failure 1 after %d attempts", code, runErr, attempts, tc.attempts)
			}
			if !strings.Contains(output, "✗ "+tc.stop+"\n") {
				t.Errorf("the stop does not read %q:\n%s", tc.stop, output)
			}
			current, ok, err := tasks.CurrentTask(filepath.Join(repo, tasksRoot), id)
			if err != nil || !ok || current.State != stateInProgress {
				t.Fatalf("failure lost actionable task: %+v, %v, %v", current, ok, err)
			}
			if body, err := os.ReadFile(filepath.Join(repo, "result.txt")); err != nil || string(body) != "incomplete work\n" {
				t.Fatalf("failure lost candidate work: %q, %v", body, err)
			}
			records := readStageRecords(repo, c.runID)
			if len(records) != tc.attempts {
				t.Fatalf("stage records=%d, want %d", len(records), tc.attempts)
			}
			for _, record := range records {
				if record.Stage != "work" || record.Outcome != tc.outcome || record.Exit != tc.exit || record.QueueDoing != 1 {
					t.Errorf("raw attempt evidence changed: %+v", record)
				}
			}
		})
	}
}

// A failed attempt says why in one line: the first line of the error that ended it, or the status
// its process exited with. The stop that ends the run names the last cause and records it once in
// the task's log.md, where whoever resumes the task finds it. A daemon that did not answer before
// the launch is not a refusal (box.Run does not mark it one), so it is retried like any failure.
func TestFailedTaskAttemptsNameTheirCause(t *testing.T) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	signal.Stop(signals)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("TERM", "dumb")
	for _, tc := range []struct {
		name, loopYAML, cause string
		exit                  int
		err                   error
		beforeLaunch          bool // the box returns before its runtime launch boundary
	}{
		{name: "agent exit status", cause: "Claude Code exited with status 1", exit: 1},
		{name: "work command exit status", loopYAML: "mcp: false\nwork:\n  command: [make, loop-iter]\n", cause: "make exited with status 2", exit: 2},
		{name: "error after launch", cause: "docker: Error response from daemon: Conflict.", exit: -1,
			err: errors.New("docker: Error response from daemon: Conflict.\nSee 'docker run --help'.")},
		{name: "daemon not answering before launch", cause: "Docker is unavailable", exit: -1,
			err: runtime.ErrDaemonUnavailable, beforeLaunch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
			git("add", ".gitignore")
			git("commit", "-m", "base")
			const id = "create-hello"
			root := filepath.Join(repo, tasksRoot)
			writeTaskFile(t, filepath.Join(root, stateTodo, id, "task.md"), "# Create hello.txt\n- [ ] Write it\n")
			if tc.loopYAML != "" {
				writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), tc.loopYAML)
			}
			c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}), runtime.Runtime{Name: "true"}, "test", Host{})
			attempts := 0
			var starts []time.Time
			var code int
			var runErr error
			// Captured outside the bubble: the capture's pipe reader would stop virtual time.
			output := captureStderr(t, func() {
				synctest.Test(t, func(t *testing.T) {
					c.boxRun = func(spec box.RunSpec) (int, error) {
						if attempts++; attempts > maxLoopFailures {
							t.Fatalf("unexpected attempt %d", attempts)
						}
						starts = append(starts, time.Now())
						if spec.OnRuntimeLaunch != nil && !tc.beforeLaunch {
							spec.OnRuntimeLaunch()
						}
						return tc.exit, tc.err
					}
					code, runErr = c.Run(RunSpec{
						Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
						Rotation: ladder.NewRotation([]agents.Target{{Provider: "claude"}}),
					})
				})
			})
			if code != 1 || !errors.Is(runErr, ui.ErrReported) || attempts != maxLoopFailures {
				t.Fatalf("run = (%d, %v) after %d attempts, want exit 1 after %d\n%s", code, runErr, attempts, maxLoopFailures, output)
			}
			waits := []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute}
			for attempt := 2; attempt <= 5; attempt++ {
				if got := starts[attempt-1].Sub(starts[attempt-2]); got.Round(time.Second) != waits[attempt-2] {
					t.Errorf("attempt %d started %v after the last, want %v", attempt, got, waits[attempt-2])
				}
				in := []string{"10 seconds", "1 minute", "5 minutes", "15 minutes"}[attempt-2]
				retry := fmt.Sprintf("\n⚠ Task attempt failed\n\n      %s\n      Retrying in %s · attempt %d of 5.\n", tc.cause, in, attempt)
				if !strings.Contains(output, retry) {
					t.Errorf("attempt %d does not say why it failed; want\n%s\ngot\n%s", attempt-1, retry, output)
				}
			}
			stop := fmt.Sprintf("\n✗ Stopped after %d failed attempts\n\n      Last attempt: %s\n      Create hello.txt did not finish.\n\n"+
				"  Task:     coop tasks path %s\n  Continue: coop loop\n", maxLoopFailures, tc.cause, id)
			if !strings.Contains(output, stop) {
				t.Errorf("the stop does not name the last cause; want\n%s\ngot\n%s", stop, output)
			}
			current, ok, err := tasks.CurrentTask(root, id)
			if err != nil || !ok || current.State != stateInProgress {
				t.Fatalf("the stop lost the actionable task: %+v, %v, %v", current, ok, err)
			}
			checkStopLog(t, current.Dir, fmt.Sprintf("loop stopped after %d failed attempts; last attempt: %s", maxLoopFailures, tc.cause))
		})
	}
}

// One claim and one stop, even when several attempts failed.
func checkStopLog(t *testing.T, dir, cause string) {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(dir, "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	stamp, ok := strings.CutPrefix(string(log), "\n- Task entered in_progress from todo at ")
	stamp, tail, found := strings.Cut(stamp, "\n")
	_, parseErr := time.Parse(time.RFC3339Nano, stamp)
	if !ok || !found || parseErr != nil || tail != "\n- "+cause+"\n" {
		t.Errorf("log.md = %q, want one claim and %q", log, cause)
	}
}

// customWorkerRepo is a committed repository with one todo task and a custom work.command, for the
// attempts below that exit 0 and leave the task in progress.
func customWorkerRepo(t *testing.T, id string) (repo, root string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("TERM", "dumb")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
	git("add", ".gitignore")
	git("commit", "-m", "base")
	root = filepath.Join(repo, tasksRoot)
	writeTaskFile(t, filepath.Join(root, stateTodo, id, "task.md"), "# Add hello.txt\n\n## Subtasks\n\n- [ ] Write it\n")
	writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), "mcp: false\nwork:\n  command: [\"sh\", \"-c\", \"sleep 60\"]\n")
	return repo, root
}

// A custom work.command has no provider session to correct. An attempt that exits 0 and leaves its
// task in progress did not finish it, so it counts toward the stall limit like any attempt without
// progress, and the stop after the limit names the task and how to continue.
func TestCustomWorkerThatLeavesItsTaskInProgressStalls(t *testing.T) {
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	const id = "add-hello"
	repo, root := customWorkerRepo(t, id)
	c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}), runtime.Runtime{Name: "true"}, "test", Host{})
	attempts := 0
	c.boxRun = func(spec box.RunSpec) (int, error) {
		if attempts++; attempts > maxStalls || spec.AgentCommand || strings.Join(spec.Cmd, " ") != "sh -c sleep 60" {
			t.Fatalf("unexpected attempt %d: agent command=%v argv=%q", attempts, spec.AgentCommand, spec.Cmd)
		}
		return 0, nil
	}
	var code int
	var runErr error
	output := captureStderr(t, func() {
		code, runErr = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
			Rotation: ladder.NewRotation([]agents.Target{{Provider: "claude"}}), Continue: "coop loop claude"})
	})
	if code != 1 || !errors.Is(runErr, ui.ErrReported) || attempts != maxStalls {
		t.Fatalf("run = (%d, %v) after %d attempts, want exit 1 after %d\n%s", code, runErr, attempts, maxStalls, output)
	}
	stop := fmt.Sprintf("\n✗ The loop stopped making progress\n\n      No task finished, became blocked or produced a commit in %d attempts.\n"+
		"      Current task: Add hello.txt.\n\n  Task:     coop tasks path %s\n  Continue: coop loop claude\n", maxStalls, id)
	if !strings.Contains(output, stop) {
		t.Errorf("the stall stop is not the usual one; want\n%s\ngot\n%s", stop, output)
	}
	for _, wrong := range []string{"terminal correction", "Completion was not accepted", "still cannot be completed"} {
		if strings.Contains(output, wrong) {
			t.Errorf("an unfinished custom attempt was treated as a completion to repair (%q):\n%s", wrong, output)
		}
	}
	if current, ok, err := tasks.CurrentTask(root, id); err != nil || !ok || current.State != stateInProgress {
		t.Fatalf("the stop lost the actionable task: %+v, %v, %v", current, ok, err)
	}
	if records := readStageRecords(repo, c.runID); len(records) != maxStalls {
		t.Fatalf("stage records = %d, want %d", len(records), maxStalls)
	}
}

// Per-cycle signing covers only an attempt that succeeded. A custom command's failed attempt that
// committed is left to the end-of-run sweep, which signs from where the run started, as it does for
// a built-in agent's run.
func TestCustomRunSignsAFailedAttemptsCommitAtTheEnd(t *testing.T) {
	signals := make(chan os.Signal, 1) // start os/signal's receiver outside the virtual-time bubble
	signal.Notify(signals, os.Interrupt)
	signal.Stop(signals)
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	const id = "add-hello"
	repo, root := customWorkerRepo(t, id)
	writeTaskFile(t, filepath.Join(root, stateTodo, id, "state.md"), "# State — Add hello.txt\n\n**Status:** in progress\n**Done so far:** draft\n**Next action:** complete\n**Traps:** none\n")
	global := filepath.Join(t.TempDir(), "gitconfig")
	writeTaskFile(t, global, "[commit]\n\tgpgsign = true\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global) // the host's signing preference, which WantsSigning reads
	// A box's commit, made without the host's signing setting.
	var work string
	settings := func(dir string) bool {
		data, err := os.ReadFile(filepath.Join(dir, ".git", "config"))
		if err != nil {
			t.Error(err)
		}
		return strings.Contains(string(data), "private = yes")
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = work, append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	start := forkspace.GitOut(repo, "rev-parse", "HEAD")
	var bases []string
	c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}), runtime.Runtime{Name: "true"}, "test",
		Host{SignUnpushed: func(_, base string) (int, error) { bases = append(bases, base); return 0, nil }})
	attempts := 0
	c.boxRun = func(spec box.RunSpec) (int, error) {
		attempts++
		if spec.Repo == repo || work != "" && spec.Repo != work || spec.PolicyRepo != repo || spec.AgentCommand {
			t.Fatal("custom task lost its private checkout")
		}
		work = spec.Repo
		switch attempts {
		case 1:
			git("config", "coop.private", "yes")
			writeTaskFile(t, filepath.Join(work, "draft.txt"), "draft\n")
			git("add", "draft.txt")
			git("commit", "-m", "Draft hello")
			return 3, nil
		case 2:
			if forkspace.GitOut(repo, "rev-parse", "HEAD") != start || settings(repo) || !settings(work) {
				t.Fatal("failed attempt lost private state or published it early")
			}
			writeTaskFile(t, filepath.Join(work, "hello.txt"), "hello\n")
			git("add", "hello.txt")
			git("commit", "-m", "Add hello.txt\n\nCoop-Task: "+id)
			if refused, text := callTaskTool(t, spec.TaskTools, "tasks_set_subtasks", map[string]any{"id": id, "subtasks": []map[string]any{{"text": "Write it", "done": true}}}); refused {
				t.Error(text)
				return 1, errors.New(text)
			}
			if refused, text := callTaskTool(t, spec.TaskTools, "tasks_update_state", map[string]any{"id": id, "traps": "none", "done_so_far": "Checked both commits"}); refused {
				t.Error(text)
				return 1, errors.New(text)
			}
			if refused, text := callTaskTool(t, spec.TaskTools, "tasks_append_log", map[string]any{"id": id, "entry": "Added the greeting and checked the saved draft before completing."}); refused {
				t.Error(text)
				return 1, errors.New(text)
			}
			if refused, text := callTaskTool(t, spec.TaskTools, "tasks_complete", map[string]any{"id": id, "unrun_checks": []string{}}); refused {
				t.Error(text)
				return 1, errors.New(text)
			}
			return 0, nil
		}
		return 1, &box.LaunchRefused{Err: fmt.Errorf("unexpected attempt %d", attempts)}
	}
	var code int
	var runErr error
	// Captured outside the bubble, which skips the retry wait: the capture's pipe reader would stop virtual time.
	output := captureStderr(t, func() {
		synctest.Test(t, func(t *testing.T) {
			code, runErr = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
				Rotation: ladder.NewRotation([]agents.Target{{Provider: "claude"}})})
		})
	})
	if code != 0 || runErr != nil || attempts != 2 {
		t.Fatalf("run = (%d, %v) after %d attempts, want success after two\n%s", code, runErr, attempts, output)
	}
	if forkspace.GitOut(repo, "show", "HEAD:draft.txt") != "draft" || forkspace.GitOut(repo, "show", "HEAD:hello.txt") != "hello" || settings(repo) {
		t.Fatal("completion did not publish both commits independently of Git settings")
	}
	if !slices.Contains(bases, start) {
		t.Errorf("signing bases = %v, want the end-of-run sweep from the run's start %s, which covers the failed attempt's commit", bases, start)
	}
}

// A first SIGINT without a terminal lets a custom command's attempt finish. When that attempt exits 0
// with the task still in progress, the run ends as every soft stop does: before final review, with
// the command that continues it, and exit 130.
func TestCustomWorkerSoftStopEndsBeforeFinalReview(t *testing.T) {
	authority := t.TempDir()
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, authority)
	const id = "add-hello"
	repo, root := customWorkerRepo(t, id)
	key, err := tasks.LeaseAuthorityKey(root, "")
	if err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(authority, key+".loop.json")
	c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}), runtime.Runtime{Name: "true"}, "test", Host{})
	attempts := 0
	c.boxRun = func(spec box.RunSpec) (int, error) {
		if attempts++; attempts > 1 {
			t.Fatalf("a soft stop started attempt %d", attempts)
		}
		// The loop holds SIGINT for its two-stage stop, so this reaches its handler, not the test.
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if data, err := os.ReadFile(note); err == nil && strings.Contains(string(data), "stopped_at") {
				break // the stop is recorded after the loop took it
			}
			if time.Now().After(deadline) {
				t.Fatal("the loop did not take the soft stop")
			}
		}
		return 0, nil
	}
	var code int
	var runErr error
	output := captureStderr(t, func() {
		code, runErr = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
			Rotation: ladder.NewRotation([]agents.Target{{Provider: "claude"}}), Continue: "coop loop claude"})
	})
	if code != LoopInterruptedExitCode || runErr != nil || attempts != 1 {
		t.Fatalf("soft stop = (%d, %v) after %d attempts, want exit %d after one\n%s", code, runErr, attempts, LoopInterruptedExitCode, output)
	}
	if !strings.Contains(output, "Stopped before final review · 0/1 tasks done\n\n  Continue: coop loop claude\n") || strings.Contains(output, "terminal correction") {
		t.Errorf("soft stop did not end as one:\n%s", output)
	}
	if current, ok, err := tasks.CurrentTask(root, id); err != nil || !ok || current.State != stateInProgress {
		t.Fatalf("the soft stop lost the actionable task: %+v, %v, %v", current, ok, err)
	}
}

// A launch refused before the agent starts is refused the same way on every retry: the run stops at
// the first one and returns the refusal itself, which the CLI prints, and the task's log.md records
// it. Nothing ran in the box, so no completion window is left for the next run to recover.
func TestALaunchRefusalStopsTheRunAtItsFirstAttempt(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("TERM", "dumb")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, git := gitrepo.New(t)
	writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
	git("add", ".gitignore")
	git("commit", "-m", "base")
	const id = "create-hello"
	root := filepath.Join(repo, tasksRoot)
	writeTaskFile(t, filepath.Join(root, stateTodo, id, "task.md"), "# Create hello.txt\n- [ ] Write it\n")
	c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}), runtime.Runtime{Name: "true"}, "test", Host{})
	refusal := &box.LaunchRefused{Err: errors.New("writer mount cannot be resolved")}
	attempts := 0
	c.boxRun = func(box.RunSpec) (int, error) {
		attempts++
		return -1, refusal // as box.Run refuses before the runtime launch
	}
	var code int
	var runErr error
	output := captureStderr(t, func() {
		code, runErr = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
			Rotation: ladder.NewRotation([]agents.Target{{Provider: "claude"}})})
	})
	if code != 1 || !errors.Is(runErr, refusal) || runErr.Error() != refusal.Error() || attempts != 1 {
		t.Fatalf("run = (%d, %v) after %d attempts, want exit 1 with the refusal at the first\n%s", code, runErr, attempts, output)
	}
	if strings.Contains(output, "Task attempt failed") || strings.Contains(output, "Stopped after") {
		t.Errorf("a refused launch was retried:\n%s", output)
	}
	current, ok, err := tasks.CurrentTask(root, id)
	if err != nil || !ok || current.State != stateInProgress {
		t.Fatalf("the stop lost the actionable task: %+v, %v, %v", current, ok, err)
	}
	checkStopLog(t, current.Dir, "loop stopped before the agent started: writer mount cannot be resolved")
	if index, err := tasks.ReadCompletionWindowIndex(root); err != nil || len(index.Windows) != 0 {
		t.Errorf("the refused launch left completion windows %v (%v)", index.Windows, err)
	}
}

// The loop's own recovery limits stop the run with exit 1, whatever the last attempt's status was:
// a background handoff exits 190 or 191 inside the box, a watchdog kill has no status of its own,
// and a stalled attempt exits 0. Each status stays in its attempt's stage record.
func TestRecoveryLimitsKeepLoopExitContract(t *testing.T) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	signal.Stop(signals)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("TERM", "dumb")
	for _, tc := range []struct {
		name, outcome, headline string
		exit, attempts          int
	}{
		{"drained background work", "background_drained", "Stopped after 3 live-background handoffs", box.DescendantsDrainedExit, maxBackgroundHandoffs},
		{"timed-out background work", "background_timeout", "Stopped after 3 live-background handoffs", box.DescendantsTimedOutExit, maxBackgroundHandoffs},
		{"provider timeouts", outcomeStartTimeout, "Stopped after 3 provider timeouts", -1, maxProviderTimeouts},
		{"no progress", "success", "The loop stopped making progress", 0, maxStalls},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
			git("add", ".gitignore")
			git("commit", "-m", "base")
			// Where the task started, for a fresh task and for the reopened one committed below alike.
			reviewBase := forkspace.GitOut(repo, "rev-parse", "HEAD")
			const id = "recovery-limit"
			root := filepath.Join(repo, tasksRoot)
			state := stateTodo
			if tc.outcome == "success" {
				// Only rework of a task a review reopened can exit 0 and leave it in progress: any
				// other task gets a terminal correction instead.
				git("commit", "--allow-empty", "-m", "Implement the task\n\nCoop-Task: "+id)
				state = stateInProgress
			}
			writeTaskFile(t, filepath.Join(root, state, id, "task.md"), "# Recovery limit\n- [ ] Implement and verify the result\n")
			if tc.outcome == "success" {
				record, err := tasks.CaptureAuditReopen(repo, id)
				if err != nil {
					t.Fatal(err)
				}
				if err := tasks.WriteAuditReopenRecord(root, record); err != nil {
					t.Fatal(err)
				}
			}
			// The watchdog supervises only a built-in agent's stream; the other limits need no agent.
			if tc.outcome != outcomeStartTimeout {
				writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), "mcp: false\nwork:\n  command: [make, loop-iter]\n")
			}
			// One second of start silence instead of ten minutes: virtual time is free, but the task
			// lease writes a heartbeat every ten seconds of it.
			cfg := openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), ProviderTimeouts: "start=1s"})
			c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
			attempts := 0
			var code int
			var runErr error
			// Captured outside the bubble: the capture's pipe reader would stop virtual time.
			output := captureStderr(t, func() {
				synctest.Test(t, func(t *testing.T) {
					c.boxRun = func(spec box.RunSpec) (int, error) {
						if attempts++; attempts > tc.attempts {
							t.Fatalf("unexpected attempt %d", attempts)
						}
						if !slices.Contains(spec.ExtraArgs, "COOP_REVIEW_BASE="+reviewBase) {
							t.Fatalf("worker environment %v lacks task base %s", spec.ExtraArgs, reviewBase)
						}
						if tc.outcome != outcomeStartTimeout {
							return tc.exit, nil
						}
						// A silent provider: its start deadline passes in virtual time, the watchdog
						// cancels the box, and the box returns as runtime.RunInterruptible does.
						if spec.OnRuntimeLaunch == nil {
							t.Fatal("the agent's attempt runs without a watchdog")
						}
						spec.OnRuntimeLaunch()
						<-spec.Ctx.Done()
						return -1, spec.Ctx.Err()
					}
					code, runErr = c.Run(RunSpec{
						Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
						Rotation: ladder.NewRotation([]agents.Target{{Provider: "claude"}}),
					})
				})
			})
			if code != 1 || !errors.Is(runErr, ui.ErrReported) || attempts != tc.attempts || !strings.Contains(output, tc.headline) {
				t.Fatalf("run = (%d, %v) after %d attempts, want exit 1 and %q after %d\n%s", code, runErr, attempts, tc.headline, tc.attempts, output)
			}
			if current, ok, err := tasks.CurrentTask(root, id); err != nil || !ok || current.State != stateInProgress {
				t.Fatalf("the stop lost the actionable task: %+v, %v, %v", current, ok, err)
			}
			records := readStageRecords(repo, c.runID)
			if len(records) != tc.attempts {
				t.Fatalf("stage records = %d, want %d", len(records), tc.attempts)
			}
			for _, record := range records {
				if record.Stage != "work" || record.Outcome != tc.outcome || record.Exit != tc.exit {
					t.Errorf("the attempt's own status is lost: %+v", record)
				}
			}
		})
	}
}

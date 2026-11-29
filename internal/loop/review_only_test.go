package loop

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// pendingReviewRepo is a repository with one completed task, one task still in todo and one blocked
// task whose decision is answered, which pre-flight would return to todo. The completed task's final
// review is pending with that many rounds allowed, or with rounds 0 it is only completed. It returns
// the queue's root too.
func pendingReviewRepo(t *testing.T, reviewed, queued string, rounds int) (repo, root string) {
	t.Helper()
	repo, root, _ = pendingReviewRepoWithGit(t, reviewed, queued, rounds)
	return repo, root
}

// pendingReviewRepoWithGit exposes the fixture's hermetic Git runner for adding another completed
// task.
func pendingReviewRepoWithGit(t *testing.T, reviewed, queued string, rounds int) (repo, root string, git func(...string)) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git = gitrepo.NewCommitted(t)
	writeTaskFile(t, filepath.Join(repo, ".gitignore"), ".agent/\n")
	git("add", ".gitignore")
	git("commit", "-q", "-m", "ignore the queue")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	root = filepath.Join(repo, tasksRoot)
	dir := filepath.Join(root, stateTodo, reviewed)
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# "+reviewed+"\n")
	if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(repo, "work.txt"), "work\n")
	git("add", "work.txt")
	git("commit", "-q", "-m", "work\n\nCoop-Task: "+reviewed)
	item, ok, err := tasks.CurrentTask(root, reviewed)
	if err != nil || !ok {
		t.Fatalf("task = %+v, %v, %v", item, ok, err)
	}
	if err := tasks.CompleteTrustedTask(repo, root, item); err != nil {
		t.Fatal(err)
	}
	if rounds > 0 {
		plan, err := tasks.NewPendingReviewPlan(repo, []string{root}, base, "digest", "coop loop claude",
			tasks.PendingReviewStage{Targets: []string{"claude@review"}, Writes: "tasks"}, rounds, false, tasks.PendingReviewStage{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := tasks.EnrollExistingPendingReviews(repo, []string{root}, []string{reviewed}, plan); err != nil {
			t.Fatal(err)
		}
	}
	writeTaskFile(t, filepath.Join(root, stateTodo, queued, "task.md"), "# "+queued+"\n")
	writeAnsweredTask(t, root)
	return repo, root, git
}

const answeredTask = "answered-task"

// writeAnsweredTask adds a blocked task with an answered decision: the one thing in these queues
// that pre-flight would change, by returning it to todo as new work.
func writeAnsweredTask(t *testing.T, root string) {
	t.Helper()
	writeTaskFile(t, filepath.Join(root, stateBlocked, answeredTask, "task.md"), "# "+answeredTask+"\n")
	writeTaskFile(t, filepath.Join(root, stateBlocked, answeredTask, "decision.md"), "# Decision\n\n**Resolution:** Go ahead.\n")
}

// reviewOnlyControl is a loop whose only boxes are reviewers answering with verdict. A work box
// fails the test because the run took a task it was told to leave.
func reviewOnlyControl(t *testing.T, repo, verdict string) (c *Control, reviews *int) {
	t.Helper()
	host := Host{BuildRotation: func(_ string, rungs []agents.Target) (*ladder.Rotation, error) {
		return ladder.NewRotation(rungs), nil
	}}
	c = New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true}), runtime.Runtime{Name: "true"}, "test", host)
	reviews = new(int)
	c.boxRun = func(s box.RunSpec) (int, error) {
		if s.TaskTools != nil {
			t.Errorf("a review run started a work box: %q", s.Cmd)
			return 1, nil
		}
		*reviews++
		_, _ = fmt.Fprintf(s.Stdout, "{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", verdict)
		session := ""
		if i := slices.Index(s.Cmd, "--session-id"); i >= 0 && i+1 < len(s.Cmd) {
			session = s.Cmd[i+1]
		}
		_, err := fmt.Fprintf(s.Stdout, "{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":1,\"duration_ms\":1,\"session_id\":%q}\n", session)
		return 0, err
	}
	return c, reviews
}

// runReviewOnly runs c review-only over repo's queue, with pre-flight asked for and reviewTasks
// imported, and returns its exit status and output.
func runReviewOnly(t *testing.T, c *Control, repo string, reviewTasks ...string) (code int, out string) {
	t.Helper()
	var err error
	out = captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
			Preflight: true, ReviewOnly: true, ReviewTasks: reviewTasks, Continue: "coop loop claude",
			Rotation: ladder.NewRotation([]agents.Target{target("claude", "work")})})
	})
	if err != nil {
		t.Fatalf("review-only run = (%d, %v), want no error\n%s", code, err, out)
	}
	return code, out
}

// A review-only run settles its review and stops there, whether an earlier run left the review or
// --review-task names the completed task: the reviewer runs, the todo task is never claimed or
// worked, pre-flight does not run though asked for, and the exit status is the review's, not the
// queue's.
func TestReviewOnlySettlesThePendingReviewAndLeavesTheQueue(t *testing.T) {
	const reviewed, queued = "reviewed-task", "queued-task"
	for _, tc := range []struct {
		name     string
		rounds   int // 0 leaves the completed task with no review pending
		imported []string
		says     string
	}{
		{"a review an earlier run left", 3, nil, "Resuming final review for 1 task completed in an earlier loop."},
		{"a completed task named with --review-task", 0, []string{reviewed}, "Imported 1 archived task into pending final review."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, root := pendingReviewRepo(t, reviewed, queued, tc.rounds)
			c, reviews := reviewOnlyControl(t, repo,
				"AUDIT EVIDENCE — "+reviewed+" — gate: focused tests passed — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
			code, out := runReviewOnly(t, c, repo, tc.imported...)
			if code != 0 {
				t.Fatalf("review-only run exit = %d, want 0\n%s", code, out)
			}
			if *reviews != 1 {
				t.Errorf("reviewer ran %d times, want once\n%s", *reviews, out)
			}
			for id, state := range map[string]string{reviewed: stateDone, queued: stateTodo, answeredTask: stateBlocked} {
				if current, ok, err := tasks.CurrentTask(root, id); err != nil || !ok || current.State != state {
					t.Errorf("task %s = %+v, %v, %v; want it in %s", id, current, ok, err, state)
				}
			}
			if _, owned, err := tasks.ReadTaskOwnerRecord(root, queued); err != nil || owned {
				t.Errorf("todo task claim = %t, %v; want it never claimed", owned, err)
			}
			if cohort, err := tasks.LoadPendingReviews(repo, []string{root}); err != nil || len(cohort.Subjects) != 0 {
				t.Errorf("pending review after the run = %+v, %v; want it settled", cohort.Subjects, err)
			}
			if !strings.Contains(out, tc.says) || !strings.Contains(out, "✓ Final review passed\n") {
				t.Errorf("review-only output lacks %q or its verdict:\n%s", tc.says, out)
			}
			for _, never := range []string{"Continuing with the current queue", "pre-flight", "left to finish", "All tasks", "--review-only"} {
				if strings.Contains(out, never) {
					t.Errorf("review-only output says %q:\n%s", never, out)
				}
			}
		})
	}
}

// A later completion keeps its own review contract when two runs left separate pending cohorts.
// The first run settles only the oldest cohort and tells the operator how to resume the newer one;
// the next review-only run applies that newer cohort's stored prompt and settles it.
func TestLoopDefersNewerPendingReviewCohort(t *testing.T) {
	const reviewed, queued, newer = "reviewed-task", "queued-task", "newer-reviewed-task"
	const newerPrompt = "newer cohort prompt marker"
	for _, tc := range []struct {
		name       string
		reviewOnly bool
		blocked    bool
	}{
		{name: "normal RunSpec"},
		{name: "review-only", reviewOnly: true},
		{name: "normal RunSpec with blocked newer cohort", blocked: true},
		{name: "review-only with blocked newer cohort", reviewOnly: true, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, root, git := pendingReviewRepoWithGit(t, reviewed, queued, 3)
			oldest, err := tasks.LoadPendingReviews(repo, []string{root})
			if err != nil || len(oldest.Subjects) != 1 || oldest.Subjects[0].Task.Ref.ID != reviewed {
				t.Fatalf("oldest pending review = %+v, %v; want %s", oldest.Subjects, err, reviewed)
			}

			newerDir := filepath.Join(root, stateTodo, newer)
			writeTaskFile(t, filepath.Join(newerDir, "task.md"), "# "+newer+"\n")
			if err := tasks.RewriteSubtasks(newerDir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
				t.Fatal(err)
			}
			baseHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
			writeTaskFile(t, filepath.Join(repo, "newer-work.txt"), "newer work\n")
			git("add", "newer-work.txt")
			git("commit", "-q", "-m", "newer work\n\nCoop-Task: "+newer)
			newerTask, ok, err := tasks.CurrentTask(root, newer)
			if err != nil || !ok {
				t.Fatalf("newer task = %+v, %v, %v", newerTask, ok, err)
			}
			if err := tasks.CompleteTrustedTask(repo, root, newerTask); err != nil {
				t.Fatal(err)
			}
			newerTask, ok, err = tasks.CurrentTask(root, newer)
			if err != nil || !ok || newerTask.State != stateDone {
				t.Fatalf("completed newer task = %+v, %v, %v; want it archived", newerTask, ok, err)
			}
			newerInstance, err := tasks.EnsureTaskInstance(root, newerTask)
			if err != nil {
				t.Fatal(err)
			}
			newerFingerprint, err := tasks.CompletionFingerprintFor(root, newerTask)
			if err != nil {
				t.Fatal(err)
			}
			newerPlan, err := tasks.NewPendingReviewPlan(repo, []string{root}, baseHead, "digest", "coop loop claude --max-tasks 2",
				tasks.PendingReviewStage{Targets: []string{"claude@review"}, Prompt: newerPrompt, Writes: "tasks"},
				3, false, tasks.PendingReviewStage{}, false)
			if err != nil {
				t.Fatal(err)
			}
			newerPlan.CreatedAt = oldest.Plan.CreatedAt.Add(time.Second)
			if newerPlan.CreatedAt.IsZero() || !newerPlan.CreatedAt.After(oldest.Plan.CreatedAt) ||
				newerPlan.BaseHead == oldest.Plan.BaseHead || newerPlan.Signoff.Prompt == oldest.Plan.Signoff.Prompt {
				t.Fatalf("new plan = %+v; want a later plan with a different base and prompt than %+v", newerPlan, oldest.Plan)
			}
			if err := tasks.EnrollExistingPendingReviews(repo, []string{root}, []string{newer}, newerPlan); err != nil {
				t.Fatal(err)
			}
			if tc.blocked {
				newerCohort, err := tasks.LoadPendingReviewCohort(repo, []string{root}, newerPlan)
				if err != nil || len(newerCohort.Subjects) != 1 || newerCohort.Subjects[0].Task.Ref.ID != newer {
					t.Fatalf("newer pending review before blocking = %+v, %v; want %s", newerCohort, err, newer)
				}
				if err := tasks.MarkExpectedPendingReviewsReopened([]string{root}, newerCohort.Subjects); err != nil {
					t.Fatal(err)
				}
				authority, err := tasks.CaptureAuditReopen(repo, newer)
				if err != nil {
					t.Fatal(err)
				}
				if err := tasks.WriteAuditReopenRecord(root, authority); err != nil {
					t.Fatal(err)
				}
				if err := tasks.MoveTaskDir(root, newerTask, stateBlocked); err != nil {
					t.Fatal(err)
				}
			}
			enrolledAt := time.Now()

			var blockedRecordBefore *tasks.PendingReviewRecord
			if tc.blocked {
				pinned, err := tasks.LoadPendingReviewCohort(repo, []string{root}, oldest.Plan)
				if err != nil || len(pinned.Parked) != 1 || pinned.Parked[0].Task.Ref.ID != newer ||
					pinned.Parked[0].Phase != tasks.PendingReviewReopened || len(pinned.Deferred) != 0 {
					t.Fatalf("pinned pending review before the run = %+v, %v; want only %s parked outside the oldest cohort", pinned, err, newer)
				}
				record := pinned.Parked[0]
				blockedRecordBefore = &record
			}

			untouched := map[string]string{}
			for _, path := range []string{
				filepath.Join(root, stateTodo, queued, "task.md"),
				filepath.Join(root, stateBlocked, answeredTask, "task.md"),
				filepath.Join(root, stateBlocked, answeredTask, "decision.md"),
			} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				untouched[path] = string(data)
			}
			assertQueueUntouched := func(stage string) {
				t.Helper()
				for id, state := range map[string]string{queued: stateTodo, answeredTask: stateBlocked} {
					current, ok, err := tasks.CurrentTask(root, id)
					if err != nil || !ok || current.State != state {
						t.Errorf("%s: task %s = %+v, %v, %v; want it in %s", stage, id, current, ok, err, state)
					}
					if _, owned, err := tasks.ReadTaskOwnerRecord(root, id); err != nil || owned {
						t.Errorf("%s: task %s claim = %t, %v; want it never claimed", stage, id, owned, err)
					}
				}
				for path, want := range untouched {
					got, err := os.ReadFile(path)
					if err != nil || string(got) != want {
						t.Errorf("%s: %s changed from %q to %q: %v", stage, path, want, got, err)
					}
				}
			}

			c, reviews := reviewOnlyControl(t, repo,
				"AUDIT EVIDENCE — "+reviewed+" — gate: focused tests passed — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
			var commands []string
			var workStarted bool
			boxRun := c.boxRun
			c.boxRun = func(spec box.RunSpec) (int, error) {
				if spec.TaskTools != nil {
					commands = append(commands, "work box for "+queued)
					if tc.blocked && !tc.reviewOnly {
						workStarted = true
						return -1, &box.LaunchRefused{Err: fmt.Errorf("unexpected queued work box for %s", queued)}
					}
				} else {
					commands = append(commands, strings.Join(spec.Cmd, "\n"))
				}
				return boxRun(spec)
			}

			var code int
			var out string
			if tc.reviewOnly {
				code, out = runReviewOnly(t, c, repo)
			} else {
				var runErr error
				out = captureStderr(t, func() {
					code, runErr = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
						Continue: "coop loop claude", Rotation: ladder.NewRotation([]agents.Target{target("claude", "work")})})
				})
				if runErr != nil {
					if !tc.blocked {
						t.Fatalf("normal loop run = (%d, %v)\n%s", code, runErr, out)
					}
					t.Errorf("normal loop run = (%d, %v), want no error\n%s", code, runErr, out)
				}
			}
			if code != 0 {
				if !tc.blocked {
					t.Fatalf("first review exit = %d, want 0\n%s", code, out)
				}
				t.Errorf("first review exit = %d, want 0\n%s", code, out)
			}
			if workStarted {
				t.Errorf("first run requested a work box for queued task %s", queued)
			}
			firstCommandReviewsOldest := len(commands) > 0 && strings.Contains(commands[0], reviewed)
			firstCommandUsesNewerPrompt := len(commands) > 0 && strings.Contains(commands[0], newerPrompt)
			if *reviews != 1 || len(commands) != 1 || !firstCommandReviewsOldest || firstCommandUsesNewerPrompt {
				t.Errorf("first run used %d reviewer calls and %d box commands; first command reviews oldest=%t, uses newer prompt=%t; want one review of %s under its older plan",
					*reviews, len(commands), firstCommandReviewsOldest, firstCommandUsesNewerPrompt, reviewed)
			}
			if tc.blocked {
				for _, want := range []string{newer, "deferred", "blocked", "coop tasks decisions -i"} {
					if !strings.Contains(strings.ToLower(out), strings.ToLower(want)) {
						t.Errorf("first run output lacks blocked deferred-review report %q:\n%s", want, out)
					}
				}
				for _, never := range []string{"Stopped for your decision", newerPlan.ReviewOnlyCommand()} {
					if strings.Contains(out, never) {
						t.Errorf("first run output treats blocked deferred review as selected or immediately runnable (%q):\n%s", never, out)
					}
				}
				assertQueueUntouched("after the first run")
				if current, ok, err := tasks.CurrentTask(root, newer); err != nil || !ok || current.State != stateBlocked {
					t.Errorf("newer task = %+v, %v, %v; want it still blocked", current, ok, err)
				}
				remaining, err := tasks.LoadPendingReviewCohort(repo, []string{root}, oldest.Plan)
				if err != nil || len(remaining.Subjects) != 0 || len(remaining.Parked) != 1 ||
					remaining.Parked[0].Task.Ref.ID != newer {
					t.Fatalf("pinned pending review after the first run = %+v, %v; want only %s parked", remaining, err, newer)
				}
				if !reflect.DeepEqual(*blockedRecordBefore, remaining.Parked[0]) {
					t.Errorf("blocked newer pending record changed after the first run:\nbefore: %+v\nafter:  %+v", *blockedRecordBefore, remaining.Parked[0])
				}
				return
			}
			for _, want := range []string{newer, "deferred", newerPlan.ReviewOnlyCommand()} {
				if !strings.Contains(out, want) {
					t.Errorf("first run output lacks %q:\n%s", want, out)
				}
			}
			assertQueueUntouched("after the first run")

			remaining, err := tasks.LoadPendingReviews(repo, []string{root})
			if err != nil || len(remaining.Subjects) != 1 {
				t.Fatalf("newer pending review = %+v, %v; want exactly one subject", remaining.Subjects, err)
			}
			record := remaining.Subjects[0]
			if record.Version == 0 || record.Task.Ref.ID != newer ||
				!reflect.DeepEqual(record.Task, newerInstance) ||
				!record.Fingerprint.Matches(newerFingerprint) || record.Base != "" ||
				!reflect.DeepEqual(record.Plan, newerPlan) || record.UpdatedAt.IsZero() ||
				record.UpdatedAt.After(enrolledAt) || record.Phase != tasks.PendingReviewSignoff ||
				record.Round != 0 || record.RoundStarted ||
				record.Prepared || record.Reviewed != nil || record.Previous != nil || record.Finding != "" || record.ReclosedWithoutCommit {
				t.Errorf("newer pending record changed after the first run: %+v; want it retained under %+v", record, newerPlan)
			}

			c, secondReviews := reviewOnlyControl(t, repo,
				"AUDIT EVIDENCE — "+newer+" — gate: focused tests passed — findings: none\nREVIEW COMPLETE — PASS — reopened: none")
			secondBoxRun := c.boxRun
			c.boxRun = func(spec box.RunSpec) (int, error) {
				commands = append(commands, strings.Join(spec.Cmd, "\n"))
				return secondBoxRun(spec)
			}
			code, out = runReviewOnly(t, c, repo)
			if code != 0 || *reviews+*secondReviews != 2 || len(commands) != 2 {
				t.Fatalf("second review-only run = exit %d after %d reviewer calls and %d commands, want exit 0 after two total reviews\n%s", code, *reviews, len(commands), out)
			}
			if !strings.Contains(commands[1], newer) || !strings.Contains(commands[1], newerPrompt) {
				t.Errorf("second review command %q does not use newer task %s and its stored prompt", commands[1], newer)
			}
			if cohort, err := tasks.LoadPendingReviews(repo, []string{root}); err != nil || len(cohort.Subjects) != 0 {
				t.Errorf("pending reviews after the second run = %+v, %v; want all settled", cohort.Subjects, err)
			}
			assertQueueUntouched("after the second run")
		})
	}
}

// A task the review parks for a person is the review's own business, so the run exits 3 and names
// it, but not the blocked task the review never covered, and the todo task is still left alone. The
// next review-only run finds no review it can run, starts no box and says the same. "No final review
// is pending" there would send the reader back to the coop tasks done refusal that named this
// command.
func TestReviewOnlyStopsForADecisionOnATaskItsReviewParked(t *testing.T) {
	const reviewed, queued = "reviewed-task", "queued-task"
	repo, root := pendingReviewRepo(t, reviewed, queued, 1) // one round, so the first reopen parks the task
	c, reviews := reviewOnlyControl(t, repo,
		"AUDIT EVIDENCE — "+reviewed+" — gate: not run — findings: Missing the failure-path test\nREVIEW COMPLETE — FAIL — reopened: "+reviewed)
	for run := 1; run <= 2; run++ {
		code, out := runReviewOnly(t, c, repo)
		if code != 3 || *reviews != 1 {
			t.Fatalf("run %d = exit %d after %d reviews, want exit 3 after the one review\n%s", run, code, *reviews, out)
		}
		for _, want := range []string{"Stopped for your decision\n", "    " + reviewed + "\n", "Answer it: coop tasks decisions -i"} {
			if !strings.Contains(out, want) {
				t.Errorf("run %d output lacks %q:\n%s", run, want, out)
			}
		}
		for _, never := range []string{"No final review is pending", "passed", "left to finish", "Continuing with the current queue", answeredTask, "pre-flight"} {
			if strings.Contains(out, never) {
				t.Errorf("run %d output says %q:\n%s", run, never, out)
			}
		}
		for id, state := range map[string]string{reviewed: stateBlocked, queued: stateTodo, answeredTask: stateBlocked} {
			if current, ok, err := tasks.CurrentTask(root, id); err != nil || !ok || current.State != state {
				t.Errorf("run %d: task %s = %+v, %v, %v; want it in %s", run, id, current, ok, err, state)
			}
		}
	}
}

// With no review pending, a review-only run says so and succeeds whatever the queue holds. It needs
// no image, starts no box and skips pre-flight, so the queue is exactly as it was.
func TestReviewOnlyWithNoPendingReviewNeedsNoImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	root := filepath.Join(repo, tasksRoot)
	writeTaskFile(t, filepath.Join(root, stateTodo, "queued-task", "task.md"), "# queued-task\n")
	writeAnsweredTask(t, root)
	writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), "preflight:\n  enabled: true\n  prompt: should not launch a box\n")
	c := New(&config.Config{RepoOverride: repo}, runtime.Runtime{Name: "false"}, "test", Host{})
	c.boxRun = func(box.RunSpec) (int, error) { t.Error("a box started"); return 0, nil }
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "no-such-image", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
			Preflight: true, ReviewOnly: true})
	})
	if code != 0 || err != nil {
		t.Fatalf("review-only run with nothing pending = (%d, %v), want (0, nil) without an image\n%s", code, err, out)
	}
	// The config line, then the answer: no verdict, no pre-flight and nothing else.
	if want := "Using .agent/loop.yaml\nNo final review is pending.\n"; out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
	for id, state := range map[string]string{"queued-task": stateTodo, answeredTask: stateBlocked} {
		if current, ok, err := tasks.CurrentTask(root, id); err != nil || !ok || current.State != state {
			t.Errorf("task %s = %+v, %v, %v; want it left in %s", id, current, ok, err, state)
		}
	}
}

// The verdict is the review's alone, and never a claim it cannot back: reopened work it left, failed
// final checks and completed tasks still waiting exit 1, a task waiting for a person exits 3, and
// only a review that returned a verdict says it passed.
func TestReviewOnlyVerdict(t *testing.T) {
	reopened := []taskLine{{id: "fix-login", title: "Fix login retries", state: "todo", reopened: true}}
	parked := []taskLine{{id: "2026-09-11-choose-session-duration", title: "Choose how long sessions last"}}
	for _, tc := range []struct {
		name               string
		unfinished, parked []taskLine
		waiting            int
		failed, reviewed   bool
		code               int
		want               []string
	}{
		{name: "passed", reviewed: true, code: 0, want: []string{"✓ Final review passed\n"}},
		{name: "nothing pending", code: 0, want: []string{"No final review is pending.\n"}},
		{name: "reopened work left", unfinished: reopened, parked: parked, reviewed: true, code: 1,
			want: []string{"⚠ Final review left 1 task to finish", "Fix login retries is back in todo.", "Continue: coop loop claude"}},
		{name: "final checks failed", failed: true, parked: parked, reviewed: true, code: 1,
			want: []string{"✗ Final verification failed · completed work is unverified"}},
		{name: "waits for a person", parked: parked, waiting: 1, reviewed: true, code: 3,
			want: []string{"Stopped for your decision", "Choose how long sessions last", "2026-09-11-choose-session-duration", "Answer it: coop tasks decisions -i"}},
		{name: "review did not run", waiting: 2, code: 1,
			want: []string{"⚠ Final review did not finish", "2 completed tasks still wait for it.", "Continue: coop loop claude"}},
		{name: "one task still waits", waiting: 1, reviewed: true, code: 1, want: []string{"1 completed task still waits for it."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var code int
			got := captureStderr(t, func() {
				code = printReviewOnlyVerdict(tc.unfinished, tc.parked, tc.waiting, tc.failed, tc.reviewed, "coop loop claude")
			})
			if code != tc.code {
				t.Errorf("exit status = %d, want %d\n%s", code, tc.code, got)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("verdict lacks %q:\n%s", want, got)
				}
			}
			if tc.code != 0 && strings.Contains(got, "passed") {
				t.Errorf("an unsettled review reads as passed:\n%s", got)
			}
		})
	}
}

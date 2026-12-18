package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stoppedLoopReview is what a loop that stopped before its final review leaves: review-me archived
// with its review pending, under the plan of a loop that started at since.
func stoppedLoopReview(t *testing.T, since time.Time) (repo, root string, done Item) {
	t.Helper()
	repo, root, _, assignment, done, plan := pendingReviewTestCompletion(t)
	plan.CreatedAt = since.UTC()
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	return repo, root, done
}

func taskListing(t *testing.T, root string, only ...string) string {
	t.Helper()
	return captureStdout(t, func() {
		if code, err := tasksFolderList(root, false, only...); code != 0 || err != nil {
			t.Errorf("coop tasks ls = (%d, %v)", code, err)
		}
	})
}

// pendingReviewFile is where the registry keeps the task's pending-review record.
func pendingReviewFile(t *testing.T, root, id string) string {
	t.Helper()
	name, err := pendingReviewRecordName(root, id)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := leaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(registry, name)
}

// The emisar queue of 2026-11-28: a loop stopped before its final review, the review waited 23 days,
// and coop tasks said nothing while coop tasks done refused a finished task over it. The listing
// now names the review with the command that finishes it, and only then: with no review pending,
// or while a loop runs that will do the review itself, it prints what it always did.
func TestTaskListingNamesAFinalReviewAStoppedLoopLeft(t *testing.T) {
	repo, root, _, assignment, done, plan := pendingReviewTestCompletion(t)
	taskForLease(t, root, StateTodo, "next-up")
	settled := taskListing(t, root)
	if strings.Contains(settled, "final review") {
		t.Fatalf("a queue with no pending review names one:\n%s", settled)
	}

	plan.CreatedAt = ago(23 * 24 * time.Hour).UTC()
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	const action = "Finish the final review of 1 task from a loop started 23 days ago: coop loop --review-only\n"
	if got := taskListing(t, root); got != settled+"\n"+action {
		t.Fatalf("listing with a pending review =\n%s\nwant the settled listing, a blank line, then:\n%s", got, action)
	}
	// It rides the views that show done tasks, as "Answer blocked tasks" rides the blocked ones.
	if got := taskListing(t, root, StateDone); !strings.HasSuffix(got, "\n\n"+action) {
		t.Errorf("ls --done =\n%s\nwant it to end with the review", got)
	}
	if got := taskListing(t, root, StateTodo); strings.Contains(got, "final review") {
		t.Errorf("ls --todo names the review of a done task:\n%s", got)
	}
	// A task of the same name in another queue has no review to finish.
	elsewhere := t.TempDir()
	taskForLease(t, elsewhere, StateDone, done.ID)
	if got := taskListing(t, elsewhere); strings.Contains(got, "final review") {
		t.Errorf("a queue with no record names another queue's review:\n%s", got)
	}

	// Every task a running loop completes has a pending record until that loop reviews it.
	release, err := HoldLoopRun(repo)
	if err != nil {
		t.Fatal(err)
	}
	if got := taskListing(t, root); got != settled {
		t.Errorf("listing while a loop runs =\n%s\nwant no command for a review that loop does itself", got)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if got := taskListing(t, root); got != settled+"\n"+action {
		t.Errorf("listing after the loop stopped =\n%s\nwant the review back", got)
	}

	if err := removePendingReviewRecord(root, done.ID); err != nil {
		t.Fatal(err)
	}
	if got := taskListing(t, root); got != settled {
		t.Errorf("listing after the review settled =\n%s\nwant it byte for byte as before:\n%s", got, settled)
	}
}

// A task the review sent back is named for what it is. One parked in 50_blocked/ waits for a
// person, not for a loop: coop loop --review-only cannot finish it, so the listing asks only for
// the answer. Reading them leaves the record alone: LoadPendingReviews stamps a reopened record on
// every load, which a board refreshing beside a running loop must never do.
func TestTaskListingSaysWhatAFinalReviewSentBackAndLeavesABlockedOneToItsDecision(t *testing.T) {
	repo, root, done := stoppedLoopReview(t, ago(3*time.Hour))
	reopenForRework(t, repo, root, done)
	file := pendingReviewFile(t, root, done.ID)
	stored, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	want := "\nFinish the final review of 1 task from a loop started 3 hours ago (1 sent back for more work): coop loop --review-only\n"
	if got := taskListing(t, root); !strings.HasSuffix(got, want) {
		t.Errorf("listing with a reopened task =\n%s\nwant it to end with:%s", got, want)
	}
	reopened, _ := mustCurrentTask(t, root, done.ID)
	if err := MoveTaskDir(root, reopened, StateBlocked); err != nil {
		t.Fatal(err)
	}
	want = "\nAnswer blocked tasks: coop tasks decisions -i\n"
	if got := taskListing(t, root); !strings.HasSuffix(got, want) || strings.Contains(got, "--review-only") {
		t.Errorf("listing with a parked task =\n%s\nwant it to end with the decision and name no loop:%s", got, want)
	}
	ReadProjectSnapshot(repo, []string{root})
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(after, stored) {
		t.Errorf("the board rewrote the record (%v):\n%s\nwas:\n%s", err, after, stored)
	}
}

func TestPendingReviewLineCountsTasksAndNamesTheOldestLoop(t *testing.T) {
	old, recent := ago(23*24*time.Hour), ago(time.Hour)
	for name, tc := range map[string]struct {
		reviews []PendingReview
		want    string
	}{
		"none": {nil, ""},
		"waiting for signoff or verification": {
			[]PendingReview{{Phase: PendingReviewSignoff, Since: old}, {Phase: PendingReviewVerify, Since: old}},
			"Finish the final review of 2 tasks from a loop started 23 days ago: coop loop --review-only",
		},
		"sent back": {
			[]PendingReview{
				{Phase: PendingReviewSignoff, Since: old}, {Phase: PendingReviewReopened, Since: old},
				{Phase: PendingReviewReopened, Since: old},
			},
			"Finish the final review of 3 tasks from a loop started 23 days ago (2 sent back for more work): coop loop --review-only",
		},
		// The command is the loop's own, with its target and queues: a bare coop loop needs a default
		// agent and reads the default queues.
		"the loop's own command": {
			[]PendingReview{{Phase: PendingReviewSignoff, Since: old, resume: "coop loop claude --tasks portal/.agent/tasks"}},
			"Finish the final review of 1 task from a loop started 23 days ago: coop loop claude --tasks portal/.agent/tasks --review-only",
		},
		"several loops, the oldest one's command": {
			[]PendingReview{
				{Phase: PendingReviewSignoff, Since: recent, resume: "coop loop codex"},
				{Phase: PendingReviewSignoff, Since: old, resume: "coop loop claude --tasks web/.agent/tasks"},
			},
			"Finish the final review of 2 tasks, the oldest from a loop started 23 days ago: coop loop claude --tasks web/.agent/tasks --review-only",
		},
		"several loops": {
			[]PendingReview{{Phase: PendingReviewSignoff, Since: recent}, {Phase: PendingReviewReopened, Since: old}},
			"Finish the final review of 2 tasks, the oldest from a loop started 23 days ago (1 sent back for more work): coop loop --review-only",
		},
	} {
		if got := pendingReviewLine(tc.reviews); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
}

// In a project of several queues the review shows under the queue whose tasks wait for it.
// emisar's shape: the loop ran over the repository and the task sits in a member project's queue.
// The record names the repository as its checkout, and the review shows under the member's queue.
func TestListingNamesAPendingReviewInAMemberProjectsQueue(t *testing.T) {
	repo, root, done := stoppedLoopReview(t, ago(48*time.Hour))
	record, _, err := readPendingReviewRecord(root, done.ID)
	if err != nil {
		t.Fatal(err)
	}
	member := filepath.Join(repo, "portal", ".agent", "tasks")
	shipped := taskWithCompletedChecklist(t, member, StateDone, "shipped")
	writeTaskFile(t, filepath.Join(repo, "shipped.txt"), "shipped\n")
	git(t, repo, "add", "shipped.txt")
	git(t, repo, "commit", "-qm", "member work\n\nCoop-Task: shipped")
	if err := CompleteTrustedTask("", member, shipped); err != nil {
		t.Fatal(err)
	}
	if err := EnrollExistingPendingReviews(repo, []string{member}, []string{shipped.ID}, record.Plan); err != nil {
		t.Fatal(err)
	}
	const action = "\nFinish the final review of 1 task from a loop started 2 days ago: coop loop --review-only\n"
	if got := taskListing(t, member); !strings.HasSuffix(got, action) {
		t.Errorf("member queue listing =\n%s\nwant it to end with:%s", got, action)
	}
	// The run lock is the repository's, so a loop over the repository silences the member's line.
	release, err := HoldLoopRun(repo)
	if err != nil {
		t.Fatal(err)
	}
	if got := taskListing(t, member); strings.Contains(got, "final review") {
		t.Errorf("member queue listing while a loop runs over the repository =\n%s", got)
	}
	// A loop over some other checkout does not.
	if err := release(); err != nil {
		t.Fatal(err)
	}
	other, err := HoldLoopRun(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer other()
	if got := taskListing(t, member); !strings.HasSuffix(got, action) {
		t.Errorf("member queue listing while a loop runs elsewhere =\n%s\nwant the review", got)
	}
}

func TestMultiQueueListingNamesThePendingReviewUnderItsQueue(t *testing.T) {
	repo, _, _ := stoppedLoopReview(t, ago(48*time.Hour))
	web := filepath.Join("web", ".agent", "tasks")
	taskForLease(t, filepath.Join(repo, web), StateDone, "shipped")
	out := captureStdout(t, func() {
		if code, err := tasksListAll(repo, []string{TasksRoot, web}, nil, ""); code != 0 || err != nil {
			t.Errorf("coop tasks ls = (%d, %v)", code, err)
		}
	})
	const action = "\nFinish the final review of 1 task from a loop started 2 days ago: coop loop --review-only\n\n" + "web/.agent/tasks\n"
	if strings.Count(out, "final review") != 1 || !strings.Contains(out, action) {
		t.Errorf("multi-queue listing =\n%s\nwant the review once, closing the first queue", out)
	}
}

func TestTaskWatchJSONListsPendingReviews(t *testing.T) {
	since := ago(48 * time.Hour).UTC()
	repo, root, done := stoppedLoopReview(t, since)
	// The keys are spelled out: decoding into exported fields would also accept "Queue" or "ID".
	type review struct {
		Queue       string    `json:"queue"`
		ID          string    `json:"id"`
		Phase       string    `json:"phase"`
		Since       time.Time `json:"since"`
		Parked      *bool     `json:"parked"`
		LoopRunning *bool     `json:"loop_running"`
	}
	var keys []string // of the first review, as written
	watch := func() (reviews []review, listed bool) {
		t.Helper()
		out := captureStdout(t, func() {
			if code, err := TasksWatch(Host{}, repo, []string{root}, true); code != 0 || err != nil {
				t.Errorf("watch --json = (%d, %v)", code, err)
			}
		})
		var snapshot map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &snapshot); err != nil {
			t.Fatalf("bad json: %v\n%s", err, out)
		}
		if problems := snapshot["problems"]; problems != nil {
			t.Errorf("problems = %s", problems)
		}
		raw, listed := snapshot["pending_reviews"]
		if listed {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&reviews); err != nil {
				t.Fatalf("pending_reviews = %s: %v", raw, err)
			}
			var fields []map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
				t.Fatalf("pending_reviews = %s: %v", raw, err)
			}
			keys = slices.Sorted(maps.Keys(fields[0]))
		}
		return reviews, listed
	}

	got, _ := watch()
	if len(got) != 1 || got[0].Queue != root || got[0].ID != done.ID || got[0].Phase != "signoff_pending" ||
		!got[0].Since.Equal(since) || got[0].Parked != nil || got[0].LoopRunning != nil {
		t.Fatalf("pending_reviews = %+v, want the one task waiting since %s, not parked, no loop running", got, since)
	}
	if want := []string{"id", "phase", "queue", "since"}; !slices.Equal(keys, want) {
		t.Fatalf("pending_reviews keys = %q, want %q", keys, want)
	}
	// A running loop's own records are in the list too, marked, so a reader can tell them from what
	// a stopped loop left.
	release, err := HoldLoopRun(repo)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = watch()
	if len(got) != 1 || got[0].LoopRunning == nil || !*got[0].LoopRunning {
		t.Fatalf("pending_reviews while a loop runs = %+v, want loop_running", got)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}

	reopenForRework(t, repo, root, done)
	reopened, _ := mustCurrentTask(t, root, done.ID)
	if err := MoveTaskDir(root, reopened, StateBlocked); err != nil {
		t.Fatal(err)
	}
	got, _ = watch()
	if len(got) != 1 || got[0].Phase != "reopened" || got[0].Parked == nil || !*got[0].Parked {
		t.Fatalf("pending_reviews of a parked task = %+v, want it reopened and parked", got)
	}

	if err := removePendingReviewRecord(root, done.ID); err != nil {
		t.Fatal(err)
	}
	if got, listed := watch(); listed {
		t.Fatalf("a snapshot with no pending review still carries the field: %+v", got)
	}
}

// A record the board cannot read is named as a problem, and the tasks it can read still show. A
// loop's start stops on such a record, so hiding it would hide why.
func TestAnUnreadablePendingReviewIsAProblemNotAFailure(t *testing.T) {
	repo, root, done := stoppedLoopReview(t, ago(time.Hour))
	record, _, err := readPendingReviewRecord(root, done.ID)
	if err != nil {
		t.Fatal(err)
	}
	later := taskWithCompletedChecklist(t, root, StateDone, "z-later")
	writeTaskFile(t, filepath.Join(repo, "later.txt"), "later\n")
	git(t, repo, "add", "later.txt")
	git(t, repo, "commit", "-qm", "later work\n\nCoop-Task: z-later")
	if err := CompleteTrustedTask("", root, later); err != nil {
		t.Fatal(err)
	}
	if err := EnrollExistingPendingReviews(repo, []string{root}, []string{later.ID}, record.Plan); err != nil {
		t.Fatal(err)
	}

	unknownPhase := record
	unknownPhase.Phase = "paused"
	invalid, err := json.Marshal(unknownPhase)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		stored []byte
		want   string
	}{
		"not JSON":         {[]byte("{"), "pending final review: task review-me: decode pending-review record"},
		"an unknown phase": {invalid, "pending final review: task review-me: validate pending-review record"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(pendingReviewFile(t, root, done.ID), tc.stored, 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot := ReadProjectSnapshot(repo, []string{root})
			if len(snapshot.PendingReviews) != 1 || snapshot.PendingReviews[0].ID != later.ID {
				t.Errorf("pending reviews = %+v, want the readable one", snapshot.PendingReviews)
			}
			if len(snapshot.Problems) != 1 || !strings.HasPrefix(snapshot.Problems[0], tc.want) {
				t.Errorf("problems = %q, want one starting %q", snapshot.Problems, tc.want)
			}
			want := "\nFinish the final review of 1 task from a loop started an hour ago: coop loop --review-only\n" +
				"See why co:op cannot read the final review of 1 task: coop tasks watch\n"
			if got := taskListing(t, root); !strings.HasSuffix(got, want) {
				t.Errorf("listing =\n%s\nwant it to end with:%s", got, want)
			}
			out := captureStdout(t, func() {
				if code, err := TasksWatch(Host{}, repo, []string{root}, true); code != 0 || err != nil {
					t.Errorf("watch --json = (%d, %v), want the snapshot and exit 0", code, err)
				}
			})
			if !strings.Contains(out, `"problems"`) || !strings.Contains(out, `"pending_reviews"`) {
				t.Errorf("watch --json =\n%s\nwant both the problem and the readable review", out)
			}
		})
	}
}

// The listing asks whether a loop is running without leaving a lock behind. The test keeps its own
// lease registry: a run lock is named after the folder's device and inode, ext4 gives a new temp
// folder the inode of one another test just deleted, and that test's lock file would then already be
// in the shared registry.
func TestLoopRunningProbeCreatesNoLock(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	checkout := t.TempDir()
	neverLocked := func() bool {
		file, err := lockLoopRun(checkout, false, syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			_ = unlockLeaseFile(file)
		}
		return errors.Is(err, os.ErrNotExist)
	}
	if loopRunning(checkout) || !neverLocked() {
		t.Fatal("asking whether a loop runs over a fresh checkout said yes or created its run lock")
	}
	release, err := HoldLoopRun(checkout)
	if err != nil {
		t.Fatal(err)
	}
	if !loopRunning(checkout) {
		t.Error("a held run lock reads as no loop running")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if loopRunning(checkout) {
		t.Error("a released run lock reads as a loop running")
	}
}

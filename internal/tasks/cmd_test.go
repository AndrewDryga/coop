package tasks

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/ui"
)

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"Make COOP_EGRESS fail closed!": "make-coop-egress-fail-closed",
		"  Trim --- dashes  ":           "trim-dashes",
		"123 Go":                        "123-go",
		// Unicode letters/digits survive instead of being dropped to "" — a non-Latin title
		// gets a real slug, and a mixed one keeps both scripts.
		"Привет мир":  "привет-мир",
		"Café déjà":   "café-déjà",
		"Fix Привет!": "fix-привет",
	}
	for in, want := range cases {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
	// A long title is hard-capped to a clean ASCII slug — no "…" ellipsis in a path,
	// no dangling dash, ≤ 48 runes.
	long := slugify("Folder-mode queue split: distribute task folders across forks and worktrees")
	if n := len([]rune(long)); n > 48 {
		t.Errorf("long slug %q is %d runes, want ≤ 48", long, n)
	}
	if strings.ContainsRune(long, '…') {
		t.Errorf("long slug must not contain an ellipsis: %q", long)
	}
	if strings.HasPrefix(long, "-") || strings.HasSuffix(long, "-") {
		t.Errorf("long slug has a dangling dash: %q", long)
	}
	if !strings.HasPrefix(long, "folder-mode-queue-split") {
		t.Errorf("long slug lost its prefix: %q", long)
	}
}

func TestFindTask(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-alpha", "task.md"), "# a\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-alpine", "task.md"), "# b\n")
	if _, err := FindTask(root, "2026-01-01-alpha"); err != nil {
		t.Errorf("exact match: %v", err)
	}
	if _, err := FindTask(root, "alpine"); err != nil {
		t.Errorf("unique substring 'alpine': %v", err)
	}
	if _, err := FindTask(root, "alp"); err == nil {
		t.Errorf("ambiguous 'alp' should error")
	}
	if _, err := FindTask(root, "zzz"); err == nil {
		t.Errorf("missing 'zzz' should error")
	}
	// An empty fragment must error, not substring-match every task.
	if _, err := FindTask(root, ""); err == nil {
		t.Errorf("empty id should error, not match everything")
	}
}

// `coop tasks path <id>` prints the resolved folder (reusing FindTask) so a hook or human can
// `cat "$(coop tasks path <id>)/task.md"`; absent/ambiguous ids error like the other id commands.
func TestTasksFolderPath(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, StateTodo, "2026-01-01-alpha")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# a\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-alpine", "task.md"), "# b\n")

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	code, err := tasksFolderPath(root, []string{"alpha"}) // 'alpha' is a unique substring (alpine lacks it)
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	if code != 0 || err != nil {
		t.Fatalf("tasks path alpha = (%d, %v), want (0, nil)", code, err)
	}
	if got := strings.TrimSpace(string(out)); got != dir {
		t.Errorf("printed %q, want the task's dir %q", got, dir)
	}
	if code, err := tasksFolderPath(root, []string{"alp"}); code == 0 || err == nil { // ambiguous
		t.Errorf("ambiguous 'alp' = (%d, %v), want an error", code, err)
	}
	if code, err := tasksFolderPath(root, []string{"zzz"}); code == 0 || err == nil { // absent
		t.Errorf("absent 'zzz' = (%d, %v), want an error", code, err)
	}
	if code, _ := tasksFolderPath(root, nil); code != 2 { // no id → usage
		t.Errorf("no id = %d, want 2 (usage)", code)
	}
}

func TestTasksFolderLifecycle(t *testing.T) {
	root := t.TempDir()

	if code, err := tasksFolderAdd(root, []string{"Make egress fail closed"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	items := mustReadTaskTree(t, root)
	if len(items) != 1 || items[0].State != StateTodo {
		t.Fatalf("after add: %+v", items)
	}
	id := items[0].ID
	if !strings.HasSuffix(id, "-make-egress-fail-closed") {
		t.Errorf("id slug = %q", id)
	}

	// claim via a substring of the id
	if code, err := tasksFolderMove(root, []string{"egress"}, StateInProgress, "claim"); code != 0 || err != nil {
		t.Fatalf("claim: code=%d err=%v", code, err)
	}
	if got := mustReadTaskTree(t, root)[0].State; got != StateInProgress {
		t.Fatalf("after claim, state = %s", got)
	}
	if rec, owned := taskOwned(t, root, id); !owned {
		t.Fatal("claim must write a durable owner record")
	} else if rec.Source != taskOwnerSourceInteractiveClaim || rec.TaskID != id || rec.User == "" || rec.Host == "" || rec.ClaimedAt.IsZero() {
		t.Errorf("claim owner record = %+v, want a fully populated interactive-claim record", rec)
	}
	tmpFile := filepath.Join(root, StateInProgress, id, "tmp", "scratch.patch")
	artifact := filepath.Join(root, StateInProgress, id, "artifacts", "evidence.txt")
	writeTaskFile(t, tmpFile, "resume me\n")
	writeTaskFile(t, artifact, "keep me\n")
	// An interrupted iteration resumes by claiming the already-in-progress task; non-done moves
	// must retain both its disposable scratch and durable evidence.
	if code, err := tasksFolderMove(root, []string{id}, StateInProgress, "claim"); code != 0 || err != nil {
		t.Fatalf("resume claim: code=%d err=%v", code, err)
	}
	if !fileExists(tmpFile) {
		t.Fatal("an interrupted in-progress task lost its tmp")
	}
	if _, owned := taskOwned(t, root, id); !owned {
		t.Error("re-claiming an already in-progress task must still hold the owner record")
	}

	// block → moves to blocked/ and writes decision.md
	if code, err := tasksFolderBlock(root, []string{id}); code != 0 || err != nil {
		t.Fatalf("block: code=%d err=%v", code, err)
	}
	bt := mustReadTaskTree(t, root)[0]
	if bt.State != StateBlocked || !bt.HasDecision {
		t.Fatalf("after block: %+v", bt)
	}
	if !fileExists(filepath.Join(root, StateBlocked, id, "decision.md")) {
		t.Error("decision.md not created on block")
	}
	if !fileExists(filepath.Join(root, StateBlocked, id, "tmp", "scratch.patch")) {
		t.Error("blocking a task must retain its tmp")
	}
	if _, owned := taskOwned(t, root, id); owned {
		t.Error("block must clear the owner record")
	}

	// unblock WITH an answer → todo (available again; the in_progress lock is taken by claim), the
	// resolved decision.md rides along. (A no-answer unblock of an unresolved decision is refused —
	// covered by TestUnblockRequiresResolution.)
	if code, err := tasksFolderUnblock("", root, []string{id, "A — go with it"}); code != 0 || err != nil {
		t.Fatalf("unblock: code=%d err=%v", code, err)
	}
	if mustReadTaskTree(t, root)[0].State != StateTodo {
		t.Fatal("after unblock, not back in todo")
	}
	if !fileExists(filepath.Join(root, StateTodo, id, "tmp", "scratch.patch")) {
		t.Error("unblocking a task must retain its tmp")
	}
	if _, owned := taskOwned(t, root, id); owned {
		t.Error("unblock must leave the owner record cleared (idempotent — block already cleared it)")
	}
	// unblocking a non-blocked task is an error (it's in todo now), not a silent reopen.
	if code, err := tasksFolderUnblock("", root, []string{id}); code == 0 || err == nil {
		t.Errorf("unblock of a non-blocked task should error, got (%d, %v)", code, err)
	}

	if code, err := tasksFolderMove(root, []string{id}, StateInProgress, "claim"); code != 0 || err != nil {
		t.Fatalf("reclaim: code=%d err=%v", code, err)
	}
	if !fileExists(filepath.Join(root, StateInProgress, id, "tmp", "scratch.patch")) {
		t.Error("reclaiming a task must retain its tmp")
	}
	if _, owned := taskOwned(t, root, id); !owned {
		t.Error("reclaiming from todo must write a fresh owner record")
	}

	// done → done/ and removes only tmp; durable artifacts survive for review/archive.
	if err := RewriteSubtasks(filepath.Join(root, StateInProgress, id), []Subtask{{Text: "required checks passed", Done: true}}); err != nil {
		t.Fatal(err)
	}
	writeWorkedState(t, filepath.Join(root, StateInProgress, id))
	if code, err := tasksFolderMove(root, []string{id}, StateDone, "done"); code != 0 || err != nil {
		t.Fatalf("done: code=%d err=%v", code, err)
	}
	if mustReadTaskTree(t, root)[0].State != StateDone {
		t.Fatal("after done, not done")
	}
	if pathExists(filepath.Join(root, StateDone, id, "tmp")) {
		t.Error("done must remove the completed task's tmp")
	}
	if !fileExists(filepath.Join(root, StateDone, id, "artifacts", "evidence.txt")) {
		t.Error("done must retain durable artifacts")
	}
	if _, owned := taskOwned(t, root, id); owned {
		t.Error("done must clear the owner record")
	}
	completedState := readFileString(filepath.Join(root, StateDone, id, "state.md"))
	if !strings.Contains(completedState, "**Status:** complete") || !strings.Contains(completedState, "**Next action:** none") {
		t.Errorf("done must finalize lifecycle-owned state fields:\n%s", completedState)
	}
	doneItem := Item{ID: id, Dir: filepath.Join(root, StateDone, id), State: StateDone}
	if !taskCompletionRecorded(root, doneItem) {
		t.Error("done must record host-only completion evidence")
	}

	// A claim cannot reopen archived work. A review reopen is the host's trusted move out of done:
	// scratch created for the next attempt survives it, then the next successful completion removes it.
	reopenedTmp := filepath.Join(root, StateDone, id, "tmp", "review-notes.txt")
	writeTaskFile(t, reopenedTmp, "resume review fix\n")
	if code, err := tasksFolderMove(root, []string{id}, StateInProgress, "claim"); code != 1 || err == nil {
		t.Fatalf("claim of a done task: code=%d err=%v, want a refusal", code, err)
	}
	archived, ok := mustCurrentTask(t, root, id)
	if !ok || archived.State != StateDone {
		t.Fatalf("the refused claim moved the done task: %+v", archived)
	}
	if err := moveTrustedTaskFromDone(root, archived, StateInProgress); err != nil {
		t.Fatalf("review reopen: %v", err)
	}
	if !fileExists(filepath.Join(root, StateInProgress, id, "tmp", "review-notes.txt")) {
		t.Error("review reopen must retain tmp")
	}
	if code, err := tasksFolderMove(root, []string{id}, StateInProgress, "claim"); code != 0 || err != nil {
		t.Fatalf("claim the reopened task: code=%d err=%v", code, err)
	}
	if _, owned := taskOwned(t, root, id); !owned {
		t.Error("claiming a review reopen must write a fresh owner record")
	}
	authority, err := OpenLeaseAuthority(root, id, false)
	if err != nil {
		t.Fatal(err)
	}
	info, err := authority.Stat()
	_ = authority.Close()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Error("review reopen retained stale host-only completion evidence")
	}
	reopenedItem, ok := mustCurrentTask(t, root, id)
	if !ok {
		t.Fatal("reopened task disappeared")
	}
	if err := MoveTaskDir(root, reopenedItem, StateDone); err != nil {
		t.Fatal(err)
	}
	if taskCompletionRecorded(root, doneItem) {
		t.Error("same-inode completion after reopen matched the cleared stale receipt")
	}
	if code, err := tasksFolderMove(root, []string{id}, StateDone, "done"); code != 0 || err != nil {
		t.Fatalf("done after review reopen: code=%d err=%v", code, err)
	}
	if pathExists(filepath.Join(root, StateDone, id, "tmp")) {
		t.Error("done after review reopen must remove tmp")
	}
	if _, owned := taskOwned(t, root, id); owned {
		t.Error("done after review reopen must clear the owner record")
	}
	if !taskCompletionRecorded(root, doneItem) {
		t.Error("done after review reopen must refresh host-only completion evidence")
	}

	// no-op move when already in the target state
	if code, _ := tasksFolderMove(root, []string{id}, StateDone, "done"); code != 0 {
		t.Errorf("re-done should be a no-op (code 0), got %d", code)
	}

	// remove deletes the folder (a manual, by-id removal); --yes skips the gate in this non-TTY test
	if code, err := tasksFolderRemove(root, []string{id, "--yes"}); code != 0 || err != nil {
		t.Fatalf("remove: code=%d err=%v", code, err)
	}
	if len(mustReadTaskTree(t, root)) != 0 {
		t.Fatal("after remove, tree not empty")
	}
}

// TestTasksFolderRelease covers `coop tasks release <id>` — returning a task to the queue for
// another agent — end to end: usage, the states it refuses, the already-in-todo no-op, an unclaimed
// in-progress task that still takes the guarded move, and the claimed case that moves and unclaims.
func TestTasksFolderRelease(t *testing.T) {
	t.Run("usage error with no id", func(t *testing.T) {
		root := t.TempDir()
		if code, err := tasksFolderRelease(root, nil); code != 2 || err == nil {
			t.Errorf("release with no id = code %d err %v, want a usage error", code, err)
		}
	})

	t.Run("an unclaimed todo task is already returned", func(t *testing.T) {
		root := t.TempDir()
		writeTaskFile(t, filepath.Join(root, StateTodo, "still-todo", "task.md"), "# Todo\n")
		out := captureStderr(t, func() {
			if code, err := tasksFolderRelease(root, []string{"still-todo"}); code != 0 || err != nil {
				t.Fatalf("release of an unclaimed todo task = code %d err %v, want a clean no-op", code, err)
			}
		})
		if !strings.Contains(out, "is already in todo.") {
			t.Fatalf("release of an unclaimed todo task said %q", out)
		}
	})

	t.Run("refuses a blocked or done task", func(t *testing.T) {
		for state, want := range map[string]string{
			StateBlocked: "Resolve its decision before returning it to todo.",
			StateDone:    "Completed work stays in the archive.",
		} {
			root := t.TempDir()
			writeTaskFile(t, filepath.Join(root, state, "parked", "task.md"), "# Parked\n")
			writeTaskFile(t, filepath.Join(root, state, "parked", "decision.md"), "# Decision\n")
			code, err := tasksFolderRelease(root, []string{"parked"})
			if code != 1 || err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("release of a %s task = code %d err %v, want %q", state, code, err, want)
			}
			if !pathExists(filepath.Join(root, state, "parked")) {
				t.Fatalf("a refused release moved the %s task", state)
			}
		}
	})

	t.Run("an unclaimed in-progress task still takes the guarded move", func(t *testing.T) {
		root := t.TempDir()
		// Simulate a loop adoption directly (MoveTaskDir, never claim): in progress, no record —
		// exactly what the loop's own todo->in_progress move produces.
		writeTaskFile(t, filepath.Join(root, StateInProgress, "loop-owned", "task.md"), "# Loop\n")
		writeTaskFile(t, filepath.Join(root, StateInProgress, "loop-owned", "state.md"), "# State\nhandoff\n")
		code, err := tasksFolderRelease(root, []string{"loop-owned"})
		if code != 0 || err != nil {
			t.Fatalf("release of an unclaimed in-progress task = code %d err %v", code, err)
		}
		if !pathExists(filepath.Join(root, StateTodo, "loop-owned", "state.md")) {
			t.Fatal("release must return the folder — with its handoff — to 00_todo/")
		}
	})

	t.Run("moves the claimed task to todo and clears the claim", func(t *testing.T) {
		root := t.TempDir()
		writeTaskFile(t, filepath.Join(root, StateTodo, "claimed", "task.md"), "# Claimed\n")
		writeTaskFile(t, filepath.Join(root, StateTodo, "claimed", "log.md"), "# Log\nprogress\n")
		if code, err := tasksFolderMove(root, []string{"claimed"}, StateInProgress, "claim"); code != 0 || err != nil {
			t.Fatalf("claim: code=%d err=%v", code, err)
		}
		if err := os.MkdirAll(filepath.Join(root, StateInProgress, "claimed", "tmp"), 0o755); err != nil {
			t.Fatal(err)
		}
		out := captureStderr(t, func() {
			if code, err := tasksFolderRelease(root, []string{"claimed"}); code != 0 || err != nil {
				t.Fatalf("release: code=%d err=%v", code, err)
			}
		})
		if !strings.Contains(out, "Returned task to todo") || !strings.Contains(out, "Its progress and handoff notes are kept.") {
			t.Fatalf("release said %q", out)
		}
		if _, owned := taskOwned(t, root, "claimed"); owned {
			t.Error("release must clear the owner record")
		}
		for _, rel := range []string{"task.md", "log.md", "tmp"} {
			if !pathExists(filepath.Join(root, StateTodo, "claimed", rel)) {
				t.Errorf("release lost %s", rel)
			}
		}
		if pathExists(filepath.Join(root, StateInProgress, "claimed")) {
			t.Fatal("release must move the folder out of 10_in_progress/")
		}
	})

	// A crash between the move and the unclaim leaves the task in todo, still claimed. The identical
	// retry is not a refusal: it finishes the interrupted cleanup.
	t.Run("an identical retry completes interrupted cleanup", func(t *testing.T) {
		root := t.TempDir()
		writeTaskFile(t, filepath.Join(root, StateTodo, "torn", "task.md"), "# Torn\n")
		if code, err := tasksFolderMove(root, []string{"torn"}, StateInProgress, "claim"); code != 0 || err != nil {
			t.Fatalf("claim: code=%d err=%v", code, err)
		}
		item, ok := mustCurrentTask(t, root, "torn")
		if !ok {
			t.Fatal("claimed task vanished")
		}
		if err := MoveTaskDir(root, item, StateTodo); err != nil { // the move, without the unclaim
			t.Fatal(err)
		}
		if _, owned := taskOwned(t, root, "torn"); !owned {
			t.Fatal("fixture must leave the claim behind")
		}
		if code, err := tasksFolderRelease(root, []string{"torn"}); code != 0 || err != nil {
			t.Fatalf("retry: code=%d err=%v", code, err)
		}
		if _, owned := taskOwned(t, root, "torn"); owned {
			t.Fatal("the retry must finish clearing the claim")
		}
		if !pathExists(filepath.Join(root, StateTodo, "torn")) {
			t.Fatal("the retry must leave the task in todo")
		}
	})

	// Release gives up YOUR claim; it never overrides one another live process holds.
	t.Run("refuses a claim held by another live process", func(t *testing.T) {
		root := t.TempDir()
		writeTaskFile(t, filepath.Join(root, StateTodo, "theirs", "task.md"), "# Theirs\n")
		other, stop := sleeperActor(t, "claude")
		defer stop()
		if code, err := tasksFolderMoveWith(root, []string{"theirs"}, StateInProgress, "claim", claimOptions{actor: other}); code != 0 || err != nil {
			t.Fatalf("claim: code=%d err=%v", code, err)
		}
		code, err := tasksFolderRelease(root, []string{"theirs"})
		if code != 1 || !errors.Is(err, errTaskClaimedByOther) {
			t.Fatalf("release of a live foreign claim = code %d err %v, want a refusal", code, err)
		}
		if !pathExists(filepath.Join(root, StateInProgress, "theirs")) {
			t.Fatal("a refused release must not move the task")
		}
		if _, owned := taskOwned(t, root, "theirs"); !owned {
			t.Fatal("a refused release must leave the other claim alone")
		}
	})

	// Another controller's live lease is the loop working the task: release waits for it, never
	// steals it.
	t.Run("refuses a task another controller leases", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "tasks")
		item := taskForLease(t, root, StateInProgress, "leased")
		lease, _, err := TryTaskLease(root, item, testLeaseOwner())
		if err != nil || lease == nil {
			t.Fatalf("lease fixture: %v, %v", lease, err)
		}
		defer func() { _ = lease.Release() }()
		code, err := tasksFolderRelease(root, []string{"leased"})
		if code != 1 || !errors.Is(err, ErrTaskLeased) {
			t.Fatalf("release of a leased task = code %d err %v, want a refusal", code, err)
		}
		if !pathExists(filepath.Join(root, StateInProgress, "leased")) {
			t.Fatal("a refused release must not move the task")
		}
	})
}

// The loop's next-task selection is unchanged by release: it still resumes in-progress work before
// taking anything from todo, so a released task waits behind live work rather than jumping ahead.
func TestReleaseKeepsLoopResumingInProgressFirst(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "returned")
	taskForLease(t, root, StateInProgress, "resumed")
	assignment, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || assignment.Outcome != assignmentReady {
		t.Fatalf("assignment = %+v, err %v", assignment, err)
	}
	defer func() { _ = assignment.Lease.Release() }()
	if assignment.Task.Item.ID != "resumed" {
		t.Fatalf("the loop took %q; in-progress work must be resumed before a todo task", assignment.Task.Item.ID)
	}
}

// TestCmdTasksFolderReleaseDispatch proves "release" is wired end to end through the dispatcher —
// not just callable as a bare function: it validates args like every other structured subcommand and
// is a recognized verb for completion and the unknown-subcommand suggester.
func TestCmdTasksFolderReleaseDispatch(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "dispatch-me", "task.md"), "# Dispatch\n")
	if code, err := CmdTasksFolder("", root, []string{"claim", "dispatch-me"}); code != 0 || err != nil {
		t.Fatalf("claim via cmdTasksFolder: code=%d err=%v", code, err)
	}
	if code, err := CmdTasksFolder("", root, []string{"release", "dispatch-me"}); code != 0 || err != nil {
		t.Fatalf("release via cmdTasksFolder: code=%d err=%v", code, err)
	}
	if _, owned := taskOwned(t, root, "dispatch-me"); owned {
		t.Error("release via cmdTasksFolder must clear the owner record")
	}
	// The verb participates in flag/positional validation like every other structured subcommand.
	if code, err := CmdTasksFolder("", root, []string{"release", "dispatch-me", "extra"}); code != 2 || err == nil {
		t.Errorf("release with a stray extra arg = code %d err %v, want a usage error", code, err)
	}
	if !slices.Contains(TasksVerbs, "release") {
		t.Error("release must be a recognized tasks verb (drives completion and the unknown-command suggestions)")
	}
}

// A box can plant a link in a task folder or swap a state folder for one while the host works on
// the queue. Host writes, moves and deletions go through the folders' own handles, so none of them
// reaches outside the queue.
func TestHostTaskWritersStayInTheQueue(t *testing.T) {
	t.Run("a link at decision.md is refused, not written through", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(t.TempDir(), "planted.md")
		writeTaskFile(t, filepath.Join(root, StateInProgress, "linked", "task.md"), "# Linked\n")
		if err := os.Symlink(outside, filepath.Join(root, StateInProgress, "linked", "decision.md")); err != nil {
			t.Fatal(err)
		}
		if code, err := tasksFolderBlock(root, []string{"linked"}); code == 0 || err == nil {
			t.Fatalf("block with a decision.md link = %d, %v", code, err)
		}
		if pathExists(outside) {
			t.Fatal("block wrote the decision template through the link")
		}
	})

	t.Run("the decision template is written new, never through a link", func(t *testing.T) {
		root := t.TempDir()
		item := taskForLease(t, root, StateBlocked, "seeded")
		outside := filepath.Join(t.TempDir(), "planted.md")
		dec := filepath.Join(item.Dir, "decision.md")
		if err := os.Symlink(outside, dec); err != nil {
			t.Fatal(err)
		}
		if err := writeDecisionScaffold(item.Dir, item.ID, "Seeded"); err == nil || pathExists(outside) {
			t.Fatalf("template through a link = %v, outside written: %v", err, pathExists(outside))
		}
		if err := os.Remove(dec); err != nil {
			t.Fatal(err)
		}
		if err := writeDecisionScaffold(item.Dir, item.ID, "Seeded"); err != nil || !strings.Contains(readFileString(dec), decisionScaffoldMarker) {
			t.Fatalf("new template = %v, %q", err, readFileString(dec))
		}
		writeTaskFile(t, dec, "# Decision: written by the agent\n")
		if err := writeDecisionScaffold(item.Dir, item.ID, "Seeded"); err != nil || readFileString(dec) != "# Decision: written by the agent\n" {
			t.Fatalf("an agent's decision.md = %v, %q; want it kept", err, readFileString(dec))
		}
	})

	t.Run("links at state.md and log.md are refused, not written through", func(t *testing.T) {
		root := t.TempDir()
		item := taskForLease(t, root, StateDone, "linked")
		outside := t.TempDir()
		for _, name := range []string{"state.md", "log.md"} {
			target := filepath.Join(outside, name)
			writeTaskFile(t, target, "outside\n")
			_ = os.Remove(filepath.Join(item.Dir, name))
			if err := os.Symlink(target, filepath.Join(item.Dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := RestoreQueuedCompletion(QueuedTask{Root: root, Item: item}, false); err == nil {
			t.Fatal("restoring a completion wrote through state.md and log.md links")
		}
		for _, name := range []string{"state.md", "log.md"} {
			if got := readFileString(filepath.Join(outside, name)); got != "outside\n" {
				t.Errorf("%s outside the queue = %q", name, got)
			}
		}
	})

	t.Run("a state folder swapped mid-move keeps the task in the queue", func(t *testing.T) {
		root := t.TempDir()
		item := taskForLease(t, root, StateInProgress, "moving")
		if err := os.Mkdir(filepath.Join(root, StateDone), 0o755); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		beforeTaskFolderRename = func() {
			if err := os.Rename(filepath.Join(root, StateDone), filepath.Join(root, "moved-aside")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, StateDone)); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { beforeTaskFolderRename = func() {} })
		if err := MoveTaskDir(root, item, StateDone); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
			t.Fatalf("the move wrote outside the queue: %v, %v", entries, err)
		}
		if !pathExists(filepath.Join(root, "moved-aside", "moving", "task.md")) {
			t.Fatal("the task did not land in the done folder the move opened")
		}
	})

	t.Run("a state folder already a link is refused for moves and deletions", func(t *testing.T) {
		root := t.TempDir()
		item := taskForLease(t, root, StateInProgress, "linked-state")
		outside := t.TempDir()
		writeTaskFile(t, filepath.Join(outside, "linked-state", "keep.txt"), "keep\n")
		if err := os.Symlink(outside, filepath.Join(root, StateDone)); err != nil {
			t.Fatal(err)
		}
		if err := MoveTaskDir(root, item, StateDone); err == nil {
			t.Fatal("a move into a linked state folder succeeded")
		}
		linked := Item{ID: "linked-state", State: StateDone, Dir: filepath.Join(root, StateDone, "linked-state")}
		if err := removeTaskFolder(root, linked); err == nil {
			t.Fatal("deleting through a linked state folder succeeded")
		}
		if got := readFileString(filepath.Join(outside, "linked-state", "keep.txt")); got != "keep\n" {
			t.Fatalf("a folder outside the queue changed: %q", got)
		}
		if !pathExists(filepath.Join(item.Dir, "task.md")) {
			t.Fatal("the refused move lost the task")
		}
	})
}

func TestTaskTmpCleanupIsContained(t *testing.T) {
	base := t.TempDir()
	taskDir := filepath.Join(base, "task")
	outside := filepath.Join(base, "outside")
	writeTaskFile(t, filepath.Join(taskDir, "task.md"), "# task\n")
	writeTaskFile(t, filepath.Join(outside, "keep.txt"), "keep\n")

	// A tmp symlink is unlinked, never followed into its target.
	if err := os.Symlink(outside, filepath.Join(taskDir, "tmp")); err != nil {
		t.Fatal(err)
	}
	if err := removeTaskTmp(taskDir); err != nil {
		t.Fatalf("remove symlink tmp: %v", err)
	}
	if !fileExists(filepath.Join(outside, "keep.txt")) || pathExists(filepath.Join(taskDir, "tmp")) {
		t.Error("tmp symlink cleanup escaped the task or left the link behind")
	}

	// Nor may the task folder itself be a symlink: following it would move the deletion boundary.
	writeTaskFile(t, filepath.Join(taskDir, "tmp", "keep.txt"), "keep\n")
	linkedTask := filepath.Join(base, "linked-task")
	if err := os.Symlink(taskDir, linkedTask); err != nil {
		t.Fatal(err)
	}
	if err := removeTaskTmp(linkedTask); err == nil {
		t.Error("cleanup accepted a symlinked task folder")
	}
	if !fileExists(filepath.Join(taskDir, "tmp", "keep.txt")) {
		t.Error("rejected task-folder symlink still deleted its target")
	}

	// Symlinks nested inside a real tmp tree are removed as links; their external targets survive.
	if err := os.Symlink(outside, filepath.Join(taskDir, "tmp", "outside-link")); err != nil {
		t.Fatal(err)
	}
	if err := removeTaskTmp(taskDir); err != nil {
		t.Fatalf("remove real tmp containing a symlink: %v", err)
	}
	if !fileExists(filepath.Join(outside, "keep.txt")) {
		t.Error("nested tmp symlink cleanup escaped into its target")
	}
}

func TestTasksDoneSurfacesTmpCleanupFailure(t *testing.T) {
	root := t.TempDir()
	id := "2026-01-01-cleanup-fails"
	writeTaskFile(t, filepath.Join(root, StateInProgress, id, "task.md"), "# cleanup fails\n- [x] required checks passed\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, id, "tmp", "scratch"), "keep until cleaned\n")

	oldCleaner := taskTmpCleaner
	taskTmpCleaner = func(string) error { return errors.New("injected cleanup failure") }
	t.Cleanup(func() { taskTmpCleaner = oldCleaner })
	code, err := tasksFolderMove(root, []string{id}, StateDone, "done")
	if code == 0 || err == nil || !strings.Contains(err.Error(), "injected cleanup failure") ||
		!strings.Contains(err.Error(), "retry: coop tasks done "+id) {
		t.Fatalf("done cleanup failure = (%d, %v), want loud retryable failure", code, err)
	}
	if got := mustReadTaskTree(t, root)[0].State; got != StateDone {
		t.Fatalf("successful folder transition should remain observable for retry, got %s", got)
	}
	if !fileExists(filepath.Join(root, StateDone, id, "tmp", "scratch")) {
		t.Error("injected cleanup failure unexpectedly removed tmp")
	}

	// `done` on an already-done task retries cleanup, so the surfaced failure is recoverable.
	taskTmpCleaner = oldCleaner
	if code, err := tasksFolderMove(root, []string{id}, StateDone, "done"); code != 0 || err != nil {
		t.Fatalf("retry done cleanup: code=%d err=%v", code, err)
	}
	if pathExists(filepath.Join(root, StateDone, id, "tmp")) {
		t.Error("retry did not clean tmp")
	}
}

func TestTasksDoneRemovesTmpThatReappearedInDoneTasks(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-2 * doneTmpQuietFor)
	doneTask := func(id string, changed time.Time) string {
		dir := filepath.Join(root, StateDone, id)
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# "+id+"\n- [x] done\n")
		writeTaskFile(t, filepath.Join(dir, "artifacts", "render.sh"), "keep\n")
		writeTaskFile(t, filepath.Join(dir, "tmp", "rounds", "out"), "scratch\n")
		if err := os.Chtimes(dir, changed, changed); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	stale := doneTask("2026-01-01-wrote-tmp-after-done", old)
	recent := doneTask("2026-01-02-awaiting-finalization", time.Now())
	id := "2026-01-03-finishing"
	writeTaskFile(t, filepath.Join(root, StateInProgress, id, "task.md"), "# finishing\n- [x] required checks passed\n")

	if code, err := tasksFolderMove(root, []string{id}, StateDone, "done"); code != 0 || err != nil {
		t.Fatalf("done: code=%d err=%v", code, err)
	}
	if pathExists(filepath.Join(stale, "tmp")) {
		t.Error("a tmp/ that reappeared in a done task survived the next completion")
	}
	if !fileExists(filepath.Join(stale, "artifacts", "render.sh")) || !fileExists(filepath.Join(stale, "task.md")) {
		t.Error("the sweep removed more than tmp/ from a done task")
	}
	if !fileExists(filepath.Join(recent, "tmp", "rounds", "out")) {
		t.Error("a done task changed within the quiet period lost its tmp/")
	}
}

func TestNormalizeCompletedTaskStateReplacesWrappedValues(t *testing.T) {
	for name, tc := range map[string]struct{ state, want string }{
		"wrapped then another field": {
			"**Status:** waiting on the\nowner's question.\n**Done so far:** the fix\nis in.\n**Next action:** flip the flag in\n`locals.tf`. It is not cosmetic.\n**Traps:** one\n",
			"**Status:** complete\n**Done so far:** the fix\nis in.\n**Next action:** none\n**Traps:** one\n",
		},
		"wrapped then a blank line": {
			"**Status:** waiting on the\nowner's question.\n\n**Done so far:** x\n\n**Next action:** flip the flag\nin the config.\n\nA paragraph of its own.\n\n**Traps:** one\n",
			"**Status:** complete\n\n**Done so far:** x\n\n**Next action:** none\n\nA paragraph of its own.\n\n**Traps:** one\n",
		},
		"a list, a heading and a quote stay": {
			"**Status:** ready\n- a list item\n**Done so far:** x\n**Next action:** commit\n> a quote\n## A heading\n**Traps:** one\n",
			"**Status:** complete\n- a list item\n**Done so far:** x\n**Next action:** none\n> a quote\n## A heading\n**Traps:** one\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			taskDir := t.TempDir()
			statePath := filepath.Join(taskDir, "state.md")
			writeTaskFile(t, statePath, tc.state)
			if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
				t.Fatal(err)
			}
			if got := readFileString(statePath); got != tc.want {
				t.Errorf("state.md:\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestNormalizeCompletedTaskStatePreservesAgentFields(t *testing.T) {
	taskDir := t.TempDir()
	statePath := filepath.Join(taskDir, "state.md")
	original := "# State — useful title\n\nintro remains\n**Status:** ready to commit\n**Done so far:** implemented the denial path\n**Next action:** commit and archive\n**Traps:** preserve this warning\nfooter remains\n"
	writeTaskFile(t, statePath, original)

	if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
		t.Fatal(err)
	}
	got := readFileString(statePath)
	for _, want := range []string{
		"# State — useful title", "intro remains", "**Status:** complete",
		"**Done so far:** implemented the denial path", "**Next action:** none",
		"**Traps:** preserve this warning", "footer remains",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("normalized state missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "ready to commit") || strings.Contains(got, "commit and archive") {
		t.Errorf("normalized state retained stale lifecycle values:\n%s", got)
	}
	firstInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
		t.Fatal(err)
	}
	if second := readFileString(statePath); second != got {
		t.Errorf("state finalization is not idempotent:\nfirst: %q\nsecond: %q", got, second)
	}
	secondInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(firstInfo, secondInfo) {
		t.Error("already-final state was rewritten instead of remaining a filesystem no-op")
	}
}

// stateRewriteLogNote is the log.md note that quotes lines, as appending it writes it.
func stateRewriteLogNote(lines ...string) string {
	return stateRewriteLogLine("The old lines that the new file does not keep and this log has not quoted before:") +
		stateQuote + strings.Join(lines, "\n"+stateQuote) + "\n"
}

// stateRewriteLogLine is the first line of a log.md note about a rewritten state.md that goes on to
// say rest, as appending it writes it.
func stateRewriteLogLine(rest string) string {
	return "\n- co:op rewrote state.md because it did not have Status, Done so far, Next action and Traps once each, in that order. " + rest + "\n"
}

// A state.md without each of the four fields once is rewritten, and the rewrite loses nothing its
// agent wrote. A Done so far or Traps field found once keeps every line it has, and each other old
// line is quoted in log.md under Coop's note, where it reads as neither a field nor a worker's
// entry. A second pass changes nothing and appends nothing.
func TestNormalizeCompletedTaskStateRepairsMissingAndMalformed(t *testing.T) {
	const title = "# State — task-id\n\n"
	for _, tc := range []struct {
		name   string
		body   string   // "" is no state.md
		state  string   // the rewritten file after its title
		quoted []string // the old lines the note quotes; none is no note and no log.md
	}{
		{
			name:  "missing",
			state: "**Status:** complete\n**Done so far:** —\n**Next action:** none\n**Traps:** —\n",
		},
		{
			name:   "duplicate lifecycle field",
			body:   "**Status:** stale\n**Status:** also stale\n**Done so far:** retain me\n**Traps:** retain trap\n",
			state:  "**Status:** complete\n**Done so far:** retain me\n**Next action:** none\n**Traps:** retain trap\n",
			quoted: []string{"**Status:** stale", "**Status:** also stale"},
		},
		{
			name:   "missing summary field",
			body:   "**Status:** stale\n**Next action:** archive\n**Traps:** retain trap\n",
			state:  "**Status:** complete\n**Done so far:** —\n**Next action:** none\n**Traps:** retain trap\n",
			quoted: []string{"**Status:** stale", "**Next action:** archive"},
		},
		{
			// The title is the one the new file gets, so it is not quoted.
			name: "a value over several lines",
			body: title + "**Status:** ready to commit\n**Done so far:** moved the parser\n\n- one call site left\n  in cmd.go\n\n" +
				"**Traps:**\n- the fallback runs twice\n\n",
			state: "**Status:** complete\n**Done so far:** moved the parser\n\n- one call site left\n  in cmd.go\n" +
				"**Next action:** none\n**Traps:**\n- the fallback runs twice\n",
			quoted: []string{"**Status:** ready to commit"},
		},
		{
			name: "a duplicated label",
			body: "# State — Ship it\n**Status:** stale\n**Done so far:** first summary\n- its detail\n**Done so far:** second summary\n" +
				"- other detail\n**Next action:** archive\n**Traps:** keep me\nand my second line\n",
			state: "**Status:** complete\n**Done so far:** —\n**Next action:** none\n**Traps:** keep me\nand my second line\n",
			quoted: []string{
				"# State — Ship it", "**Status:** stale", "**Done so far:** first summary", "- its detail",
				"**Done so far:** second summary", "- other detail", "**Next action:** archive",
			},
		},
		{
			// Unquoted, these lines would read as a title, a heading, an entry and a note of Coop's.
			name:  "prose with no labels",
			body:  "# Release 1.4\n\nTagged and pushed. CI is green.\n\n## Left over\n- update the changelog\n- Claimed by nobody yet\n",
			state: "**Status:** complete\n**Done so far:** —\n**Next action:** none\n**Traps:** —\n",
			quoted: []string{
				"# Release 1.4", "Tagged and pushed. CI is green.", "## Left over", "- update the changelog", "- Claimed by nobody yet",
			},
		},
		{
			// A line of spaces, or the blank line of a file with Windows line ends, says nothing.
			name:   "lines that are only space",
			body:   "Released 1.4.\r\n\r\n   \nAnnounced it.\n",
			state:  "**Status:** complete\n**Done so far:** —\n**Next action:** none\n**Traps:** —\n",
			quoted: []string{"Released 1.4.\r", "Announced it."},
		},
		{
			name:   "a field with no text",
			body:   "**Status:** stale\n**Done so far:**\n\n**Next action:** archive\n",
			state:  "**Status:** complete\n**Done so far:** —\n**Next action:** none\n**Traps:** —\n",
			quoted: []string{"**Status:** stale", "**Done so far:**", "**Next action:** archive"},
		},
		{
			// Each field once, but not in the order ReadTaskState reads them.
			name:   "fields out of order",
			body:   "**Status:** stale\n**Next action:** archive\n**Done so far:** retain me\n**Traps:** retain trap\n",
			state:  "**Status:** complete\n**Done so far:** retain me\n**Next action:** none\n**Traps:** retain trap\n",
			quoted: []string{"**Status:** stale", "**Next action:** archive"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskDir := t.TempDir()
			statePath, logPath := filepath.Join(taskDir, "state.md"), filepath.Join(taskDir, "log.md")
			if tc.body != "" {
				writeTaskFile(t, statePath, tc.body)
			}
			if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
				t.Fatal(err)
			}
			state, log := readFileString(statePath), readFileString(logPath)
			if state != title+tc.state {
				t.Fatalf("rewritten state.md:\n%s\nwant:\n%s", state, title+tc.state)
			}
			wantLog := ""
			if len(tc.quoted) > 0 {
				wantLog = stateRewriteLogNote(tc.quoted...)
			}
			if log != wantLog || pathExists(logPath) != (wantLog != "") {
				t.Fatalf("log.md:\n%s\nwant:\n%s", log, wantLog)
			}
			if LogHasEntry(log) {
				t.Errorf("co:op's note reads as a worker's entry:\n%s", log)
			}
			if _, err := ReadTaskState(taskDir); err != nil {
				t.Errorf("rewritten state.md does not read back: %v\n%s", err, state)
			}
			kept := strings.Split(state, "\n")
			for _, line := range strings.Split(tc.body, "\n") {
				if strings.TrimSpace(line) != "" && !slices.Contains(kept, line) && !strings.Contains(log, "\n"+stateQuote+line+"\n") {
					t.Errorf("the rewrite lost the line %q\nstate.md:\n%s\nlog.md:\n%s", line, state, log)
				}
			}
			for _, line := range kept {
				if strings.TrimSpace(line) != "" && strings.Contains(log, "\n"+stateQuote+line+"\n") {
					t.Errorf("the note quotes %q, which the new file has\nstate.md:\n%s\nlog.md:\n%s", line, state, log)
				}
			}
			first, err := os.Stat(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
				t.Fatal(err)
			}
			if again := readFileString(statePath); again != state {
				t.Errorf("a second pass changed state.md:\n%s\nwas:\n%s", again, state)
			}
			if again := readFileString(logPath); again != log {
				t.Errorf("a second pass changed log.md:\n%s\nwas:\n%s", again, log)
			}
			if second, err := os.Stat(statePath); err != nil || !os.SameFile(first, second) {
				t.Errorf("a second pass wrote state.md again (%v)", err)
			}
		})
	}
}

// The same old state.md rewritten again quotes its text once: a rewrite that stopped between the
// note and the write runs again over the old file, and a fork hands its copy back after every pass.
// Other old text gets a note with the lines the log does not quote yet, after the entries the log
// already has.
func TestNormalizeTaskStateQuotesTheSameOldTextOnce(t *testing.T) {
	const entry = "# Log — task-id\n\n- Tagged v1.4.0 and pushed it.\n"
	const prose = "Released 1.4.0.\nNext: announce it.\n"
	taskDir := t.TempDir()
	statePath, logPath := filepath.Join(taskDir, "state.md"), filepath.Join(taskDir, "log.md")
	writeTaskFile(t, logPath, entry)
	want := entry + stateRewriteLogNote("Released 1.4.0.", "Next: announce it.")
	for pass := range 2 {
		writeTaskFile(t, statePath, prose)
		if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
			t.Fatal(err)
		}
		if log := readFileString(logPath); log != want {
			t.Fatalf("log.md after rewrite %d:\n%s\nwant the note once:\n%s", pass+1, log, want)
		}
	}
	writeTaskFile(t, statePath, "Released 1.4.0.\nAnnounced it.\n")
	if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
		t.Fatal(err)
	}
	if log := readFileString(logPath); log != want+stateRewriteLogNote("Announced it.") {
		t.Fatalf("log.md after other old text:\n%s\nwant only its new line quoted:\n%s", log, want+stateRewriteLogNote("Announced it."))
	}
	if log := readFileString(logPath); !LogHasEntry(log) {
		t.Errorf("the worker's own entry no longer counts:\n%s", log)
	}
}

// A state.md with each field once but out of order was left as it was, and ReadTaskState, which
// needs the four in order, refused it after every move. It is rewritten like any other file without
// the four fields: Done so far and Traps keep all their lines, the fields come out in order, and the
// old Status and Next action are quoted in log.md.
func TestNormalizeTaskStatePutsItsFieldsInOrder(t *testing.T) {
	for _, tc := range []struct {
		name, body, state string
		fields            TaskStateFields
		quoted            []string
	}{
		{
			name:   "Next action before Done so far",
			body:   "**Status:** a\n**Next action:** n\n**Done so far:** d\n**Traps:** t\n",
			state:  "# State — task-id\n\n**Status:** complete\n**Done so far:** d\n**Next action:** none\n**Traps:** t\n",
			fields: TaskStateFields{Status: "complete", DoneSoFar: "d", NextAction: "none", Traps: "t"},
			quoted: []string{"**Status:** a", "**Next action:** n"},
		},
		{
			name: "Traps first, and values over several lines",
			body: "# State — task-id\n\n**Traps:** the tag is signed\n- do not tag again\n\n**Status:** ready\nto land\n" +
				"**Done so far:** tagged\n- pushed\n**Next action:** land it\n",
			state: "# State — task-id\n\n**Status:** complete\n**Done so far:** tagged\n- pushed\n**Next action:** none\n" +
				"**Traps:** the tag is signed\n- do not tag again\n",
			fields: TaskStateFields{Status: "complete", DoneSoFar: "tagged\n- pushed", NextAction: "none", Traps: "the tag is signed\n- do not tag again"},
			quoted: []string{"**Status:** ready", "to land", "**Next action:** land it"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskDir := t.TempDir()
			statePath, logPath := filepath.Join(taskDir, "state.md"), filepath.Join(taskDir, "log.md")
			writeTaskFile(t, statePath, tc.body)
			if _, err := ReadTaskState(taskDir); err == nil || !strings.Contains(err.Error(), "must contain one ordered") {
				t.Fatalf("ReadTaskState of the fields out of order = %v, want it refused for their order", err)
			}
			if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
				t.Fatal(err)
			}
			state, log := readFileString(statePath), readFileString(logPath)
			if state != tc.state {
				t.Fatalf("state.md:\n%s\nwant its fields in order:\n%s", state, tc.state)
			}
			if fields, err := ReadTaskState(taskDir); err != nil || fields != tc.fields {
				t.Fatalf("ReadTaskState = %+v, %v\nwant %+v", fields, err, tc.fields)
			}
			if log != stateRewriteLogNote(tc.quoted...) {
				t.Fatalf("log.md:\n%s\nwant the old Status and Next action quoted, and no line the new file has:\n%s", log, stateRewriteLogNote(tc.quoted...))
			}
			if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
				t.Fatal(err)
			}
			if again := readFileString(statePath) + readFileString(logPath); again != state+log {
				t.Errorf("a second pass changed state.md or log.md:\n%s\nwas:\n%s", again, state+log)
			}
		})
	}
}

// The note does not follow the values a move sets. A fork's state.md is rewritten when its copy is
// accepted and again when it lands, each time with another Status, Next action and text for a field
// without one. An old line that matches one of them is quoted like any other: left out under one
// move and quoted under the next, it gave the same old text a second note.
func TestNormalizeTaskStateNoteDoesNotFollowTheMovesValues(t *testing.T) {
	const old = "Shipped 1.4.0.\n**Status:** complete\n**Next action:** none\n**Done so far:** rejected\n**Done so far:** rejected\n"
	want := stateRewriteLogNote("Shipped 1.4.0.", "**Status:** complete", "**Next action:** none", "**Done so far:** rejected", "**Done so far:** rejected")
	moves := []TaskStateFields{
		{Status: "complete", NextAction: "none", DoneSoFar: "—", Traps: "—"},
		{Status: "in progress — completion rejected", NextAction: "work it again", DoneSoFar: "rejected", Traps: "—"},
	}
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		taskDir := t.TempDir()
		for _, i := range order {
			move := moves[i]
			writeTaskFile(t, filepath.Join(taskDir, "state.md"), old)
			if err := NormalizeTaskState("task-id", taskDir, move.Status, move.NextAction, move.DoneSoFar, move.Traps); err != nil {
				t.Fatal(err)
			}
			if fields, err := ReadTaskState(taskDir); err != nil || fields != move {
				t.Fatalf("rewritten state.md = %+v, %v\nwant %+v", fields, err, move)
			}
			if log := readFileString(filepath.Join(taskDir, "log.md")); log != want {
				t.Fatalf("log.md after the move to %q (moves in the order %v):\n%s\nwant one note, the same under either move:\n%s", move.Status, order, log, want)
			}
		}
	}
}

// An agent that writes state.md as prose has it rewritten at every rejection. A rewrite quotes only
// the lines the log does not quote yet, so ten of them over a file with one line changed each time
// add the file once and then one line each. They used to add the whole file ten times.
func TestNormalizeTaskStateQuotesOnlyTheNewLinesOfALaterRewrite(t *testing.T) {
	const entry = "# Log — task-id\n\n- Tagged v1.4.0 and pushed it.\n"
	prose := make([]string, 20)
	for i := range prose {
		prose[i] = fmt.Sprintf("Step %d of the release is done.", i+1)
	}
	taskDir := t.TempDir()
	statePath, logPath := filepath.Join(taskDir, "state.md"), filepath.Join(taskDir, "log.md")
	writeTaskFile(t, logPath, entry)
	want, written := entry, slices.Clone(prose)
	for round := range 10 {
		prose[round] = fmt.Sprintf("Step %d failed its check in round %d.", round+1, round+1)
		written = append(written, prose[round])
		writeTaskFile(t, statePath, strings.Join(prose, "\n")+"\n")
		if err := NormalizeTaskState("task-id", taskDir, "in progress — completion rejected", "work it again", "rejected", "—"); err != nil {
			t.Fatal(err)
		}
		if round == 0 {
			want += stateRewriteLogNote(prose...)
		} else {
			want += stateRewriteLogNote(prose[round])
		}
		if log := readFileString(logPath); log != want {
			t.Fatalf("log.md after rewrite %d is %d bytes, want %d: the file once, then the changed line of each rewrite:\n%s", round+1, len(log), len(want), log)
		}
	}
	// Nothing is lost on the way: a line a later round replaced was quoted by the first.
	log := readFileString(logPath)
	for _, line := range written[1:] {
		if n := strings.Count(log, "\n"+stateQuote+line+"\n"); n != 1 {
			t.Errorf("log.md quotes %q %d times, want once", line, n)
		}
	}
	if strings.Contains(log, stateQuote+written[0]+"\n") {
		t.Errorf("log.md quotes %q, which no rewritten state.md held", written[0])
	}
}

// Old text longer than half the room log.md has left is quoted over the rewrites that meet it: each
// takes the lines that fit and that no note quotes yet. Four rewrites of 700 KB used to add four
// partial notes that began with the same lines, and nearly filled the log.
func TestNormalizeTaskStateQuotesLongOldTextOverLaterRewrites(t *testing.T) {
	lines := make([]string, 7000)
	for i := range lines {
		lines[i] = fmt.Sprintf("%05d %s", i, strings.Repeat("x", 93))
	}
	taskDir := t.TempDir()
	statePath, logPath := filepath.Join(taskDir, "state.md"), filepath.Join(taskDir, "log.md")
	var sizes []int
	for range 4 {
		writeTaskFile(t, statePath, strings.Join(lines, "\n")+"\n")
		if err := NormalizeTaskState("task-id", taskDir, "in progress — completion rejected", "work it again", "rejected", "—"); err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(readFileString(logPath)))
	}
	if sizes[0] > taskMetadataFileLimit/2 || sizes[1] <= sizes[0] || sizes[2] != sizes[1] || sizes[3] != sizes[1] {
		t.Fatalf("log.md sizes after each rewrite = %v, want half the room at most, then the rest, then no more", sizes)
	}
	quoted, notes := make(map[string]int), 0
	for _, line := range strings.Split(readFileString(logPath), "\n") {
		if text, ok := strings.CutPrefix(line, stateQuote); ok {
			quoted[text]++
		} else if line != "" {
			notes++
		}
	}
	if notes != 2 || len(quoted) != len(lines) {
		t.Fatalf("log.md holds %d notes that quote %d different lines, want 2 notes and all %d lines", notes, len(quoted), len(lines))
	}
	for _, line := range lines {
		if quoted[line] != 1 {
			t.Fatalf("log.md quotes %q %d times, want once", line[:5], quoted[line])
		}
	}
}

// The note is not worth the task's move, and it takes at most half the room log.md has left, so
// the notes after it still fit. Old text longer than that is quoted in part, with a count of all of
// it, and a log.md that cannot take a note at all gets none. Each time state.md is still rewritten
// and the caller hears no error. A second rewrite of the same old file adds nothing: the lines are
// quoted, or the log has no room for them still and says so once.
func TestNormalizeTaskStateRewritesWhenTheLogCannotTakeTheNote(t *testing.T) {
	five := []string{"first old line", "second old line", "third old line", "fourth old line", "fifth old line"}
	const unkept = "that the new file does not keep and this log has not quoted before"
	partial := stateRewriteLogLine("Only the first 2 of 5 old lines "+unkept+" fit in log.md:") +
		stateQuote + five[0] + "\n" + stateQuote + five[1] + "\n"
	none := stateRewriteLogLine("log.md has no room for 5 old lines " + unkept + ".")
	long := []string{strings.Repeat("a long old line ", 250)}
	noneLong := stateRewriteLogLine("log.md has no room for 1 old line " + unkept + ".")
	withRoom := func(room int) string { // a log.md that can take room more bytes
		return "# Log\n" + strings.Repeat("x", taskMetadataFileLimit-room-len("# Log\n\n")) + "\n"
	}
	for _, tc := range []struct {
		name  string
		old   []string
		log   string // "" makes log.md a folder
		added string
	}{
		{"all five lines in half the room", five, withRoom(2 * len(stateRewriteLogNote(five...))), stateRewriteLogNote(five...)},
		// The second rewrite has three lines left to quote and half the room for none of them.
		{"two of five lines in half the room", five, withRoom(2 * (len(partial) + 3)), partial},
		{"the count alone in half the room", five, withRoom(2 * len(none)), none},
		// The count is a note like any other: it took 171 of 200 free bytes.
		{"the count alone is more than half the room", five, withRoom(2*len(none) - 1), ""},
		// Half the room would take the count again at the second rewrite.
		{"the count alone, with room for it twice", long, withRoom(4 * len(noneLong)), noneLong},
		{"no room", five, withRoom(8), ""},
		{"log.md is a folder", five, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskDir := t.TempDir()
			logPath := filepath.Join(taskDir, "log.md")
			if tc.log == "" {
				if err := os.Mkdir(logPath, 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTaskFile(t, logPath, tc.log)
			}
			for rewrite := range 2 {
				writeTaskFile(t, filepath.Join(taskDir, "state.md"), strings.Join(tc.old, "\n")+"\n")
				if err := NormalizeTaskState("task-id", taskDir, "in progress — completion rejected", "work it again", "rejected", "—"); err != nil {
					t.Fatalf("the rewrite failed over the note: %v", err)
				}
				want := TaskStateFields{Status: "in progress — completion rejected", DoneSoFar: "rejected", NextAction: "work it again", Traps: "—"}
				if fields, err := ReadTaskState(taskDir); err != nil || fields != want {
					t.Fatalf("rewritten state.md = %+v, %v", fields, err)
				}
				if got := readFileString(logPath); got != tc.log+tc.added {
					t.Fatalf("log.md after rewrite %d is %d bytes and ends %q\nwant %d bytes ending %q", rewrite+1, len(got), got[max(0, len(got)-300):], len(tc.log+tc.added), tc.added)
				}
			}
		})
	}
}

// A box can swap its task's log.md for a link. The note goes through the task log's own append, so
// the old text is not written through the link, and state.md is still rewritten.
func TestNormalizeTaskStateNoteDoesNotFollowALinkedLog(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside-log")
	writeTaskFile(t, outside, "outside sentinel\n")
	taskDir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(taskDir, "log.md")); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(taskDir, "state.md"), "Released 1.4.0.\n")
	if err := normalizeCompletedTaskState("task-id", taskDir); err != nil {
		t.Fatalf("the rewrite failed over the note: %v", err)
	}
	if got := readFileString(outside); got != "outside sentinel\n" {
		t.Fatalf("the note was written through the link: %q", got)
	}
	if fields, err := ReadTaskState(taskDir); err != nil || fields.Status != "complete" {
		t.Fatalf("rewritten state.md = %+v, %v", fields, err)
	}
}

// A loop that rejects a completion it does not own rewrites the task's state.md. One its agent
// wrote as prose, as a finished release task's was, kept none of the summary: it read only
// "completion was rejected as unowned". One with its four fields out of order kept everything and
// could not be read: the next update of it was refused.
func TestRejectedUnownedCompletionKeepsAProseStateRecord(t *testing.T) {
	clockAt(t, time.Now())
	const entry = "# Log — rogue\n\n- Tagged v1.4.0 and pushed it.\n"
	for _, tc := range []struct {
		name, state string
		want        TaskStateFields
		quoted      []string
	}{
		{
			name:  "prose",
			state: "Released 1.4.0: tagged, pushed, CI green.\n\n## Left over\n- announce it\n",
			want: TaskStateFields{
				Status: "in progress — completion rejected", DoneSoFar: "completion was rejected as unowned",
				NextAction: "finish it and close it with coop tasks done, or let a loop take it", Traps: "it was moved to done without its lease while a loop ran",
			},
			quoted: []string{"Released 1.4.0: tagged, pushed, CI green.", "## Left over", "- announce it"},
		},
		{
			name:  "fields out of order",
			state: "**Status:** released\n**Next action:** announce it\n**Done so far:** tagged and pushed\n- CI green\n**Traps:** do not tag again\n",
			want: TaskStateFields{
				Status: "in progress — completion rejected", DoneSoFar: "tagged and pushed\n- CI green",
				NextAction: "finish it and close it with coop tasks done, or let a loop take it", Traps: "do not tag again",
			},
			quoted: []string{"**Status:** released", "**Next action:** announce it"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rogue := taskWithCompletedChecklist(t, root, StateInProgress, "rogue")
			writeTaskFile(t, filepath.Join(rogue.Dir, "state.md"), tc.state)
			writeTaskFile(t, filepath.Join(rogue.Dir, "log.md"), entry)
			windows, err := BeginCompletionWindows([]string{root})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = windows.Close() })
			if err := MoveTaskDir(root, rogue, StateDone); err != nil {
				t.Fatal(err)
			}
			completed, err := windows.candidates()
			if err != nil {
				t.Fatal(err)
			}
			if rejected, err := rejectUnownedCompletions(completed, QueuedTask{}, nil, nil, nil); err != nil || !slices.Equal(rejected, []string{"rogue"}) {
				t.Fatalf("rejected = %v, %v", rejected, err)
			}
			current, ok := mustCurrentTask(t, root, "rogue")
			if !ok || current.State != StateInProgress {
				t.Fatalf("rejected task = %+v, ok=%v", current, ok)
			}
			if fields, err := ReadTaskState(current.Dir); err != nil || fields != tc.want {
				t.Fatalf("state.md = %+v, %v\nwant %+v", fields, err, tc.want)
			}
			wantLog := entry + taskLogNote(transitionNote(StateInProgress, StateDone)) +
				taskLogNote(transitionNote(StateDone, StateInProgress)) +
				"\n- completion rejected: this task was moved to done while a loop ran, without its lease and without `coop tasks done`, so it is back in progress. An agent completes only the task it was assigned; a person closes a finished task with `coop tasks done`\n" +
				stateRewriteLogNote(tc.quoted...)
			if log := readFileString(filepath.Join(current.Dir, "log.md")); log != wantLog {
				t.Fatalf("log.md:\n%s\nwant:\n%s", log, wantLog)
			}
		})
	}
}

func TestNormalizeCompletedTaskStateRejectsSymlinkedState(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside-state")
	want := "outside state sentinel\n"
	writeTaskFile(t, outside, want)
	taskDir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(taskDir, "state.md")); err != nil {
		t.Fatal(err)
	}
	if err := normalizeCompletedTaskState("task-id", taskDir); err == nil || !strings.Contains(err.Error(), "single-link regular file") {
		t.Fatalf("symlinked state error = %v", err)
	}
	if got := readFileString(outside); got != want {
		t.Fatalf("outside state changed to %q", got)
	}
}

func TestTasksDoneRetriesStateFinalizationFailure(t *testing.T) {
	root := t.TempDir()
	id := "2026-01-01-state-fails"
	taskDir := filepath.Join(root, StateInProgress, id)
	writeTaskFile(t, filepath.Join(taskDir, "task.md"), "# state fails\n- [x] required checks passed\n")
	writeTaskFile(t, filepath.Join(taskDir, "tmp", "scratch"), "retain until state is safe\n")
	if err := os.MkdirAll(filepath.Join(taskDir, "state.md"), 0o755); err != nil {
		t.Fatal(err)
	}

	code, err := tasksFolderMove(root, []string{id}, StateDone, "done")
	if code == 0 || err == nil || !strings.Contains(err.Error(), "state finalization failed") ||
		!strings.Contains(err.Error(), "retry: coop tasks done "+id) {
		t.Fatalf("done state failure = (%d, %v), want loud retryable failure", code, err)
	}
	doneDir := filepath.Join(root, StateDone, id)
	if !fileExists(filepath.Join(doneDir, "tmp", "scratch")) {
		t.Fatal("state failure must retain tmp for diagnosis and retry")
	}
	if err := os.RemoveAll(filepath.Join(doneDir, "state.md")); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderMove(root, []string{id}, StateDone, "done"); code != 0 || err != nil {
		t.Fatalf("retry done after clearing state obstruction: code=%d err=%v", code, err)
	}
	if pathExists(filepath.Join(doneDir, "tmp")) {
		t.Fatal("successful retry did not remove tmp")
	}
	state := readFileString(filepath.Join(doneDir, "state.md"))
	if !strings.Contains(state, "**Status:** complete") || !strings.Contains(state, "**Next action:** none") {
		t.Errorf("successful retry did not create final state:\n%s", state)
	}
}

// MoveTaskDir reports an actionable error, not a raw ENOENT, when the task's source folder
// vanished under it — a concurrent move to a different state won the race.
func TestMoveTaskDirSourceVanished(t *testing.T) {
	root := t.TempDir()
	ti := Item{ID: "2026-01-01-x", State: StateTodo, Dir: filepath.Join(root, StateTodo, "2026-01-01-x")}
	err := MoveTaskDir(root, ti, StateInProgress) // source never created → vanished
	if err == nil || !strings.Contains(err.Error(), "changed state under us") {
		t.Errorf("moveTaskDir with a vanished source = %v, want an actionable 'changed state' error", err)
	}
}

// The loser of two moves of one task is told that the other won, also when both moved it to the same
// state: there is one folder, so it is no duplicate to resolve. The loop reads the queue again on it.
func TestMoveTaskDirLosesARaceToTheSameState(t *testing.T) {
	const id = "2026-01-01-x"
	other := func(t *testing.T, root string) {
		t.Helper()
		if err := os.Rename(filepath.Join(root, StateTodo, id), filepath.Join(root, StateInProgress, id)); err != nil {
			t.Fatal(err)
		}
	}
	for _, during := range []bool{false, true} {
		root := t.TempDir()
		if err := ScaffoldStateDirs(root); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, StateTodo, id)
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# x\n")
		if during {
			beforeTaskFolderRename = func() { other(t, root) }
			t.Cleanup(func() { beforeTaskFolderRename = func() {} })
		} else {
			other(t, root)
		}
		err := MoveTaskDir(root, Item{ID: id, State: StateTodo, Dir: dir}, StateInProgress)
		if !errors.Is(err, errTaskMoved) {
			t.Errorf("during the rename %v: the losing move = %v", during, err)
		}
	}
}

// Without --yes and no TTY (the test env), a destructive rm refuses and preserves the target. The
// blast radius is stated BEFORE the question — the exact folder for one task, the archive path and
// count for --all-done — so even a refused run has already said what it would have deleted.
func TestTasksRemoveGate(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-keep", "task.md"), "# keep\n")
	// by-id (substring match): refuses, task survives, the preamble names the resolved folder.
	var code int
	var err error
	preamble := captureStderr(t, func() { code, err = tasksFolderRemove(root, []string{"keep"}) })
	if code != 2 || err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("rm without --yes = (%d, %v), want (2, a refusal pointing at --yes)", code, err)
	}
	for _, want := range []string{"Permanently delete \"keep\"", "instructions", "2026-01-01-keep"} {
		if !strings.Contains(preamble, want) {
			t.Errorf("the deletion preamble lacks %q:\n%s", want, preamble)
		}
	}
	if len(mustReadTaskTree(t, root)) != 1 {
		t.Fatal("a refused rm must not delete the task")
	}
	// --all-done: refuses; the preamble carries the blast-radius count, the done task survives.
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-02-done", "task.md"), "# done\n")
	preamble = captureStderr(t, func() { code, err = tasksFolderRemove(root, []string{"--all-done"}) })
	if code != 2 || err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("rm --all-done without --yes = (%d, %v), want (2, a refusal pointing at --yes)", code, err)
	}
	if !strings.Contains(preamble, "Delete 1 completed task") || !strings.Contains(preamble, StateDone) {
		t.Errorf("the archive preamble lacks the count or the exact archive path:\n%s", preamble)
	}
	if mustCountDone(t, root) != 1 {
		t.Error("a refused --all-done must not delete anything")
	}
}

func TestTasksRemovePurgesStaleRunRecords(t *testing.T) {
	root := t.TempDir()
	task := taskForLease(t, root, StateInProgress, "2026-01-01-cancelled")
	lease, _, err := TryTaskLease(root, task, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, task, StateDone); err != nil {
		t.Fatal(err)
	}
	done, ok := mustCurrentTask(t, root, task.ID)
	if !ok {
		t.Fatal("completed task disappeared")
	}
	if err := lease.MarkCompleted(done.Dir); err != nil {
		t.Fatal(err)
	}
	// Simulate a controller dying after durable completion but before releasing its claim.
	lease.Quiesce()
	if err := unlockLeaseFile(lease.authority); err != nil {
		t.Fatal(err)
	}
	lease.authority = nil
	windows, err := BeginReviewCompletionWindows([]string{root}, []string{task.ID})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := windows.Abandon(); err != nil {
		t.Fatal(err)
	}
	indexFile, index, err := lockCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	record := index.Windows[windowID]
	record.AllowedDoneDepartures = []string{task.ID, "keep-other-task"}
	record.BaselineMutations = []string{task.ID, "keep-other-task"}
	record.RecoveredDepartures = []string{task.ID, "keep-other-task"}
	record.WorkSubject = task.ID
	index.Windows[windowID] = record
	writeErr := writeCompletionWindowIndex(root, index)
	if unlockErr := unlockLeaseFile(indexFile); unlockErr != nil {
		writeErr = errors.Join(writeErr, unlockErr)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if err := WriteAuditReopenRecord(root, testAuditReopenRecord(task.ID, "cancelled-generation")); err != nil {
		t.Fatal(err)
	}
	if err := writeTrustedDoneDeparture(root, trustedDoneDeparture{
		Version: trustedDoneDepartureVersion, TaskID: task.ID, Nonces: []string{strings.Repeat("0", 32)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := claimTaskOwnerRecord(root, task.ID, claimOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := writeLeaseHolderRecord(root, task.ID, taskLeaseMetadata{Version: leaseMetadataVersion}); err != nil {
		t.Fatal(err)
	}

	if code, err := tasksFolderRemove(root, []string{task.ID, "--yes"}); code != 0 || err != nil {
		t.Fatalf("rm cancelled task = (%d, %v), want (0, nil)", code, err)
	}
	if _, ok := mustCurrentTask(t, root, task.ID); ok {
		t.Fatal("removed task survived in a lifecycle state")
	}
	index, err = ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	record = index.Windows[windowID]
	if _, ok := record.Baseline[task.ID]; ok {
		t.Fatal("removed task survived in the stale completion-window baseline")
	}
	if len(record.AllowedDoneDepartures) != 1 || record.AllowedDoneDepartures[0] != "keep-other-task" ||
		len(record.BaselineMutations) != 1 || record.BaselineMutations[0] != "keep-other-task" ||
		len(record.RecoveredDepartures) != 1 || record.RecoveredDepartures[0] != "keep-other-task" ||
		len(record.ReviewSubjects) != 0 || !record.ReviewSubjectScoped || record.WorkSubject != "" {
		t.Fatalf("removed task survived in completion-window policy fields: %#v", record)
	}
	authority, err := OpenLeaseAuthority(root, task.ID, false)
	if err != nil {
		t.Fatalf("removed task lost its persistent authority inode: %v", err)
	}
	lockErr := syscall.Flock(int(authority.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	info, statErr := authority.Stat()
	closeErr := unlockLeaseFile(authority)
	var size int64 = -1
	if info != nil {
		size = info.Size()
	}
	if lockErr != nil || statErr != nil || closeErr != nil || size != 0 {
		t.Fatalf(
			"removed task authority = size %d, lock %v, stat %v, close %v; want empty unlocked persistent inode",
			size, lockErr, statErr, closeErr,
		)
	}
	if leaseAuthorityMetadataExists(root, task.ID) {
		t.Fatal("removed task retained stale controller metadata")
	}
	if _, ok := readLeaseMetadataRecord(root, task.ID, ".holder.json"); ok {
		t.Fatal("removed task retained its last-holder record")
	}
	if auditReopenRecordExists(root, task.ID) {
		t.Fatal("removed task retained stale audit-reopen authority")
	}
	if _, owned, err := ReadTaskOwnerRecord(root, task.ID); err != nil || owned {
		t.Fatalf("removed task retained its owner record: owned=%v err=%v", owned, err)
	}
	if _, ok, err := readTrustedDoneDeparture(root, task.ID); err != nil || ok {
		t.Fatalf("removed task trusted departure = ok %v, err %v; want absent", ok, err)
	}
	concurrent := taskForLease(t, root, StateInProgress, "2026-01-02-concurrent")
	concurrentLease, _, err := TryTaskLease(root, concurrent, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, concurrent, StateDone); err != nil {
		t.Fatal(err)
	}
	concurrentDone, ok := mustCurrentTask(t, root, concurrent.ID)
	if !ok {
		t.Fatal("concurrently completed task disappeared")
	}
	if err := concurrentLease.MarkCompleted(concurrentDone.Dir); err != nil {
		t.Fatal(err)
	}
	if err := concurrentLease.Release(); err != nil {
		t.Fatal(err)
	}
	recovered, err := ReconcileCompletionWindowsWithActivity([]string{root})
	if err != nil {
		t.Fatalf("restart reconciliation after subject deletion: %v", err)
	}
	if !slices.Equal(recovered, []string{concurrent.ID}) {
		t.Fatalf("restart recovered concurrent completions %v, want [%s]", recovered, concurrent.ID)
	}
}

func TestTasksRemoveRefusesLiveLeaseBeforePurging(t *testing.T) {
	root := t.TempDir()
	task := taskForLease(t, root, StateInProgress, "2026-01-01-live")
	lease, _, err := TryTaskLease(root, task, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, task, StateDone); err != nil {
		t.Fatal(err)
	}
	done, ok := mustCurrentTask(t, root, task.ID)
	if !ok {
		t.Fatal("completed live task disappeared")
	}
	if err := lease.MarkCompleted(done.Dir); err != nil {
		t.Fatal(err)
	}
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := windows.Abandon(); err != nil {
		t.Fatal(err)
	}

	if code, err := tasksFolderRemove(root, []string{task.ID, "--yes"}); code != -1 || err == nil ||
		!strings.Contains(err.Error(), "still leased by a live controller") {
		t.Fatalf("rm live task = (%d, %v), want refusal", code, err)
	}
	if _, ok := mustCurrentTask(t, root, task.ID); !ok {
		t.Fatal("refused rm deleted the live task")
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.Windows[windowID].Baseline[task.ID]; !ok {
		t.Fatal("refused rm partially purged the completion-window baseline")
	}
	if !leaseAuthorityMetadataExists(root, task.ID) {
		t.Fatal("refused rm removed the active controller's metadata")
	}

	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderRemove(root, []string{task.ID, "--yes"}); code != 0 || err != nil {
		t.Fatalf("rm after lease release = (%d, %v), want success", code, err)
	}
}

// Pruning the archive reads the whole queue a fixed number of times, not once or twice per archived
// task: a 1,500-task archive made the old per-task lookups quadratic.
func TestTasksFolderRemoveAllDoneReadsTheQueueAFixedNumberOfTimes(t *testing.T) {
	reads := func(n int) int64 {
		root := t.TempDir()
		for i := range n {
			writeTaskFile(t, filepath.Join(root, StateDone, fmt.Sprintf("2026-01-01-done-%02d", i), "task.md"), "# Done\n")
		}
		writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-02-open", "task.md"), "# Open\n")
		before := taskTreeReads.Load()
		if code, err := tasksFolderRemove(root, []string{"--all-done", "--yes"}); code != 0 || err != nil {
			t.Fatalf("rm --all-done over %d tasks = (%d, %v)", n, code, err)
		}
		if items := mustReadTaskTree(t, root); len(items) != 1 || items[0].State != StateTodo {
			t.Fatalf("after rm --all-done over %d tasks, left %+v; want only the open task", n, items)
		}
		return taskTreeReads.Load() - before
	}
	if small, large := reads(3), reads(30); small != large {
		t.Fatalf("whole-queue reads: %d for 3 archived tasks, %d for 30; want the same count", small, large)
	}
}

// CurrentTask reads one task's folders yet keeps the whole read's refusals: an id in two states, a
// linked queue or state folder, and a linked task folder. A missing id is plainly not found.
func TestCurrentTaskLooksUpOneTaskWithTheWholeReadsRefusals(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-a", "task.md"), "# A\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-02-b", "task.md"), "# B\n- [x] one\n")
	before := taskTreeReads.Load()
	item, ok, err := CurrentTask(root, "2026-01-02-b")
	if err != nil || !ok || item.State != StateDone || item.Title != "B" || len(item.Subtasks) != 1 {
		t.Fatalf("CurrentTask = %+v, %v, %v; want the done task B", item, ok, err)
	}
	if reads := taskTreeReads.Load() - before; reads != 0 {
		t.Fatalf("CurrentTask read the whole queue %d times", reads)
	}
	for _, id := range []string{"2026-01-09-missing", "", ".", "..", "../" + filepath.Base(root), StateTodo + "/2026-01-01-a"} {
		if _, ok, err := CurrentTask(root, id); ok || err != nil {
			t.Errorf("CurrentTask(%q) = %v, %v; want not found", id, ok, err)
		}
	}
	if _, ok, err := CurrentTask(filepath.Join(root, "absent"), "2026-01-01-a"); ok || err != nil {
		t.Errorf("CurrentTask on a missing queue = %v, %v; want not found", ok, err)
	}

	writeTaskFile(t, filepath.Join(root, StateInProgress, "2026-01-02-b", "task.md"), "# B\n")
	if _, _, err := CurrentTask(root, "2026-01-02-b"); err == nil || !strings.Contains(err.Error(), "multiple lifecycle states") {
		t.Fatalf("duplicate id error = %v", err)
	}

	elsewhere := t.TempDir()
	writeTaskFile(t, filepath.Join(elsewhere, "2026-01-03-c", "task.md"), "# C\n")
	if err := os.Symlink(filepath.Join(elsewhere, "2026-01-03-c"), filepath.Join(root, StateTodo, "2026-01-03-c")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CurrentTask(root, "2026-01-03-c"); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("linked task folder error = %v", err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(root, StateBlocked)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CurrentTask(root, "2026-01-01-a"); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("linked state folder error = %v", err)
	}
	linked := filepath.Join(t.TempDir(), "tasks")
	if err := os.Symlink(root, linked); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CurrentTask(linked, "2026-01-01-a"); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("linked queue error = %v", err)
	}
}

// A command that names one task by its exact ID reads only that task's folders, in one queue and
// across several: with 2,300 archived tasks each such command read them all first. A slug still
// takes the whole read, which ranks it, and an ID in two states is still refused.
func TestOneTaskCommandsByExactIDReadNoWholeQueue(t *testing.T) {
	repo := t.TempDir()
	queue, other := filepath.Join(repo, "a"), filepath.Join(repo, "b")
	for i := range 20 {
		writeTaskFile(t, filepath.Join(queue, StateDone, fmt.Sprintf("2026-01-01-archived-%02d", i), "task.md"), "# Archived\n- [x] one\n")
	}
	writeTaskFile(t, filepath.Join(other, StateTodo, "2026-01-01-elsewhere", "task.md"), "# Elsewhere\n")
	id := "2026-01-02-open"
	writeTaskFile(t, filepath.Join(queue, StateTodo, id, "task.md"), "# Open\n")
	for _, args := range [][]string{
		{"path", id},
		{"claim", id},
		{"release", id},
		{"claim", id},
		{"block", id, "--question", "Which one?", "--why", "It needs a person.", "--option", "A", "--option", "B", "--recommendation", "A"},
		{"unblock", id, "Use A."},
	} {
		before := taskTreeReads.Load()
		if code, err := CmdTasksFolder("", queue, args); code != 0 || err != nil {
			t.Fatalf("coop tasks %s = (%d, %v)", strings.Join(args, " "), code, err)
		}
		if reads := taskTreeReads.Load() - before; reads != 0 {
			t.Errorf("coop tasks %s read the whole queue %d times; want none", args[0], reads)
		}
	}
	before := taskTreeReads.Load()
	if rel, err := queueOfTask(repo, []string{"a", "b"}, id); err != nil || rel != "a" {
		t.Errorf("queueOfTask(%s) = %q, %v; want a", id, rel, err)
	}
	if reads := taskTreeReads.Load() - before; reads != 0 {
		t.Errorf("the lookup across queues read a whole queue %d times; want none", reads)
	}

	before = taskTreeReads.Load()
	if got, err := FindTask(queue, "open"); err != nil || got.ID != id {
		t.Errorf("FindTask(open) = %q, %v; want %s", got.ID, err, id)
	}
	if reads := taskTreeReads.Load() - before; reads != 1 {
		t.Errorf("a slug read the whole queue %d times; want once", reads)
	}
	writeTaskFile(t, filepath.Join(queue, StateDone, id, "task.md"), "# Open\n")
	if _, err := FindTask(queue, id); err == nil || !strings.Contains(err.Error(), "multiple lifecycle states") {
		t.Errorf("an ID in two states = %v; want it refused", err)
	}
}

// FindTaskByID adds ReadTaskTreeBelow's check to CurrentTask: a folder between the workspace and
// the queue that a box swapped for a link is refused, so the lookup cannot reach another project.
func TestFindTaskByIDRefusesALinkAboveTheQueue(t *testing.T) {
	top := t.TempDir()
	root := filepath.Join(top, ".agent", "tasks")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-a", "task.md"), "# A\n")
	before := taskTreeReads.Load()
	if item, ok, err := FindTaskByID(top, root, "2026-01-01-a"); err != nil || !ok || item.Title != "A" {
		t.Fatalf("FindTaskByID = %+v, %v, %v; want task A", item, ok, err)
	}
	if reads := taskTreeReads.Load() - before; reads != 0 {
		t.Fatalf("FindTaskByID read the whole queue %d times", reads)
	}
	elsewhere := filepath.Join(t.TempDir(), ".agent")
	writeTaskFile(t, filepath.Join(elsewhere, "tasks", StateTodo, "2026-01-01-a", "task.md"), "# Theirs\n")
	if err := os.Rename(filepath.Join(top, ".agent"), filepath.Join(top, ".agent.kept")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(top, ".agent")); err != nil {
		t.Fatal(err)
	}
	if item, ok, err := FindTaskByID(top, root, "2026-01-01-a"); err == nil || ok {
		t.Fatalf("FindTaskByID through a linked .agent = %+v, %v, %v; want a refusal", item, ok, err)
	}
}

func TestTasksFolderRemoveAllDone(t *testing.T) {
	root := t.TempDir()
	// two done tasks, one todo and one in_progress that must SURVIVE --all-done
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-01-a", "task.md"), "# a\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-02-b", "task.md"), "# b\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-03-c", "task.md"), "# c\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, "2026-01-04-d", "task.md"), "# d\n")
	windows, err := BeginCompletionWindows([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	windowID := windows.windows[0].id
	if err := windows.Abandon(); err != nil {
		t.Fatal(err)
	}

	if code, err := tasksFolderRemove(root, []string{"--all-done", "--yes"}); code != 0 || err != nil {
		t.Fatalf("rm --all-done: code=%d err=%v", code, err)
	}
	items := mustReadTaskTree(t, root)
	if len(items) != 2 {
		t.Fatalf("after --all-done, want 2 tasks left (todo+in_progress), got %d", len(items))
	}
	for _, it := range items {
		if it.State == StateDone {
			t.Errorf("a done task survived --all-done: %s", it.ID)
		}
	}
	index, err := ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(index.Windows[windowID].Baseline); got != 0 {
		t.Fatalf("rm --all-done retained %d archived task(s) in the stale completion-window baseline", got)
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("restart reconciliation after rm --all-done: %v", err)
	}
	// A second run is a clean no-op (nothing done left), not an error.
	if code, err := tasksFolderRemove(root, []string{"--all-done"}); code != 0 || err != nil {
		t.Errorf("rm --all-done with no done tasks should be a no-op, got (%d, %v)", code, err)
	}
	// Bare `rm` (no id, no flag) is a usage error.
	if code, _ := tasksFolderRemove(root, nil); code != 2 {
		t.Errorf("rm with no args should be a usage error (2), got %d", code)
	}
}

func TestTasksFolderRemoveAllDoneStopsAtLiveLease(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-01-a", "task.md"), "# a\n")
	busy := taskForLease(t, root, StateInProgress, "2026-01-02-b")
	lease, _, err := TryTaskLease(root, busy, testLeaseOwner())
	if err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, busy, StateDone); err != nil {
		t.Fatal(err)
	}
	done, ok := mustCurrentTask(t, root, busy.ID)
	if !ok {
		t.Fatal("busy completed task disappeared")
	}
	if err := lease.MarkCompleted(done.Dir); err != nil {
		t.Fatal(err)
	}

	code, err := tasksFolderRemove(root, []string{"--all-done", "--yes"})
	if code != -1 || err == nil {
		t.Fatalf("rm --all-done with a later live lease = (%d, %v), want failure", code, err)
	}
	for _, want := range []string{
		busy.ID,
		"deleted 1 completed task, then stopped",
		"coop tasks rm --all-done --yes",
		"still leased by a live controller",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("bulk failure missing %q:\n%s", want, err)
		}
	}
	if _, ok := mustCurrentTask(t, root, "2026-01-01-a"); ok {
		t.Fatal("bulk failure restored an earlier successfully removed task")
	}
	if current, ok := mustCurrentTask(t, root, busy.ID); !ok || current.State != StateDone {
		t.Fatal("bulk failure removed or moved the busy task")
	}

	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderRemove(root, []string{"--all-done", "--yes"}); code != 0 || err != nil {
		t.Fatalf("bulk retry after lease release = (%d, %v), want success", code, err)
	}
	if _, ok := mustCurrentTask(t, root, busy.ID); ok {
		t.Fatal("bulk retry left the released task")
	}
}

func TestCmdTasksFolderDispatch(t *testing.T) {
	root := t.TempDir()
	// no sub-command (empty rest) must not panic and should list cleanly
	if code, err := CmdTasksFolder(root, root, nil); code != 0 || err != nil {
		t.Fatalf("cmdTasksFolder(nil): code=%d err=%v", code, err)
	}
	if code, err := CmdTasksFolder(root, root, []string{}); code != 0 || err != nil {
		t.Fatalf("cmdTasksFolder([]): code=%d err=%v", code, err)
	}
	// add then list through the dispatcher
	if code, err := CmdTasksFolder(root, root, []string{"add", "Hello world"}); code != 0 || err != nil {
		t.Fatalf("add via dispatch: code=%d err=%v", code, err)
	}
	if code, err := CmdTasksFolder(root, root, []string{"ls"}); code != 0 || err != nil {
		t.Fatalf("ls via dispatch: code=%d err=%v", code, err)
	}
	if code, _ := CmdTasksFolder(root, root, []string{"bogus"}); code != 2 {
		t.Errorf("unknown sub should return code 2, got %d", code)
	}
}

// The tasks unknown-subcommand suggester and isTasksSubcommand share one source (TasksVerbs), so the
// flagship `watch` is suggestable and every canonical verb is recognized — no drift between the two.
func TestTasksVerbsIncludeWatch(t *testing.T) {
	// a mistype of watch suggests it — only possible if watch is in the derived candidate list.
	if err := unknownSubcommandErr("tasks", "watxh", TasksVerbs); !strings.Contains(err.Error(), "watch") {
		t.Errorf("expected a watch suggestion, got: %v", err)
	}
	for _, s := range []string{"watch", "ls", "rm", "decisions"} {
		if !isTasksSubcommand(s) {
			t.Errorf("isTasksSubcommand(%q) = false, want true", s)
		}
	}
	if isTasksSubcommand("bogus") {
		t.Error("isTasksSubcommand(bogus) = true, want false")
	}
}

func TestTasksFolderLint(t *testing.T) {
	// findings: blocked-without-decision, todo-with-decision, status field, missing acceptance
	root := t.TempDir()
	if err := ScaffoldStateDirs(root); err != nil { // isolate the content findings from the missing-state-dir check
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(root, StateBlocked, "b1", "task.md"), "---\ntitle: B\n---\n# B\n**Acceptance criteria:** x\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "t1", "task.md"), "---\ntitle: T\nstatus: todo\n---\n# T\nno accept here\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "t2", "task.md"), "# T2\n**Acceptance criteria:** ok\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "t2", "decision.md"), "# Decision: ?\n")
	if code, err := tasksFolderLint(root); err != nil || code != 1 {
		t.Fatalf("lint with findings: code=%d err=%v (want 1)", code, err)
	}

	// clean tree — a complete task carries all three sections (Context / Acceptance criteria / Approach).
	clean := t.TempDir()
	if err := ScaffoldStateDirs(clean); err != nil { // a real queue has all four state dirs (lint flags a tree missing any)
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(clean, StateTodo, "ok", "task.md"), "---\ntitle: OK\n---\n# OK\n**Context:** why\n**Acceptance criteria:** the gate is green\n**Approach:** do it\n")
	writeTaskFile(t, filepath.Join(clean, StateBlocked, "bk", "task.md"), "---\ntitle: BK\n---\n# BK\n**Context:** c\n**Acceptance criteria:** y\n**Approach:** a\n")
	writeTaskFile(t, filepath.Join(clean, StateBlocked, "bk", "decision.md"), "# Decision: which?\n**Recommendation:** A\n")
	if code, err := tasksFolderLint(clean); err != nil || code != 0 {
		t.Fatalf("clean lint: code=%d err=%v (want 0)", code, err)
	}
}

// lint names a task that still holds the template's placeholders and a task.md with no frontmatter.
// A placeholder is a section or subtask that is wholly one <…>, so text that merely uses angle
// brackets is never one.
func TestTasksFolderLintReportsUnfilledTasksAndMissingFrontmatter(t *testing.T) {
	root := t.TempDir()
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderAdd(root, []string{"Fix login retries"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-02-bare", "task.md"),
		"# Bare\n\n**Context:** c\n\n**Acceptance criteria:** a\n\n**Approach:** p\n\n## Subtasks\n\n- [ ] do it\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-03-markup", "task.md"),
		"---\nid: 2026-01-03-markup\ntitle: Markup\n---\n\n# Markup\n\n**Context:** The <div> wrapper eats <Enter>.\n\n"+
			"**Acceptance criteria:** <Button> renders\n\n**Approach:**\n\n<a href=\"/x\">the link</a> keeps its target.\n\n"+
			"## Subtasks\n\n- [ ] <Button> renders <Icon>\n")
	var code int
	out := captureStdout(t, func() {
		_ = captureStderr(t, func() { code, _ = tasksFolderLint(root) })
	})
	if code != 1 {
		t.Fatalf("lint = %d, want 1:\n%s", code, out)
	}
	stub := ""
	for _, item := range mustReadTaskTree(t, root) {
		if strings.HasSuffix(item.ID, "-fix-login-retries") {
			stub = item.ID
		}
	}
	for _, want := range []string{
		stub + ": not filled in yet: Context, Acceptance criteria, Approach, and a subtask",
		"2026-01-02-bare: task.md has no frontmatter",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lint lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "markup") || strings.Count(out, "\n") != 2 {
		t.Errorf("lint flagged text that only uses angle brackets, or more than the two findings:\n%s", out)
	}
}

// A queue missing any state dir is a corruption trap: the in-box "move a folder between states"
// protocol would rename a task into the nonexistent dir (see ScaffoldStateDirs). lint flags it (exit
// 1); scaffolding the four makes it clean.
func TestTasksFolderLintFlagsMissingStateDir(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "t1", "task.md"),
		"---\ntitle: T\n---\n# T\n**Context:** c\n**Acceptance criteria:** the gate is green\n**Approach:** a\n")
	// only 00_todo exists (a hand-made tree) — the other three are missing.
	if code, err := tasksFolderLint(root); err != nil || code != 1 {
		t.Fatalf("lint of a queue missing state dirs: code=%d err=%v (want 1)", code, err)
	}
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderLint(root); code != 0 || err != nil {
		t.Errorf("after scaffolding all four state dirs, lint should be clean: code=%d err=%v", code, err)
	}
}

// A folder with no task.md is no task, so nothing lists it: evidence a shell saved into an
// unmatched glob stays invisible. Lint names each one by its path, in the state folders and the
// backlog alike, and leaves dot-named scratch such as Coop's own staging folders alone.
func TestTasksFolderLintNamesFoldersWithNoTaskMD(t *testing.T) {
	root := t.TempDir()
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(root, StateTodo, "ok", "task.md"), "---\ntitle: OK\n---\n# OK\n**Context:** why\n**Acceptance criteria:** the gate is green\n**Approach:** do it\n")
	writeTaskFile(t, filepath.Join(root, StateTodo, ".controller-task-1", "log.md"), "staging\n")
	strays := []string{
		filepath.Join(StateInProgress, "*ignore-local-editor*"),
		filepath.Join(StateBacklog, "*separate"),
	}
	for _, stray := range strays {
		writeTaskFile(t, filepath.Join(root, stray, "artifacts", "gate-tooling.log"), "gate output\n")
	}
	var code int
	out := captureStdout(t, func() { _ = captureStderr(t, func() { code, _ = tasksFolderLint(root) }) })
	if code != 1 {
		t.Fatalf("lint with stray folders = %d, want 1:\n%s", code, out)
	}
	for _, stray := range strays {
		if want := filepath.ToSlash(stray) + ": is a folder with no task.md"; !strings.Contains(out, want) {
			t.Errorf("lint lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, ".controller-task") || strings.Count(out, "\n") != len(strays) {
		t.Errorf("lint should name exactly the two strays:\n%s", out)
	}

	for _, stray := range strays {
		if err := os.RemoveAll(filepath.Join(root, stray)); err != nil {
			t.Fatal(err)
		}
	}
	if code, err := tasksFolderLint(root); code != 0 || err != nil {
		t.Errorf("lint of the clean queue = (%d, %v), want 0", code, err)
	}
}

func TestTasksFolderLintRejectsDuplicateIDs(t *testing.T) {
	root := t.TempDir()
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	task := "---\ntitle: D\n---\n# D\n**Context:** c\n**Acceptance criteria:** the gate is green\n**Approach:** a\n"
	writeTaskFile(t, filepath.Join(root, StateTodo, "dup", "task.md"), task)
	writeTaskFile(t, filepath.Join(root, StateDone, "dup", "task.md"), task)
	if _, err := ReadTaskTree(root); err == nil || !strings.Contains(err.Error(), "multiple lifecycle states") {
		t.Fatalf("duplicated id read error = %v", err)
	}
	if code, err := tasksFolderLint(root); err == nil || code == 0 || !strings.Contains(err.Error(), "multiple lifecycle states") {
		t.Fatalf("lint of a duplicated id: code=%d err=%v", code, err)
	}
	if err := os.RemoveAll(filepath.Join(root, StateDone, "dup")); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderLint(root); code != 0 || err != nil {
		t.Errorf("after removing the stale copy, lint should be clean: code=%d err=%v", code, err)
	}
}

// `coop tasks add` seeds self-documenting task.md + log.md + state.md (but not decision.md,
// which would make a todo task lint-dirty). lint names the fresh scaffold as not filled in yet, and
// nothing else.
func TestTasksFolderAddSeedsSelfDocumentingFiles(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"make egress fail closed"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	items := mustReadTaskTree(t, root)
	if len(items) != 1 {
		t.Fatalf("want 1 task, got %d", len(items))
	}
	dir := filepath.Join(root, StateTodo, items[0].ID)

	for _, f := range []string{"task.md", "log.md", "state.md"} {
		if !fileExists(filepath.Join(dir, f)) {
			t.Errorf("add should seed %s", f)
		}
		if body := readFileString(filepath.Join(dir, f)); !strings.Contains(body, "<!--") {
			t.Errorf("%s should open with an explanatory header comment", f)
		}
	}
	if fileExists(filepath.Join(dir, "decision.md")) {
		t.Error("add must NOT seed decision.md — a todo task carrying one is a lint error")
	}
	// All sections are present, no decision sits in todo and there is no status field: the one
	// finding is the placeholders left to fill in.
	var code int
	out := captureStdout(t, func() { _ = captureStderr(t, func() { code, _ = tasksFolderLint(root) }) })
	if code != 1 || strings.Count(out, "\n") != 1 || !strings.Contains(out, "not filled in yet") {
		t.Errorf("lint of a freshly-added task = %d:\n%s\nwant only its not-filled-in finding", code, out)
	}
}

// The README-less fallback has every required section, each still its placeholder until filled in.
func TestTaskTemplateFallbackShape(t *testing.T) {
	template, err := parseTaskTemplate(fallbackTaskTemplate)
	if err != nil {
		t.Fatal(err)
	}
	body, err := template.render("2026-01-01-task", "Task", "2026-01-01T00:00:00Z", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if issues := taskShapeIssues(body); len(issues) != 0 {
		t.Errorf("scaffold has all sections present, want no issues, got %v", issues)
	}
	if parts := ui.List(unfilledParts(body), "and"); parts != "Context, Acceptance criteria, Approach, and a subtask" {
		t.Errorf("unfilled parts of the fallback scaffold = %q", parts)
	}
	filled, err := template.render("2026-01-01-task", "Task", "2026-01-01T00:00:00Z",
		map[string]string{"Context": "c", "Acceptance criteria": "a", "Approach": "p"}, []string{"step"})
	if err != nil {
		t.Fatal(err)
	}
	if parts := unfilledParts(filled); len(parts) != 0 {
		t.Errorf("a filled task still reads as unfilled: %v", parts)
	}
	if issues := taskShapeIssues("# t\n**Acceptance criteria:** x\n"); len(issues) != 2 { // missing Context + Approach
		t.Errorf("body missing Context+Approach should yield 2 issues, got %v", issues)
	}
}

// `coop tasks add` with structured flags creates a FILLED, lint-clean task in one call; partial flags
// are all-or-nothing (no folder created); with no flags it's the placeholder scaffold.
func TestTasksFolderAddStructuredFlags(t *testing.T) {
	root := t.TempDir()
	code, err := tasksFolderAdd(root, []string{"wire", "auth",
		"--context", "the login retries loop",
		"--acceptance", "gate green + a retry test",
		"--approach", "cap attempts at 3",
		"--subtask", "add the cap", "--subtask", "test the failure path"}, StateTodo, "tasks add")
	if code != 0 || err != nil {
		t.Fatalf("structured add: code=%d err=%v", code, err)
	}
	items := mustReadTaskTree(t, root)
	if len(items) != 1 {
		t.Fatalf("want 1 task, got %d", len(items))
	}
	body := readFileString(filepath.Join(items[0].Dir, "task.md"))
	for _, want := range []string{
		"# wire auth", "**Context:** the login retries loop",
		"**Acceptance criteria:** gate green + a retry test", "**Approach:** cap attempts at 3",
		"- [ ] add the cap", "- [ ] test the failure path",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("structured body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<the problem") {
		t.Errorf("a fully-flagged task should carry no placeholders:\n%s", body)
	}
	if code, err := tasksFolderLint(root); code != 0 || err != nil {
		t.Errorf("structured task should be lint-clean, got code=%d err=%v", code, err)
	}
	// Partial flags → refused (exit 2), and NOTHING created.
	root2 := t.TempDir()
	if code, _ := tasksFolderAdd(root2, []string{"half", "--context", "only this"}, StateTodo, "tasks add"); code != 2 {
		t.Errorf("partial structured flags should be a usage error (2), got %d", code)
	}
	if len(mustReadTaskTree(t, root2)) != 0 {
		t.Error("a refused structured add must not create a task folder")
	}
}

// task.md's header is the fill-me INSTRUCTION, so it belongs only on the scaffold: a task added
// filled from the content flags has no <…> left to replace, and the header would be the first thing
// a fresh agent reads telling it to redo finished work. The title-only path still needs it.
func TestTasksFolderAddHeaderOnlyOnTheScaffold(t *testing.T) {
	add := func(t *testing.T, args ...string) (Item, string) {
		t.Helper()
		root := t.TempDir()
		if code, err := tasksFolderAdd(root, args, StateTodo, "tasks add"); code != 0 || err != nil {
			t.Fatalf("add %v: code=%d err=%v", args, code, err)
		}
		items := mustReadTaskTree(t, root)
		if len(items) != 1 {
			t.Fatalf("want 1 task, got %d", len(items))
		}
		return items[0], readFileString(filepath.Join(items[0].Dir, "task.md"))
	}

	filled, body := add(t, "wire auth",
		"--context", "the login retries loop", "--acceptance", "gate green + a retry test",
		"--approach", "cap attempts at 3", "--subtask", "add the cap")
	// HasPrefix("---"), not just "no FIRST, BEFORE ANY CODE": a REWORDED header is still a header.
	if !strings.HasPrefix(body, "---\nid: ") {
		t.Errorf("a filled task.md must open straight at the frontmatter, got:\n%s", body)
	}
	// The header is what frontmatterLines skips over — without it the frontmatter must still parse.
	if filled.Title != "wire auth" {
		t.Errorf("title = %q, want %q — frontmatter regressed without the leading comment", filled.Title, "wire auth")
	}
	// log.md/state.md are format reminders, not orders to fill anything: they keep their headers.
	for _, name := range []string{"log.md", "state.md"} {
		if seeded := readFileString(filepath.Join(filled.Dir, name)); !strings.HasPrefix(seeded, "<!--") {
			t.Errorf("%s should keep its explanatory header:\n%s", name, seeded)
		}
	}

	_, scaffold := add(t, "wire auth")
	if !strings.Contains(scaffold, "Describe the work before changing code.") || !strings.Contains(scaffold, "coop tasks block ") {
		t.Errorf("the title-only scaffold still needs the full fill-me header, got:\n%s", scaffold)
	}
}

// A REPEATED section flag must accumulate, not silently last-wins, or a paste with several
// --acceptance clauses would lose all but the last.
func TestTasksFolderAddRepeatedSectionFlag(t *testing.T) {
	root := t.TempDir()
	code, err := tasksFolderAdd(root, []string{"harden", "the", "endpoint",
		"--context", "the MCP surface needs certifying",
		"--acceptance", "OAuth is fail-closed: token must carry mcp scope",
		"--acceptance", "Streamable HTTP method/header/origin validated",
		"--acceptance", "risk-tier mapping explicit and tested",
		"--approach", "start with failing tests",
		"--subtask", "oauth tests"}, StateTodo, "tasks add")
	if code != 0 || err != nil {
		t.Fatalf("repeated-flag add: code=%d err=%v", code, err)
	}
	body := readFileString(filepath.Join(mustReadTaskTree(t, root)[0].Dir, "task.md"))
	// ALL three acceptance clauses survive (not just the last), under the one heading.
	for _, want := range []string{
		"OAuth is fail-closed: token must carry mcp scope",
		"Streamable HTTP method/header/origin validated",
		"risk-tier mapping explicit and tested",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("repeated --acceptance dropped a clause %q:\n%s", want, body)
		}
	}
	// They accumulate under a SINGLE Acceptance heading (not one heading per flag).
	if n := strings.Count(body, "**Acceptance criteria:**"); n != 1 {
		t.Errorf("want one Acceptance heading, got %d", n)
	}
}

// `coop tasks block` writes a decision.md that's self-documenting and easy for a human to
// answer: the structured sections, the human's reply line, and the exact unblock command.
func TestValidateArgs(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		flags   []string
		maxPos  int
		wantErr bool
	}{
		{"id positional", []string{"my-task"}, nil, 1, false},
		{"allowed flag, no positional", []string{"--all"}, []string{"--all"}, 0, false},
		{"unknown flag", []string{"--bogus"}, []string{"--all"}, 0, true},
		{"flag where none allowed", []string{"--all"}, nil, 1, true},
		{"too many positionals", []string{"a", "b"}, nil, 1, true},
		{"allowed flag counts as 0 positionals", []string{"--all-done"}, []string{"--all-done"}, 1, false},
		{"nothing", nil, []string{"--all"}, 0, false},
	}
	for _, tc := range cases {
		spec := taskArgSpec{tc.flags, tc.maxPos, "coop tasks x"}
		if err := validateArgs("tasks x", tc.args, spec); (err != nil) != tc.wantErr {
			t.Errorf("%s: validateArgs err=%v, wantErr=%v", tc.name, err, tc.wantErr)
		}
	}
}

// The subtask count is spelled out on the task's own marker line, so it needs no legend below the
// listing; a task with no subtasks says nothing about them.
func TestTasksFolderListSubtaskLegend(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-a", "task.md"), "# A\n\n## Subtasks\n- [ ] one\n- [x] two\n")
	out := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	if !strings.Contains(out, "1/2 subtasks") {
		t.Errorf("expected the subtask count:\n%s", out)
	}
	if strings.Contains(out, "= subtasks") {
		t.Errorf("a spelled-out count needs no legend:\n%s", out)
	}
	// A task WITHOUT subtasks → no count at all, so the common listing stays uncluttered.
	bare := t.TempDir()
	writeTaskFile(t, filepath.Join(bare, StateTodo, "2026-01-01-b", "task.md"), "# B\n\nno checkboxes here\n")
	out2 := captureStdout(t, func() { _, _ = tasksFolderList(bare, false) })
	if strings.Contains(out2, "subtasks") {
		t.Errorf("a subtask-free listing must not mention subtasks:\n%s", out2)
	}
}

// `coop tasks ls` tags an in-progress row with who claimed it (tag-exceptions-not-every-row: only
// the exceptional row). A task nobody has claimed and nobody is holding is the ORDINARY in-progress
// row, so it carries no marker at all — "unleased" was a word for a non-event.
func TestTasksFolderListShowsOwner(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateInProgress, "2026-01-01-unowned", "task.md"), "# Unowned\n")
	unowned := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	if strings.Contains(unowned, "unleased") || strings.Contains(unowned, "Reserved by") {
		t.Errorf("an in-progress task with no lease and no claim should say nothing about either:\n%s", unowned)
	}
	if strings.Contains(unowned, "claimed by") {
		t.Errorf("an unclaimed task must not show a claimed-by tag:\n%s", unowned)
	}

	if code, err := tasksFolderMove(root, []string{"2026-01-01-unowned"}, StateInProgress, "claim"); code != 0 || err != nil {
		t.Fatalf("claim: code=%d err=%v", code, err)
	}
	owned := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	rec, ok := taskOwned(t, root, "2026-01-01-unowned")
	if !ok {
		t.Fatal("expected an owner record after claim")
	}
	if !strings.Contains(owned, "claimed by "+rec.User) {
		t.Errorf("a claimed task should show \"claimed by %s\":\n%s", rec.User, owned)
	}
	if strings.Contains(owned, "unleased") {
		t.Errorf("a claimed task must not also show the lease label \"unleased\":\n%s", owned)
	}
}

func TestTasksFolderListCapsDone(t *testing.T) {
	root := t.TempDir()
	for i := 1; i <= 7; i++ {
		writeTaskFile(t, filepath.Join(root, StateDone, fmt.Sprintf("2026-01-%02d-done%d", i, i), "task.md"), fmt.Sprintf("# Done task %d\n", i))
	}
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-02-01-live", "task.md"), "# Live work\n")

	capped := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	if !strings.Contains(capped, "Showing 5 of 7 completed tasks. See all: coop tasks ls --done --all") {
		t.Errorf("default ls should cap done and say so:\n%s", capped)
	}
	if strings.Contains(capped, "Done task 1") || strings.Contains(capped, "Done task 2") { // oldest hidden
		t.Errorf("the 2 oldest done should be elided:\n%s", capped)
	}
	if !strings.Contains(capped, "Done task 7") || !strings.Contains(capped, "Live work") {
		t.Errorf("recent done + live work must still show:\n%s", capped)
	}
	all := captureStdout(t, func() { _, _ = tasksFolderList(root, true) })
	if !strings.Contains(all, "Done task 1") || strings.Contains(all, "Showing") {
		t.Errorf("--all should show every done with no elision:\n%s", all)
	}
}

// The capped done section shows the tasks finished last, not the ones created last: a task created
// long ago and finished now shows, last, and the oldest finish drops off. Ties keep id order.
func TestTasksFolderListShowsTheLastFinishedDone(t *testing.T) {
	root := t.TempDir()
	for i := 1; i <= 1300; i++ {
		writeTaskFile(t, filepath.Join(root, StateDone, fmt.Sprintf("2026-06-%04d-done", i), "task.md"), fmt.Sprintf("# Done task %d\n", i))
	}
	old := filepath.Join(root, StateInProgress, "2025-01-01-old", "task.md")
	writeTaskFile(t, old, "---\nupdated: 2025-01-01T00:00:00Z\n---\n# Started long ago\n")
	time.Sleep(20 * time.Millisecond) // past the file system's time step
	if err := os.Rename(filepath.Dir(old), filepath.Join(root, StateDone, "2025-01-01-old")); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	shown := regexp.MustCompile(`(?m)^  (Started long ago|Done task \d+)$`).FindAllStringSubmatch(out, -1)
	var titles []string
	for _, m := range shown {
		titles = append(titles, m[1])
	}
	want := []string{"Done task 1297", "Done task 1298", "Done task 1299", "Done task 1300", "Started long ago"}
	if !slices.Equal(titles, want) {
		t.Errorf("done shown = %q, want %q:\n%s", titles, want, out)
	}
	if !strings.Contains(out, "Showing 5 of 1301 completed tasks") {
		t.Errorf("the cap line lost the count:\n%s", out)
	}
	// A folder that cannot be looked at sorts first, as the oldest finish, and hides nothing else.
	if got := byCompletion([]Item{{ID: "b", Dir: filepath.Join(root, "missing")}, {ID: "a", Dir: filepath.Join(root, StateDone, "2025-01-01-old")}}); got[0].ID != "b" {
		t.Errorf("byCompletion = %v, want the unreadable folder first", got)
	}
}

// A bare listing shows the next todo tasks in claim order and says how to see the rest, so the work
// in progress above and the blocked tasks below stay on screen; --todo and --all show every one,
// and a short todo list has no cap line.
func TestTasksFolderListCapsTodo(t *testing.T) {
	root := t.TempDir()
	for i := 1; i <= 300; i++ {
		writeTaskFile(t, filepath.Join(root, StateTodo, fmt.Sprintf("2026-01-01-todo%03d", i), "task.md"), fmt.Sprintf("# Todo task %d\n", i))
	}
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-09-09-urgent", "task.md"), "---\npriority: high\n---\n# Urgent work\n")
	writeTaskFile(t, filepath.Join(root, StateInProgress, "2026-01-02-doing", "task.md"), "# Doing now\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, "2026-01-03-stuck", "task.md"), "# Stuck on a question\n")
	todoTitle := regexp.MustCompile(`(?m)^  (Urgent work|Todo task \d+)$`)
	titles := func(out string) []string {
		var got []string
		for _, m := range todoTitle.FindAllStringSubmatch(out, -1) {
			got = append(got, m[1])
		}
		return got
	}

	bare := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	want := []string{"Urgent work"}
	for i := 1; i <= 9; i++ {
		want = append(want, fmt.Sprintf("Todo task %d", i))
	}
	if got := titles(bare); !slices.Equal(got, want) {
		t.Errorf("bare ls todo = %q, want the next ten in claim order %q", got, want)
	}
	for _, line := range []string{"TODO · 301", "Showing 10 of 301 todo tasks. See all: coop tasks ls --todo", "Doing now", "Stuck on a question"} {
		if !strings.Contains(bare, line) {
			t.Errorf("bare ls lacks %q:\n%s", line, bare)
		}
	}
	for name, out := range map[string]string{
		"--todo": captureStdout(t, func() { _, _ = tasksFolderList(root, false, StateTodo) }),
		"--all":  captureStdout(t, func() { _, _ = tasksFolderList(root, true) }),
	} {
		if got := len(titles(out)); got != 301 || strings.Contains(out, "Showing") {
			t.Errorf("ls %s shows %d todo tasks, want all 301 and no cap line", name, got)
		}
	}
	// Tasks that wait come after the ready ones, as the loop claims them: twelve high-priority tasks
	// waiting for one in progress do not hide the normal one the loop takes next.
	waiting := t.TempDir()
	writeTaskFile(t, filepath.Join(waiting, StateInProgress, "2026-01-01-blocker", "task.md"), "# Blocker\n")
	for i := 1; i <= 12; i++ {
		writeTaskFile(t, filepath.Join(waiting, StateTodo, fmt.Sprintf("2026-01-01-wait%02d", i), "task.md"),
			fmt.Sprintf("---\npriority: high\nwaits_on: 2026-01-01-blocker\n---\n# Todo task %d\n", i))
	}
	writeTaskFile(t, filepath.Join(waiting, StateTodo, "2026-01-02-ready", "task.md"), "# Urgent work\n")
	if got := titles(captureStdout(t, func() { _, _ = tasksFolderList(waiting, false) })); len(got) != todoListCap || got[0] != "Urgent work" {
		t.Errorf("bare ls todo = %q, want the ready task first", got)
	}
	short := t.TempDir()
	for i := 1; i <= todoListCap; i++ {
		writeTaskFile(t, filepath.Join(short, StateTodo, fmt.Sprintf("2026-01-01-todo%03d", i), "task.md"), fmt.Sprintf("# Todo task %d\n", i))
	}
	if out := captureStdout(t, func() { _, _ = tasksFolderList(short, false) }); len(titles(out)) != todoListCap || strings.Contains(out, "Showing") {
		t.Errorf("a todo list at the cap shows every task and no cap line:\n%s", out)
	}
}

func TestFileURI(t *testing.T) {
	// Absolute path → file:// URL with unsafe characters percent-encoded (a space here).
	if got, want := fileURI("/Users/x/a b"), "file:///Users/x/a%20b"; got != want {
		t.Errorf("fileURI = %q, want %q", got, want)
	}
}

// `coop tasks ls --blocked` (and the other state flags) narrows the listing to those states, with
// a footer that echoes only what's shown; a filter matching nothing says so plainly.
func TestTasksFolderListStateFilter(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-todoA", "task.md"), "# Todo A\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, "2026-01-02-blockedB", "task.md"), "# Blocked B\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-03-doneC", "task.md"), "# Done C\n")

	blocked := captureStdout(t, func() { _, _ = tasksFolderList(root, false, StateBlocked) })
	if !strings.Contains(blocked, "Blocked B") || strings.Contains(blocked, "Todo A") || strings.Contains(blocked, "Done C") {
		t.Errorf("--blocked should show only the blocked task:\n%s", blocked)
	}
	if strings.Contains(blocked, "IN PROGRESS") { // a hidden state must not leak in as an empty section
		t.Errorf("a filtered listing must show only the selected state:\n%s", blocked)
	}

	// A union of flags shows every named state, and nothing else.
	union := captureStdout(t, func() { _, _ = tasksFolderList(root, false, StateTodo, StateDone) })
	if !strings.Contains(union, "Todo A") || !strings.Contains(union, "Done C") || strings.Contains(union, "Blocked B") {
		t.Errorf("--todo --done union wrong:\n%s", union)
	}

	// A filter that matches nothing prints a plain note instead of an empty block + summary.
	only := t.TempDir()
	writeTaskFile(t, filepath.Join(only, StateTodo, "2026-01-01-x", "task.md"), "# X\n")
	none := captureStdout(t, func() { _, _ = tasksFolderList(only, false, StateBlocked) })
	if !strings.Contains(none, "No blocked tasks.") {
		t.Errorf("an empty filter should note 'No blocked tasks.':\n%s", none)
	}

	// The flags pass validation via the real dispatch, and a typo is still rejected with a hint.
	if code, err := CmdTasksFolder(root, root, []string{"ls", "--blocked", "--todo"}); code != 0 || err != nil {
		t.Errorf("ls --blocked --todo: got (%d, %v), want (0, nil)", code, err)
	}
	if code, err := CmdTasksFolder(root, root, []string{"ls", "--blockd"}); code != 2 || err == nil {
		t.Errorf("ls --blockd (typo): got (%d, %v), want (2, err)", code, err)
	}
}

// In an umbrella project the filter threads through the multi-queue roll-up: --blocked shows the
// blocked work in every subproject's queue and hides the rest; a bad flag is rejected there too.
func TestTasksListAllStateFilter(t *testing.T) {
	repo := t.TempDir()
	writeTaskFile(t, filepath.Join(repo, "a", ".agent", "tasks", StateBlocked, "2026-01-01-ablk", "task.md"), "# A blocked\n")
	writeTaskFile(t, filepath.Join(repo, "a", ".agent", "tasks", StateTodo, "2026-01-02-atodo", "task.md"), "# A todo\n")
	writeTaskFile(t, filepath.Join(repo, "b", ".agent", "tasks", StateBlocked, "2026-01-03-bblk", "task.md"), "# B blocked\n")
	rels := []string{filepath.Join("a", ".agent", "tasks"), filepath.Join("b", ".agent", "tasks")}

	out := captureStdout(t, func() { _, _ = tasksListAll(repo, rels, []string{"--blocked"}, "") })
	if !strings.Contains(out, "A blocked") || !strings.Contains(out, "B blocked") {
		t.Errorf("umbrella --blocked should show blocked work in every queue:\n%s", out)
	}
	if strings.Contains(out, "A todo") {
		t.Errorf("umbrella --blocked must hide todo work:\n%s", out)
	}
	if code, err := tasksListAll(repo, rels, []string{"--blockd"}, ""); code != 2 || err == nil {
		t.Errorf("umbrella ls with a bad flag: got (%d, %v), want (2, err)", code, err)
	}
}

// unblock must not drop a task into todo with an UNRESOLVED decision.md — that's the exact state
// lint rejects ("unresolved decision.md but is todo"). With no inline answer and a placeholder
// Resolution it refuses (task stays blocked); an inline answer resolves it and unblocks lint-clean.
func TestUnblockRequiresResolution(t *testing.T) {
	root := t.TempDir()
	if err := ScaffoldStateDirs(root); err != nil { // a real queue has all four state dirs (lint flags a tree missing any)
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(root, StateTodo, "2026-01-01-pick", "task.md"),
		"---\ntitle: Pick a backend\n---\n# Pick a backend\n\n**Context:** need a datastore\n**Acceptance criteria:** one is chosen and why is noted\n**Approach:** compare options\n")
	if code, err := tasksFolderBlock(root, []string{"pick"}); code != 0 || err != nil {
		t.Fatalf("block: %d %v", code, err)
	}
	// No answer + placeholder Resolution → refuse, stay blocked (don't create a lint-rejected todo).
	if code, err := tasksFolderUnblock("", root, []string{"pick"}); code != 2 || err == nil {
		t.Fatalf("unblock with no resolution: got (%d, %v), want (2, err)", code, err)
	}
	if mustReadTaskTree(t, root)[0].State != StateBlocked {
		t.Fatal("a refused unblock must leave the task blocked")
	}
	// With an inline answer → resolves the decision and unblocks to todo.
	if code, err := tasksFolderUnblock("", root, []string{"pick", "Postgres"}); code != 0 || err != nil {
		t.Fatalf("unblock with answer: %d %v", code, err)
	}
	tk := mustReadTaskTree(t, root)[0]
	if tk.State != StateTodo {
		t.Fatalf("after answered unblock, state=%s want todo", tk.State)
	}
	if !mustDecisionResolved(t, filepath.Join(tk.Dir, "decision.md")) {
		t.Error("decision.md should be resolved after an inline answer")
	}
	if code, _ := tasksFolderLint(root); code != 0 {
		t.Error("an answered-unblock task must be lint-clean")
	}
}

func TestTasksFolderBlockSeedsHumanReplyDecision(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"pick the database"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	id := mustReadTaskTree(t, root)[0].ID
	if code, err := tasksFolderBlock(root, []string{id}); code != 0 || err != nil {
		t.Fatalf("block: code=%d err=%v", code, err)
	}
	dec := readFileString(filepath.Join(root, StateBlocked, id, "decision.md"))
	for _, want := range []string{
		"# Decision:", "**The decision:**", "**Options:**", "**Recommendation:**",
		"**Resolution:**", "Human: write your answer here", "coop tasks unblock " + id,
	} {
		if !strings.Contains(dec, want) {
			t.Errorf("decision.md missing %q:\n%s", want, dec)
		}
	}
}

// `coop tasks unblock <id> <answer>` records the answer into decision.md's Resolution (replacing
// the human's placeholder) and moves the task to todo — deciding it in one command. The rest
// of the decision.md survives the edit and the updated file rides along to the new state.
func TestTasksFolderUnblockRecordsInlineAnswer(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"pick the db", "--context", "c", "--acceptance", "a", "--approach", "p", "--subtask", "pick"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	id := mustReadTaskTree(t, root)[0].ID
	if code, err := tasksFolderBlock(root, []string{id}); code != 0 || err != nil {
		t.Fatalf("block: code=%d err=%v", code, err)
	}
	if code, err := tasksFolderUnblock("", root, []string{id, "B", "—", "go", "SQLite"}); code != 0 || err != nil {
		t.Fatalf("unblock+answer: code=%d err=%v", code, err)
	}
	if mustReadTaskTree(t, root)[0].State != StateTodo {
		t.Fatal("after unblock, not back in todo")
	}
	dec := readFileString(filepath.Join(root, StateTodo, id, "decision.md"))
	if !strings.Contains(dec, "**Resolution:** B — go SQLite\n") {
		t.Errorf("answer not recorded into Resolution:\n%s", dec)
	}
	if strings.Contains(dec, "your answer") {
		t.Errorf("inline answer should replace the placeholder, not leave it:\n%s", dec)
	}
	for _, want := range []string{"# Decision:", "**Options:**", "**Recommendation:**"} {
		if !strings.Contains(dec, want) {
			t.Errorf("decision.md lost %q after recording the answer:\n%s", want, dec)
		}
	}
	// the resolved decision.md riding along must NOT make the todo task lint-dirty
	if code, err := tasksFolderLint(root); code != 0 || err != nil {
		t.Errorf("unblocked task with a resolved decision should lint clean, got code=%d err=%v", code, err)
	}
}

func TestTasksFolderUnblockRejectsUnknownFlagBeforeMutation(t *testing.T) {
	for _, tc := range []struct {
		name, flag string
		args       []string
	}{
		{name: "long flag", flag: "--made-up", args: []string{"--made-up", strings.Repeat("a", 40), "answer"}},
		{name: "short flag", flag: "-x", args: []string{"-x", "answer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if code, err := tasksFolderAdd(root, []string{"pick the db"}, StateTodo, "tasks add"); code != 0 || err != nil {
				t.Fatalf("add: code=%d err=%v", code, err)
			}
			id := mustReadTaskTree(t, root)[0].ID
			if code, err := tasksFolderBlock(root, []string{id}); code != 0 || err != nil {
				t.Fatalf("block: code=%d err=%v", code, err)
			}
			decision := filepath.Join(root, StateBlocked, id, "decision.md")
			before := readFileString(decision)
			code, err := tasksFolderUnblock("", root, append([]string{id}, tc.args...))
			if code != 2 || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("Unknown option %q for \"coop tasks unblock\"", tc.flag)) {
				t.Fatalf("unknown flag = code %d err=%v", code, err)
			}
			if current, ok := mustCurrentTask(t, root, id); !ok || current.State != StateBlocked {
				t.Fatalf("unknown flag moved task: %#v ok=%v", current, ok)
			}
			if after := readFileString(decision); after != before {
				t.Fatalf("unknown flag changed decision:\n%s", after)
			}
		})
	}
}

func TestStripHTMLComments(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"a <!-- x --> b", "a  b"},
		{"<!-- only -->", ""},
		{"line1\n<!-- multi\nline -->\nline2", "line1\n\nline2"},
		{"text <!-- unterminated", "text "},
		{"no comment", "no comment"},
	} {
		if got := stripHTMLComments(c.in); got != c.want {
			t.Errorf("stripHTMLComments(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// runDecisionBrowser: :n skips the first decision, then a typed answer resolves the second;
// answering the last one auto-finishes. The answered task moves to todo with its recorded answer;
// the skipped one stays blocked. I/O is injected so no real terminal is needed.
func TestRunDecisionBrowserReportsInputFailure(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"decision"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: %d, %v", code, err)
	}
	item := mustReadTaskTree(t, root)[0]
	if code, err := tasksFolderBlock(root, []string{item.ID}); code != 0 || err != nil {
		t.Fatalf("block: %d, %v", code, err)
	}
	item, err := FindTask(root, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := readFileString(filepath.Join(item.Dir, "decision.md"))
	var out bytes.Buffer
	if code, err := runDecisionBrowser("", decisionRefs(root, "", []Item{item}), strings.NewReader(strings.Repeat("x", 128<<10)), &out); code == 0 || err == nil {
		t.Fatalf("oversized input reported success: %d, %v", code, err)
	}
	after, err := FindTask(root, item.ID)
	if err != nil || after.State != StateBlocked || readFileString(filepath.Join(item.Dir, "decision.md")) != before {
		t.Fatalf("input failure changed decision: %+v, %v", after, err)
	}
}

// A mistyped command on a question page (:m and :r work only on a fork's merge page) saves nothing:
// it used to be written as the answer, and the task went back to todo.
func TestDecisionBrowserRefusesAnUnknownCommand(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"alpha"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	blocked := mustReadTaskTree(t, root)[0]
	if code, err := tasksFolderBlock(root, []string{blocked.ID}); code != 0 || err != nil {
		t.Fatalf("block: code=%d err=%v", code, err)
	}
	blocked, _ = FindTask(root, blocked.ID)
	var out bytes.Buffer
	in := strings.NewReader(":m\n:Q\n:help\n:q\n")
	if code, err := runDecisionBrowser("", decisionRefs(root, "", []Item{blocked}), in, &out); code != 0 || err != nil {
		t.Fatalf("browser: code=%d err=%v", code, err)
	}
	after, err := FindTask(root, blocked.ID)
	if err != nil || after.State != StateBlocked {
		t.Fatalf("an unknown command moved the task to %v (err %v)", after.State, err)
	}
	if dec := readFileString(filepath.Join(after.Dir, "decision.md")); strings.Contains(dec, "**Resolution:** :") {
		t.Errorf("an unknown command was saved as the answer:\n%s", dec)
	}
	if got := strings.Count(out.String(), "is not a command here"); got != 3 {
		t.Errorf("want 3 refusals, got %d:\n%s", got, out.String())
	}
	for line, want := range map[string]bool{":m": true, ":Q": true, ":": false, ":1": false, ": use SQLite": false, "SQLite": false, ":use SQLite": false} {
		if got := unknownBrowserCommand(line); got != want {
			t.Errorf("unknownBrowserCommand(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestRunDecisionBrowser(t *testing.T) {
	root := t.TempDir()
	for _, title := range []string{"alpha", "beta"} {
		if code, err := tasksFolderAdd(root, []string{title}, StateTodo, "tasks add"); code != 0 || err != nil {
			t.Fatalf("add %s: code=%d err=%v", title, code, err)
		}
	}
	for _, it := range mustReadTaskTree(t, root) {
		if code, err := tasksFolderBlock(root, []string{it.ID}); code != 0 || err != nil {
			t.Fatalf("block %s: code=%d err=%v", it.ID, code, err)
		}
	}
	var decisions []Item
	for _, it := range mustReadTaskTree(t, root) {
		if it.State == StateBlocked {
			decisions = append(decisions, it)
		}
	}
	if len(decisions) != 2 {
		t.Fatalf("want 2 blocked decisions, got %d", len(decisions))
	}
	in := strings.NewReader(":n\nSQLite it is\n")
	var out bytes.Buffer
	if code, err := runDecisionBrowser("", decisionRefs(root, "", decisions), in, &out); code != 0 || err != nil {
		t.Fatalf("browser: code=%d err=%v", code, err)
	}
	if strings.Contains(out.String(), " · · ") {
		t.Errorf("single-queue browser must not render an empty queue label:\n%s", out.String())
	}
	if a, _ := FindTask(root, decisions[0].ID); a.State != StateBlocked {
		t.Errorf("skipped decision should stay blocked, got %s", a.State)
	}
	b, err := FindTask(root, decisions[1].ID)
	if err != nil || b.State != StateTodo {
		t.Fatalf("answered decision should be in todo, got %v (err %v)", b.State, err)
	}
	if dec := readFileString(filepath.Join(b.Dir, "decision.md")); !strings.Contains(dec, "**Resolution:** SQLite it is") {
		t.Errorf("answer not recorded into the answered decision:\n%s", dec)
	}
	if !strings.Contains(out.String(), "Question 1 of 2") {
		t.Errorf("browser output missing the position header:\n%s", out.String())
	}
}

// runDecisionBrowser: :d deletes (drops) the current decision's task after a y confirm read from
// the browser's own scanner — an unrecoverable folder removal, not a "done" move. Deleting both
// decisions empties the queue and finishes; the removed folders are gone from disk.
func TestRunDecisionBrowserDelete(t *testing.T) {
	root := t.TempDir()
	for _, title := range []string{"alpha", "beta"} {
		if code, err := tasksFolderAdd(root, []string{title}, StateTodo, "tasks add"); code != 0 || err != nil {
			t.Fatalf("add %s: code=%d err=%v", title, code, err)
		}
	}
	for _, it := range mustReadTaskTree(t, root) {
		if code, err := tasksFolderBlock(root, []string{it.ID}); code != 0 || err != nil {
			t.Fatalf("block %s: code=%d err=%v", it.ID, code, err)
		}
	}
	var decisions []Item
	for _, it := range mustReadTaskTree(t, root) {
		if it.State == StateBlocked {
			decisions = append(decisions, it)
		}
	}
	if len(decisions) != 2 {
		t.Fatalf("want 2 blocked decisions, got %d", len(decisions))
	}
	const windowID = "decision-delete-window"
	indexFile, index, err := lockCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	index.Windows[windowID] = CompletionWindowRecord{
		Baseline: map[string]CompletionFingerprint{
			decisions[0].ID: {TreeFormat: completionTreeFormat},
			decisions[1].ID: {TreeFormat: completionTreeFormat},
		},
		ReviewWindow:   true,
		ReviewSubjects: []string{decisions[0].ID, decisions[1].ID},
	}
	writeErr := writeCompletionWindowIndex(root, index)
	if unlockErr := unlockLeaseFile(indexFile); unlockErr != nil {
		writeErr = errors.Join(writeErr, unlockErr)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	in := strings.NewReader(":d\ny\n:d\ny\n") // delete both, each behind a y confirm
	var out bytes.Buffer
	if code, err := runDecisionBrowser("", decisionRefs(root, "", decisions), in, &out); code != 0 || err != nil {
		t.Fatalf("browser: code=%d err=%v", code, err)
	}
	for _, d := range decisions {
		if got, err := FindTask(root, d.ID); err == nil {
			t.Errorf(":d should DELETE %s, but it still exists as %s", d.ID, got.State)
		}
		if _, err := os.Stat(d.Dir); !os.IsNotExist(err) {
			t.Errorf(":d should remove %s from disk (stat err=%v)", d.Dir, err)
		}
	}
	// The preview names the permanent loss in the future tense the destructive gate now uses —
	// what WILL be deleted, before the question, and the question itself names the task.
	if !strings.Contains(out.String(), "will be permanently deleted") ||
		!strings.Contains(out.String(), "Delete task "+decisions[0].ID+"? [y/N]") {
		t.Errorf("delete confirm should name the permanent loss and the task before asking:\n%s", out.String())
	}
	index, err = ReadCompletionWindowIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	record := index.Windows[windowID]
	if len(record.Baseline) != 0 || len(record.ReviewSubjects) != 0 {
		t.Fatalf(":d retained deleted tasks in its stale completion window: %#v", record)
	}
	if err := ReconcileCompletionWindows([]string{root}); err != nil {
		t.Fatalf("restart reconciliation after :d: %v", err)
	}
}

// runDecisionBrowser: a declined :d confirm (a bare Enter defaults to No) is a safe no-op — the
// task stays blocked on disk and the browser stays on it.
func TestRunDecisionBrowserDeleteDeclined(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"alpha"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	it := mustReadTaskTree(t, root)[0]
	if code, err := tasksFolderBlock(root, []string{it.ID}); code != 0 || err != nil {
		t.Fatalf("block: code=%d err=%v", code, err)
	}
	var decisions []Item
	for _, d := range mustReadTaskTree(t, root) {
		if d.State == StateBlocked {
			decisions = append(decisions, d)
		}
	}
	in := strings.NewReader(":d\n\n:q\n") // :d, then a bare Enter declines (default No), then quit
	var out bytes.Buffer
	if code, err := runDecisionBrowser("", decisionRefs(root, "", decisions), in, &out); code != 0 || err != nil {
		t.Fatalf("browser: code=%d err=%v", code, err)
	}
	got, err := FindTask(root, decisions[0].ID)
	if err != nil || got.State != StateBlocked {
		t.Fatalf("declined :d should leave the task blocked, got %v (err %v)", got.State, err)
	}
}

// TestRunDecisionBrowserSpansQueues: one browser session walks decisions from SEVERAL queues —
// each ref carries its own root (the answer moves the task within the right queue) and a label
// naming the queue in the header, so a monorepo answers everything in one sitting.
func TestRunDecisionBrowserSpansQueues(t *testing.T) {
	rootA, rootB := t.TempDir(), t.TempDir()
	var refs []decisionRef
	for _, q := range []struct{ root, label, title string }{
		{rootA, "a/.agent/tasks", "alpha"},
		{rootB, "b/.agent/tasks", "beta"},
	} {
		if code, err := tasksFolderAdd(q.root, []string{q.title}, StateTodo, "tasks add"); code != 0 || err != nil {
			t.Fatalf("add %s: code=%d err=%v", q.title, code, err)
		}
		it := mustReadTaskTree(t, q.root)[0]
		if code, err := tasksFolderBlock(q.root, []string{it.ID}); code != 0 || err != nil {
			t.Fatalf("block %s: code=%d err=%v", it.ID, code, err)
		}
		refs = append(refs, decisionRef{root: q.root, label: q.label, id: it.ID})
	}
	in := strings.NewReader("go with A\ngo with B\n")
	var out bytes.Buffer
	if code, err := runDecisionBrowser("", refs, in, &out); code != 0 || err != nil {
		t.Fatalf("browser: code=%d err=%v", code, err)
	}
	for i, root := range []string{rootA, rootB} {
		it, err := FindTask(root, refs[i].id)
		if err != nil || it.State != StateTodo {
			t.Errorf("queue %d: answered decision should be in todo, got %v (err %v)", i, it.State, err)
		}
	}
	for _, label := range []string{"a/.agent/tasks · ", "b/.agent/tasks · "} {
		if !strings.Contains(out.String(), label) {
			t.Errorf("browser header missing queue label %q:\n%s", label, out.String())
		}
	}
}

func TestDecisionsUnknownFlag(t *testing.T) {
	if code, err := tasksFolderDecisions("", t.TempDir(), []string{"--bogus"}); code != 2 || err == nil {
		t.Errorf("unknown decisions flag should be a usage error (2), got (%d, %v)", code, err)
	}
}

// An id is a unique handle: re-adding a title whose id already exists in ANY state (e.g. a
// shipped task in 99_done/) must be rejected, not create a second folder that shadows the first.
func TestTasksFolderAddRejectsCrossStateCollision(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"redo me"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("add: code=%d err=%v", code, err)
	}
	id := mustReadTaskTree(t, root)[0].ID
	if err := RewriteSubtasks(filepath.Join(root, StateTodo, id), []Subtask{{Text: "required checks passed", Done: true}}); err != nil {
		t.Fatal(err)
	}
	writeWorkedState(t, filepath.Join(root, StateTodo, id))
	if code, err := tasksFolderMove(root, []string{id}, StateDone, "done"); code != 0 || err != nil {
		t.Fatalf("done: code=%d err=%v", code, err)
	}
	// Same title → same id, but it now lives in 99_done/ — the re-add must fail.
	code, err := tasksFolderAdd(root, []string{"redo me"}, StateTodo, "tasks add")
	var usage *ui.UsageError
	if code != 1 || !errors.As(err, &usage) {
		t.Fatalf("re-add of a shipped id should be a drawn refusal, got (%d, %v)", code, err)
	}
	// The refusal says where the task is and how to go on, like every other refusal.
	if usage.Cause != "Its state is done." || !slices.Equal(usage.Rows, [][2]string{
		{"See it:", "coop tasks path " + id}, {"Or use another title:", `coop tasks add "<title>"`},
	}) {
		t.Fatalf("collision refusal = %+v", usage)
	}
	if code, err := tasksFolderAdd(root, []string{"idea one"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("backlog add: code=%d err=%v", code, err)
	}
	if _, err := tasksFolderAdd(root, []string{"idea one"}, StateTodo, "tasks add"); !errors.As(err, &usage) ||
		!slices.Equal(usage.Rows, [][2]string{{"Promote it:", "coop backlog promote " + time.Now().Format("2006-01-02") + "-idea-one"}}) {
		t.Fatalf("collision with a backlog idea = %v", err)
	}
	// Saving the same idea again says it is already saved, not to make it a task.
	if _, err := tasksFolderAdd(root, []string{"idea one"}, StateBacklog, "backlog add"); !errors.As(err, &usage) ||
		usage.Cause != "It is in the backlog." || strings.Contains(err.Error(), "promote") ||
		!strings.Contains(err.Error(), filepath.Join(StateBacklog, time.Now().Format("2006-01-02")+"-idea-one")) ||
		!strings.Contains(err.Error(), `coop backlog add "<title>"`) {
		t.Fatalf("idea saved twice = %v", err)
	}
	items := mustReadTaskTree(t, root)
	if len(items) != 1 || items[0].State != StateDone {
		t.Fatalf("collision must not create a duplicate id: %+v", items)
	}
}

// A title `add` refuses is refused before a missing queue is made: an empty queue left behind
// would make `coop loop` take the project for a set-up one instead of saying to run 'coop init'.
func TestTasksFolderAddRefusesABadTitleBeforeMakingTheQueue(t *testing.T) {
	project := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(project, ".agent", "tasks")
	code, err := tasksFolderAdd(root, []string{"bad\nheader"}, StateTodo, "tasks add")
	if code == 0 || err == nil || !strings.Contains(err.Error(), "task title must be one safe line") {
		t.Fatalf("add with a bad title = (%d, %v)", code, err)
	}
	if _, err := os.Lstat(project); !os.IsNotExist(err) {
		t.Fatalf("a refused add made the queue's folders: %v", err)
	}
}

// A file already at a task file's path, which a box can plant in the new folder before its files
// are written, makes creation refuse rather than follow or overwrite it. The files written before
// the refusal are removed; the folder stays because it still holds what was planted.
func TestWriteTaskFilesRefusesAFileAlreadyThere(t *testing.T) {
	for _, planted := range []string{"file", "link"} {
		t.Run(planted, func(t *testing.T) {
			stateDirPath := t.TempDir()
			folder := filepath.Join(stateDirPath, "2026-01-01-planted")
			writeTaskFile(t, filepath.Join(folder, "notes.md"), "planted\n")
			if planted == "link" {
				// os.Root follows a link that stays inside it, so only O_EXCL refuses this one.
				if err := os.Symlink("notes.md", filepath.Join(folder, "task.md")); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTaskFile(t, filepath.Join(folder, "task.md"), "planted\n")
			}
			stateDir, err := os.OpenRoot(stateDirPath)
			if err != nil {
				t.Fatal(err)
			}
			defer stateDir.Close()
			files := map[string]string{"log.md": "new\n", "state.md": "new\n", "task.md": "new\n"}
			if err := writeTaskFiles(stateDir, "2026-01-01-planted", files); err == nil {
				t.Fatal("writeTaskFiles wrote over a planted task.md")
			}
			for _, name := range []string{"notes.md", "task.md"} {
				if got := readFileString(filepath.Join(folder, name)); got != "planted\n" {
					t.Errorf("planted %s now reads %q", name, got)
				}
			}
			if info, err := os.Lstat(filepath.Join(folder, "task.md")); err != nil || (planted == "link") != (info.Mode()&os.ModeSymlink != 0) {
				t.Errorf("planted task.md was replaced: %v, %v", info, err)
			}
			entries, err := os.ReadDir(folder)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			if !slices.Equal(names, []string{"notes.md", "task.md"}) {
				t.Errorf("folder after a refused write holds %v, want only the planted files", names)
			}
		})
	}
}

// A box can swap the new task folder for a link between its creation and its files. The files are
// then not written, neither where the link points nor anywhere else, and the link is removed.
func TestWriteTaskFilesRefusesAFolderSwappedForALink(t *testing.T) {
	stateDirPath, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(stateDirPath, "2026-01-01-swapped")); err != nil {
		t.Fatal(err)
	}
	stateDir, err := os.OpenRoot(stateDirPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stateDir.Close()
	files := map[string]string{"log.md": "new\n", "state.md": "new\n", "task.md": "new\n"}
	if err := writeTaskFiles(stateDir, "2026-01-01-swapped", files); err == nil || !strings.Contains(err.Error(), "is a link or not a real directory") {
		t.Fatalf("writeTaskFiles into a swapped folder = %v, want a refusal", err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("task files written where the link points: %v, %v", entries, err)
	}
	if _, err := os.Lstat(filepath.Join(stateDirPath, "2026-01-01-swapped")); !os.IsNotExist(err) {
		t.Errorf("the planted link is still there: %v", err)
	}
}

// A task file that cannot be written leaves no half-made folder behind, so retrying the same title
// is not refused as a duplicate. A name in a missing subfolder cannot be opened, so it stands in for
// a write that fails after another file was written, such as on a full disk.
func TestWriteTaskFilesLeavesNoFolderWhenAWriteFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		files map[string]string
		want  error
	}{
		{"after a written file", 0o755, map[string]string{"log.md": "new\n", "missing/task.md": "new\n"}, os.ErrNotExist},
		{"read-only folder", 0o555, map[string]string{"log.md": "new\n", "task.md": "new\n"}, os.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == os.ErrPermission && os.Geteuid() == 0 {
				t.Skip("root writes into a read-only folder")
			}
			stateDirPath := t.TempDir()
			folder := filepath.Join(stateDirPath, "2026-01-01-partial")
			if err := os.Mkdir(folder, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(folder, tc.mode); err != nil {
				t.Fatal(err)
			}
			stateDir, err := os.OpenRoot(stateDirPath)
			if err != nil {
				t.Fatal(err)
			}
			defer stateDir.Close()
			if err := writeTaskFiles(stateDir, "2026-01-01-partial", tc.files); !errors.Is(err, tc.want) {
				t.Fatalf("writeTaskFiles = %v, want %v", err, tc.want)
			}
			if _, err := os.Lstat(folder); !os.IsNotExist(err) {
				t.Fatalf("a failed write left the task folder behind: %v", err)
			}
		})
	}
}

// A move onto a destination that already holds the same id (a torn move / stray duplicate across
// states) must be a clean, actionable error — not a raw os.Rename "file exists" that strands the task.
func TestMoveTaskDirRefusesDuplicateDest(t *testing.T) {
	root := t.TempDir()
	writeTaskFile(t, filepath.Join(root, StateInProgress, "2026-01-01-x", "task.md"), "# x\n")
	writeTaskFile(t, filepath.Join(root, StateDone, "2026-01-01-x", "task.md"), "# x\n")
	// `done` resolves the in_progress copy (read-side dedup keeps earliest); moving it onto the
	// existing 99_done copy must surface a clean "already exists", not crash or strand.
	code, err := tasksFolderMove(root, []string{"2026-01-01-x"}, StateDone, "done")
	if code == 0 || err == nil || !strings.Contains(err.Error(), "multiple lifecycle states") {
		t.Fatalf("move onto a duplicate dest = (%d, %v), want an ambiguous-authority error", code, err)
	}
}

// The multi-queue decisions roll-up: queues with no open decision are skipped (no bare
// banner over nothing), a blocked task's decision prints under its queue's banner, an
// all-clear across queues exits 0 with no stdout listing, and an unknown flag exits 2.
func TestTasksDecisionsRollup(t *testing.T) {
	repo := t.TempDir()
	rels := []string{"svc-a/.agent/tasks", "svc-b/.agent/tasks"}

	// Nothing exists yet: all-clear, exit 0, nothing on stdout (the note goes to stderr).
	out := captureStdout(t, func() {
		if code, err := tasksDecisionsAll(repo, rels, nil); code != 0 || err != nil {
			t.Errorf("empty rollup: code=%d err=%v", code, err)
		}
	})
	if strings.TrimSpace(out) != "" {
		t.Errorf("all-clear rollup should print no stdout listing, got:\n%s", out)
	}

	// svc-a has only a todo (no decisions); svc-b has a blocked task with a decision.
	writeTaskFile(t, filepath.Join(repo, "svc-a/.agent/tasks", StateTodo, "2026-01-01-plain", "task.md"), "# plain\n")
	writeTaskFile(t, filepath.Join(repo, "svc-b/.agent/tasks", StateBlocked, "2026-01-01-stuck", "task.md"), "# stuck\n")
	writeTaskFile(t, filepath.Join(repo, "svc-b/.agent/tasks", StateBlocked, "2026-01-01-stuck", "decision.md"),
		"# Decision: pick a database?\n\n**Recommendation:** A — boring wins\n")

	before := TaskTreeReads()
	out = captureStdout(t, func() {
		if code, err := tasksDecisionsAll(repo, rels, nil); code != 0 || err != nil {
			t.Errorf("rollup: code=%d err=%v", code, err)
		}
	})
	if reads := TaskTreeReads() - before; reads != int64(len(rels)) {
		t.Errorf("decision listing without forks read %d trees for %d queues", reads, len(rels))
	}
	if !strings.Contains(out, "svc-b/.agent/tasks") || !strings.Contains(out, "pick a database?") {
		t.Errorf("rollup should show svc-b's decision under its banner, got:\n%s", out)
	}
	if strings.Contains(out, "svc-a/.agent/tasks") {
		t.Errorf("a queue with no open decision must not print a banner, got:\n%s", out)
	}

	// The main user-facing failure path: an unknown flag is a usage error.
	if code, err := tasksDecisionsAll(repo, rels, []string{"--bogus"}); code != 2 || err == nil {
		t.Errorf("unknown flag = (%d, %v), want (2, error)", code, err)
	}

	// A task the human already answered is no question to browse, but the roll-up still names it and
	// the one command that finishes it — in the interactive walk too, which would otherwise say
	// "nothing is waiting" over a task waiting for exactly that command.
	writeTaskFile(t, filepath.Join(repo, "svc-b/.agent/tasks", StateBlocked, "2026-01-01-stuck", "decision.md"),
		"# Decision: pick a database?\n\n**Recommendation:** A — boring wins\n\n**Resolution:** Postgres.\n")
	for _, args := range [][]string{nil, {"-i"}} {
		out = captureStdout(t, func() {
			if code, err := tasksDecisionsAll(repo, rels, args); code != 0 || err != nil {
				t.Errorf("answered roll-up %v: code=%d err=%v", args, code, err)
			}
		})
		for _, want := range []string{"Answered, still blocked", "Answer: Postgres.", "Finish it: coop tasks unblock 2026-01-01-stuck"} {
			if !strings.Contains(out, want) {
				t.Errorf("answered roll-up %v lacks %q:\n%s", args, want, out)
			}
		}
	}
}

// decisionDivider is the interactive browser's between-questions border. Color is decoration: the
// rule, the question number and the task location must all survive NO_COLOR and a redirect, so a
// piped transcript still shows where one question ends and the next begins.
func TestDecisionDividerPlain(t *testing.T) {
	got := decisionDivider(ui.Palette{}, 2, 7, "runner · 2026-01-02-foo")
	rule := strings.Repeat("━", decisionDividerWidth())
	want := rule + "\nQuestion 2 of 7\n" + rule + "\n  runner · 2026-01-02-foo"
	if got != want {
		t.Errorf("plain divider = %q, want %q", got, want)
	}
	if decisionDividerWidth() > 72 {
		t.Errorf("divider width = %d, want it capped at 72 columns", decisionDividerWidth())
	}
	// The colored form must still carry the same visible text.
	colored := decisionDivider(ui.Colored(), 2, 7, "runner · 2026-01-02-foo")
	if !strings.Contains(colored, "Question 2 of 7") || !strings.Contains(colored, rule) {
		t.Errorf("colored divider lost its plain text: %q", colored)
	}
}

// readFileString returns a file's contents, or "" if it can't be read.
func readFileString(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// A box names task folders, so a name never reaches the terminal as written: the listing and the
// decisions list escape it the way refusals and lint do.
func TestListingsEscapeATaskFolderName(t *testing.T) {
	root := t.TempDir()
	id := "fix\x1b[2Jlogin"
	writeTaskFile(t, filepath.Join(root, StateTodo, id, "task.md"), "# Fix login\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, id+"-b", "task.md"), "# Pick storage\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, id+"-b", "decision.md"), "# Decision: Which store?\n\n**Recommendation:** SQLite\n")
	list := captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
	decisions := captureStdout(t, func() { _, _ = tasksFolderDecisions("", root, nil) })
	for name, out := range map[string]string{"tasks ls": list, "tasks decisions": decisions} {
		if !strings.Contains(out, "login") {
			t.Fatalf("%s did not list the task:\n%q", name, out)
		}
		if strings.Contains(out, "\x1b[2J") {
			t.Errorf("%s printed the folder name's control sequence:\n%q", name, out)
		}
	}
}

// The notes that print a task's folder path escape the folder name too: a blocked task's
// unwritten decision, a block, and the rm confirmation.
func TestPathNotesEscapeATaskFolderName(t *testing.T) {
	root := t.TempDir()
	id := "x\x1b[2Jy"
	writeTaskFile(t, filepath.Join(root, StateTodo, id, "task.md"), "# Pick storage\n")
	writeTaskFile(t, filepath.Join(root, StateBlocked, id+"-b", "task.md"), "# Pick a store\n")
	outputs := map[string]string{
		"decisions": captureStdout(t, func() { _, _ = tasksFolderDecisions("", root, nil) }),
		"block":     captureStderr(t, func() { _, _ = CmdTasksFolder("", root, []string{"block", id}) }),
	}
	outputs["rm"] = captureStderr(t, func() { _, _ = CmdTasksFolder("", root, []string{"rm", id + "-b"}) })
	for name, out := range outputs {
		if !strings.Contains(out, "[2Jy") {
			t.Fatalf("%s did not name the task:\n%q", name, out)
		}
		if strings.Contains(out, "\x1b[2J") {
			t.Errorf("%s printed the folder name's control sequence:\n%q", name, out)
		}
	}
}

// A subproject path comes from project.yaml, which a box can write, so the queue banner escapes
// it like a task id: no raw control byte reaches the terminal, colored or piped.
func TestBannerEscapesTheQueuePath(t *testing.T) {
	for _, p := range []ui.Palette{{}, ui.Colored()} {
		got := banner(p, "svc\x1b[2Jb")
		if strings.Contains(got, "\x1b[2J") {
			t.Fatalf("banner(enabled=%v) passed a control sequence through: %q", p.Enabled(), got)
		}
		if !strings.Contains(got, `svc\u001B[2Jb`) {
			t.Fatalf("banner(enabled=%v) = %q, want the escaped path", p.Enabled(), got)
		}
	}
}

// An archived task nobody can read hides only itself: a listing prints every other finished task,
// the ones after it included, then fails naming the first it could not read.
func TestTasksListPrintsFinishedTasksPastAnUnreadableOne(t *testing.T) {
	root := filepath.Join(t.TempDir(), TasksRoot)
	for _, id := range []string{"a-first", "b-locked", "c-middle", "d-locked", "e-last"} {
		path := filepath.Join(root, StateDone, id, "task.md")
		writeTaskFile(t, path, "---\nlabels: [cli]\n---\n# Ship "+id+"\n")
		if !strings.HasSuffix(id, "locked") {
			continue
		}
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
		if _, err := os.ReadFile(path); err == nil {
			t.Skip("this user can read a mode-0 file")
		}
	}
	for name, r := range map[string]listRequest{
		"text":  {text: "ship"},
		"label": {label: "cli", only: []string{StateDone}},
		"all":   {all: true},
	} {
		var code int
		var err error
		out := captureStdout(t, func() { code, err = listTasks(root, r) })
		if code != -1 || err == nil || !strings.Contains(err.Error(), "b-locked") || strings.Contains(err.Error(), "d-locked") {
			t.Errorf("%s = %d, %v; want the first unreadable task named", name, code, err)
		}
		for _, id := range []string{"a-first", "c-middle", "e-last"} {
			if !strings.Contains(out, "Ship "+id) {
				t.Errorf("%s hid %s:\n%s", name, id, out)
			}
		}
	}
}

// A done task nobody can read fails a listing that needs it, but the open tasks print first: with
// --all, with a filter, and in a roll-up of several queues.
func TestTasksListPrintsOpenTasksBeforeAnUnreadableArchivedOne(t *testing.T) {
	repo := t.TempDir()
	root := filepath.Join(repo, TasksRoot)
	writeTaskFile(t, filepath.Join(root, StateTodo, "open-one", "task.md"), "---\nlabels: [cli]\n---\n# Fix the open thing\n")
	locked := filepath.Join(root, StateDone, "shipped", "task.md")
	writeTaskFile(t, locked, "# Shipped\n")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	if _, err := os.ReadFile(locked); err == nil {
		t.Skip("this user can read a mode-0 file")
	}
	for name, list := range map[string]func() (int, error){
		"all":   func() (int, error) { return listTasks(root, listRequest{all: true}) },
		"text":  func() (int, error) { return listTasks(root, listRequest{text: "open"}) },
		"label": func() (int, error) { return listTasks(root, listRequest{label: "cli"}) },
		"queues": func() (int, error) {
			return tasksListAll(repo, []string{TasksRoot, "b/.agent/tasks"}, []string{"--all"}, "")
		},
		"no match": func() (int, error) { return listTasks(root, listRequest{text: "absent"}) },
	} {
		var code int
		var err error
		out := captureStdout(t, func() { code, err = list() })
		if code != -1 || err == nil || !strings.Contains(err.Error(), "shipped") {
			t.Errorf("%s = %d, %v; want the unreadable task named", name, code, err)
		}
		if name == "no match" {
			if out != "" {
				t.Errorf("%s printed %q over a task it could not check", name, out)
			}
		} else if !strings.Contains(out, "Fix the open thing") {
			t.Errorf("%s hid the open task:\n%s", name, out)
		}
	}
}

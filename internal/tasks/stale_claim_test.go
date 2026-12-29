package tasks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A claim outlives its folder when a person deletes a claimed task, or its whole queue, and adds the
// task again. The strict read refuses that claim in words, so the new folder never inherits it; the
// next claim replaces it and says so in its result and log.md.
func TestAClaimOnAnEarlierFolderIsReplacedByTheNextClaim(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recreate func(t *testing.T, root string)
	}{
		{name: "queue made again", recreate: func(t *testing.T, root string) {
			removeAllForTest(t, root)
			writeTaskFile(t, filepath.Join(root, StateTodo, "alpha", "task.md"), "# Alpha\n")
		}},
		{name: "queue made again with a new identity", recreate: func(t *testing.T, root string) {
			removeAllForTest(t, root)
			writeTaskFile(t, filepath.Join(root, StateTodo, "alpha", "task.md"), "# Alpha\n")
			if _, err := EnsureQueueIdentity(root); err != nil { // as a claim of another task would
				t.Fatal(err)
			}
		}},
		{name: "task folder made again", recreate: func(t *testing.T, root string) {
			removeAllForTest(t, filepath.Join(root, StateInProgress, "alpha"))
			writeTaskFile(t, filepath.Join(root, StateTodo, "alpha", "task.md"), "# Alpha\n")
		}},
		{name: "task folder replaced by a copy", recreate: func(t *testing.T, root string) {
			dir := filepath.Join(root, StateInProgress, "alpha")
			aside := filepath.Join(t.TempDir(), "alpha")
			if err := os.Rename(dir, aside); err != nil {
				t.Fatal(err)
			}
			if err := os.CopyFS(dir, os.DirFS(aside)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("USER", "alice")
			root := filepath.Join(t.TempDir(), "tasks")
			writeTaskFile(t, filepath.Join(root, StateTodo, "alpha", "task.md"), "# Alpha\n")
			claim := func() string {
				t.Helper()
				return captureStderr(t, func() {
					if code, err := tasksFolderMoveWith(root, []string{"alpha"}, StateInProgress, "claim", claimOptions{}); code != 0 || err != nil {
						t.Fatalf("claim = %d, %v", code, err)
					}
				})
			}
			claim()
			tc.recreate(t, root)

			want := "alpha was claimed by alice on an earlier folder of this task"
			if _, owned, err := ReadTaskOwnerRecord(root, "alpha"); owned || err == nil || err.Error() != want {
				t.Fatalf("read of the earlier claim = owned %v, %v\nwant the refusal %q", owned, err, want)
			}

			if out := claim(); !strings.Contains(out, "  Replaced the claim alice made on an earlier folder of this task.\n") {
				t.Fatalf("claim output =\n%s\nwant it to name the earlier claim", out)
			}
			item, _ := mustCurrentTask(t, root, "alpha")
			logWant := ", replacing the claim alice made on an earlier folder of this task\n"
			if log := readFileString(filepath.Join(item.Dir, "log.md")); !strings.Contains(log, logWant) {
				t.Fatalf("log.md =\n%s\nwant it to contain %q", log, logWant)
			}
			instance, err := ReadTaskInstance(root, item)
			if err != nil {
				t.Fatal(err)
			}
			if rec, owned := taskOwned(t, root, "alpha"); !owned || !sameTaskInstance(*rec.Task, instance) {
				t.Fatalf("owner after the claim = %+v, owned %v; want a claim on the folder there now", rec, owned)
			}
		})
	}
}

// A claim on an earlier folder protects as much as any claim: a running holder's and a person's are
// refused without --force, naming the holder, the earlier folder and the takeover, and stay as they are.
func TestAClaimOnAnEarlierFolderIsRefusedLikeAnyClaim(t *testing.T) {
	t.Setenv("USER", "alice")
	qa, _ := sleeperActor(t, "qa")
	me := selfActor(t, "claude")
	for _, tc := range []struct {
		name   string
		holder ClaimActor
		cause  string
	}{
		{name: "running holder", holder: qa, cause: fmt.Sprintf("      It is claimed by qa (PID %d), which is still running.\n", qa.PID)},
		{name: "person", holder: ClaimActor{}, cause: "      alice claimed it at a terminal, and it stays theirs until they release or finish it.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "tasks")
			writeTaskFile(t, filepath.Join(root, StateTodo, "alpha", "task.md"), "# Alpha\n")
			claim := func(actor ClaimActor, force bool) (int, error) {
				return tasksFolderMoveWith(root, []string{"alpha"}, StateInProgress, "claim", claimOptions{actor: actor, force: force})
			}
			if code, err := claim(tc.holder, false); code != 0 || err != nil {
				t.Fatalf("first claim = %d, %v", code, err)
			}
			removeAllForTest(t, filepath.Join(root, StateInProgress, "alpha"))
			writeTaskFile(t, filepath.Join(root, StateTodo, "alpha", "task.md"), "# Alpha\n")
			before, _, err := readTaskOwnerRecordUnvalidated(root, "alpha")
			if err != nil {
				t.Fatal(err)
			}

			code, err := claim(me, false)
			var usage *ui.UsageError
			if code != 1 || !errors.Is(err, errTaskClaimedByOther) || !errors.As(err, &usage) {
				t.Fatalf("claim over the earlier claim = %d, %v; want a drawn refusal", code, err)
			}
			want := "\n✗ Could not claim alpha\n\n" + tc.cause + "      " + earlierClaim + "\n\n  Take it over: coop tasks claim alpha --force\n"
			if got := usage.Render(ui.Palette{}); got != want {
				t.Fatalf("refusal:\n%s\nwant:\n%s", got, want)
			}
			if after, _, err := readTaskOwnerRecordUnvalidated(root, "alpha"); err != nil || after.ClaimedAt != before.ClaimedAt || after.ActorPID != before.ActorPID {
				t.Fatalf("a refused claim changed the earlier claim: %+v, %v", after, err)
			}
			if current, _ := mustCurrentTask(t, root, "alpha"); current.State != StateTodo {
				t.Fatalf("a refused claim moved the task to %s", current.State)
			}

			// The takeover the refusal offers works.
			if code, err := claim(me, true); code != 0 || err != nil {
				t.Fatalf("claim --force = %d, %v", code, err)
			}
			if rec, owned := taskOwned(t, root, "alpha"); !owned || rec.ActorPID != me.PID {
				t.Fatalf("owner after claim --force = %+v, owned %v", rec, owned)
			}
		})
	}
}

// A release over a running process's claim on an earlier folder is refused like any release over a
// live claim, and the claim stays.
func TestReleaseOfARunningClaimOnAnEarlierFolderIsRefused(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	qa, _ := sleeperActor(t, "qa")
	claimOnAnEarlierFolder(t, root, "alpha", qa, StateInProgress)
	item, _ := mustCurrentTask(t, root, "alpha")
	err := ReleaseTrustedTask(root, item, selfActor(t, "claude"))
	var usage *ui.UsageError
	if !errors.Is(err, errTaskClaimedByOther) || !errors.As(err, &usage) {
		t.Fatalf("release over the earlier claim = %v; want a drawn refusal", err)
	}
	want := "\n✗ Could not release alpha\n\n" +
		fmt.Sprintf("      It is claimed by qa (PID %d), which is still running.\n", qa.PID) + "      " + earlierClaim + "\n" +
		"\n  Take it over:    coop tasks claim alpha --force\n  Then release it: coop tasks release alpha\n"
	if got := usage.Render(ui.Palette{}); got != want {
		t.Fatalf("refusal:\n%s\nwant:\n%s", got, want)
	}
	if record, ok, err := readTaskOwnerRecordUnvalidated(root, "alpha"); err != nil || !ok || record.ActorPID != qa.PID {
		t.Fatalf("the earlier claim after the refused release = %+v, %v, %v", record, ok, err)
	}
	if current, _ := mustCurrentTask(t, root, "alpha"); current.State != StateInProgress {
		t.Fatalf("a refused release moved the task to %s", current.State)
	}
}

// Release, block and rm clear a claim on an earlier folder by the rules for any claim; pre-flight
// clears one whose process stopped and keeps one whose process still runs.
func TestReleaseRemovalAndPreflightClearAClaimOnAnEarlierFolder(t *testing.T) {
	t.Setenv("USER", "alice")
	root := filepath.Join(t.TempDir(), "tasks")
	dead, stop := sleeperActor(t, "codex")
	alive := selfActor(t, "claude")
	for id, actor := range map[string]ClaimActor{"released": {}, "removed": {}, "blocked": {}, "dead": dead, "alive": alive} {
		// Added again: a person's to todo, and a process's as it was, in progress.
		state := StateInProgress
		if actor == (ClaimActor{}) {
			state = StateTodo
		}
		claimOnAnEarlierFolder(t, root, id, actor, state)
	}
	stop()
	held := func(id string) bool {
		t.Helper()
		_, ok, err := readTaskOwnerRecordUnvalidated(root, id)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if code, err := tasksFolderRelease(root, []string{"released"}); code != 0 || err != nil || held("released") {
		t.Fatalf("release = %d, %v, still held %v", code, err, held("released"))
	}
	if code, err := tasksFolderBlock(root, []string{"blocked"}); code != 0 || err != nil || held("blocked") {
		t.Fatalf("block = %d, %v, still held %v", code, err, held("blocked"))
	}
	removed, _ := mustCurrentTask(t, root, "removed")
	if ok, err := removeTaskFolderAndRecords(root, removed); !ok || err != nil || held("removed") {
		t.Fatalf("rm = %v, %v, still held %v", ok, err, held("removed"))
	}
	ids, err := ReleaseGoneOwners(t.Context(), t.TempDir(), []string{root})
	if err != nil || len(ids) != 1 || ids[0] != "dead" || held("dead") || !held("alive") {
		t.Fatalf("pre-flight = %v, %v; want only the stopped claim released", ids, err)
	}
	if log := readFileString(filepath.Join(root, StateInProgress, "dead", "log.md")); !strings.Contains(log, "preflight: released the claim") {
		t.Fatalf("pre-flight release is not in log.md:\n%s", log)
	}
}

// A fork's assignment on an earlier folder is not judged as a claim, even under the owner lock: its
// projection names that folder. A person's claim and a box's are refused, the loop skips the task
// with the refusal's words, and the assignment stays.
func TestAForkAssignmentOnAnEarlierFolderStaysRefused(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "owned")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "c")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("c", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = assignment.Lease.Release()
	removeAllForTest(t, filepath.Join(root, StateInProgress, "owned"))
	writeTaskFile(t, filepath.Join(root, StateTodo, "owned", "task.md"), "# owned\n")

	want := "owned was assigned to fork c on an earlier folder of this task"
	if code, err := tasksFolderMoveWith(root, []string{"owned"}, StateInProgress, "claim", claimOptions{}); code == 0 || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("claim over the fork's earlier assignment = %d, %v; want a refusal containing %q", code, err, want)
	}
	item, _ := mustCurrentTask(t, root, "owned")
	if _, err := ClaimSessionTask(root, item, selfActor(t, "claude")); err == nil || err.Error() != want {
		t.Fatalf("box claim over the fork's earlier assignment = %v; want %q", err, want)
	}
	var loop TaskAssignment
	out := captureStderr(t, func() { loop, err = AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "") })
	if loop.Lease != nil {
		defer loop.Lease.Release()
	}
	if err != nil || loop.Task.Item.ID == "owned" || !strings.Contains(out, want+" — the loop will not adopt it") {
		t.Fatalf("loop over the fork's earlier assignment = %q, %v, output:\n%s", loop.Task.Item.ID, err, out)
	}
	if record, ok, err := readTaskOwnerRecordUnvalidated(root, "owned"); err != nil || !ok || record.Kind != TaskOwnerFork {
		t.Fatalf("the fork's assignment after the refused claim = %+v, %v, %v", record, ok, err)
	}
}

// A fork's assignment on an earlier folder of a task keeps every other fork off that task, and only
// that task: another fork takes the next one, as the plain loop does, and a fork that finds nothing
// else has no work. Before, every fork's assignment failed on that record. The assignment stays.
func TestOtherForksSkipOnlyATaskAssignedToAForkOnAnEarlierFolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	repo, _ := assignToForkC(t, root, "a-owned")
	addAgain(t, root, "a-owned", StateTodo)
	writeTaskFile(t, filepath.Join(root, StateTodo, "b-next", "task.md"), "# b-next\n")
	before := ownerRecordBytes(t, root, "a-owned")
	assign := func(name string) ForkAssignment {
		t.Helper()
		workspace, identity := testAssignmentFork(t, repo, name)
		assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
			AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("d", 40), LeaseOwner: testLeaseOwner(),
		})
		if err != nil {
			t.Fatalf("fork %s assignment = %v", name, err)
		}
		if assignment.Lease != nil {
			t.Cleanup(func() { _ = assignment.Lease.Release() })
		}
		return assignment
	}
	if got := assign("d"); got.Outcome != ForkAssignmentSelected || got.Task.Item.ID != "b-next" {
		t.Fatalf("fork d took %q (%v); want b-next", got.Task.Item.ID, got.Outcome)
	}
	if got := assign("e"); got.Outcome != ForkAssignmentExecutorDrained {
		t.Fatalf("fork e with every task held = %q (%v); want no work", got.Task.Item.ID, got.Outcome)
	}
	if after := ownerRecordBytes(t, root, "a-owned"); !slices.Equal(before, after) {
		t.Fatalf("the other forks changed fork c's assignment:\n%s\nwant\n%s", after, before)
	}
	if current, _ := mustCurrentTask(t, root, "a-owned"); current.State != StateTodo {
		t.Fatalf("the other forks moved the task to %s", current.State)
	}
}

// The fork named by an assignment a read refuses as one on an earlier folder stops, where the other
// forks skip that task: draining past it would send its loop to review without that task's work.
// Here the identity file of its assigned folder was deleted.
func TestAForkStopsOnItsOwnAssignmentOnAnEarlierFolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	repo, identity := assignToForkC(t, root, "owned")
	writeTaskFile(t, filepath.Join(root, StateTodo, "next", "task.md"), "# next\n")
	removeAllForTest(t, filepath.Join(root, StateInProgress, "owned", TaskIdentityFile))
	if _, _, _, err := forkAssignmentCandidates([]string{root}, identity); err == nil || !strings.Contains(err.Error(), "earlier folder") {
		t.Fatalf("fork c's candidates = %v; want its own assignment refused", err)
	}
	_, other := testAssignmentFork(t, repo, "d")
	_, unowned, foreign, err := forkAssignmentCandidates([]string{root}, other)
	if err != nil || !foreign || len(unowned) != 1 || unowned[0].Item.ID != "next" {
		t.Fatalf("fork d's candidates = %v, %v, %v; want next, with owned skipped", unowned, foreign, err)
	}
}

// The loop of a fork whose assigned task folder was deleted, replaced or lost its identity file stops
// with the task and the one command that ends that assignment, not a bare recovery error.
func TestAForkStoppedByItsOwnEarlierFolderNamesForkRm(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, root string)
	}{
		{"folder deleted", func(t *testing.T, root string) {
			removeAllForTest(t, filepath.Join(root, StateInProgress, "owned"))
		}},
		{"added again", func(t *testing.T, root string) { addAgain(t, root, "owned", StateTodo) }},
		{"identity file deleted", func(t *testing.T, root string) {
			removeAllForTest(t, filepath.Join(root, StateInProgress, "owned", TaskIdentityFile))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "tasks")
			repo, identity := assignToForkC(t, root, "owned")
			tc.damage(t, root)
			_, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
				AuthorityRepo: repo, Fork: identity, WorkspaceRoot: forkspace.Workspace(repo, "c"),
				BaselineHead: strings.Repeat("c", 40), LeaseOwner: testLeaseOwner(),
			})
			var usage *ui.UsageError
			if !errors.As(err, &usage) {
				t.Fatalf("fork c's assignment = %v; want a drawn refusal", err)
			}
			out := usage.Render(ui.Palette{})
			for _, want := range []string{"owned", "earlier folder", "coop fork rm c --force"} {
				if !strings.Contains(out, want) {
					t.Fatalf("fork c's refusal lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

// Every host command on a task a fork was assigned on an earlier folder refuses it and names the one
// command that ends that assignment: deleting the fork. The assignment stays.
func TestTaskCommandsOnAForkAssignmentOnAnEarlierFolderNameForkRm(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	assignToForkC(t, root, "owned")
	assignToForkC(t, root, "asked")
	addAgain(t, root, "owned", StateInProgress)
	addAgain(t, root, "asked", StateBlocked)
	if err := writeDecisionScaffold(filepath.Join(root, StateBlocked, "asked"), "asked", "asked"); err != nil {
		t.Fatal(err)
	}
	records := map[string][]byte{"owned": ownerRecordBytes(t, root, "owned"), "asked": ownerRecordBytes(t, root, "asked")}
	for _, args := range [][]string{
		{"claim", "owned"}, {"release", "owned"}, {"block", "owned"}, {"unblock", "asked", "Use A."},
		{"done", "owned"}, {"rm", "owned", "--yes"}, {"lease", "owned"}, {"park", "asked"},
	} {
		verb := map[string]string{"done": "complete", "rm": "delete"}[args[0]]
		if verb == "" {
			verb = args[0]
		}
		var code int
		var err error
		captureStderr(t, func() { code, err = CmdTasksFolder("", root, args) })
		var usage *ui.UsageError
		if code != 1 || !errors.As(err, &usage) {
			t.Fatalf("coop tasks %s = %d, %v; want a drawn refusal", args[0], code, err)
		}
		want := "\n✗ Could not " + verb + " " + args[1] + "\n\n" +
			"      It was assigned to fork c on an earlier folder of this task, since deleted or replaced.\n" +
			"      That assignment ends only when fork c is deleted.\n\n" +
			"  Delete the fork: coop fork rm c --force\n"
		if got := usage.Render(ui.Palette{}); got != want {
			t.Errorf("coop tasks %s refusal:\n%s\nwant:\n%s", args[0], got, want)
		}
	}
	for id, before := range records {
		if after := ownerRecordBytes(t, root, id); !slices.Equal(before, after) {
			t.Errorf("a refused command changed the fork's assignment of %s:\n%s\nwant\n%s", id, after, before)
		}
	}
	if current, _ := mustCurrentTask(t, root, "owned"); current.State != StateInProgress {
		t.Fatalf("a refused command moved the task to %s", current.State)
	}
	if current, _ := mustCurrentTask(t, root, "asked"); current.State != StateBlocked {
		t.Fatalf("a refused command moved the task to %s", current.State)
	}
}

// Deleting the fork (its journaled discard, which coop fork rm runs) ends its assignment on an
// earlier folder: the record and the fork's index go, and the folder there now, which the fork never
// owned, stays as it is. Only that exact assignment's record goes.
func TestDeletingTheForkEndsItsAssignmentOnAnEarlierFolder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		forged bool // the record names another assignment of the fork
		queue  bool // the whole queue was made again, not only the task folder
	}{
		{name: "task folder made again"},
		{name: "queue made again", queue: true},
		{name: "record of another assignment", forged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "tasks")
			repo, identity := assignToForkC(t, root, "owned")
			addAgain(t, root, "owned", StateInProgress)
			if tc.queue {
				removeAllForTest(t, root)
				writeTaskFile(t, filepath.Join(root, StateInProgress, "owned", "task.md"), "# owned\n\n- [x] my own step\n")
			}
			writeTaskFile(t, filepath.Join(root, StateInProgress, "owned", "state.md"), "# State\n\n**Status:** mine\n")
			if tc.forged {
				record, _, err := readTaskOwnerRecordUnvalidated(root, "owned")
				if err != nil {
					t.Fatal(err)
				}
				record.Fork.AssignmentID = newAssignmentID()
				writeOwnerRecordForTest(t, root, record)
			}
			before := ownerRecordBytes(t, root, "owned")
			dir := filepath.Join(root, StateInProgress, "owned")
			files := map[string]string{}
			for _, name := range []string{"task.md", "state.md"} {
				files[name] = readFileString(filepath.Join(dir, name))
			}
			if !tc.forged {
				// coop fork rm reads this before it asks: the assignment and its proposal still count.
				record, _, err := readTaskOwnerRecordUnvalidated(root, "owned")
				if err != nil {
					t.Fatal(err)
				}
				writeForkProposal(t, *record.Fork, testForkProposal(strings.Repeat("d", 32), "Found on the way"))
				if summary, err := ReadForkTaskStateSummary(repo, identity); err != nil || !slices.Equal(summary.AssignedTasks, []string{"owned"}) ||
					!slices.Equal(summary.DeletedTasks, []string{"owned"}) || summary.PendingProposals != 1 {
					t.Fatalf("fork task state before the discard = %+v, %v; want owned, replaced, with its proposal", summary, err)
				}
			}

			if err := DiscardForkTaskStateLocked(repo, identity); err != nil {
				t.Fatalf("discard = %v", err)
			}
			if indexes, problems := IndexedForkAssignments(repo, identity); len(indexes) != 0 || len(problems) != 0 {
				t.Fatalf("fork index after the discard = %+v, %v; want none", indexes, problems)
			}
			if active, err := ForkTaskState(repo, identity); err != nil || active {
				t.Fatalf("fork task state after the discard = %v, %v; want none", active, err)
			}
			if current, _ := mustCurrentTask(t, root, "owned"); current.State != StateInProgress {
				t.Fatalf("the discard moved the folder there now to %s", current.State)
			}
			for name, want := range files {
				if got := readFileString(filepath.Join(dir, name)); got != want {
					t.Fatalf("the discard changed %s:\n%s\nwant\n%s", name, got, want)
				}
			}
			if tc.forged {
				if after := ownerRecordBytes(t, root, "owned"); !slices.Equal(before, after) {
					t.Fatalf("the discard removed a record of another assignment:\n%s", after)
				}
				return
			}
			if _, ok, err := readTaskOwnerRecordUnvalidated(root, "owned"); err != nil || ok {
				t.Fatalf("the fork's assignment after the discard = %v, %v; want it gone", ok, err)
			}
			if code, err := CmdTasksFolder("", root, []string{"claim", "owned"}); code != 0 || err != nil {
				t.Fatalf("claim after the discard = %d, %v", code, err)
			}
		})
	}
}

// A task whose folder was deleted after the fork took it and not added again is still the fork's
// assignment, with its proposals, and deleting the fork ends it like one on an earlier folder: the
// record and the index go, and no folder is made. Before, the fork's summary failed with "owned task
// is missing from its canonical queue" and its discard with "canonical task is missing". Only that
// exact assignment's record goes: when the record is gone, or another assignment's, the summary
// still counts the task as deleted, so `coop fork rm --force` reaches the discard, which then ends
// the index alone.
func TestDeletingTheForkEndsItsAssignmentOfADeletedTask(t *testing.T) {
	for _, tc := range []struct {
		name  string
		forge func(*TaskOwnerRecord) // the record names another assignment, or another task instance
		queue bool                   // every state folder was deleted, not only the task folder
		gone  bool                   // the owner record was deleted too
		whole bool                   // the whole queue folder was deleted
	}{
		{name: "task folder deleted"},
		{name: "state folders deleted", queue: true},
		{name: "whole queue deleted", whole: true},
		{name: "record of another assignment", forge: func(r *TaskOwnerRecord) { r.Fork.AssignmentID = newAssignmentID() }},
		{name: "record of another task instance", forge: func(r *TaskOwnerRecord) { r.Task.Ref.TaskID = newDurableIdentity() }},
		{name: "record gone", gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "tasks")
			repo, identity := assignToForkC(t, root, "owned")
			record, _, err := readTaskOwnerRecordUnvalidated(root, "owned")
			if err != nil {
				t.Fatal(err)
			}
			writeForkProposal(t, *record.Fork, testForkProposal(strings.Repeat("e", 32), "Found on the way"))
			removeAllForTest(t, filepath.Join(root, StateInProgress, "owned"))
			if tc.queue {
				for _, state := range TaskStates {
					removeAllForTest(t, filepath.Join(root, state))
				}
			}
			if tc.whole {
				removeAllForTest(t, root)
			}
			forged := tc.forge != nil
			if forged {
				tc.forge(&record)
				writeOwnerRecordForTest(t, root, record)
			}
			if tc.gone {
				if err := removeTaskOwnerRecordFile(root, "owned"); err != nil {
					t.Fatal(err)
				}
			}
			if summary, err := ReadForkTaskStateSummary(repo, identity); err != nil || !slices.Equal(summary.AssignedTasks, []string{"owned"}) ||
				!slices.Equal(summary.DeletedTasks, []string{"owned"}) || summary.PendingProposals != 1 {
				t.Fatalf("fork task state before the discard = %+v, %v; want owned, deleted, with its proposal", summary, err)
			}
			var before []byte
			if !tc.gone {
				before = ownerRecordBytes(t, root, "owned")
			}

			if err := DiscardForkTaskStateLocked(repo, identity); err != nil {
				t.Fatalf("discard = %v", err)
			}
			if indexes, problems := IndexedForkAssignments(repo, identity); len(indexes) != 0 || len(problems) != 0 {
				t.Fatalf("fork index after the discard = %+v, %v; want none", indexes, problems)
			}
			if _, ok, err := CurrentTask(root, "owned"); err != nil || ok {
				t.Fatalf("the task after the discard = %v, %v; want no folder made", ok, err)
			}
			if forged {
				if after := ownerRecordBytes(t, root, "owned"); !slices.Equal(before, after) {
					t.Fatalf("the discard removed a record of another assignment:\n%s", after)
				}
				return
			}
			if active, err := ForkTaskState(repo, identity); err != nil || active {
				t.Fatalf("fork task state after the discard = %v, %v; want none", active, err)
			}
			if _, ok, err := readTaskOwnerRecordUnvalidated(root, "owned"); err != nil || ok {
				t.Fatalf("the fork's assignment after the discard = %v, %v; want it gone", ok, err)
			}
			writeTaskFile(t, filepath.Join(root, StateTodo, "owned", "task.md"), "# owned\n")
			if code, err := CmdTasksFolder("", root, []string{"claim", "owned"}); code != 0 || err != nil {
				t.Fatalf("claim of the task added again after the discard = %d, %v", code, err)
			}
		})
	}
}

// The assigned folder whose identity file was deleted cannot be told from a folder made again, which
// Linux may give the same inode: deleting the fork ends its assignment and leaves the folder as it is.
func TestDeletingTheForkLeavesItsFolderWhoseIdentityFileWasDeleted(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	repo, identity := assignToForkC(t, root, "owned")
	dir := filepath.Join(root, StateInProgress, "owned")
	writeTaskFile(t, filepath.Join(dir, "task.md"), "# owned\n\n- [x] the fork's step\n")
	removeAllForTest(t, filepath.Join(dir, TaskIdentityFile))
	if _, _, err := ReadTaskOwnerRecord(root, "owned"); err == nil || !strings.Contains(err.Error(), "earlier folder") {
		t.Fatalf("the record without its identity file = %v; want it read as on an earlier folder", err)
	}
	if summary, err := ReadForkTaskStateSummary(repo, identity); err != nil || !slices.Equal(summary.AssignedTasks, []string{"owned"}) || !slices.Equal(summary.DeletedTasks, []string{"owned"}) {
		t.Fatalf("fork task state = %+v, %v; want owned, replaced", summary, err)
	}
	if err := DiscardForkTaskStateLocked(repo, identity); err != nil {
		t.Fatalf("discard = %v", err)
	}
	current, _ := mustCurrentTask(t, root, "owned")
	if current.State != StateInProgress || !strings.Contains(readFileString(filepath.Join(current.Dir, "task.md")), "- [x] the fork's step") {
		t.Fatalf("after the discard the task is in %s with task.md:\n%s", current.State, readFileString(filepath.Join(current.Dir, "task.md")))
	}
	if _, ok, err := readTaskOwnerRecordUnvalidated(root, "owned"); err != nil || ok {
		t.Fatalf("the fork's assignment after the discard = %v, %v; want it gone", ok, err)
	}
}

// A discard replayed after a crash that removed the record but not the fork's index removes the index
// and leaves the claim a person made on the folder there now meanwhile.
func TestAReplayedDiscardOfAReplacedFolderLeavesTheNewClaim(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	repo, identity := assignToForkC(t, root, "owned")
	addAgain(t, root, "owned", StateTodo)
	if err := removeTaskOwnerRecordFile(root, "owned"); err != nil {
		t.Fatal(err)
	}
	if code, err := CmdTasksFolder("", root, []string{"claim", "owned"}); code != 0 || err != nil {
		t.Fatalf("claim of the folder there now = %d, %v", code, err)
	}
	claim := ownerRecordBytes(t, root, "owned")
	if err := DiscardForkTaskStateLocked(repo, identity); err != nil {
		t.Fatalf("discard = %v", err)
	}
	if indexes, problems := IndexedForkAssignments(repo, identity); len(indexes) != 0 || len(problems) != 0 {
		t.Fatalf("fork index after the discard = %+v, %v; want none", indexes, problems)
	}
	if after := ownerRecordBytes(t, root, "owned"); !slices.Equal(claim, after) {
		t.Fatalf("the discard changed the new claim:\n%s\nwant\n%s", after, claim)
	}
}

// A folder judged replaced whose record then reads as this assignment's own, live (its identity
// file came back between the two reads), stops the discard: removing the index alone would leave the
// task owned by a deleted fork.
func TestAReplacedFolderDiscardStopsOnARecordLiveAgain(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	repo, identity := assignToForkC(t, root, "owned")
	indexes, problems := IndexedForkAssignments(repo, identity)
	if len(indexes) != 1 || len(problems) != 0 {
		t.Fatalf("fork index = %+v, %v", indexes, problems)
	}
	before := ownerRecordBytes(t, root, "owned")
	authority, err := lockLeaseAuthority(root, "owned", true, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockLeaseFile(authority)
	ownerLock, err := lockTaskOwner(root, "owned")
	if err != nil {
		t.Fatal(err)
	}
	defer ownerLock.Close()
	if err := discardReplacedForkAssignment(repo, indexes[0], authority, ownerLock); err == nil || !strings.Contains(err.Error(), "owner changed") {
		t.Fatalf("discard of a replaced folder over a live record = %v; want it stopped", err)
	}
	if after := ownerRecordBytes(t, root, "owned"); !slices.Equal(before, after) {
		t.Fatalf("the stopped discard changed the record:\n%s", after)
	}
	if indexes, _ := IndexedForkAssignments(repo, identity); len(indexes) != 1 {
		t.Fatalf("the stopped discard removed the index: %+v", indexes)
	}
}

// A box's task tools never clear a fork's assignment on an earlier folder: each refuses the task in
// the refusal's own words, which name no host command, and the record stays byte for byte.
func TestABoxNeverClearsAForkAssignmentOnAnEarlierFolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	assignToForkC(t, root, "owned")
	assignToForkC(t, root, "asked")
	addAgain(t, root, "owned", StateInProgress)
	addAgain(t, root, "asked", StateBlocked)
	if err := writeDecisionScaffold(filepath.Join(root, StateBlocked, "asked"), "asked", "asked"); err != nil {
		t.Fatal(err)
	}
	me := selfActor(t, "claude")
	owned, _ := mustCurrentTask(t, root, "owned")
	asked, _ := mustCurrentTask(t, root, "asked")
	records := map[string][]byte{"owned": ownerRecordBytes(t, root, "owned"), "asked": ownerRecordBytes(t, root, "asked")}
	for name, call := range map[string]func() error{
		"write check": func() error { return BoxWriteRefusal(root, "owned", me) },
		"claim":       func() error { _, err := ClaimSessionTask(root, owned, me); return err },
		"release":     func() error { return ReleaseSessionTask(root, owned, me) },
		"block":       func() error { return BlockBoxTask(root, owned, me) },
		"complete":    func() error { _, err := CompleteBoxTask("", root, owned, me); return err },
		"loop complete": func() error {
			_, err := CompleteBoxTask("", root, owned, ClaimActor{})
			return err
		},
		"unblock": func() error { _, err := UnblockSessionTask(root, asked, me, 0, "Use A."); return err },
	} {
		err := call()
		id := "owned"
		if name == "unblock" {
			id = "asked"
		}
		if want := id + " was assigned to fork c on an earlier folder of this task"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("box %s = %v; want a refusal containing %q", name, err, want)
		} else if strings.Contains(err.Error(), "coop ") {
			t.Errorf("box %s refusal names a host command: %v", name, err)
		}
	}
	for id, before := range records {
		if after := ownerRecordBytes(t, root, id); !slices.Equal(before, after) {
			t.Errorf("a box changed the fork's assignment of %s:\n%s\nwant\n%s", id, after, before)
		}
	}
	if current, _ := mustCurrentTask(t, root, "owned"); current.State != StateInProgress {
		t.Fatalf("a box moved the task to %s", current.State)
	}
}

// assignToForkC assigns id, added to todo, to a fork named c of a project of its own.
func assignToForkC(t *testing.T, root, id string) (string, forkspace.Identity) {
	t.Helper()
	taskForLease(t, root, StateTodo, id)
	repo := filepath.Join(filepath.Dir(root), "project-"+id)
	workspace, identity := testAssignmentFork(t, repo, "c")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("c", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = assignment.Lease.Release()
	if assignment.Task.Item.ID != id {
		t.Fatalf("the fork took %q, want %q", assignment.Task.Item.ID, id)
	}
	return repo, identity
}

// addAgain deletes the folder of id, assigned to a fork, and adds the task again in state, so the
// assignment names a folder that is gone.
func addAgain(t *testing.T, root, id, state string) {
	t.Helper()
	removeAllForTest(t, filepath.Join(root, StateInProgress, id))
	writeTaskFile(t, filepath.Join(root, state, id, "task.md"), "# "+id+"\n\n- [x] my own step\n")
}

// ownerRecordBytes is the owner record of id as it sits in the registry.
func ownerRecordBytes(t *testing.T, root, id string) []byte {
	t.Helper()
	name, err := taskOwnerRecordName(root, id)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	data, err := registry.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// writeOwnerRecordForTest writes record as it is, without the instance check writeTaskOwnerRecord makes.
func writeOwnerRecordForTest(t *testing.T, root string, record TaskOwnerRecord) {
	t.Helper()
	name, err := taskOwnerRecordName(root, record.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := OpenLeaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := AtomicWriteTaskFile(registry, name, append(data, '\n')); err != nil {
		t.Fatal(err)
	}
}

// The loop and a fork's loop skip a task claimed on an earlier folder, as claimed, and take the next.
func TestTheLoopsSkipATaskClaimedOnAnEarlierFolder(t *testing.T) {
	t.Setenv("USER", "alice")
	queue := func(t *testing.T) string {
		root := filepath.Join(t.TempDir(), "tasks")
		claimOnAnEarlierFolder(t, root, "a-claimed", ClaimActor{}, StateTodo)
		writeTaskFile(t, filepath.Join(root, StateTodo, "b-next", "task.md"), "# b-next\n")
		return root
	}
	kept := func(t *testing.T, root string) {
		t.Helper()
		if record, ok, err := readTaskOwnerRecordUnvalidated(root, "a-claimed"); err != nil || !ok || record.User != "alice" {
			t.Fatalf("the earlier claim after the loop = %+v, %v, %v", record, ok, err)
		}
	}

	t.Run("loop", func(t *testing.T) {
		root := queue(t)
		var assignment TaskAssignment
		var err error
		out := captureStderr(t, func() { assignment, err = AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "") })
		if assignment.Lease != nil {
			defer assignment.Lease.Release()
		}
		if err != nil || assignment.Task.Item.ID != "b-next" {
			t.Fatalf("loop assignment = %q, %v; want b-next", assignment.Task.Item.ID, err)
		}
		if want := "a-claimed is claimed by alice — the loop will not adopt it"; !strings.Contains(out, want) {
			t.Fatalf("loop output =\n%s\nwant it to contain %q", out, want)
		}
		kept(t, root)
	})
	t.Run("fork loop", func(t *testing.T) {
		root := queue(t)
		repo := filepath.Join(t.TempDir(), "project")
		workspace, identity := testAssignmentFork(t, repo, "c")
		assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
			AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("c", 40), LeaseOwner: testLeaseOwner(),
		})
		if assignment.Lease != nil {
			defer assignment.Lease.Release()
		}
		if err != nil || assignment.Task.Item.ID != "b-next" {
			t.Fatalf("fork assignment = %q, %v; want b-next", assignment.Task.Item.ID, err)
		}
		kept(t, root)
	})
}

// The sweep's queue guard counts a live process's claim on an earlier folder as held, and a stopped
// one's as free.
func TestHeldTaskFoldersReadAClaimOnAnEarlierFolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	live, _ := sleeperActor(t, "qa")
	gone, stop := sleeperActor(t, "codex")
	claimOnAnEarlierFolder(t, root, "live", live, StateInProgress)
	claimOnAnEarlierFolder(t, root, "gone", gone, StateInProgress)
	stop()
	held, err := heldTaskFolders([]string{root}, nil)
	if want := []string{filepath.Join(root, StateInProgress, "live")}; err != nil || !slices.Equal(held, want) {
		t.Fatalf("held = %q, %v; want %q", held, err, want)
	}
}

// Unblock and done clear a person's claim on an earlier folder, as they clear any claim, done also
// on a task already in done.
func TestUnblockAndDoneClearAClaimOnAnEarlierFolder(t *testing.T) {
	t.Setenv("USER", "alice")
	root := filepath.Join(t.TempDir(), "tasks")
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	claimOnAnEarlierFolder(t, root, "blocked", ClaimActor{}, StateBlocked)
	if err := writeDecisionScaffold(filepath.Join(root, StateBlocked, "blocked"), "blocked", "blocked"); err != nil {
		t.Fatal(err)
	}
	finished := "# finished\n\n- [x] the work\n"
	claimOnAnEarlierFolder(t, root, "working", ClaimActor{}, StateInProgress)
	writeTaskFile(t, filepath.Join(root, StateInProgress, "working", "task.md"), finished)
	claimOnAnEarlierFolder(t, root, "finished", ClaimActor{}, StateDone)
	writeTaskFile(t, filepath.Join(root, StateDone, "finished", "task.md"), finished)
	cleared := func(id, state string) {
		t.Helper()
		if _, ok, err := readTaskOwnerRecordUnvalidated(root, id); err != nil || ok {
			t.Fatalf("%s still has its earlier claim: %v, %v", id, ok, err)
		}
		if current, _ := mustCurrentTask(t, root, id); current.State != state {
			t.Fatalf("%s is in %s, want %s", id, current.State, state)
		}
	}

	if code, err := tasksFolderUnblock("", root, []string{"blocked", "go on"}); code != 0 || err != nil {
		t.Fatalf("unblock = %d, %v", code, err)
	}
	cleared("blocked", StateTodo)
	for _, id := range []string{"working", "finished"} {
		if code, err := tasksFolderMoveWith(root, []string{id}, StateDone, "done", claimOptions{}); code != 0 || err != nil {
			t.Fatalf("done %s = %d, %v", id, code, err)
		}
		cleared(id, StateDone)
	}
}

// A box's claim judges a claim on an earlier folder as it judges any claim: a person's and a running
// process's are refused, a stopped process's is replaced, and a fork's stays refused (above).
func TestABoxClaimJudgesAClaimOnAnEarlierFolder(t *testing.T) {
	t.Setenv("USER", "alice")
	me := selfActor(t, "claude")
	live, _ := sleeperActor(t, "qa")
	gone, stop := sleeperActor(t, "codex")
	for _, tc := range []struct {
		name    string
		holder  ClaimActor
		stop    func()
		refused bool
	}{
		{name: "person", holder: ClaimActor{}, refused: true},
		{name: "running process", holder: live, refused: true},
		{name: "stopped process", holder: gone, stop: stop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "tasks")
			claimOnAnEarlierFolder(t, root, "alpha", tc.holder, StateTodo)
			if tc.stop != nil {
				tc.stop()
			}
			item, _ := mustCurrentTask(t, root, "alpha")
			replaced, err := ClaimSessionTask(root, item, me)
			if tc.refused {
				if !errors.Is(err, errTaskClaimedByOther) {
					t.Fatalf("box claim = %q, %v; want it refused", replaced, err)
				}
				if record, ok, err := readTaskOwnerRecordUnvalidated(root, "alpha"); err != nil || !ok || record.ActorPID != tc.holder.PID {
					t.Fatalf("the earlier claim after a refused box claim = %+v, %v, %v", record, ok, err)
				}
				return
			}
			if err != nil || !strings.Contains(replaced, "codex") {
				t.Fatalf("box claim = %q, %v; want the stopped claim replaced", replaced, err)
			}
			if record, owned := taskOwned(t, root, "alpha"); !owned || record.ActorPID != me.PID {
				t.Fatalf("owner after the box claim = %+v, owned %v", record, owned)
			}
		})
	}
}

// A session that follows a gone one does not adopt that one's claim on an earlier folder: a claim
// names only the folder it was made on, so only a new claim names the folder there now.
func TestASessionLeavesAClaimOnAnEarlierFolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "codex")
	claimOnAnEarlierFolder(t, root, "alpha", old, StateInProgress)
	stop()
	if adopted, err := adoptedUnderLocks(root, "alpha", old, me); err != nil || adopted {
		t.Fatalf("adoption of the earlier claim = %v, %v; want it left", adopted, err)
	}
	if record, ok, err := readTaskOwnerRecordUnvalidated(root, "alpha"); err != nil || !ok || record.ActorPID != old.PID {
		t.Fatalf("the earlier claim after the adoption = %+v, %v, %v", record, ok, err)
	}
}

// claimOnAnEarlierFolder claims id for actor, then deletes the task's folder and adds the task again
// in state, so the claim names a folder that is gone.
func claimOnAnEarlierFolder(t *testing.T, root, id string, actor ClaimActor, state string) {
	t.Helper()
	writeTaskFile(t, filepath.Join(root, StateTodo, id, "task.md"), "# "+id+"\n")
	if code, err := tasksFolderMoveWith(root, []string{id}, StateInProgress, "claim", claimOptions{actor: actor}); code != 0 || err != nil {
		t.Fatalf("claim %s = %d, %v", id, code, err)
	}
	removeAllForTest(t, filepath.Join(root, StateInProgress, id))
	writeTaskFile(t, filepath.Join(root, state, id, "task.md"), "# "+id+"\n")
}

func removeAllForTest(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

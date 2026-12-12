package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
	ids, err := ReleaseGoneOwners([]string{root})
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

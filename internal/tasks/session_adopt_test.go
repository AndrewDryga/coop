package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/starttoken"
)

// sessionClaims claims each id for actor through the box's task tools, as an editor session does.
func sessionClaims(t *testing.T, root string, actor ClaimActor, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := ClaimSessionTask(root, taskWithCompletedChecklist(t, root, StateTodo, id), actor); err != nil {
			t.Fatalf("fixture claim %s: %v", id, err)
		}
	}
}

func listing(t *testing.T, root string) string {
	t.Helper()
	return captureStdout(t, func() { _, _ = tasksFolderList(root, false) })
}

// taskLogOf is the log.md of task id, or "" when it has none.
func taskLogOf(t *testing.T, root, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(mustTask(t, root, id).Dir, "log.md"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

// adoptedUnderLocks is adoptSessionClaim's answer for one task, without the claim it moved.
func adoptedUnderLocks(root, id string, from, to ClaimActor) (bool, error) {
	_, adopted, err := adoptSessionClaim(root, id, from, to)
	return adopted, err
}

// An editor restarted: the supervisor that served a thread is gone, and the one that reloads the
// thread takes its claims over. Only the process changes on each record, and each task's log.md
// says whose claim it is and which two processes it moved between. The queue then shows the
// tasks claimed by a live process, another agent's plain claim is refused as for any live claim,
// pre-flight releases nothing, and the returning agent blocks and releases with no new claim.
func TestAdoptSessionClaimsMovesAGonePredecessorsClaims(t *testing.T) {
	root := t.TempDir()
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "codex")
	old.Target = "codex:gpt-test/high@work"
	other, _ := sleeperActor(t, "gemini")
	ids := []string{"block", "keep", "release"}
	sessionClaims(t, root, old, ids...)
	before := map[string]TaskOwnerRecord{}
	logs := map[string]string{}
	for _, id := range ids {
		logs[id] = taskLogOf(t, root, id)
		before[id], _ = taskOwned(t, root, id)
	}
	stop()
	if out := listing(t, root); strings.Count(out, "Owner process has stopped") != len(ids) {
		t.Fatalf("before the adoption every claim must read as stopped:\n%s", out)
	}

	adopted, leased, err := AdoptSessionClaims(root, []string{root}, old, me)
	if err != nil || len(leased) != 0 || !slices.Equal(slices.Sorted(slices.Values(adopted)), ids) {
		t.Fatalf("AdoptSessionClaims = %v, %v, %v; want %v", adopted, leased, err, ids)
	}
	for _, id := range ids {
		now, owned := taskOwned(t, root, id)
		want := before[id]
		if !owned || !now.ClaimedAt.Equal(want.ClaimedAt) {
			t.Fatalf("%s: claim after the adoption = %+v, %t; want it kept with its time %s", id, now, owned, want.ClaimedAt)
		}
		want.ActorPID, want.ActorStart, want.ClaimedAt = me.PID, me.StartToken, now.ClaimedAt
		if !reflect.DeepEqual(now, want) {
			t.Fatalf("%s: adopted claim = %+v\nwant only its process changed: %+v", id, now, want)
		}
		if now.Actor != "codex" || now.ActorTarget != old.Target {
			t.Fatalf("%s: adopted claim lost who made it: %+v", id, now)
		}
		// The change of hands is on record: the board names only the new process.
		note := fmt.Sprintf("\n- The editor session restarted, so the claim by codex moved from its old process (PID %d) to its new one (PID %d)\n", old.PID, me.PID)
		if log := taskLogOf(t, root, id); log != logs[id]+note || LogHasEntry(log) {
			t.Fatalf("%s: log.md after the adoption = %q\nwant only co:op's note %q", id, log, note)
		}
	}
	out := listing(t, root)
	if strings.Contains(out, "has stopped") || strings.Count(out, fmt.Sprintf("claimed by codex (PID %d)", me.PID)) != len(ids) {
		t.Fatalf("after the adoption every claim must read as held by the live process:\n%s", out)
	}
	if code, err := tasksFolderMoveWith(root, []string{"keep"}, StateInProgress, "claim", claimOptions{actor: other}); code != 1 || !errors.Is(err, errTaskClaimedByOther) {
		t.Fatalf("another agent's plain claim = %d, %v; want the live-claim refusal", code, err)
	}
	if _, err := ClaimSessionTask(root, mustTask(t, root, "keep"), other); !errors.Is(err, errTaskClaimedByOther) {
		t.Fatalf("another session's claim = %v; want the live-claim refusal", err)
	}
	if released, err := ReleaseGoneOwners(t.Context(), t.TempDir(), []string{root}); err != nil || len(released) != 0 {
		t.Fatalf("pre-flight after the adoption released %v, %v; want nothing", released, err)
	}
	if label, err := SessionClaimLabel(root, "keep", me); err != nil || label != "yours" {
		t.Fatalf("the returning session's own task reads %q, %v; want yours", label, err)
	}
	if err := BlockBoxTask(root, mustTask(t, root, "block"), me); err != nil {
		t.Fatalf("block with no new claim = %v", err)
	}
	if err := ReleaseSessionTask(root, mustTask(t, root, "release"), me); err != nil {
		t.Fatalf("release with no new claim = %v", err)
	}
	for id, state := range map[string]string{"block": StateBlocked, "release": StateTodo, "keep": StateInProgress} {
		if current := mustTask(t, root, id); current.State != state {
			t.Fatalf("%s is %s, want %s", id, current.State, state)
		}
	}
	// A second pass finds nothing left that names the old process, and notes nothing.
	if again, _, err := AdoptSessionClaims(root, []string{root}, old, me); err != nil || len(again) != 0 {
		t.Fatalf("second adoption = %v, %v; want nothing", again, err)
	}
	if log := taskLogOf(t, root, "keep"); strings.Count(log, claimFollowedRestart) != 1 {
		t.Fatalf("a pass that adopted nothing wrote to log.md:\n%s", log)
	}
}

// The note records an adoption that already happened. A log.md that cannot take it, here a link
// out of the task folder, leaves the claim adopted and reported, and the link's target alone.
func TestAdoptSessionClaimsKeepsAClaimWhoseNoteCannotBeWritten(t *testing.T) {
	root := t.TempDir()
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "codex")
	sessionClaims(t, root, old, "unwritable")
	outside := filepath.Join(t.TempDir(), "log.md")
	writeTaskFile(t, outside, "theirs\n")
	path := filepath.Join(mustTask(t, root, "unwritable").Dir, "log.md")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	stop()
	if ids, _, err := AdoptSessionClaims(root, []string{root}, old, me); err != nil || !slices.Equal(ids, []string{"unwritable"}) {
		t.Fatalf("AdoptSessionClaims = %v, %v; want [unwritable] and no error for the note", ids, err)
	}
	if rec, owned := taskOwned(t, root, "unwritable"); !owned || rec.ActorPID != me.PID || rec.ActorStart != me.StartToken {
		t.Fatalf("claim after a note that could not be written = %+v, %t; want it adopted", rec, owned)
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "theirs\n" {
		t.Fatalf("the note went through the link: %q, %v", got, err)
	}
}

// A task somebody holds a lease on is being worked: a session's own tasks_claim is refused there,
// so the adoption leaves it too and still adopts the rest. It is the one task the adoption lists to
// try again, and a retry while the lease is held leaves it again. Nothing waits for the lease: the
// retry made once it ended adopts the claim, notes it once, and reads no whole queue.
func TestAdoptSessionClaimsLeavesATaskSomebodyLeases(t *testing.T) {
	root := t.TempDir()
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "codex")
	sessionClaims(t, root, old, "free", "leased")
	lease, _, err := TryTaskLease(root, mustTask(t, root, "leased"), testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v", err)
	}
	defer lease.Release()
	stop()
	before, _ := taskOwned(t, root, "leased")
	if _, err := ClaimSessionTask(root, mustTask(t, root, "leased"), me); !errors.Is(err, ErrTaskLeased) {
		t.Fatalf("fixture: a session's own claim on the leased task = %v; want the lease refusal", err)
	}

	ids, leased, err := AdoptSessionClaims(root, []string{root}, old, me)
	held := []LeasedClaim{{Root: root, ID: "leased"}}
	if err != nil || !slices.Equal(ids, []string{"free"}) || !slices.Equal(leased, held) {
		t.Fatalf("AdoptSessionClaims = %v, %v, %v; want [free], the leased task to try again, and no error", ids, leased, err)
	}
	if adopted, err := adoptedUnderLocks(root, "leased", old, me); !errors.Is(err, ErrTaskLeased) || adopted {
		t.Fatalf("adoption of a leased task under the locks = %t, %v; want the lease refusal", adopted, err)
	}
	if ids, still, err := RetryLeasedClaims(root, leased, old, me); err != nil || len(ids) != 0 || !slices.Equal(still, held) {
		t.Fatalf("retry while the lease is held = %v, %v, %v; want the task still held back", ids, still, err)
	}
	if now, owned := taskOwned(t, root, "leased"); !owned || !reflect.DeepEqual(now, before) {
		t.Fatalf("a leased task's claim changed: %+v, %t\nwas: %+v", now, owned, before)
	}
	if log := taskLogOf(t, root, "leased"); strings.Contains(log, claimFollowedRestart) {
		t.Fatalf("a task left alone got the adoption note:\n%s", log)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	reads := taskTreeReads.Load()
	if ids, still, err := RetryLeasedClaims(root, leased, old, me); err != nil || !slices.Equal(ids, []string{"leased"}) || len(still) != 0 {
		t.Fatalf("retry once the lease ended = %v, %v, %v; want [leased] and nothing left to try", ids, still, err)
	}
	if got := taskTreeReads.Load() - reads; got != 0 {
		t.Fatalf("a retry read %d whole queues, want none", got)
	}
	if now, owned := taskOwned(t, root, "leased"); !owned || now.ActorPID != me.PID || now.ActorStart != me.StartToken {
		t.Fatalf("claim after the retry = %+v, %t; want it adopted", now, owned)
	}
	if log := taskLogOf(t, root, "leased"); strings.Count(log, claimFollowedRestart) != 1 {
		t.Fatalf("log.md after the retry adopted the claim = %q; want one adoption note", log)
	}
	if ids, still, err := RetryLeasedClaims(root, leased, old, me); err != nil || len(ids) != 0 || len(still) != 0 {
		t.Fatalf("a retry after the claim moved = %v, %v, %v; want nothing", ids, still, err)
	}
}

// A claim a lease held back can change hands before it is tried again: another agent's plain claim
// takes the stopped claim while the lease is still held, which a host claim may do. The retry then
// leaves that claim exactly as it is, notes nothing, and lists nothing to try again.
func TestRetryLeasedClaimsLeavesAClaimThatChangedHands(t *testing.T) {
	root := t.TempDir()
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "codex")
	taker, _ := sleeperActor(t, "qa")
	sessionClaims(t, root, old, "leased")
	lease, _, err := TryTaskLease(root, mustTask(t, root, "leased"), testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("fixture lease: %v", err)
	}
	defer lease.Release()
	stop()
	ids, leased, err := AdoptSessionClaims(root, []string{root}, old, me)
	if err != nil || len(ids) != 0 || !slices.Equal(leased, []LeasedClaim{{Root: root, ID: "leased"}}) {
		t.Fatalf("AdoptSessionClaims = %v, %v, %v; want the leased task to try again", ids, leased, err)
	}
	if code, err := tasksFolderMoveWith(root, []string{"leased"}, StateInProgress, "claim", claimOptions{actor: taker}); code != 0 || err != nil {
		t.Fatalf("fixture: another agent's claim over the stopped one = %d, %v", code, err)
	}
	before, _ := taskOwned(t, root, "leased")
	if before.ActorPID != taker.PID {
		t.Fatalf("fixture: claim = %+v; want it to name the other agent, PID %d", before, taker.PID)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}

	if ids, still, err := RetryLeasedClaims(root, leased, old, me); err != nil || len(ids) != 0 || len(still) != 0 {
		t.Fatalf("retry after the claim changed hands = %v, %v, %v; want nothing adopted and nothing left to try", ids, still, err)
	}
	if now, owned := taskOwned(t, root, "leased"); !owned || !reflect.DeepEqual(now, before) {
		t.Fatalf("a claim that changed hands changed again: %+v, %t\nwas: %+v", now, owned, before)
	}
	if log := taskLogOf(t, root, "leased"); strings.Contains(log, claimFollowedRestart) {
		t.Fatalf("a claim that changed hands got the adoption note:\n%s", log)
	}
}

// The box writes the project's queue list and can swap a folder above a queue for a link to
// another project. Such a queue is refused, as the box's own task tools refuse it, never followed:
// the claims the old supervisor holds there stay, nothing is written there, and a real queue
// beside it is still adopted.
func TestAdoptSessionClaimsRefusesAQueueReachedThroughALink(t *testing.T) {
	top := t.TempDir()
	inside := filepath.Join(top, "app", ".agent", "tasks")
	elsewhere := filepath.Join(t.TempDir(), ".agent")
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "codex")
	sessionClaims(t, inside, old, "ours")
	sessionClaims(t, filepath.Join(elsewhere, "tasks"), old, "theirs")
	beforeLog := taskLogOf(t, filepath.Join(elsewhere, "tasks"), "theirs")
	if err := os.Symlink(elsewhere, filepath.Join(top, ".agent")); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(top, ".agent", "tasks")
	stop()
	// The link is all that stands between the adoption and the other project's claim.
	before, owned := taskOwned(t, linked, "theirs")
	if !owned || before.ActorPID != old.PID {
		t.Fatalf("fixture: the claim seen through the link = %+v, %t", before, owned)
	}

	ids, leased, err := AdoptSessionClaims(top, []string{linked, inside}, old, me)
	if err == nil || !strings.Contains(err.Error(), "refusing task queue "+linked) || !slices.Equal(ids, []string{"ours"}) || len(leased) != 0 {
		t.Fatalf("AdoptSessionClaims = %v, %v, %v; want [ours], the linked queue refused and nothing to try again", ids, leased, err)
	}
	if now, owned := taskOwned(t, linked, "theirs"); !owned || !reflect.DeepEqual(now, before) {
		t.Fatalf("a claim reached through a link changed: %+v, %t\nwas: %+v", now, owned, before)
	}
	if log := taskLogOf(t, filepath.Join(elsewhere, "tasks"), "theirs"); log != beforeLog {
		t.Fatalf("the adoption wrote into the linked project:\n%s", log)
	}
}

// Completion is where a restarted session used to need a new claim: a task several commits carry
// the trailer of closes only for the session that holds it, and a claim under the old supervisor's
// process is not the returning session's. After the adoption it is.
func TestAnAdoptedClaimClosesItsTaskWithNoNewClaim(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	repo, _ := gitRepo(t)
	root := filepath.Join(repo, ".agent", "tasks")
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "claude")
	sessionClaims(t, root, old, "work")
	threeBoundCommits(t, repo, "work")
	stop()
	if _, err := CompleteBoxTask(repo, root, mustTask(t, root, "work"), me); !strings.Contains(fmt.Sprint(err), "this session has not claimed it") {
		t.Fatalf("close under the stopped supervisor's claim = %v; want it refused until the claim is the session's", err)
	}
	if adopted, _, err := AdoptSessionClaims(root, []string{root}, old, me); err != nil || !slices.Equal(adopted, []string{"work"}) {
		t.Fatalf("AdoptSessionClaims = %v, %v; want [work]", adopted, err)
	}
	if _, err := CompleteBoxTask(repo, root, mustTask(t, root, "work"), me); err != nil {
		t.Fatalf("close after the adoption = %v; want it with no new claim", err)
	}
	if done := mustTask(t, root, "work"); done.State != StateDone {
		t.Fatalf("task is %s after the close, want done", done.State)
	}
}

// Nothing is adopted from a process that still runs, however the call is made: taking a live claim
// over stays a person's --force. Once it stops, the same call adopts.
func TestAdoptSessionClaimsLeavesALivePredecessorsClaims(t *testing.T) {
	root := t.TempDir()
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "codex")
	sessionClaims(t, root, old, "running")
	for name, try := range map[string]func() (bool, error){
		"scan": func() (bool, error) {
			ids, leased, err := AdoptSessionClaims(root, []string{root}, old, me)
			return len(ids) != 0 || len(leased) != 0, err
		},
		"under the locks": func() (bool, error) { return adoptedUnderLocks(root, "running", old, me) },
	} {
		if adopted, err := try(); err != nil || adopted {
			t.Fatalf("%s: adoption from a live process = %t, %v; want nothing", name, adopted, err)
		}
		if rec, owned := taskOwned(t, root, "running"); !owned || rec.ActorPID != old.PID || rec.ActorStart != old.StartToken {
			t.Fatalf("%s: a live process lost its claim: %+v, %t", name, rec, owned)
		}
	}
	// A session never adopts from itself, and an identity nothing can check names nobody.
	if ids, _, err := AdoptSessionClaims(root, []string{root}, me, me); err != nil || len(ids) != 0 {
		t.Fatalf("adoption from the session's own process = %v, %v; want nothing", ids, err)
	}
	if _, _, err := AdoptSessionClaims(root, []string{root}, ClaimActor{PID: old.PID}, me); err == nil {
		t.Fatal("adoption from a process with no start token must be refused")
	}
	if _, _, err := AdoptSessionClaims(root, []string{root}, old, ClaimActor{}); err == nil {
		t.Fatal("adoption by a process with no identity must be refused")
	}
	stop()
	if ids, _, err := AdoptSessionClaims(root, []string{root}, old, me); err != nil || !slices.Equal(ids, []string{"running"}) {
		t.Fatalf("adoption once the process stopped = %v, %v; want [running]", ids, err)
	}
}

// Only a claim that still names the gone predecessor moves. One that changed hands, was released,
// names another stopped process, names a later process that got the predecessor's pid, belongs to
// a person or to a fork, or that a forced claim took from the adopting process stays exactly as it
// is, and its log.md gets no note.
func TestAdoptSessionClaimsLeavesEveryClaimThatIsNotThePredecessors(t *testing.T) {
	root := t.TempDir()
	me := selfActor(t, "claude")
	old, stop := sleeperActor(t, "codex")
	stranger, stopStranger := sleeperActor(t, "gemini")
	taker, _ := sleeperActor(t, "qa")
	claim := func(id string, actor ClaimActor, force bool) {
		t.Helper()
		if code, err := tasksFolderMoveWith(root, []string{id}, StateInProgress, "claim", claimOptions{actor: actor, force: force}); code != 0 || err != nil {
			t.Fatalf("fixture claim %s by %+v = %d, %v", id, actor, code, err)
		}
	}
	sessionClaims(t, root, old, "taken-over", "released", "queued")
	sessionClaims(t, root, stranger, "strangers")
	// Another session's supervisor, started later under the pid the old one had, and stopped too:
	// the pid alone does not make its claim the old one's.
	sessionClaims(t, root, ClaimActor{Label: "codex", PID: old.PID, StartToken: starttoken.Stale()}, "reused-pid")
	taskForLease(t, root, StateTodo, "persons")
	claim("persons", ClaimActor{}, false)
	// A person forced this one away from the adopting process and gave it to the old one.
	taskForLease(t, root, StateTodo, "forced-away")
	claim("forced-away", me, false)
	claim("forced-away", old, true)
	forked := taskForLease(t, root, StateInProgress, "forked")
	instance, err := EnsureTaskInstance(root, forked)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	if err := writeTaskOwnerRecord(root, TaskOwnerRecord{Version: taskOwnershipRecordVersion, TaskID: forked.ID, Kind: TaskOwnerFork, Task: &instance, Fork: &ForkTaskOwner{
		Fork: forkspace.Identity{Name: "web", Generation: forkspace.Generation(strings.Repeat("a", 32))}, AssignmentID: strings.Repeat("b", 32), Phase: ForkAssignmentWorking,
		Projection: filepath.Join(t.TempDir(), "projection"), BaselineHead: strings.Repeat("c", 40), AssignedAt: stamp, UpdatedAt: stamp,
	}}); err != nil {
		t.Fatal(err)
	}
	stop()
	stopStranger()
	// The old supervisor's claims moved on before the new one looked: another agent's plain claim
	// took one, a release handed one back, and one was left claimed in todo by a release cut short.
	claim("taken-over", taker, false)
	if err := ReleaseSessionTask(root, mustTask(t, root, "released"), taker); err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(root, mustTask(t, root, "queued"), StateTodo); err != nil {
		t.Fatal(err)
	}
	kept := []string{"taken-over", "queued", "strangers", "reused-pid", "persons", "forced-away", "forked"}
	before := map[string]TaskOwnerRecord{}
	for _, id := range kept {
		before[id], _ = taskOwned(t, root, id)
	}

	if ids, leased, err := AdoptSessionClaims(root, []string{root, filepath.Join(root, "no-such-queue")}, old, me); err != nil || len(ids) != 0 || len(leased) != 0 {
		t.Fatalf("AdoptSessionClaims = %v, %v, %v; want nothing adopted and nothing to try again", ids, leased, err)
	}
	// The same answer under the owner lock, where a claim that changed after the scan is caught.
	// The scan alone keeps the todo task: its claim is one a release meant to drop.
	for _, id := range []string{"taken-over", "released", "strangers", "reused-pid", "persons", "forced-away", "forked"} {
		if adopted, err := adoptedUnderLocks(root, id, old, me); err != nil || adopted {
			t.Fatalf("%s: adoption under the locks = %t, %v; want it left alone", id, adopted, err)
		}
	}
	for _, id := range kept {
		if now, owned := taskOwned(t, root, id); !owned || !reflect.DeepEqual(now, before[id]) {
			t.Fatalf("%s: claim changed: %+v, %t\nwas: %+v", id, now, owned, before[id])
		}
		if log := taskLogOf(t, root, id); strings.Contains(log, claimFollowedRestart) {
			t.Fatalf("%s: a claim left alone got the adoption note:\n%s", id, log)
		}
	}
	if _, owned := taskOwned(t, root, "released"); owned {
		t.Fatal("a released task got a claim back")
	}
	if rec := before["forced-away"]; rec.ActorPID != old.PID || rec.TakenFromPID != me.PID {
		t.Fatalf("fixture: forced-away = %+v; want the old process's forced claim over this one", rec)
	}
	if rec := before["reused-pid"]; rec.ActorPID != old.PID || rec.ActorStart == old.StartToken || ownerProcessLive(rec) {
		t.Fatalf("fixture: reused-pid = %+v; want a stopped claim under the old pid with another start token", rec)
	}
}

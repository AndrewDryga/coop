package tasks

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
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

// An editor restarted: the supervisor that served a thread is gone, and the one that reloads the
// thread takes its claims over. Only the process changes on each record. The queue then shows the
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
	for _, id := range ids {
		before[id], _ = taskOwned(t, root, id)
	}
	stop()
	if out := listing(t, root); strings.Count(out, "Owner process has stopped") != len(ids) {
		t.Fatalf("before the adoption every claim must read as stopped:\n%s", out)
	}

	adopted, err := AdoptSessionClaims([]string{root}, old, me)
	if err != nil || !slices.Equal(slices.Sorted(slices.Values(adopted)), ids) {
		t.Fatalf("AdoptSessionClaims = %v, %v; want %v", adopted, err, ids)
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
	if released, err := ReleaseGoneOwners([]string{root}); err != nil || len(released) != 0 {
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
	// A second pass finds nothing left that names the old process.
	if again, err := AdoptSessionClaims([]string{root}, old, me); err != nil || len(again) != 0 {
		t.Fatalf("second adoption = %v, %v; want nothing", again, err)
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
	if err := CompleteBoxTask(repo, root, mustTask(t, root, "work"), me); !strings.Contains(fmt.Sprint(err), "this session has not claimed it") {
		t.Fatalf("close under the stopped supervisor's claim = %v; want it refused until the claim is the session's", err)
	}
	if adopted, err := AdoptSessionClaims([]string{root}, old, me); err != nil || !slices.Equal(adopted, []string{"work"}) {
		t.Fatalf("AdoptSessionClaims = %v, %v; want [work]", adopted, err)
	}
	if err := CompleteBoxTask(repo, root, mustTask(t, root, "work"), me); err != nil {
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
			ids, err := AdoptSessionClaims([]string{root}, old, me)
			return len(ids) != 0, err
		},
		"under the owner lock": func() (bool, error) { return adoptSessionClaim(root, "running", old, me) },
	} {
		if adopted, err := try(); err != nil || adopted {
			t.Fatalf("%s: adoption from a live process = %t, %v; want nothing", name, adopted, err)
		}
		if rec, owned := taskOwned(t, root, "running"); !owned || rec.ActorPID != old.PID || rec.ActorStart != old.StartToken {
			t.Fatalf("%s: a live process lost its claim: %+v, %t", name, rec, owned)
		}
	}
	// A session never adopts from itself, and an identity nothing can check names nobody.
	if ids, err := AdoptSessionClaims([]string{root}, me, me); err != nil || len(ids) != 0 {
		t.Fatalf("adoption from the session's own process = %v, %v; want nothing", ids, err)
	}
	if _, err := AdoptSessionClaims([]string{root}, ClaimActor{PID: old.PID}, me); err == nil {
		t.Fatal("adoption from a process with no start token must be refused")
	}
	if _, err := AdoptSessionClaims([]string{root}, old, ClaimActor{}); err == nil {
		t.Fatal("adoption by a process with no identity must be refused")
	}
	stop()
	if ids, err := AdoptSessionClaims([]string{root}, old, me); err != nil || !slices.Equal(ids, []string{"running"}) {
		t.Fatalf("adoption once the process stopped = %v, %v; want [running]", ids, err)
	}
}

// Only a claim that still names the gone predecessor moves. One that changed hands, was released,
// names another stopped process, belongs to a person or to a fork, or that a forced claim took
// from the adopting process stays exactly as it is.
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
	kept := []string{"taken-over", "queued", "strangers", "persons", "forced-away", "forked"}
	before := map[string]TaskOwnerRecord{}
	for _, id := range kept {
		before[id], _ = taskOwned(t, root, id)
	}

	if ids, err := AdoptSessionClaims([]string{root, filepath.Join(root, "no-such-queue")}, old, me); err != nil || len(ids) != 0 {
		t.Fatalf("AdoptSessionClaims = %v, %v; want nothing adopted", ids, err)
	}
	// The same answer under the owner lock, where a claim that changed after the scan is caught.
	// The scan alone keeps the todo task: its claim is one a release meant to drop.
	for _, id := range []string{"taken-over", "released", "strangers", "persons", "forced-away", "forked"} {
		if adopted, err := adoptSessionClaim(root, id, old, me); err != nil || adopted {
			t.Fatalf("%s: adoption under the owner lock = %t, %v; want it left alone", id, adopted, err)
		}
	}
	for _, id := range kept {
		if now, owned := taskOwned(t, root, id); !owned || !reflect.DeepEqual(now, before[id]) {
			t.Fatalf("%s: claim changed: %+v, %t\nwas: %+v", id, now, owned, before[id])
		}
	}
	if _, owned := taskOwned(t, root, "released"); owned {
		t.Fatal("a released task got a claim back")
	}
	if rec := before["forced-away"]; rec.ActorPID != old.PID || rec.TakenFromPID != me.PID {
		t.Fatalf("fixture: forced-away = %+v; want the old process's forced claim over this one", rec)
	}
}

package tasks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

type candidateRoundFixture struct {
	repo        string
	workspace   string
	root        string
	identity    forkspace.Identity
	assignments []ForkAssignment
}

func newCandidateRoundFixture(t *testing.T, ids ...string) candidateRoundFixture {
	t.Helper()
	// Both config doors shut in the process environment, which git() and the fork code under test
	// both run git with: a developer's commit.gpgsign would sign these commits with their key
	// (.agent/kb/rules/hermetic-git-tests.md).
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "rounds")
	git(t, workspace, "init", "-q", "-b", "main")
	writeTaskFile(t, filepath.Join(workspace, "base.txt"), "base\n")
	git(t, workspace, "add", "base.txt")
	git(t, workspace, "commit", "-qm", "base")
	root := filepath.Join(t.TempDir(), "tasks")
	for _, id := range ids {
		taskWithCompletedChecklist(t, root, StateTodo, id)
	}
	fixture := candidateRoundFixture{repo: repo, workspace: workspace, root: root, identity: identity}
	for range ids {
		assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
			AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
			BaselineHead: forkspace.GitOut(workspace, "rev-parse", "HEAD"), LeaseOwner: testLeaseOwner(),
		})
		if err != nil || assignment.Outcome != ForkAssignmentSelected {
			t.Fatalf("assign candidate task: %+v, %v", assignment, err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
		projected, ok := mustCurrentTask(t, assignment.Owner.Projection, assignment.Task.Item.ID)
		if !ok {
			t.Fatalf("projection %s is missing", assignment.Task.Item.ID)
		}
		if err := MoveTaskDir(assignment.Owner.Projection, projected, StateDone); err != nil {
			t.Fatal(err)
		}
		if _, err := AcceptForkProjection(repo, root, assignment.Task.Item.ID, assignment.Owner); err != nil {
			t.Fatal(err)
		}
		fixture.assignments = append(fixture.assignments, assignment)
	}
	return fixture
}

func (f candidateRoundFixture) headTree() (string, string) {
	return forkspace.GitOut(f.workspace, "rev-parse", "HEAD"), forkspace.GitOut(f.workspace, "rev-parse", "HEAD^{tree}")
}

func authorizeCandidateReviewForTest(t *testing.T, repo string, identity forkspace.Identity, candidateID string) {
	t.Helper()
	unlock, err := forkspace.LockState(repo, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	state, exists, err := readForkCandidateState(repo, identity)
	if err != nil || !exists || state.manifest == nil || state.manifest.Phase != forkCandidateReviewing ||
		state.manifest.Pending.ID != candidateID {
		t.Fatalf("candidate review state = %+v, exists=%v, err=%v", state, exists, err)
	}
	manifest := *state.manifest
	manifest.Phase, manifest.UpdatedAt = forkCandidatePublishing, time.Now().UTC()
	if err := writeForkCandidateManifest(repo, manifest); err != nil {
		t.Fatal(err)
	}
}

func TestForkCandidateRoundsRequireFreshReviewAndRetainHistory(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha", "beta")
	head, tree := f.headTree()
	review, exists, err := BeginForkCandidateReview(f.repo, f.identity, head, tree)
	if err != nil || !exists || !review.Required || review.Round != 1 || review.PreviousRound != 0 {
		t.Fatalf("round one review = %+v, exists=%v err=%v", review, exists, err)
	}
	if _, published, err := PublishForkCandidate(f.repo, f.identity, head, tree); err == nil || published || !strings.Contains(err.Error(), "fresh final review") {
		t.Fatalf("unreviewed publish = published %v, err %v", published, err)
	}
	if err := AuthorizeForkCandidateReview(f.repo, f.identity, review.Candidate.ID); err != nil {
		t.Fatal(err)
	}
	candidate, published, err := PublishForkCandidate(f.repo, f.identity, head, tree)
	if err != nil || !published || candidate.ID != review.Candidate.ID {
		t.Fatalf("round one publication = %+v, published=%v err=%v", candidate, published, err)
	}
	refs := []forkCandidateRef{{Round: 1, ID: candidate.ID}}
	for round := uint64(2); round <= 3; round++ {
		path := filepath.Join(f.workspace, "fix-"+string(rune('0'+round))+".txt")
		writeTaskFile(t, path, "fixed\n")
		git(t, f.workspace, "add", filepath.Base(path))
		git(t, f.workspace, "commit", "-qm", "fix reviewed candidate")
		head, tree = f.headTree()
		transition, err := SupersedeStaleForkCandidate(f.repo, f.identity, head)
		if err != nil || !transition.Started {
			t.Fatalf("round %d supersession = %+v, %v", round, transition, err)
		}
		if _, active, err := ReadForkCandidate(f.repo, f.identity); err != nil || active {
			t.Fatalf("superseding round %d stayed landable: %v, %v", round, active, err)
		}
		review, exists, err = BeginForkCandidateReview(f.repo, f.identity, head, tree)
		if err != nil || !exists || !review.Required || review.Round != round || review.PreviousRound != round-1 {
			t.Fatalf("round %d review = %+v, exists=%v err=%v", round, review, exists, err)
		}
		if err := AuthorizeForkCandidateReview(f.repo, f.identity, review.Candidate.ID); err != nil {
			t.Fatal(err)
		}
		candidate, published, err = PublishForkCandidate(f.repo, f.identity, head, tree)
		if err != nil || !published || candidate.ID != review.Candidate.ID {
			t.Fatalf("round %d publication = %+v, published=%v err=%v", round, candidate, published, err)
		}
		refs = append(refs, forkCandidateRef{Round: round, ID: candidate.ID})
	}
	for _, ref := range refs {
		if _, err := readForkCandidateRound(f.repo, f.identity, ref); err != nil {
			t.Fatalf("retained round %d: %v", ref.Round, err)
		}
	}
	for _, assignment := range candidate.Assignments {
		if err := FinalizeForkCandidateTask(f.repo, candidate, assignment); err != nil {
			t.Fatalf("finalize %s: %v", assignment.Index.Task.Ref.ID, err)
		}
	}
	if err := MarkForkCandidateLandedLocked(f.repo, candidate); err != nil {
		t.Fatal(err)
	}
	wrongReplay := candidate
	wrongReplay.Head = strings.Repeat("f", 40)
	if err := MarkForkCandidateLandedLocked(f.repo, wrongReplay); err == nil || !strings.Contains(err.Error(), "changed before finalization") {
		t.Fatalf("terminal replay accepted another candidate: %v", err)
	}
	summary, err := ReadForkTaskStateSummary(f.repo, f.identity)
	if err != nil || summary.Active() || summary.Candidate || summary.CandidatePhase != forkCandidateLanded || summary.CandidateRound != 3 {
		t.Fatalf("landed candidate summary = %+v, %v", summary, err)
	}
	unlock, err := forkspace.LockState(f.repo, f.identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	err = forkspace.RemoveGenerationIfMatchesLocked(f.repo, f.identity)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		if _, err := readForkCandidateRound(f.repo, f.identity, ref); err != nil {
			t.Fatalf("round %d lost with generation cleanup: %v", ref.Round, err)
		}
	}
}

func TestForkCandidateReviewRejectsStaleSnapshotAndFreezesAssignments(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	taskWithCompletedChecklist(t, f.root, StateTodo, "later")
	head, tree := f.headTree()
	review, exists, err := BeginForkCandidateReview(f.repo, f.identity, head, tree)
	if err != nil || !exists || !review.Required {
		t.Fatalf("begin review = %+v, exists=%v err=%v", review, exists, err)
	}
	next, err := AssignForkTask([]string{f.root}, ForkAssignmentRequest{
		AuthorityRepo: f.repo, Fork: f.identity, WorkspaceRoot: f.workspace,
		BaselineHead: head, LeaseOwner: testLeaseOwner(),
	})
	if err != nil || next.Outcome != ForkAssignmentExecutorDrained || next.Lease != nil {
		t.Fatalf("reviewing candidate admitted another assignment: %+v, %v", next, err)
	}
	git(t, f.workspace, "commit", "--allow-empty", "-qm", "same tree, different head")
	if err := AuthorizeForkCandidateReview(f.repo, f.identity, review.Candidate.ID); err == nil || !strings.Contains(err.Error(), "changed during") {
		t.Fatalf("same-tree HEAD mutation authorization = %v", err)
	}
	newHead, newTree := f.headTree()
	replacement, exists, err := BeginForkCandidateReview(f.repo, f.identity, newHead, newTree)
	if err != nil || !exists || !replacement.Required || replacement.Candidate.ID == review.Candidate.ID {
		t.Fatalf("replacement review = %+v, exists=%v err=%v", replacement, exists, err)
	}
	if err := AuthorizeForkCandidateReview(f.repo, f.identity, review.Candidate.ID); err == nil || !strings.Contains(err.Error(), "no longer current") {
		t.Fatalf("stale candidate ID authorization = %v", err)
	}
	projected, ok := mustCurrentTask(t, f.assignments[0].Owner.Projection, "alpha")
	if !ok {
		t.Fatal("projection disappeared")
	}
	writeTaskFile(t, filepath.Join(projected.Dir, "state.md"), "changed after review\n")
	if err := AuthorizeForkCandidateReview(f.repo, f.identity, replacement.Candidate.ID); err == nil || !strings.Contains(err.Error(), "projection changed") {
		t.Fatalf("changed projection authorization = %v", err)
	}
}

func TestForkCandidateTransitionsAllFenceOnLandIntentPresence(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	head, tree := f.headTree()
	review, exists, err := BeginForkCandidateReview(f.repo, f.identity, head, tree)
	if err != nil || !exists || !review.Required {
		t.Fatalf("begin review = %+v, %v, %v", review, exists, err)
	}
	landPath := forkspace.LandIntentPath(f.repo, f.identity)
	writeLandIntent := func() {
		if err := os.WriteFile(landPath, []byte("any pending phase\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeLandIntent := func() {
		if err := os.Remove(landPath); err != nil {
			t.Fatal(err)
		}
	}
	writeLandIntent()
	if _, _, err := BeginForkCandidateReview(f.repo, f.identity, head, tree); err == nil || !strings.Contains(err.Error(), "unfinished merge") {
		t.Fatalf("begin crossed land intent: %v", err)
	}
	if err := AuthorizeForkCandidateReview(f.repo, f.identity, review.Candidate.ID); err == nil || !strings.Contains(err.Error(), "unfinished merge") {
		t.Fatalf("authorize crossed land intent: %v", err)
	}
	removeLandIntent()
	if err := AuthorizeForkCandidateReview(f.repo, f.identity, review.Candidate.ID); err != nil {
		t.Fatal(err)
	}
	writeLandIntent()
	if _, _, err := PublishForkCandidate(f.repo, f.identity, head, tree); err == nil || !strings.Contains(err.Error(), "unfinished merge") {
		t.Fatalf("publish crossed land intent: %v", err)
	}
	removeLandIntent()
	if _, published, err := PublishForkCandidate(f.repo, f.identity, head, tree); err != nil || !published {
		t.Fatalf("publish after land intent removal = %v, %v", published, err)
	}
	git(t, f.workspace, "commit", "--allow-empty", "-qm", "descendant")
	head, _ = f.headTree()
	writeLandIntent()
	if _, err := SupersedeStaleForkCandidate(f.repo, f.identity, head); err == nil || !strings.Contains(err.Error(), "unfinished merge") {
		t.Fatalf("supersession crossed land intent: %v", err)
	}
}

func TestForkCandidateReviewReplacementMustDescendFromReviewedRound(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	head, tree := f.headTree()
	candidate, published, err := reviewAndPublishForkCandidate(t, f.repo, f.identity, head, tree)
	if err != nil || !published {
		t.Fatalf("publish round one = %+v, %v, %v", candidate, published, err)
	}
	writeTaskFile(t, filepath.Join(f.workspace, "descendant.txt"), "descendant\n")
	git(t, f.workspace, "add", "descendant.txt")
	git(t, f.workspace, "commit", "-qm", "descendant")
	descendantHead, descendantTree := f.headTree()
	if transition, err := SupersedeStaleForkCandidate(f.repo, f.identity, descendantHead); err != nil || !transition.Started {
		t.Fatalf("start supersession = %+v, %v", transition, err)
	}
	review, exists, err := BeginForkCandidateReview(f.repo, f.identity, descendantHead, descendantTree)
	if err != nil || !exists || !review.Required {
		t.Fatalf("begin descendant review = %+v, %v, %v", review, exists, err)
	}
	git(t, f.workspace, "checkout", "--orphan", "unrelated-review")
	git(t, f.workspace, "commit", "--allow-empty", "-qm", "unrelated replacement")
	unrelatedHead, unrelatedTree := f.headTree()
	if _, _, err := BeginForkCandidateReview(f.repo, f.identity, unrelatedHead, unrelatedTree); err == nil ||
		!strings.Contains(err.Error(), "no longer descends") {
		t.Fatalf("non-descendant review replacement = %v", err)
	}
	status, exists, err := ReadForkCandidateRoundStatus(f.repo, f.identity)
	if err != nil || !exists || status.Phase != forkCandidateReviewing || status.PendingID != review.Candidate.ID {
		t.Fatalf("rejected replacement changed frozen review = %+v, %v, %v", status, exists, err)
	}
}

// A reviewed round whose merge conflicted may be followed by a HEAD rebased onto the exact parent
// commit the merge recorded, and only by one that adds commits of its own on top of it. The rebased
// HEAD is a new pending round that needs its own review; publishing it closes the request.
func TestForkCandidateRebaseRequestAdmitsOnlyARebaseOntoItsParent(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	base := forkspace.GitOut(f.workspace, "rev-parse", "HEAD")
	writeTaskFile(t, filepath.Join(f.workspace, "fork.txt"), "fork\n")
	git(t, f.workspace, "add", "fork.txt")
	git(t, f.workspace, "commit", "-qm", "fork work\n\nCoop-Task: alpha")
	head, tree := f.headTree()
	candidate, published, err := reviewAndPublishForkCandidate(t, f.repo, f.identity, head, tree)
	if err != nil || !published {
		t.Fatalf("publish round one = %+v, %v, %v", candidate, published, err)
	}
	git(t, f.workspace, "checkout", "-q", "-b", "parent", base)
	writeTaskFile(t, filepath.Join(f.workspace, "parent.txt"), "parent\n")
	git(t, f.workspace, "add", "parent.txt")
	git(t, f.workspace, "commit", "-qm", "parent work")
	onto := forkspace.GitOut(f.workspace, "rev-parse", "HEAD")
	git(t, f.workspace, "checkout", "-q", "main")
	git(t, f.workspace, "rebase", "-q", onto)
	rebased, rebasedTree := f.headTree()

	if _, err := SupersedeStaleForkCandidate(f.repo, f.identity, rebased); err == nil || !strings.Contains(err.Error(), "no longer descends") {
		t.Fatalf("a rebase nobody asked for = %v; want the ancestry refusal", err)
	}
	request := func(candidate ForkCandidate, onto string) error {
		unlock, err := forkspace.LockState(f.repo, f.identity.Name)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		return RequestForkCandidateRebaseLocked(f.repo, candidate, onto, "parent", "")
	}
	// A skipped commit's request waits for a person, and an isolated fork's merge refusals are only
	// records for ls: no rebase onto their parent commit is admitted.
	for _, cause := range []string{RebaseCauseSkipped, RebaseCauseIsolatedConflict, RebaseCauseIsolatedChanged} {
		unlock, err := forkspace.LockState(f.repo, f.identity.Name)
		if err != nil {
			t.Fatal(err)
		}
		if err := RequestForkCandidateRebaseLocked(f.repo, candidate, onto, "parent", cause); err != nil {
			t.Fatal(err)
		}
		unlock()
		if _, err := SupersedeStaleForkCandidate(f.repo, f.identity, rebased); err == nil || !strings.Contains(err.Error(), "no longer descends") {
			t.Fatalf("a rebase under a %s request = %v; want the ancestry refusal", cause, err)
		}
	}
	other := candidate
	other.ID = newAssignmentID()
	if err := request(other, onto); err == nil {
		t.Fatal("a rebase request for another candidate was recorded")
	}
	if err := request(candidate, "not-a-commit"); err == nil {
		t.Fatal("a rebase request without an exact commit was recorded")
	}
	if err := request(candidate, onto); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := ReadForkCandidateRebase(f.repo, f.identity); err != nil || !ok || got.Onto != onto || got.Branch != "parent" {
		t.Fatalf("rebase request = %+v, %v, %v; want %s", got, ok, err, onto)
	}
	// The parent commit itself carries none of the fork's work, and an unrelated history builds on
	// neither the reviewed round nor the parent.
	if _, err := SupersedeStaleForkCandidate(f.repo, f.identity, onto); err == nil {
		t.Fatal("the parent commit itself was taken as the rebased fork")
	}
	git(t, f.workspace, "checkout", "-q", "--orphan", "unrelated")
	git(t, f.workspace, "commit", "-q", "--allow-empty", "-m", "unrelated")
	unrelated := forkspace.GitOut(f.workspace, "rev-parse", "HEAD")
	git(t, f.workspace, "checkout", "-q", "main")
	if _, err := SupersedeStaleForkCandidate(f.repo, f.identity, unrelated); err == nil {
		t.Fatal("an unrelated history was taken as the rebased fork")
	}
	// A merge above onto is no rebase: one that brings the reviewed commits in by merging them keeps
	// the merge a later merge would flatten.
	git(t, f.workspace, "checkout", "-q", "--detach", onto)
	git(t, f.workspace, "merge", "-q", "--no-ff", "-m", "merge the reviewed round in", head)
	merged := forkspace.GitOut(f.workspace, "rev-parse", "HEAD")
	git(t, f.workspace, "checkout", "-q", "main")
	if _, err := SupersedeStaleForkCandidate(f.repo, f.identity, merged); !errors.Is(err, ErrForkMergeCommits) {
		t.Fatalf("a merge onto the parent = %v; want the merge-commit refusal, not a false ancestry one", err)
	}

	if transition, err := SupersedeStaleForkCandidate(f.repo, f.identity, rebased); err != nil || !transition.Started {
		t.Fatalf("supersede with the rebased HEAD = %+v, %v", transition, err)
	}
	if _, active, err := ReadForkCandidate(f.repo, f.identity); err != nil || active {
		t.Fatalf("the conflicting round stayed landable: %v, %v", active, err)
	}
	review, exists, err := BeginForkCandidateReview(f.repo, f.identity, rebased, rebasedTree)
	if err != nil || !exists || !review.Required || review.Round != 2 || review.Candidate.Head != rebased {
		t.Fatalf("review of the rebased HEAD = %+v, %v, %v", review, exists, err)
	}
	if _, published, err := PublishForkCandidate(f.repo, f.identity, rebased, rebasedTree); err == nil || published {
		t.Fatalf("an unreviewed rebase was published: %v, %v", published, err)
	}
	if got, ok, err := ReadForkCandidateRebase(f.repo, f.identity); err != nil || !ok || got.Onto != onto || got.Branch != "parent" {
		t.Fatalf("rebase request during the review = %+v, %v, %v; want it kept", got, ok, err)
	}
	authorizeCandidateReviewForTest(t, f.repo, f.identity, review.Candidate.ID)
	if published, ok, err := PublishForkCandidate(f.repo, f.identity, rebased, rebasedTree); err != nil || !ok || published.ID != review.Candidate.ID {
		t.Fatalf("publish the reviewed rebase = %+v, %v, %v", published, ok, err)
	}
	if _, ok, err := ReadForkCandidateRebase(f.repo, f.identity); err != nil || ok {
		t.Fatalf("rebase request after publication = %v, %v; want it closed", ok, err)
	}
}

// The loop's rebase pass moves an open request to where the branch is now, and only an open one for
// the active round; a later conflicting merge replaces the request with its own parent commit.
func TestForkCandidateRebaseRequestRefreshesAndIsReplaced(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	head, tree := f.headTree()
	candidate, published, err := reviewAndPublishForkCandidate(t, f.repo, f.identity, head, tree)
	if err != nil || !published {
		t.Fatalf("publish round one = %+v, %v, %v", candidate, published, err)
	}
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if _, err := RefreshForkCandidateRebase(f.repo, candidate, ForkCandidateRebase{}, first); err == nil {
		t.Fatal("a refresh opened a rebase request no merge asked for")
	}
	unlock, err := forkspace.LockState(f.repo, f.identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := RequestForkCandidateRebaseLocked(f.repo, candidate, first, "main", ""); err != nil {
		t.Fatal(err)
	}
	if err := RequestForkCandidateRebaseLocked(f.repo, candidate, first, "", ""); err == nil {
		t.Fatal("a rebase request without its branch was recorded")
	}
	unlock()
	original, ok, err := ReadForkCandidateRebase(f.repo, f.identity)
	if err != nil || !ok {
		t.Fatalf("original request: %v, %v", ok, err)
	}
	refreshed, err := RefreshForkCandidateRebase(f.repo, candidate, original, second)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := ReadForkCandidateRebase(f.repo, f.identity); err != nil || !ok || got != refreshed || got.createdAt.IsZero() || got.Onto != second || got.Branch != "main" || got.Cause != "" {
		t.Fatalf("refreshed request = %+v, %v, %v", got, ok, err)
	}
	unlock, err = forkspace.LockState(f.repo, f.identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := RequestForkCandidateRebaseLocked(f.repo, candidate, first, "release", ""); err != nil {
		t.Fatal(err)
	}
	unlock()
	if got, ok, err := ReadForkCandidateRebase(f.repo, f.identity); err != nil || !ok || got.Onto != first || got.Branch != "release" || got.Cause != "" {
		t.Fatalf("replaced request = %+v, %v, %v", got, ok, err)
	}
	if _, err := RefreshForkCandidateRebase(f.repo, candidate, refreshed, first); err == nil {
		t.Fatal("stale pass moved the new request")
	}
	if err := RecordForkCandidateRebaseVerification(f.repo, candidate, refreshed, tree, "old checks"); err == nil {
		t.Fatal("stale pass recorded checks on replacement")
	}
	if err := MarkForkCandidateRebaseSkipped(f.repo, candidate, refreshed); err == nil {
		t.Fatal("stale pass marked the replacement skipped")
	}
	if now, ok, err := ReadForkCandidateRebase(f.repo, f.identity); err != nil || !ok || now.Onto != first || now.Branch != "release" || now.Cause != "" || now.Verification != "" {
		t.Fatalf("stale pass changed request: %+v %v %v", now, ok, err)
	}
	// The cause says why the land asked; a refresh keeps it, and an unknown one is never written.
	unlock, err = forkspace.LockState(f.repo, f.identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := RequestForkCandidateRebaseLocked(f.repo, candidate, first, "main", "bogus"); err == nil {
		t.Fatal("a rebase request with an unknown cause was recorded")
	}
	if err := RequestForkCandidateRebaseLocked(f.repo, candidate, first, "main", RebaseCauseChanged); err != nil {
		t.Fatal(err)
	}
	unlock()
	changed, ok, err := ReadForkCandidateRebase(f.repo, f.identity)
	if err != nil || !ok {
		t.Fatalf("changed request: %v, %v", ok, err)
	}
	if _, err := RefreshForkCandidateRebase(f.repo, candidate, changed, second); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := ReadForkCandidateRebase(f.repo, f.identity); err != nil || !ok || got.Onto != second || got.Branch != "main" || got.Cause != RebaseCauseChanged {
		t.Fatalf("refreshed changed-cause request = %+v, %v, %v", got, ok, err)
	}
}

// A rebase keeps every commit message, so each task keeps exactly the bound commits it had. The host
// names any binding a rebase dropped, doubled, moved to another task or added.
func TestCopiedBindingProblemsNamesEveryChangedBinding(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	ws := t.TempDir()
	git(t, ws, "init", "-q", "-b", "main")
	commit := func(file, message string) string {
		t.Helper()
		writeTaskFile(t, filepath.Join(ws, file), file+"\n")
		git(t, ws, "add", file)
		git(t, ws, "commit", "-qm", message)
		return forkspace.GitOut(ws, "rev-parse", "HEAD")
	}
	base := commit("base.txt", "base")
	commit("a.txt", "do a\n\nCoop-Task: a")
	before := commit("b.txt", "do b\n\nCoop-Task: b")
	git(t, ws, "checkout", "-q", "-b", "parent", base)
	onto := commit("parent.txt", "parent")
	rebased := func(messages ...string) string {
		t.Helper()
		git(t, ws, "checkout", "-q", "--detach", onto)
		for i, message := range messages {
			commit(fmt.Sprintf("r%d.txt", i), message)
		}
		return forkspace.GitOut(ws, "rev-parse", "HEAD")
	}
	for _, tc := range []struct {
		name     string
		messages []string
		want     []string
	}{
		{"kept, with a fix on top", []string{"do a\n\nCoop-Task: a", "do b\n\nCoop-Task: b", "fix the rebase"}, nil},
		{"dropped", []string{"do a\n\nCoop-Task: a"}, []string{"Coop-Task: b is on 0 commit(s) after the rebase and was on 1"}},
		{"doubled", []string{"do a\n\nCoop-Task: a", "do b\n\nCoop-Task: b", "again\n\nCoop-Task: b"}, []string{"Coop-Task: b is on 2"}},
		{"moved", []string{"do a\n\nCoop-Task: a", "do b\n\nCoop-Task: a"}, []string{"Coop-Task: a is on 2", "Coop-Task: b is on 0"}},
		{"added", []string{"do a\n\nCoop-Task: a", "do b\n\nCoop-Task: b", "old\n\nCoop-Task: archived"}, []string{"Coop-Task: archived is on 1 commit(s) after the rebase and was on 0"}},
	} {
		problems, err := CopiedBindingProblems(ws, onto, before, onto, rebased(tc.messages...))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		joined := strings.Join(problems, "\n")
		if len(tc.want) == 0 && len(problems) != 0 {
			t.Errorf("%s: problems %q, want none", tc.name, problems)
		}
		for _, want := range tc.want {
			if !strings.Contains(joined, want) {
				t.Errorf("%s: problems %q, want one saying %q", tc.name, problems, want)
			}
		}
	}

	// A commit binding an archived task sits below a commit the box marks shallow, so Git's own log
	// of the range stops above it. The count still sees it, or refuses to count.
	after := rebased("old\n\nCoop-Task: archived", "do a\n\nCoop-Task: a", "do b\n\nCoop-Task: b")
	boundary := forkspace.GitOut(ws, "rev-parse", after+"~1")
	writeTaskFile(t, filepath.Join(ws, ".git", "shallow"), boundary+"\n") // the real git dir, as a box writes it
	defer os.Remove(filepath.Join(ws, ".git", "shallow"))
	problems, err := CopiedBindingProblems(ws, onto, before, onto, after)
	if err == nil && !strings.Contains(strings.Join(problems, "\n"), "Coop-Task: archived") {
		t.Errorf("a binding below a shallow boundary went uncounted: problems %q", problems)
	}
}

func TestForkCandidatePartialPublicationAndSupersessionReplay(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha", "beta")
	head, tree := f.headTree()
	review, _, err := BeginForkCandidateReview(f.repo, f.identity, head, tree)
	if err != nil {
		t.Fatal(err)
	}
	authorizeCandidateReviewForTest(t, f.repo, f.identity, review.Candidate.ID)
	state, _, err := readForkCandidateState(f.repo, f.identity)
	if err != nil {
		t.Fatal(err)
	}
	manifest := *state.manifest
	record := forkCandidateRoundRecord{
		Version: forkCandidateRoundVersion, Round: 1, Candidate: *manifest.Pending,
		CreatedAt: manifest.Pending.CreatedAt,
	}
	if err := writeForkCandidateRound(f.repo, record); err != nil {
		t.Fatal(err)
	}
	first := review.Candidate.Assignments[0]
	ownerRecord, owned, err := ReadTaskOwnerRecord(first.Index.CanonicalRoot, first.Index.Task.Ref.ID)
	if err != nil || !owned || ownerRecord.Fork == nil {
		t.Fatalf("first owner = %+v, %v, %v", ownerRecord, owned, err)
	}
	expected := *ownerRecord.Fork
	if _, err := UpdateForkTaskAssignment(first.Index.CanonicalRoot, first.Index.Task.Ref.ID, expected, func(owner *ForkTaskOwner) error {
		owner.Phase, owner.CandidateID = ForkAssignmentReady, review.Candidate.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	candidate, published, err := PublishForkCandidate(f.repo, f.identity, head, tree)
	if err != nil || !published {
		t.Fatalf("publication replay = %+v, %v, %v", candidate, published, err)
	}
	writeTaskFile(t, filepath.Join(f.workspace, "fix.txt"), "fix\n")
	git(t, f.workspace, "add", "fix.txt")
	git(t, f.workspace, "commit", "-qm", "fix")
	head, _ = f.headTree()
	state, _, err = readForkCandidateState(f.repo, f.identity)
	if err != nil {
		t.Fatal(err)
	}
	manifest = *state.manifest
	manifest.Phase, manifest.UpdatedAt = forkCandidateSuperseding, time.Now().UTC()
	if err := writeForkCandidateManifest(f.repo, manifest); err != nil {
		t.Fatal(err)
	}
	if err := returnForkCandidateOwnersToReview(ForkCandidate{
		Version: candidate.Version, ID: candidate.ID, Fork: candidate.Fork, Head: candidate.Head,
		Tree: candidate.Tree, Assignments: candidate.Assignments[:1], CreatedAt: candidate.CreatedAt,
	}); err != nil {
		t.Fatal(err)
	}
	transition, err := SupersedeStaleForkCandidate(f.repo, f.identity, head)
	if err != nil || transition.Started {
		t.Fatalf("supersession replay = %+v, %v", transition, err)
	}
	for _, assignment := range candidate.Assignments {
		record, owned, err := ReadTaskOwnerRecord(assignment.Index.CanonicalRoot, assignment.Index.Task.Ref.ID)
		if err != nil || !owned || record.Fork == nil || record.Fork.Phase != ForkAssignmentReviewing || record.Fork.CandidateID != "" {
			t.Fatalf("replayed owner %s = %+v, %v, %v", assignment.Index.Task.Ref.ID, record.Fork, owned, err)
		}
	}
}

func TestForkCandidateCurrentRoundRequiresItsExactPredecessor(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	head, tree := f.headTree()
	if _, published, err := reviewAndPublishForkCandidate(t, f.repo, f.identity, head, tree); err != nil || !published {
		t.Fatalf("publish round one = %v, %v", published, err)
	}
	git(t, f.workspace, "commit", "--allow-empty", "-qm", "descendant")
	head, tree = f.headTree()
	if transition, err := SupersedeStaleForkCandidate(f.repo, f.identity, head); err != nil || !transition.Started {
		t.Fatalf("supersede round one = %+v, %v", transition, err)
	}
	review, exists, err := BeginForkCandidateReview(f.repo, f.identity, head, tree)
	if err != nil || !exists || !review.Required || review.Round != 2 {
		t.Fatalf("begin round two = %+v, %v, %v", review, exists, err)
	}
	if err := AuthorizeForkCandidateReview(f.repo, f.identity, review.Candidate.ID); err != nil {
		t.Fatal(err)
	}
	if _, published, err := PublishForkCandidate(f.repo, f.identity, head, tree); err != nil || !published {
		t.Fatalf("publish round two = %v, %v", published, err)
	}
	ref := forkCandidateRef{Round: 2, ID: review.Candidate.ID}
	record, err := readForkCandidateRound(f.repo, f.identity, ref)
	if err != nil {
		t.Fatal(err)
	}
	record.Supersedes = strings.Repeat("f", 32)
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(forkCandidateHistoryDir(f.repo, f.identity), forkCandidateRoundName(ref))
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadForkCandidate(f.repo, f.identity); err == nil || !strings.Contains(err.Error(), "previous fork candidate round") {
		t.Fatalf("rewired round history = %v", err)
	}
}

func TestDiscardForkCandidateStateRetainsOnlyReviewedRounds(t *testing.T) {
	t.Run("unreviewed attempt is dropped", func(t *testing.T) {
		f := newCandidateRoundFixture(t, "alpha")
		head, tree := f.headTree()
		review, exists, err := BeginForkCandidateReview(f.repo, f.identity, head, tree)
		if err != nil || !exists || !review.Required {
			t.Fatalf("begin review = %+v, %v, %v", review, exists, err)
		}
		unlock, err := forkspace.LockState(f.repo, f.identity.Name)
		if err != nil {
			t.Fatal(err)
		}
		err = DiscardForkCandidateStateLocked(f.repo, f.identity)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		status, exists, err := ReadForkCandidateRoundStatus(f.repo, f.identity)
		if err != nil || !exists || status.Phase != forkCandidateDiscarded || status.CurrentRound != 0 ||
			status.PendingRound != 0 || status.TerminalID != review.Candidate.ID {
			t.Fatalf("discarded unreviewed state = %+v, %v, %v", status, exists, err)
		}
		if _, err := os.Lstat(forkCandidateHistoryDir(f.repo, f.identity)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unreviewed attempt entered immutable history: %v", err)
		}
	})

	t.Run("authorized attempt is retained", func(t *testing.T) {
		f := newCandidateRoundFixture(t, "alpha")
		head, tree := f.headTree()
		review, exists, err := BeginForkCandidateReview(f.repo, f.identity, head, tree)
		if err != nil || !exists || !review.Required {
			t.Fatalf("begin review = %+v, %v, %v", review, exists, err)
		}
		authorizeCandidateReviewForTest(t, f.repo, f.identity, review.Candidate.ID)
		unlock, err := forkspace.LockState(f.repo, f.identity.Name)
		if err != nil {
			t.Fatal(err)
		}
		err = DiscardForkCandidateStateLocked(f.repo, f.identity)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		status, exists, err := ReadForkCandidateRoundStatus(f.repo, f.identity)
		if err != nil || !exists || status.Phase != forkCandidateDiscarded || status.CurrentRound != 1 ||
			status.CurrentID != review.Candidate.ID || status.TerminalID != review.Candidate.ID {
			t.Fatalf("discarded reviewed state = %+v, %v, %v", status, exists, err)
		}
		if record, err := readForkCandidateRound(f.repo, f.identity, forkCandidateRef{Round: 1, ID: review.Candidate.ID}); err != nil ||
			!reflect.DeepEqual(record.Candidate, review.Candidate) {
			t.Fatalf("retained reviewed round = %+v, %v", record, err)
		}
	})
}

func TestForkDiscardReplayRecognizesDroppedUnreviewedAttempt(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	head, tree := f.headTree()
	review, exists, err := BeginForkCandidateReview(f.repo, f.identity, head, tree)
	if err != nil || !exists || !review.Required {
		t.Fatalf("begin review = %+v, %v, %v", review, exists, err)
	}
	indexes, problems := IndexedForkAssignments(f.repo, f.identity)
	if len(problems) != 0 || len(indexes) != 1 {
		t.Fatalf("candidate indexes = %+v, %v", indexes, problems)
	}
	if err := writeForkDiscard(f.repo, forkDiscardIntent{
		Version: forkDiscardVersion, Fork: f.identity, Assignments: indexes,
		CandidateID: review.Candidate.ID, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	for _, index := range indexes {
		if err := discardForkAssignment(f.repo, f.identity, index); err != nil {
			t.Fatal(err)
		}
	}
	if err := DiscardForkCandidateStateLocked(f.repo, f.identity); err != nil {
		t.Fatal(err)
	}
	if err := DiscardForkTaskStateLocked(f.repo, f.identity); err != nil {
		t.Fatalf("replay after terminal candidate write: %v", err)
	}
	if _, pending, err := readForkDiscard(f.repo, f.identity); err != nil || pending {
		t.Fatalf("discard journal after replay = pending %v, err %v", pending, err)
	}
}

// A candidate state of another version, here a bare version 1 candidate, is refused on every read
// and change, left exactly as it was, and never read as no candidate. The other states this reader
// refuses stay refused.
func TestForkCandidateOfAnotherVersionIsRefusedAndStrictStateRefusals(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	if err := validateForkCandidateManifest(forkCandidateManifest{
		Version: forkCandidateManifestVersion, Fork: f.identity, Phase: forkCandidateLanded, UpdatedAt: time.Now().UTC(),
	}, f.identity); err == nil {
		t.Fatal("landed candidate manifest without reviewed history was accepted")
	}
	head, tree := f.headTree()
	candidate, published, err := reviewAndPublishForkCandidate(t, f.repo, f.identity, head, tree)
	if err != nil || !published {
		t.Fatal(err)
	}
	body, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ForkCandidatePath(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(forkCandidateHistoryDir(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ForkCandidatePath(f.repo, f.identity), append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "is version 1; this co:op reads version 2") {
			t.Fatalf("%s = %v; want a refusal naming the version found and the one read", what, err)
		}
	}
	_, _, err = BeginForkCandidateReview(f.repo, f.identity, head, tree)
	refused("BeginForkCandidateReview", err)
	_, exists, err := ReadForkCandidate(f.repo, f.identity)
	refused("ReadForkCandidate", err)
	if exists {
		t.Fatal("a version 1 candidate read as present")
	}
	_, err = SupersedeStaleForkCandidate(f.repo, f.identity, head)
	refused("SupersedeStaleForkCandidate", err)
	refused("DiscardForkCandidateStateLocked", DiscardForkCandidateStateLocked(f.repo, f.identity))
	refused("MarkForkCandidateLandedLocked", MarkForkCandidateLandedLocked(f.repo, candidate))
	if after, err := os.ReadFile(ForkCandidatePath(f.repo, f.identity)); err != nil || string(after) != string(append(body, '\n')) {
		t.Fatalf("the version 1 candidate changed: %q, %v", after, err)
	}
	if _, err := os.Lstat(forkCandidateHistoryDir(f.repo, f.identity)); err == nil {
		t.Fatal("a refused version 1 candidate left round history behind")
	}
	if err := os.WriteFile(ForkCandidatePath(f.repo, f.identity), []byte("{\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadForkCandidate(f.repo, f.identity); err == nil {
		t.Fatal("malformed candidate state was accepted")
	}
	oversized, err := os.OpenFile(ForkCandidatePath(f.repo, f.identity), os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := oversized.Truncate(forkCandidateLimit + 1); err != nil {
		oversized.Close()
		t.Fatal(err)
	}
	if err := oversized.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadForkCandidate(f.repo, f.identity); err == nil || !strings.Contains(err.Error(), "fork candidate state is larger than") {
		t.Fatalf("oversized candidate state = %v", err)
	}
	unknown := []byte(`{"version":99}` + "\n")
	if err := os.WriteFile(ForkCandidatePath(f.repo, f.identity), unknown, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadForkCandidate(f.repo, f.identity); err == nil || !strings.Contains(err.Error(), "is version 99") {
		t.Fatalf("unknown candidate state = %v", err)
	}
	outside := filepath.Join(t.TempDir(), "candidate")
	if err := os.WriteFile(outside, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ForkCandidatePath(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, ForkCandidatePath(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadForkCandidate(f.repo, f.identity); err == nil || !strings.Contains(err.Error(), "fork candidate state has another name") {
		t.Fatalf("hardlinked candidate state = %v", err)
	}
	if err := os.Remove(ForkCandidatePath(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, ForkCandidatePath(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadForkCandidate(f.repo, f.identity); err == nil || !strings.Contains(err.Error(), "fork candidate state is a link") {
		t.Fatalf("symlink candidate state = %v", err)
	}
	if err := os.Remove(ForkCandidatePath(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
}

// With the candidate pointer and its history gone, marking the candidate landed refuses and writes
// nothing.
func TestForkCandidateRefusesLandAfterCandidatePointerRemoval(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	head, tree := f.headTree()
	candidate, published, err := reviewAndPublishForkCandidate(t, f.repo, f.identity, head, tree)
	if err != nil || !published {
		t.Fatalf("publish fixture = %v, %v", published, err)
	}
	if err := os.Remove(ForkCandidatePath(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(forkCandidateHistoryDir(f.repo, f.identity)); err != nil {
		t.Fatal(err)
	}
	if err := MarkForkCandidateLandedLocked(f.repo, candidate); err == nil || !strings.Contains(err.Error(), "no candidate record") {
		t.Fatalf("MarkForkCandidateLandedLocked = %v; want a refusal naming the missing candidate record", err)
	}
	if _, exists, err := ReadForkCandidateRoundStatus(f.repo, f.identity); err != nil || exists {
		t.Fatalf("a refused land wrote candidate state: exists=%v err=%v", exists, err)
	}
	if _, err := os.Lstat(forkCandidateHistoryDir(f.repo, f.identity)); err == nil {
		t.Fatal("a refused land wrote round history")
	}
}

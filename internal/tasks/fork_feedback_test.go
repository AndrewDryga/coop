package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// readyCandidate publishes the fixture's tasks as one reviewed candidate, ready to merge.
func readyCandidate(t *testing.T, f candidateRoundFixture) ForkCandidate {
	t.Helper()
	review := beginCandidateReworkReview(t, f)
	if err := AuthorizeForkCandidateReview(f.repo, f.identity, review.Candidate.ID); err != nil {
		t.Fatal(err)
	}
	head, tree := f.headTree()
	candidate, published, err := PublishForkCandidate(f.repo, f.identity, head, tree)
	if err != nil || !published {
		t.Fatalf("publish = %+v, published=%v, err=%v", candidate, published, err)
	}
	return candidate
}

func TestAPersonsReworkReopensTheNewestTaskOfAReadyFork(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha", "beta")
	prepareCandidateReworkProjectionState(t, f)
	commitCandidateTaskForRework(t, f, "alpha")
	commitCandidateTaskForRework(t, f, "beta")
	readyCandidate(t, f)

	sent, _, err := RequestForkCandidateChanges(f.repo, f.identity, "Check the signature header.", nil, time.Now())
	if err != nil || len(sent) != 1 || sent[0].TaskID != "beta" || sent[0].Round != 1 {
		t.Fatalf("rework = %+v, %v; want beta, round 1", sent, err)
	}
	if _, ready, err := ReadForkCandidate(f.repo, f.identity); err != nil || ready {
		t.Fatalf("the reworked fork still reads as ready to merge: %v, %v", ready, err)
	}
	alpha, beta := f.assignments[0], f.assignments[1]
	projected, _ := mustCurrentTask(t, beta.Owner.Projection, "beta")
	if projected.State != StateInProgress {
		t.Fatalf("beta's copy is %s, want in progress", projected.State)
	}
	if other, _ := mustCurrentTask(t, alpha.Owner.Projection, "alpha"); other.State != StateDone {
		t.Fatalf("alpha's copy is %s, want done", other.State)
	}
	body, err := os.ReadFile(filepath.Join(projected.Dir, "task.md"))
	if err != nil || !strings.Contains(string(body), "> Check the signature header.") || !strings.Contains(string(body), FeedbackSubtask(1)) {
		t.Fatalf("beta's task.md lacks the feedback (%v):\n%s", err, body)
	}
	if log, _ := os.ReadFile(filepath.Join(projected.Dir, "log.md")); strings.Contains(string(log), "UNTRUSTED REVIEW EVIDENCE") ||
		!strings.Contains(string(log), reopenedBy+" (round 1)") {
		t.Fatalf("beta's log.md:\n%s", log)
	}
	audit, ok, err := ReadAuditReopenRecord(beta.Owner.Projection, "beta")
	if err != nil || !ok || audit.Feedback == "" {
		t.Fatalf("beta's reopen record = %+v, %v, %v", audit, ok, err)
	}
	if prompt, err := FeedbackResumePrompt(beta.Owner.Projection, "beta"); err != nil || !strings.Contains(prompt, "Check the signature header.") {
		t.Fatalf("beta's prompt = %q, %v", prompt, err)
	}
	if line := ResumePrefixFor(f.workspace, "beta", StateInProgress, &audit, nil); !strings.Contains(line, "a person reopened it") {
		t.Fatalf("beta's resume line = %q", line)
	}
	next, err := AssignForkTask([]string{f.root}, ForkAssignmentRequest{
		AuthorityRepo: f.repo, Fork: f.identity, WorkspaceRoot: f.workspace,
		BaselineHead: audit.BaselineHead, LeaseOwner: testLeaseOwner(),
	})
	if err != nil || next.Outcome != ForkAssignmentSelected || next.Task.Item.ID != "beta" {
		t.Fatalf("the fork's next task = %+v, %v; want beta", next, err)
	}
	if err := next.Lease.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestAPersonsReworkTakesTheChosenTaskAndRefusesAnOutsideOne(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha", "beta")
	prepareCandidateReworkProjectionState(t, f)
	commitCandidateTaskForRework(t, f, "alpha")
	commitCandidateTaskForRework(t, f, "beta")
	readyCandidate(t, f)

	if _, _, err := RequestForkCandidateChanges(f.repo, f.identity, "Fix it.", []string{"gamma"}, time.Now()); err == nil {
		t.Fatal("a task outside the fork's reviewed work took feedback")
	}
	if _, ready, err := ReadForkCandidate(f.repo, f.identity); err != nil || !ready {
		t.Fatalf("a refused rework changed the candidate: ready=%v, %v", ready, err)
	}
	if rounds, err := TaskFeedback(f.assignments[1].Owner.Projection, "beta"); err != nil || len(rounds) != 0 {
		t.Fatalf("a refused rework saved feedback: %+v, %v", rounds, err)
	}
	sent, _, err := RequestForkCandidateChanges(f.repo, f.identity, "Fix it.", []string{"alpha"}, time.Now())
	if err != nil || len(sent) != 1 || sent[0].TaskID != "alpha" {
		t.Fatalf("rework --task alpha = %+v, %v", sent, err)
	}
	if projected, _ := mustCurrentTask(t, f.assignments[0].Owner.Projection, "alpha"); projected.State != StateInProgress {
		t.Fatalf("alpha's copy is %s, want in progress", projected.State)
	}
	if _, _, err := RequestForkCandidateChanges(f.repo, f.identity, "Again.", nil, time.Now()); err == nil {
		t.Fatal("a fork already reworking took a second request as if ready")
	}
}

// A stop after the task reopened but before the journal recorded it replays without writing the
// round twice.
func TestAPersonsReworkReplaysAfterAStop(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	prepareCandidateReworkProjectionState(t, f)
	commitCandidateTaskForRework(t, f, "alpha")
	active := readyCandidate(t, f)
	if _, _, err := RequestForkCandidateChanges(f.repo, f.identity, "Fix it.", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	state, _, err := readForkCandidateState(f.repo, f.identity)
	if err != nil {
		t.Fatal(err)
	}
	manifest := *state.manifest
	if !manifest.Rework.Person || !manifest.Rework.Tasks[0].Applied {
		t.Fatalf("rework intent = %+v", manifest.Rework)
	}
	manifest.Rework.Tasks[0].Applied = false
	if err := writeForkCandidateManifest(f.repo, manifest); err != nil {
		t.Fatal(err)
	}
	next, err := AssignForkTask([]string{f.root}, ForkAssignmentRequest{
		AuthorityRepo: f.repo, Fork: f.identity, WorkspaceRoot: f.workspace,
		BaselineHead: active.Head, LeaseOwner: testLeaseOwner(),
	})
	if err != nil || next.Outcome != ForkAssignmentSelected || next.Task.Item.ID != "alpha" {
		t.Fatalf("the replayed rework's task = %+v, %v", next, err)
	}
	if err := next.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	projected, _ := mustCurrentTask(t, f.assignments[0].Owner.Projection, "alpha")
	body, _ := os.ReadFile(filepath.Join(projected.Dir, "task.md"))
	if n := strings.Count(string(body), "### Round 1, "); n != 1 {
		t.Fatalf("round 1 is in task.md %d times:\n%s", n, body)
	}
}

func TestFeedbackReachesAForkTaskInProgress(t *testing.T) {
	f := newCandidateRoundFixture(t)
	taskWithCompletedChecklist(t, f.root, StateTodo, "alpha")
	assigned, err := AssignForkTask([]string{f.root}, ForkAssignmentRequest{
		AuthorityRepo: f.repo, Fork: f.identity, WorkspaceRoot: f.workspace,
		BaselineHead: func() string { h, _ := f.headTree(); return h }(), LeaseOwner: testLeaseOwner(),
	})
	if err != nil || assigned.Outcome != ForkAssignmentSelected {
		t.Fatalf("assign = %+v, %v", assigned, err)
	}
	// A held lease is a loop at work: the request waits for it to stop.
	if _, err := AddFeedbackToForkTask(f.repo, f.identity, "Use the header.", nil, time.Now()); err == nil {
		t.Fatal("feedback was written under a running loop's lease")
	}
	if err := assigned.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	sent, err := AddFeedbackToForkTask(f.repo, f.identity, "Use the header.", nil, time.Now())
	if err != nil || sent.TaskID != "alpha" || sent.Round != 1 {
		t.Fatalf("feedback = %+v, %v", sent, err)
	}
	projected, _ := mustCurrentTask(t, assigned.Owner.Projection, "alpha")
	canonical, _ := mustCurrentTask(t, f.root, "alpha")
	for _, dir := range []string{projected.Dir, canonical.Dir} {
		if body, _ := os.ReadFile(filepath.Join(dir, "task.md")); !strings.Contains(string(body), "> Use the header.") {
			t.Fatalf("%s lacks the feedback:\n%s", dir, body)
		}
	}
	if prompt, err := FeedbackResumePrompt(assigned.Owner.Projection, "alpha"); err != nil || !strings.Contains(prompt, "Use the header.") {
		t.Fatalf("the fork's prompt = %q, %v", prompt, err)
	}
	if _, ok, _ := ReadAuditReopenRecord(assigned.Owner.Projection, "alpha"); ok {
		t.Fatal("a task in progress got a reopen record")
	}
	if _, err := AddFeedbackToForkTask(f.repo, f.identity, "x", []string{"beta"}, time.Now()); err == nil || errors.Is(err, ErrForkFeedbackNoTask) {
		t.Fatalf("--task for a task the fork does not hold = %v", err)
	}
}

func TestFeedbackToAForkWithNoTaskSaysSo(t *testing.T) {
	f := newCandidateRoundFixture(t)
	if _, err := AddFeedbackToForkTask(f.repo, f.identity, "Add a header check.", nil, time.Now()); !errors.Is(err, ErrForkFeedbackNoTask) {
		t.Fatalf("feedback to an empty fork = %v, want ErrForkFeedbackNoTask", err)
	}
}

// A move that fails after the journal leaves the request to the fork's next loop, which reopens the
// task then.
func TestAPersonsReworkThatFailedToMoveIsFinishedByTheLoop(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	prepareCandidateReworkProjectionState(t, f)
	commitCandidateTaskForRework(t, f, "alpha")
	active := readyCandidate(t, f)
	doing := filepath.Join(f.assignments[0].Owner.Projection, StateInProgress)
	if err := os.MkdirAll(doing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(doing, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(doing, 0o755) })
	_, _, err := RequestForkCandidateChanges(f.repo, f.identity, "Fix it.", nil, time.Now())
	if err == nil {
		t.Fatal("the rework reported success with an unwritable in-progress folder")
	}
	if _, ready, _ := ReadForkCandidate(f.repo, f.identity); ready {
		t.Fatalf("the journaled rework left the fork ready to merge: %v", err)
	}
	if err := os.Chmod(doing, 0o755); err != nil {
		t.Fatal(err)
	}
	next, err := AssignForkTask([]string{f.root}, ForkAssignmentRequest{
		AuthorityRepo: f.repo, Fork: f.identity, WorkspaceRoot: f.workspace,
		BaselineHead: active.Head, LeaseOwner: testLeaseOwner(),
	})
	if err != nil || next.Outcome != ForkAssignmentSelected || next.Task.Item.ID != "alpha" {
		t.Fatalf("the loop's task after a failed move = %+v, %v", next, err)
	}
	if err := next.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	if prompt, err := FeedbackResumePrompt(f.assignments[0].Owner.Projection, "alpha"); err != nil || !strings.Contains(prompt, "Fix it.") {
		t.Fatalf("the prompt after a finished replay = %q, %v", prompt, err)
	}
}

func newForkTaskRequest(f candidateRoundFixture) ForkAssignmentRequest {
	head, _ := f.headTree()
	return ForkAssignmentRequest{
		AuthorityRepo: f.repo, Fork: f.identity, WorkspaceRoot: f.workspace, BaselineHead: head, LeaseOwner: testLeaseOwner(),
	}
}

// reworkTaskFiles is the project's task.md of the fixture's task alpha and the fork's copy of it.
func reworkTaskFiles(t *testing.T, f candidateRoundFixture) (project, fork string) {
	t.Helper()
	canonical, _ := mustCurrentTask(t, f.root, "alpha")
	projected, _ := mustCurrentTask(t, f.assignments[0].Owner.Projection, "alpha")
	return filepath.Join(canonical.Dir, "task.md"), filepath.Join(projected.Dir, "task.md")
}

func appendToFile(t *testing.T, path, text string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, path, string(body)+text)
}

// wantReworkNamesBothFiles checks that differ is the one hand-back of the reopened task alpha, naming
// its two task.md files, and that the project's file kept the person's note.
func wantReworkNamesBothFiles(t *testing.T, f candidateRoundFixture, differ []ProjectionResult) {
	t.Helper()
	project, fork := reworkTaskFiles(t, f)
	if len(differ) != 1 || differ[0].State != StateInProgress || differ[0].TaskCopiesDiffer == nil {
		t.Fatalf("hand-backs that name two files = %+v; want one, in progress", differ)
	}
	if d := differ[0].TaskCopiesDiffer; d.ID != "alpha" || d.Project != project || d.Fork != fork {
		t.Fatalf("hand-back named %+v; want the project's %s and the fork's %s", d, project, fork)
	}
	if body, _ := os.ReadFile(project); !strings.Contains(string(body), "Host note: keep the old header.") {
		t.Fatalf("the rework dropped the person's edit:\n%s", body)
	}
}

// A person edits the project's task.md of a fork that is ready to merge, then asks for changes. The
// reopen writes the round into the fork's copy, so its hand-back keeps the project's file: the
// request returns both paths, the two the fork's next pass refuses to resume on.
func TestAPersonsReworkReturnsBothTaskFilesWhenTheProjectFileChanged(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	prepareCandidateReworkProjectionState(t, f)
	commitCandidateTaskForRework(t, f, "alpha")
	readyCandidate(t, f)
	project, _ := reworkTaskFiles(t, f)
	appendToFile(t, project, "\nHost note: keep the old header.\n")

	sent, differ, err := RequestForkCandidateChanges(f.repo, f.identity, "Check the signature header.", nil, time.Now())
	if err != nil || len(sent) != 1 {
		t.Fatalf("rework = %+v, %v", sent, err)
	}
	wantReworkNamesBothFiles(t, f, differ)
	var stopped *TaskCopiesDifferError
	if _, err := AssignForkTask([]string{f.root}, newForkTaskRequest(f)); !errors.As(err, &stopped) || *stopped != *differ[0].TaskCopiesDiffer {
		t.Fatalf("the next pass = %v; want it to stop on the same two files", err)
	}
}

// With the project's file as the fork left it, the request names no files and the next pass resumes:
// the reopen's hand-back writes the round into the project's file.
func TestAPersonsReworkOfAnUneditedTaskNamesNoFilesAndResumes(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	prepareCandidateReworkProjectionState(t, f)
	commitCandidateTaskForRework(t, f, "alpha")
	readyCandidate(t, f)
	if _, differ, err := RequestForkCandidateChanges(f.repo, f.identity, "Check the signature header.", nil, time.Now()); err != nil || len(differ) != 0 {
		t.Fatalf("rework = %+v, %v; want no differing files", differ, err)
	}
	project, fork := reworkTaskFiles(t, f)
	for _, path := range []string{project, fork} {
		if body, _ := os.ReadFile(path); !strings.Contains(string(body), "> Check the signature header.") {
			t.Fatalf("%s lacks the round:\n%s", path, body)
		}
	}
	next, err := AssignForkTask([]string{f.root}, newForkTaskRequest(f))
	if err != nil || next.Outcome != ForkAssignmentSelected || next.ProjectTaskCopied || len(next.TaskCopiesDiffer) != 0 {
		t.Fatalf("the next pass = %+v, %v; want alpha resumed with the fork's copy left as it is", next, err)
	}
	if err := next.Lease.Release(); err != nil {
		t.Fatal(err)
	}
}

// A failed review reopens the task too. Its hand-back returns both paths when a person and the
// fork's agent each changed their task.md before that review.
func TestAFailedReviewsReworkReturnsBothTaskFiles(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	prepareCandidateReworkProjectionState(t, f)
	commitCandidateTaskForRework(t, f, "alpha")
	project, fork := reworkTaskFiles(t, f)
	appendToFile(t, project, "\nHost note: keep the old header.\n")
	appendToFile(t, fork, "\nAgent note: the header is checked.\n")
	prepareCandidateReworkProjectionState(t, f) // the fork hands its finished copy back again
	review := beginCandidateReworkReview(t, f)

	differ, err := ReworkForkCandidate(f.repo, f.identity, review.Candidate.ID, []ForkCandidateFinding{{
		TaskID: "alpha", Gate: "worker report", Finding: "missing completion evidence",
	}})
	if err != nil {
		t.Fatal(err)
	}
	wantReworkNamesBothFiles(t, f, differ)
}

func TestFeedbackToAForkWithNoTaskMakesOneItOwns(t *testing.T) {
	f := newCandidateRoundFixture(t)
	assignment, sent, err := AssignNewForkTask([]string{f.root}, newForkTaskRequest(f), "", "Add a header check.\nAnd a test.", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	if sent.Title != "Requested changes in fork rounds: Add a header check." || sent.Round != 1 {
		t.Fatalf("sent = %+v", sent)
	}
	record, owned, err := ReadTaskOwnerRecord(f.root, sent.TaskID)
	if err != nil || !owned || record.Fork == nil || record.Fork.Fork != f.identity {
		t.Fatalf("owner of the new task = %+v, owned=%v, err=%v", record, owned, err)
	}
	canonical, _ := mustCurrentTask(t, f.root, sent.TaskID)
	body, _ := os.ReadFile(filepath.Join(canonical.Dir, "task.md"))
	if n := strings.Count(string(body), FeedbackSubtask(1)); n != 1 || !strings.Contains(string(body), "> And a test.") {
		t.Fatalf("the new task's task.md (%d feedback subtasks):\n%s", n, body)
	}
	if prompt, err := FeedbackResumePrompt(assignment.Owner.Projection, sent.TaskID); err != nil || !strings.Contains(prompt, "And a test.") {
		t.Fatalf("the fork's prompt = %q, %v", prompt, err)
	}
}

// Between the new task's folder and the fork's ownership, a plain loop and another fork both find
// it busy.
func TestNoOtherLoopTakesAForkRequestsNewTask(t *testing.T) {
	f := newCandidateRoundFixture(t)
	_, other := testAssignmentFork(t, f.repo, "other")
	otherWorkspace := forkspace.Workspace(f.repo, "other")
	head, _ := f.headTree()
	checked := false
	newForkTaskMade = func(root, id string) {
		checked = true
		item, ok, err := CurrentTask(root, id)
		if err != nil || !ok {
			t.Fatalf("the new task = %+v, %v, %v", item, ok, err)
		}
		if lease, _, err := TryTaskLease(root, item, testLeaseOwner()); lease != nil {
			_ = lease.Release()
			t.Fatal("a plain loop leased the fork's new task")
		} else if err != nil && !errors.Is(err, errLeaseCandidateGone) {
			t.Fatal(err)
		}
		assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
			AuthorityRepo: f.repo, Fork: other, WorkspaceRoot: otherWorkspace, BaselineHead: head, LeaseOwner: testLeaseOwner(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if assignment.Outcome == ForkAssignmentSelected {
			_ = assignment.Lease.Release()
			t.Fatalf("fork other took %s", assignment.Task.Item.ID)
		}
	}
	t.Cleanup(func() { newForkTaskMade = func(string, string) {} })
	assignment, _, err := AssignNewForkTask([]string{f.root}, newForkTaskRequest(f), "", "Add a header check.", time.Now())
	if err != nil || !checked {
		t.Fatalf("assign = %v, window checked = %v", err, checked)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
}

// A fork whose candidate history is frozen takes no new task, and the task made for it is removed.
func TestAFrozenForkTakesNoNewTaskAndLeavesNone(t *testing.T) {
	f := newCandidateRoundFixture(t, "alpha")
	prepareCandidateReworkProjectionState(t, f)
	commitCandidateTaskForRework(t, f, "alpha")
	readyCandidate(t, f)
	if _, _, err := AssignNewForkTask([]string{f.root}, newForkTaskRequest(f), "", "More.", time.Now()); err == nil {
		t.Fatal("a ready fork took a new task")
	}
	items, err := ReadTaskTree(f.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if strings.Contains(item.ID, "requested-changes") {
			t.Fatalf("the refused request left task %s in %s", item.ID, item.State)
		}
	}
}

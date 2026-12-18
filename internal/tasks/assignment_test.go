package tasks

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func reviewAndPublishForkCandidate(t *testing.T, repo string, identity forkspace.Identity, head, tree string) (ForkCandidate, bool, error) {
	t.Helper()
	review, exists, err := BeginForkCandidateReview(repo, identity, head, tree)
	if err != nil || !exists {
		return ForkCandidate{}, false, err
	}
	if review.Required {
		unlock, lockErr := forkspace.LockState(repo, identity.Name)
		if lockErr != nil {
			return ForkCandidate{}, false, lockErr
		}
		state, stateExists, stateErr := readForkCandidateState(repo, identity)
		if stateErr == nil && (!stateExists || state.manifest == nil || state.manifest.Phase != forkCandidateReviewing || state.manifest.Pending.ID != review.Candidate.ID) {
			stateErr = errors.New("candidate review state changed in test")
		}
		if stateErr == nil {
			manifest := *state.manifest
			manifest.Phase, manifest.UpdatedAt = forkCandidatePublishing, time.Now().UTC()
			stateErr = writeForkCandidateManifest(repo, manifest)
		}
		unlock()
		if stateErr != nil {
			return ForkCandidate{}, false, stateErr
		}
	}
	return PublishForkCandidate(repo, identity, head, tree)
}

func testAssignmentFork(t *testing.T, repo, name string) (string, forkspace.Identity) {
	t.Helper()
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	workspace := forkspace.Workspace(repo, name)
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, name)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	return workspace, identity
}

// A fork takes its queues in the order they are configured, as coop loop does, not by folder name: a
// monorepo lists its root queue, then its members as project.yaml names them.
func TestForkAssignmentTakesQueuesInTheirConfiguredOrder(t *testing.T) {
	base := t.TempDir()
	first, second := filepath.Join(base, "web", ".agent", "tasks"), filepath.Join(base, "api", ".agent", "tasks")
	taskForLease(t, first, StateTodo, "beta")
	taskForLease(t, second, StateTodo, "alpha")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "ordered")
	assignment, err := AssignForkTask([]string{first, second}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil || assignment.Outcome != ForkAssignmentSelected {
		t.Fatalf("assign fork task = %+v, %v", assignment, err)
	}
	defer assignment.Lease.Release()
	if assignment.Task.Root != first || assignment.Task.Item.ID != "beta" {
		t.Fatalf("the fork took %s from %s, want beta from the first configured queue %s", assignment.Task.Item.ID, assignment.Task.Root, first)
	}
}

func TestForkAssignmentProjectsOneCanonicalTaskAndDefersCompletion(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".agent", "tasks")
	first := taskWithCompletedChecklist(t, root, StateTodo, "first")
	taskWithCompletedChecklist(t, root, StateTodo, "second")
	authorityRepo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, authorityRepo, "a")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: authorityRepo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil || assignment.Outcome != ForkAssignmentSelected || assignment.Task.Item.ID != first.ID {
		t.Fatalf("assignment = %+v, err %v", assignment, err)
	}
	if err := MaterializeForkProjection(assignment); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	if _, ok := mustCurrentTask(t, root, "second"); !ok {
		t.Fatal("materializing one assignment changed its canonical sibling")
	}
	projected := mustReadTaskTree(t, assignment.Owner.Projection)
	if len(projected) != 1 || projected[0].ID != "first" || projected[0].State != StateInProgress {
		t.Fatalf("projection = %+v, want only first in progress", projected)
	}
	if err := MoveTaskDir(assignment.Owner.Projection, projected[0], StateDone); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(authorityRepo, root, "first", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	canonical, _ := mustCurrentTask(t, root, "first")
	if canonical.State != StateInProgress {
		t.Fatalf("candidate-ready canonical state = %s, want in progress", canonical.State)
	}
	record, ok, err := ReadTaskOwnerRecord(root, "first")
	if err != nil || !ok || record.Fork.Phase != ForkAssignmentReviewing || record.Fork.ProjectionDigest == "" {
		t.Fatalf("accepted owner = %#v, ok=%v err=%v", record, ok, err)
	}
	if err := CompleteTrustedTask("", root, canonical); !errors.Is(err, ErrTaskSandboxOwned) {
		t.Fatalf("ordinary completion = %v, want sandbox-owned refusal", err)
	}
	canonical, _ = mustCurrentTask(t, root, "first")
	if canonical.State != StateInProgress {
		t.Fatal("refused ordinary completion mutated canonical state")
	}
}

func TestTwoForksCannotAssignOneCanonicalTask(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "only")
	authorityRepo := filepath.Join(t.TempDir(), "project")
	workspaceA, identityA := testAssignmentFork(t, authorityRepo, "a")
	workspaceB, identityB := testAssignmentFork(t, authorityRepo, "b")
	requests := []ForkAssignmentRequest{
		{AuthorityRepo: authorityRepo, Fork: identityA, WorkspaceRoot: workspaceA, BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner()},
		{AuthorityRepo: authorityRepo, Fork: identityB, WorkspaceRoot: workspaceB, BaselineHead: strings.Repeat("b", 40), LeaseOwner: testLeaseOwner()},
	}
	start := make(chan struct{})
	results := make([]ForkAssignment, len(requests))
	errs := make([]error, len(requests))
	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = AssignForkTask([]string{root}, requests[i])
		}(i)
	}
	close(start)
	wg.Wait()
	winners := 0
	for i, result := range results {
		if errs[i] != nil {
			t.Fatalf("fork %d assignment: %v", i, errs[i])
		}
		if result.Outcome == ForkAssignmentSelected {
			winners++
			_ = result.Lease.Release()
		}
	}
	if winners != 1 {
		t.Fatalf("assignment winners = %d, results %+v", winners, results)
	}
	record, ok, err := ReadTaskOwnerRecord(root, "only")
	if err != nil || !ok || record.Kind != TaskOwnerFork {
		t.Fatalf("durable winner = %#v, ok=%v err=%v", record, ok, err)
	}
}

func TestForkAssignmentReplaysPreparingOwnerBeforeExecution(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "preparing")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "preparing-worker")
	request := ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("2", 40), LeaseOwner: testLeaseOwner(),
	}
	assignment, err := AssignForkTask([]string{root}, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	current, _ := mustCurrentTask(t, root, "preparing")
	if err := MoveTaskDir(root, current, StateTodo); err != nil {
		t.Fatal(err)
	}
	record, _, err := ReadTaskOwnerRecord(root, "preparing")
	if err != nil || record.Fork == nil {
		t.Fatal(err)
	}
	if _, err := UpdateForkTaskAssignment(root, "preparing", *record.Fork, func(owner *ForkTaskOwner) error {
		owner.Phase = ForkAssignmentPreparing
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	resumed, err := AssignForkTask([]string{root}, request)
	if err != nil || resumed.Outcome != ForkAssignmentSelected {
		t.Fatalf("preparing replay = %+v, %v", resumed, err)
	}
	defer resumed.Lease.Release()
	current, _ = mustCurrentTask(t, root, "preparing")
	if current.State != StateInProgress {
		t.Fatalf("preparing replay canonical state = %s", current.State)
	}
}

func TestHumanLifecycleCannotClearForkAssignment(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "owned")
	authorityRepo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, authorityRepo, "c")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: authorityRepo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("c", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = assignment.Lease.Release()
	if code, err := tasksFolderRelease(root, []string{"owned"}); code == 0 || !errors.Is(err, ErrTaskSandboxOwned) {
		t.Fatalf("release fork-owned task = code %d err %v", code, err)
	}
	if code, err := tasksFolderBlock(root, []string{"owned"}); code == 0 || !errors.Is(err, ErrTaskSandboxOwned) {
		t.Fatalf("block fork-owned task = code %d err %v", code, err)
	}
	current, _ := mustCurrentTask(t, root, "owned")
	if current.State != StateInProgress {
		t.Fatal("refused human lifecycle changed fork-owned task")
	}
}

func TestTaskOwnerV2StrictAndInstanceFenced(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	item := taskForLease(t, root, StateTodo, "strict")
	instance, err := EnsureTaskInstance(root, item)
	if err != nil {
		t.Fatal(err)
	}
	now := testLeaseOwner().Now()
	record := TaskOwnerRecord{
		Version: taskOwnershipRecordVersion, TaskID: item.ID, Kind: TaskOwnerHuman, Task: &instance,
		Source: taskOwnerSourceInteractiveClaim, User: "ada", Host: "host", ClaimedAt: now,
	}
	if err := writeTaskOwnerRecord(root, record); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadTaskOwnerRecord(root, item.ID); err != nil || !ok {
		t.Fatalf("v2 read = ok %v err %v", ok, err)
	}
	if err := os.RemoveAll(item.Dir); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(item.Dir, "task.md"), "# replacement\n")
	if _, ok, err := ReadTaskOwnerRecord(root, item.ID); err == nil || ok {
		t.Fatalf("recreated task inherited owner: ok=%v err=%v", ok, err)
	}
}

// A reboot must not orphan a claim. macOS assigns an APFS volume's device number when it is mounted,
// so after a reboot the same folder — same inode, same durable TaskID — reports a different device.
// Treating that as a replaced task made every task claimed before the reboot impossible to complete
// or release ("task owner record names a replaced task instance"). The fence must still refuse the
// two things it exists for: a COPY (new inode, same TaskID) and a RECREATED folder (new TaskID).
func TestTaskOwnerSurvivesADeviceRenumberButNotACopy(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	item := taskForLease(t, root, StateTodo, "rebooted")
	instance, err := EnsureTaskInstance(root, item)
	if err != nil {
		t.Fatal(err)
	}
	now := testLeaseOwner().Now()
	claimed := instance
	claimed.Generation.Device++ // the volume was remounted with a new device number; nothing else moved
	record := TaskOwnerRecord{
		Version: taskOwnershipRecordVersion, TaskID: item.ID, Kind: TaskOwnerHuman, Task: &claimed,
		Source: taskOwnerSourceInteractiveClaim, User: "ada", Host: "host", ClaimedAt: now,
	}
	if err := writeTaskOwnerRecord(root, record); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadTaskOwnerRecord(root, item.ID); err != nil || !ok {
		t.Fatalf("a device renumber replaced the task: ok=%v err=%v", ok, err)
	}

	// With the device out of identity, the durable TaskID is what refuses a RECREATED task. Same
	// folder, same inode, a new identity file: that isolates the TaskID check from the inode check,
	// which the missing-identity case in TestTaskOwnerV2StrictAndInstanceFenced never reaches.
	identityPath := filepath.Join(item.Dir, TaskIdentityFile)
	original, err := os.ReadFile(identityPath)
	if err != nil {
		t.Fatal(err)
	}
	fresh := newDurableIdentity()
	replacement, err := json.Marshal(taskIdentityRecord{Version: taskIdentityVersion, ID: fresh, CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identityPath, append(replacement, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadTaskOwnerRecord(root, item.ID); err == nil || ok || !strings.Contains(err.Error(), "on an earlier folder of this task") {
		t.Fatalf("a recreated task (new TaskID) inherited the owner: ok=%v err=%v", ok, err)
	}
	if err := os.WriteFile(identityPath, original, 0o644); err != nil {
		t.Fatal(err)
	}

	// A file-level copy keeps .coop-task.json — the same TaskID — but is a different folder on disk.
	copied := filepath.Join(filepath.Dir(item.Dir), item.ID+"-copy")
	if err := os.Rename(item.Dir, copied); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(item.Dir, os.DirFS(copied)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadTaskOwnerRecord(root, item.ID); err == nil || ok || !strings.Contains(err.Error(), "on an earlier folder of this task") {
		t.Fatalf("a copied task folder inherited the owner: ok=%v err=%v", ok, err)
	}
}

func TestConcurrentDifferentAssignmentsShareOneQueueIdentity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "alpha")
	taskForLease(t, root, StateTodo, "beta")
	repo := filepath.Join(t.TempDir(), "project")
	workspaceA, identityA := testAssignmentFork(t, repo, "a")
	workspaceB, identityB := testAssignmentFork(t, repo, "b")
	requests := []ForkAssignmentRequest{
		{AuthorityRepo: repo, Fork: identityA, WorkspaceRoot: workspaceA, BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner()},
		{AuthorityRepo: repo, Fork: identityB, WorkspaceRoot: workspaceB, BaselineHead: strings.Repeat("b", 40), LeaseOwner: testLeaseOwner()},
	}
	start := make(chan struct{})
	results := make([]ForkAssignment, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = AssignForkTask([]string{root}, requests[i])
		}(i)
	}
	close(start)
	wg.Wait()
	for i := range results {
		if errs[i] != nil || results[i].Outcome != ForkAssignmentSelected {
			t.Fatalf("assignment %d = %+v, err %v", i, results[i], errs[i])
		}
		if err := results[i].Lease.Release(); err != nil {
			t.Fatal(err)
		}
	}
	owners := make([]TaskOwnerRecord, 0, 2)
	for _, id := range []string{"alpha", "beta"} {
		record, ok, err := ReadTaskOwnerRecord(root, id)
		if err != nil || !ok {
			t.Fatalf("owner %s = %+v, %v", id, record, err)
		}
		owners = append(owners, record)
	}
	if owners[0].Task.Ref.QueueID != owners[1].Task.Ref.QueueID {
		t.Fatalf("concurrent queue identities diverged: %s != %s", owners[0].Task.Ref.QueueID, owners[1].Task.Ref.QueueID)
	}
}

func TestForkCandidateFinalizesExactCanonicalTask(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	item := taskWithCompletedChecklist(t, root, StateTodo, "land-me")
	writeTaskFile(t, filepath.Join(item.Dir, "artifacts", "proof.txt"), "old\n")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "candidate")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "land-me")
	if err := os.WriteFile(filepath.Join(projected.Dir, "artifacts", "proof.txt"), []byte("reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateDone); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, "land-me", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	candidate, published, err := reviewAndPublishForkCandidate(t, repo, identity, strings.Repeat("b", 40), strings.Repeat("c", 40))
	if err != nil || !published {
		t.Fatalf("publish candidate = %+v, %v, %v", candidate, published, err)
	}
	record, ok, err := ReadTaskOwnerRecord(root, "land-me")
	if err != nil || !ok || record.Fork.Phase != ForkAssignmentReady || record.Fork.CandidateID != candidate.ID {
		t.Fatalf("ready owner = %+v, ok=%v err=%v", record, ok, err)
	}
	// Landing moves its one task, so its window reads no archived task, and a landing refused before
	// it wrote anything leaves no window behind.
	for i := range 5 {
		taskWithCompletedChecklist(t, root, StateDone, "archived-"+strconv.Itoa(i))
	}
	changed := candidate.Assignments[0]
	changed.ProjectionDigest = strings.Repeat("0", len(changed.ProjectionDigest))
	if err := FinalizeForkCandidateTask(repo, candidate, changed); err == nil || !strings.Contains(err.Error(), "bytes changed") {
		t.Fatalf("landing with another digest = %v; want it refused", err)
	}
	if index, err := ReadCompletionWindowIndex(root); err != nil || len(index.Windows) != 0 {
		t.Fatalf("windows after a refused landing = %+v, %v; want none", index.Windows, err)
	}
	before := taskTreeReads.Load()
	if err := FinalizeForkCandidateTask(repo, candidate, candidate.Assignments[0]); err != nil {
		t.Fatal(err)
	}
	if reads := taskTreeReads.Load() - before; reads != 0 {
		t.Fatalf("landing read the whole queue %d times; want none", reads)
	}
	landed, ok := mustCurrentTask(t, root, "land-me")
	if !ok || landed.State != StateDone {
		t.Fatalf("landed task = %+v, ok=%v", landed, ok)
	}
	if data, err := os.ReadFile(filepath.Join(landed.Dir, "artifacts", "proof.txt")); err != nil || string(data) != "reviewed\n" {
		t.Fatalf("landed artifact = %q, %v", data, err)
	}
	if _, owned, err := ReadTaskOwnerRecord(root, "land-me"); err != nil || owned {
		t.Fatalf("landed owner survives: owned=%v err=%v", owned, err)
	}
	if indexes, problems := IndexedForkAssignments(repo, identity); len(indexes) != 0 || len(problems) != 0 {
		t.Fatalf("landed indexes = %+v problems=%v", indexes, problems)
	}
	if err := MarkForkCandidateLandedLocked(repo, candidate); err != nil {
		t.Fatal(err)
	}
}

// A fork that took its task while the retired COOP_REPO reached the project through a link in a
// folder above it recorded the link's spelling of the queue and projection. Coop now names the
// project by its real path, and that fork still resumes, merges, lands and can be removed; a queue
// or projection recorded under another folder is still refused.
func TestForkAssignedThroughAParentLinkStillResumesAndLands(t *testing.T) {
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, link := filepath.Join(top, "code", "project"), filepath.Join(top, "link")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(repo), link); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(link, "project")
	root, linkedRoot := filepath.Join(repo, ".agent", "tasks"), filepath.Join(linked, ".agent", "tasks")
	taskWithCompletedChecklist(t, root, StateTodo, "land-me")
	taskWithCompletedChecklist(t, root, StateTodo, "remove-me")
	assignThroughLink := func(name string) ForkAssignment {
		t.Helper()
		workspace, identity := testAssignmentFork(t, linked, name)
		assignment, err := AssignForkTask([]string{linkedRoot}, ForkAssignmentRequest{
			AuthorityRepo: linked, Fork: identity, WorkspaceRoot: workspace,
			BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
		})
		if err != nil || assignment.Outcome != ForkAssignmentSelected {
			t.Fatalf("assign %s through the link = %+v, %v", name, assignment, err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
		return assignment
	}
	landing, removed := assignThroughLink("lander"), assignThroughLink("remover")

	// After the update every command names the project by its real path.
	identity, workspace := landing.Owner.Fork, forkspace.Workspace(repo, "lander")
	resumed, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil || resumed.Outcome != ForkAssignmentSelected || resumed.Owner.AssignmentID != landing.Owner.AssignmentID {
		t.Fatalf("resume = %+v, %v", resumed, err)
	}
	if err := resumed.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	indexes, problems := IndexedForkAssignments(repo, identity)
	if len(indexes) != 1 || len(problems) != 0 {
		t.Fatalf("assignment indexes = %+v, %v", indexes, problems)
	}
	elsewhere := indexes[0]
	elsewhere.CanonicalRoot = filepath.Join(top, "other", ".agent", "tasks")
	if err := os.MkdirAll(elsewhere.CanonicalRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RegisterForkAssignmentIndex(repo, elsewhere); err == nil || !strings.Contains(err.Error(), "collision") {
		t.Fatalf("an index naming another queue folder = %v, want a collision", err)
	}
	if err := PrepareForkProjectionForRun(repo, root, resumed.Task.Item.ID, resumed.Owner); err != nil {
		t.Fatal(err)
	}
	queueRel, err := ProjectionQueueRel(workspace, resumed.Owner.Projection)
	if want := projectionPath(workspace, identity, resumed.Owner.AssignmentID); err != nil || filepath.Join(workspace, queueRel) != want {
		t.Fatalf("queue = %q, %v; want %s", queueRel, err, want)
	}
	if outbox, err := ForkProposalOutboxRel(workspace, resumed.Owner); err != nil || outbox != filepath.Join(filepath.Dir(queueRel), "proposals") {
		t.Fatalf("proposal outbox = %q, %v", outbox, err)
	}
	queue := filepath.Join(workspace, queueRel)
	projected, _ := mustCurrentTask(t, queue, resumed.Task.Item.ID)
	if err := MoveTaskDir(queue, projected, StateDone); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, resumed.Task.Item.ID, resumed.Owner); err != nil {
		t.Fatal(err)
	}
	candidate, published, err := reviewAndPublishForkCandidate(t, repo, identity, strings.Repeat("b", 40), strings.Repeat("c", 40))
	if err != nil || !published {
		t.Fatalf("publish = %+v, %v, %v", candidate, published, err)
	}
	if err := ValidateForkCandidateLocked(repo, candidate, candidate.Head, candidate.Tree); err != nil {
		t.Fatal(err)
	}
	if err := FinalizeForkCandidateTask(repo, candidate, candidate.Assignments[0]); err != nil {
		t.Fatal(err)
	}
	if landed, ok := mustCurrentTask(t, root, resumed.Task.Item.ID); !ok || landed.State != StateDone {
		t.Fatalf("landed task = %+v, ok=%v", landed, ok)
	}
	if err := MarkForkCandidateLandedLocked(repo, candidate); err != nil {
		t.Fatal(err)
	}

	// coop fork rm reads what the fork holds before it hands the task back.
	if summary, err := ReadForkTaskStateSummary(repo, removed.Owner.Fork); err != nil || summary.Assignments != 1 {
		t.Fatalf("state of the fork to remove = %+v, %v", summary, err)
	}
	if err := DiscardForkTaskStateLocked(repo, removed.Owner.Fork); err != nil {
		t.Fatal(err)
	}
	if back, ok := mustCurrentTask(t, root, removed.Task.Item.ID); !ok || back.State != StateTodo {
		t.Fatalf("task of the removed fork = %+v, ok=%v; want it back in todo", back, ok)
	}

	other := forkspace.Workspace(filepath.Join(top, "other"), "lander")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	forged := resumed.Owner
	forged.Projection = projectionPath(other, identity, forged.AssignmentID)
	if _, err := forkProjectionRel(repo, forged); err == nil {
		t.Error("a projection recorded under another folder was accepted")
	}
}

// The parts of a recorded projection below the fork workspace are box-writable, so they are taken
// as text: a box that swaps its assignment folder for a link to the workspace does not move the
// queue its loop gets. Neither the workspace itself nor a path outside the projection layout is a
// queue.
func TestProjectionQueueRelTakesTheBoxWritablePartsAsText(t *testing.T) {
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace, link := filepath.Join(top, "code", "project-forks", "w"), filepath.Join(top, "link")
	rel := filepath.Join(".coop", "task-executions", "generation", "assignment", "tasks")
	swapped := filepath.Join(workspace, filepath.Dir(rel))
	if err := os.MkdirAll(filepath.Dir(swapped), 0o755); err != nil {
		t.Fatal(err)
	}
	for target, name := range map[string]string{workspace: swapped, filepath.Join(top, "code"): link} {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	recorded := filepath.Join(link, "project-forks", "w", rel)
	if got, err := ProjectionQueueRel(workspace, recorded); err != nil || got != rel {
		t.Errorf("ProjectionQueueRel(%s) = %q, %v; want %s", recorded, got, err, rel)
	}
	for _, path := range []string{workspace, filepath.Join(workspace, "elsewhere"), filepath.Join(top, "other", rel)} {
		if got, err := ProjectionQueueRel(workspace, path); err == nil {
			t.Errorf("ProjectionQueueRel(%s) = %q, want a refusal", path, got)
		}
	}
}

func TestPublishedForkCandidateFreezesGenerationBeforeAnotherAssignment(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskWithCompletedChecklist(t, root, StateTodo, "a-first")
	taskWithCompletedChecklist(t, root, StateTodo, "z-next")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "frozen")
	request := ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	}
	assignment, err := AssignForkTask([]string{root}, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, assignment.Task.Item.ID)
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateDone); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, assignment.Task.Item.ID, assignment.Owner); err != nil {
		t.Fatal(err)
	}
	if _, published, err := reviewAndPublishForkCandidate(t, repo, identity, strings.Repeat("b", 40), strings.Repeat("c", 40)); err != nil || !published {
		t.Fatalf("publish candidate = published %v, err=%v", published, err)
	}
	next, err := AssignForkTask([]string{root}, request)
	if err != nil {
		t.Fatal(err)
	}
	if next.Outcome != ForkAssignmentExecutorDrained || next.Lease != nil {
		t.Fatalf("ready generation selected more work: %+v", next)
	}
	remaining, ok := mustCurrentTask(t, root, "z-next")
	if !ok || remaining.State != StateTodo {
		t.Fatalf("next canonical task changed under ready candidate: %+v, ok=%v", remaining, ok)
	}
}

// A fork that stops after review takes no new task once it holds a reviewed one, so it can publish
// that work for merging. It still finishes a task it already holds: the candidate covers them all.
func TestForkAssignmentStopsAfterReviewButFinishesWhatItHolds(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	for _, id := range []string{"a-reviewed", "b-held", "z-next"} {
		taskWithCompletedChecklist(t, root, StateTodo, id)
	}
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "stopper")
	request := ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	}
	stopping := request
	stopping.StopAfterReview = true
	assign := func(request ForkAssignmentRequest) ForkAssignment {
		t.Helper()
		assignment, err := AssignForkTask([]string{root}, request)
		if err != nil {
			t.Fatal(err)
		}
		if assignment.Lease != nil {
			if err := assignment.Lease.Release(); err != nil {
				t.Fatal(err)
			}
		}
		return assignment
	}
	finish := func(assignment ForkAssignment) {
		t.Helper()
		projected, _ := mustCurrentTask(t, assignment.Owner.Projection, assignment.Task.Item.ID)
		if err := MoveTaskDir(assignment.Owner.Projection, projected, StateDone); err != nil {
			t.Fatal(err)
		}
		if _, err := AcceptForkProjection(repo, root, assignment.Task.Item.ID, assignment.Owner); err != nil {
			t.Fatal(err)
		}
	}

	finish(assign(stopping)) // nothing reviewed yet, so the fork takes its first task
	if held := assign(request); held.Outcome != ForkAssignmentSelected || held.Task.Item.ID != "b-held" {
		t.Fatalf("fork without the stop took %+v, want b-held", held)
	}
	held := assign(stopping)
	if held.Outcome != ForkAssignmentSelected || held.Task.Item.ID != "b-held" {
		t.Fatalf("stopping fork took %+v, want the task it already holds, b-held", held)
	}
	finish(held)
	if next := assign(stopping); next.Outcome != ForkAssignmentExecutorDrained {
		t.Fatalf("stopping fork with reviewed work took %+v, want no new task", next)
	}
	if remaining, ok := mustCurrentTask(t, root, "z-next"); !ok || remaining.State != StateTodo {
		t.Fatalf("next task changed under a fork stopping after review: %+v, ok=%v", remaining, ok)
	}
	if _, owned, err := ReadTaskOwnerRecord(root, "z-next"); err != nil || owned {
		t.Fatalf("next task owner = owned %v, err %v; want it unassigned", owned, err)
	}
	if next := assign(request); next.Outcome != ForkAssignmentSelected || next.Task.Item.ID != "z-next" {
		t.Fatalf("fork without the stop took %+v, want z-next", next)
	}
}

func TestForkProjectionRejectsAdditionalTask(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "only")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "one")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("d", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer assignment.Lease.Release()
	writeTaskFile(t, filepath.Join(assignment.Owner.Projection, StateTodo, "escape", "task.md"), "# escape\n")
	if _, err := ValidateForkProjection(repo, root, "only", assignment.Owner); err == nil || !strings.Contains(err.Error(), "outside its one assigned task") {
		t.Fatalf("extra projected task validation = %v", err)
	}
}

func TestForkProjectionRefusesPreplantedWorkspaceSymlinkAncestor(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "only")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "preplanted")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, ".coop")); err != nil {
		t.Fatal(err)
	}
	_, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("d", 40), LeaseOwner: testLeaseOwner(),
	})
	if err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("preplanted projection ancestor = %v, want real-directory refusal", err)
	}
	if entries, readErr := os.ReadDir(outside); readErr != nil || len(entries) != 0 {
		t.Fatalf("outside symlink target was mutated: entries=%v err=%v", entries, readErr)
	}
}

func TestForkProjectionRefusesSwappedWorkspaceSymlinkAncestor(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "only")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "swapped")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("e", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer assignment.Lease.Release()
	realControl := filepath.Join(workspace, ".coop-real")
	if err := os.Rename(filepath.Join(workspace, ".coop"), realControl); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, ".coop")); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateForkProjection(repo, root, "only", assignment.Owner); err == nil ||
		!strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("swapped projection ancestor = %v, want real-directory refusal", err)
	}
	if entries, readErr := os.ReadDir(outside); readErr != nil || len(entries) != 0 {
		t.Fatalf("outside symlink target was read or mutated: entries=%v err=%v", entries, readErr)
	}
}

func TestForkProjectionAcceptanceReplacesExistingNestedArtifactsIdempotently(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "repeat")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "repeat-worker")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "repeat")
	artifact := filepath.Join(projected.Dir, "artifacts", "nested", "proof.txt")
	writeTaskFile(t, artifact, "first\n")
	if _, err := AcceptForkProjection(repo, root, "repeat", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	record, ok, err := ReadTaskOwnerRecord(root, "repeat")
	if err != nil || !ok {
		t.Fatalf("paused owner = %+v, ok=%v err=%v", record, ok, err)
	}
	if err := os.WriteFile(artifact, []byte("second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, "repeat", *record.Fork); err != nil {
		t.Fatalf("second acceptance over existing nested artifact: %v", err)
	}
	canonical, _ := mustCurrentTask(t, root, "repeat")
	data, err := os.ReadFile(filepath.Join(canonical.Dir, "artifacts", "nested", "proof.txt"))
	if err != nil || string(data) != "second\n" {
		t.Fatalf("canonical repeated artifact = %q, err=%v", data, err)
	}
}

func TestFailedForkRunCannotPublishProjectedDoneForReview(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskWithCompletedChecklist(t, root, StateTodo, "failed-signoff")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "failed-signoff-worker")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("f", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "failed-signoff")
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateDone); err != nil {
		t.Fatal(err)
	}
	if err := PrepareForkProjectionForRun(repo, root, "failed-signoff", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, "failed-signoff", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	record, ok, err := ReadTaskOwnerRecord(root, "failed-signoff")
	if err != nil || !ok || record.Fork == nil || record.Fork.Phase != ForkAssignmentPaused {
		t.Fatalf("failed run owner = %+v, owned=%v err=%v; want paused", record, ok, err)
	}
	canonical, _ := mustCurrentTask(t, root, "failed-signoff")
	if canonical.State != StateInProgress {
		t.Fatalf("failed run canonical state = %s, want in progress", canonical.State)
	}
}

func TestForkDiscardReplayNormalizesTaskAlreadyReturnedToTodo(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "discard-replay")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "discard-replay-worker")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("1", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	canonical, _ := mustCurrentTask(t, root, "discard-replay")
	if err := MoveTaskDir(root, canonical, StateTodo); err != nil {
		t.Fatal(err)
	}
	canonical, _ = mustCurrentTask(t, root, "discard-replay")
	writeTaskFile(t, filepath.Join(canonical.Dir, "state.md"), "# stale\n")
	if err := DiscardForkTaskStateLocked(repo, identity); err != nil {
		t.Fatal(err)
	}
	bodyBytes, err := os.ReadFile(filepath.Join(canonical.Dir, "state.md"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(bodyBytes)
	if !strings.Contains(body, "**Status:** ready — sandbox assignment discarded") ||
		!strings.Contains(body, "**Next action:** claim or assign this canonical task again") {
		t.Fatalf("replayed discard state = %q", body)
	}
	if _, owned, err := ReadTaskOwnerRecord(root, "discard-replay"); err != nil || owned {
		t.Fatalf("replayed discard owner: owned=%v err=%v", owned, err)
	}
}

// A discarded fork takes its work with it, so the task it returns to the queue must not read as
// finished: the subtasks its accepted copy ticked are unticked, with a log note naming them, and
// `coop tasks done` refuses it again.
func TestForkDiscardUnticksTheDiscardedWork(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "discarded-work")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "discarded-worker")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("2", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	canonical, _ := mustCurrentTask(t, root, "discarded-work")
	// What acceptance copies back from a fork that finished its work. The fenced line is an example,
	// not a subtask, and stays as written.
	task := "---\nid: discarded-work\n---\n# Task\n\n## Subtasks\n- [x] Create mu.txt\n  * [X] nested check\n- [ ] still open\n\n```\n- [x] example\n```\n"
	writeTaskFile(t, filepath.Join(canonical.Dir, "task.md"), task)
	// And the state.md the fork's worker left, describing a commit the discard throws away.
	writeTaskFile(t, filepath.Join(canonical.Dir, "state.md"), "# State — Task\n\n**Status:** candidate ready for project landing\n"+
		"**Done so far:** Committed mu.txt under Coop-Task: discarded-work.\nVerification (worker-reported):\n- `cmp` passed.\n"+
		"**Next action:** review and land\n**Traps:** mu.txt needs its final newline.\n")
	if err := DiscardForkTaskStateLocked(repo, identity); err != nil {
		t.Fatal(err)
	}
	item, ok := mustCurrentTask(t, root, "discarded-work")
	if !ok || item.State != StateTodo {
		t.Fatalf("discarded task = %+v, ok=%v; want todo", item, ok)
	}
	data, err := os.ReadFile(filepath.Join(item.Dir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	want := "---\nid: discarded-work\n---\n# Task\n\n## Subtasks\n- [ ] Create mu.txt\n  * [ ] nested check\n- [ ] still open\n\n```\n- [x] example\n```\n"
	if string(data) != want {
		t.Errorf("task.md after discard =\n%s\nwant\n%s", data, want)
	}
	if err := RequireCompletedChecklist(item); err == nil {
		t.Error("the returned task's checklist reads as complete")
	}
	log, err := os.ReadFile(filepath.Join(item.Dir, "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	if note := "- Discarded with fork discarded-worker: its work for this task went with it, so co:op unticked 2 subtasks: Create mu.txt; nested check."; !strings.Contains(string(log), note) {
		t.Errorf("log.md does not say what the discard unticked:\n%s", log)
	}
	state, err := os.ReadFile(filepath.Join(item.Dir, "state.md"))
	if err != nil {
		t.Fatal(err)
	}
	wantState := "# State — discarded-work\n\n**Status:** ready — sandbox assignment discarded\n" +
		"**Done so far:** nothing on your branch: the work went with fork discarded-worker when it was discarded\n" +
		"**Next action:** claim or assign this canonical task again\n**Traps:** mu.txt needs its final newline.\n"
	if string(state) != wantState {
		t.Errorf("state.md after discard =\n%s\nwant\n%s", state, wantState)
	}
}

func TestUnblockedForkAssignmentRestoresBlockedProjectionForSameGeneration(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "decision")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "decision-worker")
	request := ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("b", 40), LeaseOwner: testLeaseOwner(),
	}
	assignment, err := AssignForkTask([]string{root}, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "decision")
	writeTaskFile(t, filepath.Join(projected.Dir, "decision.md"), "# Decision\n\n**Resolution:** <!-- HUMAN: answer here -->\n")
	writeTaskFile(t, filepath.Join(projected.Dir, "artifacts", "proof.txt"), "retained proof")
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateBlocked); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, "decision", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	canonical, _ := mustCurrentTask(t, root, "decision")
	if canonical.State != StateBlocked {
		t.Fatalf("canonical state = %s, want blocked", canonical.State)
	}
	assertPausePreservesOwner(t, repo, root, "decision", identity)
	if code, err := tasksFolderUnblock(repo, root, []string{"decision", "Do not re-run the box gate; the host gate is green."}); code != 0 || err != nil {
		t.Fatal(err)
	}
	projected, _ = mustCurrentTask(t, assignment.Owner.Projection, "decision")
	answer, err := recordedAnswers(filepath.Join(projected.Dir, "decision.md"))
	if err != nil || answer != "Do not re-run the box gate; the host gate is green." {
		t.Fatalf("projected unblock answer = %q, err=%v", answer, err)
	}
	// Older Coop could stop after the canonical unblock with this stale execution copy.
	writeTaskFile(t, filepath.Join(projected.Dir, "decision.md"), "# Decision\n\n**Resolution:** <!-- HUMAN -->\n")
	resumed, err := AssignForkTask([]string{root}, request)
	if err != nil || resumed.Outcome != ForkAssignmentSelected {
		t.Fatalf("resumed assignment = %+v, err=%v", resumed, err)
	}
	defer resumed.Lease.Release()
	if err := PrepareForkProjectionForRun(repo, root, "decision", resumed.Owner); err != nil {
		t.Fatal(err)
	}
	projected, _ = mustCurrentTask(t, resumed.Owner.Projection, "decision")
	answer, err = recordedAnswers(filepath.Join(projected.Dir, "decision.md"))
	if err != nil || answer != "Do not re-run the box gate; the host gate is green." {
		t.Fatalf("resumed answer = %q, err=%v", answer, err)
	}
	proof, err := os.ReadFile(filepath.Join(projected.Dir, "artifacts", "proof.txt"))
	if err != nil || string(proof) != "retained proof" {
		t.Fatalf("resumed proof = %q, err=%v", proof, err)
	}
	if projected.State != StateInProgress {
		t.Fatalf("unblocked projection state = %s, want in progress", projected.State)
	}
}

// A fork's worker died after parking a new question but before acceptance carried it to the project,
// and no coop fork stop ran (that one carries it: TestForkStopCarriesAQuestionTheForkJustParked). Its
// next run must not answer the new question with the project's answer to the earlier one.
func TestResumedForkKeepsAQuestionTheProjectNeverSaw(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "decision")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "stopped-worker")
	request := ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("b", 40), LeaseOwner: testLeaseOwner(),
	}
	park := func(owner ForkTaskOwner, question string) {
		t.Helper()
		projected, _ := mustCurrentTask(t, owner.Projection, "decision")
		if err := WriteDecision(projected.Dir, projected.ID, Decision{
			Question: question, Why: "Only the owner can choose.", Options: []string{"this", "that"}, Recommendation: "this",
		}); err != nil {
			t.Fatal(err)
		}
		if err := MoveTaskDir(owner.Projection, projected, StateBlocked); err != nil {
			t.Fatal(err)
		}
	}
	resume := func() ForkAssignment {
		t.Helper()
		resumed, err := AssignForkTask([]string{root}, request)
		if err != nil || resumed.Outcome != ForkAssignmentSelected {
			t.Fatalf("resumed assignment = %+v, err=%v", resumed, err)
		}
		defer resumed.Lease.Release()
		if err := PrepareForkProjectionForRun(repo, root, "decision", resumed.Owner); err != nil {
			t.Fatal(err)
		}
		return resumed
	}
	assignment, err := AssignForkTask([]string{root}, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	park(assignment.Owner, "Which way first?")
	if _, err := AcceptForkProjection(repo, root, "decision", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	if code, err := tasksFolderUnblock(repo, root, []string{"decision", "Go this way."}); code != 0 || err != nil {
		t.Fatal(err)
	}
	resumed := resume()
	park(resumed.Owner, "Which way now?") // and the worker dies before it accepts the copy
	resumed = resume()
	projected, _ := mustCurrentTask(t, resumed.Owner.Projection, "decision")
	body := readFileString(filepath.Join(projected.Dir, "decision.md"))
	if firstQuestion(body) != "Which way now?" || firstAnswer(body) != "" {
		t.Fatalf("resumed copy asks %q with answer %q, want the fork's new unanswered question", firstQuestion(body), firstAnswer(body))
	}
}

func TestForkUnblockReplaysPausedOwnerWhileCanonicalStillBlocked(t *testing.T) {
	repo, root, assignment := proposalAssignment(t, "paused-blocked-unblock")
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "assigned")
	writeTaskFile(t, filepath.Join(projected.Dir, "decision.md"), "# Decision\n\n**Resolution:** accepted\n")
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateBlocked); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, "assigned", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	record, _, err := ReadTaskOwnerRecord(root, "assigned")
	if err != nil || record.Fork == nil {
		t.Fatal(err)
	}
	if _, err := UpdateForkTaskAssignment(root, "assigned", *record.Fork, func(owner *ForkTaskOwner) error {
		owner.Phase = ForkAssignmentPaused
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	canonical, _ := mustCurrentTask(t, root, "assigned")
	if _, err := resolveAndUnblockTo(repo, root, canonical, 0, ""); err != nil {
		t.Fatal(err)
	}
	canonical, _ = mustCurrentTask(t, root, "assigned")
	if canonical.State != StateTodo {
		t.Fatalf("replayed paused unblock state = %s", canonical.State)
	}
}

func TestForkAssignmentReplaysBlockedAcceptanceAtBothCrashBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name          string
		phase         ForkAssignmentPhase
		moveCanonical bool
	}{
		{name: "after intent", phase: ForkAssignmentBlocking},
		{name: "after canonical move", phase: ForkAssignmentBlocking, moveCanonical: true},
		{name: "legacy move before owner write", phase: ForkAssignmentWorking, moveCanonical: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, root, assignment := proposalAssignment(t, "blocked-replay")
			projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "assigned")
			writeTaskFile(t, filepath.Join(projected.Dir, "decision.md"), "# Decision\n\nBlocked pending an operator choice.\n")
			if err := MoveTaskDir(assignment.Owner.Projection, projected, StateBlocked); err != nil {
				t.Fatal(err)
			}
			result, err := ValidateForkProjection(repo, root, "assigned", assignment.Owner)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := UpdateForkTaskAssignment(root, "assigned", assignment.Owner, func(owner *ForkTaskOwner) error {
				owner.Phase = tc.phase
				owner.ProjectionDigest = result.Digest
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.moveCanonical {
				canonical, _ := mustCurrentTask(t, root, "assigned")
				if err := MoveTaskDir(root, canonical, StateBlocked); err != nil {
					t.Fatal(err)
				}
			}
			if tc.phase == ForkAssignmentBlocking {
				assertPausePreservesOwner(t, repo, root, "assigned", assignment.Owner.Fork)
			}
			resumed, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
				AuthorityRepo: repo, Fork: assignment.Owner.Fork,
				WorkspaceRoot: forkspace.Workspace(repo, assignment.Owner.Fork.Name),
				BaselineHead:  assignment.Owner.BaselineHead, LeaseOwner: testLeaseOwner(),
			})
			if err != nil || resumed.Outcome != ForkAssignmentExecutorDrained {
				t.Fatalf("blocking replay = %+v, err=%v", resumed, err)
			}
			canonical, _ := mustCurrentTask(t, root, "assigned")
			record, owned, err := ReadTaskOwnerRecord(root, "assigned")
			if err != nil || !owned || canonical.State != StateBlocked || record.Fork == nil ||
				record.Fork.Phase != ForkAssignmentBlocked || record.Fork.ProjectionDigest != result.Digest {
				t.Fatalf("replayed block = task %+v owner %+v owned=%v err=%v", canonical, record, owned, err)
			}
		})
	}
}

func TestForkAssignmentBlockingReplayRejectsChangedProjectionBeforeCanonicalSync(t *testing.T) {
	repo, root, assignment := proposalAssignment(t, "blocked-changed")
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "assigned")
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateBlocked); err != nil {
		t.Fatal(err)
	}
	result, err := ValidateForkProjection(repo, root, "assigned", assignment.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateForkTaskAssignment(root, "assigned", assignment.Owner, func(owner *ForkTaskOwner) error {
		owner.Phase = ForkAssignmentBlocking
		owner.ProjectionDigest = result.Digest
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	canonical, _ := mustCurrentTask(t, root, "assigned")
	canonicalTask, err := os.ReadFile(filepath.Join(canonical.Dir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	projected, _ = mustCurrentTask(t, assignment.Owner.Projection, "assigned")
	writeTaskFile(t, filepath.Join(projected.Dir, "task.md"), "# changed after blocking intent\n")
	_, err = AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: assignment.Owner.Fork,
		WorkspaceRoot: forkspace.Workspace(repo, assignment.Owner.Fork.Name),
		BaselineHead:  assignment.Owner.BaselineHead, LeaseOwner: testLeaseOwner(),
	})
	if err == nil || !strings.Contains(err.Error(), "changed after its durable transition intent") {
		t.Fatalf("changed blocking replay error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(canonical.Dir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(canonicalTask) {
		t.Fatalf("changed blocking replay mutated canonical task: got %q want %q", got, canonicalTask)
	}
}

func TestForkUnblockRecoversTodoWithBlockedOwner(t *testing.T) {
	repo, root, assignment := proposalAssignment(t, "todo-blocked-unblock")
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "assigned")
	writeTaskFile(t, filepath.Join(projected.Dir, "decision.md"), "# Decision\n\n**Resolution:** accepted\n")
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateBlocked); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, "assigned", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	canonical, _ := mustCurrentTask(t, root, "assigned")
	if err := MoveTaskDir(root, canonical, StateTodo); err != nil {
		t.Fatal(err)
	}
	code, err := tasksFolderUnblock("", root, []string{"assigned"})
	if err != nil || code != 0 {
		t.Fatalf("todo+blocked-owner recovery = code %d err %v", code, err)
	}
	record, owned, err := ReadTaskOwnerRecord(root, "assigned")
	if err != nil || !owned || record.Fork == nil || record.Fork.Phase != ForkAssignmentPaused {
		t.Fatalf("recovered owner = %+v, owned=%v err=%v", record, owned, err)
	}
}

// A discard that crashed between removing the owner record and removing the assignment index
// leaves its intent behind. Until that intent is replayed the fork takes no new work (index
// recovery would otherwise drop the half-discarded assignment as an orphan), the task-state
// summary still reads (so `fork rm --force` can reach the replay), and the replay covers every
// assignment the fork holds now, not only the journaled ones.
func TestPendingForkDiscardFailsClosedAndReplayCoversCurrentAssignments(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "crash-held")
	taskForLease(t, root, StateTodo, "crash-next")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "crash-worker")
	request := ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("1", 40), LeaseOwner: testLeaseOwner(),
	}
	assignment, err := AssignForkTask([]string{root}, request)
	if err != nil || assignment.Task.Item.ID != "crash-held" {
		t.Fatalf("first assignment = %+v, err=%v; want crash-held", assignment.Owner, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}

	// The crash window: intent journaled, task returned to todo, owner record removed, index left.
	indexes, problems := IndexedForkAssignments(repo, identity)
	if len(problems) > 0 || len(indexes) != 1 {
		t.Fatalf("indexes = %+v, problems = %v", indexes, problems)
	}
	if err := writeForkDiscard(repo, forkDiscardIntent{
		Version: forkDiscardVersion, Fork: identity, Assignments: indexes, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	held, _ := mustCurrentTask(t, root, "crash-held")
	if err := MoveTaskDir(root, held, StateTodo); err != nil {
		t.Fatal(err)
	}
	if err := removeTaskOwnerRecordFile(root, "crash-held"); err != nil {
		t.Fatal(err)
	}

	if _, err := AssignForkTask([]string{root}, request); err == nil || !strings.Contains(err.Error(), "interrupted discard") {
		t.Fatalf("assignment during a pending discard = %v; want a fail-closed refusal", err)
	}
	if next, _ := mustCurrentTask(t, root, "crash-next"); next.State != StateTodo {
		t.Fatalf("crash-next was assigned during a pending discard: %+v", next)
	}
	if _, owned, err := ReadTaskOwnerRecord(root, "crash-next"); err != nil || owned {
		t.Fatalf("crash-next owned during a pending discard: owned=%v err=%v", owned, err)
	}
	if after, _ := IndexedForkAssignments(repo, identity); len(after) != 1 {
		t.Fatalf("half-discarded index dropped as an orphan: %+v", after)
	}
	summary, err := ReadForkTaskStateSummary(repo, identity)
	if err != nil || !summary.DiscardPending || summary.Assignments != 1 {
		t.Fatalf("summary during a pending discard = %+v, err=%v; want it readable with the discard pending", summary, err)
	}

	if err := DiscardForkTaskStateLocked(repo, identity); err != nil {
		t.Fatalf("replay = %v", err)
	}
	if _, pending, err := readForkDiscard(repo, identity); err != nil || pending {
		t.Fatalf("intent survives the replay: pending=%v err=%v", pending, err)
	}
	if after, _ := IndexedForkAssignments(repo, identity); len(after) != 0 {
		t.Fatalf("indexes after the replay = %+v", after)
	}
	if held, _ := mustCurrentTask(t, root, "crash-held"); held.State != StateTodo {
		t.Fatalf("crash-held after the replay = %+v", held)
	}

	// An assignment the journaled intent does not name was acquired after an interrupted discard by
	// a build up to v12.1.0, which replayed it too. This one refuses by name and changes nothing,
	// rather than leave it fork-owned once the generation goes.
	assignment, err = AssignForkTask([]string{root}, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	acquired := assignment.Task.Item.ID
	if err := writeForkDiscard(repo, forkDiscardIntent{
		Version: forkDiscardVersion, Fork: identity, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := DiscardForkTaskStateLocked(repo, identity); err == nil || !strings.Contains(err.Error(), "did not journal") || !strings.Contains(err.Error(), "v12.1.0") {
		t.Fatalf("replay with an unlisted assignment = %v; want a refusal naming the converting build", err)
	}
	if item, _ := mustCurrentTask(t, root, acquired); item.State == StateTodo {
		t.Fatalf("%s was released by a refused replay: %+v", acquired, item)
	}
	if _, pending, err := readForkDiscard(repo, identity); err != nil || !pending {
		t.Fatalf("the interrupted discard intent after the refusal: pending=%v err=%v", pending, err)
	}
	if after, _ := IndexedForkAssignments(repo, identity); len(after) != 1 {
		t.Fatalf("indexes after the refused replay = %+v; want the assignment kept", after)
	}
}

// The task registries under <repo>-forks/.coop are written through .coop's own folder, so with
// .coop replaced by a link to a folder elsewhere each refuses and that folder stays as it was.
func TestTaskRegistriesNeverWriteThroughACoopLink(t *testing.T) {
	identity := forkspace.Identity{Name: "perf", Generation: forkspace.Generation(strings.Repeat("a", 32))}
	for _, tc := range []struct {
		name  string
		write func(repo string) error
	}{
		{"assignment index", func(repo string) error { return ensureForkAssignmentIndexDir(repo, identity) }},
		{"candidate history", func(repo string) error { return ensureForkCandidateHistoryDir(repo, identity) }},
		{"proposal records", func(repo string) error {
			root, err := openStateRoot(repo, forkProposalAssignmentRecordRoot(repo, identity, strings.Repeat("b", 32)), true)
			if err == nil {
				err = root.Close()
			}
			return err
		}},
		{"state folder, as the discard intent and candidate manifest open it", func(repo string) error {
			state, err := forkspace.OpenStateRoot(repo, "", true)
			if err == nil {
				err = state.Close()
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "proj")
			outside := t.TempDir()
			if err := os.MkdirAll(forkspace.Home(repo), 0o755); err != nil {
				t.Fatal(err)
			}
			// Their folder is made, then a link takes its place.
			if err := forkspace.EnsureStateDir(repo); err != nil {
				t.Fatal(err)
			}
			records := forkspace.StateDir(repo)
			if err := os.Remove(records); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, records); err != nil {
				t.Fatal(err)
			}
			if err := tc.write(repo); err == nil {
				t.Fatalf("%s wrote through a .coop link", tc.name)
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("%s wrote where the link points: %v, %v", tc.name, entries, err)
			}
		})
	}
}

func TestForkUnblockRefusesUnsafeProjectionAndKeepsTaskBlocked(t *testing.T) {
	repo, root, assignment := proposalAssignment(t, "unsafe-unblock")
	projected, _ := mustCurrentTask(t, assignment.Owner.Projection, "assigned")
	writeTaskFile(t, filepath.Join(projected.Dir, "decision.md"), "# Decision\n\n**Resolution:** <!-- HUMAN -->\n")
	if err := MoveTaskDir(assignment.Owner.Projection, projected, StateBlocked); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptForkProjection(repo, root, "assigned", assignment.Owner); err != nil {
		t.Fatal(err)
	}
	projected, _ = mustCurrentTask(t, assignment.Owner.Projection, "assigned")
	external := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(external, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(projected.Dir, "decision.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(projected.Dir, "decision.md")); err != nil {
		t.Fatal(err)
	}
	code, err := tasksFolderUnblock(repo, root, []string{"assigned", "approved"})
	if code == 0 || err == nil || !strings.Contains(err.Error(), assignment.Owner.Projection) {
		t.Fatalf("unsafe unblock = %d, %v", code, err)
	}
	canonical, _ := mustCurrentTask(t, root, "assigned")
	if canonical.State != StateBlocked {
		t.Fatalf("unsafe unblock state = %s", canonical.State)
	}
	body, err := os.ReadFile(external)
	if err != nil || string(body) != "untouched" {
		t.Fatalf("outside decision = %q, %v", body, err)
	}
}

// A fork takes no task a final review reopened, whether its loop stopped before the rework or the task
// is back in todo: its reopen record holds the rework to this checkout's history and the review waits
// on it, and a fork's copy carries neither. Before, the fork took it, and its fix, a second commit
// carrying the task's trailer, could not complete it. The fork takes the next task, and the project's
// loop takes the reopened one with its record.
func TestAForkTakesNoTaskAFinalReviewReopened(t *testing.T) {
	for _, inTodo := range []bool{false, true} {
		t.Run(map[bool]string{false: "its loop stopped", true: "back in todo"}[inTodo], func(t *testing.T) {
			repo, root, _, assignment, done, plan := pendingReviewTestCompletion(t)
			if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
				t.Fatal(err)
			}
			if err := assignment.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			if inTodo {
				reopenForRework(t, repo, root, done)
			} else {
				// What the loop does when its final review fails the task (applyReviewVerdictInRepo),
				// then it stops.
				audit, pending, err := PrepareReviewReopen(repo, root, done.ID, "the retry cap is missing")
				if err != nil {
					t.Fatal(err)
				}
				if err := MoveTrustedTasksFromDoneWith([]TrustedTaskMove{{Root: root, Task: done, NewState: StateInProgress, Reopen: &audit, PendingReview: pending}}); err != nil {
					t.Fatal(err)
				}
				cohort, err := LoadPendingReviews(repo, []string{root})
				if err != nil {
					t.Fatal(err)
				}
				if err := MarkExpectedPendingReviewsReopened([]string{root}, cohort.Subjects); err != nil {
					t.Fatal(err)
				}
			}
			reopen, ok, err := ReadAuditReopenRecord(root, done.ID)
			if err != nil || !ok {
				t.Fatalf("fixture: no reopen record: %v", err)
			}
			taskWithCompletedChecklist(t, root, StateTodo, "z-next") // after review-me in the order forks take todo tasks

			workspace, identity := testAssignmentFork(t, repo, "c")
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			request := ForkAssignmentRequest{AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: head, LeaseOwner: testLeaseOwner()}
			fork, err := AssignForkTask([]string{root}, request)
			if err != nil || fork.Outcome != ForkAssignmentSelected || fork.Task.Item.ID != "z-next" {
				t.Fatalf("fork assignment = %q (outcome %d), %v; want z-next", fork.Task.Item.ID, fork.Outcome, err)
			}
			if err := fork.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			if _, owned, err := ReadTaskOwnerRecord(root, done.ID); err != nil || owned {
				t.Fatalf("the reopened task's owner after the fork's assignment = %v, %v; want none", owned, err)
			}
			if again, ok, err := ReadAuditReopenRecord(root, done.ID); err != nil || !ok || again.Generation != reopen.Generation {
				t.Fatalf("the reopen record after the fork's assignment = %+v, %v, %v", again, ok, err)
			}
			loop, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
			if loop.Lease != nil {
				defer loop.Lease.Release()
			}
			if err != nil || loop.Task.Item.ID != done.ID || loop.Lease == nil || loop.Lease.Reopen == nil || loop.Lease.Reopen.Generation != reopen.Generation {
				t.Fatalf("the project's loop after the fork = %q, %v; want %s with its reopen record", loop.Task.Item.ID, err, done.ID)
			}
		})
	}
}

// A reopen record the fork cannot read keeps it off that task too, and off no other.
func TestAForkTakesNoTaskWithAnUnreadableReopenRecord(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tasks")
	taskForLease(t, root, StateTodo, "review-me")
	writeRawAuditReopenRecord(t, root, "review-me", []byte("{"))
	taskForLease(t, root, StateTodo, "z-next")
	repo := filepath.Join(t.TempDir(), "project")
	workspace, identity := testAssignmentFork(t, repo, "c")
	fork, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("c", 40), LeaseOwner: testLeaseOwner(),
	})
	if fork.Lease != nil {
		defer fork.Lease.Release()
	}
	if err != nil || fork.Task.Item.ID != "z-next" {
		t.Fatalf("fork assignment = %q, %v; want z-next", fork.Task.Item.ID, err)
	}
}

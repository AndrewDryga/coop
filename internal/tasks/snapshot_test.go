package tasks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestActiveProjectSnapshot(t *testing.T) {
	repo := t.TempDir()
	one, two := filepath.Join(repo, "one"), filepath.Join(repo, "two")
	roots := []string{one, two}
	taskForLease(t, one, StateTodo, "next")
	taskForLease(t, one, StateTodo, "ambiguous")
	taskForLease(t, one, StateDone, "common")
	taskForLease(t, two, StateDone, "common")
	taskForLease(t, two, StateDone, "first")
	writeTaskFile(t, filepath.Join(one, StateTodo, "next", "task.md"), "---\nwaits_on: first\n---\n# Next\n")
	writeTaskFile(t, filepath.Join(one, StateTodo, "ambiguous", "task.md"), "---\nwaits_on: common\n---\n# Ambiguous\n")
	preview, ids := ReadActiveProjectSnapshot(repo, roots)
	full := ReadProjectSnapshot(repo, roots)
	full.FillStandings()
	if len(preview.Tasks) != 2 || !slices.Equal(ids, []string{"common", "common", "first"}) || len(full.Tasks) != 5 {
		t.Fatalf("preview %d, complete %d, archived %v", len(preview.Tasks), len(full.Tasks), ids)
	}
	compare := func(a, b any) {
		t.Helper()
		x, err := json.Marshal(a)
		y, other := json.Marshal(b)
		if err != nil || other != nil || string(x) != string(y) {
			t.Fatalf("preview %s (%v), full %s (%v)", x, err, y, other)
		}
	}
	compare(preview.Queues, full.Queues)
	compare(preview.Tasks, slices.DeleteFunc(full.Tasks, func(t ProjectTaskSnapshot) bool { return t.Item.State == StateDone }))
	if err := os.Symlink(one, filepath.Join(two, StateDone, "link")); err != nil {
		t.Fatal(err)
	}
	if _, ids := ReadActiveProjectSnapshot(repo, roots); ids != nil {
		t.Fatal("published an incomplete preview")
	}
	if full := ReadProjectSnapshot(repo, roots); len(full.Problems) == 0 {
		t.Fatal("lost the full read error")
	}
}

func TestProjectSnapshotIncludesExternalCanonicalQueueAndExactSandbox(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	external := filepath.Join(t.TempDir(), "external-tasks")
	taskForLease(t, external, StateTodo, "outside")
	workspace, identity := testAssignmentFork(t, repo, "worker")
	assignment, err := AssignForkTask([]string{external}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	ownerRecord, owned, err := ReadTaskOwnerRecord(external, assignment.Task.Item.ID)
	if err != nil || !owned || ownerRecord.Task == nil {
		t.Fatalf("assigned owner = %+v, owned=%v err=%v", ownerRecord, owned, err)
	}
	reservation := forkspace.WorkspaceReservation{
		Version: forkspace.WorkspaceReservationVersion, Fork: identity,
		Kind: forkspace.WorkspaceReservationRemoteSession, OwnerStoreID: "store_snapshot", OwnerID: "session_snapshot", CreatedAt: testLeaseOwner().Now(),
	}
	unlock, err := forkspace.LockState(repo, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	err = forkspace.ReserveWorkspaceLocked(repo, reservation)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	record, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionRemoteSession, Role: forkspace.ExecutionRoleController,
		Workspace: workspace, Fork: &identity, SourceID: "snapshot-run", ReservationOwner: "session_snapshot", ReservationStoreID: "store_snapshot",
		Task: &forkspace.ExecutionTaskRef{
			QueueID: ownerRecord.Task.Ref.QueueID, TaskID: ownerRecord.Task.Ref.TaskID,
			ID: assignment.Task.Item.ID, Assignment: assignment.Owner.AssignmentID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, record) })

	snapshot := ReadProjectSnapshot(repo, nil)
	if len(snapshot.Queues) != 1 || snapshot.Queues[0].Root != external || snapshot.Queues[0].ID == "" ||
		!slices.Equal(snapshot.Queues[0].Forks, []string{"worker"}) {
		t.Fatalf("external queue was not discovered from the reverse index: %+v", snapshot.Queues)
	}
	// A configured queue names no fork, whichever forks work it.
	if configured := ReadProjectSnapshot(repo, []string{external}); len(configured.Queues) != 1 || configured.Queues[0].Forks != nil {
		t.Fatalf("configured queue = %+v", configured.Queues)
	}
	if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Fork == nil || *snapshot.Tasks[0].Fork != identity ||
		snapshot.Tasks[0].AssignmentID != assignment.Owner.AssignmentID || len(snapshot.Tasks[0].Executions) != 1 ||
		snapshot.Tasks[0].QueueLabel != external || snapshot.Tasks[0].QueueID != snapshot.Queues[0].ID {
		t.Fatalf("canonical task snapshot = %+v", snapshot.Tasks)
	}
	if snapshot.ActiveExecutions() != 1 || len(snapshot.Forks) != 1 || snapshot.Forks[0].Reservation == nil ||
		snapshot.Forks[0].Assignments != 1 || snapshot.Forks[0].ActiveExecutions != 1 || !snapshot.Forks[0].WorkspaceValid {
		t.Fatalf("fork snapshot = %+v, active=%d, problems=%v", snapshot.Forks, snapshot.ActiveExecutions(), snapshot.Problems)
	}
	if len(snapshot.Problems) != 0 {
		t.Fatalf("healthy snapshot problems = %v", snapshot.Problems)
	}
}

// A fork that took its task while the retired COOP_REPO reached the project through a link above it
// recorded the queue in that spelling, and a fork made after the update records the real one. The
// snapshot behind coop tasks watch and coop fork ls still reads that queue once, lists each task
// once and finds both owners in their reverse index.
func TestProjectSnapshotKeysQueuesByFolder(t *testing.T) {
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
	root := filepath.Join(repo, ".agent", "tasks")
	taskForLease(t, root, StateTodo, "before")
	taskForLease(t, root, StateTodo, "after")
	forks := map[string]forkspace.Identity{}
	for _, assign := range []struct{ repo, fork string }{{linked, "old"}, {repo, "new"}} {
		workspace, identity := testAssignmentFork(t, assign.repo, assign.fork)
		assignment, err := AssignForkTask([]string{filepath.Join(assign.repo, ".agent", "tasks")}, ForkAssignmentRequest{
			AuthorityRepo: assign.repo, Fork: identity, WorkspaceRoot: workspace,
			BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
		})
		if err != nil || assignment.Outcome != ForkAssignmentSelected {
			t.Fatalf("assign %s = %+v, %v", assign.fork, assignment, err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
		forks[assignment.Task.Item.ID] = identity
	}
	// coop fork ls passes no queue, coop tasks watch the configured one.
	for _, roots := range [][]string{nil, {root}} {
		snapshot := ReadProjectSnapshot(repo, roots)
		if len(snapshot.Queues) != 1 || len(snapshot.Tasks) != 2 || len(snapshot.Problems) != 0 {
			t.Fatalf("snapshot with queues %v: queues %+v, %d tasks, problems %v", roots, snapshot.Queues, len(snapshot.Tasks), snapshot.Problems)
		}
		if roots != nil && snapshot.Queues[0].Root != root {
			t.Errorf("queue is named %s, want the configured %s", snapshot.Queues[0].Root, root)
		}
		// Two spellings of one queue name each fork once, in order; a configured queue names none.
		if want := map[bool][]string{true: {"new", "old"}}[roots == nil]; !slices.Equal(snapshot.Queues[0].Forks, want) {
			t.Errorf("queue forks with queues %v = %q, want %q", roots, snapshot.Queues[0].Forks, want)
		}
		for _, task := range snapshot.Tasks {
			if task.Fork == nil || *task.Fork != forks[task.ID] {
				t.Errorf("task %s owner = %v, want fork %v", task.ID, task.Fork, forks[task.ID])
			}
		}
	}
}

func TestProjectSnapshotKeepsStaleExecutionVisibleWithoutCallingItActive(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	workspace := t.TempDir()
	record, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionInteractive, Role: forkspace.ExecutionRoleWarm, Workspace: workspace,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, record) })
	snapshot := ReadProjectSnapshot(repo, nil)
	if len(snapshot.Executions) != 1 || !snapshot.Executions[0].Running || snapshot.Executions[0].Active || snapshot.ActiveExecutions() != 0 {
		t.Fatalf("parked execution snapshot = %+v", snapshot.Executions)
	}
}

// A loop moves a task between state folders while a status read lists them one by one, so one read
// can miss the task its box works on. That read is taken once more and reports nothing. A task
// that is really gone, or is in two states, is reported by its own ID after the second read.
func TestProjectSnapshotReadsAgainWhenATaskMovedDuringTheRead(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(repo, TasksRoot)
	taskForLease(t, root, StateInProgress, "moving")
	record, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
		Kind: forkspace.ExecutionLocalLoop, Role: forkspace.ExecutionRoleSandbox, Workspace: repo,
		Task: &forkspace.ExecutionTaskRef{ID: "moving"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, record) })
	withQueueRead := func(read func(string) ([]Item, error)) ProjectSnapshot {
		t.Helper()
		previous := snapshotQueueRead
		snapshotQueueRead = read
		defer func() { snapshotQueueRead = previous }()
		return ReadProjectSnapshot(repo, []string{root})
	}
	without := func(items []Item) []Item {
		return slices.DeleteFunc(slices.Clone(items), func(item Item) bool { return item.ID == "moving" })
	}

	reads := 0
	snapshot := withQueueRead(func(root string) ([]Item, error) {
		items, err := ReadTaskTree(root)
		if reads++; reads == 1 {
			return without(items), err
		}
		return items, err
	})
	if reads != 2 || len(snapshot.Problems) != 0 || len(snapshot.Tasks) != 1 || len(snapshot.Tasks[0].Executions) != 1 {
		t.Fatalf("a task missed by the first read: %d reads, problems %v, tasks %+v", reads, snapshot.Problems, snapshot.Tasks)
	}

	reads = 0
	snapshot = withQueueRead(func(root string) ([]Item, error) {
		reads++
		items, err := ReadTaskTree(root)
		return without(items), err
	})
	want := "execution " + record.ID + ": no task in the queue matches moving"
	if reads != 2 || !slices.Equal(snapshot.Problems, []string{want}) {
		t.Fatalf("a task that is gone: %d reads, problems %v, want %q", reads, snapshot.Problems, want)
	}

	snapshot = withQueueRead(func(root string) ([]Item, error) {
		items, err := ReadTaskTree(root)
		return append(items, items...), err
	})
	want = "execution " + record.ID + ": 2 tasks in the queue match moving"
	if !slices.Equal(snapshot.Problems, []string{want}) {
		t.Fatalf("a task in two states: problems %v, want %q", snapshot.Problems, want)
	}

	// coop fork ls reads with no queues. Such a reading never read the loop's task, so it does not
	// call it missing: coop status appends that reading's problems to its own.
	if snapshot = ReadProjectSnapshot(repo, nil); len(snapshot.Problems) != 0 {
		t.Fatalf("a reading with no queues: problems %v", snapshot.Problems)
	}

	before := taskTreeReads.Load()
	if snapshot = ReadProjectSnapshot(repo, []string{root}); len(snapshot.Problems) != 0 || taskTreeReads.Load()-before != 1 {
		t.Fatalf("a matching read: problems %v after %d reads, want none after one", snapshot.Problems, taskTreeReads.Load()-before)
	}
}

// A folder with a file in it at a fork's name that is not the fork's own is a problem to report. A
// folder that is gone, or holds only empty folders, was not misread: coop fork ls lists the fork as
// partly removed, so the snapshot reports no problem for it.
func TestProjectSnapshotReportsReplacedGenerationWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, workspace string)
		problem bool
	}{
		{"a file", func(t *testing.T, workspace string) {
			writeTaskFile(t, filepath.Join(workspace, "README.md"), "another folder\n")
		}, true},
		{"empty folders", func(t *testing.T, workspace string) {
			if err := os.MkdirAll(filepath.Join(workspace, ".git", "objects"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"nothing", func(*testing.T, string) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "project")
			workspace, identity := testAssignmentFork(t, repo, "replaced")
			if err := os.Rename(workspace, workspace+"-old"); err != nil {
				t.Fatal(err)
			}
			tc.replace(t, workspace)
			snapshot := ReadProjectSnapshot(repo, nil)
			var replaced *ProjectForkSnapshot
			for index := range snapshot.Forks {
				if snapshot.Forks[index].Identity != nil && *snapshot.Forks[index].Identity == identity {
					replaced = &snapshot.Forks[index]
				}
			}
			if replaced == nil || replaced.WorkspaceValid {
				t.Fatalf("replaced fork snapshot = %+v", snapshot.Forks)
			}
			if reported := strings.Contains(strings.Join(snapshot.Problems, "\n"), "no longer matches"); reported != tc.problem {
				t.Fatalf("replacement problem reported %t, want %t: %v", reported, tc.problem, snapshot.Problems)
			}
		})
	}
}

func TestProjectSnapshotReportsQueueEntriesTheTaskReaderCannotTrust(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(repo, TasksRoot)
	if err := ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, StateTodo, "redirected")); err != nil {
		t.Fatal(err)
	}
	snapshot := ReadProjectSnapshot(repo, []string{root})
	if len(snapshot.Problems) == 0 || !strings.Contains(strings.Join(snapshot.Problems, "\n"), "is not a real directory") {
		t.Fatalf("untrusted queue entry disappeared from snapshot: %v", snapshot.Problems)
	}
}

// A queue keeps every archived task, so one whole-tree read costs a few file calls per task. The
// snapshot behind coop tasks watch and coop fork ls once re-read the whole tree for every owned
// task, and fork ls read the snapshot again per fork: with four forks and 1,300 done tasks one
// listing took 20 seconds. Each queue is read once per snapshot, however many tasks the forks own,
// and ForkAssignments reads only its fork's tasks.
func TestProjectSnapshotReadsEachQueueOnceHoweverManyTasksAreOwned(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(repo, TasksRoot)
	for i := range 4 {
		taskForLease(t, root, StateTodo, fmt.Sprintf("todo-%d", i))
		taskForLease(t, root, StateDone, fmt.Sprintf("done-%d", i))
	}
	var forks []forkspace.Identity
	for _, name := range []string{"a", "b", "c"} {
		workspace, identity := testAssignmentFork(t, repo, name)
		assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
			AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
			BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
		})
		if err != nil || assignment.Outcome != ForkAssignmentSelected {
			t.Fatalf("assign %s: %+v, %v", name, assignment, err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
		forks = append(forks, identity)
	}

	before := taskTreeReads.Load()
	snapshot := ReadProjectSnapshot(repo, []string{root})
	if reads := taskTreeReads.Load() - before; reads != 1 {
		t.Fatalf("one snapshot of one queue read its tree %d times", reads)
	}
	owned := 0
	for _, task := range snapshot.Tasks {
		if task.Fork != nil {
			owned++
		}
	}
	if owned != len(forks) || len(snapshot.Problems) != 0 {
		t.Fatalf("snapshot lost the forks' owners: %d owned, problems %v", owned, snapshot.Problems)
	}
	for _, identity := range forks {
		before = taskTreeReads.Load()
		assignments, err := ForkAssignments(repo, identity)
		if err != nil || len(assignments) != 1 {
			t.Fatalf("fork %s assignments = %+v, %v", identity.Name, assignments, err)
		}
		if reads := taskTreeReads.Load() - before; reads != 0 {
			t.Fatalf("ForkAssignments for %s read the whole queue %d times", identity.Name, reads)
		}
		// fork ls asks the snapshot it already read, which finds the same assignment without a read
		before = taskTreeReads.Load()
		fromSnapshot, err := snapshot.ForkAssignments(identity)
		if err != nil || len(fromSnapshot) != 1 || fromSnapshot[0].Item.ID != assignments[0].Item.ID ||
			fromSnapshot[0].Record.Fork.AssignmentID != assignments[0].Record.Fork.AssignmentID {
			t.Fatalf("fork %s snapshot assignments = %+v, %v; want %+v", identity.Name, fromSnapshot, err, assignments)
		}
		if reads := taskTreeReads.Load() - before; reads != 0 {
			t.Fatalf("the snapshot's ForkAssignments for %s read the queue %d times", identity.Name, reads)
		}
	}
	// In a queue the snapshot could not read, the fork's own task is read alone.
	broken := ProjectSnapshot{Repository: repo, Queues: []ProjectQueueSnapshot{{Root: root, Error: "unreadable"}}}
	before = taskTreeReads.Load()
	if assignments, err := broken.ForkAssignments(forks[0]); err != nil || len(assignments) != 1 {
		t.Fatalf("assignments past an unread queue = %+v, %v", assignments, err)
	}
	if reads := taskTreeReads.Load() - before; reads != 0 {
		t.Fatalf("an unread queue was read whole %d times", reads)
	}
}

func TestProjectSnapshotKeepsEachHistoryWithItsTask(t *testing.T) {
	repo := t.TempDir()
	root := filepath.Join(repo, TasksRoot)
	want := map[string]time.Time{}
	for i := range 9 {
		id := fmt.Sprintf("done-%d", i)
		item := taskForLease(t, root, StateDone, id)
		if i == 3 { // A missing log must leave only this row empty.
			continue
		}
		at := time.Date(2026, 12, 17, i, 0, 0, 0, time.UTC)
		want[id] = at
		note := "- " + transitionAt(StateInProgress, StateDone, at) + "\n"
		if err := os.WriteFile(filepath.Join(item.Dir, "log.md"), []byte(note), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		snap := ReadProjectSnapshot(repo, []string{root})
		if len(snap.Tasks) != 9 {
			t.Fatalf("got %d tasks, want 9", len(snap.Tasks))
		}
		for i, task := range snap.Tasks {
			if task.ID != fmt.Sprintf("done-%d", i) {
				t.Fatalf("row %d has task %q", i, task.ID)
			}
			got := task.StatePeriods
			if at, ok := want[task.ID]; !ok {
				if len(got) != 0 {
					t.Fatalf("unexpected history for %s", task.ID)
				}
			} else if len(got) != 1 || !got[0].Since.Equal(at) {
				t.Fatalf("history for %s = %v, want %v", task.ID, got, at)
			}
		}
	}
}

// The snapshot reads every task's instance from its state folder, opened once per state, and gets
// the instance ReadTaskInstance gets for that task in every state. A task with no identity has none.
func TestProjectSnapshotReadsEachTasksOwnInstance(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(repo, TasksRoot)
	for i, state := range []string{StateTodo, StateInProgress, StateDone} {
		for _, id := range []string{fmt.Sprintf("task-%d-a", i), fmt.Sprintf("task-%d-b", i)} {
			if _, err := EnsureTaskInstance(root, taskForLease(t, root, state, id)); err != nil {
				t.Fatal(err)
			}
		}
	}
	taskForLease(t, root, StateTodo, "unnamed")
	snapshot := ReadProjectSnapshot(repo, []string{root})
	if len(snapshot.Tasks) != 7 {
		t.Fatalf("snapshot has %d tasks, want 7", len(snapshot.Tasks))
	}
	for _, task := range snapshot.Tasks {
		want, err := ReadTaskInstance(root, task.Item)
		switch {
		case task.ID == "unnamed" && (task.Task != nil || err == nil):
			t.Errorf("a task with no identity has the instance %+v (read alone: %v)", task.Task, err)
		case task.ID != "unnamed" && (err != nil || task.Task == nil || !sameTaskInstance(*task.Task, want)):
			t.Errorf("task %s instance = %+v, want %+v (%v)", task.ID, task.Task, want, err)
		}
	}
}

// A task's pictures are listed by name, so a tool can pair before-<what> with after-<what>. Only
// picture files directly in screenshots/ count: not a note, a folder, or a link to elsewhere.
func TestProjectSnapshotListsATasksScreenshots(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(repo, ".agent", "tasks")
	taskForLease(t, root, StateTodo, "with-pictures")
	taskForLease(t, root, StateTodo, "without")
	shots := filepath.Join(root, StateTodo, "with-pictures", "screenshots")
	if err := os.MkdirAll(filepath.Join(shots, "old.png"), 0o755); err != nil { // a folder named like a picture
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(shots, "login", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"login/before.png", "login/v1.png", "login/v2.png", "login/notes.txt", "login/deeper/v1.png"} {
		if err := os.WriteFile(filepath.Join(shots, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "v1.png"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(shots, "linked")); err != nil { // a linked folder is not read
		t.Fatal(err)
	}
	for _, name := range []string{"before-login.png", "after-login.png", "wide.JPG", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(shots, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(shots, "link.png")); err != nil {
		t.Fatal(err)
	}
	snapshot := ReadProjectSnapshot(repo, []string{root})
	got := map[string][]string{}
	for _, task := range snapshot.Tasks {
		got[task.ID] = task.Screenshots
	}
	want := []string{"after-login.png", "before-login.png", "login/before.png", "login/v1.png", "login/v2.png", "wide.JPG"}
	if !slices.Equal(got["with-pictures"], want) {
		t.Errorf("screenshots = %v, want %v", got["with-pictures"], want)
	}
	if got["without"] != nil {
		t.Errorf("a task with no screenshots/ folder lists %v", got["without"])
	}
}

// A reader gets each task's header, checkboxes and question from the snapshot, so it need not parse
// task.md or decision.md itself; the backlog comes with them.
func TestProjectSnapshotReportsTaskFieldsDecisionAndBacklog(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(repo, ".agent", "tasks")
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("50_blocked/parked/task.md", "---\nid: parked\ntitle: Parked\npriority: high\nlabels: [ui, \"api\"]\nupdated: 2026-12-10T23:55:08-06:00\n---\n\n- [x] First\n- [ ] Second\n")
	write("50_blocked/parked/decision.md", RenderDecision("parked", Decision{Question: "Which store?", Why: "Two fit.", Options: []string{"A", "B"}, Recommendation: "A"}))
	write("00_todo/plain/task.md", "# Plain\n")
	write("xx_backlog/idea/task.md", "---\ntitle: An idea\nlabels:\n  - later\nupdated: 2026-12-01T10:00:00Z\n---\n")

	snapshot := ReadProjectSnapshot(repo, []string{root})
	byID := map[string]ProjectTaskSnapshot{}
	for _, task := range snapshot.Tasks {
		byID[task.ID] = task
	}
	parked := byID["parked"]
	if parked.Priority != "high" || !slices.Equal(parked.Labels, []string{"ui", "api"}) {
		t.Errorf("priority %q labels %v", parked.Priority, parked.Labels)
	}
	if want := []TaskSubtask{{true, "First"}, {false, "Second"}}; !slices.Equal(parked.Subtasks, want) {
		t.Errorf("subtasks = %v, want %v", parked.Subtasks, want)
	}
	if want := time.Date(2026, 12, 11, 5, 55, 8, 0, time.UTC); !parked.UpdatedAt.Equal(want) {
		t.Errorf("updated_at = %v, want %v", parked.UpdatedAt, want)
	}
	// The JSON a desktop app reads: one object per question, the options a list of strings.
	data, err := json.Marshal(parked)
	if err != nil {
		t.Fatal(err)
	}
	want := `"decisions":[{"question":"Which store?","why":"Two fit.","options":["A. A","B. B"],"recommendation":"A","recommended":"A","answered":false,"answer":"","question_key":"` + textDigest(readFile(t, filepath.Join(parked.Item.Dir, "decision.md"))) + `"}]`
	if !strings.Contains(string(data), want) || strings.Contains(string(data), `"decision":`) {
		t.Errorf("task JSON = %s, want %s and no \"decision\" key", data, want)
	}
	// A second question, answered while the first stays open; and a person's text is sanitized.
	if _, err := AddDecision(parked.Item.Dir, "parked", "Parked", Decision{Question: "Which region?", Why: "W", Options: []string{"**A — eu:** near"}, Recommendation: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := recordAnswerTo(filepath.Join(parked.Item.Dir, "decision.md"), 1, "eu\x1b[2J"); err != nil {
		t.Fatal(err)
	}
	got := taskDecisions(root, parked.Item)
	if len(got) != 2 || got[0].Answered || !got[1].Answered || got[1].AnswerSource != AnswerFromHost || got[1].Answer != "eu[2J" || !slices.Equal(got[1].Options, []string{"A. eu: near"}) || got[1].Recommended != "A" {
		t.Errorf("two questions read as %+v", got)
	}
	plain := byID["plain"]
	if plain.Priority != "" || plain.Labels == nil || len(plain.Labels) != 0 || plain.Subtasks == nil || plain.Decisions != nil {
		t.Errorf("plain task = priority %q labels %#v subtasks %#v decisions %v", plain.Priority, plain.Labels, plain.Subtasks, plain.Decisions)
	}
	if plain.UpdatedAt.IsZero() { // no header: task.md's own time
		t.Error("a task with no updated: header has no updated_at")
	}

	backlog, problems := ReadProjectBacklog([]string{root})
	if len(problems) != 0 || len(backlog) != 1 {
		t.Fatalf("backlog = %+v, problems %v", backlog, problems)
	}
	idea := backlog[0]
	if idea.ID != "idea" || idea.Title != "An idea" || !slices.Equal(idea.Labels, []string{"later"}) ||
		!idea.UpdatedAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("idea = %+v", idea)
	}
}

// A watch sees an idea's task.md change even though its folder does not.
func TestOpenTaskStampsSeeABacklogIdeaEdit(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, StateBacklog, "idea", "task.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("# One\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := OpenTaskStamps([]string{root})
	if err := os.WriteFile(path, []byte("# Renamed idea\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if OpenTaskStamps([]string{root}) == before {
		t.Error("stamps did not move when an idea's task.md changed")
	}
}

package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

func hostTask(t *testing.T, root, state, id string) Item {
	t.Helper()
	item := taskForLease(t, root, state, id)
	if err := setTaskNeedsHost(item.Dir, "check the live editor"); err != nil {
		t.Fatal(err)
	}
	return mustTask(t, root, id)
}

func TestHostWaitKeepsOwnershipBarrier(t *testing.T) {
	for _, state := range []string{StateTodo, StateInProgress} {
		for _, held := range []string{"free", "lease", "claim"} {
			t.Run(StateLabel(state)+"/"+held, func(t *testing.T) {
				root := t.TempDir()
				item := hostTask(t, root, state, "host")
				want := AssignmentDrained
				switch held {
				case "lease":
					lease, _, err := TryTaskLease(root, item, testLeaseOwner())
					if err != nil || lease == nil {
						t.Fatalf("lease: %v", err)
					}
					defer lease.Release()
					want = AssignmentUnavailable
				case "claim":
					if code, err := tasksFolderMoveWith(root, []string{"host"}, StateInProgress, "claim", claimOptions{}); err != nil || code != 0 {
						t.Fatalf("host claim: %d %v", code, err)
					}
					want = AssignmentUnavailable
				}
				got, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
				if err != nil || got.Outcome != want || got.Lease != nil {
					t.Fatalf("assignment = %+v, %v", got, err)
				}
				if held == "free" && got.Busy.Host != 1 || held == "lease" && got.Busy.Busy != 1 || held == "claim" && got.Busy.Owned != 1 {
					t.Fatalf("lost ownership: %+v", got.Busy)
				}
			})
		}
	}
}

func TestHostWaitSelectionAndDisplay(t *testing.T) {
	for _, state := range []string{StateTodo, StateInProgress} {
		t.Run(StateLabel(state), func(t *testing.T) {
			root := t.TempDir()
			item := hostTask(t, root, state, "alpha")
			taskForLease(t, root, StateTodo, "zeta")
			if _, candidates, _, err := forkAssignmentCandidates([]string{root}, forkspace.Identity{}); err != nil || len(candidates) != 1 || candidates[0].Item.ID != "zeta" {
				t.Fatalf("fork candidates: %+v %v", candidates, err)
			}
			got, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
			if err != nil || got.Task.Item.ID != "zeta" {
				t.Fatalf("selection: %+v %v", got, err)
			}
			defer got.Lease.Release()
			if _, err := ClaimSessionTask(root, item, selfActor(t, "codex")); err == nil || !strings.Contains(err.Error(), "host session") {
				t.Fatalf("box claim: %v", err)
			}
			if err := claimRefusal(item); err != nil {
				t.Fatalf("host claim refused: %v", err)
			}
			if text := listMarkers(ui.Palette{}, item, indexOf([]Item{item})); !strings.Contains(text, "Waiting for host session: check the live editor") {
				t.Fatal(text)
			}
			row := classifyTask(mergedTask{Item: item})
			if row.section != sectionNeedsYou || !row.hostWait || !strings.Contains(row.state, item.NeedsHost) {
				t.Fatalf("row: %+v", row)
			}
		})
	}
}

func TestHostWaitAddedBeforeLeaseIsNotAssigned(t *testing.T) {
	for _, state := range []string{StateTodo, StateInProgress} {
		t.Run(StateLabel(state), func(t *testing.T) {
			root := t.TempDir()
			taskForLease(t, root, state, "host")
			beforeCandidateLease = func(c QueuedTask) {
				if err := setTaskNeedsHost(c.Item.Dir, "host check"); err != nil {
					t.Fatal(err)
				}
			}
			defer func() { beforeCandidateLease = nil }()
			got, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
			if err != nil || got.Outcome != AssignmentDrained || got.Lease != nil || got.Busy.Host != 1 {
				t.Fatalf("assignment: %+v %v", got, err)
			}
		})
	}
}

// A task that needs the host skips the wait check when the queue is scanned. If the host clears
// needs_host before the lease, the task's own wait still holds: it is not claimed early.
func TestHostWaitClearedBeforeLeaseStillHonorsItsWait(t *testing.T) {
	root := t.TempDir()
	item := taskForLease(t, root, StateTodo, "host")
	writeTaskFile(t, filepath.Join(item.Dir, "task.md"), "---\nneeds_host: check the live editor\nnot_before: 2099-01-01T00:00:00Z\n---\n# Task\n")
	beforeCandidateLease = func(c QueuedTask) {
		if err := setTaskNeedsHost(c.Item.Dir, ""); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { beforeCandidateLease = nil }()
	got, err := AssignLoopTaskOnly([]string{root}, testLeaseOwner(), "")
	if err != nil || got.Lease != nil || got.Outcome == assignmentReady || got.Busy.Waiting != 1 || got.Busy.Host != 0 {
		t.Fatalf("assignment: %+v %v", got, err)
	}
	if current := mustTask(t, root, "host"); current.State != StateTodo || current.NeedsHost != "" {
		t.Fatalf("task after assignment: %+v", current)
	}
}

func TestHostWaitForkRetainsCandidateAndResumes(t *testing.T) {
	for _, newer := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted", true: "newer handoff"}[newer], func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "tasks")
			taskForLease(t, root, StateTodo, "host")
			repo := filepath.Join(t.TempDir(), "repo")
			workspace, identity := testAssignmentFork(t, repo, "worker")
			request := ForkAssignmentRequest{AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace, BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner()}
			a, err := AssignForkTask([]string{root}, request)
			if err != nil || a.Lease == nil {
				t.Fatalf("assign: %+v %v", a, err)
			}
			if err := a.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			projected := mustTask(t, a.Owner.Projection, "host")
			writeTaskFile(t, filepath.Join(projected.Dir, "artifacts", "candidate.patch"), "candidate\n")
			if err := setTaskNeedsHost(projected.Dir, "live editor"); err != nil {
				t.Fatal(err)
			}
			if _, err := AcceptForkProjection(repo, root, "host", a.Owner); err != nil {
				t.Fatal(err)
			}
			blocked, err := AssignForkTask([]string{root}, request)
			if err != nil || blocked.Outcome != ForkAssignmentUnavailable || blocked.Task.Item.NeedsHost != "live editor" {
				t.Fatalf("host assignment: %+v %v", blocked, err)
			}
			canonical := mustTask(t, root, "host")
			if err := setTaskNeedsHost(canonical.Dir, ""); err != nil {
				t.Fatal(err)
			}
			if newer {
				if err := setTaskNeedsHost(projected.Dir, "new requirement"); err != nil {
					t.Fatal(err)
				}
			}
			resumed, err := AssignForkTask([]string{root}, request)
			if err != nil || resumed.Lease == nil {
				t.Fatalf("resume: %+v %v", resumed, err)
			}
			defer resumed.Lease.Release()
			current := mustTask(t, a.Owner.Projection, "host")
			want := ""
			if newer {
				want = "new requirement"
			}
			if current.NeedsHost != want {
				t.Fatalf("marker = %q, want %q", current.NeedsHost, want)
			}
			if data, err := os.ReadFile(filepath.Join(current.Dir, "artifacts", "candidate.patch")); err != nil || string(data) != "candidate\n" {
				t.Fatalf("candidate = %q %v", data, err)
			}
		})
	}
}

func TestHostWaitWriteStaysInOpenedFolder(t *testing.T) {
	base := t.TempDir()
	original, replacement := filepath.Join(base, "original"), filepath.Join(base, "replacement")
	for _, dir := range []string{original, replacement} {
		writeTaskFile(t, filepath.Join(dir, "task.md"), "---\nneeds_host: preserve this reason\n---\n# Task\n")
	}
	root, err := os.OpenRoot(original)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	parked := filepath.Join(base, "parked")
	if err := os.Rename(original, parked); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, original); err != nil {
		t.Fatal(err)
	}
	if err := setTaskNeedsHostRoot(root, ""); err != nil {
		t.Fatal(err)
	}
	if body := readWaitFile(t, filepath.Join(replacement, "task.md")); !strings.Contains(body, "needs_host: preserve this reason") {
		t.Fatal("host write followed swapped folder")
	}
	if body := readWaitFile(t, filepath.Join(parked, "task.md")); strings.Contains(body, "needs_host:") {
		t.Fatal("original folder was not updated")
	}
}

func TestHostWaitBoardDoesNotAskForADecision(t *testing.T) {
	repo := t.TempDir()
	root := filepath.Join(repo, TasksRoot)
	hostTask(t, root, StateInProgress, "host")
	output := captureStdout(t, func() { _, _ = TasksWatch(Host{}, repo, []string{root}) })
	if !strings.Contains(output, "check the live editor") || !strings.Contains(output, "Needs you") || strings.Contains(output, "tasks decisions") || strings.Contains(output, "worker gone") {
		t.Fatal(output)
	}
}

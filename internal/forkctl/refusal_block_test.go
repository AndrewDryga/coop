package forkctl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop fork rm` refuses work it would discard in the shared block: what is there, and the ways
// forward. It is a command that could not do its job (exit 1), not rejected input.
func TestForkRmGuardNamesWhatDeletingWouldDiscard(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	ws, err := forkspace.Setup(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refusal := func(stage string) *ui.UsageError {
		t.Helper()
		code, err := c.ForkRm([]string{"perf", "--yes"})
		var usage *ui.UsageError
		if code != 1 || !errors.As(err, &usage) {
			t.Fatalf("fork rm with %s = (%d, %v), want exit 1 in the shared block", stage, code, err)
		}
		return usage
	}
	dirty := refusal("uncommitted changes")
	if dirty.Headline != `Fork "perf" has uncommitted changes` || dirty.Cause != "Deleting it would discard them." ||
		!slices.Equal(dirty.Rows, [][2]string{{"Review it:", "coop fork review perf"}, {"Delete it anyway:", "coop fork rm perf --force"}}) {
		t.Errorf("uncommitted refusal = %#v", dirty)
	}
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "work")
	unmerged := refusal("unmerged commits")
	if unmerged.Headline != `Fork "perf" has unmerged commits` ||
		!slices.Equal(unmerged.Rows, [][2]string{{"Merge it:", "coop fork merge perf"}, {"Delete it anyway:", "coop fork rm perf --force"}}) {
		t.Errorf("unmerged refusal = %#v", unmerged)
	}
	if !pathExists(ws) {
		t.Fatal("a refused fork rm deleted the fork")
	}
}

// A fork that holds task work names what it holds — the task itself, not a list of everything a
// fork could hold — and offers only the ways out that apply: a fork with no commits has nothing to
// merge, and --force returns its task to the queue.
func TestForkRmTaskRefusalNamesTheAssignedTask(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	root := filepath.Join(repo, tasks.TasksRoot)
	if err := tasks.ScaffoldStateDirs(root); err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(root, tasks.StateTodo, "fix-login", "task.md"), "# Fix login\n")
	ws, err := forkspace.Setup(repo, "f2")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, "f2")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, "f2")
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	assignment, err := tasks.AssignForkTask([]string{root}, tasks.ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: ws,
		BaselineHead: forkspace.GitOut(ws, "rev-parse", "HEAD"),
		LeaseOwner:   tasks.TaskLeaseOwner{RunID: "test", PID: os.Getpid(), Provider: "claude", Target: "claude"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}

	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	code, err := c.ForkRm([]string{"f2", "--yes"})
	var usage *ui.UsageError
	if code != 1 || !errors.As(err, &usage) {
		t.Fatalf("fork rm with an assigned task = (%d, %v), want exit 1 in the shared block", code, err)
	}
	if usage.Headline != `Fork "f2" still has 1 assigned task: fix-login` || usage.Cause != "" ||
		!slices.Equal(usage.Rows, [][2]string{{"Finish it:", "coop fork f2 --loop"}, {"Return the task and delete it:", "coop fork rm f2 --force"}}) {
		t.Errorf("assigned-task refusal = %#v", usage)
	}
	if !pathExists(ws) {
		t.Fatal("a refused fork rm deleted the fork")
	}
}

// Each kind of task work gets its own words and its own way out; several at once are listed.
func TestForkRmTaskRefusalOffersOnlyTheWaysOutThatApply(t *testing.T) {
	force := [2]string{"Delete it anyway:", "coop fork rm f2 --force"}
	for _, tc := range []struct {
		name        string
		needsRebase bool
		summary     tasks.ForkTaskStateSummary
		headline    string
		cause       string
		rows        [][2]string
	}{{
		name:     "several assigned tasks",
		summary:  tasks.ForkTaskStateSummary{Assignments: 5, AssignedTasks: []string{"a", "b", "c", "d", "e"}},
		headline: `Fork "f2" still has 5 assigned tasks: a, b, c and 2 more`,
		rows:     [][2]string{{"Finish it:", "coop fork f2 --loop"}, {"Return the tasks and delete it:", "coop fork rm f2 --force"}},
	}, {
		name:     "reviewed change",
		summary:  tasks.ForkTaskStateSummary{Candidate: true},
		headline: `Fork "f2" still has a reviewed change waiting to merge`,
		rows:     [][2]string{{"Merge it:", "coop fork merge f2"}, force},
	}, {
		name:        "reviewed change its loop must rebase",
		needsRebase: true,
		summary:     tasks.ForkTaskStateSummary{Candidate: true},
		headline:    `Fork "f2" still has a reviewed change waiting to merge`,
		rows:        [][2]string{{"Rebase and review it:", "coop fork f2 --loop"}, force},
	}, {
		name:     "proposals",
		summary:  tasks.ForkTaskStateSummary{PreparedProposals: 1, PendingProposals: 1},
		headline: `Fork "f2" still has 2 proposed tasks not yet added to the project`,
		rows:     [][2]string{{"Finish it:", "coop fork f2 --loop"}, force},
	}, {
		name:     "added-task records",
		summary:  tasks.ForkTaskStateSummary{ImportedReceipts: 1},
		headline: `Fork "f2" still has a record of 1 task it added to the project`,
		rows:     [][2]string{force},
	}, {
		name:     "interrupted forced delete",
		summary:  tasks.ForkTaskStateSummary{DiscardPending: true},
		headline: `Fork "f2" still has an earlier forced delete that stopped partway`,
		rows:     [][2]string{{"Finish deleting it:", "coop fork rm f2 --force"}},
	}, {
		name:     "several kinds",
		summary:  tasks.ForkTaskStateSummary{Assignments: 1, AssignedTasks: []string{"fix-login"}, Candidate: true, PendingProposals: 1},
		headline: `Fork "f2" still has task work`,
		cause:    "1 assigned task: fix-login.\nA reviewed change waiting to merge.\n1 proposed task not yet added to the project.",
		rows:     [][2]string{{"Merge it:", "coop fork merge f2"}, {"Return the task and delete it:", "coop fork rm f2 --force"}},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			var usage *ui.UsageError
			if err := taskStateRefusal("f2", tc.needsRebase, tc.summary); !errors.As(err, &usage) {
				t.Fatalf("refusal = %v, want the shared block", err)
			}
			if usage.Headline != tc.headline || usage.Cause != tc.cause || !slices.Equal(usage.Rows, tc.rows) || usage.ExitCode != 1 {
				t.Errorf("refusal = %#v", usage)
			}
			if strings.Contains(usage.Error(), "canonical") {
				t.Errorf("refusal leaks internal jargon: %s", usage.Error())
			}
		})
	}
}

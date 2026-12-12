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
	repo, _, ws := forkAssignedFixLogin(t)
	c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	refuseForkRm(t, c, `Fork "f2" still has 1 assigned task: fix-login`,
		[][2]string{{"Finish it:", "coop fork f2 --loop"}, {"Return the task and delete it:", "coop fork rm f2 --force"}})
	if !pathExists(ws) {
		t.Fatal("a refused fork rm deleted the fork")
	}
}

// A task whose folder was deleted after a fork took it, whether or not it was added again, is still
// that fork's assignment, which its loop can no longer work: coop fork rm names it and offers only
// --force, the one command that ends that assignment. That deletes the fork and its record and leaves
// a folder added again as it is, free to claim. Before, a folder not added again failed both, and a
// whole task queue deleted and not added again failed them after that.
func TestForkRmForceEndsAnAssignmentOfADeletedFolder(t *testing.T) {
	for _, tc := range []struct {
		name         string
		again, queue bool // the folder was added again; the whole queue was deleted
	}{
		{name: "added again", again: true},
		{name: "not added again"},
		{name: "whole queue deleted", queue: true},
	} {
		again := tc.again
		t.Run(tc.name, func(t *testing.T) {
			repo, root, _ := forkAssignedFixLogin(t)
			dir := filepath.Join(root, tasks.StateInProgress, "fix-login")
			gone := dir
			if tc.queue {
				gone = root
			}
			if err := os.RemoveAll(gone); err != nil {
				t.Fatal(err)
			}
			if again {
				writeTaskFile(t, filepath.Join(dir, "task.md"), "# Fix login again\n")
			}
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			refuseForkRm(t, c, `Fork "f2" still has 1 assigned task whose folder was deleted: fix-login`,
				[][2]string{{"End the assignment and delete it:", "coop fork rm f2 --force"}})

			var code int
			var err error
			stderr := captureStderr(t, func() { code, err = c.ForkRm([]string{"f2", "--force", "--yes"}) })
			if code != 0 || err != nil {
				t.Fatalf("coop fork rm f2 --force = (%d, %v)", code, err)
			}
			if !strings.Contains(stderr, "End its assignment of a task whose folder was deleted, and leave any new folder of that task as it is.") ||
				strings.Contains(stderr, "Return 1 assigned task") {
				t.Errorf("coop fork rm f2 --force preview:\n%s", stderr)
			}
			if left := forkRemains(t, repo, "f2"); len(left) > 0 {
				t.Fatalf("coop fork rm exited 0 and left: %q", left)
			}
			if !again {
				if tc.queue {
					if _, err := os.Lstat(root); !os.IsNotExist(err) {
						t.Fatalf("coop fork rm made the deleted queue again: %v", err)
					}
				} else if _, ok, err := tasks.CurrentTask(root, "fix-login"); ok || err != nil {
					t.Fatalf("coop fork rm made a folder of the deleted task: %v, %v", ok, err)
				}
				writeTaskFile(t, filepath.Join(root, tasks.StateTodo, "fix-login", "task.md"), "# Fix login again\n")
			} else if data, err := os.ReadFile(filepath.Join(dir, "task.md")); err != nil || string(data) != "# Fix login again\n" {
				t.Fatalf("the folder there now after coop fork rm = %q, %v", data, err)
			}
			if code, err := tasks.CmdTasksFolder(repo, root, []string{"claim", "fix-login"}); code != 0 || err != nil {
				t.Fatalf("claim after coop fork rm = %d, %v", code, err)
			}
		})
	}
}

// forkAssignedFixLogin makes a repo whose fork f2 was assigned its task fix-login.
func forkAssignedFixLogin(t *testing.T) (repo, root, ws string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo = initRepo(t)
	root = filepath.Join(repo, tasks.TasksRoot)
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
	return repo, root, ws
}

// refuseForkRm checks that coop fork rm f2, without --force, refuses with headline and rows.
func refuseForkRm(t *testing.T, c *Control, headline string, rows [][2]string) {
	t.Helper()
	code, err := c.ForkRm([]string{"f2", "--yes"})
	var usage *ui.UsageError
	if code != 1 || !errors.As(err, &usage) {
		t.Fatalf("fork rm with an assigned task = (%d, %v), want exit 1 in the shared block", code, err)
	}
	if usage.Headline != headline || usage.Cause != "" || !slices.Equal(usage.Rows, rows) {
		t.Errorf("assigned-task refusal = %#v", usage)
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
		name:     "a task whose folder was deleted",
		summary:  tasks.ForkTaskStateSummary{Assignments: 1, AssignedTasks: []string{"a"}, DeletedTasks: []string{"a"}, PendingProposals: 1},
		headline: `Fork "f2" still has task work`,
		cause:    "1 assigned task whose folder was deleted: a.\n1 proposed task not yet added to the project.",
		rows:     [][2]string{{"End the assignment and delete it:", "coop fork rm f2 --force"}},
	}, {
		name:     "tasks to return and a task whose folder was deleted",
		summary:  tasks.ForkTaskStateSummary{Assignments: 3, AssignedTasks: []string{"a", "b", "c"}, DeletedTasks: []string{"b"}},
		headline: `Fork "f2" still has task work`,
		cause:    "2 assigned tasks: a, c.\n1 assigned task whose folder was deleted: b.",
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

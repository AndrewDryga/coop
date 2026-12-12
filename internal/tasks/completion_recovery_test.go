package tasks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestUncommittedCompletionCanRetry(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	for _, scenario := range []string{"clean", "inherited untracked", "inherited staged", "inherited unstaged", "inherited deleted", "untracked", "staged", "unstaged", "hidden edit", "missing baseline", "advanced", "bound", "malformed", "graft", "shallow", "unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			writeTaskFile(t, filepath.Join(repo, "source"), "original\n")
			git("add", "source")
			message := "base"
			if scenario == "bound" || scenario == "graft" || scenario == "shallow" {
				message += "\n\nCoop-Task: task"
			} else if scenario == "malformed" {
				message += "\n\nCoop-Task: task extra"
			}
			git("commit", "-m", message)
			if scenario == "graft" || scenario == "shallow" {
				git("commit", "--allow-empty", "-m", "descendant")
			}
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			switch scenario {
			case "inherited untracked", "inherited staged":
				writeTaskFile(t, filepath.Join(repo, "unrelated"), "preserve me\n")
				if scenario == "inherited staged" {
					git("add", "unrelated")
				}
			case "inherited unstaged":
				writeTaskFile(t, filepath.Join(repo, "source"), "inherited\n")
			case "inherited deleted":
				if err := os.Remove(filepath.Join(repo, "source")); err != nil {
					t.Fatal(err)
				}
			}
			baseline, err := CaptureCheckoutSnapshot(repo)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "untracked", "staged":
				writeTaskFile(t, filepath.Join(repo, "unrelated"), "preserve me\n")
				if scenario == "staged" {
					git("add", "unrelated")
				}
			case "unstaged":
				writeTaskFile(t, filepath.Join(repo, "source"), "modified\n")
			case "hidden edit":
				git("update-index", "--assume-unchanged", "source")
				writeTaskFile(t, filepath.Join(repo, "source"), "hidden\n")
				if status := forkspace.GitOut(repo, "status", "--porcelain", "--untracked-files=all"); status != "" {
					t.Fatalf("fixture edit must be hidden: %s", status)
				}
			case "missing baseline":
				baseline = nil
			case "advanced":
				git("commit", "--allow-empty", "-m", "unbound work")
			case "graft":
				writeTaskFile(t, filepath.Join(repo, ".git", "info", "grafts"), base+"\n")
			case "shallow":
				writeTaskFile(t, filepath.Join(repo, ".git", "shallow"), base+"\n")
			case "unreadable":
				base = "not-a-commit"
			}
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			if scenario == "unreadable" {
				head = base
			}
			wantAllowed := scenario == "clean" || strings.HasPrefix(scenario, "inherited ")
			if got := UncommittedCompletionCanRetry(repo, base, head, "task", baseline, NoChangeCompletionAuthority{}); got != wantAllowed {
				t.Fatalf("can retry %s = %v", scenario, got)
			}
		})
	}
}

func TestParkUncommittedCompletion(t *testing.T) {
	for _, obstruct := range []bool{false, true} {
		t.Run(map[bool]string{false: "preserves evidence", true: "refuses unsafe metadata"}[obstruct], func(t *testing.T) {
			root := t.TempDir()
			id := "task"
			dir := filepath.Join(root, StateInProgress, id)
			writeTaskFile(t, filepath.Join(dir, "task.md"), "# Decision task\n")
			writeTaskFile(t, filepath.Join(dir, "log.md"), "# Log\nEvidence to preserve\n")
			writeTaskFile(t, filepath.Join(dir, "state.md"), "# State\n")
			previous := "# Old decision\n\n**Resolution:** old answer\n"
			writeTaskFile(t, filepath.Join(dir, "decision.md"), previous)
			if obstruct {
				if err := os.Remove(filepath.Join(dir, "log.md")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("decision.md", filepath.Join(dir, "log.md")); err != nil {
					t.Fatal(err)
				}
			}
			item := mustReadTaskTree(t, root)[0]
			err := ParkUncommittedCompletion(QueuedTask{Root: root, Item: item})
			if obstruct {
				if err == nil || !pathExists(dir) || readFileString(filepath.Join(dir, "decision.md")) != previous {
					t.Fatalf("unsafe metadata park = %v; task/evidence changed", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			blocked := filepath.Join(root, StateBlocked, id)
			if pathExists(dir) || !pathExists(blocked) || mustDecisionResolved(t, filepath.Join(blocked, "decision.md")) {
				t.Fatal("task not parked with an unanswered decision")
			}
			log := readFileString(filepath.Join(blocked, "log.md"))
			if !strings.Contains(log, "Evidence to preserve") || !strings.Contains(log, previous) || !strings.Contains(log, "no completion was accepted") {
				t.Fatalf("park lost evidence: %s", log)
			}
			decision := readFileString(filepath.Join(blocked, "decision.md"))
			for _, want := range []string{"tasks_complete", "outcome", "reason", "evidence", "already_satisfied", "could_not_reproduce", "wont_fix", "unblock"} {
				if !strings.Contains(decision, want) {
					t.Errorf("decision omitted no-change recovery %q: %s", want, decision)
				}
			}
			state := readFileString(filepath.Join(blocked, "state.md"))
			if strings.Contains(decision, "decision commit") || strings.Contains(state, "completion needs a commit") {
				t.Fatalf("recovery still requires a fake commit: %s\n%s", decision, state)
			}
		})
	}
}

func TestNoChangeCompletionAllowed(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, scenario := range []string{"unchanged", "unrelated staged", "new dirty work", "advanced history", "existing binding"} {
		t.Run(scenario, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			message := "base"
			if scenario == "existing binding" {
				message += "\n\nCoop-Task: task"
			}
			git("commit", "--allow-empty", "-m", message)
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			if scenario == "unrelated staged" {
				writeTaskFile(t, filepath.Join(repo, "unrelated"), "preserve me\n")
				git("add", "unrelated")
			}
			baseline, err := CaptureCheckoutSnapshot(repo)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "new dirty work":
				writeTaskFile(t, filepath.Join(repo, "new-work"), "changed\n")
			case "advanced history":
				git("commit", "--allow-empty", "-m", "new history")
			}
			err = NoChangeCompletionAllowed(repo, base, forkspace.GitOut(repo, "rev-parse", "HEAD"), "task", baseline, NoChangeCompletionAuthority{})
			wantAllowed := scenario == "unchanged" || scenario == "unrelated staged"
			if (err == nil) != wantAllowed {
				t.Fatalf("no-change completion %s: %v", scenario, err)
			}
			// A reopened task's worker must learn which call closes it, not just that outcome failed.
			if scenario == "existing binding" && !strings.Contains(err.Error(), "close it with a normal completion, calling tasks_complete without outcome") {
				t.Fatalf("bound-task outcome refusal does not name the call that closes it: %v", err)
			}
		})
	}
}

// Another session edited an untracked file while a worker closed its task with no change. The
// refusal was right but named no file, so nobody could tell that edit from the worker's own. It
// names the first three changed paths in order and counts the rest.
func TestNoChangeRefusalNamesTheChangedPaths(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, test := range []struct {
		name    string
		changed []string
		want    string
	}{
		{"one untracked file", []string{"gui/src/model.rs"}, `at "gui/src/model.rs"`},
		{"five files", []string{"e", "d", "c", "b", "a"}, `at "a", "b", "c" and 2 more`},
		// Another task's accepted commit moved HEAD during the attempt: each path is judged on its own.
		{"after another task's commit", []string{"e", "d", "c", "b", "a"}, `at "a", "b", "c" and 2 more`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
			repo, git := gitrepo.New(t)
			ignoreTaskFolders(t, repo)
			root := filepath.Join(repo, TasksRoot)
			other := taskWithCompletedChecklist(t, root, StateInProgress, "other")
			git("commit", "--allow-empty", "-m", "base")
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			for _, name := range test.changed {
				writeTaskFile(t, filepath.Join(repo, name), "before\n")
			}
			baseline, err := CaptureCheckoutSnapshot(repo)
			if err != nil {
				t.Fatal(err)
			}
			if test.name == "after another task's commit" {
				writeTaskFile(t, filepath.Join(repo, "other.txt"), "other work\n")
				git("add", "other.txt")
				git("commit", "-m", "Other work\n\nCoop-Task: other")
				if err := CompleteTrustedTask(repo, root, other); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range test.changed {
				writeTaskFile(t, filepath.Join(repo, name), "after\n")
			}
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			err = NoChangeCompletionAllowed(repo, base, head, "task", baseline, NoChangeCompletionAuthority{QueueRoots: []string{root}})
			if err == nil || !strings.Contains(err.Error(), "found changes in the working tree or index "+test.want) {
				t.Fatalf("refusal = %v, want it to name %s", err, test.want)
			}
		})
	}
}

// A task committed long ago and then parked for a person could never be closed by a worker: a new
// binding would be its second, an older commit cannot be amended, and an outcome was refused for
// any bound task. A worker that changed nothing may now close it over that commit. The two cases
// with their own way on keep it: a commit at HEAD, and a task a final review holds.
func TestNoChangeCompletionOverAnExistingCommit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for scenario, want := range map[string]string{
		"older commit":         "",
		"commit at HEAD":       "Coop-Recovery",
		"two commits":          "already has a commit binding",
		"made in this attempt": "made during this attempt",
		"new dirty work":       "", // refused by the content check, whose words are its own
		"unreadable review":    "read the review record",
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
			repo, git := gitrepo.New(t)
			root := filepath.Join(repo, ".agent", "tasks")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			git("commit", "--allow-empty", "-m", "start")
			start := forkspace.GitOut(repo, "rev-parse", "HEAD")
			git("commit", "--allow-empty", "-m", "Ship it\n\nCoop-Task: task")
			if scenario == "two commits" {
				git("commit", "--allow-empty", "-m", "Ship it again\n\nCoop-Task: task")
			}
			if scenario != "commit at HEAD" {
				git("commit", "--allow-empty", "-m", "later work")
			}
			head := forkspace.GitOut(repo, "rev-parse", "HEAD")
			base := head
			if scenario == "made in this attempt" {
				git("checkout", "-q", "--detach", start)
			}
			baseline, err := CaptureCheckoutSnapshot(repo)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "made in this attempt":
				base = start
				git("checkout", "-q", "--detach", head)
			case "new dirty work":
				writeTaskFile(t, filepath.Join(repo, "new-work"), "changed\n")
			case "unreadable review":
				name, err := pendingReviewRecordName(root, "task")
				if err != nil {
					t.Fatal(err)
				}
				writeTaskFile(t, filepath.Join(os.Getenv(TestLeaseAuthorityRootEnv), name), "not a record\n")
			}
			authority := NoChangeCompletionAuthority{QueueRoots: []string{root}}
			err = NoChangeCompletionAllowed(repo, base, head, "task", baseline, authority)
			if allowed := scenario == "older commit"; (err == nil) != allowed {
				t.Fatalf("no-change close = %v, want allowed: %v", err, allowed)
			}
			if err != nil && !strings.Contains(err.Error(), want) {
				t.Errorf("refusal = %v, want it to say %q", err, want)
			}
			// A retry of a refused ordinary completion moves the attempt's base, so it never passes
			// over a binding.
			if UncommittedCompletionCanRetry(repo, base, head, "task", baseline, authority) {
				t.Error("a bound task was given the retry of an unbound one")
			}
		})
	}
}

// A task a final review holds closes under that review, never by a worker's no-change outcome.
func TestNoChangeCompletionRefusedWhileAFinalReviewHoldsTheTask(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	repo, root, _, assignment, done, plan := pendingReviewTestCompletion(t)
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	bindings, ok := rawTaskBindings(repo, "HEAD")
	if !ok || len(bindings[done.ID]) != 1 {
		t.Fatalf("fixture bindings = %v", bindings)
	}
	if out, err := exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-q", "-m", "later work").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	authority := NoChangeCompletionAuthority{QueueRoots: []string{root}}
	if err := boundNoChangeAllowed(repo, head, head, done.ID, bindings[done.ID], authority, true); err == nil || !strings.Contains(err.Error(), "a final review holds this task") {
		t.Fatalf("no-change close of a task under review = %v", err)
	}
	// The same history closes once no review holds it.
	if err := boundNoChangeAllowed(repo, head, head, done.ID, bindings[done.ID], NoChangeCompletionAuthority{}, true); err != nil {
		t.Fatalf("the fixture is refused for another reason: %v", err)
	}
}

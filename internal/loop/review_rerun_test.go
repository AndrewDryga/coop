package loop

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// passReview answers a review box with a passing receipt for its subjects.
func passReview(t *testing.T, repo string, s box.RunSpec) (int, error) {
	verdict := ""
	for _, id := range s.ReviewSubjects {
		verdict += "AUDIT EVIDENCE — " + id + " — gate: checked — findings: none\n"
	}
	c, _ := reviewOnlyControl(t, repo, verdict+"REVIEW COMPLETE — PASS — reopened: none")
	return c.boxRun(s)
}

// A person's commit, edit or staged file during a report-only final review voids that verdict, and
// the run reviews the project as it is now instead of ending. A project that never holds still
// stops the run after the last rerun, with the review still owed.
func TestReportOnlyReviewRunsAgainWhenTheProjectChanges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changes int // reviews the person changes the project during
		commit  bool
		stage   bool
		reviews int
		code    int
	}{
		{name: "commit", changes: 1, commit: true, stage: true, reviews: 2},
		{name: "edit", changes: 1, reviews: 2},
		{name: "staged", changes: 1, stage: true, reviews: 2},
		{name: "never steady", changes: 9, commit: true, stage: true, reviews: 1 + maxReviewReruns, code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, git := pendingReviewRepoWithGit(t, "subject", "later", 3)
			c, _ := reviewOnlyControl(t, repo, "")
			reviews := 0
			c.boxRun = func(s box.RunSpec) (int, error) {
				reviews++
				if reviews <= tc.changes {
					writeTaskFile(t, filepath.Join(repo, "work.txt"), fmt.Sprintf("mine %d\n", reviews))
					if tc.stage {
						git("add", "work.txt")
					}
					if tc.commit {
						git("commit", "-qm", "person")
					}
				}
				return passReview(t, repo, s)
			}
			spec := func() RunSpec {
				return RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard,
					ReviewOnly: true, Continue: "coop loop claude", Rotation: rts("work")}
			}
			var code int
			var err error
			out := captureStderr(t, func() {
				code, err = c.Run(spec())
			})
			if code != tc.code || (err != nil) != (tc.code != 0) || reviews != tc.reviews {
				t.Fatalf("run = (%d, %v) after %d reviews, want %d after %d\n%s", code, err, reviews, tc.code, tc.reviews, out)
			}
			if !strings.Contains(out, "The project changed during the review") {
				t.Errorf("the run does not say why it reviewed again\n%s", out)
			}
			if tc.code != 0 { // the review is still owed, and a steady project settles it
				tc.changes = 0
				out = captureStderr(t, func() { code, err = c.Run(spec()) })
				if code != 0 || err != nil || reviews != tc.reviews+1 {
					t.Errorf("continued run = (%d, %v) after %d reviews, want success after one more\n%s", code, err, reviews, out)
				}
			}
		})
	}
}

// The task review and the final verification run again the same way.
func TestEveryReportOnlyStageRunsAgainWhenTheProjectChanges(t *testing.T) {
	repo, queue, git := pendingReviewRepoWithGit(t, "prior", "subject", 0)
	writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), "between:\n  enabled: true\n  prompt: check the task\nverify:\n  enabled: true\n  prompt: run the checks\n")
	dir := filepath.Join(queue, stateTodo, "subject")
	writeTaskFile(t, filepath.Join(dir, "state.md"), "# State — subject\n\n**Status:** in progress\n**Done so far:** verified\n**Next action:** complete\n**Traps:** none\n")
	if err := tasks.RewriteSubtasks(dir, []tasks.Subtask{{Text: "work verified", Done: true}}); err != nil {
		t.Fatal(err)
	}
	c, _ := reviewOnlyControl(t, repo, "")
	reviews := 0
	c.boxRun = func(s box.RunSpec) (int, error) {
		if s.TaskTools == nil {
			reviews++
			if reviews%2 == 1 { // the first review of each stage
				writeTaskFile(t, filepath.Join(repo, "work.txt"), fmt.Sprintf("mine %d\n", reviews))
				git("commit", "-qam", "person")
			}
			return passReview(t, repo, s)
		}
		writeTaskFile(t, filepath.Join(s.Repo, "subject.txt"), "done\n")
		git("-C", s.Repo, "add", "subject.txt")
		runWorkerGit(git, s.Repo, "commit", "-qm", "work\n\nCoop-Task: subject", "--only", "--", "subject.txt")
		if refused, text := callTaskTool(t, s.TaskTools, "tasks_append_log", map[string]any{"id": "subject", "entry": "Implemented the change and checked the resulting commit."}); refused {
			t.Error(text)
		}
		if refused, text := callTaskTool(t, s.TaskTools, "tasks_complete", map[string]any{"id": "subject", "unrun_checks": []string{}}); refused {
			t.Error(text)
		}
		_, err := io.WriteString(s.Stdout, workDone)
		return 0, err
	}
	var code int
	var err error
	out := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "fixture", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard, Continue: "coop loop claude", Rotation: rts("work")})
	})
	if code != 3 || err != nil || reviews != 6 || strings.Count(out, "The project changed during the review") != 3 {
		t.Fatalf("run = (%d, %v) after %d reviews, want 3 for the fixture task that waits for an answer after two of each stage\n%s", code, err, reviews, out)
	}
	if forkspace.GitOut(repo, "show", "HEAD:work.txt") != "mine 5" {
		t.Error("the project lost the person's last commit")
	}
}

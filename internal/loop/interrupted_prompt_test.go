package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/tasks"
)

// A worker whose accepted completion the host took back is told the one thing it needs: the commit
// is accepted, verify it and close with no new commit. The review-rework preamble spoke of a finding
// nobody made, and the crash-recovery one told it to amend the commit the host had accepted.
func TestInterruptedCompletionResumePrompt(t *testing.T) {
	accepted := strings.Repeat("ab", 20)
	reopen := tasks.AuditReopenRecord{TaskID: "cover-parsing", BaselineHead: accepted, Interrupted: true}
	pre := tasks.ResumePrefixFor(t.TempDir(), "cover-parsing", tasks.StateInProgress, &reopen, nil)
	want := "Task cover-parsing: co:op accepted this task's commit " + accepted[:12] + " and was interrupted before handing it back. " +
		"Verify it, then call tasks_complete without outcome and with no new commit; never amend it."
	if !strings.HasPrefix(pre, want) {
		t.Fatalf("resume line = %q, want it to open with %q", pre, want)
	}
	for _, want := range []string{"NOT crash recovery", "no review reported a finding", "WITHOUT a Coop-Task or Coop-Recovery trailer"} {
		if !strings.Contains(pre, want) {
			t.Errorf("resume line lacks %q:\n%s", want, pre)
		}
	}
	for _, banned := range []string{"host audit reopened it", "Coop-Recovery: <current UTC timestamp>", "recorded finding"} {
		if strings.Contains(pre, banned) {
			t.Errorf("resume line keeps %q:\n%s", banned, pre)
		}
	}
	// The work prompt under this authority is the rework one: an outcome is refused, and a real
	// problem is repaired in one commit without a trailer.
	work := LoopWorkPrompt("/repo", ".agent/tasks", "cover-parsing", "claude", nil, nil, true)
	if !strings.Contains(work, "complete it with zero new commits") || !strings.Contains(work, "Never amend, rebase, squash, or fold the task's bound commit") {
		t.Errorf("the rework prompt lost the rules the interrupted line relies on")
	}
	// Once a rejected attempt moved the record past the accepted commit, the ordinary rework
	// preamble is the true one.
	moved := reopen
	moved.History = []tasks.AuditReopenCommit{{ChangeTree: "tree"}}
	if got := tasks.ResumePrefixFor(t.TempDir(), "cover-parsing", tasks.StateInProgress, &moved, nil); strings.Contains(got, "interrupted before handing it back") {
		t.Errorf("a moved record still names the accepted commit:\n%s", got)
	}
}

// Every place that tells an agent where task scratch goes says, in the same words, that link-heavy
// trees go under /tmp: a virtual environment in a task's tmp/ stopped a fork's hand-back (2026-12-13).
func TestTaskFolderLinksRuleIsToldEverywhere(t *testing.T) {
	if work := LoopWorkPrompt("/repo", ".agent/tasks", "task-42", "claude", nil, nil, false); !strings.Contains(work, tasks.TaskFolderLinksRule) {
		t.Error("the work prompt does not say where link-heavy scratch goes")
	}
	for _, doc := range []string{
		"../../AGENTS.md", "../../.agent/tasks/README.md",
		"../scaffold/templates/AGENTS.md", "../scaffold/templates/agent/tasks/README.md",
	} {
		body, err := os.ReadFile(filepath.FromSlash(doc))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(strings.Fields(string(body)), " "), tasks.TaskFolderLinksRule) {
			t.Errorf("%s does not carry the rule %q", doc, tasks.TaskFolderLinksRule)
		}
	}
}

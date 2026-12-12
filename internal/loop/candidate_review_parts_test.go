package loop

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// candidateReviewRun runs a fork candidate review of ids, each archived in the queue queueOf names,
// with signoff.prompt set to signoff. answer is a reviewer's reply to a prompt whose response format
// names subjects. It returns the run's result, its output and every box's prompt.
func candidateReviewRun(t *testing.T, ids []string, queueOf func(string) string, signoff string, answer func(subjects []string) string) (int, string, []string, error) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, _ := gitrepo.NewCommitted(t)
	var queues []string
	for _, id := range ids {
		writeTaskFile(t, filepath.Join(repo, queueOf(id), tasks.StateDone, id, "task.md"), "# "+id+"\n")
		if !slices.Contains(queues, queueOf(id)) {
			queues = append(queues, queueOf(id))
		}
	}
	writeTaskFile(t, filepath.Join(repo, ".agent", "loop.yaml"), "signoff:\n  prompt: |\n    "+strings.ReplaceAll(signoff, "\n", "\n    ")+"\n")
	rt, _ := recordLoopServiceCleanup(t, repo)
	c := New(openConfig(&config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}), rt, "test", Host{})
	var prompts []string
	c.boxRun = func(spec box.RunSpec) (int, error) {
		prompt := spec.Cmd[slices.IndexFunc(spec.Cmd, func(arg string) bool { return strings.Contains(arg, "FINAL RESPONSE FORMAT:") })]
		prompts = append(prompts, prompt)
		_, _ = fmt.Fprintf(spec.Stdout, "{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", answer(responseSubjects(prompt)))
		_, _ = fmt.Fprintf(spec.Stdout, "{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":1,\"duration_ms\":1,\"session_id\":\"\"}\n")
		return 0, nil
	}
	var code int
	var err error
	output := captureStderr(t, func() {
		code, err = c.Run(RunSpec{Repo: repo, Image: "img", Agent: "claude", Queues: queues, Sink: io.Discard,
			Rotation:        ladder.NewRotation([]agents.Target{{Provider: "claude"}}),
			CandidateReview: &CandidateReviewSpec{CandidateID: "frozen-candidate", Head: "head", Tree: "tree", Round: 1, TaskIDs: ids}})
	})
	return code, output, prompts, err
}

// responseSubjects is the task IDs a review prompt's response format names, in order.
func responseSubjects(prompt string) []string {
	var ids []string
	for _, line := range strings.Split(prompt[strings.LastIndex(prompt, "FINAL RESPONSE FORMAT:"):], "\n") {
		if rest, ok := strings.CutPrefix(line, "AUDIT EVIDENCE — "); ok {
			id, _, _ := strings.Cut(rest, " — ")
			ids = append(ids, id)
		}
	}
	return ids
}

// passing is a reviewer that passes its tasks and reopens those of them in failing.
func passing(failing ...string) func([]string) string {
	return func(subjects []string) string {
		var verdict, reopened []string
		for _, id := range subjects {
			findings := "none"
			if slices.Contains(failing, id) {
				findings, reopened = "the failure path has no test", append(reopened, id)
			}
			verdict = append(verdict, "AUDIT EVIDENCE — "+id+" — gate: focused tests passed — findings: "+findings)
		}
		if len(reopened) == 0 {
			return strings.Join(append(verdict, "REVIEW COMPLETE — PASS — reopened: none"), "\n")
		}
		return strings.Join(append(verdict, "REVIEW COMPLETE — FAIL — reopened: "+strings.Join(reopened, ",")), "\n")
	}
}

func oneQueue(string) string { return tasksRoot }

// A fork candidate whose review does not fit one prompt, here because signoff.prompt is long, is
// reviewed in parts, one reviewer after another, and every box's prompt fits. Each reviewer gets
// its own tasks; the findings of every part come back together after the last part, and only a
// review whose every part passed approves the candidate. A part that does not finish ends the
// review with its error, even after another part's findings.
func TestCandidateReviewTooLargeForOnePromptRunsInParts(t *testing.T) {
	var ids []string
	for i := range 40 {
		ids = append(ids, fmt.Sprintf("2026-12-%03d-%s", i, strings.Repeat("x", 44)))
	}
	// signoff.prompt fills the prompt so that the instructions and half of the tasks fit, and all of
	// them do not.
	review := CandidateReviewSpec{CandidateID: "frozen-candidate", Head: "head", Tree: "tree", Round: 1, TaskIDs: ids}
	none := len(forkCandidateReviewPrompt("/repo", []string{tasksRoot}, review, []string{""}, reviewPart{}, ""))
	tasksCost := len(forkCandidateReviewPrompt("/repo", []string{tasksRoot}, review, ids, reviewPart{}, "")) - none
	const line = "Check that every changed command has a test of its failure path.\n"
	signoff := strings.Repeat(line, (reviewPromptLimit-none-tasksCost/2-1024)/len(line))
	stage := candidateStage{repo: "/repo", queues: []string{tasksRoot}, held: map[string][]string{}, review: review, prompt: signoff}
	if parts, err := stage.split(); err != nil || len(parts) != 2 {
		t.Fatalf("parts = %d, %v; the fixture must take two prompts", len(parts), err)
	}
	first, last := ids[0], ids[len(ids)-1]

	code, output, prompts, err := candidateReviewRun(t, ids, oneQueue, signoff, passing(first, last))
	var findings *CandidateReviewFindings
	if code != 1 || !errors.As(err, &findings) || len(prompts) != 2 {
		t.Fatalf("review = (%d, %v) after %d boxes, want the findings of two parts\n%s", code, err, len(prompts), output)
	}
	var got []string
	for _, finding := range findings.Tasks {
		got = append(got, finding.TaskID)
	}
	if !slices.Equal(got, []string{first, last}) {
		t.Fatalf("findings name %v, want the first part's %s and the last part's %s", got, first, last)
	}
	var reviewed []string
	for i, prompt := range prompts {
		if len(prompt) > reviewPromptLimit {
			t.Fatalf("part %d's prompt is %d bytes, more than %d", i+1, len(prompt), reviewPromptLimit)
		}
		line := fmt.Sprintf("This candidate review covers %d tasks in %d parts, one reviewer each, because one prompt cannot name them all. This is part %d;", len(ids), len(prompts), i+1)
		if !strings.HasPrefix(prompt, line) || !strings.Contains(prompt, "The task projections this part reviews are:\n") {
			t.Fatalf("part %d's prompt does not say which part it is:\n%.400s", i+1, prompt)
		}
		reviewed = append(reviewed, responseSubjects(prompt)...)
		if !strings.Contains(output, fmt.Sprintf("Review round 1 covers the complete fork candidate. Part %d of %d.", i+1, len(prompts))) ||
			!strings.Contains(output, fmt.Sprintf("· %d of %d tasks\n", len(ids)/2, len(ids))) {
			t.Fatalf("no heading names part %d:\n%s", i+1, output)
		}
	}
	if !slices.Equal(reviewed, ids) {
		t.Fatalf("the parts review %v, want each of the candidate's tasks once, in order", reviewed)
	}
	if strings.Contains(output, "Candidate review round 1 passed") {
		t.Fatalf("a review with findings reads as passed:\n%s", output)
	}

	code, output, prompts, err = candidateReviewRun(t, ids, oneQueue, signoff, passing())
	if code != 0 || err != nil || len(prompts) != 2 || !strings.Contains(output, "Candidate review round 1 passed") {
		t.Fatalf("review whose every part passed = (%d, %v) after %d boxes\n%s", code, err, len(prompts), output)
	}

	// The last part's reviewer answers with no receipt, also to its format correction.
	findFirst := passing(first)
	broken := func(subjects []string) string {
		if slices.Contains(subjects, last) {
			return "I reviewed the tasks."
		}
		return findFirst(subjects)
	}
	code, output, _, err = candidateReviewRun(t, ids, oneQueue, signoff, broken)
	if code != 1 || err == nil || errors.As(err, &findings) || !strings.Contains(output, "Candidate review did not pass") ||
		strings.Contains(output, "Candidate review round 1 passed") {
		t.Fatalf("review whose last part failed = (%d, %v), want that part's error, not the first part's findings\n%s", code, err, output)
	}
}

// A fork gives each task its own projection queue. A part's prompt names only its own tasks'
// queues, so they do not fill every part's prompt; a review in one part names them all.
func TestCandidateReviewPartNamesOnlyItsOwnQueues(t *testing.T) {
	var ids []string
	for i := range 60 {
		ids = append(ids, fmt.Sprintf("2026-12-%03d-%s", i, strings.Repeat("y", 44)))
	}
	queueOf := func(id string) string {
		return filepath.Join(".coop", "task-executions", strings.Repeat("a", 32), id[:11]+strings.Repeat("b", 21), "tasks")
	}
	const queueMark, line = "/.coop/task-executions/", "Check that every changed command has a test of its failure path.\n"
	code, output, prompts, err := candidateReviewRun(t, ids, queueOf, strings.Repeat(line, 95<<10/len(line)), passing())
	if code != 0 || err != nil || len(prompts) < 2 {
		t.Fatalf("review = (%d, %v) after %d boxes, want a pass in parts\n%s", code, err, len(prompts), output)
	}
	for i, prompt := range prompts {
		subjects := responseSubjects(prompt)
		context := prompt[strings.LastIndex(prompt, "Context: the task projection queue(s) are at "):]
		context = context[:strings.Index(context, " and the project contract is ")]
		if got := strings.Count(context, queueMark); len(prompt) > reviewPromptLimit || got != len(subjects) {
			t.Fatalf("part %d of %d bytes names %d queues for %d tasks:\n%s", i+1, len(prompt), got, len(subjects), context)
		}
		for _, id := range subjects {
			if !strings.Contains(context, queueOf(id)) {
				t.Fatalf("part %d does not name the queue of its task %s:\n%s", i+1, id, context)
			}
		}
	}

	code, _, prompts, err = candidateReviewRun(t, ids[:3], queueOf, "", passing())
	if code != 0 || err != nil || len(prompts) != 1 || strings.Count(prompts[0], queueMark) != 3 {
		t.Fatalf("review in one part = (%d, %v) after %d boxes, want one prompt naming every queue", code, err, len(prompts))
	}
}

// When the instructions every part repeats do not fit by themselves, no part can start: the review
// says how large they are and how much of that is signoff.prompt, and starts no box. A candidate that
// fits one prompt is one part, whose prompt says nothing about parts.
func TestCandidateReviewRefusesInstructionsTooLargeForAnyPart(t *testing.T) {
	ids := []string{"task-a", "task-b"}
	review := CandidateReviewSpec{Round: 1, TaskIDs: ids, Head: "abc123"}
	stage := candidateStage{repo: "/repo", queues: []string{tasksRoot}, review: review, prompt: "Check {loop.tasks}."}
	parts, err := stage.split()
	if err != nil || len(parts) != 1 || !slices.Equal(parts[0], ids) {
		t.Fatalf("parts of a candidate that fits = %v, %v; want one part with every task", parts, err)
	}
	if prompt := stage.build(parts[0], reviewPart{index: 1, count: 1, total: 2}); strings.Contains(prompt, "parts") ||
		!strings.HasPrefix(prompt, "Final fork candidate review round 1.") || !strings.Contains(prompt, "The ONLY task projections in this candidate are:\n  - task-a\n  - task-b\n") {
		t.Fatalf("one-part prompt:\n%s", prompt)
	}

	signoff := "Check {loop.tasks}.\n" + strings.Repeat("Read every changed file twice.\n", 125<<10/31)
	stage.prompt = signoff
	_, err = stage.split()
	var tooLong reviewPromptTooLong
	if !errors.As(err, &tooLong) || tooLong.task != "" || tooLong.own != len(candidateSignoffChecks(review, signoff)) || !tooLong.vars {
		t.Fatalf("split = %v (%+v), want the instructions refused with signoff.prompt's share", err, tooLong)
	}
	// A candidate prompt has no optional context to leave out.
	tooLong.task = "task-b"
	if got := tooLong.Error(); strings.Contains(got, "optional") || !strings.HasPrefix(got, "the review prompt for task task-b alone is ") {
		t.Fatalf("one task's failure = %q", got)
	}

	code, output, prompts, err := candidateReviewRun(t, ids, oneQueue, signoff, passing())
	if code != 1 || !errors.As(err, &tooLong) || len(prompts) != 0 {
		t.Fatalf("review = (%d, %v) after %d boxes, want a refusal before any box", code, err, len(prompts))
	}
	for _, want := range []string{
		"The candidate review prompt is too long",
		"The review instructions alone are ",
		"signoff.prompt is ",
		" KB of them with its {loop.*} variables filled in.",
		"No reviewer started, and the candidate is not approved.",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("refusal is missing %q:\n%s", want, output)
		}
	}
}

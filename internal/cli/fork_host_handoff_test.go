package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// A fork whose agent asks for a host session leaves two task.md files: the project's, and the copy
// its agent reads under .coop/task-executions. The loop said "remove needs_host from task.md" and
// named neither. A person who then edited only the project's file lost that edit at the next
// hand-back, and the agent never saw it.
func TestForkHostHandoffNamesBothTaskFilesAndKeepsProjectEdits(t *testing.T) {
	const (
		id       = "2026-12-13-fork-host-handoff"
		evidence = "Host check: npm test passed offline with the cached packages."
	)
	repo := initRepo(t)
	ignoreTheQueue(t, repo)
	queue := filepath.Join(repo, ".agent", "tasks")
	seedForkDecisionTask(t, repo, id)
	ws, identity := setUpForkForDecision(t, repo, "docs")
	a := forkNetworkPreflightApp(t, repo)

	edit := func(path, old, new string) {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(body), old) {
			t.Fatalf("%s does not hold %q (%v):\n%s", path, old, err, body)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(body), old, new, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := func() (project, fork string) {
		t.Helper()
		project, fork, err := tasks.ForkTaskFiles(repo, queue, id)
		if err != nil {
			t.Fatal(err)
		}
		return project, fork
	}
	var passes int
	var sawEvidence bool
	a.forkLoopRun = func(spec loop.RunSpec) (int, error) {
		passes++
		copied := filepath.Join(spec.Repo, spec.Queues[0], tasks.StateInProgress, id, "task.md")
		if passes == 1 {
			// The agent asks for the host, and the loop exits 1 as it does when only such work is left.
			edit(copied, "---\n", "---\nneeds_host: \"fetch the npm packages\"\n")
			return 1, nil
		}
		body, err := os.ReadFile(copied)
		if err != nil {
			t.Error(err)
		}
		sawEvidence = strings.Contains(string(body), evidence) && !strings.Contains(string(body), "needs_host")
		return 0, nil
	}
	namesBoth := func(out string) {
		t.Helper()
		project, fork := files()
		if !strings.Contains(fork, filepath.Join(".coop", "task-executions")) {
			t.Fatalf("fork copy %q is not the assignment's folder", fork)
		}
		for _, want := range []string{
			"Fork docs needs a host session before it can resume " + id, "fetch the npm packages",
			"Project task: " + project, "Fork copy:    " + fork,
			"Write the host results in either file.", "Resume:    coop tasks resume " + id, "Continue:  coop fork docs",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
	}

	code, out, err := runForkLoopAs(t, a, repo, ws, identity, false)
	if err != nil || code != 1 || passes != 1 {
		t.Fatalf("handoff pass = (%d, %v), %d passes\n%s", code, err, passes, out)
	}
	namesBoth(out)

	// Nothing changed: the fork starts no box, and says the same.
	code, out, err = runForkLoopAs(t, a, repo, ws, identity, true)
	if err != nil || code != 1 || passes != 1 {
		t.Fatalf("waiting fork = (%d, %v), %d passes\n%s", code, err, passes, out)
	}
	namesBoth(out)

	// The person edits the project's file alone.
	project, fork := files()
	edit(project, "needs_host: \"fetch the npm packages\"\n", "")
	edit(project, "- [ ] Do the work\n", "- [ ] Do the work\n\n"+evidence+"\n")
	code, out, err = runForkLoopAs(t, a, repo, ws, identity, false)
	if err != nil || code != 0 || passes != 2 || !sawEvidence {
		t.Fatalf("resumed fork = (%d, %v), %d passes, agent saw the evidence = %v\n%s", code, err, passes, sawEvidence, out)
	}
	if !strings.Contains(out, "Fork docs took the project's task.md for "+id) {
		t.Errorf("the resume did not say it copied the project's task.md:\n%s", out)
	}
	if body, _ := os.ReadFile(project); !strings.Contains(string(body), evidence) {
		t.Fatalf("the hand-back dropped the person's edit:\n%s", body)
	}

	// Both files changed, differently: the fork stops before a box starts and changes neither.
	edit(project, evidence, evidence+" Node 22.")
	edit(fork, "- [ ] Do the work", "- [x] Do the work")
	code, out, err = runForkLoopAs(t, a, repo, ws, identity, false)
	if err != nil || code != 1 || passes != 2 {
		t.Fatalf("fork with two edited copies = (%d, %v), %d passes\n%s", code, err, passes, out)
	}
	for _, want := range []string{
		"Fork docs cannot resume " + id + ": task.md changed in the project and in the fork.",
		"Project task: " + project, "Fork copy:    " + fork, "Make the two files the same.", "Continue:  coop fork docs",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	projectBody, _ := os.ReadFile(project)
	forkBody, _ := os.ReadFile(fork)
	if !strings.Contains(string(projectBody), "Node 22.") || !strings.Contains(string(forkBody), "- [x] Do the work") {
		t.Fatalf("the stop changed a file:\nproject:\n%s\nfork:\n%s", projectBody, forkBody)
	}

	// A copy that cannot be read is said so, and the project's file is still named.
	edit(project, "---\n", "---\nneeds_host: \"again\"\n")
	if err := os.RemoveAll(filepath.Dir(fork)); err != nil {
		t.Fatal(err)
	}
	_, out, _ = runForkLoopAs(t, a, repo, ws, identity, false)
	if !strings.Contains(out, "Project task: "+project) || !strings.Contains(out, "Fork copy:    not readable: ") || passes != 2 {
		t.Errorf("fork with a missing copy, %d passes:\n%s", passes, out)
	}
}

// A person edits the project's task.md while the fork's agent changes its copy in the same pass.
// The hand-back kept the project's file and said nothing, so the person learned of the two files
// only when the next run refused to resume. The hand-back now names both, as that refusal does.
func TestForkHandBackNamesBothTaskFilesWhenBothChanged(t *testing.T) {
	const id = "2026-12-14-fork-hand-back-two-edits"
	repo := initRepo(t)
	ignoreTheQueue(t, repo)
	queue := filepath.Join(repo, ".agent", "tasks")
	seedForkDecisionTask(t, repo, id)
	ws, identity := setUpForkForDecision(t, repo, "docs")
	a := forkNetworkPreflightApp(t, repo)

	edit := func(path, old, new string) {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(body), old) {
			t.Fatalf("%s does not hold %q (%v):\n%s", path, old, err, body)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(body), old, new, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	passes := 0
	a.forkLoopRun = func(spec loop.RunSpec) (int, error) {
		passes++
		project, _, err := tasks.ForkTaskFiles(repo, queue, id)
		if err != nil {
			t.Error(err)
		}
		edit(project, "- [ ] Do the work\n", "- [ ] Do the work\n\nUse the cached packages.\n")
		edit(filepath.Join(spec.Repo, spec.Queues[0], tasks.StateInProgress, id, "task.md"), "- [ ] Do the work", "- [x] Do the work")
		return 1, nil // the pass stops without finishing the task
	}
	code, out, err := runForkLoopAs(t, a, repo, ws, identity, false)
	if err != nil || code != 1 || passes != 1 {
		t.Fatalf("pass = (%d, %v), %d passes\n%s", code, err, passes, out)
	}
	project, fork, err := tasks.ForkTaskFiles(repo, queue, id)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"Project task: " + project, "Fork copy:    " + fork, "Make the two files the same."}
	for _, want := range append([]string{"Fork docs handed back " + id + ": task.md changed in the project and in the fork."}, paths...) {
		if !strings.Contains(out, want) {
			t.Errorf("hand-back output lacks %q:\n%s", want, out)
		}
	}
	if body, _ := os.ReadFile(project); !strings.Contains(string(body), "Use the cached packages.") {
		t.Fatalf("the hand-back dropped the person's edit:\n%s", body)
	}
	code, out, err = runForkLoopAs(t, a, repo, ws, identity, false)
	if err != nil || code != 1 || passes != 1 {
		t.Fatalf("resume = (%d, %v), %d passes\n%s", code, err, passes, out)
	}
	for _, want := range append([]string{"Fork docs cannot resume " + id + ": task.md changed in the project and in the fork."}, paths...) {
		if !strings.Contains(out, want) {
			t.Errorf("resume output lacks %q:\n%s", want, out)
		}
	}
}

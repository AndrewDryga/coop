package loop

import (
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A loop in a shallow clone, which no completion could pass, is refused before any agent runs,
// with the reason and the way on (results/forks.md, F1). A repository with full history starts.
func TestLoopRefusesAShallowCloneBeforeAnyAgent(t *testing.T) {
	src, run := gitrepo.New(t)
	run("commit", "-q", "--allow-empty", "-m", "c1")
	run("commit", "-q", "--allow-empty", "-m", "c2")
	if err := RequireHead(src); err != nil {
		t.Fatalf("a full repository was refused: %v", err)
	}
	clone, _ := gitrepo.ShallowClone(t, src, 1)
	head := forkspace.GitOut(clone, "rev-parse", "HEAD")
	for _, fork := range []string{"", "f"} {
		var err error
		notes := captureStderr(t, func() { err = RefuseShallowHistory(clone, head, fork) })
		want := []string{"This checkout is a shallow clone", "No agent ran", "git fetch --unshallow"}
		if fork != "" {
			want = []string{"Fork f was made from a shallow clone", "No agent ran, and the fork was not changed.", "git fetch --unshallow",
				ui.ShellLine(forkspace.PersonGitArgs(clone, "fetch", "--unshallow")), "-c core.hooksPath=/dev/null -c core.fsmonitor= ", "coop fork rm f --force"}
		}
		if err == nil {
			t.Fatalf("fork %q: a shallow clone was not refused", fork)
		}
		for _, text := range want {
			if !strings.Contains(notes, text) {
				t.Errorf("fork %q: refusal lacks %q:\n%s", fork, text, notes)
			}
		}
	}
	if err := RequireHead(clone); err == nil {
		t.Fatal("RequireHead let a shallow clone through")
	}
}

// A fork loop whose fork is still to be made is refused on the checkout it would be made from, and
// the refusal says no fork was made. A fork with no origin, as an isolated one, is not told to
// fetch into itself. Each refusal names the step that removes a fork last, or not at all.
func TestShallowForkRefusalsKeepTheForksWork(t *testing.T) {
	src, run := gitrepo.New(t)
	run("commit", "-q", "--allow-empty", "-m", "c1")
	run("commit", "-q", "--allow-empty", "-m", "c2")
	if err := RefuseShallowSource(src, "f"); err != nil {
		t.Fatalf("a full checkout was refused as a fork's source: %v", err)
	}
	clone, runClone := gitrepo.ShallowClone(t, src, 1)
	var err error
	notes := captureStderr(t, func() { err = RefuseShallowSource(clone, "f") })
	if err == nil {
		t.Fatal("a shallow checkout was not refused as a fork's source")
	}
	for _, text := range []string{"Could not start fork f", "This checkout is a shallow clone", "No fork was made and no agent ran.",
		"Fetch the full history, then start the fork again:", "git fetch --unshallow"} {
		if !strings.Contains(notes, text) {
			t.Errorf("source refusal lacks %q:\n%s", text, notes)
		}
	}
	if strings.Contains(notes, "coop fork rm") {
		t.Errorf("source refusal names a fork to remove, and none was made:\n%s", notes)
	}

	head := forkspace.GitOut(clone, "rev-parse", "HEAD")
	runClone("remote", "remove", "origin")
	notes = captureStderr(t, func() { err = RefuseShallowHistory(clone, head, "f") })
	if err == nil {
		t.Fatal("a shallow fork with no origin was not refused")
	}
	newFork, remove := strings.Index(notes, "Then start a fork with a new name."), strings.Index(notes, "coop fork rm f --force")
	if newFork < 0 || remove < newFork || strings.Contains(notes, "coop fork path") {
		t.Errorf("refusal of a fork with no origin: want a new fork named before the removal, and no fetch into the fork:\n%s", notes)
	}
}

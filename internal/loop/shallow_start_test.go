package loop

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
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
			want = []string{"Fork f was made from a shallow clone", "No agent ran, and the fork was not changed.",
				"Fetch the full history into your checkout, if it is shallow too:", "git fetch --unshallow",
				"Then start a fork with a new name, from your checkout or from a full clone.",
				"Its commits stay in fork f. Copy one to your branch, in your checkout:", "git cherry-pick <commit>", "coop fork rm f --force"}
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

// A shallow fork's refusal never prints a fetch into the fork, whose config its agent writes: run
// as printed, in the checkout, its commands start none of the transport programs planted there.
func TestShallowForkRefusalRunsNoneOfTheForksTransportPrograms(t *testing.T) {
	src, run := gitrepo.New(t)
	run("commit", "-q", "--allow-empty", "-m", "c1")
	run("commit", "-q", "--allow-empty", "-m", "c2")
	checkout, _ := gitrepo.ShallowClone(t, src, 1)
	fork, _ := gitrepo.ShallowClone(t, checkout, 1)
	ran := gitrepo.PlantTransportPrograms(t, fork)
	var err error
	notes := captureStderr(t, func() { err = RefuseShallowHistory(fork, forkspace.GitOut(fork, "rev-parse", "HEAD"), "f") })
	if err == nil {
		t.Fatal("a shallow fork was not refused")
	}
	if strings.Contains(notes, fork) {
		t.Errorf("refusal names a command in the fork:\n%s", notes)
	}
	printed := 0
	for _, line := range strings.Split(notes, "\n") {
		// A line with a <placeholder> is filled in by the person, not run as printed.
		if at := strings.Index(line, " git "); at >= 0 && !strings.Contains(line, "<") {
			printed++
			if out, runErr := gitrepo.RunPrinted(t, checkout, line[at+1:]); runErr != nil {
				t.Errorf("printed %q: %v\n%s", line[at+1:], runErr, out)
			}
		}
	}
	if printed == 0 {
		t.Errorf("refusal printed no git command:\n%s", notes)
	}
	if got := ran(); len(got) != 0 {
		t.Fatalf("the printed way on ran the fork's planted %v:\n%s", got, notes)
	}
	if tasks.ShallowCheckout(checkout) {
		t.Fatal("the printed fetch left the checkout shallow")
	}
	// The plant is real: a fetch in the fork, as Coop used to print it, runs its upload-pack. The
	// other planted programs cannot run over this file:// origin (gitrepo.PlantTransportPrograms).
	oldAdvice := ui.ShellLine(slices.Concat([]string{"git", "-C", fork}, forkspace.GitHardening, []string{"fetch", "--unshallow"}))
	if out, _ := gitrepo.RunPrinted(t, checkout, oldAdvice); !slices.Contains(ran(), "remote.origin.uploadpack") {
		t.Fatalf("a fetch in the fork ran %v, want its planted upload-pack: the checks above prove nothing\n%s", ran(), out)
	}
}

// coop loop run inside a shallow fork's own folder names the project's checkout, by its path, for
// the fetch, and never "this checkout", which there is the fork.
func TestLoopInAShallowForksFolderNamesTheProjectsCheckout(t *testing.T) {
	src, run := gitrepo.New(t)
	run("commit", "-q", "--allow-empty", "-m", "c1")
	run("commit", "-q", "--allow-empty", "-m", "c2")
	shallow, _ := gitrepo.ShallowClone(t, src, 1)
	checkout, err := filepath.EvalSymlinks(shallow) // by its real path, as Coop names a repository
	if err != nil {
		t.Fatal(err)
	}
	ws, err := forkspace.Setup(checkout, "f")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(checkout, "f")
	if err != nil {
		t.Fatal(err)
	}
	_, err = forkspace.EnsureGenerationLocked(checkout, "f") // the record coop fork writes, which binds the folder
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	notes := captureStderr(t, func() { err = RequireHead(ws) })
	if err == nil {
		t.Fatal("a loop in a shallow fork's folder was not refused")
	}
	for _, text := range []string{"Fork f was made from a shallow clone", ui.ShellLine([]string{"git", "-C", checkout, "fetch", "--unshallow"}),
		"Its commits stay in fork f.", ui.ShellLine([]string{"cd", checkout}) + " && coop fork rm f --force"} {
		if !strings.Contains(notes, text) {
			t.Errorf("refusal lacks %q:\n%s", text, notes)
		}
	}
	if strings.Contains(notes, "This checkout is a shallow clone") || strings.Contains(notes, ws) {
		t.Errorf("refusal sends the person to the fork's own folder:\n%s", notes)
	}
}

// A fork loop whose fork is still to be made is refused on the checkout it would be made from, and
// the refusal says no fork was made. Each refusal names the step that removes a fork last, or not
// at all.
func TestShallowForkRefusalsKeepTheForksWork(t *testing.T) {
	src, run := gitrepo.New(t)
	run("commit", "-q", "--allow-empty", "-m", "c1")
	run("commit", "-q", "--allow-empty", "-m", "c2")
	if err := RefuseShallowSource(src, "f"); err != nil {
		t.Fatalf("a full checkout was refused as a fork's source: %v", err)
	}
	clone, _ := gitrepo.ShallowClone(t, src, 1)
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
	notes = captureStderr(t, func() { err = RefuseShallowHistory(clone, head, "f") })
	if err == nil {
		t.Fatal("a shallow fork was not refused")
	}
	newFork, remove := strings.Index(notes, "Then start a fork with a new name"), strings.Index(notes, "coop fork rm f --force")
	if newFork < 0 || remove < newFork || strings.Contains(notes, "coop fork path") {
		t.Errorf("refusal of a shallow fork: want a new fork named before the removal:\n%s", notes)
	}
}

package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// shallowForkLoopApp is a depth-one file URL clone of a project with one task in todo, and an app
// whose fork loop passes are recorded in ran instead of run. unshallow fetches the clone's full
// history, as a person does after the refusal.
func shallowForkLoopApp(t *testing.T) (a *app, repo, taskID string, ran *[]string, unshallow func()) {
	t.Helper()
	src := initRepo(t)
	taskID = seedForkNetworkPreflightTask(t, src)
	commitForkNetworkPreflightFixture(t, src)
	clone, run := gitrepo.ShallowClone(t, src, 1)
	repo, err := filepath.EvalSymlinks(clone)
	if err != nil {
		t.Fatal(err)
	}
	a = forkNetworkPreflightApp(t, repo)
	ran = &[]string{}
	a.forkLoopRun = parkingForkPass(t, ran)
	return a, repo, taskID, ran, func() { run("fetch", "-q", "--unshallow") }
}

// startForkLoop runs coop fork <name> claude --loop and returns its exit, whole output and error.
func startForkLoop(t *testing.T, a *app, name string) (int, string, error) {
	t.Helper()
	var code int
	var runErr error
	var stderr string
	stdout := captureStdout(t, func() {
		stderr = captureStderr(t, func() { code, runErr = a.forkCreate([]string{name, "claude", "--loop"}) })
	})
	return code, stdout + stderr, runErr
}

// A fork loop started in a shallow checkout is refused before the fork is made or a task is taken:
// nothing is announced, nothing is left to clean up, and the same start works once the checkout has
// its full history.
func TestForkLoopInAShallowCheckoutIsRefusedBeforeTheFork(t *testing.T) {
	a, repo, taskID, ran, unshallow := shallowForkLoopApp(t)
	code, output, err := startForkLoop(t, a, "api")
	if code != 1 || err == nil {
		t.Fatalf("fork loop in a shallow checkout = (%d, %v), want a refusal with exit 1\n%s", code, err, output)
	}
	for _, text := range []string{
		"Could not start fork api",
		"This checkout is a shallow clone",
		"No fork was made and no agent ran.",
		"git fetch --unshallow",
	} {
		if !strings.Contains(output, text) {
			t.Errorf("refusal lacks %q:\n%s", text, output)
		}
	}
	for _, text := range []string{"Creating fork", "Started fork", "coop fork rm"} {
		if strings.Contains(output, text) {
			t.Errorf("refusal says %q:\n%s", text, output)
		}
	}
	if !forkspace.WorkspaceGone(repo, "api") {
		t.Error("the refused start made the fork")
	}
	if _, present, readErr := forkspace.ReadGeneration(repo, "api"); readErr != nil || present {
		t.Errorf("the refused start left a fork record: present %v, %v", present, readErr)
	}
	if len(*ran) != 0 {
		t.Errorf("the refused start ran a loop pass on %v", *ran)
	}
	assertForkNetworkTaskUnassigned(t, repo, taskID)

	unshallow()
	code, output, err = startForkLoop(t, a, "api")
	// The recorded pass parks its task on a decision, so the loop ends waiting for an answer.
	if err != nil {
		t.Fatalf("fork loop after git fetch --unshallow = (%d, %v), want it to run\n%s", code, err, output)
	}
	if !slices.Equal(*ran, []string{taskID}) {
		t.Errorf("fork loop after git fetch --unshallow worked %v, want %s once", *ran, taskID)
	}
	if strings.Contains(output, "shallow clone") {
		t.Errorf("a full checkout was still called shallow:\n%s", output)
	}
}

// A fork that was already made from a shallow checkout is refused the same way, before a task is
// taken. The refusal prints no git command for the fork, and names the new fork before the step that
// removes this one. The fork's files stay as they were, and a fork with a new name starts once the
// checkout has the full history.
func TestForkLoopInAnExistingShallowForkIsRefusedAndKeepsItsWork(t *testing.T) {
	a, repo, taskID, ran, unshallow := shallowForkLoopApp(t)
	ws, _ := setUpForkForDecision(t, repo, "api")
	draft := filepath.Join(ws, "draft.txt")
	if err := os.WriteFile(draft, []byte("unsaved work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head := forkspace.GitOut(ws, "rev-parse", "HEAD")
	code, output, err := startForkLoop(t, a, "api")
	if code != 1 || err == nil {
		t.Fatalf("fork loop in a shallow fork = (%d, %v), want a refusal with exit 1\n%s", code, err, output)
	}
	newFork := "Then start a fork with a new name, from your checkout or from a full clone."
	remove := "coop fork rm api --force"
	for _, text := range []string{
		"Could not start the loop",
		"Fork api was made from a shallow clone",
		"No agent ran, and the fork was not changed.",
		"git fetch --unshallow",
		newFork,
		remove,
	} {
		if !strings.Contains(output, text) {
			t.Errorf("refusal lacks %q:\n%s", text, output)
		}
	}
	// A fetch in the fork runs the transport programs its agent's config names, so none is printed.
	if strings.Contains(output, "git -C") {
		t.Errorf("the refusal prints a git command for the fork:\n%s", output)
	}
	if fresh, discard := strings.Index(output, newFork), strings.Index(output, remove); fresh < 0 || discard < fresh {
		t.Errorf("the step that removes the fork comes before the new fork:\n%s", output)
	}
	if strings.Contains(output, "Started fork") {
		t.Errorf("the refused start was announced:\n%s", output)
	}
	if len(*ran) != 0 {
		t.Errorf("the refused start ran a loop pass on %v", *ran)
	}
	assertForkNetworkTaskUnassigned(t, repo, taskID)
	if data, readErr := os.ReadFile(draft); readErr != nil || string(data) != "unsaved work\n" {
		t.Errorf("the fork's uncommitted file = %q, %v; want it untouched", data, readErr)
	}
	if now := forkspace.GitOut(ws, "rev-parse", "HEAD"); now != head {
		t.Errorf("the fork's HEAD moved from %s to %s", head, now)
	}

	// The printed way on: the full history in the checkout, then a fork with a new name.
	unshallow()
	code, output, err = startForkLoop(t, a, "api2")
	if err != nil {
		t.Fatalf("new fork loop after git fetch --unshallow = (%d, %v), want it to run\n%s", code, err, output)
	}
	if !slices.Equal(*ran, []string{taskID}) {
		t.Errorf("new fork loop after git fetch --unshallow worked %v, want %s once", *ran, taskID)
	}
	if data, readErr := os.ReadFile(draft); readErr != nil || string(data) != "unsaved work\n" {
		t.Errorf("the old fork's uncommitted file after the new fork = %q, %v; want it untouched", data, readErr)
	}
}

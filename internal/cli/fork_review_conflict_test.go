package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// setUpReviewedForkBehindMain is two reviewed forks that changed the same line, after the first
// merged: the second, beta, is reviewed and conflicts with main, and no merge of it was tried.
func setUpReviewedForkBehindMain(t *testing.T) conflictingForks {
	t.Helper()
	repo := initRepo(t)
	ignoreTheQueue(t, repo)
	commitOnMain(t, repo, "shared.txt", "base\n")
	f := conflictingForks{repo: repo, first: "2026-12-13-review-conflict-a", second: "2026-12-13-review-conflict-b"}
	seedForkDecisionTask(t, repo, f.first)
	seedForkDecisionTask(t, repo, f.second)
	f.a = forkNetworkPreflightApp(t, repo)
	f.passes = &sharedFilePasses{t: t}
	f.a.forkLoopRun = f.passes.run
	wsA, alpha := setUpForkForDecision(t, repo, "alpha")
	f.ws, f.beta = setUpForkForDecision(t, repo, "beta")
	for _, fork := range []struct {
		ws       string
		identity forkspace.Identity
	}{{wsA, alpha}, {f.ws, f.beta}} {
		if code, out, err := runForkLoopStoppingAfterReview(t, f.a, repo, fork.ws, fork.identity); code != 0 || err != nil {
			t.Fatalf("fork %s loop = (%d, %v)\n%s", fork.identity.Name, code, err, out)
		}
	}
	if code, out, err := mergeForkForTest(t, f.a, "alpha"); code != 0 || err != nil {
		t.Fatalf("merge alpha = (%d, %v)\n%s", code, err, out)
	}
	var ok bool
	var err error
	if f.reviewed, ok, err = tasks.ReadForkCandidate(repo, f.beta); err != nil || !ok {
		t.Fatalf("beta's reviewed candidate = %v, %v", ok, err)
	}
	f.parent = forkspace.GitOut(repo, "rev-parse", "HEAD")
	return f
}

func gatedReviewForTest(t *testing.T, a *app, name string) (int, string, error) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.forkctl().ForkReview([]string{name, "--gate", "--stat"}) })
	return code, out, err
}

// A gated review finds that a reviewed fork conflicts with the branch. Without any merge, the fork's
// loop then rebases the work and sends it to a full review as a new round, and only that round
// merges. Before the review, the same loop had nothing to do and left the fork ready, since no merge
// had rebased it either.
func TestForkReviewGateConflictStartsTheRebaseWithoutARefusedMerge(t *testing.T) {
	f := setUpReviewedForkBehindMain(t)
	repo, a, passes, beta, parent := f.repo, f.a, f.passes, f.beta, f.parent
	if code, out, err := f.loop(t); code != 0 || err != nil || len(passes.rebases) != 0 || len(passes.reviews) != 2 {
		t.Fatalf("loop before any review = (%d, %v) with %d rebase passes and %d reviews\n%s", code, err, len(passes.rebases), len(passes.reviews), out)
	}

	code, out, err := gatedReviewForTest(t, a, "beta")
	if code != 1 || err != nil {
		t.Fatalf("gated review of the conflicting beta = (%d, %v)\n%s", code, err, out)
	}
	for _, want := range []string{"Fork beta conflicts with main", "Project checks did not run.", "Rebase and review: coop fork beta --loop", "coop fork merge beta"} {
		if !strings.Contains(out, want) {
			t.Errorf("the gated review does not say %q:\n%s", want, out)
		}
	}
	if got := forkspace.GitOut(repo, "rev-parse", "HEAD"); got != parent {
		t.Fatalf("the review moved main to %s", got)
	}
	if got := forkspace.GitOut(f.ws, "rev-parse", "HEAD"); got != f.reviewed.Head {
		t.Fatalf("the review moved beta to %s", got)
	}
	if state, words := a.forkctl().ForkState(repo, "beta"); state != "conflict" || words != "conflicts with your branch" {
		t.Fatalf("beta after the review = %q, %q; want the conflict", state, words)
	}

	// The agent rebases, and its box dies before the loop goes on: the rebased branch is not
	// reviewed, so it does not merge.
	passes.attempts = []rebaseAttempt{rebaseThenCrash}
	if code, out, err := f.loop(t); code == 0 || len(passes.reviews) != 2 {
		t.Fatalf("loop whose rebase pass died = (%d, %v) with %d reviews\n%s", code, err, len(passes.reviews), out)
	}
	if len(passes.rebases) != 1 || passes.rebases[0].Onto != parent || passes.rebases[0].Branch != "beta" || passes.rebases[0].ParentBranch != "main" {
		t.Fatalf("rebase pass = %+v; want beta onto main's %s", passes.rebases, parent)
	}
	if request, ok, err := tasks.ReadForkCandidateRebase(repo, beta); err != nil || !ok || request.Onto != parent || request.Cause != tasks.RebaseCauseConflict {
		t.Fatalf("rebase request once the loop started = %+v, %v, %v; want a conflict request on %s", request, ok, err, parent)
	}
	if code, out, err := mergeForkForTest(t, a, "beta"); code == 0 || err == nil || !strings.Contains(err.Error(), "rebased but not reviewed again yet") {
		t.Fatalf("merge of the unreviewed rebase = (%d, %v)\n%s", code, err, out)
	}
	rebased := forkspace.GitOut(f.ws, "rev-parse", "HEAD")

	code, out, err = f.loop(t)
	if code != 0 || err != nil || len(passes.rebases) != 1 || len(passes.reviews) != 3 {
		t.Fatalf("loop on the rebased fork = (%d, %v) after %d rebase passes and %d reviews\n%s", code, err, len(passes.rebases), len(passes.reviews), out)
	}
	if review := passes.reviews[2]; review.Head != rebased || review.RebasedOnto != parent || review.Round != 2 {
		t.Fatalf("review of the rebased fork = %+v; want round 2 of %s, rebased onto %s", review, rebased, parent)
	}
	if candidate, ok, err := tasks.ReadForkCandidate(repo, beta); err != nil || !ok || candidate.Head != rebased || candidate.ID == f.reviewed.ID {
		t.Fatalf("published candidate = %+v, %v, %v; want a new one at %s", candidate, ok, err, rebased)
	}
	if code, out, err := mergeForkForTest(t, a, "beta"); code != 0 || err != nil {
		t.Fatalf("merge of the reviewed rebase = (%d, %v)\n%s", code, err, out)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "shared.txt")); err != nil || string(data) != "alpha\nbeta\n" {
		t.Fatalf("main's shared.txt = %q, %v; want both forks' lines", data, err)
	}
}

// main moves after the review found its conflict. The review rebased onto another commit, so its
// conflict is not known for this one: the loop starts no rebase pass and moves nothing, and the merge
// checks the fork against main as it is now.
func TestForkReviewGateConflictOfAnOlderParentStartsNoRebase(t *testing.T) {
	f := setUpReviewedForkBehindMain(t)
	if code, out, err := gatedReviewForTest(t, f.a, "beta"); code != 1 || err != nil {
		t.Fatalf("gated review of the conflicting beta = (%d, %v)\n%s", code, err, out)
	}
	moved := commitOnMain(t, f.repo, "other.txt", "main moved on\n")
	if state, _ := f.a.forkctl().ForkState(f.repo, "beta"); state != "ready" {
		t.Fatalf("beta after main moved = %q; want ready until something rebases it onto %s", state, moved)
	}
	// No attempt is queued: a rebase pass fails the test.
	if code, out, err := f.loop(t); code != 0 || err != nil || len(f.passes.rebases) != 0 || len(f.passes.reviews) != 2 {
		t.Fatalf("loop after main moved = (%d, %v) with %d rebase passes and %d reviews\n%s", code, err, len(f.passes.rebases), len(f.passes.reviews), out)
	}
	if got := forkspace.GitOut(f.ws, "rev-parse", "HEAD"); got != f.reviewed.Head {
		t.Fatalf("the loop moved beta to %s", got)
	}
	code, out, err := mergeForkForTest(t, f.a, "beta")
	if code == 0 || err == nil || !strings.Contains(err.Error(), "conflict with main") {
		t.Fatalf("merge of the conflicting beta = (%d, %v)\n%s", code, err, out)
	}
	if request, ok, err := tasks.ReadForkCandidateRebase(f.repo, f.beta); err != nil || !ok || request.Onto != moved || request.Cause != tasks.RebaseCauseConflict {
		t.Fatalf("rebase request after the merge = %+v, %v, %v; want the merge's own on %s", request, ok, err, moved)
	}
}

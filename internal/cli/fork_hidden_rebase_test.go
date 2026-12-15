package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// trackNpmrc commits a .npmrc, a file every box hides, so Git in a fork's box cannot rebase.
func trackNpmrc(t *testing.T) func(repo string) {
	return func(repo string) { commitOnMain(t, repo, ".npmrc", "//registry.example/:_authToken=secret\n") }
}

// The fork's box hides a file Git tracks, so the host rebases it, and no agent rebase pass runs.
// It applies cleanly once main gives up its own line, so the loop runs the check pass and reviews
// the rebased round in full, and the merge lands exactly that.
func TestForkWithAHiddenTrackedFileIsRebasedOnTheHost(t *testing.T) {
	f := setUpConflictingForksWith(t, sharedFilePasses{reportChecks: true, reviewWantsRebaseChecks: true}, trackNpmrc(t))
	onto := commitOnMain(t, f.repo, "shared.txt", "base\n")

	code, out, err := f.loop(t)
	if code != 0 || err != nil {
		t.Fatalf("loop = (%d, %v)\n%s", code, err, out)
	}
	if !strings.Contains(out, "so Coop rebased it onto main") {
		t.Errorf("the loop does not say the host rebased the fork:\n%s", out)
	}
	if len(f.passes.rebases) != 0 || len(f.passes.checks) != 1 || f.passes.checks[0].Onto != onto {
		t.Fatalf("passes = %d rebase, checks %+v; want no agent rebase and one check pass onto %s", len(f.passes.rebases), f.passes.checks, onto)
	}
	head := forkspace.GitOut(f.ws, "rev-parse", "HEAD")
	if base := forkspace.GitOut(f.ws, "rev-parse", "HEAD^"); base != onto {
		t.Fatalf("the rebased commit builds on %s; want main's %s", base, onto)
	}
	if len(f.passes.reviews) != 3 {
		t.Fatalf("reviews = %+v; want one review of the rebased round", f.passes.reviews)
	}
	if review := f.passes.reviews[2]; review.Head != head || review.RebasedOnto != onto || review.RebaseVerification != rebaseCheckReport {
		t.Fatalf("review of the host rebase = %+v; want round of %s rebased onto %s with the check pass's report", review, head, onto)
	}
	if code, out, err := mergeForkForTest(t, f.a, "beta"); code != 0 || err != nil {
		t.Fatalf("merge of the reviewed host rebase = (%d, %v)\n%s", code, err, out)
	}
	if data, err := os.ReadFile(filepath.Join(f.repo, "shared.txt")); err != nil || string(data) != "beta\n" {
		t.Fatalf("main's shared.txt = %q, %v; want beta's line", data, err)
	}
}

// A real conflict goes to the person: the host's rebase is aborted, the fork is exactly as it was,
// the request stays open, and the refusal names the conflicting file and the hand rebase.
func TestForkWithAHiddenTrackedFileSendsAConflictToThePerson(t *testing.T) {
	f := setUpConflictingForksWith(t, sharedFilePasses{}, trackNpmrc(t))
	before := forkspace.GitOut(f.ws, "rev-parse", "HEAD")

	code, out, err := f.loop(t)
	if code == 0 || err == nil {
		t.Fatalf("loop over a conflict = (%d, %v)\n%s", code, err, out)
	}
	for _, want := range []string{"conflict with main", "shared.txt", "no agent ran", "the fork is unchanged", strings.Join(forkspace.GitHardening, " ") + " rebase " + f.parent + " beta", "coop fork beta claude --loop"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the conflict refusal does not say %q:\n%v", want, err)
		}
	}
	if len(f.passes.rebases) != 0 || len(f.passes.checks) != 0 || len(f.passes.reviews) != 2 {
		t.Fatalf("%d rebase, %d check passes, %d reviews; want no agent run", len(f.passes.rebases), len(f.passes.checks), len(f.passes.reviews))
	}
	if got := forkspace.GitOut(f.ws, "rev-parse", "HEAD"); got != before || got != f.reviewed.Head {
		t.Fatalf("the fork moved to %s; want its reviewed %s", got, before)
	}
	if forkctl.RebaseInProgress(f.ws) || forkspace.GitOut(f.ws, "status", "--porcelain", "--untracked-files=no") != "" {
		t.Fatal("the aborted host rebase left the fork mid-rebase or changed")
	}
	if request, ok, err := tasks.ReadForkCandidateRebase(f.repo, f.beta); err != nil || !ok || request.Cause != tasks.RebaseCauseConflict {
		t.Fatalf("request after the conflict = %+v, %v, %v; want it open", request, ok, err)
	}

	// The person rebases by hand as told; the next loop checks and reviews it, still with no agent
	// rebase.
	if !rebaseKeepingEveryLine(t, f.ws, f.parent) {
		t.FailNow()
	}
	if code, out, err := f.loop(t); code != 0 || err != nil {
		t.Fatalf("loop after the hand rebase = (%d, %v)\n%s", code, err, out)
	}
	if len(f.passes.rebases) != 0 || len(f.passes.checks) != 1 || len(f.passes.reviews) != 3 {
		t.Fatalf("%d rebase, %d check passes, %d reviews after the hand rebase; want one check and one review", len(f.passes.rebases), len(f.passes.checks), len(f.passes.reviews))
	}
}

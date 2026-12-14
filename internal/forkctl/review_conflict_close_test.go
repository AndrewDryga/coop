package forkctl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// mergeConflictRecorded makes the fork's merge conflict with the parent's feature.txt, which records
// a conflict request for that parent commit, and returns the request.
func mergeConflictRecorded(t *testing.T, c *Control, repo string, identity forkspace.Identity) tasks.ForkCandidateRebase {
	t.Helper()
	commitInParent(t, repo, "feature.txt", "parent\n")
	if landed, err := mergeOneForTest(t, c, repo, "", identity.Name, false); landed || err == nil {
		t.Fatalf("conflicting merge = (%v, %v)", landed, err)
	}
	request, ok, err := tasks.ReadForkCandidateRebase(repo, identity)
	if err != nil || !ok || request.Cause != tasks.RebaseCauseConflict {
		t.Fatalf("rebase request after the conflicting merge = %+v, %v, %v", request, ok, err)
	}
	return request
}

// parentDropsItsEdit commits the removal of the parent's feature.txt, so the fork's commits apply
// to the parent again.
func parentDropsItsEdit(t *testing.T, repo string) string {
	t.Helper()
	git(t, repo, "rm", "-q", "feature.txt")
	git(t, repo, "commit", "-qm", "parent drops feature.txt")
	return forkspace.GitOut(repo, "rev-parse", "HEAD")
}

// A merge recorded a conflict, then the branch changed so the fork's reviewed commits apply. The
// gated review that rebases them cleanly onto the branch's commit closes that conflict, whatever the
// checks then say, so the listing stops saying the fork conflicts before any merge or loop ran.
func TestGatedReviewThatRebasesCleanlyClosesAMergesConflict(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gate     bool
		green    bool
		wantCode int
	}{
		{name: "no checks configured"},
		{name: "checks pass", gate: true, green: true},
		{name: "checks fail", gate: true, wantCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ws, identity, c := reviewedForkForGate(t, "gate-closes")
			name := identity.Name
			mergeConflictRecorded(t, c, repo, identity)
			parentDropsItsEdit(t, repo)
			if got := listedState(t, c, repo, name); got != "conflict" {
				t.Fatalf("state before the review = %q; want conflict, since only a merge knew", got)
			}
			if tc.gate {
				c.cfg.BaseImage, c.cfg.Gate = "gate-image", []string{"make", "check"}
				c.rt = runtime.Runtime{Name: "true"}
				c.gateOK = func(_, _, _ string) bool { return tc.green }
			}
			parentBefore, forkBefore := reviewSourceSnapshot(repo), reviewSourceSnapshot(ws)
			out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
			if err != nil || code != tc.wantCode || strings.Contains(out, "conflicts with") {
				t.Fatalf("ForkReview = (%d, %v), want %d and no conflict\n%s", code, err, tc.wantCode, out)
			}
			assertReviewSourcesUnchanged(t, repo, ws, parentBefore, forkBefore)
			if request, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || ok {
				t.Errorf("rebase request after the clean review = %+v, %v, %v; want none", request, ok, err)
			}
			if got := listedState(t, c, repo, name); got != "ready" {
				t.Errorf("coop fork ls --json state = %q, want ready", got)
			}
			if forkNeedsRebase(repo, name) {
				t.Error("the fork is still sent to its loop for a conflict that is gone")
			}
		})
	}
}

// A clean review closes only the conflict it checked: the reviewed commit on the branch's current
// commit. A request of another cause, a fork with commits its review did not cover, a fork whose box
// is registered, and any other pair of commits keep their request.
func TestGatedReviewThatRebasesCleanlyLeavesOtherRequestsAlone(t *testing.T) {
	for _, cause := range []string{tasks.RebaseCauseChanged, tasks.RebaseCauseSkipped, tasks.RebaseCauseMerges} {
		t.Run("cause "+cause, func(t *testing.T) {
			repo, _, identity, c := reviewedForkForGate(t, "gate-keeps")
			name := identity.Name
			parent := commitInParent(t, repo, "other.txt", "main moved on\n")
			candidate, ok, err := tasks.ReadForkCandidate(repo, identity)
			if err != nil || !ok {
				t.Fatalf("reviewed candidate = %v, %v", ok, err)
			}
			unlock, err := forkspace.LockState(repo, name)
			if err != nil {
				t.Fatal(err)
			}
			err = tasks.RequestForkCandidateRebaseLocked(repo, candidate, parent, "main", cause)
			unlock()
			if err != nil {
				t.Fatal(err)
			}
			before, _, _ := tasks.ReadForkCandidateRebase(repo, identity)
			if out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat"); err != nil || code != 0 {
				t.Fatalf("ForkReview = (%d, %v)\n%s", code, err, out)
			}
			if after, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || after != before {
				t.Fatalf("rebase request after the clean review = %+v, %v, %v; want %+v kept", after, ok, err, before)
			}
		})
	}
	t.Run("commits newer than the review", func(t *testing.T) {
		repo, ws, identity, c := reviewedForkForGate(t, "gate-keeps-ahead")
		before := mergeConflictRecorded(t, c, repo, identity)
		parentDropsItsEdit(t, repo)
		if err := os.WriteFile(filepath.Join(ws, "more.txt"), []byte("more\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, ws, "add", "more.txt")
		git(t, ws, "commit", "-qm", "more work")
		if out, code, err := reviewCommandOutput(t, c, identity.Name, "--gate", "--stat"); err != nil || code != 0 {
			t.Fatalf("ForkReview = (%d, %v)\n%s", code, err, out)
		}
		if after, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || after != before {
			t.Fatalf("rebase request after a review of other commits = %+v, %v, %v; want %+v kept", after, ok, err, before)
		}
	})
	t.Run("a box of the fork is registered", func(t *testing.T) {
		repo, ws, identity, c := reviewedForkForGate(t, "gate-keeps-busy")
		before := mergeConflictRecorded(t, c, repo, identity)
		parentDropsItsEdit(t, repo)
		execution, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{
			Kind: forkspace.ExecutionForkLoop, Role: forkspace.ExecutionRoleSandbox,
			Workspace: ws, Fork: &identity, SourceID: "loop",
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = forkspace.EndExecution(repo, execution) })
		if out, code, err := reviewCommandOutput(t, c, identity.Name, "--gate", "--stat"); err != nil || code != 0 {
			t.Fatalf("ForkReview = (%d, %v)\n%s", code, err, out)
		}
		if after, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || after != before {
			t.Fatalf("rebase request while the fork's loop runs = %+v, %v, %v; want %+v kept", after, ok, err, before)
		}
	})
	t.Run("another fork commit or parent commit", func(t *testing.T) {
		repo, ws, identity, c := reviewedForkForGate(t, "gate-keeps-pair")
		before := mergeConflictRecorded(t, c, repo, identity)
		conflicting := forkspace.GitOut(repo, "rev-parse", "HEAD")
		clean := parentDropsItsEdit(t, repo)
		reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
		// What a review would pass had the parent or the fork moved after its copy was made.
		for _, pair := range [][2]string{{reviewed, conflicting}, {clean, clean}, {conflicting, clean}} {
			if closed, err := tasks.CloseForkCandidateConflictAfterReview(repo, identity, pair[0], pair[1]); err != nil || closed {
				t.Errorf("close for fork %s on parent %s = (%v, %v); want nothing closed", pair[0], pair[1], closed, err)
			}
		}
		// The fork left its reviewed commit after the copy fetched it.
		git(t, ws, "commit", "-q", "--allow-empty", "-m", "more work")
		if closed, err := tasks.CloseForkCandidateConflictAfterReview(repo, identity, reviewed, clean); err != nil || closed {
			t.Errorf("close with the fork off its reviewed commit = (%v, %v); want nothing closed", closed, err)
		}
		if after, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || after != before {
			t.Fatalf("rebase request = %+v, %v, %v; want %+v kept", after, ok, err, before)
		}
		git(t, ws, "reset", "-q", "--hard", reviewed)
		replaced := identity
		replaced.Generation = forkspace.Generation(strings.Repeat("0", len(identity.Generation)))
		if closed, err := tasks.CloseForkCandidateConflictAfterReview(repo, replaced, reviewed, clean); err != nil || closed {
			t.Errorf("close for a fork of another generation = (%v, %v); want nothing closed", closed, err)
		}
		if closed, err := tasks.CloseForkCandidateConflictAfterReview(repo, identity, reviewed, clean); err != nil || !closed {
			t.Fatalf("close for the checked pair = (%v, %v); want it closed", closed, err)
		}
		if _, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || ok {
			t.Errorf("rebase request after the close = %v, %v; want none", ok, err)
		}
	})
}

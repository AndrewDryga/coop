package forkctl

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// reviewedIsolatedForkForGate is an isolated fork whose reviewed candidate adds feature.txt, and a
// control whose review runs in repo.
func reviewedIsolatedForkForGate(t *testing.T, name string) (repo, ws string, identity forkspace.Identity, c *Control) {
	t.Helper()
	repo, ws, _, identity, _ = prepareForkTaskCandidateMode(t, name, true, true, nil)
	if isolated, err := forkspace.IsolatedGeneration(repo, identity); err != nil || !isolated {
		t.Fatalf("the fixture is not an isolated fork (%v, %v), so this proves nothing", isolated, err)
	}
	return repo, ws, identity, &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
}

// An isolated fork's gated review that finds its reviewed commits conflicting with the branch still
// prints the review, with the fork's own commit, files and lines, records the conflict so the
// listing stops saying "ready to merge", and names only the two ways on an isolated fork has: no
// loop rebases one. It changes neither the checkout nor the fork.
func TestIsolatedGatedReviewConflictShowsInTheListingAndNamesNoLoop(t *testing.T) {
	repo, ws, identity, c := reviewedIsolatedForkForGate(t, "iso-gate-conflict")
	name := identity.Name
	status := func() forkStatus {
		t.Helper()
		return c.gatherForkStatus(repo, name, tasks.ReadProjectSnapshot(repo, nil))
	}
	reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
	parent := commitInParent(t, repo, "feature.txt", "parent\n")
	if s := status(); s.stateCell() != "ready" {
		t.Fatalf("state before any review or merge = %q; want ready, since nothing rebased it yet", s.stateCell())
	}
	parentBefore, forkBefore := reviewSourceSnapshot(repo), reviewSourceSnapshot(ws)

	out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
	if err != nil || code != 1 {
		t.Fatalf("ForkReview = (%d, %v), want (1, nil)\n%s", code, err, out)
	}
	for _, want := range []string{
		"✗ Fork " + name + " conflicts with main", "Its commits conflict in feature.txt. Project checks did not run.",
		"Change main until the fork's commits apply, then merge:", "coop fork merge " + name,
		"Or discard its work and start a new isolated fork from main:", "coop fork rm " + name + " --force",
		// The fork's own counts and commit, against where its published work ends.
		"  1 commit · 1 file · +1 −0\n", "Files\n  code:\n    A  feature.txt  +1 -0\n", "  " + reviewed[:7] + " implement canonical task",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the conflict does not say %q:\n%s", want, out)
		}
	}
	for _, wrong := range []string{"--loop", "coop fork open", "Rebase and review"} {
		if strings.Contains(out, wrong) {
			t.Errorf("the conflict of an isolated fork names %q, which does not work for one:\n%s", wrong, out)
		}
	}
	assertReviewSourcesUnchanged(t, repo, ws, parentBefore, forkBefore)

	request, ok, err := tasks.ReadForkCandidateRebase(repo, identity)
	if err != nil || !ok || request.Onto != parent || request.Branch != "main" || request.Cause != tasks.RebaseCauseIsolatedConflict {
		t.Fatalf("record after the review = %+v, %v, %v; want an isolated conflict on main's %s", request, ok, err, parent)
	}
	if s := status(); s.stateCell() != "conflict" || !strings.Contains(s.driftLine(), "start a new isolated fork") || strings.Contains(s.driftLine(), "--loop") {
		t.Fatalf("fork after the review: state %q, %q", s.stateCell(), s.driftLine())
	}
	if got := listedState(t, c, repo, name); got != "conflict" {
		t.Fatalf("coop fork ls --json state = %q, want conflict", got)
	}

	// The same review as JSON says the same, and leaves the record as it is.
	jsonOut, code, err := reviewCommandOutput(t, c, name, "--gate", "--json")
	var doc struct {
		Isolated   bool
		Commits    []struct{ ID string }
		Insertions int
		Files      []struct{ Status, Path string }
		Checks     struct{ State string }
		Diff       string
	}
	if err != nil || code != 1 || json.Unmarshal([]byte(jsonOut), &doc) != nil {
		t.Fatalf("ForkReview --gate --json = (%d, %v)\n%s", code, err, jsonOut)
	}
	if !doc.Isolated || doc.Checks.State != "conflict" || len(doc.Commits) != 1 || doc.Commits[0].ID != reviewed || doc.Insertions != 1 ||
		len(doc.Files) != 1 || doc.Files[0].Path != "feature.txt" || doc.Files[0].Status != "A" || !strings.Contains(doc.Diff, "+landed") {
		t.Errorf("ForkReview --gate --json of the conflict = %+v", doc)
	}
	if again, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || again != request {
		t.Fatalf("record after a second review = %+v, %v, %v; want %+v", again, ok, err, request)
	}
	recordPath := filepath.Join(forkspace.StateDir(repo), name+"."+string(identity.Generation)+".candidate-rebase.json")
	before, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat"); err != nil || code != 1 {
		t.Fatalf("third ForkReview = (%d, %v)", code, err)
	}
	if after, err := os.ReadFile(recordPath); err != nil || string(after) != string(before) {
		t.Errorf("a review of the same commits rewrote the record (%v):\n%s\n%s", err, before, after)
	}
}

// A review without --gate rebases the same private copy, so its conflict is recorded as a refused
// merge records it, and it prints what the gated review prints: the fork's own commit and counts and
// the two ways on, in text and as JSON with checks.state "conflict". It writes nothing else: no round
// and no cause a loop would rebase for. Only --open keeps the refusal: an editor gets the files as
// they will merge, and a conflict has none. A fork with commits newer than its review has those to
// review first, and gets no record.
func TestIsolatedReviewConflictWithoutGateAndUnreviewedWork(t *testing.T) {
	t.Run("without --gate", func(t *testing.T) {
		repo, ws, identity, c := reviewedIsolatedForkForGate(t, "iso-plain-conflict")
		name := identity.Name
		reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
		roundBefore, _, err := tasks.ReadForkReviewedRound(repo, identity)
		if err != nil {
			t.Fatal(err)
		}
		commitInParent(t, repo, "feature.txt", "parent\n")
		stateBefore := stateDirFiles(t, repo)
		parentBefore, forkBefore := reviewSourceSnapshot(repo), reviewSourceSnapshot(ws)

		out, code, err := reviewCommandOutput(t, c, name, "--stat")
		if err != nil || code != 1 {
			t.Fatalf("ForkReview --stat = (%d, %v), want (1, nil)\n%s", code, err, out)
		}
		for _, want := range []string{
			"✗ Fork " + name + " conflicts with main", "Its commits conflict in feature.txt. Project checks did not run.",
			"coop fork merge " + name, "coop fork rm " + name + " --force",
			"  1 commit · 1 file · +1 −0\n", "Files\n  code:\n    A  feature.txt  +1 -0\n", "  " + reviewed[:7] + " implement canonical task",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("the plain review of the conflict does not say %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "--loop") {
			t.Errorf("the conflict of an isolated fork names its loop:\n%s", out)
		}

		jsonOut, code, err := reviewCommandOutput(t, c, name, "--stat", "--json")
		var doc struct {
			Isolated   bool
			Commits    []struct{ ID string }
			Insertions int
			Files      []struct{ Status, Path string }
			Checks     struct{ State string }
			Diff       *string
		}
		if err != nil || code != 1 || json.Unmarshal([]byte(jsonOut), &doc) != nil {
			t.Fatalf("ForkReview --stat --json = (%d, %v)\n%s", code, err, jsonOut)
		}
		if !doc.Isolated || doc.Checks.State != "conflict" || len(doc.Commits) != 1 || doc.Commits[0].ID != reviewed || doc.Insertions != 1 ||
			len(doc.Files) != 1 || doc.Files[0].Path != "feature.txt" || doc.Files[0].Status != "A" || doc.Diff != nil {
			t.Errorf("ForkReview --stat --json of the conflict = %+v\n%s", doc, jsonOut)
		}

		_, code, err = reviewCommandOutput(t, c, name, "--open")
		var conflict *isolatedConflictError
		if code != 1 || !errors.As(err, &conflict) || strings.Contains(err.Error(), "--loop") || !strings.Contains(err.Error(), "coop fork merge "+name) {
			t.Fatalf("ForkReview --open = (%d, %v), want the isolated conflict refusal", code, err)
		}

		assertReviewSourcesUnchanged(t, repo, ws, parentBefore, forkBefore)
		if request, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || request.Cause != tasks.RebaseCauseIsolatedConflict {
			t.Fatalf("record after the review = %+v, %v, %v", request, ok, err)
		}
		if got := listedState(t, c, repo, name); got != "conflict" {
			t.Fatalf("coop fork ls --json state = %q, want conflict", got)
		}
		if round, _, err := tasks.ReadForkReviewedRound(repo, identity); err != nil || round.Round != roundBefore.Round || round.Head != roundBefore.Head {
			t.Errorf("reviewed round after the plain reviews = %+v, %v; want %+v", round, err, roundBefore)
		}
		recordName := name + "." + string(identity.Generation) + ".candidate-rebase.json"
		if after := stateDirFiles(t, repo); !slices.Equal(after, sortedWith(stateBefore, recordName)) && !slices.Equal(after, stateBefore) {
			t.Errorf("state files after the plain reviews = %v; want %v and the conflict record only", after, stateBefore)
		}
	})
	t.Run("commits newer than the review", func(t *testing.T) {
		repo, ws, identity, c := reviewedIsolatedForkForGate(t, "iso-gate-ahead")
		name := identity.Name
		commitInParent(t, repo, "feature.txt", "parent\n")
		isolatedTestCommit(t, ws, "more.txt", "more\n")
		out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
		if err != nil || code != 1 || !strings.Contains(out, "conflicts with main") || !strings.Contains(out, "  2 commits · 2 files · +2 −0\n") {
			t.Fatalf("ForkReview = (%d, %v)\n%s", code, err, out)
		}
		if _, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || ok {
			t.Fatalf("record for unreviewed commits = %v, %v; want none", ok, err)
		}
	})
}

// A merge recorded an isolated fork's conflict, then the branch changed so its reviewed commits
// apply. The gated review that rebases them cleanly closes that record, so the fork's loop stops
// refusing for a conflict that is gone. A record that the change would land changed stays: a clean
// rebase shows nothing about it.
func TestIsolatedGatedReviewThatRebasesCleanlyClosesAMergesConflict(t *testing.T) {
	repo, ws, identity, c := reviewedIsolatedForkForGate(t, "iso-gate-closes")
	name := identity.Name
	commitInParent(t, repo, "feature.txt", "parent\n")
	if landed, err := mergeOneForTest(t, c, repo, "", name, false); landed || err == nil {
		t.Fatalf("conflicting merge = (%v, %v)", landed, err)
	}
	if request, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || request.Cause != tasks.RebaseCauseIsolatedConflict {
		t.Fatalf("record after the conflicting merge = %+v, %v, %v", request, ok, err)
	}
	parentDropsItsEdit(t, repo)
	if err := RefuseDivergedFork(repo, identity); err == nil || !strings.Contains(err.Error(), "conflicted with main at its last merge") {
		t.Fatalf("loop start before the review = %v; want the refusal for the recorded conflict", err)
	}
	parentBefore, forkBefore := reviewSourceSnapshot(repo), reviewSourceSnapshot(ws)
	out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
	if err != nil || code != 0 || strings.Contains(out, "conflicts with") || !strings.Contains(out, "  1 commit · 1 file · +1 −0\n") {
		t.Fatalf("ForkReview = (%d, %v), want 0, no conflict and the fork's counts\n%s", code, err, out)
	}
	assertReviewSourcesUnchanged(t, repo, ws, parentBefore, forkBefore)
	if request, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || ok {
		t.Errorf("record after the clean review = %+v, %v, %v; want none", request, ok, err)
	}
	if got := listedState(t, c, repo, name); got != "ready" {
		t.Errorf("coop fork ls --json state = %q, want ready", got)
	}
	if err := RefuseDivergedFork(repo, identity); err != nil {
		t.Errorf("loop start after the clean review is still refused: %v", err)
	}

	reviewed, ok, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil || !ok {
		t.Fatalf("reviewed candidate = %v, %v", ok, err)
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	err = tasks.RequestForkCandidateRebaseLocked(repo, reviewed, forkspace.GitOut(repo, "rev-parse", "HEAD"), "main", tasks.RebaseCauseIsolatedChanged)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat"); err != nil || code != 0 {
		t.Fatalf("ForkReview with a changed-land record = (%d, %v)", code, err)
	}
	if request, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || request.Cause != tasks.RebaseCauseIsolatedChanged {
		t.Errorf("changed-land record after a clean review = %+v, %v, %v; want it kept", request, ok, err)
	}
}

// An isolated fork's clean review lists the fork's own commit ids, as its reviewed commit is the
// fork's own: the private copy's rebased commits have ids that exist nowhere once it is gone.
func TestIsolatedReviewListsTheForksOwnCommitIDs(t *testing.T) {
	repo, ws, identity, c := reviewedIsolatedForkForGate(t, "iso-own-ids")
	name := identity.Name
	reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
	commitInParent(t, repo, "other.txt", "parent\n") // the rebase now gives the fork's commit a new id

	jsonOut, code, err := reviewCommandOutput(t, c, name, "--stat", "--json")
	var doc struct {
		Commits []struct{ ID string }
		Checks  struct{ State string }
	}
	if err != nil || code != 0 || json.Unmarshal([]byte(jsonOut), &doc) != nil {
		t.Fatalf("ForkReview --stat --json = (%d, %v)\n%s", code, err, jsonOut)
	}
	if len(doc.Commits) != 1 || doc.Commits[0].ID != reviewed || doc.Checks.State != "not_run" {
		t.Errorf("ForkReview --stat --json commits = %+v, checks %q; want only the fork's own %s", doc.Commits, doc.Checks.State, reviewed)
	}
	out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
	if err != nil || code != 0 || !strings.Contains(out, "Commits\n  "+reviewed[:7]+" implement canonical task") {
		t.Errorf("ForkReview --gate --stat = (%d, %v), want the fork's own %s under Commits\n%s", code, err, reviewed[:7], out)
	}
}

// stateDirFiles names the files in the project's fork state folder, sorted.
func stateDirFiles(t *testing.T, repo string) []string {
	t.Helper()
	entries, err := os.ReadDir(forkspace.StateDir(repo))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func sortedWith(names []string, name string) []string {
	return slices.Sorted(slices.Values(append(slices.Clone(names), name)))
}

// An isolated fork's gated review that conflicts is its last check run too, with the checks not run.
func TestIsolatedGatedReviewConflictIsTheLastCheckRun(t *testing.T) {
	repo, ws, identity, c := reviewedIsolatedForkForGate(t, "iso-gate-last-run")
	c.cfg.Gate = []string{"make", "check"}
	reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
	parent := commitInParent(t, repo, "feature.txt", "parent\n")
	if out, code, err := reviewCommandOutput(t, c, identity.Name, "--gate", "--stat"); err != nil || code != 1 {
		t.Fatalf("ForkReview = (%d, %v)\n%s", code, err, out)
	}
	record, err := readLastChecks(repo, identity.Name)
	if err != nil || record == nil || record.State != "conflict" || record.Commit != reviewed || record.Base != parent ||
		len(record.List) != 1 || record.List[0].State != "not_run" {
		t.Fatalf("last check run = %+v, %v; want conflict of %s on %s with make check not run", record, err, reviewed, parent)
	}
}

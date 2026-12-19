package forkctl

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// reviewedForkForGate is a fork whose reviewed candidate changes feature.txt, and a control whose
// gated review runs in repo.
func reviewedForkForGate(t *testing.T, name string) (repo, ws string, identity forkspace.Identity, c *Control) {
	t.Helper()
	repo, ws, _, identity, _ = prepareForkTaskCandidate(t, name)
	t.Setenv("TMPDIR", t.TempDir())
	return repo, ws, identity, &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
}

// commitInParent commits content to file on the parent's branch and returns the new commit.
func commitInParent(t *testing.T, repo, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", file)
	git(t, repo, "commit", "-qm", "parent edits "+file)
	return forkspace.GitOut(repo, "rev-parse", "HEAD")
}

func listedState(t *testing.T, c *Control, repo, name string) string {
	t.Helper()
	statuses, err := c.ForkStatuses(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := json.Marshal(statuses)
	var doc struct {
		Workspaces []struct {
			Name   string
			Status *struct{ State string }
		}
	}
	if err := json.Unmarshal(listed, &doc); err != nil {
		t.Fatalf("coop fork ls --json: %v\n%s", err, listed)
	}
	for _, workspace := range doc.Workspaces {
		if workspace.Name == name && workspace.Status != nil {
			return workspace.Status.State
		}
	}
	t.Fatalf("coop fork ls --json does not list %s:\n%s", name, listed)
	return ""
}

// A gated review that finds a reviewed fork conflicting with the branch is the first to know: the
// listing, in words and in --json, then says the fork conflicts instead of "ready to merge", and the
// review names the fork's loop, which rebases and reviews it, with no refused merge in between. The
// review still changes neither the checkout nor the fork.
func TestGatedReviewConflictStopsTheListingSayingReady(t *testing.T) {
	repo, ws, identity, c := reviewedForkForGate(t, "gate-conflict")
	name := identity.Name
	status := func() forkStatus {
		t.Helper()
		return c.gatherForkStatus(repo, name, tasks.ReadProjectSnapshot(repo, nil))
	}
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
		"Rebase and review: coop fork " + name + " --loop", "Then merge it:", "coop fork merge " + name,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the conflict does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "coop fork open") {
		t.Errorf("the conflict of a reviewed fork names the editor instead of its loop:\n%s", out)
	}
	assertReviewSourcesUnchanged(t, repo, ws, parentBefore, forkBefore)

	request, ok, err := tasks.ReadForkCandidateRebase(repo, identity)
	if err != nil || !ok || request.Onto != parent || request.Branch != "main" || request.Cause != tasks.RebaseCauseReviewConflict {
		t.Fatalf("rebase request after the review = %+v, %v, %v; want a review conflict on main's %s", request, ok, err, parent)
	}
	if s := status(); s.stateCell() != "conflict" || stateWords(s.stateCell(), "") != "conflicts with your branch" ||
		s.driftLine() != "Conflicts with main; rebase and review: coop fork "+name+" --loop" || s.tasksLine() != "1 reviewed" {
		t.Fatalf("fork after the review: state %q, %q, tasks %q", s.stateCell(), s.driftLine(), s.tasksLine())
	}
	if got := listedState(t, c, repo, name); got != "conflict" {
		t.Fatalf("coop fork ls --json state = %q, want conflict", got)
	}
	if err := RefuseDivergedFork(repo, identity); err != nil {
		t.Fatalf("a loop start on the conflicting fork is refused: %v", err)
	}

	// The same review as JSON says the same, and leaves the request as it is.
	jsonOut, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat", "--json")
	var doc struct {
		Checks struct {
			State         string
			ConflictFiles []string `json:"conflict_files"`
		}
	}
	if err != nil || code != 1 || json.Unmarshal([]byte(jsonOut), &doc) != nil || doc.Checks.State != "conflict" ||
		!slices.Equal(doc.Checks.ConflictFiles, []string{"feature.txt"}) {
		t.Fatalf("ForkReview --json = (%d, %v), checks %+v\n%s", code, err, doc.Checks, jsonOut)
	}
	if again, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || again != request {
		t.Fatalf("rebase request after a second review = %+v, %v, %v; want %+v", again, ok, err, request)
	}
}

// A review's conflict is known only for the commits it rebased. Once the branch or the fork moves, or
// the fork is another one of the same name, it reads as no request at all: the listing goes back to
// what it says without one, and nothing may build on the commit the request names.
func TestGatedReviewConflictHoldsOnlyForTheCommitsItRebased(t *testing.T) {
	repo, ws, identity, c := reviewedForkForGate(t, "gate-stale")
	name := identity.Name
	state := func() string {
		t.Helper()
		return c.gatherForkStatus(repo, name, tasks.ReadProjectSnapshot(repo, nil)).stateCell()
	}
	requested := func() bool {
		t.Helper()
		_, ok, err := tasks.ReadForkCandidateRebase(repo, identity)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	parent := commitInParent(t, repo, "feature.txt", "parent\n")
	reviewed := forkspace.GitOut(ws, "rev-parse", "HEAD")
	if out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat"); err != nil || code != 1 || !requested() || state() != "conflict" {
		t.Fatalf("ForkReview = (%d, %v), requested %v, state %q\n%s", code, err, requested(), state(), out)
	}

	// The parent moves: the request is for another parent commit.
	commitInParent(t, repo, "other.txt", "main moved on\n")
	if requested() || state() != "ready" {
		t.Errorf("after the parent moved: requested %v, state %q; want none and ready", requested(), state())
	}
	if forkNeedsRebase(repo, name) {
		t.Error("a review conflict of an older parent commit still sends the person to the loop")
	}
	git(t, repo, "reset", "-q", "--hard", parent)
	if !requested() || state() != "conflict" {
		t.Errorf("back on the commit it rebased onto: requested %v, state %q; want the conflict", requested(), state())
	}

	// The parent checks out another branch at another commit: a merge would meet that one.
	git(t, repo, "checkout", "-q", "-b", "elsewhere", "HEAD~1")
	if requested() {
		t.Error("a review conflict holds for a checkout that is not on the commit it rebased onto")
	}
	git(t, repo, "checkout", "-q", "main")
	git(t, repo, "branch", "-q", "-D", "elsewhere")

	// The fork moves: the request is for another fork commit, and its new commit is one to review.
	if err := os.WriteFile(filepath.Join(ws, "more.txt"), []byte("more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "more.txt")
	git(t, ws, "commit", "-qm", "more work")
	if requested() || state() != "changed" {
		t.Errorf("after the fork moved: requested %v, state %q; want none and changed", requested(), state())
	}
	// A commit placed on the parent commit by hand is no rebase Coop asked for: without a merge's or a
	// loop's request, the review's stale one lets nothing build there.
	git(t, ws, "fetch", "-q", repo, "main")
	git(t, ws, "reset", "-q", "--hard", parent)
	if err := os.WriteFile(filepath.Join(ws, "feature.txt"), []byte("resolved by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "commit", "-qam", "implement canonical task\n\nCoop-Task: canonical-task")
	byHand := forkspace.GitOut(ws, "rev-parse", "HEAD")
	if _, err := tasks.SupersedeStaleForkCandidate(repo, identity, byHand); err == nil {
		t.Error("a commit put on the parent by hand starts a review round on a review's stale conflict")
	}
	if landed, err := mergeOneForTest(t, c, repo, "", name, false); landed || err == nil {
		t.Errorf("merge of a hand-made rebase = (%v, %v); want a refusal", landed, err)
	}
	git(t, ws, "reset", "-q", "--hard", reviewed)
	if !requested() || state() != "conflict" {
		t.Errorf("back on the reviewed commit: requested %v, state %q; want the conflict", requested(), state())
	}

	// Another fork of the same name is another generation: it has no request.
	replaced := identity
	replaced.Generation = forkspace.Generation(strings.Repeat("0", len(identity.Generation)))
	if _, ok, err := tasks.ReadForkCandidateRebase(repo, replaced); err != nil || ok {
		t.Errorf("a replaced fork reads the old fork's request: %v, %v", ok, err)
	}
	if recorded, err := tasks.RecordForkReviewConflict(repo, replaced, reviewed, parent, "main"); err != nil || recorded {
		t.Errorf("a review conflict was recorded for a fork with no reviewed work: %v, %v", recorded, err)
	}
}

// Only a conflict is recorded. A reviewed fork that rebases cleanly stays ready whatever its checks
// say, and each outcome reads differently: passed, failed, and no checks configured.
func TestGatedReviewWithoutAConflictRecordsNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gate     []string
		green    bool
		wantCode int
		want     string
		checks   string
	}{
		{name: "checks pass", gate: []string{"make", "check"}, green: true, wantCode: 0, want: "✓ Project checks passed", checks: "passed"},
		{name: "checks fail", gate: []string{"make", "check"}, green: false, wantCode: 1, want: "✗ Project checks failed for fork", checks: "failed"},
		{name: "no checks configured", wantCode: 0, want: "⚠ No project checks are configured", checks: "not_configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, ws, identity, c := reviewedForkForGate(t, "gate-clean")
			name := identity.Name
			commitInParent(t, repo, "other.txt", "main moved on\n")
			if len(tc.gate) > 0 {
				c.cfg.BaseImage, c.cfg.Gate = "gate-image", tc.gate
				c.rt = runtime.Runtime{Name: "true"}
				c.gateOK = func(_, _, _ string) bool { return tc.green }
			}
			parentBefore, forkBefore := reviewSourceSnapshot(repo), reviewSourceSnapshot(ws)
			out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
			if err != nil || code != tc.wantCode || !strings.Contains(out, tc.want) {
				t.Fatalf("ForkReview = (%d, %v), want %d and %q\n%s", code, err, tc.wantCode, tc.want, out)
			}
			if strings.Contains(out, "conflicts with") || strings.Contains(out, "Rebase and review:") {
				t.Errorf("a fork that rebases cleanly is sent to a rebase:\n%s", out)
			}
			assertReviewSourcesUnchanged(t, repo, ws, parentBefore, forkBefore)
			if request, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || ok {
				t.Errorf("rebase request = %+v, %v, %v; want none", request, ok, err)
			}
			if _, err := os.Stat(filepath.Join(forkspace.StateDir(repo), name+"."+string(identity.Generation)+".candidate-rebase.json")); !os.IsNotExist(err) {
				t.Errorf("a rebase request file exists after a review without a conflict: %v", err)
			}
			if got := listedState(t, c, repo, name); got != "ready" {
				t.Errorf("coop fork ls --json state = %q, want ready", got)
			}
			jsonOut, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat", "--json")
			var doc struct{ Checks struct{ State string } }
			if err != nil || code != tc.wantCode || json.Unmarshal([]byte(jsonOut), &doc) != nil || doc.Checks.State != tc.checks {
				t.Errorf("ForkReview --json = (%d, %v), checks %q, want %q", code, err, doc.Checks.State, tc.checks)
			}
		})
	}
}

// A review never replaces what a merge or a loop recorded, and records nothing for work no review
// passed: a fork with commits newer than its review has those to review first.
func TestGatedReviewConflictLeavesOtherRequestsAndUnreviewedWorkAlone(t *testing.T) {
	t.Run("a merge's request stays", func(t *testing.T) {
		repo, _, identity, c := reviewedForkForGate(t, "gate-after-merge")
		name := identity.Name
		commitInParent(t, repo, "feature.txt", "parent\n")
		if landed, err := mergeOneForTest(t, c, repo, "", name, false); landed || err == nil {
			t.Fatalf("conflicting merge = (%v, %v)", landed, err)
		}
		before, _, _ := tasks.ReadForkCandidateRebase(repo, identity)
		out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
		if err != nil || code != 1 || !strings.Contains(out, "Rebase and review: coop fork "+name+" --loop") {
			t.Fatalf("ForkReview = (%d, %v)\n%s", code, err, out)
		}
		if after, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || !ok || after != before || after.Cause != tasks.RebaseCauseConflict {
			t.Fatalf("rebase request after the review = %+v, %v, %v; want the merge's %+v", after, ok, err, before)
		}
	})
	t.Run("commits newer than the review", func(t *testing.T) {
		repo, ws, identity, c := reviewedForkForGate(t, "gate-ahead")
		name := identity.Name
		commitInParent(t, repo, "feature.txt", "parent\n")
		if err := os.WriteFile(filepath.Join(ws, "more.txt"), []byte("more\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, ws, "add", "more.txt")
		git(t, ws, "commit", "-qm", "more work")
		out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat")
		if err != nil || code != 1 || !strings.Contains(out, "conflicts with main") || !strings.Contains(out, "Open the fork: coop fork open "+name) ||
			strings.Contains(out, "Rebase and review:") {
			t.Fatalf("ForkReview = (%d, %v)\n%s", code, err, out)
		}
		if _, ok, err := tasks.ReadForkCandidateRebase(repo, identity); err != nil || ok {
			t.Fatalf("rebase request for unreviewed commits = %v, %v; want none", ok, err)
		}
	})
}

// A gated review that conflicts is the fork's last check run: coop status --json and coop fork ls
// stop showing the run before it, on another base, and say the checks did not run. A later run that
// rebases replaces it.
func TestGatedReviewConflictIsTheLastCheckRun(t *testing.T) {
	repo, ws, identity, c := reviewedForkForGate(t, "gate-last-run")
	name := identity.Name
	c.cfg.BaseImage, c.cfg.Gate = "gate-image", []string{"make", "check"}
	c.rt = runtime.Runtime{Name: "true"}
	checkCode := 1
	c.checkExit = func(string, gateCheck, io.Writer) (int, error) { return checkCode, nil }
	last := func() *lastChecks {
		t.Helper()
		record, err := readLastChecks(repo, name)
		if err != nil || record == nil {
			t.Fatalf("last check run = %+v, %v", record, err)
		}
		return record
	}
	before := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat"); err != nil || code != 1 || last().State != "failed" {
		t.Fatalf("failing review = (%d, %v), last %+v\n%s", code, err, last(), out)
	}

	parent := commitInParent(t, repo, "feature.txt", "parent\n")
	if out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat"); err != nil || code != 1 || !strings.Contains(out, "conflicts with main") {
		t.Fatalf("conflicting review = (%d, %v)\n%s", code, err, out)
	}
	record := last()
	tip := forkspace.GitOut(ws, "rev-parse", "HEAD")
	if record.State != "conflict" || record.Kind != "review" || record.Commit != tip || record.Base != parent || !slices.Equal(record.ConflictFiles, []string{"feature.txt"}) ||
		len(record.List) != 1 || record.List[0].Command != "make check" || record.List[0].State != "not_run" || record.List[0].ExitCode != nil {
		t.Fatalf("last check run after a conflict = %+v, want conflict of %s on %s with make check not run", record, tip, parent)
	}

	git(t, repo, "reset", "-q", "--hard", before)
	checkCode = 0
	if out, code, err := reviewCommandOutput(t, c, name, "--gate", "--stat"); err != nil || code != 0 {
		t.Fatalf("passing review = (%d, %v)\n%s", code, err, out)
	}
	if record := last(); record.State != "passed" || record.Base != before || record.List[0].State != "passed" {
		t.Fatalf("last check run after a passing review = %+v", record)
	}
}

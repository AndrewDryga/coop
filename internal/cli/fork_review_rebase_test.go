package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

const workerNote = "Put my name on the line of shared.txt, with no conflict."

func reviewForkForTest(t *testing.T, a *app, args ...string) (int, string, error) {
	t.Helper()
	var code int
	var err error
	var stdout string
	captureStderr(t, func() {
		stdout = captureStdout(t, func() { code, err = a.forkctl().ForkReview(args) })
	})
	return code, stdout, err
}

// reviewedJSON is the part of coop fork review --json that says what was reviewed.
type reviewedJSON struct {
	Notes []struct {
		Notes           string
		BeforeRebase    bool   `json:"before_rebase"`
		WrittenForRound uint64 `json:"written_for_round"`
	}
	Reviewed *struct {
		Round      uint64
		Commit     string
		ForkCommit string `json:"unreviewed_fork_commit"`
		Rebase     *struct {
			Round     uint64
			Commit    string
			FromRound uint64 `json:"from_round"`
			Onto      string
			Branch    string
			Checks    string `json:"reported_checks"`
		}
	}
	Checks struct{ State string }
}

func reviewJSONForTest(t *testing.T, a *app, args ...string) reviewedJSON {
	t.Helper()
	code, out, err := reviewForkForTest(t, a, append(args, "--json")...)
	var doc reviewedJSON
	if err != nil || code != 0 || json.Unmarshal([]byte(out), &doc) != nil {
		t.Fatalf("coop fork review %v --json = (%d, %v)\n%s", args, code, err, out)
	}
	return doc
}

// betaLog is the log.md of beta's one reviewed task, in the fork's copy of the queue.
func betaLog(t *testing.T, repo string) string {
	t.Helper()
	reviewed, err := tasks.ForkReviewedTasks(repo, "beta")
	if err != nil || len(reviewed) != 1 {
		t.Fatalf("beta's reviewed tasks = %+v, %v; want one", reviewed, err)
	}
	log, err := os.ReadFile(filepath.Join(reviewed[0].Item.Dir, "log.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(log)
}

// A worker's notes say what it did for its task. After a conflict the reviewed commit is a rebase of
// that work, which the notes know nothing of: they said "no conflict" beside a commit that resolved
// one. The review names the commit and round that passed, says the round is a rebase and what the
// rebase pass reported checking, and marks the notes as written for the round before it. Before the
// rebased commit is reviewed it says that commit is not reviewed. The notes themselves never change.
func TestForkReviewTellsTheWorkersNotesFromTheRebasedRound(t *testing.T) {
	f := setUpConflictingForksWith(t, sharedFilePasses{note: workerNote, reportChecks: true})
	repo, a := f.repo, f.a
	log := betaLog(t, repo)
	short := func(id string) string { return id[:7] }
	const rebaseLabel = "before the rebase"

	// The merge conflicted and nothing is rebased yet: round one is the reviewed commit.
	code, out, err := reviewForkForTest(t, a, "beta", "--stat")
	if err != nil || code != 0 {
		t.Fatalf("review of the conflicting fork = (%d, %v)\n%s", code, err, out)
	}
	for _, want := range []string{"Reviewed commit\n  " + short(f.reviewed.Head) + " passed review round 1\n", "Agent's notes\n", workerNote} {
		if !strings.Contains(out, want) {
			t.Errorf("the review before the rebase does not say %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"rebased onto", rebaseLabel, "is not reviewed", "Rebase checks"} {
		if strings.Contains(out, not) {
			t.Errorf("the review before any rebase says %q:\n%s", not, out)
		}
	}
	if doc := reviewJSONForTest(t, a, "beta", "--stat"); doc.Reviewed == nil || doc.Reviewed.Round != 1 || doc.Reviewed.Commit != f.reviewed.Head ||
		doc.Reviewed.Rebase != nil || doc.Reviewed.ForkCommit != "" || len(doc.Notes) != 1 || doc.Notes[0].BeforeRebase {
		t.Errorf("review --json before the rebase = %+v", doc)
	}

	// The rebase is made and its box dies: the rebased commit waits for its review.
	f.passes.attempts = []rebaseAttempt{rebaseThenCrash}
	if code, out, err := f.loop(t); code == 0 {
		t.Fatalf("loop whose rebase pass died = (%d, %v)\n%s", code, err, out)
	}
	pending := forkspace.GitOut(f.ws, "rev-parse", "HEAD")
	code, out, err = reviewForkForTest(t, a, "beta", "--stat")
	if err != nil || code != 0 {
		t.Fatalf("review of the unreviewed rebase = (%d, %v)\n%s", code, err, out)
	}
	for _, want := range []string{short(f.reviewed.Head) + " passed review round 1\n", "  Fork commit " + short(pending) + " is not reviewed\n", workerNote} {
		if !strings.Contains(out, want) {
			t.Errorf("the review of an unreviewed rebase does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Round 2") || strings.Contains(out, rebaseLabel) {
		t.Errorf("the review calls a rebase no review passed a round:\n%s", out)
	}
	if doc := reviewJSONForTest(t, a, "beta", "--stat"); doc.Reviewed == nil || doc.Reviewed.ForkCommit != pending || doc.Reviewed.Rebase != nil {
		t.Errorf("review --json of the unreviewed rebase = %+v", doc)
	}

	// The loop reviews the rebased commit as round two.
	if code, out, err := f.loop(t); code != 0 || err != nil {
		t.Fatalf("loop on the rebased fork = (%d, %v)\n%s", code, err, out)
	}
	rebased := forkspace.GitOut(f.ws, "rev-parse", "HEAD")
	for _, args := range [][]string{{"beta", "--stat"}, {"beta", "--stat", "--gate"}, {"beta"}} {
		code, out, err := reviewForkForTest(t, a, args...)
		if err != nil || code != 0 {
			t.Fatalf("coop fork review %v = (%d, %v)\n%s", args, code, err, out)
		}
		for _, want := range []string{
			"Reviewed commit\n  " + short(rebased) + " passed review round 2\n",
			"  Round 2 is round 1 rebased onto main at " + short(f.parent) + "\n",
			"  Rebase checks the agent reported for " + short(rebased) + ":\n    " + rebaseCheckReport + "\n",
			"(written for round 1, before the rebase):\n    " + workerNote + "\n",
			"No project checks are configured",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("coop fork review %v does not say %q:\n%s", args, want, out)
			}
		}
		if strings.Contains(out, "is not reviewed") || strings.Contains(out, "Project checks passed") {
			t.Errorf("coop fork review %v of the reviewed rebase:\n%s", args, out)
		}
	}
	doc := reviewJSONForTest(t, a, "beta", "--stat", "--gate")
	if r := doc.Reviewed; r == nil || r.Round != 2 || r.Commit != rebased || r.ForkCommit != "" || r.Rebase == nil ||
		r.Rebase.FromRound != 1 || r.Rebase.Onto != f.parent || r.Rebase.Branch != "main" || r.Rebase.Checks != rebaseCheckReport {
		t.Errorf("review --json of the reviewed rebase: reviewed = %+v", r)
	}
	if len(doc.Notes) != 1 || !doc.Notes[0].BeforeRebase || doc.Notes[0].Notes != workerNote || doc.Checks.State != "not_configured" {
		t.Errorf("review --json of the reviewed rebase: notes %+v, checks %q", doc.Notes, doc.Checks.State)
	}
	if got := betaLog(t, repo); got != log {
		t.Errorf("the task's log.md changed:\n%s\nwas:\n%s", got, log)
	}
}

// A round that adds commits on top of a rebased one is still work that went through that rebase. The
// review of round three names round two as the rebase, with the commit the rebase pass checked, and
// keeps the mark on notes whose record no round since round one changed. After a second conflict the
// review names the newer rebase, of round three into round four, and the notes are still round one's.
// Every round comes from the round records, each of which names the one before it.
func TestForkReviewKeepsTheRebaseAndTheNotesMarkInLaterRounds(t *testing.T) {
	f := setUpConflictingForksWith(t, sharedFilePasses{note: workerNote, reportChecks: true})
	repo, a := f.repo, f.a
	log := betaLog(t, repo)
	short := func(id string) string { return id[:7] }
	loopToNextRound := func(what string) string {
		t.Helper()
		if code, out, err := f.loop(t); code != 0 || err != nil {
			t.Fatalf("loop %s = (%d, %v)\n%s", what, code, err, out)
		}
		return forkspace.GitOut(f.ws, "rev-parse", "HEAD")
	}
	review := func(want ...string) reviewedJSON {
		t.Helper()
		code, out, err := reviewForkForTest(t, a, "beta", "--stat")
		if err != nil || code != 0 {
			t.Fatalf("review = (%d, %v)\n%s", code, err, out)
		}
		for _, line := range want {
			if !strings.Contains(out, line) {
				t.Errorf("the review does not say %q:\n%s", line, out)
			}
		}
		if n := strings.Count(out, "rebased onto"); n != 1 {
			t.Errorf("the review names %d rebases, want the latest one only:\n%s", n, out)
		}
		doc := reviewJSONForTest(t, a, "beta", "--stat")
		if doc.Reviewed == nil || doc.Reviewed.Rebase == nil {
			t.Fatalf("review --json names no reviewed round with a rebase: %+v", doc.Reviewed)
		}
		return doc
	}

	f.passes.attempts = []rebaseAttempt{rebaseAndResolve}
	second := loopToNextRound("that rebases round one")

	// A commit on top of the reviewed rebase is reviewed as round three. It is no task's, so no
	// task's record changes.
	if err := os.WriteFile(filepath.Join(f.ws, "follow-up.txt"), []byte("more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, f.ws, "add", "follow-up.txt")
	git(t, f.ws, "commit", "-qm", "Follow up on the rebased work")
	third := loopToNextRound("that reviews the commit on top")
	if third == second {
		t.Fatal("the commit on top is not the fork's commit, so there is no third round")
	}
	doc := review(
		"Reviewed commit\n  "+short(third)+" passed review round 3\n",
		"  Round 2 is round 1 rebased onto main at "+short(f.parent)+"\n",
		"  Rebase checks the agent reported for "+short(second)+":\n    "+rebaseCheckReport+"\n",
		"(written for round 1, before the rebase):\n    "+workerNote+"\n",
	)
	if r := doc.Reviewed; r == nil || r.Round != 3 || r.Commit != third || r.ForkCommit != "" || r.Rebase == nil ||
		r.Rebase.Round != 2 || r.Rebase.Commit != second || r.Rebase.FromRound != 1 || r.Rebase.Onto != f.parent ||
		r.Rebase.Branch != "main" || r.Rebase.Checks != rebaseCheckReport {
		t.Errorf("review --json of round three: reviewed = %+v, rebase = %+v", r, r.Rebase)
	}
	if len(doc.Notes) != 1 || !doc.Notes[0].BeforeRebase || doc.Notes[0].WrittenForRound != 1 {
		t.Errorf("review --json of round three: notes %+v", doc.Notes)
	}

	// Main changes the same line again, so round three conflicts and is rebased as round four.
	parent := commitOnMain(t, repo, "shared.txt", "alpha\ngamma\n")
	if code, out, err := mergeForkForTest(t, a, "beta"); code == 0 || err == nil {
		t.Fatalf("merge of round three onto a conflicting main = (%d, %v)\n%s", code, err, out)
	}
	f.passes.attempts = []rebaseAttempt{rebaseAndResolve}
	fourth := loopToNextRound("that rebases round three")
	doc = review(
		"Reviewed commit\n  "+short(fourth)+" passed review round 4\n",
		"  Round 4 is round 3 rebased onto main at "+short(parent)+"\n",
		"  Rebase checks the agent reported for "+short(fourth)+":\n    "+rebaseCheckReport+"\n",
		"(written for round 1, before the rebase):\n    "+workerNote+"\n",
	)
	if r := doc.Reviewed; r == nil || r.Round != 4 || r.Commit != fourth || r.Rebase == nil || r.Rebase.Round != 4 ||
		r.Rebase.Commit != fourth || r.Rebase.FromRound != 3 || r.Rebase.Onto != parent {
		t.Errorf("review --json of round four: reviewed = %+v, rebase = %+v", r, r.Rebase)
	}
	if len(doc.Notes) != 1 || !doc.Notes[0].BeforeRebase || doc.Notes[0].WrittenForRound != 1 {
		t.Errorf("review --json of round four: notes %+v", doc.Notes)
	}
	if got := betaLog(t, repo); got != log {
		t.Errorf("the task's log.md changed:\n%s\nwas:\n%s", got, log)
	}
}

// The fork's rebase request file holds one request, so the next one replaces it. The round the
// rebase made keeps what the review shows of it: after a gated review records its conflict for that
// round, and after a merge records a new conflict over that, the review still names round two as the
// rebase of round one, with its reported checks, and the notes as written for round one.
func TestForkReviewKeepsTheRebaseAfterALaterRequest(t *testing.T) {
	f := setUpConflictingForksWith(t, sharedFilePasses{note: workerNote, reportChecks: true})
	a := f.a
	short := func(id string) string { return id[:7] }
	f.passes.attempts = []rebaseAttempt{rebaseAndResolve}
	if code, out, err := f.loop(t); code != 0 || err != nil {
		t.Fatalf("loop that rebases round one = (%d, %v)\n%s", code, err, out)
	}
	second := forkspace.GitOut(f.ws, "rev-parse", "HEAD")
	keepsTheRebase := func(after string) {
		t.Helper()
		code, out, err := reviewForkForTest(t, a, "beta", "--stat")
		if err != nil || code != 0 {
			t.Fatalf("review after %s = (%d, %v)\n%s", after, code, err, out)
		}
		for _, want := range []string{
			"Reviewed commit\n  " + short(second) + " passed review round 2\n",
			"  Round 2 is round 1 rebased onto main at " + short(f.parent) + "\n",
			"  Rebase checks the agent reported for " + short(second) + ":\n    " + rebaseCheckReport + "\n",
			"(written for round 1, before the rebase):\n    " + workerNote + "\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("the review after %s does not say %q:\n%s", after, want, out)
			}
		}
		doc := reviewJSONForTest(t, a, "beta", "--stat")
		if r := doc.Reviewed; r == nil || r.Round != 2 || r.Commit != second || r.Rebase == nil || r.Rebase.Round != 2 ||
			r.Rebase.Commit != second || r.Rebase.FromRound != 1 || r.Rebase.Onto != f.parent || r.Rebase.Branch != "main" ||
			r.Rebase.Checks != rebaseCheckReport {
			t.Errorf("review --json after %s: reviewed = %+v", after, r)
		} else if len(doc.Notes) != 1 || !doc.Notes[0].BeforeRebase || doc.Notes[0].WrittenForRound != 1 {
			t.Errorf("review --json after %s: notes %+v", after, doc.Notes)
		}
	}
	keepsTheRebase("the rebase")

	// Main changes the same line again: a gated review records its conflict for round two.
	parent := commitOnMain(t, f.repo, "shared.txt", "alpha\ngamma\n")
	if code, out, err := gatedReviewForTest(t, a, "beta"); code != 1 || err != nil {
		t.Fatalf("gated review of the conflicting round two = (%d, %v)\n%s", code, err, out)
	}
	if request, ok, err := tasks.ReadForkCandidateRebase(f.repo, f.beta); err != nil || !ok || request.Onto != parent || request.Cause != tasks.RebaseCauseReviewConflict {
		t.Fatalf("rebase request after the gated review = %+v, %v, %v; want a review conflict onto %s", request, ok, err, parent)
	}
	keepsTheRebase("the gated review's conflict")

	// A merge meets the same conflict and replaces the review's request with its own.
	if code, out, err := mergeForkForTest(t, a, "beta"); code == 0 || err == nil {
		t.Fatalf("merge of the conflicting round two = (%d, %v)\n%s", code, err, out)
	}
	if request, ok, err := tasks.ReadForkCandidateRebase(f.repo, f.beta); err != nil || !ok || request.Onto != parent || request.Cause != tasks.RebaseCauseConflict {
		t.Fatalf("rebase request after the merge = %+v, %v, %v; want a conflict onto %s", request, ok, err, parent)
	}
	keepsTheRebase("the merge's conflict")
}

// What the records do not hold is said, never filled in. A rebase pass that reported no checks reads
// as none. A round repaired after its rebase has a new commit no rebase pass checked, and its task's
// record was written to since, so its notes are no longer marked as older than the rebase.
func TestForkReviewSaysWhatTheRebaseRecordsDoNotHold(t *testing.T) {
	t.Run("no reported checks", func(t *testing.T) {
		f := setUpConflictingForksWith(t, sharedFilePasses{note: workerNote})
		f.passes.attempts = []rebaseAttempt{rebaseAndResolve}
		if code, out, err := f.loop(t); code != 0 || err != nil {
			t.Fatalf("loop = (%d, %v)\n%s", code, err, out)
		}
		rebased := forkspace.GitOut(f.ws, "rev-parse", "HEAD")
		code, out, err := reviewForkForTest(t, f.a, "beta", "--stat")
		if err != nil || code != 0 || !strings.Contains(out, "  Rebase checks the agent reported for "+rebased[:7]+": none\n") ||
			!strings.Contains(out, "(written for round 1, before the rebase):") {
			t.Fatalf("review = (%d, %v)\n%s", code, err, out)
		}
		if doc := reviewJSONForTest(t, f.a, "beta", "--stat"); doc.Reviewed == nil || doc.Reviewed.Rebase == nil || doc.Reviewed.Rebase.Checks != "" {
			t.Errorf("review --json = %+v; want a rebase with no reported checks", doc.Reviewed)
		}
	})
	t.Run("repaired after the rebase", func(t *testing.T) {
		f := setUpConflictingForksWith(t, sharedFilePasses{note: workerNote, reportChecks: true})
		f.passes.attempts = []rebaseAttempt{rebaseAndResolve}
		f.passes.findings = [][]tasks.ForkCandidateFinding{{{TaskID: f.second, Gate: "review", Finding: "the resolution needs a test"}}}
		for range 3 {
			if code, _, err := f.loop(t); code == 0 && err == nil {
				break
			}
		}
		repaired := forkspace.GitOut(f.ws, "rev-parse", "HEAD")
		code, out, err := reviewForkForTest(t, f.a, "beta", "--stat")
		if err != nil || code != 0 {
			t.Fatalf("review = (%d, %v)\n%s", code, err, out)
		}
		for _, want := range []string{
			repaired[:7] + " passed review round 2\n", "  Round 2 is round 1 rebased onto main at " + f.parent[:7] + "\n",
			"  Rebase checks the agent reported for " + repaired[:7] + ": none\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("the review of the repaired round does not say %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "before the rebase") || strings.Contains(out, rebaseCheckReport) {
			t.Errorf("the review dates a record written after the rebase before it, or shows another commit's checks:\n%s", out)
		}
	})
}

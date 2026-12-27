package tasks

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

func TestPendingReviewExcludesMergeAfterRecordedEnd(t *testing.T) {
	repo, root, base, assignment, done, plan := pendingReviewTestCompletion(t)
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}

	end := forkspace.GitOut(repo, "rev-parse", "HEAD")
	merge := mergeSideWork(t, repo, base)
	if _, err := forkspace.GitOutErr(repo, "merge-base", "--is-ancestor", end, merge); err != nil {
		t.Fatalf("fixture: merge %s is not after run end %s: %v", merge, end, err)
	}

	cohort, err := LoadPendingReviews(repo, []string{root})
	if err != nil || len(cohort.Subjects) != 1 || cohort.Subjects[0].Task.Ref.ID != done.ID {
		t.Fatalf("load pending reviews = %+v, %v; want %s", cohort, err, done.ID)
	}
	if handed, err := HandOverUnreadableReviews(repo, []string{root}, []string{done.ID}); err != nil || len(handed) != 0 {
		t.Fatalf("hand-over = %v, %v; want no subjects", handed, err)
	}
	if _, err := BeginPendingReviewRound([]string{root}, []string{done.ID}, 1); err != nil {
		t.Fatalf("begin pending review round: %v", err)
	}
	record, ok, err := readPendingReviewRecord(root, done.ID)
	if err != nil || !ok || record.Reviewed == nil || record.Reviewed.Commits != 1 {
		t.Fatalf("pending review record = %+v, ok %v, %v; want one reviewed task commit", record, ok, err)
	}

	cohort, err = LoadPendingReviews(repo, []string{root})
	if err != nil || len(cohort.Subjects) != 1 {
		t.Fatalf("reload pending reviews = %+v, %v; want one subject", cohort, err)
	}
	if err := MarkExpectedPendingReviewsVerify([]string{root}, cohort.Subjects); err != nil {
		t.Fatalf("mark pending reviews verify: %v", err)
	}
	cohort, err = LoadPendingReviews(repo, []string{root})
	if err != nil || len(cohort.Subjects) != 1 || cohort.Subjects[0].Phase != PendingReviewVerify {
		t.Fatalf("verified pending reviews = %+v, %v; want one verify subject", cohort, err)
	}
	if err := ClearPendingReviews([]string{root}, cohort.Subjects); err != nil {
		t.Fatalf("clear pending reviews: %v", err)
	}
	if _, ok, err := readPendingReviewRecord(root, done.ID); err != nil || ok {
		t.Fatalf("pending review after clear = ok %v, err %v; want no debt", ok, err)
	}
}

func TestCheckpointPendingReviewEndOpensAndPinsWithHeldLease(t *testing.T) {
	repo, root, base, assignment, done, plan := pendingReviewTestCompletion(t)
	released := false
	defer func() {
		if !released {
			if err := assignment.Lease.Release(); err != nil {
				t.Error(err)
			}
		}
	}()
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	checkpoint := func(head string) error {
		t.Helper()
		result := make(chan error, 1)
		go func() { result <- CheckpointPendingReviewEnd(plan, head, assignment.Lease) }()
		select {
		case err := <-result:
			return err
		case <-time.After(5 * time.Second):
			return fmt.Errorf("checkpoint at %q did not finish with the held task lease", head)
		}
	}
	if err := checkpoint(""); err != nil {
		t.Fatalf("open pending-review range while holding its lease: %v", err)
	}

	writeTaskFile(t, filepath.Join(repo, "failed-attempt.txt"), "unbound failed attempt\n")
	git(t, repo, "add", "failed-attempt.txt")
	git(t, repo, "commit", "-qm", "failed attempt left an unbound change")
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if err := checkpoint(head); err != nil {
		t.Fatalf("pin pending-review range while holding its lease: %v", err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	released = true

	record, ok, err := readPendingReviewRecord(root, done.ID)
	if err != nil || !ok || record.EndHead != head {
		t.Fatalf("pinned record = %+v, ok %v, err %v; want end %s", record, ok, err, head)
	}
	end, err := PendingReviewEnd(repo, head, []PendingReviewRecord{record})
	if err != nil || end != head {
		t.Fatalf("resolved endpoint = %q, %v; want %s", end, err, head)
	}
	history, err := readPendingReviewHistory(repo, base, end)
	if err != nil || len(history.commits) == 0 || history.commits[len(history.commits)-1].sha != head {
		t.Fatalf("review history = %+v, %v; want the failed attempt at its end", history.commits, err)
	}
	bindings, err := PendingReviewCommits(repo, head, []PendingReviewRecord{record})
	if err != nil || len(bindings[done.ID]) != 1 {
		t.Fatalf("task bindings = %v, %v; want only the completed task's bound commit", bindings, err)
	}
}

func TestCheckpointPendingReviewEndPinsOnlyItsCohort(t *testing.T) {
	repo, root, _, assignment, done, plan := pendingReviewTestCompletion(t)
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}

	enroll := func(id, filename string, cohort PendingReviewPlan) {
		t.Helper()
		item := taskWithCompletedChecklist(t, root, StateDone, id)
		writeTaskFile(t, filepath.Join(repo, filename), "completed task\n")
		git(t, repo, "add", filename)
		git(t, repo, "commit", "-qm", "complete "+id+"\n\nCoop-Task: "+id)
		if err := CompleteTrustedTask("", root, item); err != nil {
			t.Fatal(err)
		}
		if err := EnrollExistingPendingReviews(repo, []string{root}, []string{id}, cohort); err != nil {
			t.Fatal(err)
		}
	}
	deferredPlan := clonePendingReviewPlan(plan)
	deferredPlan.CohortID = strings.Repeat("ef", 16)
	enroll("zz-deferred", "deferred.txt", deferredPlan)

	writeTaskFile(t, filepath.Join(repo, "attempt.txt"), "same cohort's unbound work\n")
	git(t, repo, "add", "attempt.txt")
	git(t, repo, "commit", "-qm", "unbound work before review")
	enroll("z-later", "later.txt", plan)
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if _, err := BeginPendingReviewRound([]string{root}, []string{"z-later"}, 1); err != nil {
		t.Fatal(err)
	}
	if err := MarkPendingReviewVerify([]string{root}, []string{"z-later"}); err != nil {
		t.Fatal(err)
	}
	deferredBefore := pendingReviewRecordBytes(t, root, "zz-deferred")

	if err := CheckpointPendingReviewEnd(plan, "", nil); err != nil {
		t.Fatalf("open selected cohort: %v", err)
	}
	for _, id := range []string{done.ID, "z-later"} {
		record, ok, err := readPendingReviewRecord(root, id)
		if err != nil || !ok || record.EndHead != "" {
			t.Fatalf("opened record %s = %+v, ok %v, err %v; want empty end", id, record, ok, err)
		}
		if id == "z-later" && record.Phase != PendingReviewVerify {
			t.Fatalf("opened verify record phase = %q, want verify", record.Phase)
		}
	}
	if after := pendingReviewRecordBytes(t, root, "zz-deferred"); !bytes.Equal(after, deferredBefore) {
		t.Fatalf("opening selected cohort changed deferred record:\nbefore %s\nafter %s", deferredBefore, after)
	}

	if err := CheckpointPendingReviewEnd(plan, head, nil); err != nil {
		t.Fatalf("pin selected cohort: %v", err)
	}
	for _, id := range []string{done.ID, "z-later"} {
		record, ok, err := readPendingReviewRecord(root, id)
		if err != nil || !ok || record.EndHead != head {
			t.Fatalf("pinned record %s = %+v, ok %v, err %v; want end %s", id, record, ok, err, head)
		}
		if id == "z-later" && record.Phase != PendingReviewVerify {
			t.Fatalf("pinned verify record phase = %q, want verify", record.Phase)
		}
	}
	if after := pendingReviewRecordBytes(t, root, "zz-deferred"); !bytes.Equal(after, deferredBefore) {
		t.Fatalf("pinning selected cohort changed deferred record:\nbefore %s\nafter %s", deferredBefore, after)
	}

	later, ok, err := readPendingReviewRecord(root, "z-later")
	if err != nil || !ok {
		t.Fatalf("read later record before clear: ok %v, err %v", ok, err)
	}
	if err := ClearPendingReviews([]string{root}, []PendingReviewRecord{later}); err != nil {
		t.Fatalf("clear later record: %v", err)
	}
	earlier, ok, err := readPendingReviewRecord(root, done.ID)
	if err != nil || !ok || earlier.EndHead != head {
		t.Fatalf("earlier record after clearing later = %+v, ok %v, err %v; want end %s", earlier, ok, err, head)
	}
}

func pendingReviewRecordBytes(t *testing.T, root, id string) []byte {
	t.Helper()
	name, err := pendingReviewRecordName(root, id)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := leaseAuthorityRoot()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(registry, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPendingReviewVerifyPhaseSurvivesMergeAfterRecordedEnd(t *testing.T) {
	repo, root, base, assignment, done, plan := pendingReviewTestCompletion(t)
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := BeginPendingReviewRound([]string{root}, []string{done.ID}, 1); err != nil {
		t.Fatal(err)
	}
	if err := MarkPendingReviewVerify([]string{root}, []string{done.ID}); err != nil {
		t.Fatal(err)
	}
	before, _, _ := readPendingReviewRecord(root, done.ID)
	mergeSideWork(t, repo, base)

	cohort, err := RecoverPendingReviews(repo, []string{root})
	if err != nil || len(cohort.Subjects) != 1 || cohort.Subjects[0].Phase != PendingReviewVerify ||
		cohort.Subjects[0].EndHead != before.EndHead {
		t.Fatalf("recovered review after later merge = %+v, %v; want verify at recorded end %s", cohort, err, before.EndHead)
	}
}

func TestPendingReviewEndResolvesOnlyCommonReachableEndpoints(t *testing.T) {
	repo := initRepo(t)
	root := forkspace.GitOut(repo, "rev-parse", "HEAD")
	tree := forkspace.GitOut(repo, "rev-parse", root+"^{tree}")
	commit := func(message string, parents ...string) string {
		t.Helper()
		args := []string{"commit-tree", tree}
		for _, parent := range parents {
			args = append(args, "-p", parent)
		}
		return forkspace.GitOut(repo, append(args, "-m", message)...)
	}

	t.Run("review excludes both sides of the base merge", func(t *testing.T) {
		left := commit("left", root)
		right := commit("old\n\nCoop-Task: fix", root)
		base := commit("merge", left, right)
		head := commit("new\n\nCoop-Task: fix", base)
		subject := PendingReviewRecord{Base: base}
		subject.Task.Ref.ID = "fix"
		for _, floor := range []string{base, commit("rewritten away", right)} {
			subject.Base = floor
			got, err := PendingReviewCommits(repo, head, []PendingReviewRecord{subject})
			if err != nil || len(got["fix"]) != 1 || got["fix"][0] != head {
				t.Fatalf("review from %s = %v, %v; want only %s", floor, got, err, head)
			}
		}
	})

	t.Run("latest reachable endpoint", func(t *testing.T) {
		first := commit("first", root)
		latest := commit("latest", first)
		head := commit("after endpoint", latest)
		got, err := PendingReviewEnd(repo, head, []PendingReviewRecord{{EndHead: first}, {EndHead: latest}})
		if err != nil || got != latest {
			t.Fatalf("common endpoint = %q, %v; want latest %s", got, err, latest)
		}
	})

	t.Run("incomparable endpoints", func(t *testing.T) {
		left, right := commit("left", root), commit("right", root)
		head := commit("merge", left, right)
		got, err := PendingReviewEnd(repo, head, []PendingReviewRecord{{EndHead: left}, {EndHead: right}})
		if err != nil || got != head {
			t.Fatalf("incomparable endpoint = %q, %v; want live HEAD %s", got, err, head)
		}
	})
}

func TestPendingReviewEndFallsBackForLegacyOrUnreachableHistory(t *testing.T) {
	repo := initRepo(t)
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	tree := forkspace.GitOut(repo, "rev-parse", head+"^{tree}")
	orphan := forkspace.GitOut(repo, "commit-tree", tree, "-m", "rewritten-away endpoint")
	for _, tc := range []struct {
		name     string
		subjects []PendingReviewRecord
	}{
		{name: "legacy", subjects: []PendingReviewRecord{{}}},
		{name: "unreachable after rewrite", subjects: []PendingReviewRecord{{EndHead: orphan}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PendingReviewEnd(repo, head, tc.subjects)
			if err != nil || got != head {
				t.Fatalf("resolved endpoint = %q, %v; want live HEAD %s", got, err, head)
			}
		})
	}
	if err := os.MkdirAll(filepath.Join(repo, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "info", "grafts"), []byte(head+" "+orphan+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := PendingReviewEnd(repo, head, []PendingReviewRecord{{EndHead: orphan}})
	if err != nil || got != head {
		t.Fatalf("grafted endpoint = %q, %v; want raw-graph live HEAD %s", got, err, head)
	}
}

func TestPendingReviewMixedLegacyMergeDoesNotClaimRecordedBoundary(t *testing.T) {
	for _, tc := range []struct {
		name              string
		unreachableLegacy bool
		doneEndAtLiveHead bool
	}{
		{name: "legacy"},
		{name: "legacy with other record at live HEAD", doneEndAtLiveHead: true},
		{name: "unreachable with other record at live HEAD", unreachableLegacy: true, doneEndAtLiveHead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, root, base, assignment, done, plan := pendingReviewTestCompletion(t)
			if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
				t.Fatal(err)
			}
			if err := assignment.Lease.Release(); err != nil {
				t.Fatal(err)
			}
			legacy := taskWithCompletedChecklist(t, root, StateDone, "legacy")
			git(t, repo, "commit", "-qm", "older record\n\nCoop-Task: legacy", "--allow-empty")
			if err := CompleteTrustedTask("", root, legacy); err != nil {
				t.Fatal(err)
			}
			if err := EnrollExistingPendingReviews(repo, []string{root}, []string{legacy.ID}, plan); err != nil {
				t.Fatal(err)
			}
			clearPendingReviewEnd(t, root, legacy.ID)
			merge := mergeSideWork(t, repo, base)
			if tc.doneEndAtLiveHead {
				doneRecord, ok, err := readPendingReviewRecord(root, done.ID)
				if err != nil || !ok {
					t.Fatalf("read done record: ok %v, err %v", ok, err)
				}
				doneRecord.EndHead = merge
				if err := writePendingReviewRecord(root, doneRecord); err != nil {
					t.Fatal(err)
				}
			}
			if tc.unreachableLegacy {
				legacyRecord, ok, err := readPendingReviewRecord(root, legacy.ID)
				if err != nil || !ok {
					t.Fatalf("read legacy record: ok %v, err %v", ok, err)
				}
				legacyRecord.EndHead = forkspace.GitOut(repo, "commit-tree", "HEAD^{tree}", "-m", "rewritten-away endpoint")
				if err := writePendingReviewRecord(root, legacyRecord); err != nil {
					t.Fatal(err)
				}
			}
			handed, err := HandOverUnreadableReviews(repo, []string{root}, []string{done.ID, legacy.ID})
			handedIDs := map[string]bool{}
			for _, id := range handed {
				handedIDs[id] = true
			}
			if err != nil || len(handedIDs) != 2 || !handedIDs[done.ID] || !handedIDs[legacy.ID] {
				t.Fatalf("mixed legacy handover = %v, %v", handed, err)
			}
			for _, id := range []string{done.ID, legacy.ID} {
				item, _ := mustCurrentTask(t, root, id)
				decision := readFileString(filepath.Join(item.Dir, "decision.md"))
				if !strings.Contains(decision, shortCommit(merge)) || !strings.Contains(decision, "cannot tell whether") || strings.Contains(decision, "inside the recorded run range") {
					t.Fatalf("%s decision misstates the mixed boundary: %s", id, decision)
				}
			}
		})
	}
}

func TestPendingReviewPartialAcceptanceKeepsSharedRoundEnd(t *testing.T) {
	repo, root, _, assignment, done, plan := pendingReviewTestCompletion(t)
	if err := assignment.Lease.MarkCompletedForReview(repo, done, plan, false); err != nil {
		t.Fatal(err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	later := taskWithCompletedChecklist(t, root, StateDone, "later")
	git(t, repo, "commit", "-qm", "concurrent task\n\nCoop-Task: later", "--allow-empty")
	if err := CompleteTrustedTask("", root, later); err != nil {
		t.Fatal(err)
	}
	if err := EnrollExistingPendingReviews(repo, []string{root}, []string{later.ID}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := BeginPendingReviewRound([]string{root}, []string{done.ID, later.ID}, 1); err != nil {
		t.Fatal(err)
	}
	earlierRecord, _, _ := readPendingReviewRecord(root, done.ID)
	laterRecord, _, _ := readPendingReviewRecord(root, later.ID)
	if err := MarkExpectedPendingReviewsReopened([]string{root}, []PendingReviewRecord{laterRecord}); err != nil {
		t.Fatal(err)
	}
	if err := ClearPendingReviews([]string{root}, []PendingReviewRecord{earlierRecord}); err != nil {
		t.Fatal(err)
	}
	if record, ok, err := readPendingReviewRecord(root, done.ID); err != nil || ok {
		t.Fatalf("accepted subject returned to review after its sibling reopened: %+v, %v, %v", record, ok, err)
	}
}

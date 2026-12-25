package tasks

import (
	"path/filepath"
	"testing"
)

func TestForkReviewUpdate(t *testing.T) {
	for _, test := range []string{"resume", "receipt", "subject", "round", "assignment", "tip", "accepted"} {
		t.Run(test, func(t *testing.T) {
			f := newAcceptedFork(t)
			update, err := RequireForkReview(f.repo, f.owner.Fork, f.owner.AssignmentID, f.plan)
			if err != nil {
				t.Fatal(err)
			}
			head := f.commit(t, "reviewed.txt", "review\n", "review follow-up")
			if err := update.Check(f.repo, f.owner.Fork, head, false); err != nil {
				t.Fatal(err)
			}
			if resume, err := ResumeForkReview(f.repo, f.owner, f.id); err != nil || resume {
				t.Fatalf("uninstalled resume: %v %v", resume, err)
			}
			record, ok, err := readPendingReviewRecord(f.queue, f.id)
			if err != nil || !ok {
				t.Fatal(err)
			}
			switch test {
			case "receipt":
				record.Fingerprint.Receipt = "11111111111111111111111111111111"
			case "subject":
				writeTaskFile(t, filepath.Join(f.task(t).Dir, "state.md"), "new generation")
			case "round":
				record.Round++
			case "assignment":
				update.Assignment = "11111111111111111111111111111111"
			case "accepted":
				record.Accepted = nil
			}
			if test != "resume" && test != "tip" {
				if err := writePendingReviewRecord(f.queue, record); err != nil {
					t.Fatal(err)
				}
				if err := update.Check(f.repo, f.owner.Fork, head, true); err == nil {
					t.Fatal("stale review accepted")
				}
				return
			}
			for range 2 {
				if err := update.Check(f.repo, f.owner.Fork, head, true); err != nil {
					t.Fatal(err)
				}
			}
			if test == "tip" {
				f.commit(t, "extra.txt", "outside\n", "outside change")
				if resume, err := ResumeForkReview(f.repo, f.owner, f.id); err == nil || resume {
					t.Fatalf("unexpected resume: %v %v", resume, err)
				}
				return
			}
			if resume, err := ResumeForkReview(f.repo, f.owner, f.id); err != nil || !resume {
				t.Fatalf("resume: %v %v", resume, err)
			}
			pending, err := LoadPendingReviewCohort(f.workspace, []string{f.queue}, f.plan)
			if err != nil || len(pending.Subjects) != 1 || pending.Subjects[0].EndHead != head || f.task(t).State != StateDone {
				t.Fatalf("outstanding review: %v %v", pending.IDs(), err)
			}
		})
	}
}

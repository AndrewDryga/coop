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

func TestPendingForkWorker(t *testing.T) {
	for _, kind := range []string{"install", "custom", "crash", "missing receipt", "interrupted", "decline", "stale"} {
		t.Run(kind, func(t *testing.T) {
			f := newAcceptedFork(t)
			r, ok, err := readPendingReviewRecord(f.queue, f.id)
			if err != nil || !ok {
				t.Fatal(err)
			}
			r.ForkWork = &ForkWork{Assignment: f.owner.AssignmentID, Before: f.plan.BaseHead, Head: r.EndHead, Draft: "checkout-aaaabbbb", Audit: "protected audit"}
			if kind == "custom" {
				r.ForkWork.Custom = true
				if r.ForkWork.valid(r) {
					t.Fatal("custom command waived an existing audit")
				}
				r.ForkWork.Audit = ""
			}
			r.Prepared = kind == "interrupted" || kind == "crash" || kind == "missing receipt"
			if kind == "missing receipt" {
				r.Fingerprint.Receipt = "11111111111111111111111111111111"
			}
			if err := writePendingReviewRecord(f.queue, r); err != nil {
				t.Fatal(err)
			}
			if kind == "interrupted" {
				if err := clearTaskCompletionReceipt(f.queue, f.id); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if pending, err := PendingForkWorker(f.repo, f.owner.Fork); pending != nil || err != nil {
						t.Fatalf("retry %v %v", pending, err)
					}
				}
				if _, ok, err := readPendingReviewRecord(f.queue, f.id); err != nil || ok {
					t.Fatal("stale completion", err)
				}
				return
			}
			p, err := PendingForkWorker(f.repo, f.owner.Fork)
			if kind == "missing receipt" {
				if p != nil || err == nil {
					t.Fatal("published without completion receipt")
				}
				return
			}
			if err != nil || p == nil || p.Subject.Prepared || p.Work != *r.ForkWork || p.Task.ID != f.id {
				t.Fatalf("pending %v %v", p, err)
			}
			if _, err := RequireForkReview(f.repo, f.owner.Fork, f.owner.AssignmentID, f.plan); err == nil {
				t.Fatal("review admitted before worker publication")
			}
			changed := p.Update
			changed.Custom = !changed.Custom
			if err := changed.Check(f.repo, f.owner.Fork, r.EndHead, true); err == nil {
				t.Fatal("changed command mode accepted")
			}
			if kind == "decline" {
				if err := p.Update.CancelWork(f.repo, f.owner.Fork); err != nil {
					t.Fatal(err)
				}
			} else {
				if kind == "stale" {
					writeTaskFile(t, filepath.Join(f.task(t).Dir, "state.md"), "other work")
					if err := p.Update.Check(f.repo, f.owner.Fork, r.EndHead, true); err == nil {
						t.Fatal("stale receipt accepted")
					}
					if err := p.Update.CancelWork(f.repo, f.owner.Fork); err != nil {
						t.Fatal(err)
					}
					if outstanding, err := PendingForkWorker(f.repo, f.owner.Fork); outstanding != nil || err != nil {
						t.Fatalf("stale worker persists: %v", err)
					}
					return
				}
				for range 2 {
					if err := p.Update.Check(f.repo, f.owner.Fork, r.EndHead, true); err != nil {
						t.Fatal(err)
					}
				}
			}
			if next, err := PendingForkWorker(f.repo, f.owner.Fork); next != nil || err != nil {
				t.Fatalf("worker replay %v %v", next, err)
			}
			if resume, err := ResumeForkReview(f.repo, f.owner, f.id); resume != (kind != "decline") || err != nil {
				t.Fatalf("resume %v %v", resume, err)
			}
		})
	}
}

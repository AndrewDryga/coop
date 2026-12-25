package tasks

import (
	"errors"
	"os"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// ForkWork is stored with the prepared completion, before the receipt is
// written. Neither a draft alone nor a move to done permits publication.
type ForkWork struct {
	Custom                                         bool `json:",omitempty"`
	Assignment, Before, Head, Draft, Audit, Reopen string
}

func (w ForkWork) valid(record PendingReviewRecord) bool {
	return (!w.Custom || w.Audit == "" && w.Reopen == "" && record.freshCommand()) && len(w.Assignment) == 32 && w.Draft != "" && forkspace.ValidObjectID(w.Before) &&
		forkspace.ValidObjectID(w.Head) && w.Head == record.EndHead && record.Phase == PendingReviewSignoff &&
		record.ForkUpdate == nil && (w.Audit == "" || w.Audit == "between audit" || w.Audit == "protected audit")
}

func (l *TaskLease) MarkForkWorkForReview(source string, task Item, plan PendingReviewPlan, unchanged bool, work ForkWork) error {
	return l.markCompletedForReview(source, task, plan, unchanged, &work)
}

type PendingForkWork struct {
	Work    ForkWork
	Update  ForkReviewUpdate
	Task    forkspace.ExecutionTaskRef
	Subject PendingReviewRecord
}

// PendingForkWorker runs before assignment selection can refresh a
// projection. Reopen only the exact task that the host already accepted.
func PendingForkWorker(repo string, id forkspace.Identity) (*PendingForkWork, error) {
	assignments, err := ForkAssignments(repo, id)
	if err != nil {
		return nil, err
	}
	var pending *PendingForkWork
	for _, a := range assignments {
		owner := a.Record.Fork
		if owner == nil || (owner.Phase != ForkAssignmentWorking && owner.Phase != ForkAssignmentPaused) {
			continue
		}
		queue, err := forkProjectionQueue(repo, *owner)
		if err != nil {
			return nil, err
		}
		record, ok, err := readPendingReviewRecord(queue, a.Item.ID)
		if err != nil {
			return nil, err
		}
		if !ok || record.ForkWork == nil {
			continue
		}
		if record.Prepared {
			rolledBack, err := rollbackUnreceiptedWorker(queue, record)
			if err != nil {
				return nil, err
			}
			if rolledBack {
				continue
			}
		}
		if pending != nil {
			return nil, errors.New("multiple outstanding fork worker installations")
		}
		u := ForkReviewUpdate{Custom: record.ForkWork.Custom, Assignment: owner.AssignmentID, Subject: a.Item.ID, Draft: record.ForkWork.Draft, Before: record.ForkWork.Before}
		err = u.withSubject(repo, id, func(root string, r PendingReviewRecord) error {
			if root != queue || r.ForkWork == nil || r.ForkWork.Assignment != u.Assignment || !r.ForkWork.valid(r) || a.Record.Task == nil || r.Task.Ref.ID != u.Subject {
				return ErrForkReviewStale
			}
			digest, err := forkReviewDigest(r)
			if err != nil {
				return err
			}
			u.Digest, u.Audit = digest, r.ForkWork.Audit
			ref := a.Record.Task.Ref
			pending = &PendingForkWork{Work: *r.ForkWork, Update: u, Subject: r, Task: forkspace.ExecutionTaskRef{QueueID: ref.QueueID, TaskID: ref.TaskID, ID: ref.ID, Assignment: u.Assignment}}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return pending, nil
}

// Only an exact live completion receipt can promote a prepared worker.
func activateWorkerReceipt(queue string, record PendingReviewRecord) (PendingReviewRecord, error) {
	record.Prepared = false
	record.UpdatedAt = time.Now().UTC()
	return record, writePendingReviewRecord(queue, record)
}

// CancelWork retires this request, not the draft. Projection recovery
// restores the unfinished worker for correction after a refusal.
func (u ForkReviewUpdate) CancelWork(repo string, id forkspace.Identity) error {
	if u.Draft == "" {
		return nil
	}
	// The projected folder may have changed. Cancel only this exact
	// host record, without treating the folder as proof of completion.
	return u.withAssignment(repo, id, func(a LocatedForkAssignment, queue string, _ *os.File) error {
		if a.Item.ID != u.Subject {
			return ErrForkReviewStale
		}
		r, ok, err := readPendingReviewRecord(queue, u.Subject)
		if err != nil || !ok || r.ForkWork == nil {
			return err
		}
		if digest, err := forkReviewDigest(r); err != nil || digest != u.Digest || r.ForkWork == nil {
			return staleReview(err)
		}
		return rollbackPreparedPendingReview(queue, r)
	})
}

// A stop before the receipt leaves no authority to install. Return the
// original review debt and let ordinary projection recovery reopen the task.
// A different receipt or changed folder still requires reconciliation.
func rollbackUnreceiptedWorker(queue string, expected PendingReviewRecord) (bool, error) {
	id := expected.Task.Ref.ID
	authority, err := lockLeaseAuthorityExclusive(queue, id, false)
	if err != nil {
		return false, err
	}
	defer unlockLeaseFile(authority)
	r, ok, err := readPendingReviewRecord(queue, id)
	if err != nil || !ok || !r.Prepared || r.ForkWork == nil || *r.ForkWork != *expected.ForkWork || !r.Fingerprint.Matches(expected.Fingerprint) {
		return false, staleReview(err)
	}
	task, found, err := CurrentTask(queue, id)
	if err != nil || !found {
		return false, staleReview(err)
	}
	if task.State == StateDone {
		fp, err := completionFingerprintLocked(task, crashCompletionLock{authority: authority})
		if err != nil || fp.Receipt != "" {
			return false, err
		}
		fp.Receipt = r.Fingerprint.Receipt
		if !r.Fingerprint.Matches(fp) {
			return false, ErrForkReviewStale
		}
	} else if task.State != StateInProgress {
		return false, ErrForkReviewStale
	}
	return true, rollbackPreparedPendingReview(queue, r)
}

// PrepareWorkerSigning records the exact copy verified by the host signer
// before it moves the branch. A branch change on its own is never evidence.
func PrepareWorkerSigning(plan PendingReviewPlan, old, signed string) error {
	if !forkspace.ValidObjectID(old) || !forkspace.ValidObjectID(signed) || old == signed {
		return ErrForkReviewStale
	}
	return workerSigning(plan, old, signed)
}

// FinishWorkerSigning accepts only the two endpoints of the signed update,
// including a crash after the ref swap or a declined signing prompt.
func FinishWorkerSigning(plan PendingReviewPlan, head string) error {
	return workerSigning(plan, head, "")
}

func workerSigning(plan PendingReviewPlan, head, target string) error {
	if len(plan.Queues) != 1 || !forkspace.ValidObjectID(head) {
		return ErrForkReviewStale
	}
	found := false
	err := checkpointPendingReviewRecords(plan, nil, func(r *PendingReviewRecord) {
		u := r.ForkUpdate
		if u == nil || u.Draft == "" || r.Phase != PendingReviewSignoff {
			return
		}
		if head != r.EndHead && (target != "" || head != u.Signing) {
			return
		}
		r.EndHead, u.Signing = head, target
		found = true
	})
	if err != nil || !found {
		return staleReview(err)
	}
	return nil
}

// Called under the fork and canonical owner locks. An installed command
// needs its exact worker receipt and tip, never a synthetic review verdict.
func holdCommandReceipt(repo string, a LocatedForkAssignment, queue string) (*os.File, error) {
	r, ok, err := readPendingReviewRecord(queue, a.Item.ID)
	if err != nil || !ok {
		return nil, err
	}
	if r.ForkWork != nil {
		return nil, ErrForkReviewStale
	}
	u := r.ForkUpdate
	if u == nil || !u.Custom {
		return nil, nil
	}
	held, err := lockLeaseAuthorityExclusive(queue, a.Item.ID, false)
	if err != nil {
		return nil, err
	}
	current, err := projectedReview(repo, a, queue, held)
	if err == nil && (!pendingReviewRecordMatchesExpected(current, r) || u.Assignment != a.Record.Fork.AssignmentID || u.Subject != a.Item.ID || u.Signing != "" || !r.freshCommand()) {
		err = ErrForkReviewStale
	}
	if err == nil {
		ws := forkspace.Workspace(repo, a.Record.Fork.Fork.Name)
		head, e := pendingReviewHead(ws)
		if e != nil || head != current.EndHead {
			err = staleReview(e)
		} else {
			_, err = PendingReviewCommits(ws, head, []PendingReviewRecord{current})
		}
	}
	if err != nil {
		return nil, errors.Join(err, unlockLeaseFile(held))
	}
	return held, nil
}

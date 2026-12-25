package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// ErrForkReviewStale means the subject no longer matches. A failure to
// acquire authority or read state must remain retryable instead.
var ErrForkReviewStale = errors.New("the fork assignment or its pending review changed")

func staleReview(err error) error {
	if err != nil {
		return err
	}
	return ErrForkReviewStale
}

// ForkReviewUpdate binds an installation to one host-accepted completion,
// including the exact review round and receipt. It grants no task verdict.
type ForkReviewUpdate struct {
	Custom                      bool   `json:",omitempty"`
	Signing                     string `json:",omitempty"`
	Before                      string `json:",omitempty"`
	Draft                       string `json:",omitempty"`
	Assignment, Subject, Digest string
	Audit                       string `json:",omitempty"`
}

func forkReviewDigest(record PendingReviewRecord) (string, error) {
	data, err := json.Marshal(record)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), err
}

func RequireForkReview(repo string, id forkspace.Identity, assignment string, plan PendingReviewPlan) (ForkReviewUpdate, error) {
	update := ForkReviewUpdate{Assignment: assignment}
	err := update.withSubject(repo, id, func(_ string, current PendingReviewRecord) error {
		if current.ForkWork != nil || !pendingReviewPlanEqual(plan, current.Plan) {
			return errors.New("fork review plan changed")
		}
		update.Subject = current.Task.Ref.ID
		var err error
		update.Digest, err = forkReviewDigest(current)
		return err
	})
	return update, err
}

// Check is idempotent after a crash between checkpoint and journal cleanup.
func (u ForkReviewUpdate) Check(repo string, id forkspace.Identity, head string, checkpoint bool) error {
	return u.withSubject(repo, id, func(queue string, record PendingReviewRecord) error {
		if record.Task.Ref.ID != u.Subject || !forkspace.ValidObjectID(head) || len(u.Digest) != 64 {
			return errors.New("invalid fork review subject")
		}
		if record.ForkUpdate != nil && *record.ForkUpdate == u && record.EndHead == head {
			return nil
		}
		if w := record.ForkWork; (w != nil) != (u.Draft != "") || w != nil && (w.Custom != u.Custom || w.Before != u.Before || w.Draft != u.Draft || w.Head != head || w.Assignment != u.Assignment || w.Audit != u.Audit) {
			return ErrForkReviewStale
		}
		if digest, err := forkReviewDigest(record); err != nil || digest != u.Digest {
			return staleReview(err)
		}
		if checkpoint {
			if work := record.ForkWork; work != nil && work.Reopen != "" {
				if err := removeAuditReopenRecordIfMatches(queue, u.Subject, work.Reopen); err != nil {
					return err
				}
			}
			record.EndHead, record.ForkUpdate, record.ForkWork, record.Previous = head, &u, nil, nil
			return writePendingReviewRecord(queue, record)
		}
		return nil
	})
}

func (u ForkReviewUpdate) withSubject(repo string, id forkspace.Identity, use func(string, PendingReviewRecord) error) error {
	return u.withAssignment(repo, id, func(a LocatedForkAssignment, queue string, authority *os.File) error {
		record, err := projectedReview(repo, a, queue, authority)
		if err != nil {
			return err
		}
		return use(queue, record)
	})
}

func (u ForkReviewUpdate) withAssignment(repo string, id forkspace.Identity, use func(LocatedForkAssignment, string, *os.File) error) error {
	assignments, err := ForkAssignments(repo, id)
	if err != nil {
		return err
	}
	for _, a := range assignments {
		owner := a.Record.Fork
		if owner == nil || owner.AssignmentID != u.Assignment {
			continue
		}
		if owner.Phase != ForkAssignmentWorking && owner.Phase != ForkAssignmentPaused {
			break
		}
		queue, err := forkProjectionQueue(repo, *owner)
		if err != nil {
			return err
		}
		authority, err := lockLeaseAuthorityExclusive(queue, a.Item.ID, false)
		if err != nil {
			return err
		}
		defer unlockLeaseFile(authority)
		return use(a, queue, authority)
	}
	return ErrForkReviewStale
}

func projectedReview(repo string, a LocatedForkAssignment, queue string, authority *os.File) (PendingReviewRecord, error) {
	owner, id := *a.Record.Fork, a.Item.ID
	projection, err := openAssignedProjection(repo, owner)
	if err != nil {
		return PendingReviewRecord{}, err
	}
	defer projection.Close()
	result, err := validateForkProjectionOpened(a.Root, id, owner, projection)
	if err != nil || result.State != StateDone {
		return PendingReviewRecord{}, staleReview(err)
	}
	task, ok, err := CurrentTask(queue, id)
	if err != nil || !ok || task.State != StateDone {
		return PendingReviewRecord{}, staleReview(err)
	}
	record, ok, err := readPendingReviewRecord(queue, id)
	if err != nil || !ok || record.Prepared && record.ForkWork == nil || record.Phase == PendingReviewReopened {
		return PendingReviewRecord{}, staleReview(err)
	}
	instance, err := ReadTaskInstance(queue, task)
	if err != nil || !sameTaskInstance(instance, record.Task) {
		return PendingReviewRecord{}, staleReview(err)
	}
	fingerprint, err := completionFingerprintLocked(task, crashCompletionLock{authority: authority})
	if err != nil || fingerprint.Receipt == "" || !record.Fingerprint.Matches(fingerprint) {
		return PendingReviewRecord{}, staleReview(err)
	}
	ws := forkspace.Workspace(repo, owner.Fork.Name)
	if err := pendingReviewPlanMatches(ws, []string{queue}, record.Plan); err != nil {
		return PendingReviewRecord{}, err
	}
	if record.Prepared {
		return activateWorkerReceipt(queue, record)
	}
	return record, nil
}

// ResumeForkReview recognizes only the host checkpoint of an installed
// review. A rejected or interrupted worker completion still follows normal
// projection recovery. No task is accepted by this check.
func ResumeForkReview(repo string, owner ForkTaskOwner, subject string) (bool, error) {
	queue, err := forkProjectionQueue(repo, owner)
	if err != nil {
		return false, err
	}
	record, ok, err := readPendingReviewRecord(queue, subject)
	if err != nil || !ok || record.ForkUpdate == nil || record.Phase == PendingReviewReopened {
		return false, err
	}
	// A crash can split the host's authorized reopen from the phase
	// checkpoint. Let normal projection recovery settle that transition.
	if item, found, err := CurrentTask(queue, subject); err != nil {
		return false, err
	} else if found && item.State != StateDone {
		if _, authorized, err := ReadAuditReopenRecord(queue, subject); err != nil || authorized {
			return false, err
		}
	}
	u := *record.ForkUpdate
	if u.Assignment != owner.AssignmentID || u.Subject != subject {
		return false, errors.New("fork review assignment changed")
	}
	ws := forkspace.Workspace(repo, owner.Fork.Name)
	head, err := forkspace.GitOutErr(ws, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return false, err
	}
	if u.Signing != "" {
		if u.Draft == "" || forkspace.GitOut(ws, "symbolic-ref", "HEAD") != "refs/heads/"+owner.Fork.Name {
			return false, ErrForkReviewStale
		}
		if err := FinishWorkerSigning(record.Plan, head); err != nil {
			return false, err
		}
		u.Signing = ""
	} else if head != record.EndHead {
		return false, errors.New("fork moved after review publication")
	}
	if err := u.Check(repo, owner.Fork, head, false); err != nil {
		return false, err
	}
	return true, nil
}

// BeginLocalAudit retains the audit stage through approval and restart.
// The worker receipt still owns the subject and its completion fingerprint.
func BeginLocalAudit(hosts []string, expected []PendingReviewRecord, stage string) error {
	if len(expected) != 1 || expected[0].LocalAudit != "" || expected[0].Phase != PendingReviewSignoff || expected[0].ForkUpdate != nil || (stage != "between audit" && stage != "protected audit") {
		return errors.New("invalid local audit subject")
	}
	if err := updateExpectedPendingReviewRecords(hosts, expected, func(r *PendingReviewRecord) { r.LocalAudit = stage }); err != nil {
		return err
	}
	expected[0].LocalAudit = stage
	return nil
}

// FinishPendingAudit records the actual verdict separately from installation.
// A stop before this checkpoint reruns the audit on the installed tree.
func FinishPendingAudit(hosts []string, expected []PendingReviewRecord) error {
	return updateExpectedPendingReviewRecords(hosts, expected, func(record *PendingReviewRecord) {
		record.LocalAudit = ""
		if record.ForkUpdate != nil {
			record.ForkUpdate.Audit = ""
		}
	})
}

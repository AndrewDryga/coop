package tasks

import (
	"errors"
	"fmt"
	"time"
)

// PendingReviewEnd bounds review content without changing the live HEAD used to validate task
// bindings and the reviewer's checkout. Legacy or interrupted work has no end. A history rewrite
// that removed an end also keeps the conservative live window: detached old content is not proof
// of what is on the branch now.
func PendingReviewEnd(repo, head string, subjects []PendingReviewRecord) (string, error) {
	end, _, err := resolvePendingReviewEnd(repo, head, subjects)
	return end, err
}

// The boolean distinguishes a proven recorded boundary from a fallback that happens to share
// an endpoint's hash. A surviving endpoint alone does not bound a mixed legacy or rewritten run.
func resolvePendingReviewEnd(repo, head string, subjects []PendingReviewRecord) (string, bool, error) {
	if len(subjects) == 0 {
		return head, false, nil
	}
	ends := map[string]bool{}
	for _, subject := range subjects {
		if subject.EndHead == "" {
			return head, false, nil
		}
		ends[subject.EndHead] = true
	}
	commits, err := rawReachableAuditCommits(repo, head)
	if err != nil {
		return "", false, err
	}
	parents := make(map[string][]string, len(commits))
	for _, commit := range commits {
		parents[commit.sha] = commit.parentIDs
	}
	for end := range ends {
		if _, reachable := parents[end]; !reachable {
			return head, false, nil
		}
	}
	// Endpoints from the same run normally agree. Concurrent enrollments can leave an older one;
	// take the descendant covering all of them, never an arbitrary map or history ordering.
	for end := range ends {
		seen := map[string]bool{}
		pending := []string{end}
		for len(pending) > 0 {
			commit := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if !seen[commit] {
				seen[commit] = true
				pending = append(pending, parents[commit]...)
			}
		}
		covers := true
		for other := range ends {
			covers = covers && seen[other]
		}
		if covers {
			return end, true, nil
		}
	}
	return head, false, nil
}

// CheckpointPendingReviewEnd opens a cohort's range before work (head is empty), or pins it after
// the host observes the attempt's end. Opening first makes a killed controller conservative.
// held is the assigned task's lease, whose authority must not be locked a second time.
func CheckpointPendingReviewEnd(plan PendingReviewPlan, head string, held *TaskLease) error {
	if head != "" && !validAuditReopenHead(head) {
		return errors.New("invalid pending-review end")
	}
	return checkpointPendingReviewRecords(plan, held, func(record *PendingReviewRecord) { record.EndHead = head })
}

// OpenPendingReviewRange preserves the prior endpoints while a writable reviewer runs. A crash
// leaves the open range; a reviewer that changes nothing restores exactly the prior boundaries.
func OpenPendingReviewRange(plan PendingReviewPlan) ([]PendingReviewRecord, error) {
	var prior []PendingReviewRecord
	err := checkpointPendingReviewRecords(plan, nil, func(record *PendingReviewRecord) {
		prior = append(prior, *record)
		record.EndHead = ""
	})
	return prior, err
}

// RestorePendingReviewEnds closes a no-op review's range without narrowing an inherited open
// range or overwriting a concurrent completion's new endpoint or generation.
func RestorePendingReviewEnds(plan PendingReviewPlan, prior []PendingReviewRecord) error {
	before := make(map[TaskRef]PendingReviewRecord, len(prior))
	for _, record := range prior {
		before[record.Task.Ref] = record
	}
	return checkpointPendingReviewRecords(plan, nil, func(record *PendingReviewRecord) {
		old, ok := before[record.Task.Ref]
		if ok && record.EndHead == "" && sameTaskInstance(old.Task, record.Task) && old.Fingerprint.Matches(record.Fingerprint) {
			record.EndHead = old.EndHead
		}
	})
}

func checkpointPendingReviewRecords(plan PendingReviewPlan, held *TaskLease, change func(*PendingReviewRecord)) error {
	if err := validatePendingReviewPlan(plan); err != nil {
		return err
	}
	// The plan names each queue by its canonical root, and a lease keeps the root it was given. Where
	// that path runs through a symlink (macOS's /var is /private/var), comparing them raw missed the
	// held lease, and locking it again failed with EAGAIN.
	heldRoot := ""
	if held != nil {
		canonical, err := canonicalTaskRoot(held.root)
		if err != nil {
			return err
		}
		heldRoot = canonical
	}
	for _, queue := range plan.Queues {
		records, err := pendingReviewSubjects(plan.Workspace, queue.Root)
		if err != nil {
			return err
		}
		for _, subject := range records {
			if subject.Task.Ref.QueueID != queue.ID || !pendingReviewPlanEqual(subject.Plan, plan) {
				continue
			}
			id := subject.Task.Ref.ID
			update := func() error {
				record, ok, err := readPendingReviewRecord(queue.Root, id)
				if err != nil || !ok {
					return err
				}
				if !pendingReviewPlanEqual(record.Plan, plan) {
					return fmt.Errorf("task %s changed review cohort before checkpoint", id)
				}
				change(&record)
				record.UpdatedAt = time.Now().UTC()
				return writePendingReviewRecord(queue.Root, record)
			}
			if held != nil && heldRoot == queue.Root && held.id == id {
				if err := update(); err != nil {
					return err
				}
				continue
			}
			authority, err := lockLeaseAuthorityExclusive(queue.Root, id, false)
			if err != nil {
				return err
			}
			if err := errors.Join(update(), unlockLeaseFile(authority)); err != nil {
				return err
			}
		}
	}
	return nil
}

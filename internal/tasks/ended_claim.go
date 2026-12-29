package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/box"
)

// endedClaimReleased opens the log.md note of a claim ReleaseEndedClaims let go (coopLogNotes).
const endedClaimReleased = "The session ended, so its claim was released: "

// ReleaseEndedClaims lets go of the claims of sessions whose process is provably gone, so a task is
// free again without a pre-flight. Every reader of the queue calls it: it reads only the in-progress
// folders' owner records unless one can go. A claim stays when
//
//   - a person made it, or its process runs or cannot be checked,
//   - somebody holds a lease on the task, or
//   - a stopped session's checkout still holds work for the task. That work lands by itself later and
//     closes the task under this claim (coop status lists it under saved_work).
//
// The record stays, marked Released, so the same editor started again takes its tasks back. It is a
// tidy: a claim that cannot be read or released is left as it is.
func ReleaseEndedClaims(ctx context.Context, repo string, roots []string) (ids []string) {
	var saved []box.SavedWork
	looked := false
	for _, root := range roots {
		entries, err := os.ReadDir(filepath.Join(root, StateInProgress))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			record, owned, err := readTaskOwnerRecordUnvalidated(root, entry.Name())
			if err != nil || !owned || record.Kind != TaskOwnerHuman || record.ActorPID == 0 || ownerProcessLive(record) {
				continue
			}
			if !looked {
				if saved, err = box.SavedWorks(ctx, repo); err != nil {
					return ids
				}
				looked = true
			}
			if savedWorkNames(saved, root, record.TaskID) {
				continue
			}
			t, ok, err := CurrentTask(root, record.TaskID)
			if err != nil || !ok || t.State != StateInProgress {
				continue
			}
			if released, err := releaseEndedClaim(root, t, record); err != nil || !released {
				continue
			}
			appendTaskLog(t.Dir, endedClaimReleased+claimHolder(record, true))
			ids = append(ids, t.ID)
		}
	}
	return ids
}

func savedWorkNames(saved []box.SavedWork, root, id string) bool {
	return slices.ContainsFunc(saved, func(work box.SavedWork) bool {
		// Its commits are in the project. Only a person can close it now, with a claim or without.
		if work.Refused {
			return false
		}
		if slices.Contains(work.Tasks, id) {
			return true
		}
		return slices.ContainsFunc(work.Requests, func(data json.RawMessage) bool {
			var request SessionCompletion
			return json.Unmarshal(data, &request) == nil && request.Root == root && request.Instance.Ref.ID == id
		})
	})
}

// releaseEndedClaim decides again under the locks, as adoptSessionClaim does.
func releaseEndedClaim(root string, t Item, expected TaskOwnerRecord) (bool, error) {
	lock, unlock, err := lockLeaseThenOwner(root, t.ID)
	if err != nil {
		if errors.Is(err, ErrTaskLeased) {
			err = nil
		}
		return false, err
	}
	record, ok, earlier, err := lock.readClaim()
	if err != nil || !ok || record.Kind != TaskOwnerHuman || record.ActorPID != expected.ActorPID ||
		record.ActorStart != expected.ActorStart || !record.ClaimedAt.Equal(expected.ClaimedAt) || ownerProcessLive(record) {
		return false, unlock(err)
	}
	if earlier {
		return true, unlock(removeTaskOwnerRecordFile(root, t.ID))
	}
	record.Released = true
	return true, unlock(lock.Write(record))
}

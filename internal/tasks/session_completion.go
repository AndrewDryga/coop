package tasks

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// ErrStaleSessionCompletion means retrying this saved request would use
// authority that no longer applies. A busy lease or failed write can retry.
var ErrStaleSessionCompletion = errors.New("the saved completion no longer applies")

// SessionCompletion is captured by the host after flushing the session's
// output slot. A later approval is not permission to close another task,
// to supersede a changed claim or to accept newly edited evidence.
type SessionCompletion struct {
	Folder            bool `json:",omitempty"`
	Root, State, Head string
	Instance          TaskInstance
	Fingerprint       CompletionFingerprint
	Actor             ClaimActor
	Owned             bool
	ClaimedAt         time.Time
	OwnerPID          int
	OwnerStart        string
}

func PrepareSessionCompletion(root string, item Item, actor ClaimActor, head string) (SessionCompletion, error) {
	return prepareSessionCompletion(root, item, actor, head, false)
}

// PrepareFolderCompletion binds a request to a file-only publication.
// A private git init does not grant permission to advance a host ref.
func PrepareFolderCompletion(root string, item Item, actor ClaimActor) (SessionCompletion, error) {
	return prepareSessionCompletion(root, item, actor, "", true)
}

func prepareSessionCompletion(root string, item Item, actor ClaimActor, head string, folder bool) (SessionCompletion, error) {
	var empty SessionCompletion
	if !actor.Bound() || !folder && !forkspace.ValidObjectID(head) {
		return empty, errors.New("missing session completion authority")
	}
	lock, unlock, err := lockLeaseThenOwner(root, item.ID)
	if err != nil {
		return empty, err
	}
	current, ok, err := CurrentTask(root, item.ID)
	if err != nil || !ok || current.Dir != item.Dir || current.State != item.State || current.State == StateDone || current.State == StateBlocked {
		return empty, unlock(errors.Join(err, errLeaseCandidateGone))
	}
	if err := RequireCompletedChecklist(current); err != nil {
		return empty, unlock(err)
	}
	instance, err := EnsureTaskInstance(root, current)
	if err != nil {
		return empty, unlock(err)
	}
	owner, owned, earlier, err := lock.readClaim()
	if err != nil || earlier {
		return empty, unlock(errors.Join(err, ErrSessionClaimChanged))
	}
	if owned {
		if err := boxClaimRefusal(item.ID, owner, actor); err != nil {
			return empty, unlock(err)
		}
	}
	fingerprint, err := PendingTaskFingerprint(current)
	if err != nil {
		return empty, unlock(err)
	}
	return SessionCompletion{Folder: folder, Root: root, State: item.State, Head: head, Instance: instance, Fingerprint: fingerprint, Actor: actor, Owned: owned, ClaimedAt: owner.ClaimedAt, OwnerPID: owner.ActorPID, OwnerStart: owner.ActorStart}, unlock(nil)
}

func (c SessionCompletion) check(root string, current Item) error {
	if root != c.Root || current.State != c.State {
		return ErrSessionClaimChanged
	}
	instance, err := ReadTaskInstance(root, current)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err != nil || !sameTaskInstance(instance, c.Instance) {
		return errors.Join(err, ErrSessionClaimChanged)
	}
	owner, owned, err := ReadTaskClaim(root, current.ID)
	if err != nil {
		return err
	}
	if owned != c.Owned || owned && (owner.ActorPID != c.OwnerPID || owner.ActorStart != c.OwnerStart || !owner.ClaimedAt.Equal(c.ClaimedAt)) {
		return ErrSessionClaimChanged
	}
	fingerprint, err := PendingTaskFingerprint(current)
	if err != nil {
		return err
	}
	if !c.Fingerprint.Matches(fingerprint) {
		return errors.Join(ErrStaleSessionCompletion, errors.New("the task or its evidence changed after completion was requested"))
	}
	return nil
}

// FinishSessionCompletion runs under the publisher's ref lock. The
// supplied tip is the verified installation, before automatic signing.
func FinishSessionCompletion(project string, c SessionCompletion, tip string) (notes string, retErr error) {
	defer func() {
		for _, stale := range []error{ErrSessionClaimChanged, errLeaseCandidateGone, ErrTaskTakenOver, errTaskClaimedByOther, ErrTaskSandboxOwned} {
			if errors.Is(retErr, stale) {
				retErr = errors.Join(ErrStaleSessionCompletion, retErr)
				return
			}
		}
	}()
	if !c.Actor.Bound() {
		return "", ErrSessionClaimChanged
	}
	if c.Folder {
		if _, err := os.Lstat(filepath.Join(project, ".git")); tip != "" || c.Head != "" || !errors.Is(err, os.ErrNotExist) {
			return "", ErrSessionClaimChanged
		}
	} else if !forkspace.ValidObjectID(tip) || !forkspace.ValidObjectID(c.Head) {
		return "", ErrSessionClaimChanged
	}
	if c.Head != tip {
		base, err := forkspace.GitOutErr(project, "merge-base", c.Head, tip)
		var exit *exec.ExitError
		if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1 && exit.ExitCode() != 128) {
			return "", err
		}
		if err != nil || base != c.Head {
			return "", errors.Join(err, ErrStaleSessionCompletion, fmt.Errorf("the published history does not include the task's session commit %s", c.Head))
		}
	}
	task, ok, err := CurrentTask(c.Root, c.Instance.Ref.ID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errLeaseCandidateGone
	}
	if task.State == StateDone {
		instance, err := ReadTaskInstance(c.Root, task)
		if err == nil && sameTaskInstance(instance, c.Instance) && HasCompletionReceipt(c.Root, task) {
			return "", nil
		}
		return "", errors.Join(err, ErrSessionClaimChanged)
	}
	closed, err := completeTrustedTask(project, c.Root, task, completionOptions{actor: c.Actor, claimed: true, session: &c, refuse: func(record TaskOwnerRecord) error { return boxClaimRefusal(task.ID, record, c.Actor) }})
	return closed.earlierReviews(), err
}

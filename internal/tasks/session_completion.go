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

// SessionCompletion is captured by the host after flushing the session's
// output slot. A later approval is not permission to close another task or
// to supersede a changed claim. Notes and screenshots that arrive meanwhile
// do not matter: the close reads the checklist again.
type SessionCompletion struct {
	Folder            bool `json:",omitempty"`
	Root, State, Head string
	Instance          TaskInstance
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
	return SessionCompletion{Folder: folder, Root: root, State: item.State, Head: head, Instance: instance, Actor: actor, Owned: owned, ClaimedAt: owner.ClaimedAt, OwnerPID: owner.ActorPID, OwnerStart: owner.ActorStart}, unlock(nil)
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
	if !owned && c.Owned {
		// The session ended before its work landed. Its own claim still counts until somebody
		// takes the task.
		if owner, owned, err = readReleasedClaim(root, current); err != nil {
			return errors.Join(err, ErrSessionClaimChanged)
		}
	}
	if owned != c.Owned || owned && (owner.ActorPID != c.OwnerPID || owner.ActorStart != c.OwnerStart || !owner.ClaimedAt.Equal(c.ClaimedAt)) {
		return ErrSessionClaimChanged
	}
	return nil
}

// Current reports whether the task still waits for this completion: nobody
// closed, freed or took it since, and nobody works on it under a lease now.
func (c SessionCompletion) Current() bool {
	task, ok, err := CurrentTask(c.Root, c.Instance.Ref.ID)
	return err == nil && ok && c.check(c.Root, task) == nil && observeTaskLease(task, time.Now()).State == leaseUnleased
}

// TaskAbandoned reports whether id is a task that is in progress with nobody
// on it. A loop holds its task by the lease alone. found is false when root has no such task.
func TaskAbandoned(root, id string) (abandoned, found bool) {
	task, ok, err := CurrentTask(root, id)
	if err != nil || !ok {
		return false, false
	}
	owner, owned, err := ReadTaskClaim(root, id)
	return task.State == StateInProgress && err == nil && (!owned || owner.Kind == TaskOwnerHuman && !ownerProcessLive(owner)) &&
		observeTaskLease(task, time.Now()).State == leaseUnleased, true
}

// FinishSessionCompletion runs under the publisher's ref lock. The
// supplied tip is the verified installation, before automatic signing.
func FinishSessionCompletion(project string, c SessionCompletion, tip string) (string, error) {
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
			return "", fmt.Errorf("the published history does not include the task's session commit %s", c.Head)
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

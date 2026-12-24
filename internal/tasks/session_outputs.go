package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ErrSessionClaimChanged means a session has conclusively lost a claim.
var ErrSessionClaimChanged = errors.New("session task claim changed")

// A session can hold several claims, acquire more and give them up while
// the same editor stays open. Pin each folder for that claim only. Unlike
// a loop lease the claim can be displaced between any two tool calls.
type SessionOutputs struct {
	root, id            string
	actor               ClaimActor
	claimed             time.Time
	queue, task, source *os.Root
	out                 *TaskOutputs
}

func (s *SessionOutputs) locked(fn func() error) error {
	owner, unlock, err := lockLeaseThenOwner(s.root, s.id)
	if err != nil {
		return err
	}
	record, ok, earlier, err := owner.readClaim()
	if err != nil {
		return unlock(err)
	}
	if !ok || earlier || !sameClaimant(record, s.actor) || !s.claimed.IsZero() && !s.claimed.Equal(record.ClaimedAt) {
		return unlock(fmt.Errorf("%s: %w", s.id, ErrSessionClaimChanged))
	}
	s.claimed = record.ClaimedAt
	return unlock(fn())
}

// PrepareSessionOutputs accepts only a filtered draft supplied by the host.
// The callback copies after the claimed task and queue have been pinned.
func PrepareSessionOutputs(root, id string, actor ClaimActor, copyDraft func() (string, func(string) error, error)) (*SessionOutputs, error) {
	if !actor.Bound() {
		return nil, errors.New("session outputs require a bound owner")
	}
	s := &SessionOutputs{root: root, id: id, actor: actor}
	err := s.locked(func() error {
		var err error
		s.queue, err = openQueueRoot(root)
		if err != nil {
			return err
		}
		s.task, err = openProjectedTask(s.queue, StateInProgress, id)
		if err != nil {
			return err
		}
		verify := func() error { return checkAssignmentDirs(root, id, StateInProgress, s.queue, s.task) }
		if err := verify(); err != nil {
			return err
		}
		dir, check, err := copyDraft()
		if err != nil {
			return err
		}
		s.source, _, err = openProjectionRoot(dir)
		if err != nil {
			return err
		}
		s.out, err = prepareOutputs(dir, s.task, check, verify)
		if err == nil {
			s.out.source = s.source
		}
		return err
	})
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

// Flush shares the worker's filtered output comparison, staged writes and
// conflict handling. The owner and lease locks last only for publication.
func (s *SessionOutputs) Flush(completing bool) error {
	if s.out == nil {
		return errors.New("task output session ended")
	}
	return s.locked(func() error {
		if err := s.out.verify(); err != nil {
			return err
		}
		return s.out.flush(completing)
	})
}
func (s *SessionOutputs) Close() error {
	if s.out != nil {
		s.out.Seal()
		s.out = nil
	}
	var err error
	for _, root := range []*os.Root{s.source, s.task, s.queue} {
		if root != nil {
			err = errors.Join(err, root.Close())
		}
	}
	s.source, s.task, s.queue = nil, nil, nil
	return err
}

// SessionOutputClaims finds claims made by or adopted into this process.
// Only the active state matters. Avoid scanning the archive on every call.
func SessionOutputClaims(root string, actor ClaimActor) ([]string, error) {
	queue, err := openQueueRoot(root)
	if err != nil {
		return nil, err
	}
	defer queue.Close()
	active, err := openRealSubroot(queue, StateInProgress)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer active.Close()
	entries, err := readStateEntries(active)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		item, ok, err := parseTaskEntry(active, filepath.Join(root, StateInProgress), e.Name(), StateInProgress)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !ok || item.NeedsHost != "" {
			continue
		}
		record, owned, earlier, err := claimOf(ReadTaskOwnerRecord(root, item.ID))
		if err != nil {
			return nil, err
		}
		if owned && !earlier && sameClaimant(record, actor) {
			ids = append(ids, item.ID)
		}
	}
	return ids, nil
}

func (s *SessionOutputs) Check() error {
	if s.out == nil {
		return errors.New("task output session ended")
	}
	return s.locked(s.out.verify)
}

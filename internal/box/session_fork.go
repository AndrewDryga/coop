package box

import (
	"errors"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// The canonical project owns activity, history and runtime cleanup.
// Only the workspace the user opened may receive edits and commits.
type sessionFork struct {
	Project string
	ID      forkspace.Identity
	Owner   string
}

func (s *sessionBinding) checkWorkspace(ws string) error {
	repo, id, err := forkspace.ResolveProjectBinding(ws)
	if err != nil {
		return err
	}
	if id == nil && s.Fork == (sessionFork{}) {
		return nil
	}
	if id == nil || s.Fork.ID != *id || s.Fork.Project != repo || s.Fork.Owner == "" {
		return errors.New("fork session belongs to a different workspace generation")
	}
	return nil
}

func (s *sessionBinding) lockWorkspace(ws string) (func(), error) {
	if s.Fork == (sessionFork{}) {
		return func() {}, s.checkWorkspace(ws)
	}
	release, ok := forkspace.TryLockState(s.Fork.Project, s.Fork.ID.Name)
	if !ok {
		return nil, errors.New("fork is busy, retry this update when it is free")
	}
	if err := s.checkWorkspace(ws); err != nil {
		release()
		return nil, err
	}
	if err := forkspace.RequireNoWorkspaceReservationLocked(s.Fork.Project, s.Fork.ID); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func resolveSessionFork(spec RunSpec) (sessionFork, error) {
	var fork sessionFork
	switch spec.ActivityKind {
	case forkspace.ExecutionForkInteractive, forkspace.ExecutionForkACP:
		if spec.TaskTools != nil || spec.ForkName == "" || spec.ForkOwner == "" || spec.ForkGeneration == "" {
			return fork, ErrHostFilesChanged
		}
		fork = sessionFork{Project: spec.ActivityRepo, ID: forkspace.Identity{Name: spec.ForkName, Generation: forkspace.Generation(spec.ForkGeneration)}, Owner: spec.ForkOwner}
	case forkspace.ExecutionInteractive, forkspace.ExecutionACP:
		if spec.ActivityRepo != spec.Repo || spec.ForkName != "" || spec.ForkGeneration != "" || spec.ForkOwner != "" {
			return fork, ErrHostFilesChanged
		}
	default:
		return fork, ErrHostFilesChanged
	}
	s := sessionBinding{Fork: fork}
	if err := s.checkWorkspace(spec.Repo); err != nil {
		return fork, err
	}
	if fork.Project != "" {
		release, err := s.lockWorkspace(spec.Repo)
		if err != nil {
			return fork, err
		}
		defer release()
		return fork, forkspace.EnsurePrivateObjectsLocked(fork.Project, fork.ID)
	}
	return fork, nil
}

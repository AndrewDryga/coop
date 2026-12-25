package taskmcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/tasks"
)

// Host-only callbacks. A task request can select an existing task through
// the normal authority checks, never its workspace path or a mount.
type sessionFiles struct {
	prepare   func(root, id string) (string, func(string) error, error)
	refresh   func(map[string]string, []string) error
	active    map[string]*tasks.SessionOutputs
	slots     map[string]string
	completed []string
	retained  error
	pending   map[string]bool
}

// DeferSessionCompletion is set by the host before the task channel
// starts. The callback persists an intent outside the writable checkout.
func (s *Server) DeferSessionCompletion(repo string, folder bool, save func(tasks.SessionCompletion) error, previous ...tasks.SessionCompletion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authority.Session == nil || s.retired || s.sessionFiles != nil || s.sessionClose != nil || repo == "" || save == nil {
		return errors.New("invalid private task session")
	}
	s.folderSession = folder
	s.privateRepo, s.sessionClose, s.pending = repo, save, map[string]bool{}
	for _, c := range previous {
		s.pending[filepath.Join(c.Root, c.Instance.Ref.ID)] = true
	}
	return nil
}

// SynchronizeEditorTasks is installed before starting the task channel.
// A spare can predate completions accepted by the active provider.
func (s *Server) SynchronizeEditorTasks(guard func() ([]json.RawMessage, func(), error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionClose == nil || s.sessionGuard != nil || s.sessionFiles != nil || s.retired || guard == nil {
		return errors.New("invalid editor task session")
	}
	s.sessionGuard = guard
	return nil
}

func (s *Server) refreshPending() (func(), error) {
	requests, unlock, err := s.sessionGuard()
	if err != nil {
		return nil, err
	}
	for _, body := range requests {
		var c tasks.SessionCompletion
		if err := json.Unmarshal(body, &c); err != nil {
			unlock()
			return nil, err
		}
		key := filepath.Join(c.Root, c.Instance.Ref.ID)
		if !s.pending[key] {
			s.pending[key] = true
			if fs := s.sessionFiles; fs != nil {
				fs.release(key)
			}
		}
	}
	return unlock, nil
}

func (s *Server) SessionQueues() ([]string, error) {
	if s.authority.Session == nil {
		return nil, nil
	}
	a := s.authority
	if err := tasks.PrepareSessionQueues(a.Workspace, a.QueueRoots); err != nil {
		return nil, err
	}
	return slices.Clone(a.QueueRoots), nil
}

func (s *Server) StartSessionOutputs(prepare func(root, id string) (string, func(string) error, error), refresh func(map[string]string, []string) error) (func() error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.authority
	if a.Session == nil || s.retired || s.sessionFiles != nil {
		return nil, errors.New("task session is unavailable")
	}
	if s.sessionGuard != nil {
		unlock, err := s.refreshPending()
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	release, err := tasks.PinQueues(a.Workspace, a.QueueRoots)
	if err != nil {
		return nil, err
	}
	defer release()
	fs := &sessionFiles{pending: s.pending, prepare: prepare, refresh: refresh, active: map[string]*tasks.SessionOutputs{}, slots: map[string]string{}}
	if err := fs.sync(a); err != nil {
		return nil, errors.Join(err, fs.close(false))
	}
	s.sessionFiles = fs
	return func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.sessionFiles != fs {
			return errors.New("task session changed")
		}
		if s.sessionGuard != nil {
			unlock, err := s.refreshPending()
			if err != nil {
				s.sessionFiles = nil
				return errors.Join(err, fs.close(false))
			}
			defer unlock()
		}
		s.sessionFiles = nil
		if s.retired {
			return errors.Join(errors.New("task session ended before saving its files"), fs.close(false))
		}
		release, err := tasks.PinQueues(a.Workspace, a.QueueRoots)
		if err != nil {
			return errors.Join(err, fs.close(false))
		}
		defer release()
		return fs.close(true)
	}, nil
}

func (fs *sessionFiles) close(save bool) error {
	err := fs.retained
	for _, out := range fs.active {
		if save {
			err = errors.Join(err, out.Flush(false))
		}
		err = errors.Join(err, out.Close())
	}
	return err
}

// Discover adopted editor claims as well as tasks claimed on this connection.
// A disappeared or displaced owner leaves a private recovery copy. A fresh
// claim never inherits the old writer's descriptors.
func (fs *sessionFiles) sync(a Authority) error {
	for key, out := range fs.active {
		if err := out.Check(); errors.Is(err, tasks.ErrSessionClaimChanged) {
			fs.retained = errors.Join(fs.retained, err, out.Close())
			delete(fs.active, key)
			delete(fs.slots, key)
		}
	}
	var attachErr error
	for _, root := range a.QueueRoots {
		ids, err := tasks.SessionOutputClaims(root, *a.Session)
		if err != nil {
			return err
		}
		for _, id := range ids {
			key := filepath.Join(root, id)
			if fs.active[key] != nil || fs.pending[key] {
				continue
			}
			var dir string
			out, err := tasks.PrepareSessionOutputs(root, id, *a.Session, func() (string, func(string) error, error) {
				draft, check, err := fs.prepare(root, id)
				dir = draft
				return draft, check, err
			})
			if err != nil {
				attachErr = errors.Join(attachErr, err)
				continue
			}
			fs.active[key] = out
			fs.slots[key] = filepath.Base(dir)
		}
	}
	if err := fs.refresh(fs.slots, fs.completed); err != nil {
		return errors.Join(attachErr, err)
	}
	fs.completed = nil
	return attachErr
}

func (s *Server) saveClaimFiles(loc located, completing bool) *toolResult {
	if fs := s.sessionFiles; fs != nil {
		if out := fs.active[filepath.Join(loc.root, loc.item.ID)]; out != nil {
			if err := out.Flush(completing); err != nil {
				return refusal(fmt.Sprintf("save task files for %s: %v", loc.item.ID, err))
			}
		}
	}
	return nil
}

func (s *Server) endClaimFiles(loc located, done bool) {
	if fs := s.sessionFiles; fs != nil {
		key := filepath.Join(loc.root, loc.item.ID)
		if done {
			fs.completed = append(fs.completed, key)
		}
		fs.release(key)
	}
}

func (fs *sessionFiles) release(key string) {
	if out := fs.active[key]; out != nil {
		fs.retained = errors.Join(fs.retained, out.Close())
		delete(fs.active, key)
		delete(fs.slots, key)
	}
}

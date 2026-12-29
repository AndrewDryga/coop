package box

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"golang.org/x/sys/unix"
)

// The queue controller owns the intent format and verifies its claim,
// evidence and history. The checkout owns durability and ordering.
// Keep this file next to the journal, outside every writable mount.
const sessionTasksFile = "task-requests.json"
const sessionTasksLimit = 4 << 20

func (e *sourceEdits) sessionTasks() ([]json.RawMessage, error) {
	var requests []json.RawMessage
	body, err := forkspace.ReadRecord(filepath.Join(e.stage.Name(), sessionTasksFile), "session task requests", sessionTasksLimit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &requests); err != nil {
		return nil, err
	}
	return requests, nil
}

// SessionTaskWriter is taken before Run. Task tools serialize calls
// while Run owns the checkout lock. A stopped or rotated stage cannot
// submit requests for a later command.
func (g *GateCheckout) SessionTaskWriter() (func(json.RawMessage) error, []json.RawMessage, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.edits == nil || g.draft.record.Session == nil || len(g.draft.record.Session.Queues) == 0 {
		return nil, nil, ErrHostFilesChanged
	}
	e := g.draft.edits
	previous, err := e.sessionTasks()
	if err != nil {
		return nil, nil, err
	}
	return func(request json.RawMessage) error {
		if !gateDirectoryMatches(e.stage.Name(), e.stage) || !json.Valid(request) {
			return ErrHostFilesChanged
		}
		if _, err := e.readPublication(); !errors.Is(err, os.ErrNotExist) {
			return ErrPendingSession
		}
		requests, err := e.sessionTasks()
		if err != nil {
			return err
		}
		data, err := json.Marshal(append(requests, request))
		if err != nil || len(data) > sessionTasksLimit {
			return errors.Join(err, errors.New("too many pending session tasks"))
		}
		return config.WriteFileAtomicMode(filepath.Join(e.stage.Name(), sessionTasksFile), data, 0600)
	}, previous, nil
}

// EditorTaskGuard serializes tool calls and evidence flushes across warm
// providers. Each starts with the current set of sealed tasks. It is taken
// before Run because the foreground process then holds the checkout lock.
func (g *GateCheckout) EditorTaskGuard() (func() ([]json.RawMessage, func(), error), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || !g.draft.borrowed || g.draft.edits == nil {
		return nil, ErrHostFilesChanged
	}
	e := g.draft.edits
	return func() ([]json.RawMessage, func(), error) {
		fd, err := unix.Openat(int(e.stage.Fd()), "task-requests.lock", unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_RDWR, 0600)
		if err != nil {
			return nil, nil, err
		}
		closeLock := func() { _ = unix.Close(fd) }
		if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
			closeLock()
			return nil, nil, err
		}
		requests, err := e.sessionTasks()
		if err != nil {
			closeLock()
			return nil, nil, err
		}
		return requests, closeLock, nil
	}, nil
}

type sessionCompletionKey struct{}
type SessionCompletionHandler func(repo, tip string, queues []string, request json.RawMessage) error

// WithSessionCompletions supplies the host's queue authority to both
// immediate publication and an approval in another process.
func WithSessionCompletions(ctx context.Context, finish SessionCompletionHandler) context.Context {
	return context.WithValue(ctx, sessionCompletionKey{}, finish)
}

// UnfinishedTask is a completion request whose commit landed while its task
// could not be closed. Saving it lets the session go on and say why.
type UnfinishedTask struct {
	Request json.RawMessage
	Reason  string
}

func (p localPublication) tasksFinished() bool {
	return len(p.TaskResults) == len(p.TaskRequests) && !slices.Contains(p.TaskResults, false)
}

// unfinished lists the requests this update kept with a reason.
func (p localPublication) unfinished() []UnfinishedTask {
	var out []UnfinishedTask
	if len(p.TaskReasons) != len(p.TaskRequests) {
		return nil
	}
	for i, reason := range p.TaskReasons {
		if reason != "" {
			out = append(out, UnfinishedTask{p.TaskRequests[i], reason})
		}
	}
	return out
}

// UnfinishedTasks lists the completions the last update could not apply.
func (g *GateCheckout) UnfinishedTasks() ([]UnfinishedTask, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, err := g.draft.edits.readPublication()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return p.unfinished(), err
}

// landed reports an installed update that is still in the project's branch.
// Others commit on top of it at any time, and signing replaces its tip.
func (p localPublication) landed(ctx context.Context, e *sourceEdits) bool {
	host := e.roots[0].Name()
	if p.Base.Folder || p.installed(ctx, host) {
		return p.installed(ctx, host)
	}
	base, err := observeLocalBase(ctx, host)
	if err != nil || base.Checkout != p.Base.Checkout || base.Branch != p.Base.Branch || base.Unborn || !forkspace.ValidObjectID(p.Tip) {
		return false
	}
	tips := []string{p.Tip}
	if signed, err := forkspace.ReadRecord(filepath.Join(e.stage.Name(), "signed-"+p.Tip), "session signing", 64); err == nil {
		tips = append(tips, string(signed))
	}
	return slices.ContainsFunc(tips, func(tip string) bool {
		if !forkspace.ValidObjectID(tip) {
			return false
		}
		_, err := forkspace.ObserveGit(ctx, host, "merge-base", "--is-ancestor", tip, base.Head)
		return err == nil
	})
}

func (p localPublication) finishSession(ctx context.Context, e *sourceEdits) error {
	open := !p.tasksFinished() || len(p.unfinished()) != 0
	// Only the ref move itself needs the exact tip. Once the update is in,
	// its files and index are the person's again, and only its tasks remain.
	if p.Phase != "installed" || p.Base.Folder || !open || !p.landed(ctx, e) {
		if err := p.finish(ctx, e); err != nil {
			return err
		}
	}
	if !open {
		return nil
	}
	finish, ok := ctx.Value(sessionCompletionKey{}).(SessionCompletionHandler)
	if !ok || finish == nil {
		return errors.New("the Git update was applied. Reopen the session with task tools to finish its tasks")
	}
	installed, err := e.readPublication()
	if err != nil || installed.Phase != "installed" || installed.Tip != p.Tip {
		return errors.Join(err, ErrHostFilesChanged)
	}
	if len(installed.TaskResults) == 0 {
		installed.TaskResults = make([]bool, len(installed.TaskRequests))
	}
	if len(installed.TaskReasons) == 0 {
		installed.TaskReasons = make([]string, len(installed.TaskRequests))
	}
	if len(installed.TaskResults) != len(installed.TaskRequests) || len(installed.TaskReasons) != len(installed.TaskRequests) {
		return ErrHostFilesChanged
	}
	for i, request := range installed.TaskRequests {
		if installed.TaskResults[i] && installed.TaskReasons[i] == "" {
			continue
		}
		if !installed.landed(ctx, e) {
			return ErrHostFilesChanged
		}
		installed.TaskReasons[i] = ""
		if err := finish(e.roots[0].Name(), installed.Tip, slices.Clone(e.views), request); err != nil {
			if ctx.Err() != nil {
				return err
			}
			// The commit is in the project. A task that cannot close must
			// not lock the session with it: keep the request and say why.
			installed.TaskReasons[i] = err.Error()
		}
		installed.TaskResults[i] = true
		if err := installed.save(e); err != nil {
			return err
		}
	}
	return nil
}

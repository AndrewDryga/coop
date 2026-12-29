package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// taskCloseRetries bounds how often co:op itself tries again to close a task
// after a failure that can pass, such as another process holding its lease.
const taskCloseRetries = 20

// PassingFailure is a failed task close that can succeed later unchanged.
type PassingFailure struct{ Err error }

func (f PassingFailure) Error() string { return f.Err.Error() }
func (f PassingFailure) Unwrap() error { return f.Err }

// UnfinishedTask is a completion request whose commit landed while its task
// could not be closed. Saving it lets the session go on and say why.
type UnfinishedTask struct {
	Request json.RawMessage
	Reason  string
	Retries int `json:",omitempty"` // attempts left for co:op itself, none after a refusal
	// Where the commit landed, for the next attempt.
	Base localGitBase `json:",omitzero"`
	Tips []string     `json:",omitempty"`
}

// close tries again. It never closes a task whose commit is not in the
// project's branch, and waits while another branch is checked out.
func (t *UnfinishedTask) close(ctx context.Context, e *sourceEdits, finish SessionCompletionHandler) (closed bool, err error) {
	host := e.roots[0].Name()
	there, gone := landing(ctx, host, t.Base, t.Tips)
	if gone {
		t.Reason, t.Retries = goneCommit(t.Tips), 0
	}
	if !there {
		return false, nil
	}
	if err := finish(host, t.Tips[0], slices.Clone(e.views), t.Request); err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		t.Reason, t.Retries = err.Error(), retriesAfter(err, t.Retries)
		return false, nil
	}
	return true, nil
}

func retriesAfter(err error, left int) int {
	if !errors.As(err, new(PassingFailure)) {
		return 0
	}
	return max(left-1, 0)
}

// retryTasks tries again to close what earlier updates of this session left
// open for a reason that can pass.
func (d *workerDraft) retryTasks(ctx context.Context) error {
	finish, ok := ctx.Value(sessionCompletionKey{}).(SessionCompletionHandler)
	if !ok || finish == nil {
		return nil
	}
	for i := 0; i < len(d.record.Unfinished); {
		task := d.record.Unfinished[i]
		if task.Retries == 0 {
			i++
			continue
		}
		before := task
		closed, err := task.close(ctx, d.edits, finish)
		if err != nil {
			return err
		}
		left := slices.Clone(d.record.Unfinished)
		if closed {
			left = slices.Delete(left, i, i+1)
		} else {
			left[i] = task
			i++
		}
		if closed || task.Reason != before.Reason || task.Retries != before.Retries {
			d.record.Unfinished = left
			if err := d.write(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p localPublication) tasksFinished() bool {
	return len(p.TaskResults) == len(p.TaskRequests) && !slices.Contains(p.TaskResults, false)
}

// unfinished lists the requests this update kept with a reason. tips are the
// names of its commit.
func (p localPublication) unfinished(tips []string) []UnfinishedTask {
	var out []UnfinishedTask
	if len(p.TaskReasons) != len(p.TaskRequests) {
		return nil
	}
	for i, reason := range p.TaskReasons {
		if reason != "" {
			task := UnfinishedTask{Request: p.TaskRequests[i], Reason: reason, Base: p.Base, Tips: tips}
			if i < len(p.TaskRetries) {
				task.Retries = p.TaskRetries[i]
			}
			out = append(out, task)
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
	return p.unfinished(p.tips(g.draft.edits)), err
}

// tips are the names the published commit can have in the project: its own,
// and that of its signed copy.
func (p localPublication) tips(e *sourceEdits) []string {
	tips := []string{p.Tip}
	if signed, err := forkspace.ReadRecord(filepath.Join(e.stage.Name(), "signed-"+p.Tip), "session signing", 64); err == nil {
		tips = append(tips, string(signed))
	}
	return tips
}

func goneCommit(tips []string) string {
	return fmt.Sprintf("its commit %.12s is no longer in your branch, as after an amend or a reset", tips[0])
}

// landing looks for a published commit in the project's branch. Others commit
// on top of it at any time, and signing replaces it. gone means that the
// person took it out of that branch. Neither is true when that cannot be told
// now, as with another branch checked out.
func landing(ctx context.Context, host string, base localGitBase, tips []string) (there, gone bool) {
	if len(tips) == 0 {
		return false, false
	}
	if base.Folder {
		return tips[0] == "" && base.sameFolder(host), false
	}
	now, err := observeLocalBase(ctx, host)
	if err != nil || now.Checkout != base.Checkout || now.Branch != base.Branch {
		return false, false
	}
	if now.Unborn && base.Unborn && tips[0] == base.Head {
		return true, false // nothing was committed on either side
	}
	exit := new(exec.ExitError)
	for _, tip := range tips {
		if !forkspace.ValidObjectID(tip) {
			continue
		}
		if _, err := forkspace.ObserveGit(ctx, host, "merge-base", "--is-ancestor", tip, now.Head); err == nil {
			return true, false
		} else if ctx.Err() != nil || !errors.As(err, &exit) {
			return false, false
		} else if exit.ExitCode() != 1 {
			// Git can have removed a commit that nothing names any more.
			if _, err := forkspace.ObserveGit(ctx, host, "cat-file", "-e", tip+"^{commit}"); err == nil || ctx.Err() != nil || !errors.As(err, &exit) {
				return false, false
			}
		}
	}
	return false, true
}

func (p localPublication) finishSession(ctx context.Context, e *sourceEdits) error {
	open := !p.tasksFinished() || len(p.unfinished(nil)) != 0
	there, gone := false, false
	if p.Phase == "installed" {
		there, gone = landing(ctx, e.roots[0].Name(), p.Base, p.tips(e))
	}
	if gone {
		return p.commitGone(e)
	}
	// Only the ref move itself needs the exact tip. Once the update is in,
	// its files and index are the person's again, and only its tasks remain.
	if p.Base.Folder || !there {
		if err := p.finish(ctx, e); err != nil {
			return err
		}
	}
	if !open {
		return nil
	}
	return p.finishTasks(ctx, e, false)
}

func (p localPublication) finishTasks(ctx context.Context, e *sourceEdits, retryOnly bool) error {
	finish, ok := ctx.Value(sessionCompletionKey{}).(SessionCompletionHandler)
	if !ok || finish == nil {
		return errors.New("the Git update was applied. Reopen the session with task tools to finish its tasks")
	}
	installed, err := e.readPublication()
	if err != nil || installed.Phase != "installed" || installed.Tip != p.Tip {
		return errors.Join(err, ErrHostFilesChanged)
	}
	if err := installed.countTasks(); err != nil {
		return err
	}
	for i, request := range installed.TaskRequests {
		if installed.TaskResults[i] && (installed.TaskReasons[i] == "" || retryOnly && installed.TaskRetries[i] == 0) {
			continue
		}
		if there, gone := landing(ctx, e.roots[0].Name(), installed.Base, installed.tips(e)); gone {
			return installed.commitGone(e)
		} else if !there {
			return ErrHostFilesChanged
		}
		left := installed.TaskRetries[i]
		if !installed.TaskResults[i] {
			left = taskCloseRetries + 1
		}
		installed.TaskReasons[i], installed.TaskRetries[i] = "", 0
		if err := finish(e.roots[0].Name(), installed.Tip, slices.Clone(e.views), request); err != nil {
			if ctx.Err() != nil {
				return err
			}
			// The commit is in the project. A task that cannot close must
			// not lock the session with it: keep the request and say why.
			installed.TaskReasons[i], installed.TaskRetries[i] = err.Error(), retriesAfter(err, left)
		}
		installed.TaskResults[i] = true
		if err := installed.save(e); err != nil {
			return err
		}
	}
	return nil
}

// countTasks gives every request a result, a reason and its retries.
func (p *localPublication) countTasks() error {
	n := len(p.TaskRequests)
	if len(p.TaskResults) == 0 {
		p.TaskResults = make([]bool, n)
	}
	if len(p.TaskReasons) == 0 {
		p.TaskReasons = make([]string, n)
	}
	if len(p.TaskRetries) == 0 {
		p.TaskRetries = make([]int, n)
	}
	if len(p.TaskResults) != n || len(p.TaskReasons) != n || len(p.TaskRetries) != n {
		return ErrHostFilesChanged
	}
	return nil
}

// commitGone settles an update whose commit the person took out of the
// branch, so that the session goes on. Its open tasks stay open.
func (p localPublication) commitGone(e *sourceEdits) error {
	if err := p.countTasks(); err != nil {
		return err
	}
	changed, reason := false, goneCommit(p.tips(e))
	for i := range p.TaskRequests {
		if p.TaskResults[i] && (p.TaskReasons[i] == "" || p.TaskReasons[i] == reason) {
			continue
		}
		p.TaskResults[i], p.TaskReasons[i], p.TaskRetries[i], changed = true, reason, 0, true
	}
	if !changed {
		return nil
	}
	return p.save(e)
}

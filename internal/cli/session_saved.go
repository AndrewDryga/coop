package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// An editor that restarts parks its checkout for a moment. Leave a checkout
// that no publication has tried yet to its own session for this long.
const savedSessionRest = 2 * time.Minute

// savedSessionLimit bounds a retry that something waits for.
const savedSessionLimit = time.Minute

// retrySavedSessions publishes again what stopped sessions of this project
// could not, and closes the tasks they finished. Each attempt has every check
// of the first one. What still cannot land keeps its reason for coop status.
func (a *app) retrySavedSessions(ctx context.Context, repo string, skip func(key string) bool) {
	saved, err := box.SavedWorks(ctx, repo)
	if err != nil {
		return
	}
	tried := map[string]bool{}
	for _, work := range saved {
		if ctx.Err() != nil {
			return
		}
		switch {
		case tried[work.Key], work.Approval, work.Offered, work.Refused, skip != nil && skip(work.Key):
			continue
		case !work.Landed && work.Reason == "" && time.Since(work.Updated) < savedSessionRest:
			continue
		}
		tried[work.Key] = true
		if commits, err := a.publishSavedSession(ctx, repo, work.Key); err == nil && commits.Base != commits.Tip {
			ui.Note("Published the saved commits of session checkout %s", work.Key)
		}
	}
}

// publishSavedSession makes one attempt to land what a stopped session left.
func (a *app) publishSavedSession(ctx context.Context, repo, key string) (commits box.SessionCommits, err error) {
	g, err := box.OpenSavedSession(ctx, a.cfg, a.rt, repo, key)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = box.NoteSavedSession(repo, key, err)
		}
		return commits, err
	}
	defer func() { err = errors.Join(err, g.Close()) }()
	if commits, err = a.publishStoppedSession(ctx, repo, g); err != nil {
		return commits, err
	}
	a.signSession(repo, commits)
	return commits, nil
}

// publishCheckout is coop shell --publish-checkout ID: the same attempt now,
// for one checkout, with its result.
func (a *app) publishCheckout(args []string) (int, error) {
	if len(args) != 1 {
		return 2, &ui.UsageError{
			Headline: "Choose one saved checkout to publish",
			Rows:     [][2]string{{"Usage:", "coop shell --publish-checkout ID"}, {"List checkouts:", "coop shell --list-checkouts"}},
		}
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	commits, err := a.publishSavedSession(ctx, repo, args[0])
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return 1, errors.New("this checkout is in use")
	}
	if err != nil {
		return 1, err
	}
	left, err := statusSavedWorkOf(repo)
	if err != nil {
		return 1, err
	}
	for _, work := range left {
		if work.Checkout == args[0] && work.Landed && work.Reason != "" {
			return 1, fmt.Errorf("the commits are in the project, but %s stayed open: %s", ui.SafeInline(work.Tasks[0].ID), work.Reason)
		}
	}
	if commits.Base == commits.Tip {
		ui.Note("Nothing was left to publish")
	} else {
		ui.Note("Published the saved commits")
	}
	return 0, nil
}

// startSavedRetries retries in the background: now, and after each of this
// editor's own publications, because one may have removed the obstacle.
func (a *app) startSavedRetries(ctx context.Context) {
	s := a.editor
	if s == nil || s.fork != nil || a.cfg == nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	kicks, done := make(chan struct{}, 1), make(chan struct{})
	kicks <- struct{}{}
	s.retrySaved = func() {
		select {
		case kicks <- struct{}{}:
		default:
		}
	}
	s.stopRetries = sync.OnceFunc(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-kicks:
				a.retrySavedSessions(ctx, s.project, s.ownCheckout)
			}
		}
	}()
}

func (s *editorSession) ownCheckout(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.key == key
}

// statusSavedWork is work of a stopped session that is not in the project, or
// a finished task co:op could not close after its commits landed.
type statusSavedWork struct {
	Checkout  string    `json:"checkout"` // coop shell --publish-checkout tries it now
	UpdatedAt time.Time `json:"updated_at"`
	// Reason is why the last attempt failed. Empty before the first one.
	Reason string `json:"reason,omitempty"`
	// Approval: it waits for coop approve.
	Approval bool `json:"approval,omitempty"`
	// Landed: the commits are in the project and only the task is open.
	Landed bool              `json:"landed,omitempty"`
	Tasks  []statusSavedTask `json:"tasks"`
}

// statusSavedTask names a task. Queue is empty when only a commit names it.
type statusSavedTask struct {
	Queue string `json:"queue,omitempty"`
	ID    string `json:"id"`
	// Finished: the session asked co:op to complete it.
	Finished bool `json:"finished,omitempty"`
}

func statusSavedWorkOf(repo string) ([]statusSavedWork, error) {
	saved, err := box.SavedWorks(context.Background(), repo)
	if err != nil {
		return nil, err
	}
	var out []statusSavedWork
	for _, work := range saved {
		row := statusSavedWork{Checkout: work.Key, UpdatedAt: work.Updated.UTC(), Reason: work.Reason, Approval: work.Approval, Landed: work.Landed, Tasks: []statusSavedTask{}}
		for _, request := range work.Requests {
			var intent tasks.SessionCompletion
			if json.Unmarshal(request, &intent) != nil || intent.Instance.Ref.ID == "" {
				continue
			}
			if work.Landed {
				// Someone may have closed or dropped it since.
				item, ok, err := tasks.CurrentTask(intent.Root, intent.Instance.Ref.ID)
				if err != nil || !ok || item.State != tasks.StateInProgress {
					continue
				}
			}
			row.Tasks = append(row.Tasks, statusSavedTask{Queue: intent.Root, ID: intent.Instance.Ref.ID, Finished: true})
		}
		for _, id := range work.Tasks {
			if !slices.ContainsFunc(row.Tasks, func(t statusSavedTask) bool { return t.ID == id }) {
				row.Tasks = append(row.Tasks, statusSavedTask{ID: id})
			}
		}
		if !work.Landed || len(row.Tasks) != 0 {
			out = append(out, row)
		}
	}
	return out, nil
}

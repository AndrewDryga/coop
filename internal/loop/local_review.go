package loop

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// The verdict is inert until publication of exactly these commits. Keep
// this record outside the draft, including when approval ends the run.
type localReviewResult struct {
	Base, Branch, State, HostState, Parent, Tip, Installed string
	Subjects                                               []tasks.CompletionFingerprint
	Output, Session                                        string
	Target                                                 agents.Target
	Concurrent                                             []string
}

type localReviewer struct {
	saved    *localReviewResult
	subjects []reviewSubjectSnapshot
}

func (c *Control) startLocalReview(ctx context.Context, repo, activity string, hosts, subjects []string, snapshots []reviewSubjectSnapshot, plan *tasks.PendingReviewPlan, original reviewSourceSnapshot) (*forkReviewAttempt, error) {
	stage, _, _ := strings.Cut(activity, ": ")
	stage, _, _ = strings.Cut(stage, " part ")
	key, err := json.Marshal([]any{stage, hosts, subjects, plan})
	if err != nil {
		return nil, err
	}
	g, err := box.OpenLocalReviewer(ctx, c.cfg, c.rt, repo, original.head, fmt.Sprintf("%x", sha256.Sum256(key)), hosts, subjects)
	if err != nil {
		return nil, err
	}
	refuse := func(err error) (*forkReviewAttempt, error) { return nil, errors.Join(err, g.ParkWorker()) }
	a := &forkReviewAttempt{gate: g, queues: slices.Clone(hosts), original: original, plan: plan, local: &localReviewer{subjects: snapshots}}
	data, base, _, err := g.LocalCompletion()
	if err != nil {
		return refuse(err)
	}
	a.start, err = snapshotReviewSource(g.Dir())
	if err != nil {
		return refuse(err)
	}
	if len(data) == 0 {
		if a.start.head != base || original.head != base || a.start.branch != original.branch {
			return refuse(errReviewSourceChanged)
		}
		return a, nil
	}
	// Retire only an unstarted decision. If publication has already
	// touched the branch or files, its journal still owns recovery.
	stale := func(reason error) (*forkReviewAttempt, error) {
		if err := g.ForgetLocalCompletion(ctx, true); err != nil {
			return refuse(errors.Join(reason, err))
		}
		remaining, _, _, err := g.LocalCompletion()
		if err == nil && len(remaining) == 0 {
			err = g.ArchiveLocalWorker()
			if err == nil {
				reason = fmt.Errorf("%w, kept the private review at %s", reason, g.Dir())
			}
		}
		return refuse(errors.Join(reason, err))
	}
	var r localReviewResult
	if err := json.Unmarshal(data, &r); err != nil || base != r.Base || original.branch != r.Branch || a.start.head != r.Tip || a.start.branch != r.Branch ||
		len(r.Subjects) != len(snapshots) {
		return refuse(errors.Join(err, errReviewSourceChanged))
	}
	if original.head != r.Parent && original.head != r.Installed {
		return stale(errReviewSourceChanged)
	}
	for i, s := range snapshots {
		if !r.Subjects[i].Matches(s.fingerprint) {
			return stale(errors.New("the reviewed task changed while its update was waiting"))
		}
	}
	if original.trackedState != r.HostState && !g.ReviewInstallInProgress() {
		return stale(errReviewSourceChanged)
	}
	a.original.trackedState = r.HostState
	a.start.head, a.start.trackedState = base, r.State
	a.local.saved = &r
	return a, nil
}

func (a *forkReviewAttempt) installLocal(ctx context.Context, c *Control, repo, base string, run reviewRunResult) error {
	g := a.gate
	if err := g.StopLocalReviewer(); err != nil {
		return err
	}
	commits, err := validateReviewSourceAfterConcurrent(g.Dir(), a.start, nil, base, loopcfg.ReviewWritesRepo)
	if err != nil {
		return err
	}
	r := a.local.saved
	if r == nil {
		// The review completion window identifies concurrent host work.
		// Do not attribute any unreceipted host commit to this reviewer.
		extra, err := validateReviewSourceAfterConcurrent(repo, a.original, run.concurrent, base, loopcfg.ReviewWritesRepo)
		if err != nil || len(extra) > 0 {
			return errors.Join(err, errReviewSourceChanged)
		}
	}
	if len(commits) == 0 {
		if r != nil {
			return errReviewSourceChanged
		}
		a.installed = true
		return nil
	}
	tip := commits[len(commits)-1]
	parent, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	release, _, err := tasks.EnterRefAuthorityWindow(c.cfg, repo, parent, nil)
	if err != nil {
		return err
	}
	defer release()
	if err := validateReviewSubjects(a.queues, a.local.subjects); err != nil {
		return err
	}
	if r != nil {
		parent = r.Parent
	} else {
		extra, err := validateReviewSourceAfterConcurrent(repo, a.original, run.concurrent, base, loopcfg.ReviewWritesRepo)
		if err != nil || len(extra) > 0 {
			return errors.Join(err, errReviewSourceChanged)
		}
	}
	var replay box.LocalReplay
	installed := tip
	if parent != a.start.head {
		replay, err = g.ReplayLocalCommand(ctx, parent, tip)
		if err != nil {
			return err
		}
		installed = replay.Tip()
	}
	if r == nil {
		saved := localReviewResult{Base: a.start.head, Branch: a.start.branch, State: a.start.trackedState, HostState: a.original.trackedState, Parent: parent, Tip: tip, Installed: installed, Output: run.output, Session: run.sessionID, Target: run.target, Concurrent: run.concurrent}
		for _, s := range a.local.subjects {
			saved.Subjects = append(saved.Subjects, s.fingerprint)
		}
		data, err := json.Marshal(saved)
		if err != nil {
			return err
		}
		if err = g.SaveLocalCompletion(data, parent); err != nil {
			return err
		}
		a.local.saved = &saved
	} else if r.Installed != installed || r.Tip != tip {
		return errReviewSourceChanged
	}
	if parent != a.start.head {
		err = g.PublishLocalReplay(ctx, replay)
	} else {
		err = g.PublishLocalCommand(ctx, tip)
	}
	if err != nil {
		if errors.Is(err, box.ErrLocalApproval) {
			return err
		}
		if drop := g.ForgetLocalCompletion(ctx, errors.Is(err, box.ErrLocalDeclined)); drop != nil {
			return errors.Join(err, drop)
		}
		remaining, _, _, readErr := g.LocalCompletion()
		if readErr == nil && len(remaining) == 0 {
			a.local.saved = nil
		}
		return errors.Join(err, readErr)
	}
	a.commits, err = tasks.ReviewCommits(repo, base, parent, installed, nil)
	if err != nil || len(a.commits) != len(commits) {
		return errors.Join(err, errReviewSourceChanged)
	}
	a.end, a.installed = installed, true
	return nil
}

func (a *forkReviewAttempt) closeLocal() error {
	if a.installed {
		return a.gate.Close()
	}
	if a.local.saved != nil {
		return a.gate.ParkWorker()
	}
	if err := a.gate.StopLocalReviewer(); err != nil {
		return errors.Join(err, a.gate.ParkWorker())
	}
	if err := validateReviewSource(a.gate.Dir(), a.start); err != nil {
		return errors.Join(fmt.Errorf("kept the private review at %s", a.gate.Dir()), a.gate.ArchiveLocalWorker(), a.gate.ParkWorker())
	}
	return a.gate.Close()
}

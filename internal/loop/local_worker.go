package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// A completion paused at host review is still in progress. Only the
// controller can save this record, after the ordinary completion checks.
// A restart repeats those checks without paying for another model turn.
type localCompletion struct {
	Task                tasks.TaskInstance
	Fingerprint         tasks.CompletionFingerprint
	Plan                tasks.PendingReviewPlan
	Before, Tip, Reopen string
	Left                []string
	FinalEvidence       string
	Parent, Published   string
	Custom              bool `json:",omitempty"`
	Declined            bool `json:",omitempty"`
}

type localAttempt struct {
	spec              box.RunSpec
	queue             string
	resume            *localCompletion
	parent, published string
	unfinished        error // the Git operation an earlier attempt left open, or nil
}

// errOutsideAdvance is a saved update whose project moved in a way that the loop's own receipts do
// not explain, or that touches the same files. Its checks say nothing about the new commit.
var errOutsideAdvance = errors.New("the project got other commits while a task's update waited")

func (a *forkWorkerAttempt) localWorker() bool { return a != nil && a.local != nil }

func (c *Control) beginLocalWorker(ctx context.Context, repo string, assigned tasks.QueuedTask, hosts []string, lease *tasks.TaskLease, plan tasks.PendingReviewPlan, authority tasks.NoChangeCompletionAuthority) (*forkWorkerAttempt, error) {
	if err := lease.CheckAssignment(assigned.Root, assigned.Item.ID, assigned.Item.State); err != nil {
		return nil, err
	}
	instance, err := tasks.EnsureTaskInstance(assigned.Root, assigned.Item)
	if err != nil {
		return nil, err
	}
	head, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	ref := instance.Ref
	spec := box.RunSpec{Ctx: ctx, Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionLocalLoop, ActivityTask: &forkspace.ExecutionTaskRef{QueueID: ref.QueueID, TaskID: ref.TaskID, ID: ref.ID}, Batch: true, LoopQueues: hosts, Cache: c.cfg.Cache}
	var unfinished error
	g, attempt, err := box.OpenLocalWorker(c.cfg, c.rt, spec, head, assigned.Root)
	if parked := new(box.ParkedWork); errors.Is(err, box.ErrUnfinishedDraft) && errors.As(err, &parked) {
		// Only its agent can finish that Git operation or give it up: undoing it from the host would
		// run what the box wrote in its Git settings. The agent goes on from the old commit, and its
		// result moves to the project's new one as after any other commit made meanwhile.
		head, unfinished = parked.Base, parked.Err
		g, attempt, err = box.OpenLocalWorker(c.cfg, c.rt, spec, head, assigned.Root)
	}
	if err != nil {
		return nil, err
	}
	if unfinished == nil {
		unfinished = forkspace.CheckGitPublication(g.Dir())
	}
	local := &localAttempt{spec: spec, queue: assigned.Root, unfinished: unfinished}
	a := &forkWorkerAttempt{base: head, repo: repo, source: g.Dir(), workdir: attempt.Workdir, gate: g, local: local}
	data, base, parent, err := g.LocalCompletion()
	if err != nil {
		return nil, errors.Join(err, a.park())
	}
	if parent != "" {
		a.base, local.parent = base, parent
	}
	if len(data) > 0 {
		var saved localCompletion
		if err := json.Unmarshal(data, &saved); err != nil {
			return nil, errors.Join(err, a.park())
		}
		if saved.Before != base || saved.Task.Ref != ref || !saved.Task.Generation.SameInstanceAs(instance.Generation) || !saved.Plan.SameReviewSettings(plan) || saved.Reopen != reopenID(lease) {
			return nil, errors.Join(errors.New("task, branch or review settings changed since the local update was prepared"), g.ForgetLocalCompletion(ctx, true), a.park())
		}
		if saved.Declined {
			return nil, errors.Join(box.ErrLocalDeclined, g.ForgetLocalCompletion(ctx, true), a.park())
		}
		if err := saved.check(assigned, lease, a.source); err != nil {
			return nil, errors.Join(err, g.ForgetLocalCompletion(ctx, true), a.park())
		}
		if head != saved.Parent && head != saved.Published {
			if lease.Reopen == nil {
				if landed, err := g.RetireLandedUpdate(ctx, head); err != nil {
					return nil, errors.Join(err, a.park())
				} else if landed {
					// The run stopped before it recorded the close. The agent checks the commit below
					// the newer ones and closes the task.
					if err := a.park(); err != nil {
						return nil, err
					}
					return c.beginLocalWorker(ctx, repo, assigned, hosts, lease, plan, authority)
				}
			}
			err := saved.refresh(ctx, c, repo, g, head, authority)
			if errors.Is(err, errOutsideAdvance) && ctx.Err() == nil {
				// Nobody checked the task on this commit. Give the waiting update up, so that its
				// changes follow the project and the agent checks them there.
				declined, declineErr := g.LocalReviewDeclined()
				if err := errors.Join(declineErr, g.ForgetLocalCompletion(ctx, true)); err != nil {
					return nil, errors.Join(err, a.park())
				}
				if declined {
					return nil, errors.Join(box.ErrLocalDeclined, a.park())
				}
				if data, _, _, dataErr := g.LocalCompletion(); dataErr == nil && len(data) == 0 {
					if err := a.park(); err != nil {
						return nil, err
					}
					return c.beginLocalWorker(ctx, repo, assigned, hosts, lease, plan, authority)
				}
			}
			if err != nil {
				return nil, errors.Join(err, a.park())
			}
		}
		a.local.resume = &saved
		a.local.parent = saved.Parent
		a.base = saved.Before
	}
	return a, nil
}

func reopenID(lease *tasks.TaskLease) string {
	if lease.Reopen == nil {
		return ""
	}
	return lease.Reopen.Generation
}

func (r localCompletion) check(assigned tasks.QueuedTask, lease *tasks.TaskLease, source string) error {
	if err := lease.CheckAssignment(assigned.Root, assigned.Item.ID, tasks.StateInProgress); err != nil {
		return err
	}
	if !forkspace.ValidObjectID(r.Before) || !forkspace.ValidObjectID(r.Tip) || forkspace.GitOut(source, "rev-parse", "HEAD") != r.Tip {
		return errors.New("the reviewed task commit changed")
	}
	now, err := tasks.PendingTaskFingerprint(assigned.Item)
	if err != nil {
		return err
	}
	// An interrupted internal rename changes the directory ctime, not
	// the pinned instance or its children. Recheck the full child tree.
	if r.Fingerprint.Inode == now.Inode && r.Fingerprint.TreeFormat == now.TreeFormat {
		if r.Fingerprint.Tree == now.Tree {
			return nil
		}
		if r.FinalEvidence != "" {
			digest, err := now.FinalEvidence(assigned.Item)
			if err == nil && digest == r.FinalEvidence {
				return nil
			}
		}
	}
	return errors.New("the task changed while its update was waiting for approval")
}

func (r localCompletion) resumeWindow(assigned tasks.QueuedTask, lease *tasks.TaskLease, source string, hosts []string) (*tasks.CompletionWindowSet, error) {
	windows, err := tasks.BeginWorkCompletionWindows(hosts, assigned.Item.ID)
	if err != nil {
		return nil, err
	}
	if err := r.check(assigned, lease, source); err != nil {
		return nil, errors.Join(err, windows.Abandon())
	}
	if _, err := lease.StageLocalCompletion(assigned, true); err != nil {
		return nil, errors.Join(err, windows.Abandon())
	}
	return windows, nil
}

// Reopen the sealed assignment. Its Git store and saved plan are outside
// the repository, and the task server is already retired.
func (a *forkWorkerAttempt) publishLocal(ctx context.Context, c *Control, done tasks.QueuedTask, lease *tasks.TaskLease, plan tasks.PendingReviewPlan, tip string, left []string, custom bool) (func(), error) {
	noop := func() {}
	restore := func() error {
		if a.local.resume != nil {
			_, err := lease.StageLocalCompletion(done, false)
			return err
		}
		return tasks.RestoreUnrecordedCompletion(done)
	}
	parent := a.local.parent
	if parent == "" {
		parent = a.base
	}
	host := parent
	if saved := a.local.resume; saved != nil && forkspace.GitOut(a.repo, "rev-parse", "HEAD") == saved.Published {
		host = saved.Published
	}
	release, _, err := tasks.EnterRefAuthorityWindow(c.cfg, a.repo, host, nil)
	if err != nil {
		return noop, errors.Join(err, restore())
	}
	g, _, err := box.ReopenLocalWorker(c.cfg, c.rt, a.local.spec, a.base, a.local.queue, a.source)
	if err != nil {
		release()
		return noop, errors.Join(err, restore())
	}
	a.gate = g
	if g.Dir() != a.source || forkspace.GitOut(g.Dir(), "rev-parse", "HEAD") != tip {
		return release, errors.Join(errors.New("local task checkout changed after validation"), restore())
	}
	a.local.published = tip
	if tip == a.base {
		return release, nil
	}
	if custom && lease.Reopen == nil {
		commits, err := tasks.TaskTrailerCommits(a.source, a.base+".."+tip, true)
		if err != nil {
			return release, errors.Join(err, restore())
		}
		for i, commit := range commits {
			want := 0
			if i == len(commits)-1 {
				want = 1
			}
			if commit.Malformed || len(commit.Values) != want || want == 1 && commit.Values[0] != done.Item.ID {
				return release, errors.Join(errors.New("the custom command left additional task bindings in its private history"), restore())
			}
		}
	}
	var replay box.LocalReplay
	if a.local.resume != nil && a.local.resume.Custom != custom {
		return release, errors.Join(box.ErrHostFilesChanged, restore())
	}
	if parent != a.base {
		replay, err = replayLocalCompletion(ctx, g, parent, tip, custom)
		if err != nil {
			if errors.Is(err, box.ErrReplayRefused) {
				// A task that finished meanwhile changed the same files. The next attempt joins them.
				err = errors.Join(tasks.ErrRefAuthorityMoved, err)
			}
			return release, errors.Join(err, restore())
		}
		a.local.published = replay.Tip()
	}
	if saved := a.local.resume; saved != nil && saved.Published != a.local.published {
		return release, errors.Join(box.ErrHostFilesChanged, restore())
	}
	pending, err := lease.StageLocalCompletion(done, false)
	if err != nil {
		return release, errors.Join(err, restore())
	}
	instance, err := tasks.ReadTaskInstance(pending.Root, pending.Item)
	if err != nil {
		return release, err
	}
	r := localCompletion{Custom: custom, Task: instance, Plan: plan, Before: a.base, Tip: tip, Parent: parent, Published: a.local.published, Reopen: reopenID(lease), Left: left}
	if a.local.resume == nil {
		if err := tasks.NormalizeTaskState(pending.Item.ID, pending.Item.Dir, "in progress — publishing the task update", "if asked, review the update with coop approve, then resume the loop", "the worker finished and its commit is saved privately", "approval applies only to the update shown"); err != nil {
			return release, err
		}
	} else {
		r.FinalEvidence = a.local.resume.FinalEvidence
	}
	// Persist intent ahead of the first host write. A stopped controller
	// finds the same assignment and resumes the journal before any model.
	if err = r.save(g, pending); err != nil {
		return release, err
	}
	if parent != a.base {
		err = g.PublishLocalReplay(ctx, replay)
	} else if lease.Reopen != nil {
		err = g.PublishLocalRepair(ctx, tip)
	} else if custom {
		err = g.PublishLocalCommand(ctx, tip)
	} else {
		err = g.PublishLocalWorker(ctx, tip)
	}
	if err == nil {
		if err = r.check(pending, lease, g.Dir()); err == nil {
			r.FinalEvidence, err = r.Fingerprint.FinalEvidence(pending.Item)
			if err == nil {
				err = r.persist(g)
			}
			if err == nil {
				_, err = lease.StageLocalCompletion(pending, true)
			}
		}
		return release, err
	}
	if err == box.ErrLocalApproval {
		a.local.resume = &r
		return release, err
	}
	return release, errors.Join(err, g.ForgetLocalCompletion(ctx, false))
}

func (r *localCompletion) save(g *box.GateCheckout, pending tasks.QueuedTask) error {
	f, err := tasks.PendingTaskFingerprint(pending.Item)
	if err != nil {
		return err
	}
	r.Fingerprint = f
	return r.persist(g)
}

func (r localCompletion) persist(g *box.GateCheckout) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return g.SaveLocalCompletion(data, r.Parent)
}

func recoverLocalCompletion(repo string) func(tasks.QueuedTask, bool) (bool, error) {
	return func(q tasks.QueuedTask, accepted bool) (bool, error) {
		instance, err := tasks.ReadTaskInstance(q.Root, q.Item)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		workspace, err := filepath.EvalSymlinks(repo)
		if err != nil {
			return false, err
		}
		workspace, err = filepath.Abs(workspace)
		if err != nil {
			return false, err
		}
		ref := instance.Ref
		task := forkspace.ExecutionTaskRef{QueueID: ref.QueueID, TaskID: ref.TaskID, ID: ref.ID}
		return box.RecoverLocalCompletion(repo, task, accepted, func(data []byte) bool {
			var saved localCompletion
			return json.Unmarshal(data, &saved) == nil && saved.Task.Ref == ref && saved.Task.Generation.SameInstanceAs(instance.Generation) && saved.Plan.Workspace == workspace
		})
	}
}

// No worker or ref lock is held while independent tasks run. Read the
// stopped assignment again under its lease before updating the preview.
func (a *forkWorkerAttempt) refreshApproval(ctx context.Context, c *Control, owner tasks.TaskLeaseOwner, authority tasks.NoChangeCompletionAuthority) (result error) {
	r := a.local.resume
	head, err := forkspace.GitOutErr(a.repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head == r.Parent {
		return err
	}
	defer func() {
		if errors.Is(result, errOutsideAdvance) {
			result = nil // the next run moves the task's changes onto that commit
		}
	}()
	root := a.local.queue
	assignment, err := tasks.ReacquireLoopTask(root, r.Task.Ref.ID, owner)
	if err != nil || assignment.Lease == nil {
		return errors.Join(err, box.ErrHostFilesChanged)
	}
	lease := assignment.Lease
	defer func() { result = errors.Join(result, lease.Release()) }()
	instance, err := tasks.ReadTaskInstance(root, assignment.Task.Item)
	if err != nil || instance.Ref != r.Task.Ref || !instance.Generation.SameInstanceAs(r.Task.Generation) || lease.Reopen != nil {
		return errors.Join(err, box.ErrHostFilesChanged)
	}
	if err := r.check(assignment.Task, lease, a.source); err != nil {
		return err
	}
	g, _, err := box.ReopenLocalWorker(c.cfg, c.rt, a.local.spec, a.base, root, a.source)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, g.ParkWorker()) }()
	data, _, _, err := g.LocalCompletion()
	if err != nil {
		return err
	}
	expected, err := json.Marshal(r)
	if err != nil || string(data) != string(expected) {
		return errors.Join(err, box.ErrHostFilesChanged)
	}
	return r.refresh(ctx, c, a.repo, g, head, authority)
}

func replayLocalCompletion(ctx context.Context, g *box.GateCheckout, parent, tip string, custom bool) (box.LocalReplay, error) {
	if custom {
		return g.ReplayLocalCommand(ctx, parent, tip)
	}
	return g.ReplayLocalWorker(ctx, parent, tip)
}

func (r *localCompletion) refresh(ctx context.Context, c *Control, repo string, g *box.GateCheckout, head string, authority tasks.NoChangeCompletionAuthority) error {
	if r.Reopen != "" || r.FinalEvidence != "" {
		return box.ErrHostFilesChanged
	}
	release, _, err := tasks.EnterRefAuthorityWindow(c.cfg, repo, head, nil)
	if err != nil {
		return err
	}
	defer release()
	if err := authority.CheckAcceptedAdvance(repo, r.Parent, head); errors.Is(err, tasks.ErrUnacceptedAdvance) {
		return fmt.Errorf("%w: %w", errOutsideAdvance, err)
	} else if err != nil {
		return fmt.Errorf("check the project's new commits while a task's update waits: %w", err)
	}
	replay, err := replayLocalCompletion(ctx, g, head, r.Tip, r.Custom)
	if errors.Is(err, box.ErrReplayRefused) {
		return fmt.Errorf("%w: %w", errOutsideAdvance, err)
	} else if err != nil {
		return fmt.Errorf("add a task's waiting update to the project's new commits: %w", err)
	}
	if err := g.RefreshLocalReview(ctx, r.Published, replay); err != nil {
		if errors.Is(err, box.ErrLocalDeclined) {
			// Keep cleanup resumable until the invitation is retired. The
			// verified parent survives for a correction to the private commit.
			r.Parent, r.Declined = head, true
			if saveErr := r.persist(g); saveErr != nil {
				return errors.Join(err, saveErr)
			}
			return errors.Join(err, g.ForgetLocalCompletion(ctx, true))
		}
		return err
	}
	r.Parent, r.Published = head, replay.Tip()
	return r.persist(g)
}

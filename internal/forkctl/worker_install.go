package forkctl

import (
	"context"
	"errors"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// PublishWorker also closes the restart gap between recording a completion
// and taking custody of its commit. Run this before refreshing any projection.
// A review has different trailer rules, but both install a single verified
// object closure. Never take the worker's settings, refs or operation state.
func (c *Control) PublishWorker(ctx context.Context, repo string, id forkspace.Identity, controller forkspace.ExecutionRecord, expected *tasks.ForkWork) (result error) {
	p, err := tasks.PendingForkWorker(repo, id)
	if err != nil {
		return err
	}
	if p == nil {
		if expected != nil {
			return errors.New("missing assigned worker completion")
		}
		return nil
	}
	if expected != nil && p.Work != *expected {
		return tasks.ErrForkReviewStale
	}
	if len(p.Subject.Plan.Queues) != 1 {
		return errors.New("invalid assigned worker queue")
	}
	ws := forkspace.Workspace(repo, id.Name)
	spec := box.RunSpec{Ctx: ctx, Repo: ws, ActivityRepo: repo, ActivityKind: forkspace.ExecutionForkLoop, ActivityTask: &p.Task,
		ForkName: id.Name, ForkGeneration: string(id.Generation), Batch: true, Cache: c.cfg.Cache, LoopQueues: []string{p.Subject.Plan.Queues[0].Root}}
	g, _, err := box.OpenForkWorker(c.cfg, c.rt, spec, p.Work.Before, p.Work.Draft)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, g.ParkWorker()) }()
	if err := g.Validate(); err != nil {
		return err
	}
	if _, err := tasks.PendingReviewCommits(g.Dir(), p.Work.Head, []tasks.PendingReviewRecord{p.Subject}); err != nil {
		return err
	}
	if _, err := observed(g.Dir(), "merge-base", "--is-ancestor", p.Work.Before, p.Work.Head); err != nil {
		return errors.Join(errors.New("worker history does not extend the assigned fork"), err)
	}
	i := rebaseInstall{Version: 1, Fork: id, Review: &p.Update}
	err = c.installForkUpdate(ctx, repo, controller, i, p.Work.Before, g.Dir(), p.Work.Head)
	if err != nil && forkspace.RequireNoRebaseInstall(repo, id) == nil {
		// A permanent refusal before journaling must let the task correct
		// its work. Once an installation is recorded it owns all recovery.
		err = errors.Join(err, p.Update.CancelWork(repo, id))
	}
	return err
}

func (i rebaseInstall) finishReview(repo string) error {
	if err := i.Review.Check(repo, i.Fork, i.Head, true); err != nil {
		return err
	}
	if i.Review.Draft != "" {
		return box.ArchiveWorker(repo, i.Fork, i.Review.Assignment, i.Review.Draft)
	}
	return nil
}

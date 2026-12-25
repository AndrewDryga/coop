package loop

import (
	"context"
	"errors"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/tasks"
)

// ReviewPublisher is held by the controller of an assigned fork. Only
// commits validated by the host can reach the live checkout.
type ReviewPublisher func(ctx context.Context, update tasks.ForkReviewUpdate, plan tasks.PendingReviewPlan, before, source, after string) error

type forkReviewAttempt struct {
	local           *localReviewer
	commits         []string
	update          tasks.ForkReviewUpdate
	original, start reviewSourceSnapshot
	plan            *tasks.PendingReviewPlan
	publish         ReviewPublisher
	gate            *box.GateCheckout
	queues          []string
	end             string
	installed       bool
}

func (a *forkReviewAttempt) run(c *Control, spec box.RunSpec) (int, error) {
	refuse := func(err error) (int, error) { return -1, &box.LaunchRefused{Err: err} }
	if (a.local == nil && (a.plan == nil || a.publish == nil)) || spec.TaskTools != nil || spec.RepoReadOnly || spec.FormatCorrection {
		return refuse(errors.New("invalid writable fork review"))
	}
	if a.local != nil {
		if spec.ActivityRepo == "" {
			spec.ActivityRepo = spec.Repo
		}
		if spec.ActivityKind == "" {
			spec.ActivityKind = forkspace.ExecutionLocalLoop
		}
	}
	if err := validateReviewSource(spec.Repo, a.original); err != nil {
		return refuse(err)
	}
	if a.gate == nil {
		g, attempt, err := box.NewForkReviewCheckout(c.cfg, spec, a.original.head)
		if err != nil {
			return refuse(err)
		}
		a.gate = g
		a.queues = slices.Clone(spec.LoopQueues)
		a.start, err = snapshotReviewSource(g.Dir())
		if err != nil || a.start.head != a.original.head || a.start.branch != a.original.branch {
			return refuse(errors.Join(errReviewSourceChanged, err))
		}
		spec = attempt
	} else {
		// A new provider keeps the reviewer's commits but receives fresh
		// credentials, command and host-owned task snapshots.
		if !slices.Equal(a.queues, spec.LoopQueues) || !slices.Equal(a.queues, spec.RepoReadOnlyPaths) {
			return refuse(errors.New("review queues changed during retry"))
		}
		spec.LoopQueues = make([]string, len(a.queues))
		for j, root := range a.queues {
			rel, err := filepath.Rel(spec.Repo, root)
			if err != nil || !filepath.IsLocal(rel) || rel == "." {
				return refuse(errors.New("review queue outside fork"))
			}
			spec.LoopQueues[j] = filepath.Join(a.gate.Dir(), rel)
		}
		spec.PolicyRepo, spec.Repo, spec.Workdir = spec.Repo, a.gate.Dir(), box.Workdir(c.cfg, spec.Repo)
	}
	if err := validateReviewSource(spec.PolicyRepo, a.original); err != nil {
		return refuse(err)
	}
	if c.boxRun != nil {
		return c.boxRun(spec)
	}
	return a.gate.Run(c.cfg, c.rt, spec)
}

func (a *forkReviewAttempt) install(ctx context.Context, repo, base string) error {
	if a.gate == nil {
		return errors.New("missing private fork review")
	}
	if err := a.gate.Validate(); err != nil {
		return err
	}
	if err := validateReviewSource(repo, a.original); err != nil {
		return err
	}
	dir := a.gate.Dir()
	commits, err := validateReviewSourceAfterConcurrent(dir, a.start, nil, base, loopcfg.ReviewWritesRepo)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(commits) > 0 {
		a.commits = commits
		a.end = commits[len(commits)-1]
		if err := a.publish(ctx, a.update, *a.plan, a.original.head, dir, a.end); err != nil {
			if errors.Is(err, forkctl.ErrRebaseWaiting) {
				a.installed = true // the controller now holds the entire update
			}
			return err
		}
	}
	a.installed = true
	return nil
}

func (a *forkReviewAttempt) close() error {
	if a.gate == nil {
		return nil
	}
	if a.local != nil {
		return a.closeLocal()
	}
	if !a.installed {
		if err := a.gate.Validate(); err != nil {
			return errors.Join(err, a.gate.KeepChanges(), a.gate.Close())
		}
		if err := validateReviewSource(a.gate.Dir(), a.start); err != nil {
			return errors.Join(a.gate.KeepChanges(), a.gate.Close())
		}
	}
	return a.gate.Close()
}

func interruptedAudit(cohort tasks.PendingReviewCohort) (tasks.PendingReviewRecord, string) {
	for _, record := range cohort.Subjects {
		if record.LocalAudit != "" {
			return record, record.LocalAudit
		}
		if record.Phase == tasks.PendingReviewSignoff && record.ForkUpdate != nil && record.ForkUpdate.Audit != "" {
			return record, record.ForkUpdate.Audit
		}
	}
	return tasks.PendingReviewRecord{}, ""
}

package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A writable reviewer gets the same native Git view across attempts. It
// has no assigned task, output channel or live source relay. Only commits
// the host attributes to the reviewer are candidates for publication.
func OpenLocalReviewer(ctx context.Context, cfg *config.Config, rt runtime.Runtime, repo, head, key string, queues, subjects []string) (*GateCheckout, error) {
	if repo == "" || !randid.IsHex(key, 64) || len(queues) == 0 {
		return nil, ErrHostFilesChanged
	}
	for _, q := range queues {
		rel, err := filepath.Rel(repo, q)
		if err != nil || rel == "." || !filepath.IsLocal(rel) || hostFilesProject(q) != filepath.Join(hostFilesProject(repo), rel) {
			return nil, ErrHostFilesChanged
		}
	}
	spec := RunSpec{Ctx: ctx, Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionLocalLoop, Batch: true, Cache: cfg.Cache, LoopQueues: queues, RepoReadOnlyPaths: queues, ReviewSubjects: subjects}
	w := workerAssignment{reviewKey: key, subjects: slices.Clone(subjects), localQueues: slices.Clone(queues)}
	w.task.ID = "verification"
	if len(subjects) > 0 {
		w.task.ID = subjects[0]
	}
	// A process can die between a reviewer commit and the verdict.
	// Retain the unsealed checkout but never run another provider in it.
	for {
		g, _, err := newWorkerCheckout(cfg, spec, head, "", &workerRequest{workerAssignment: w, rt: rt}, forkspace.Identity{}, false)
		if err != nil {
			return nil, err
		}
		if !g.draft.resumed || len(g.draft.record.Completion) != 0 {
			return g, nil
		}
		if _, err := g.draft.edits.readPublication(); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.Join(err, ErrHostFilesChanged, g.ParkWorker())
		}
		if err := errors.Join(g.ArchiveLocalWorker(), g.ParkWorker()); err != nil {
			return nil, err
		}
		ui.Note("Kept the interrupted review at %s. Treat its files and Git settings as untrusted.", ui.SafeInline(g.Dir()))
	}
}

func (g *GateCheckout) acceptsLocalReviewer(s RunSpec) bool {
	w := g.worker
	return s.Batch && !s.workerShell && !s.Review && !s.ControllerJob && s.ActivityKind == forkspace.ExecutionLocalLoop &&
		s.ActivityRepo == g.parent && s.PolicyRepo == g.parent && s.AssignedTask == "" && s.TaskTools == nil && s.ActivityTask == nil &&
		s.ForkName == "" && s.ForkGeneration == "" && s.IsolatedParent == "" && s.IsolatedFork == (forkspace.Identity{}) && s.IsolatedTree == "" &&
		slices.Equal(s.LoopQueues, w.privateViews(g.fork, g.dir)) && slices.Equal(s.RepoReadOnlyPaths, w.localQueues) && slices.Equal(s.ReviewSubjects, w.subjects)
}

// Stop service writers before reading the all-commits review snapshot.
func (g *GateCheckout) StopLocalReviewer() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.worker == nil || g.worker.reviewKey == "" || g.draft == nil || g.retain {
		return errors.New("missing private reviewer")
	}
	if err := g.retireServices(); err != nil {
		return err
	}
	return g.validateLocked()
}

// A stopped installation can itself have dirtied tracked paths. Only the
// journal may complete that work. Recheck the original state afterward.
func (g *GateCheckout) ReviewInstallInProgress() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, err := g.draft.edits.readPublication()
	return err == nil && p.Attempted > 0 && p.Phase != "installed" && p.Draft == g.draft.record.Name && p.Task == g.worker.task
}

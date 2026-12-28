package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

type WorkerPublisher func(context.Context, tasks.ForkWork) error

// maxTaskReplays bounds how often one run starts a finished task again because the project got a new
// commit first. A branch that never rests would otherwise cost an agent turn each time.
const maxTaskReplays = 3

type forkWorkerAttempt struct {
	local                       *localAttempt
	forkSpec                    box.RunSpec
	base, repo, workdir, source string
	gate                        *box.GateCheckout
}

func (c *Control) beginForkWorker(ctx context.Context, repo, fork, subject string, hosts []string) (*forkWorkerAttempt, error) {
	if c.activityTask == nil || subject != c.activityTask.ID || fork == "" {
		return nil, errors.New("worker lost its assigned task")
	}
	head, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	spec := box.RunSpec{Ctx: ctx, Repo: repo, ForkName: fork, ForkGeneration: c.forkGeneration, ActivityRepo: c.activityRepo,
		ActivityKind: c.activityKind, ActivityTask: c.activityTask, Batch: true, LoopQueues: hosts, Cache: c.cfg.Cache}
	g, attempt, err := box.OpenForkWorker(c.cfg, c.rt, spec, head, "")
	if err != nil {
		return nil, err
	}
	return &forkWorkerAttempt{forkSpec: spec, base: head, repo: repo, source: g.Dir(), workdir: attempt.Workdir, gate: g}, nil
}

func (a *forkWorkerAttempt) run(c *Control, spec box.RunSpec) (int, error) {
	if a.gate == nil || spec.Repo != a.repo || spec.PolicyRepo != "" || spec.TaskTools == nil || spec.RepoReadOnly || spec.FormatCorrection {
		return -1, &box.LaunchRefused{Err: errors.New("invalid fork worker attempt")}
	}
	spec.Repo, spec.PolicyRepo, spec.Workdir = a.source, a.repo, a.workdir
	if a.local != nil {
		spec.ActivityTask = a.local.spec.ActivityTask
		spec.ActivityRepo = a.repo
		spec.ActivityKind = forkspace.ExecutionLocalLoop
	}
	return c.runPrivateAgent(a.gate, spec)
}

func (a *forkWorkerAttempt) park() error {
	if a == nil || a.gate == nil {
		return nil
	}
	g := a.gate
	a.gate = nil
	return g.ParkWorker()
}

func (a *forkWorkerAttempt) integrated(head string) error {
	if a == nil || a.base == head {
		return nil
	}
	if _, err := forkspace.GitOutErr(a.source, "merge-base", "--is-ancestor", a.base, head); err != nil {
		if a.localWorker() {
			return errors.New("the host branch advanced while this task was waiting. Keep your private work and integrate " + a.base + " before completing the task")
		}
		return errors.New("the fork advanced while this task was waiting. Keep your draft, finish any paused Git operation, and integrate fork commit " + a.base + " in this private checkout before completing the task. Fast-forward if possible. Preserve other tasks' commits and rerun the affected checks")
	}
	return nil
}

func (a *forkWorkerAttempt) update(subject, assignment, fork, head, loopStart string, gateSources, left []string, between bool) (*tasks.ForkWork, error) {
	if a == nil {
		return nil, nil
	}
	if err := forkctl.VerifyRebasedTree(a.source, fork, head); err != nil {
		return nil, err
	}
	if current, err := forkspace.GitOutErr(a.repo, "rev-parse", "--verify", "HEAD^{commit}"); err != nil || current != a.base {
		return nil, errors.Join(errors.New("fork moved during the task, kept the private draft"), err)
	}
	if err := a.integrated(head); err != nil {
		return nil, err
	}
	if a.base == head {
		if err := forkctl.VerifyRebasedTree(a.repo, fork, head); err != nil {
			return nil, err
		}
	}
	changes, err := loopChangesFor(a.source, loopStart, head, gateSources, []string{subject})
	if err != nil {
		return nil, err
	}
	hits, err := tasks.ProtectedGateChanges(a.source, a.base, head, gateSources)
	if err != nil {
		return nil, err
	}
	w := &tasks.ForkWork{Assignment: assignment, Before: a.base, Head: head, Draft: filepath.Base(a.source)}
	if a.base == head {
		return w, nil
	}
	if len(tasks.ProtectedGateFiles(slices.Concat(changes.gateFiles(), hits, left), gateSources)) > 0 {
		w.Audit = "protected audit"
	} else if between {
		w.Audit = "between audit"
	}
	return w, nil
}

// A controller can stop at approval before the ordinary signing pass.
// Match that pass on resume, before an audit reads the installed commits.
func (c *Control) signResumedWorker(repo string, hosts []string, cohort *tasks.PendingReviewCohort, head *string) error {
	if len(cohort.Subjects) != 1 {
		return nil
	}
	r := cohort.Subjects[0]
	u := r.ForkUpdate
	if u == nil || u.Draft == "" || u.Before == *head || r.Phase != tasks.PendingReviewSignoff {
		return nil
	}
	if r.EndHead != *head || !forkspace.ValidObjectID(u.Before) {
		return tasks.ErrForkReviewStale
	}
	count, err := c.host.signWorker(repo, u.Before, cohort.Plan)
	if err != nil {
		printSigningFailure(0, err)
		return tasks.FinishWorkerSigning(cohort.Plan, *head)
	}
	if count == 0 {
		return nil
	}
	signed, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	if err := tasks.FinishWorkerSigning(cohort.Plan, signed); err != nil {
		return err
	}
	*head = signed
	*cohort, err = tasks.LoadPendingReviewCohort(repo, hosts, cohort.Plan)
	return err
}

func (h Host) signWorker(repo, base string, plan tasks.PendingReviewPlan) (int, error) {
	if h.SignWorker == nil {
		return 0, nil
	}
	return h.SignWorker(repo, base, plan)
}

// The task server and the lease belong to the attempt that just ended.
// Reacquire only that assignment and draft. A different worker
// may already own it, or the controller may have installed and retired it.
func (a *forkWorkerAttempt) debug(c *Control, spec box.RunSpec) (code int, err error) {
	if a.gate != nil || spec.Repo != a.repo || a.source == "" {
		return -1, errors.New("failed assignment is unavailable")
	}
	open := a.forkSpec
	if a.localWorker() {
		open = a.local.spec
	}
	if open.ActivityTask == nil || len(open.LoopQueues) == 0 {
		return -1, box.ErrHostFilesChanged
	}
	root := open.LoopQueues[0]
	if a.localWorker() {
		root = a.local.queue
	}
	id := open.ActivityTask.ID
	assignment, err := tasks.ReacquireLoopTask(root, id, tasks.TaskLeaseOwner{RunID: c.runID, PID: os.Getpid(), Provider: spec.Agent})
	if err != nil || assignment.Lease == nil {
		return -1, errors.Join(err, errors.New("the failed task is no longer available"))
	}
	defer func() { err = errors.Join(err, assignment.Lease.Release()) }()
	open.Ctx = spec.Ctx
	var g *box.GateCheckout
	if a.localWorker() {
		g, _, err = box.ReopenLocalWorker(c.cfg, c.rt, open, a.base, a.local.queue, a.source)
	} else {
		g, _, err = box.OpenForkWorker(c.cfg, c.rt, open, a.base, filepath.Base(a.source))
	}
	if err != nil {
		return -1, err
	}
	defer func() { err = errors.Join(err, g.ParkWorker()) }()
	if g.Dir() != a.source {
		return -1, errors.New("failed assignment checkout changed")
	}
	if err := assignment.Lease.CheckAssignment(root, id, tasks.StateInProgress); err != nil {
		return -1, err
	}
	if a.localWorker() {
		instance, err := tasks.ReadTaskInstance(root, assignment.Task.Item)
		if err != nil || instance.Ref.QueueID != open.ActivityTask.QueueID || instance.Ref.TaskID != open.ActivityTask.TaskID {
			return -1, errors.Join(err, box.ErrHostFilesChanged)
		}
	}
	spec.Repo, spec.PolicyRepo, spec.Workdir = a.source, a.repo, a.workdir
	spec.ActivityTask, spec.ActivityRepo = open.ActivityTask, open.ActivityRepo
	if c.boxRun != nil {
		return c.boxRun(spec)
	}
	return g.RunWorkerShell(c.cfg, c.rt, spec)
}

func (c *Control) resumeForkCommand(spec RunSpec, hosts []string, cohort tasks.PendingReviewCohort) error {
	ref := spec.ActivityTask
	if spec.PublishWorker == nil || ref == nil || spec.ActivityKind != forkspace.ExecutionForkLoop || len(hosts) != 1 || len(cohort.Subjects) != 1 || len(cohort.Parked)+len(cohort.Deferred)+len(cohort.Dropped) != 0 {
		return tasks.ErrForkReviewStale
	}
	r := cohort.Subjects[0]
	u := r.ForkUpdate
	id := forkspace.Identity{Name: spec.ForkName, Generation: forkspace.Generation(spec.ForkGeneration)}
	if u == nil || !u.Custom || u.Assignment != ref.Assignment || u.Subject != ref.ID || u.Signing != "" || spec.Repo != forkspace.Workspace(spec.ActivityRepo, id.Name) {
		return tasks.ErrForkReviewStale
	}
	head, err := forkspace.GitOutErr(spec.Repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head != r.EndHead {
		return errors.Join(err, tasks.ErrForkReviewStale)
	}
	if err := u.Check(spec.ActivityRepo, id, head, false); err != nil {
		return err
	}
	if _, err := tasks.PendingReviewCommits(spec.Repo, head, cohort.Subjects); err != nil {
		return err
	}
	if forkspace.WantsSigning() {
		return c.signResumedWorker(spec.Repo, hosts, &cohort, &head)
	}
	return nil
}

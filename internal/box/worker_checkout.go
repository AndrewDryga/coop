package box

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// A worker's files are private. Its lease, task snapshots and proposal
// authority stay on the generation's registered workspace.
type workerAssignment struct {
	session       *sessionBinding
	reviewKey     string
	subjects      []string
	editorLease   *os.File
	task          forkspace.ExecutionTaskRef
	queue, outbox string
	localQueues   []string
}

func workerForTask(spec RunSpec, ws string) (workerAssignment, bool) {
	if spec.ActivityTask == nil || spec.Review || len(spec.RepoReadOnlyPaths) != 0 {
		return workerAssignment{}, false
	}
	task := *spec.ActivityTask
	id := task.ID
	if (spec.AssignedTask != "" && spec.AssignedTask != id) ||
		!filepath.IsLocal(id) || id == "." || filepath.Base(id) != id ||
		!lowerHex(task.QueueID) || !lowerHex(task.TaskID) || !lowerHex(task.Assignment) ||
		len(task.QueueID) != 32 || len(task.TaskID) != 32 || len(task.Assignment) != 32 {
		return workerAssignment{}, false
	}
	dir := filepath.Join(ws, ".coop", "task-executions", spec.ForkGeneration, task.Assignment)
	w := workerAssignment{task: task, queue: filepath.Join(dir, "tasks"), outbox: filepath.Join(dir, "proposals")}
	return w, slices.Equal(spec.LoopQueues, []string{w.queue})
}

func (w workerAssignment) matches(server TaskToolServer) bool {
	s, ok := server.(workerTaskServer)
	if !ok {
		return false
	}
	roots, root, id, outbox := s.WorkerQueues()
	if w.localQueues != nil {
		return slices.Equal(roots, w.localQueues) && root == w.queue && id == w.task.ID && outbox == ""
	}
	return len(roots) == 1 && roots[0] == w.queue && root == w.queue && id == w.task.ID && outbox == w.outbox
}

func (w workerAssignment) views() []string {
	if w.localQueues != nil {
		return slices.Clone(w.localQueues)
	}
	return []string{w.queue, w.outbox}
}

type workerRequest struct {
	workerAssignment
	rt       runtime.Runtime
	expected string
}

// NewForkWorkerCheckout gives one ordinary assignment a native working
// checkout. Callers must finish or preserve the draft before closing it.
func NewForkWorkerCheckout(cfg *config.Config, rt runtime.Runtime, spec RunSpec, head string) (*GateCheckout, RunSpec, error) {
	return OpenForkWorker(cfg, rt, spec, head, "")
}

// OpenForkWorker can prepare the Git baseline before constructing the
// task server. Run always requires the assigned server. With a draft ID
// it can only recover that existing checkout.
func OpenForkWorker(cfg *config.Config, rt runtime.Runtime, spec RunSpec, head, expected string) (*GateCheckout, RunSpec, error) {
	w, ok := workerForTask(spec, spec.Repo)
	if !ok || spec.TaskTools != nil && !w.matches(spec.TaskTools) {
		return nil, RunSpec{}, errors.New("missing private worker assignment")
	}
	return newForkCheckout(cfg, spec, head, "", &workerRequest{w, rt, expected})
}

func (g *GateCheckout) acceptsWorker(spec RunSpec) bool {
	if g.worker == nil {
		return spec.TaskTools == nil
	}
	if g.worker.localQueues != nil {
		return spec.ActivityTask != nil && *spec.ActivityTask == g.worker.task &&
			(spec.AssignedTask == "" || spec.AssignedTask == g.worker.task.ID) && slices.Equal(spec.LoopQueues, g.worker.localQueues) && len(spec.RepoReadOnlyPaths) == 0 && g.worker.matches(spec.TaskTools)
	}
	w, ok := workerForTask(spec, g.fork)
	return ok && w.task == g.worker.task && w.queue == g.worker.queue && w.outbox == g.worker.outbox && w.matches(spec.TaskTools)
}

func (w workerAssignment) privateViews(source, dst string) []string {
	views := w.views()
	for i, name := range views {
		rel, _ := filepath.Rel(source, name) // validated at admission
		views[i] = filepath.Join(dst, rel)
	}
	return views
}

// OpenLocalWorker binds the private checkout to the canonical task instance.
// A task moved between states keeps its draft. Reusing its title does not.
func OpenLocalWorker(cfg *config.Config, rt runtime.Runtime, spec RunSpec, head, assigned string) (*GateCheckout, RunSpec, error) {
	return openLocalWorker(cfg, rt, spec, head, assigned, "")
}

// ReopenLocalWorker seals publication to an existing checkout. Never
// create a replacement when the reviewed assignment has disappeared.
func ReopenLocalWorker(cfg *config.Config, rt runtime.Runtime, spec RunSpec, head, assigned, source string) (*GateCheckout, RunSpec, error) {
	if source == "" {
		return nil, RunSpec{}, errors.New("missing reviewed working copy")
	}
	return openLocalWorker(cfg, rt, spec, head, assigned, filepath.Base(source))
}

func openLocalWorker(cfg *config.Config, rt runtime.Runtime, spec RunSpec, head, assigned, expected string) (*GateCheckout, RunSpec, error) {
	invalid := errors.New("missing local worker assignment")
	if spec.ActivityTask == nil || spec.ActivityRepo != spec.Repo || spec.ActivityKind != forkspace.ExecutionLocalLoop ||
		spec.Repo == "" || spec.PolicyRepo != "" || spec.ForkName != "" || spec.ForkGeneration != "" || spec.Review ||
		len(spec.RepoReadOnlyPaths) != 0 || !slices.Contains(spec.LoopQueues, assigned) {
		return nil, RunSpec{}, invalid
	}
	ref := *spec.ActivityTask
	if ref.Assignment != "" || !lowerHex(ref.QueueID) || len(ref.QueueID) != 32 || !lowerHex(ref.TaskID) || len(ref.TaskID) != 32 ||
		!filepath.IsLocal(ref.ID) || ref.ID == "." || filepath.Base(ref.ID) != ref.ID || (spec.AssignedTask != "" && spec.AssignedTask != ref.ID) {
		return nil, RunSpec{}, invalid
	}
	seen := map[string]bool{}
	for _, q := range spec.LoopQueues {
		rel, err := filepath.Rel(spec.Repo, q)
		if err != nil || !filepath.IsLocal(rel) || rel == "." || seen[q] || hostFilesProject(q) != filepath.Join(hostFilesProject(spec.Repo), rel) {
			return nil, RunSpec{}, invalid
		}
		seen[q] = true
	}
	w := workerAssignment{task: ref, queue: assigned, localQueues: slices.Clone(spec.LoopQueues)}
	if spec.TaskTools != nil && !w.matches(spec.TaskTools) {
		return nil, RunSpec{}, invalid
	}
	return newWorkerCheckout(cfg, spec, head, "", &workerRequest{w, rt, expected}, forkspace.Identity{}, false)
}

// RunWorkerShell opens the failed assignment without its retired task
// server. The shell can inspect the queues, never move a task or write
// outputs on behalf of the worker. The next attempt sees its Git edits.
func (g *GateCheckout) RunWorkerShell(cfg *config.Config, rt runtime.Runtime, spec RunSpec) (int, error) {
	if g.worker == nil || g.worker.reviewKey != "" || g.worker.session != nil || len(spec.RepoReadOnlyPaths) != 0 || len(spec.LoopQueues) != 0 || spec.AssignedTask != "" {
		return -1, errors.New("missing failed assignment")
	}
	spec.workerShell = true
	spec.RepoReadOnlyPaths = g.worker.views()

	return g.Run(cfg, rt, spec)
}

func (g *GateCheckout) acceptsShell(spec RunSpec) bool {
	if g.worker == nil || g.worker.session != nil || spec.TaskTools != nil || spec.ActivityTask == nil || *spec.ActivityTask != g.worker.task ||
		spec.ActivityRepo != g.parent || spec.PolicyRepo != g.fork || spec.Review || spec.Batch || spec.AgentCommand || spec.ControllerJob ||
		spec.IsolatedParent != "" || spec.IsolatedFork != (forkspace.Identity{}) || spec.IsolatedTree != "" ||
		!slices.Equal(spec.RepoReadOnlyPaths, g.worker.views()) {
		return false
	}
	if g.worker.localQueues != nil {
		return spec.ActivityKind == forkspace.ExecutionInteractive && spec.ForkName == "" && spec.ForkGeneration == ""
	}
	return spec.ActivityKind == forkspace.ExecutionForkInteractive && spec.ForkName == g.identity.Name && spec.ForkGeneration == string(g.identity.Generation)
}

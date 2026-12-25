package box

import (
	"errors"
	"path/filepath"
	"slices"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// A worker's files are private. Its lease, task snapshots and proposal
// authority stay on the generation's registered workspace.
type workerAssignment struct {
	task          forkspace.ExecutionTaskRef
	queue, outbox string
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
	return len(roots) == 1 && roots[0] == w.queue && root == w.queue && id == w.task.ID && outbox == w.outbox
}

func (w workerAssignment) views() []string { return []string{w.queue, w.outbox} }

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
	w, ok := workerForTask(spec, g.fork)
	return ok && w == *g.worker && w.matches(spec.TaskTools)
}

func (w workerAssignment) privateViews(source, dst string) []string {
	views := w.views()
	for i, name := range views {
		rel, _ := filepath.Rel(source, name) // validated at admission
		views[i] = filepath.Join(dst, rel)
	}
	return views
}

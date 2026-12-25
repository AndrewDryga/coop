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

func forkWorkerAssignment(spec RunSpec, ws string) (workerAssignment, bool) {
	server, ok := spec.TaskTools.(workerTaskServer)
	if !ok || spec.ActivityTask == nil || spec.Review || len(spec.RepoReadOnlyPaths) != 0 {
		return workerAssignment{}, false
	}
	task := *spec.ActivityTask
	roots, root, id, outbox := server.WorkerQueues()
	if len(roots) != 1 || roots[0] != root || id != task.ID || (spec.AssignedTask != "" && spec.AssignedTask != id) ||
		!filepath.IsLocal(id) || id == "." || filepath.Base(id) != id ||
		!lowerHex(task.QueueID) || !lowerHex(task.TaskID) || !lowerHex(task.Assignment) ||
		len(task.QueueID) != 32 || len(task.TaskID) != 32 || len(task.Assignment) != 32 {
		return workerAssignment{}, false
	}
	dir := filepath.Join(ws, ".coop", "task-executions", spec.ForkGeneration, task.Assignment)
	if root != filepath.Join(dir, "tasks") || outbox != filepath.Join(dir, "proposals") {
		return workerAssignment{}, false
	}
	return workerAssignment{task: task, queue: root, outbox: outbox}, true
}

func (w workerAssignment) views() []string { return []string{w.queue, w.outbox} }

type workerRequest struct {
	workerAssignment
	rt runtime.Runtime
}

// NewForkWorkerCheckout gives one ordinary assignment a native working
// checkout. Callers must finish or preserve the draft before closing it.
func NewForkWorkerCheckout(cfg *config.Config, rt runtime.Runtime, spec RunSpec, head string) (*GateCheckout, RunSpec, error) {
	w, ok := forkWorkerAssignment(spec, spec.Repo)
	if !ok || !slices.Equal(spec.LoopQueues, []string{w.queue}) {
		return nil, RunSpec{}, errors.New("missing private worker assignment")
	}
	return newForkCheckout(cfg, spec, head, "", &workerRequest{w, rt})
}

func (g *GateCheckout) acceptsWorker(spec RunSpec) bool {
	if g.worker == nil {
		return spec.TaskTools == nil
	}
	w, ok := forkWorkerAssignment(spec, g.fork)
	return ok && w == *g.worker && slices.Equal(spec.LoopQueues, []string{w.queue})
}

func (w workerAssignment) privateViews(source, dst string) []string {
	views := w.views()
	for i, name := range views {
		rel, _ := filepath.Rel(source, name) // validated at admission
		views[i] = filepath.Join(dst, rel)
	}
	return views
}

package box

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runfiles"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/shadowpath"
)

// Only the host loop can supply an assigned task server. Interactive tools
// may claim different tasks over their lifetime and have no fixed assignment.
type workerTaskServer interface {
	WorkerQueues() (roots []string, root, id, outbox string)
	StartOutputs(dir string, check, refresh, showProposal func(string) error) (finish func() error, err error)
}

// Only a worker with an output lease gets the proposal snapshot. Review,
// and rebase retain access to the loop's selected queues.
func assignedTaskViews(spec RunSpec) []string {
	if spec.Login {
		return nil
	}
	if g := spec.gateCheckout; spec.workerShell && g != nil && g.worker != nil {
		return g.worker.privateViews(g.fork, g.dir)
	}
	if server, ok := spec.TaskTools.(workerTaskServer); ok && !spec.RepoReadOnly && !spec.FormatCorrection {
		roots, root, _, outbox := server.WorkerQueues()
		if root != "" && slices.Contains(roots, root) {
			if g := spec.gateCheckout; g != nil && g.worker != nil {
				return g.worker.privateViews(g.fork, g.dir)
			}
			return []string{root, outbox}
		}
	}
	var views []string
	for _, root := range spec.LoopQueues {
		if filepath.Base(root) == "tasks" {
			views = append(views, root)
		}
	}
	return views
}

type sessionTaskServer interface {
	SessionQueues() ([]string, error)
	StartSessionOutputs(prepare func(root, id string) (string, func(string) error, error), refresh func(map[string]string, []string) error) (func() error, error)
}

const activeTaskState = "10_in_progress"
const sessionOutputTarget = "/coop/task-outputs"

type workerTaskFiles struct {
	mounts []Mount
	draft  string
	finish func() error
}

// Copy private inputs alongside trusted helpers. Bind the output lease
// only once all policy mounts are known, exactly as for a serial launch.
type taskSnapshot struct {
	paths    []string
	activate func([]Mount) (*workerTaskFiles, error)
}

func snapshotWorkerTasks(ctx context.Context, spec RunSpec, workdir, parent string, private []Mount) (*taskSnapshot, error) {
	server, ok := spec.TaskTools.(workerTaskServer)
	if !ok || spec.Login || spec.RepoReadOnly || spec.FormatCorrection {
		return nil, nil
	}
	repo := spec.executionWorkspace()
	roots, root, id, outbox := server.WorkerQueues()
	var session sessionTaskServer
	if len(roots) == 0 {
		session, ok = spec.TaskTools.(sessionTaskServer)
		if !ok {
			return nil, nil
		}
		var err error
		roots, err = session.SessionQueues()
		if err != nil || len(roots) == 0 {
			return nil, err
		}
	} else if !slices.Contains(roots, root) || !filepath.IsLocal(id) || id == "." || filepath.Base(id) != id {
		return nil, errors.New("invalid assigned task folder")
	}
	active := filepath.Join(activeTaskState, id)
	roots = slices.Clone(roots)
	slices.Sort(roots)
	roots = slices.Compact(roots)
	// A fork's proposal outbox sits beside the queue. Only tasks_propose
	// writes the originals that will be imported when the fork lands.
	sources := roots
	if outbox != "" {
		for _, queue := range roots {
			if overlap, err := authorityPathsOverlap(queue, outbox); err != nil || overlap {
				return nil, errors.New("proposal outbox overlaps a task queue")
			}
		}
		sources = append(slices.Clip(roots), outbox)
	}
	queues := make(map[string]string, len(sources))
	for _, queue := range sources {
		rel, err := filepath.Rel(repo, queue)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			return nil, errors.New("invalid task queue")
		}
		target := filepath.Join(workdir, rel)
		if underPrivateFolder(target, private) {
			return nil, fmt.Errorf("task queue %s is covered by a private folder", target)
		}
		queues[queue] = target
	}
	hidden := func(queue, rel string) bool { return underPrivateFolder(filepath.Join(queues[queue], rel), private) }
	skip := func(queue, rel string) bool {
		if hidden(queue, rel) {
			return true
		}
		if queue == outbox {
			return !proposalFile(rel)
		}
		// Other tasks' build output must not consume the worker's copy budget.
		if queue == root && strings.HasPrefix(rel, active+"/") {
			return false
		}
		parts := strings.Split(rel, "/")
		if len(parts) == 3 && slices.Contains([]string{"artifacts", "screenshots", "tmp"}, parts[2]) {
			return true
		}
		return skipReviewTaskBulk(rel, nil)
	}
	views, paths, err := snapshotRepositoryPaths(ctx, repo, workdir, sources, parent, skip)
	if err != nil {
		return nil, err
	}
	return &taskSnapshot{paths: paths, activate: func(mounts []Mount) (_ *workerTaskFiles, err error) {
		files := &workerTaskFiles{mounts: views}
		defer func() {
			if err != nil {
				if files.draft != "" {
					_ = os.RemoveAll(files.draft)
				}
			}
		}()
		if session != nil {
			files.draft, err = os.MkdirTemp(parent, runfiles.DraftPrefix("task", "outputs"))
			if err != nil {
				return nil, err
			}
			workspace := sessionWorkspace{repo: repo, workdir: workdir, queueViews: map[string]string{}, draft: files.draft, mounts: mounts, private: private, hidden: hidden}
			for i, q := range roots {
				if i >= len(views) || views[i].Target != queues[q] {
					return nil, errors.New("missing session queue view")
				}
				workspace.queueViews[q] = views[i].Source
			}
			files.mounts = append(files.mounts, Mount{Kind: Bind, Source: files.draft, Target: sessionOutputTarget})
			files.finish, err = session.StartSessionOutputs(workspace.prepare, workspace.refresh)
			if err != nil {
				return nil, err
			}
			return files, nil
		}
		rel, err := filepath.Rel(repo, root)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			return nil, errors.New("invalid assigned queue")
		}
		target := filepath.Join(workdir, rel)
		index := slices.IndexFunc(views, func(m Mount) bool { return m.Target == target })
		if index < 0 {
			return nil, errors.New("missing assigned queue view")
		}
		view := views[index].Source
		// These paths are in an unpublished host-only snapshot. Refuse any
		// alias before moving child folders outside it to become writable binds.
		for _, name := range []string{activeTaskState, active} {
			if info, e := os.Lstat(filepath.Join(view, name)); e != nil || !info.IsDir() {
				return nil, fmt.Errorf("assigned task view lacks a real %s folder", name)
			}
		}
		files.draft, err = os.MkdirTemp(parent, runfiles.DraftPrefix("task", "outputs"))
		if err != nil {
			return nil, err
		}
		check := taskOutputPolicy(repo, workdir, filepath.Join(rel, active), mounts, private)
		for _, name := range []string{"artifacts", "screenshots", "tmp"} {
			if err := check(name); err != nil {
				return nil, err
			}
			out := filepath.Join(files.draft, name)
			slot := filepath.Join(view, active, name)
			if info, e := os.Lstat(slot); e == nil {
				if !info.IsDir() {
					return nil, fmt.Errorf("invalid assigned task %s folder", name)
				}
				if err := os.Rename(slot, out); err != nil {
					return nil, err
				}
			} else if !errors.Is(e, os.ErrNotExist) {
				return nil, e
			}
			if err := os.Mkdir(slot, 0755); err != nil {
				return nil, err
			}
			files.mounts = append(files.mounts, Mount{Kind: Bind, Source: out, Target: filepath.Join(target, active, name)})
		}
		var showProposal func(string) error
		if outbox != "" {
			if len(views) != len(sources) || views[len(roots)].Target != queues[outbox] {
				return nil, errors.New("missing proposal outbox view")
			}
			showProposal = proposalRefresh(repo, outbox, views[len(roots)].Source, hidden)
			views = views[:len(roots)]
		}
		files.finish, err = server.StartOutputs(files.draft, check, taskViewRefresh(repo, rel, view, id, views, roots, hidden), showProposal)
		if err != nil {
			return nil, err
		}
		return files, nil
	}}, nil
}

// Recheck visibility before importing changes. A private or hidden file
// omitted from the worker's copy must not become a writable blank slot.
func taskOutputPolicy(repo, workdir, task string, mounts, private []Mount) func(string) error {
	covers := slices.Clone(private)
	for _, m := range mounts {
		if m.Kind != Bind || m.RO {
			covers = append(covers, m)
		}
	}
	return func(name string) error {
		rel := filepath.Join(task, name)
		target := filepath.Join(workdir, rel)
		if underPrivateFolder(target, covers) || strings.EqualFold(filepath.Base(name), shadowpath.CoopIgnoreFile) {
			return fmt.Errorf("task output %q is protected", name)
		}
		sources, err := openRepositorySources(repo)
		if err != nil {
			return err
		}
		defer sources.Close()
		// A new directory has no policy of its own yet. Its closest live
		// ancestor still supplies every applicable ignored path.
		for parent := filepath.Dir(rel); ; parent = filepath.Dir(parent) {
			dir, policy, err := shadowpath.OpenTree(sources.dir, sources.path, parent)
			if errors.Is(err, os.ErrNotExist) && parent != task && parent != "." {
				continue
			}
			if err != nil {
				return err
			}
			dir.Close()
			if policy.Shadowed(filepath.ToSlash(rel)) {
				return fmt.Errorf("task output %q is hidden by project policy", name)
			}
			return nil
		}
	}
}

// Keep the active folder in place while its child mounts are in use. A
// terminal move publishes a new, read-only snapshot with the saved evidence.
// The original mounts can still receive writes through old descriptors, but
// the channel has sealed their import before it calls this function.
func taskViewRefresh(repo, rel, view, id string, views []Mount, roots []string, hidden func(string, string) bool) func(string) error {
	retired := false
	return func(state string) error {
		if retired {
			return nil
		}
		switch state {
		case activeTaskState, "00_todo", "50_blocked", "99_done":
		default:
			return errors.New("unknown task state")
		}
		sources, err := openRepositorySources(repo)
		if err != nil {
			return err
		}
		defer sources.Close()
		dir, policy, err := sources.openTree(filepath.Join(rel, state, id))
		if err != nil {
			return err
		}
		defer dir.Close()
		staging, err := os.MkdirTemp(filepath.Dir(view), "refresh-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staging)
		next := filepath.Join(staging, "task")
		notes := []string{"task.md", "log.md", "state.md", "decision.md", "spec.md"}
		if err := copySourceTree(next, dir, policy, func(name string) bool {
			return hidden(filepath.Join(repo, rel), filepath.Join(state, id, name)) || state == activeTaskState && !slices.Contains(notes, name)
		}); err != nil {
			return err
		}
		active := filepath.Join(view, activeTaskState, id)
		if state == activeTaskState {
			for _, name := range notes {
				path := filepath.Join(next, name)
				info, err := os.Lstat(path)
				if errors.Is(err, os.ErrNotExist) {
					if err := os.Remove(filepath.Join(active, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
					continue
				}
				if err != nil || !info.Mode().IsRegular() {
					return fmt.Errorf("invalid task note %s", name)
				}
				if err := os.Rename(path, filepath.Join(active, name)); err != nil {
					return err
				}
			}
			for i, m := range views {
				if err := refreshQueueNotes(sources, repo, roots[i], m.Source, filepath.Join(repo, rel, activeTaskState, id), hidden); err != nil {
					return err
				}
			}
			return nil
		}
		dest := filepath.Join(view, state)
		if err := os.Mkdir(dest, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err := os.Lstat(dest)
		if err != nil || !info.IsDir() {
			return errors.New("invalid terminal task view")
		}
		if err := os.Rename(next, filepath.Join(dest, id)); err != nil {
			return err
		}
		// Docker Desktop releases its temporary deletion restrictions by
		// pathname. Moving the parent strands them on all three mountpoints.
		// The lease is already sealed. Retire the notes in the private view
		// and leave the mounts where the runtime attached them until exit.
		for _, name := range notes {
			if err := os.Remove(filepath.Join(active, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		retired = true
		return nil
	}
}

// withoutAbsentCovers drops each cover whose path is missing from the private copy mounted over its
// folder. The copy leaves hidden files out, so there is nothing to cover, and a container runtime
// cannot create the missing mount point in a read-only copy: the box would not start.
func withoutAbsentCovers(mounts, copies []Mount) []Mount {
	return slices.DeleteFunc(slices.Clone(mounts), func(m Mount) bool {
		if m.Kind != Decoy && m.Kind != DirDecoy && m.Kind != Policy {
			return false
		}
		source, deepest := "", ""
		for _, c := range copies {
			if rel, ok := strings.CutPrefix(m.Target, c.Target+"/"); ok && len(c.Target) > len(deepest) {
				source, deepest = filepath.Join(c.Source, rel), c.Target
			}
		}
		if deepest == "" {
			return false
		}
		_, err := os.Lstat(source)
		return errors.Is(err, os.ErrNotExist)
	})
}

// Refresh live notes only. A large archive or another task's build should
// never be copied again for a list, a proposal or a progress update.
func refreshQueueNotes(sources *repositorySources, repo, queue, view, assigned string, hidden func(string, string) bool) error {
	rel, err := filepath.Rel(repo, queue)
	if err != nil {
		return err
	}
	dir, policy, err := sources.openTree(rel)
	if err != nil {
		return err
	}
	defer dir.Close()
	live := []string{"00_todo", activeTaskState, "50_blocked"}
	staging, err := os.MkdirTemp(filepath.Dir(view), "notes-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	next := filepath.Join(staging, "next")
	if err := copySourceTree(next, dir, policy, func(name string) bool {
		parts := strings.Split(name, "/")
		return !slices.Contains(live, parts[0]) || filepath.Join(queue, name) == assigned || len(parts) >= 3 && !reviewTaskNotes[parts[2]] || hidden(queue, name)
	}); err != nil {
		return err
	}
	for _, state := range live {
		dest := filepath.Join(view, state)
		if err := os.Mkdir(dest, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, err := os.Lstat(dest); err != nil || !info.IsDir() {
			return errors.New("invalid task state folder")
		}
		from := filepath.Join(next, state)
		if info, err := os.Lstat(from); err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
			return errors.New("invalid source task state")
		}
		prior, err := os.ReadDir(dest)
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(from)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		seen := map[string]bool{}
		old := filepath.Join(staging, state)
		if err := os.Mkdir(old, 0700); err != nil {
			return err
		}
		for _, entry := range entries {
			seen[entry.Name()] = true
			if !entry.IsDir() {
				continue
			}
			path := filepath.Join(dest, entry.Name())
			if filepath.Join(queue, state, entry.Name()) == assigned {
				continue
			}
			if err := os.Rename(path, filepath.Join(old, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.Rename(filepath.Join(from, entry.Name()), path); err != nil {
				_ = os.Rename(filepath.Join(old, entry.Name()), path)
				return err
			}
		}
		for _, entry := range prior {
			if !entry.IsDir() || filepath.Join(queue, state, entry.Name()) == assigned {
				continue
			}
			if !seen[entry.Name()] {
				// Publish removal as a single rename. Deleting descendants
				// in place exposes a partially retired task to a live mount.
				if err := os.Rename(filepath.Join(dest, entry.Name()), filepath.Join(old, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
	}
	return nil
}

func proposalFile(name string) bool {
	id, ok := strings.CutSuffix(name, ".json")
	if !ok || len(id) != 32 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// New proposals are immutable. Refresh just the one the host wrote, under
// the same visibility policy used when building the initial outbox view.
func proposalRefresh(repo, outbox, view string, hidden func(string, string) bool) func(string) error {
	return func(name string) error {
		if !proposalFile(name) || hidden(outbox, name) {
			return errors.New("invalid proposal path")
		}
		rel, err := filepath.Rel(repo, outbox)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			return errors.New("invalid proposal outbox")
		}
		sources, err := openRepositorySources(repo)
		if err != nil {
			return err
		}
		defer sources.Close()
		dir, policy, err := sources.openTree(rel)
		if err != nil {
			return err
		}
		defer dir.Close()
		if policy.realRel != filepath.ToSlash(rel) || policy.Shadowed(filepath.ToSlash(filepath.Join(rel, name))) {
			return errors.New("proposal hidden")
		}
		body, err := safefile.ReadRegular(dir, name, maxFallbackFileBytes)
		if err != nil {
			return err
		}
		return config.WriteFileAtomicMode(filepath.Join(view, name), body, 0644)
	}
}

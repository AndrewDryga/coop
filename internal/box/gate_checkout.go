package box

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runfiles"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// GateCheckout owns only the throwaway copy on which project
// checks run. The source candidate is never mounted as this copy. A path,
// a fork identity or an isolated launch alone does not establish ownership.
type GateCheckout struct {
	withheld, private []string
	shares            *checkShares
	mu                sync.Mutex
	parent, dir, fork string
	identity          forkspace.Identity
	rebaseGit         string // only the disposable conflict resolver has a pinned replay
	preview           bool
	forkReview        bool
	worker            *workerAssignment
	draft             *workerDraft
	root, git         *os.File
	mergeSource       *os.File // pinned for the full merge gate, including legacy workspaces
	stopServices      func() error
	serviceBinding    [3]string
	stack             *mergeStack
	retain            bool
	sharing           *sharingChange
}

// NewGateCheckout pins the fresh directory before populate builds the
// independent repository. No caller can adopt an existing checkout.
func NewGateCheckout(cfg *config.Config, parent, fork, candidate string, populate func(string) error) (_ *GateCheckout, err error) {
	dir, err := PrivateReviewDir(cfg, parent, fork, candidate)
	if err != nil {
		return nil, err
	}
	root, err := safefile.OpenRoot(dir)
	if err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	g := &GateCheckout{dir: dir, parent: parent, root: root}
	defer func() {
		if err != nil {
			err = errors.Join(err, g.Close())
		}
	}()
	if err = populate(dir); err != nil {
		return nil, err
	}
	g.git, err = safefile.OpenDir(root, ".git")
	if err != nil {
		return nil, err
	}
	if err = g.Validate(); err != nil {
		return nil, err
	}
	return g, nil
}

// NewReviewGateCheckout keeps ordinary fork checks on the parent's usual
// policy and caches, with a different checkout from the host's review tools.
func NewReviewGateCheckout(cfg *config.Config, parent, fork, candidate string, populate func(string) error) (*GateCheckout, error) {
	g, err := NewGateCheckout(cfg, parent, fork, candidate, populate)
	if err != nil {
		return nil, err
	}
	g.preview = true
	return g, nil
}

func (g *GateCheckout) accepts(spec RunSpec) bool {
	if g.parent == "" || spec.Repo != g.dir || spec.GradeSnapshot || spec.Login || spec.FormatCorrection || spec.RepoReadOnly {
		return false
	}
	if g.mergeSource != nil {
		return !spec.Review && spec.Batch && spec.TaskTools == nil && spec.PolicyRepo == g.parent &&
			spec.ActivityKind == forkspace.ExecutionGate && spec.ActivityRepo == g.parent && spec.ForkName == "" && spec.ForkGeneration == "" &&
			spec.IsolatedParent == "" && spec.IsolatedFork == (forkspace.Identity{}) && spec.IsolatedTree == ""
	}
	if w := g.worker; w != nil && w.reviewKey != "" {
		return g.acceptsLocalReviewer(spec)
	}
	if spec.workerShell {
		return g.acceptsShell(spec)
	}
	if g.worker != nil && g.worker.session != nil {
		return g.worker.session.accepts(g.parent, spec)
	}
	if g.worker != nil && g.worker.localQueues != nil {
		return !spec.Review && spec.Batch && g.acceptsWorker(spec) && spec.PolicyRepo == g.parent &&
			spec.ActivityKind == forkspace.ExecutionLocalLoop && spec.ActivityRepo == g.parent &&
			spec.ForkName == "" && spec.ForkGeneration == "" &&
			spec.IsolatedParent == "" && spec.IsolatedFork == (forkspace.Identity{}) && spec.IsolatedTree == ""
	}
	if g.fork != "" {
		return !spec.Review && spec.Batch && g.acceptsWorker(spec) && spec.PolicyRepo == g.fork &&
			spec.ActivityKind == forkspace.ExecutionForkLoop && spec.ActivityRepo == g.parent &&
			spec.ForkName == g.identity.Name && spec.ForkGeneration == string(g.identity.Generation) &&
			spec.IsolatedParent == "" && spec.IsolatedFork == (forkspace.Identity{}) && spec.IsolatedTree == ""
	}
	if spec.PolicyRepo != g.parent {
		return false
	}
	if g.preview {
		return spec.Review && spec.Batch && spec.ActivityKind == forkspace.ExecutionReview && spec.ActivityRepo == g.parent &&
			spec.IsolatedParent == "" && spec.IsolatedFork == (forkspace.Identity{}) && spec.IsolatedTree == ""
	}
	return spec.IsolatedParent == g.parent
}

// Ordinary review keeps its regular caches. The parent mount exclusion
// applies to both the check and its services, independently of cache policy.
type gateMountScope struct {
	folder       localGitBase
	disposable   bool
	shares       *checkShares
	parent, fork string
	preview      bool
	draft        string
}

func (spec RunSpec) gateMounts() gateMountScope {
	if g := spec.gateCheckout; g != nil {
		var draft string
		var folder localGitBase
		if g.FolderSession() && g.draft != nil {
			folder = g.draft.edits.Host
		}
		if g.draft != nil {
			draft = g.dir
		}
		parent := g.parent
		if w := g.worker; w != nil && w.session != nil && w.session.Fork.Project != "" {
			parent = w.session.Fork.Project
		}
		return gateMountScope{folder: folder, draft: draft, disposable: true, parent: parent, fork: g.fork, shares: g.shares, preview: g.preview}
	}
	return gateMountScope{parent: spec.IsolatedParent}
}

func (g *GateCheckout) Dir() string { return g.dir }

// OpenPeerStore pins the same private store that the next agent command
// will use. The loop owns the returned descriptor.
func (g *GateCheckout) OpenPeerStore() (*os.File, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.git == nil {
		return nil, errors.New("missing private Git store")
	}
	if err := g.checkRoots(); err != nil {
		return nil, err
	}
	return safefile.CloneDir(g.git)
}

func gateDirectoryMatches(path string, pinned *os.File) bool {
	if pinned == nil {
		return false
	}
	held, err := pinned.Stat()
	if err != nil {
		return false
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || canonical != path {
		return false
	}
	actual, err := os.Lstat(path)
	return err == nil && actual.IsDir() && os.SameFile(held, actual)
}

func (g *GateCheckout) checkRoots() error {
	if g.retain {
		return fmt.Errorf("cleanup unconfirmed, retained disposable checkout at %s", g.dir)
	}
	if g.mergeSource != nil {
		if !gateDirectoryMatches(g.fork, g.mergeSource) {
			return errors.New("fork replaced during merge checks")
		}
		id, _, err := forkspace.ReadGeneration(g.parent, filepath.Base(g.fork))
		if err != nil || id != g.identity {
			return errors.Join(errors.New("fork generation changed during merge checks"), err)
		}
	}
	if w := g.worker; w != nil && w.session != nil && w.session.Fork.Project != "" {
		if err := w.session.checkWorkspace(g.parent); err != nil {
			return err
		}
	}
	if g.fork != "" && g.identity.Generation != "" {
		if err := forkspace.ValidateGenerationWorkspace(g.parent, g.identity); err != nil {
			return err
		}
	}
	if g.draft != nil && g.draft.edits != nil && !gateDirectoryMatches(hostFilesProject(g.parent), g.draft.edits.roots[0]) {
		return errors.New("local worker project changed")
	}
	if !gateDirectoryMatches(g.dir, g.root) || !g.FolderSession() && !gateDirectoryMatches(filepath.Join(g.dir, ".git"), g.git) {
		return errors.New("disposable check directory or Git store changed")
	}
	return nil
}

// Validate also checks objects and redirects before the host inspects a
// result. The caller runs one check at a time and accepts no live writers.
func (g *GateCheckout) Validate() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.retireServices(); err != nil {
		return err
	}
	return g.validateLocked()
}

// Bind retirement before the first Compose create, even if startup fails.
func (g *GateCheckout) bindServices(rt runtime.Runtime, workspace, owner string) error {
	if g == nil {
		return nil
	}
	if workspace != g.dir {
		return errors.New("wrong service checkout")
	}
	if err := g.checkRoots(); err != nil {
		return err
	}
	endpoint, daemon := rt.ComposeBinding()
	project := ComposeProjectFor(workspace, owner)
	binding := [3]string{endpoint, daemon, project}
	if g.serviceBinding != [3]string{} && g.serviceBinding != binding {
		return errors.New("disposable service project or runtime changed")
	}
	if g.draft != nil && g.draft.borrowed {
		// A provider does not own the other adapters' services or volumes.
		if owner == "" || g.draft.record.Owner != [2]string{endpoint, daemon} {
			return errors.New("editor services need the supervisor runtime")
		}
		g.serviceBinding = binding
		return nil
	}
	g.serviceBinding = binding
	g.stopServices = func() error { return stopWorkspaceServices(context.Background(), rt, workspace, project, true) }
	return nil
}

// A merge gate runs multiple commands against one set of services. Rejoin
// only the exact instances it started. Never repeat Compose up while a
// writable sidecar can change the sources being mounted.
type mergeStack struct {
	file, digest, network string
	started               startedServices
	instances             map[string]gateServiceInstance
}

type gateServiceInstance struct {
	id, start string
	completed bool
}

func (g *GateCheckout) observeStack(ctx context.Context, rt runtime.Runtime, file string, names []string) (map[string]gateServiceInstance, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	labels := map[string]string{composeProjectLabel: g.serviceBinding[2], composeWorkingDirLabel: filepath.Dir(file), composeOneoffLabel: "False"}
	instances := make(map[string]gateServiceInstance, len(names))
	for _, name := range names {
		labels[composeServiceLabel] = name
		current, found, err := rt.ObserveServiceContainer(ctx, labels)
		if err != nil || !found || current.ID == "" || (!current.Completed && !serviceContainerUp(current)) {
			return nil, errors.Join(fmt.Errorf("cannot confirm merge service %q", name), err)
		}
		instances[name] = gateServiceInstance{current.ID, current.StartedAt, current.Completed}
	}
	return instances, nil
}

func (g *GateCheckout) reuseStack(ctx context.Context, rt runtime.Runtime, file, network string) (startedServices, error) {
	previous := g.stack
	data, err := serviceComposeDefinition(ctx, file, g.dir, false)
	if err != nil || file != previous.file || network != previous.network || composeDigest(data) != previous.digest {
		return startedServices{}, errors.Join(errors.New("merge service definition changed between checks"), err)
	}
	current, err := g.observeStack(ctx, rt, file, previous.started.names)
	if err != nil || !maps.Equal(current, previous.instances) {
		return startedServices{}, errors.Join(errors.New("merge services changed between checks"), err)
	}
	return previous.started, nil
}

// Checks in the same gate share a service stack. Retire its writers once,
// before inspecting the final result or discarding a failed gate.
func (g *GateCheckout) retireServices() error {
	stop := g.stopServices
	g.stopServices = nil
	g.stack = nil
	if stop != nil && !g.retain {
		if !gateDirectoryMatches(g.dir, g.root) {
			g.retain = true
			return errors.New("disposable check folder changed before service cleanup")
		}
		if err := stop(); err != nil {
			g.retain = true
			return err
		}
	}
	if !g.retain && g.draft != nil {
		if err := g.draft.retire(); err != nil {
			g.retain = true
			return err
		}
	}
	return nil
}

func (g *GateCheckout) validateLocked() error {
	if err := g.checkRoots(); err != nil {
		return err
	}
	return validateWorkspaceStore(g, g.dir)
}

// KeepChanges releases the handles but preserves a completed resolution
// when the fork moved or publication could not finish. Never adopt it for
// a future run merely because it exists.
func (g *GateCheckout) KeepChanges() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft != nil || g.fork == "" || g.root == nil || g.stopServices != nil {
		return errors.New("no retired check checkout")
	}
	err := errors.Join(g.root.Close(), g.git.Close())
	what := "rebase"
	if g.worker != nil {
		what = "fork worker"
	}
	if g.forkReview {
		what = "fork review"
	}
	if g.mergeSource != nil {
		what = "merge check"
		err = errors.Join(err, g.mergeSource.Close())
		g.mergeSource = nil
	}
	g.root, g.git = nil, nil
	return errors.Join(fmt.Errorf("private %s kept at %s. Treat this checkout and its Git settings as untrusted", what, g.dir), err)
}

func (g *GateCheckout) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.root == nil {
		return nil
	}
	// An interactive checkout may still contain branches, stashes or
	// unsubmitted files, even after its foreground change was published.
	if g.worker != nil && g.worker.session != nil {
		return g.parkLocked()
	}
	return g.closeLocked(nil)
}

// Retry only the removal after the writers have stopped. A partial removal
// can already have deleted .git, but the checkout itself must still match
// the directory we opened, even after a wait for Docker Desktop.
func (g *GateCheckout) removeCheckout() error {
	remove := runfiles.RemoveAfterUnmount
	if g.draft != nil && g.draft.policyAliases {
		remove = runfiles.RemoveAfterPolicyUnmount
	}
	return remove(context.Background(), func() error {
		if !gateDirectoryMatches(g.dir, g.root) {
			return errors.New("disposable check folder changed during cleanup")
		}
		if g.draft != nil {
			// Retire the pins only after retiring and syncing draft.json.
			// A resumable draft must still have the inodes Git indexed.
			if err := forkspace.RemoveWorkerPolicies(g.draft.state, g.draft.record.Name); err != nil {
				return err
			}
			return g.draft.state.RemoveAll(g.draft.record.Name)
		}
		return os.RemoveAll(g.dir)
	})
}

func (g *GateCheckout) closeLocked(idleParent *os.Root) error {
	err := g.retireServices()
	if g.retain {
		err = errors.Join(err, g.checkRoots())
	} else if gateDirectoryMatches(g.dir, g.root) && (g.draft == nil || g.FolderSession() || gateDirectoryMatches(filepath.Join(g.dir, ".git"), g.git)) {
		if g.draft != nil {
			if e := g.draft.edits; e != nil {
				if p, err := e.readPublication(); err == nil && p.Request != "" && !p.Authorized {
					if err := e.retireInvitation(context.Background(), p); err != nil {
						return err
					}
				}
			}
			if err = g.draft.state.Remove(workerDraftFile); err == nil {
				if err = g.draft.lock.Sync(); err == nil {
					err = errors.Join(g.removeCheckout(), g.draft.state.RemoveAll(g.draft.record.Name+"-policies"))
					if g.draft.edits != nil {
						err = errors.Join(err, g.draft.state.RemoveAll(g.draft.record.Name+"-edits"))
					}
				}
			}
		} else {
			err = g.removeCheckout()
		}
	} else {
		err = errors.New("disposable check folder changed before cleanup")
	}
	if err == nil && idleParent != nil {
		// Non-recursive, while still holding the exclusive checkout lease.
		_ = idleParent.Remove(g.draft.record.Session.Key)
	}
	if g.git != nil {
		err = errors.Join(err, g.git.Close())
	}
	if g.mergeSource != nil {
		err = errors.Join(err, g.mergeSource.Close())
		g.mergeSource = nil
	}
	err = errors.Join(err, g.root.Close(), g.draft.close())
	g.draft = nil
	g.root, g.git = nil, nil
	return err
}

// Run keeps native Git changes in the same checkout across the project's
// checks. It cannot save settings for a subsequent job or its parent.
func (g *GateCheckout) Run(cfg *config.Config, rt runtime.Runtime, spec RunSpec) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.accepts(spec) {
		return -1, errors.New("disposable checkout does not match the project check")
	}
	if err := g.validateLocked(); err != nil {
		return -1, err
	}
	if g.mergeSource != nil {
		spec.Workdir = Workdir(cfg, g.fork)
	}
	ctx := spec.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if g.draft != nil {
		if e := g.draft.edits; e != nil {
			if len(g.draft.record.Completion) != 0 {
				return -1, errors.New("finish the pending task completion before running more commands")
			}
			if _, err := e.readPublication(); !errors.Is(err, os.ErrNotExist) {
				return -1, errors.Join(err, errors.New("finish the pending task update before running more commands"))
			}
		}
		bound, err := g.draft.startWriter(ctx, rt)
		if err != nil {
			return -1, err
		}
		rt = bound
	}
	spec.gateCheckout = g
	spec.GitChangesByCaller = true // Scratch refs are discarded, never report them as changes to the user’s repository.
	var stop func() error
	if g.draft != nil && g.draft.edits != nil && !g.draft.borrowed && g.worker.reviewKey == "" {
		var err error
		stop, err = g.draft.edits.watch(ctx)
		if err != nil {
			return -1, err
		}
	}
	code, err := Run(cfg, rt, spec)
	if stop != nil {
		err = errors.Join(err, stop())
	}
	return code, errors.Join(err, g.validateLocked())
}

type gateCheckoutKey struct{}

// Service mounts never inherit the foreground workload's writable Git policy.
type gateServiceKey struct{}

// A companion mount has its own protection, even during a private check.
func gateCheckoutForRoot(ctx context.Context, root string) *GateCheckout {
	if g, ok := ctx.Value(gateCheckoutKey{}).(*GateCheckout); ok && g.dir == root {
		return g
	}
	return nil
}

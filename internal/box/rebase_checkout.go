package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// NewMergeGateCheckout gives ordered merge checks the fork's exact files
// and installed dependencies. Parent policy still controls what may run.
// Older forks have no generation record, so pin the actual source too.
func NewMergeGateCheckout(ctx context.Context, cfg *config.Config, parent, ws, fork, head string) (*GateCheckout, error) {
	if !forkspace.ValidExistingName(fork) || forkspace.Workspace(parent, fork) != ws {
		return nil, errors.New("invalid merge check workspace")
	}
	id, exists, err := forkspace.ReadGeneration(parent, fork)
	if err != nil {
		return nil, err
	}
	if exists {
		if err := forkspace.ValidateGenerationWorkspace(parent, id); err != nil {
			return nil, err
		}
		if isolated, err := forkspace.IsolatedGeneration(parent, id); err != nil || isolated {
			return nil, errors.Join(errors.New("isolated merge requires its own gate"), err)
		}
	}
	var private, withheld []string
	if cfg != nil && cfg.Cache && exists {
		p, err := project.Load(parent)
		if err != nil {
			return nil, err
		}
		review, err := ReviewPrivateFolders(ws, p.Box.Private)
		if err != nil {
			return nil, err
		}
		private = review.effective()
	}
	pin, _, err := forkspace.Pin(ws)
	if err != nil {
		return nil, err
	}
	shares := &checkShares{source: ws, approved: trackedShares(ws)}
	g, err := NewGateCheckout(cfg, parent, ws, ws, func(dir string) error {
		return copyRebaseCheckout(ctx, ws, dir, head, nil, private, &withheld, shares)
	})
	if err != nil {
		return nil, errors.Join(err, pin.Close())
	}
	g.mergeSource, g.fork, g.identity, g.preview = pin, ws, id, true
	g.withheld, g.private, g.shares = withheld, private, shares
	shares.dir = g.dir
	if err := g.checkRoots(); err != nil {
		return nil, errors.Join(err, g.Close())
	}
	return g, nil
}

// NewForkReviewCheckout starts a review on the same independent source
// and queue layout as the fork checks. The caller owns it across retries.
func NewForkReviewCheckout(cfg *config.Config, spec RunSpec, head string) (*GateCheckout, RunSpec, error) {
	g, attempt, err := newForkCheckout(cfg, spec, head, "", nil)
	if err != nil {
		return nil, RunSpec{}, err
	}
	if !g.preview {
		return nil, RunSpec{}, errors.Join(errors.New("a private review requires an ordinary fork"), g.Close())
	}
	g.forkReview = true
	return g, attempt, nil
}

// NewRebaseGateCheckout keeps the fork's execution identity, policy, guest
// path and queue snapshots. Only the new working tree can reach the check.
func NewRebaseGateCheckout(cfg *config.Config, spec RunSpec, head string) (*GateCheckout, RunSpec, error) {
	return newForkCheckout(cfg, spec, head, "", nil)
}

// NewRebaseAttemptCheckout gives a conflict resolver the requested parent
// commit as well as the original fork, with no writable mounts of either.
func NewRebaseAttemptCheckout(cfg *config.Config, spec RunSpec, head, onto string) (*GateCheckout, RunSpec, error) {
	if !forkspace.ValidObjectID(onto) {
		return nil, RunSpec{}, errors.New("missing pinned rebase target")
	}
	return newForkCheckout(cfg, spec, head, onto, nil)
}

func newForkCheckout(cfg *config.Config, spec RunSpec, head, onto string, worker *workerRequest) (*GateCheckout, RunSpec, error) {
	id := forkspace.Identity{Name: spec.ForkName, Generation: forkspace.Generation(spec.ForkGeneration)}
	parent, ws := spec.ActivityRepo, spec.Repo
	if parent == "" || !forkspace.ValidExistingName(id.Name) || !forkspace.ValidGeneration(id.Generation) ||
		ws != forkspace.Workspace(parent, id.Name) || spec.PolicyRepo != "" || worker == nil && !slices.Equal(spec.LoopQueues, spec.RepoReadOnlyPaths) {
		return nil, RunSpec{}, errors.New("missing fork check identity or queue snapshot")
	}
	if err := forkspace.ValidateGenerationWorkspace(parent, id); err != nil {
		return nil, RunSpec{}, err
	}
	isolated, err := forkspace.IsolatedGeneration(parent, id)
	if err != nil {
		return nil, RunSpec{}, err
	}
	if isolated && onto != "" {
		return nil, RunSpec{}, errors.New("an isolated fork cannot receive the parent's commits")
	}
	return newWorkerCheckout(cfg, spec, head, onto, worker, id, isolated)
}

func newWorkerCheckout(cfg *config.Config, spec RunSpec, head, onto string, worker *workerRequest, id forkspace.Identity, isolated bool) (*GateCheckout, RunSpec, error) {
	var err error
	parent, ws := spec.ActivityRepo, spec.Repo
	views, modules := spec.LoopQueues, pinnedModules
	if worker != nil {
		if isolated || onto != "" {
			return nil, RunSpec{}, errors.New("private worker requires an ordinary assignment")
		}
		views, modules = worker.views(), workingModules
		if worker.session != nil {
			parent = ws
		}
		if worker.session != nil && worker.session.Folder {
			modules = folderFiles
		}
	}
	queues := make([]string, len(views))
	for i, root := range views {
		rel, err := filepath.Rel(ws, root)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return nil, RunSpec{}, errors.New("check queue outside fork")
		}
		queues[i] = rel
	}
	var private, withheld []string
	if _, lasting, err := lastingCheckout(spec); err != nil {
		return nil, RunSpec{}, err
	} else if lasting {
		p, err := project.Load(ws)
		if err != nil {
			return nil, RunSpec{}, err
		}
		review, err := ReviewPrivateFolders(ws, p.Box.Private)
		if err != nil {
			return nil, RunSpec{}, err
		}
		private = review.effective()
	}
	shares := &checkShares{source: ws, approved: trackedShares(ws)}
	populate := func(dir string, omitted []string, verify func(*filesystemSnapshot) error) error {
		// Only a live editor can reuse listings. Its baseline still rechecks
		// every directory and derives the sharing policy again under lock.
		var listings *directoryListings
		if worker != nil && worker.session != nil && editorKind(worker.session.Kind) && useDirectoryListings(ws) {
			listings = &directoryListings{}
		}
		if err := copyAndVerifyCheckout(spec.Ctx, ws, dir, head, queues, slices.Concat(private, omitted), &withheld, shares, modules, listings, verify); err != nil || onto == "" {
			return err
		}
		// The controller fetches by object ID without creating FETCH_HEAD.
		// CopyCheckGit only packs objects reachable from refs and the index.
		if err := forkspace.GitFetchPinnedContext(spec.Ctx, ws, dir, onto); err != nil {
			return fmt.Errorf("copy pinned rebase target: %w", err)
		}
		if err := forkspace.CopyLFSObjects(spec.Ctx, dir, head, forkspace.OwnLFS(ws), forkspace.ProjectLFS(parent)); err != nil {
			return err
		}
		return forkspace.CopyRebaseTargetLFS(spec.Ctx, dir, onto, forkspace.OwnLFS(ws), forkspace.ProjectLFS(parent, onto))
	}
	var g *GateCheckout
	if worker != nil {
		if !worker.session.validRevision(head) || (!spec.Batch && worker.session == nil) || spec.Login || spec.GradeSnapshot || spec.RepoReadOnly || spec.FormatCorrection || (spec.ActivityKind != forkspace.ExecutionForkLoop && worker.localQueues == nil) ||
			spec.IsolatedParent != "" || spec.IsolatedFork != (forkspace.Identity{}) || spec.IsolatedTree != "" {
			return nil, RunSpec{}, errors.New("invalid fork worker role")
		}
		draft, e := lockDraft(parent, id, worker.workerAssignment)
		if e != nil {
			return nil, RunSpec{}, e
		}
		g, err = draft.open(spec.Ctx, parent, id, *worker, head, private, &withheld, shares, populate)
		if err != nil {
			return nil, RunSpec{}, errors.Join(err, draft.close())
		}
	} else {
		g, err = NewGateCheckout(cfg, parent, ws, ws, func(dir string) error { return populate(dir, nil, (*filesystemSnapshot).revalidateFull) })
	}
	if err != nil {
		return nil, RunSpec{}, err
	}
	g.fork, g.identity, g.preview = ws, id, !isolated
	g.withheld, g.private, g.shares = withheld, private, shares
	shares.dir = g.dir
	if !editorKind(spec.ActivityKind) { // an editor's thread names them
		warnSkippedFiles(ws, shares.unreadable, shares.unlinked)
		warnWaitingLFS(ws, shares.waiting)
	}
	spec.PolicyRepo, spec.Repo, spec.Workdir = ws, g.dir, Workdir(cfg, ws)
	if runtime.GOOS == "darwin" && onto != "" {
		g.rebaseGit = rebaseGitScript(spec.Workdir, head, onto)
	}
	if worker == nil || worker.reviewKey != "" {
		for i, rel := range queues {
			queues[i] = filepath.Join(g.dir, rel)
		}
		spec.LoopQueues = queues
	}
	if (worker == nil || worker.reviewKey != "" || worker.session != nil || spec.TaskTools != nil) && !g.accepts(spec) {
		if g.draft != nil {
			return nil, RunSpec{}, errors.Join(errors.New("invalid worker role"), g.ParkWorker())
		}
		return nil, RunSpec{}, errors.Join(errors.New("invalid fork check role"), g.Close())
	}
	return g, spec, nil
}

func (spec RunSpec) executionWorkspace() string {
	if g := spec.gateCheckout; g != nil && g.fork != "" {
		return g.fork
	}
	return spec.Repo
}

// Capture policy before cloning changes every inode. In particular, an alias
// of a secret must not become public just because it now has its own inode.
func copyRebaseCheckout(ctx context.Context, source, dst, head string, queues, private []string, withheld *[]string, shares *checkShares) error {
	return copyPrivateCheckout(ctx, source, dst, head, queues, private, withheld, shares, pinnedModules)
}

type moduleSource uint8

const (
	pinnedModules moduleSource = iota
	workingModules
	folderFiles
)

func (m moduleSource) links(ctx context.Context, repo, head string) (map[string]string, error) {
	if m == workingModules {
		return forkspace.IndexedGitlinks(ctx, repo)
	}
	return forkspace.Gitlinks(ctx, repo, head)
}

func copyPrivateCheckout(ctx context.Context, source, dst, head string, queues, private []string, withheld *[]string, shares *checkShares, modules moduleSource) error {
	return copyAndVerifyCheckout(ctx, source, dst, head, queues, private, withheld, shares, modules, nil, (*filesystemSnapshot).revalidateFull)
}

func copyAndVerifyCheckout(ctx context.Context, source, dst, head string, queues, private []string, withheld *[]string, shares *checkShares, modules moduleSource, listings *directoryListings, verify func(*filesystemSnapshot) error) error {
	views := make([]string, len(queues))
	for i, rel := range queues {
		views[i] = filepath.Join(source, rel)
	}
	snap, err := snapshotScope{sourceOnly: true, listings: listings}.capture(source, ignoredProfile(source), nil, nil, views...)
	if err != nil {
		return err
	}
	root, err := safefile.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	payloads, err := forkspace.OpenWithheldFiles(ctx, source, modules != folderFiles)
	if err != nil {
		return err
	}
	shares.paths, shares.unreadable, shares.unlinked = slices.Clone(snap.shared), outsideFolders(snap.unreadable, private), outsideFolders(snap.unlinked, private)
	key := func(name string) string { return fsfilter.NormalizeName(name, snap.policy.Profile) }
	skip := map[string]bool{key(forkspace.GenerationMarkerName): true}
	if modules != pinnedModules {
		skip[key(serviceApprovalMarker)] = true
		skip[key(networkstate.ProjectApprovalMarker)] = true
	}
	// The copy holds an approved file as a person approved it. There, too, only the approval shows it:
	// the copy's own launch hides the name and mounts the approved bytes over it (visibleShares).
	approved := visibleShares(source, source, shares.approved)
	for rel := range snap.secretPaths() {
		if approved[rel] == "" {
			skip[key(rel)] = true
		}
	}
	for _, rel := range slices.Concat(private, snap.unreadable, snap.unlinked) {
		skip[key(rel)] = true
	}
	queue := map[string]bool{}
	for _, rel := range queues {
		skip[key(rel)] = true
		queue[key(rel)] = true
	}
	hideTasks := queue[".agent/tasks"]
	covered := func(rel string) bool {
		if strings.HasPrefix(rel, ".git/") || hideTasks && strings.HasPrefix(rel, ".agent/tasks/") {
			return true
		}
		for name := key(rel); name != "." && name != "/"; name = filepath.Dir(name) {
			if skip[name] || filepath.Base(name) == ".git" {
				return true
			}
		}
		return false
	}
	omitted := func(rel string) bool {
		if !covered(rel) {
			return false
		}
		*withheld = append(*withheld, rel)
		return true
	}
	var links map[string]string
	requested := map[string]string{}
	prepareGit := func() error {
		if snap.objects[".git/config"].mode&os.ModeSymlink != 0 {
			view := gitConfigView{snapshot: snap, workdir: "/workspace"}
			for rel, entry := range snap.objects {
				if entry.mode.IsDir() && privateServicePath(rel) {
					view.mounts = append(view.mounts, Mount{Target: "/workspace/" + rel})
				}
			}
			for _, rel := range slices.Concat(queues, private) {
				view.mounts = append(view.mounts, Mount{Target: "/workspace/" + rel})
			}
			config, route, err := view.read(source, nil, nil)
			if err != nil || route == "" {
				return errors.Join(err, ErrHostFilesChanged)
			}
			if err := forkspace.CopyCheckGitWithConfig(ctx, source, dst, head, omitted, append([]byte{}, config...)); err != nil {
				return err
			}
			again, _, err := view.read(source, &route, nil)
			if err != nil || !bytes.Equal(again, config) {
				return ErrHostFilesChanged
			}
		} else if err := forkspace.CopyCheckGit(ctx, source, dst, head, omitted); err != nil {
			return err
		}
		if modules == workingModules {
			// The linked file and every directory and link on its route
			// must be exportable before its raw rules enter the box.
			visible := func(rel string) bool {
				return !skip[key(rel)] && !privateServicePath(rel)
			}
			if err := forkspace.SeedWorkingGit(ctx, source, dst, head, visible); err != nil {
				return err
			}
			if err := forkspace.Exclude(dst, ".coop/"); err != nil {
				return err
			}
		}
		found, err := modules.links(ctx, dst, head)
		links = found
		return err
	}
	// Without populated submodules, the regular inputs and the private
	// Git store are independent. Keep all links out until Git has finished.
	parallel := modules == workingModules && snap.objects[".git/config"].mode&os.ModeSymlink == 0
	if parallel {
		for name := range snap.objects {
			if strings.HasSuffix(name, "/.git") {
				parallel = false
				break
			}
		}
	}
	if modules != folderFiles && !parallel {
		if err := prepareGit(); err != nil {
			return err
		}
	}
	var symlinks []string
	var files []string
	for _, name := range snap.orderedPaths() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			continue
		}
		entry := snap.objects[name]
		if covered(name) {
			if entry.mode.IsDir() && queue[key(name)] {
				if err := os.Mkdir(filepath.Join(dst, name), 0700); err != nil {
					return err
				}
			}
			continue
		}
		target := filepath.Join(dst, name)
		switch {
		case entry.mode.IsDir():
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
			// Plain project folders can contain standalone Git repositories.
			// Preserve independent stores, never an outside metadata pointer.
			if modules == folderFiles {
				if marker, ok := snap.objects[name+"/.git"]; ok && marker.mode.IsDir() {
					child := filepath.Join(source, name)
					if err := forkspace.ValidateIndependentGit(child); err != nil {
						return err
					}
					base, err := observeLocalBase(ctx, child)
					if err != nil {
						return err
					}
					if err := forkspace.CopyCheckGit(ctx, child, target, base.Head, func(rel string) bool { return omitted(filepath.Join(name, rel)) }); err != nil {
						return err
					}
					if err := forkspace.SeedWorkingGit(ctx, child, target, base.Head, nil); err != nil {
						return err
					}
				}
			}
			// Leave empty gitlinks uninitialized. Each populated module
			// gets its own store, never a pointer into the original fork.
			if commit := links[name]; commit != "" {
				if _, populated := snap.objects[name+"/.git"]; populated {
					if len(links) > 1024 || strings.Count(name, "/") > 128 {
						return errors.New("too many nested check modules")
					}
					child, err := forkspace.SubmoduleDirectory(source, name)
					if err != nil {
						return err
					}
					super := source
					for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
						if links[parent] != "" {
							super = filepath.Join(source, parent)
							break
						}
					}
					hide := func(path string) bool { return omitted(filepath.Join(name, path)) }
					if modules == workingModules {
						visible := func(rel string) bool { return !skip[key(rel)] && !privateServicePath(rel) }
						if want := requested[name]; want != "" {
							commit = want
						}
						if err := forkspace.CopyWorkingModule(ctx, source, super, child, target, commit, hide, visible, &shares.settings); err != nil {
							return err
						}
					} else if err := forkspace.CopyCheckModule(ctx, super, child, target, commit, hide); err != nil {
						return err
					}
					children, err := modules.links(ctx, target, commit)
					if err != nil {
						return err
					}
					if len(children) > 1024-len(links) {
						return errors.New("too many nested check modules")
					}
					var next map[string]string
					if modules == workingModules && len(children) != 0 {
						// Only already populated children are eligible. The
						// parent's update can advance their detached HEADs.
						next, _ = forkspace.Gitlinks(ctx, target, commit)
					}
					for rel, id := range children {
						links[filepath.Join(name, rel)] = id
						requested[filepath.Join(name, rel)] = next[rel]
					}
				}
			}
		case entry.mode.IsRegular():
			files = append(files, name)
		case entry.mode&os.ModeSymlink != 0:
			if parallel {
				symlinks = append(symlinks, name)
				continue
			}
			if err := copyCheckLink(root, name, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("cannot copy special check input %q", name)
		}
	}
	var git sync.WaitGroup
	var gitErr error
	if parallel {
		git.Go(func() { gitErr = prepareGit() })
	}
	var mu sync.Mutex
	var pointers []string
	copyErr := visitCheckoutFiles(ctx, files, func(name string) error {
		err := snap.copyCheckoutFile(root, name, filepath.Join(dst, name))
		if err == nil {
			var pointed bool
			if pointed, err = pointWithheldFile(ctx, payloads, dst, name); pointed {
				mu.Lock()
				pointers = append(pointers, name)
				mu.Unlock()
			}
		}
		if err != nil || approved[name] == "" {
			return err
		}
		if data, err := readTrackedShareAt(dst, name); err != nil || composeDigest(data) != approved[name] {
			return errors.Join(fmt.Errorf("%s changed while the checkout was copied, so it is hidden again. Start again", name), err)
		}
		return nil
	})
	git.Wait()
	if err := errors.Join(gitErr, copyErr); err != nil {
		return err
	}
	if err := payloads.SettleIndex(ctx, dst, pointers); err != nil {
		return err
	}
	if len(pointers) > 0 {
		shares.waiting = payloads.Waiting(ctx)
	}
	for _, name := range symlinks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := copyCheckLink(root, name, filepath.Join(dst, name)); err != nil {
			return err
		}
	}
	return verify(snap)
}

// ErrDesktopBriefChanged marks a regular file the desktop atomically
// replaced. A retry must inventory the entire project again.
var ErrDesktopBriefChanged = errors.New("desktop project status changed during checkout")

func (s *filesystemSnapshot) copyCheckoutFile(root *os.File, name, dst string) error {
	replaced := false
	err := forkspace.CopyCheckFile(root, name, dst, func(info os.FileInfo) bool {
		id, ok := identityOf(info)
		replaced = ok && id != s.objects[name].id
		return ok && !replaced
	})
	if strings.HasPrefix(name, desktopBrief+"/") && (replaced || errors.Is(err, os.ErrNotExist)) {
		return ErrDesktopBriefChanged
	}
	if err != nil {
		return fmt.Errorf("copy check input %q: %w", name, err)
	}
	return nil
}

// pointWithheldFile puts the committed pointer in the place of a payload that the project withholds from
// boxes. It looks at the copy, so a file that the person's Git LFS fills meanwhile is not missed.
// pointed reports that it did.
func pointWithheldFile(ctx context.Context, payloads *forkspace.WithheldFiles, dst, name string) (pointed bool, err error) {
	if any, err := payloads.Any(ctx, name); err != nil || !any {
		return false, err
	}
	target := filepath.Join(dst, name)
	file, err := os.Open(target)
	if err != nil {
		return false, err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	if err := errors.Join(err, file.Close()); err != nil {
		return false, err
	}
	pointer, err := payloads.Pointer(ctx, name, hex.EncodeToString(hash.Sum(nil)))
	if err != nil || pointer == nil {
		return false, err
	}
	info, err := os.Lstat(target)
	if err != nil {
		return false, err
	}
	if err := os.Remove(target); err != nil {
		return false, err
	}
	if err := os.WriteFile(target, pointer, 0600); err != nil {
		return false, err
	}
	return true, os.Chmod(target, info.Mode().Perm())
}

// Only regular files are independent. Limit simultaneous reads and join
// every worker before validating, saving or removing a checkout.
func visitCheckoutFiles(ctx context.Context, names []string, work func(string) error) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var workers sync.WaitGroup
	n := min(len(names), 4)
	for start := range n {
		workers.Go(func() {
			for i := start; i < len(names) && ctx.Err() == nil; i += n {
				if err := work(names[i]); err != nil {
					stop(err)
					return
				}
			}
		})
	}
	workers.Wait()
	return context.Cause(ctx)
}

func copyCheckLink(root *os.File, name, target string) error {
	parent := filepath.Dir(name)
	dir := root
	if parent != "." {
		child, err := safefile.OpenDir(root, parent)
		if err != nil {
			return err
		}
		defer child.Close()
		dir = child
	}
	value, err := safefile.ReadLink(dir, filepath.Base(name))
	if err != nil {
		return err
	}
	return os.Symlink(value, target)
}

// The source's approval anchor stays outside the check. Only paths granted
// both at capture and admission, still regular files in both trees, qualify.
type checkShares struct {
	source, dir string
	paths       []string
	unreadable  []string       // folders the copy went without
	unlinked    []string       // files it went without (unaccountedLinks)
	approved    []approvedFile // what a private copy for a box may hold; a service's copy has none
	settings    []forkspace.ModuleSetting
	waiting     error // why Git LFS files in it are pointers for now (forkspace.WithheldLFS.Waiting)
}

func (s *checkShares) forRoot(root string) []string {
	if s == nil || s.dir != root {
		return sharedIgnoredFiles(root)
	}
	return regularIgnoredFiles(root, slices.DeleteFunc(sharedIgnoredFiles(s.source), func(rel string) bool { return !slices.Contains(s.paths, rel) }))
}

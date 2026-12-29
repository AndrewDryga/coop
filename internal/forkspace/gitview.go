package forkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"golang.org/x/sys/unix"
)

// Every repository coop runs git against is agent-writable, and git executes whatever the
// repository's configuration names: clean/smudge/process filters and textconv drivers on status,
// diff, checkout, rebase and apply; merge drivers on rebase. GitHardening blanks the fixed-name
// knobs, but a driver's name is arbitrary, and enumerating the names first misses included config
// and loses the race against an agent writing the config between the enumeration and git's own read
// of it.
//
// The trusted view closes the whole class: host git never reads the repository's configuration.
// GIT_DIR points at a coop-owned directory whose config coop generated from an allowlist
// (gitview_config.go), while the real object store, refs, reflogs and index sit behind it —
// objects/refs/logs/packed-refs/shallow as symlinks into the real (common) git dir, HEAD as a
// regenerated copy (git rejects a symlinked HEAD whose target is not refs/…), the real index named
// by GIT_INDEX_FILE. Nothing hooks/info/attributes/config.worktree/modules may name can be found,
// so an in-tree .gitattributes that assigns a driver refers to nothing and is inert. It is
// race-free by construction: git reads exactly the bytes coop wrote.
//
// Writes are safe when they touch loose refs, the index and files: those land inside the
// symlinked directories or on the real index. A write that REPLACES a top-level entry by rename —
// packed-refs (pack-refs, deleting a packed branch), the worktree list, HEAD itself (symbolic-ref)
// — would land in the view, so those run through GitRefCommand on the real git dir instead; they
// pass no content through a driver. Auto-gc is disabled under the view for the same reason.
//
// Production views persist per git directory, so an interrupted rebase can be recovered by the
// next coop process. Refresh uses invocation-private scratch files and leaves an in-flight
// operation's HEAD alone. A test binary must name its own root (internal/testutil/teststate does).

// gitViewHardening is appended after GitHardening on every view-side command: no auto-gc or
// maintenance (they pack refs), no pruning and no commit-graph writes. These defaults
// alone do not prevent submodule descent: .gitmodules can override ignore settings.
// TrustedGitCommand enforces the command-level policy for every view and snapshot.
var gitViewHardening = []string{
	"-c", "gc.auto=0",
	"-c", "maintenance.auto=false",
	// The index lives outside this GIT_DIR. A split base created here
	// would disappear with the view. Keep our writes self-contained,
	// without changing the user's choice for subsequent native Git writes.
	"-c", "core.splitIndex=false",
	"-c", "fetch.writeCommitGraph=false",
	// The box can write objects/info/commit-graph, which git reads for parents and generation
	// numbers instead of the commit objects: ancestry answers must come from the objects alone.
	"-c", "core.commitGraph=false",
	"-c", "fetch.prune=false",
	"-c", "diff.ignoreSubmodules=all",
	"-c", "status.submoduleSummary=false",
	"-c", "submodule.recurse=false",
}

type gitView struct {
	// mu serializes this view's refresh and guards workTree. A refresh reads files a box can
	// replace, so it never runs under gitViewsMu: one repository's slow or refused refresh holds
	// up only its own commands.
	mu        sync.Mutex
	workTree  string
	gitDir    string // the worktree's own git dir (HEAD, index, logs/HEAD)
	commonDir string // objects, refs, packed-refs, config — same as gitDir for a plain clone
	dir       string
	// configSource holds the repository config bytes the last refresh projected, and config their
	// projection; projected says there is one.
	configSource, config []byte
	projected            bool
	sparseConfig         [][]byte // snapshot only, never passed to Git
	hashBytes            int      // object ID width in Git index records
}

var (
	gitViewsMu   sync.Mutex              // guards the map and the root, never a refresh
	gitViews     = map[string]*gitView{} // by git dir
	gitViewsRoot string
)

// GitViewRootEnv overrides where views live, and a test binary must set it. Without it, coop uses
// coop/gitviews in the XDG state folder (GitViewRoot), where a view outlives the process: an
// interrupted rebase keeps its state there for the next `coop fork merge` to recover.
const GitViewRootEnv = "COOP_GITVIEW_ROOT"

// GitViewRoot is where views live: GitViewRootEnv, else coop/gitviews in the XDG state folder
// ($XDG_STATE_HOME, else ~/.local/state), beside the network records. A run with its own
// XDG_STATE_HOME keeps its views there and writes nothing in the real one. A view is rebuilt on its
// next use, so a run elsewhere costs only that. No box may mount it (box.authorityProtection fences
// it): host git trusts the config a view holds.
func GitViewRoot() (string, error) {
	if root := os.Getenv(GitViewRootEnv); root != "" {
		return root, nil
	}
	if strings.HasSuffix(os.Args[0], ".test") {
		// A per-process temporary root could stand in here, but every test binary that never removed
		// it would leave one behind in the temp directory.
		return "", fmt.Errorf("a test binary must set %s (internal/testutil/teststate does)", GitViewRootEnv)
	}
	return defaultGitViewRoot()
}

func defaultGitViewRoot() (string, error) {
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(state) {
		return "", errors.New("git views need XDG_STATE_HOME to be an absolute path")
	}
	return filepath.Join(state, "coop", "gitviews"), nil
}

// GitCommand builds `git -C dir <hardening> <args>` under the trusted view of dir's repository.
// It is the one way host code runs git against a working tree; see the package comment.
func GitCommand(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	return GitCommandWithEnv(ctx, dir, os.Environ(), args...)
}

// GitCommandWithEnv is GitCommand with a caller-chosen base environment (extra GIT_CONFIG_*
// entries, a private HOME); the repository-locating variables are still the view's own.
func GitCommandWithEnv(ctx context.Context, dir string, env []string, args ...string) (*exec.Cmd, error) {
	_, viewEnv, err := openGitView(ctx, dir, env)
	if errors.Is(err, errNoRepository) {
		// No repository above dir, so git reports that in its own words. It must not look for one
		// itself when it starts: a box that made a .git, with a filter driver in its config, after
		// this check would have host git run that driver. A git dir that cannot exist stops the
		// search, and the ceiling keeps it below dir's parent.
		noRepository := append(withoutGitEnv(env), "GIT_DIR="+noGitDir, "GIT_CEILING_DIRECTORIES="+filepath.Dir(filepath.Clean(dir)))
		cmd := TrustedGitCommand(ctx, dir, noRepository, args...)
		return cmd, nil
	}
	if err != nil {
		return nil, err
	}
	if gitReadsOnly(args) {
		viewEnv = append(viewEnv, "GIT_OPTIONAL_LOCKS=0")
	}
	cmd := TrustedGitCommand(ctx, dir, viewEnv, args...)
	return cmd, nil
}

// gitReadVerbs never need to write the index, so a view runs them with optional locks off. git
// status otherwise refreshes the real index as a side effect, under index.lock: in a fork that coop
// fork rm is deleting at that moment, or in a checkout where an agent is committing. Porcelain diff
// refreshes the index whatever GIT_OPTIONAL_LOCKS says (refresh_index_quietly in git's
// builtin/diff.c), so a diff of the work tree that must not write also sets
// diff.autoRefreshIndex=false, as WorkspaceChanges does.
var gitReadVerbs = []string{"status", "diff", "diff-files", "diff-index", "diff-tree", "show", "log",
	"rev-parse", "rev-list", "merge-base", "ls-files", "ls-tree", "cat-file", "for-each-ref", "show-ref",
	"check-attr", "check-ignore", "count-objects"}

// gitReadsOnly reports whether args, after their leading -c settings, run one of gitReadVerbs.
func gitReadsOnly(args []string) bool {
	i := 0
	for i+1 < len(args) && args[i] == "-c" {
		i += 2
	}
	return i < len(args) && slices.Contains(gitReadVerbs, args[i])
}

var errNoRepository = errors.New("not inside a git repository")

// noGitDir is a git dir no one can create: nothing can be made below /dev/null, which is a file.
const noGitDir = "/dev/null/coop-no-repository"

// GitRefCommand builds a hardened git command on the REAL git dir, for the few operations that
// replace a top-level git-dir entry by rename and so cannot run under the view: pack-refs and the
// deletion of a packed ref, update-ref, a writing symbolic-ref, worktree add/remove. None of them
// passes worktree content through a filter or diff driver; hooks are blanked by the hardening. Git
// finds the repository itself here, so checkRefRepository first makes sure it finds a view's.
func GitRefCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := TrustedGitCommand(ctx, dir, withoutGitEnv(os.Environ()), args...)
	if err := refOnlyGitArgs(args); err != nil {
		cmd.Err = err
		return cmd
	}
	err := validateIsolatedGitAccess(dir)
	// git init makes the folder's own repository and never searches above it.
	if err == nil && (len(args) == 0 || args[0] != "init") {
		err = checkRefRepository(dir)
	}
	if err != nil {
		cmd.Err = err
	}
	return cmd
}

// checkRefRepository makes sure git, which searches for the repository itself under
// GitRefCommand, stops at the one a view of dir uses: gitDirsOf refuses a search that climbs to
// the home folder or above, and git passes over a git dir it cannot use, as a .git a box emptied
// or half deleted is, and climbs on, to a home folder kept in Git among others. With no
// repository anywhere above dir, git reports that itself.
func checkRefRepository(dir string) error {
	gitDir, commonDir, err := gitDirsOf(dir)
	if errors.Is(err, errNoRepository) {
		return nil
	}
	if err != nil {
		return err
	}
	if !gitCanUse(gitDir, commonDir) {
		return fmt.Errorf("%s is not a Git repository git can use: it has no valid HEAD, objects or refs; "+
			"restore the folder's .git, or run git init in it", gitDir)
	}
	return nil
}

// gitCanUse is the test git's search puts to a git dir it meets (is_git_directory in git's
// setup.c): objects and refs folders in its common dir, and a HEAD that names a ref or a commit.
func gitCanUse(gitDir, commonDir string) bool {
	for _, name := range []string{"objects", "refs"} {
		if unix.Access(filepath.Join(commonDir, name), unix.X_OK) != nil {
			return false
		}
	}
	head := filepath.Join(gitDir, "HEAD")
	if target, err := os.Readlink(head); err == nil {
		return strings.HasPrefix(target, "refs/") // the linked HEAD old git wrote
	}
	data, err := readGitFile(head)
	if err != nil {
		return false
	}
	if ref, symbolic := strings.CutPrefix(string(data), "ref:"); symbolic {
		return strings.HasPrefix(strings.TrimLeft(ref, " \t\r\n"), "refs/")
	}
	return ValidObjectID(strings.TrimRight(string(data), "\r\n"))
}

// CloseGitViews forgets this process's views, so the next command resolves the root again.
func CloseGitViews() {
	gitViewsMu.Lock()
	defer gitViewsMu.Unlock()
	gitViewsRoot = ""
	gitViews = map[string]*gitView{}
}

func gitViewRoot() (string, error) {
	if gitViewsRoot != "" {
		return gitViewsRoot, nil
	}
	root, err := GitViewRoot()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	gitViewsRoot = root
	return root, nil
}

// GitScratchDir creates a private directory for transient Git state and
// setup mirrors. A box cannot mount the Git view root, but it may share
// TMPDIR with the host. The caller removes the directory when finished.
func GitScratchDir(repo string) (string, error) {
	root, err := GitViewRoot()
	if err != nil {
		return "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if within(root, repo) {
		return "", errors.New("host Git views must be outside the checkout")
	}
	// A missing state folder can be below an alias of a project
	// subdirectory. Even a refused preview must not create it there.
	for parent := root; ; parent = filepath.Dir(parent) {
		resolved, err := filepath.EvalSymlinks(parent)
		if errors.Is(err, os.ErrNotExist) && parent != filepath.Dir(parent) {
			continue
		}
		if err != nil {
			return "", err
		}
		if within(resolved, repo) {
			return "", errors.New("host Git views must be outside the checkout")
		}
		break
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if within(root, repo) {
		return "", errors.New("host Git views must be outside the checkout")
	}
	pid := os.Getpid()
	return os.MkdirTemp(root, fmt.Sprintf("snapshot-%d-%x-", pid, ProcStartToken(pid)))
}

// openGitView brings workTree's view up to date and returns it with the environment that runs git
// under it, built from base. The environment is built under the view's lock: once the lock is
// free, a command reaching the same git dir by another path moves the view to that path.
func openGitView(ctx context.Context, workTree string, base []string) (*gitView, []string, error) {
	if err := validateIsolatedGitAccess(workTree); err != nil {
		return nil, nil, err
	}
	gitDir, commonDir, err := gitDirsOf(workTree)
	if err != nil {
		return nil, nil, err
	}
	view, err := cachedGitView(gitDir, commonDir)
	if err != nil {
		return nil, nil, err
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	// One git dir can serve successive worktree paths (git reuses a removed worktree's slot under
	// .git/worktrees/<name>), so the view follows the path it is asked for — and the state an
	// operation left behind in the previous worktree's life goes with that life. A view new to this
	// process keeps what it finds: that is how an interrupted rebase reaches the next coop.
	fresh := view.workTree == ""
	if view.workTree != workTree {
		if !fresh {
			if err := view.clearOperationState(); err != nil {
				return nil, nil, err
			}
		}
		view.workTree = workTree
	}
	// Another coop's daily sweep may have removed the folder, or be removing it, while its
	// repository was away (an unplugged disk, a re-clone); laying it out again is safe to repeat,
	// so a process never fails until a restart.
	err = os.MkdirAll(view.dir, 0o700)
	if err == nil {
		err = view.populate(ctx)
	}
	if err != nil {
		if fresh {
			// A view this process never laid out is not kept, so the next command still finds it
			// new and keeps the state an earlier command left in it.
			view.workTree = ""
			forgetGitView(view)
		}
		return nil, nil, fmt.Errorf("trusted git view of %s: %w", workTree, err)
	}
	if err := view.checkLiveIndex(ctx); err != nil {
		return nil, nil, err
	}
	return view, view.envFrom(base), nil
}

// forgetGitView drops view from this process's cache, unless another view already took its place.
func forgetGitView(view *gitView) {
	gitViewsMu.Lock()
	defer gitViewsMu.Unlock()
	if gitViews[view.gitDir] == view {
		delete(gitViews, view.gitDir)
	}
}

// cachedGitView returns this process's view of gitDir, adding it on first use; the caller lays it
// out under the view's own lock.
func cachedGitView(gitDir, commonDir string) (*gitView, error) {
	gitViewsMu.Lock()
	defer gitViewsMu.Unlock()
	if view := gitViews[gitDir]; view != nil {
		return view, nil
	}
	root, err := gitViewRoot()
	if err != nil {
		return nil, fmt.Errorf("git view root: %w", err)
	}
	sum := sha256.Sum256([]byte(gitDir))
	view := &gitView{gitDir: gitDir, commonDir: commonDir, dir: filepath.Join(root, hex.EncodeToString(sum[:8]))}
	gitViews[gitDir] = view
	return view, nil
}

// removeGitView drops this process's and the disk's view of gitDir. A view is named by its git
// dir's path alone, so one left behind would hand its rebase state and HEAD to the next repository
// made at that path. Nothing under the view root is followed.
func removeGitView(gitDir string) error {
	gitViewsMu.Lock()
	defer gitViewsMu.Unlock()
	delete(gitViews, gitDir)
	path := gitViewsRoot
	if path == "" {
		var err error
		if path, err = GitViewRoot(); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	sum := sha256.Sum256([]byte(gitDir))
	name := hex.EncodeToString(sum[:8])
	if info, err := root.Lstat(name); err != nil || !info.IsDir() {
		return nil
	}
	return root.RemoveAll(name)
}

// RepositoryRoot is the folder holding the nearest `.git` at or above dir, by the rules gitDirsOf
// follows, so the folder Coop takes for a project and the git dir its views read never disagree.
// ok is false when no folder up to the filesystem root holds one.
func RepositoryRoot(dir string) (root string, ok bool, err error) {
	root, _, err = nearestGitDir(dir)
	if errors.Is(err, errNoRepository) {
		return "", false, nil
	}
	return root, err == nil, err
}

// nearestGitDir finds the nearest `.git` at or above dir the way git does: a directory, or a
// `gitdir: <path>` file for a linked worktree or a submodule. A `.git` that cannot be stat'd, a
// dangling link say, or that is neither a folder nor a regular file is passed over as git passes
// it. It returns the folder holding that `.git` and the git dir it names, or errNoRepository.
func nearestGitDir(dir string) (root, gitDir string, err error) {
	for ; ; dir = filepath.Dir(dir) {
		dotGit := filepath.Join(dir, ".git")
		info, statErr := os.Stat(dotGit)
		switch {
		case statErr == nil && info.IsDir():
			return dir, dotGit, nil
		case statErr == nil && info.Mode().IsRegular():
			// Followed as git follows it, so a box can aim it at any host file; errors then quote
			// only what follows a leading "gitdir:", which no file but another git pointer holds.
			data, err := readGitFile(dotGit)
			if err != nil {
				return "", "", err
			}
			target := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
			if target == "" || !strings.HasPrefix(strings.TrimSpace(string(data)), "gitdir:") {
				return "", "", fmt.Errorf("%s is not a git directory pointer", dotGit)
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(dir, target)
			}
			return dir, filepath.Clean(target), nil
		}
		if parent := filepath.Dir(dir); parent == dir {
			return "", "", errNoRepository
		}
	}
}

// gitDirsOf resolves the worktree's git dir and common dir the way git does, without running
// git: the nearest `.git` above workTree — a directory, or a `gitdir: <path>` file for a linked
// worktree — and that dir's `commondir` pointer when it has one. Symlinks are resolved first so
// one repository has one view. A linked worktree's git dir must name this worktree back, and a
// repository the walk climbs to may not be the home folder or a folder above it.
func gitDirsOf(workTree string) (gitDir, commonDir string, err error) {
	return resolveGitDirs(workTree, true, readGitConfigNoFollow)
}

// resolveGitDirs is gitDirsOf. checkStores is false only for the superproject a submodule's check
// resolves: Coop runs no git there, and checking its store again at every nesting level, on every
// command, would cost far more than the submodule's own checks.
func resolveGitDirs(workTree string, checkStores bool, read func(string) ([]byte, error)) (gitDir, commonDir string, err error) {
	abs, err := filepath.Abs(workTree)
	if err != nil {
		return "", "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	// A bare repository (coop's own audit snapshots) is its own git dir: no .git, but HEAD and
	// an object store right here. A box can lay out a folder the same way, so its store is
	// checked like any other; Coop's own bare stores share objects through alternates, not links.
	if fileExists(filepath.Join(abs, "HEAD")) && fileExists(filepath.Join(abs, "objects")) && !fileExists(filepath.Join(abs, ".git")) {
		if checkStores {
			if err := checkStoreLinks(abs, abs); err != nil {
				return "", "", err
			}
		}
		return abs, abs, nil
	}
	root, gitDir, err := nearestGitDir(abs)
	if errors.Is(err, errNoRepository) {
		return "", "", fmt.Errorf("%s: %w", workTree, errNoRepository)
	}
	if err != nil {
		return "", "", err
	}
	// A box that deletes the folder's own .git moves the walk up to whatever repository holds the
	// folder, a home folder kept in Git among them, and host git would then read and write that
	// repository; box.FindRepo never climbs to one either. A folder that holds the .git itself
	// still names its repository, the home folder's own .git included. The refusal is not
	// errNoRepository, on which GitCommand and GitRefCommand run plain git, and plain git climbs
	// there by itself.
	if root != abs {
		if home, above := shadowpath.HomeOrAbove(root); above {
			return "", "", fmt.Errorf("%s has no .git of its own, and the nearest Git repository above it is %s, "+
				"at your home folder %s or above it, where co:op does not run git for a folder inside it; "+
				"restore the folder's .git, or run git init in it", workTree, root, home)
		}
	}
	if real, err := filepath.EvalSymlinks(gitDir); err == nil {
		gitDir = real
	}
	commonDir = gitDir
	data, err := readGitPointerNoFollow(filepath.Join(gitDir, "commondir"))
	if errors.Is(err, os.ErrNotExist) {
		// No commondir: the folder's own .git, or a submodule's git dir in its superproject.
		if gitDir != filepath.Join(root, ".git") {
			if err := checkSubmoduleWith(root, gitDir, read); err != nil {
				return "", "", err
			}
		}
		if checkStores {
			if err := checkStoreLinks(gitDir, commonDir); err != nil {
				return "", "", err
			}
		}
		return gitDir, commonDir, nil
	}
	if err != nil {
		return "", "", err
	}
	if gitDir == filepath.Join(root, ".git") {
		return "", "", redirectError(filepath.Join(gitDir, "commondir"), strings.TrimSpace(string(data)),
			"Git writes commondir only for linked worktrees; if this repository is not one, delete it.")
	}
	target := strings.TrimSpace(string(data))
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitDir, target)
	}
	if real, err := filepath.EvalSymlinks(target); err == nil {
		target = real
	}
	commonDir = filepath.Clean(target)
	// A git dir with its own common dir is a linked worktree's, reached through a `gitdir:` file or
	// a link, which a box can aim at any repository's worktree.
	if commonDir != gitDir {
		if err := checkLinkedWorktree(root, gitDir, commonDir, readGitPointerNoFollow); err != nil {
			return "", "", err
		}
	}
	if checkStores {
		if err := checkStoreLinks(gitDir, commonDir); err != nil {
			return "", "", err
		}
	}
	return gitDir, commonDir, nil
}

// redirectError refuses a pointer that would take host git out of the repository: a box can write
// every file in .git, and a reset or review through such a pointer would carry another
// repository's files into the box.
func redirectError(file, target, fix string) error {
	return fmt.Errorf("%s points Git at %s, outside this repository. co:op's Git does not follow pointers a box "+
		"could have written there. %s", file, target, fix)
}

// checkSubmodule proves that gitDir, named by root's .git file or link and holding no commondir,
// is root's submodule git dir. Git keeps one under the modules folder of the repository above
// root, with core.worktree naming root back; a box can point at a sibling submodule, but cannot
// make the sibling's backlink name its own folder. `git init --separate-git-dir` leaves the same
// pointer with nothing proving whose it is.
func checkSubmodule(root, gitDir string) error {
	return checkSubmoduleWith(root, gitDir, readGitConfigNoFollow)
}

func checkSubmoduleWith(root, gitDir string, read func(string) ([]byte, error)) error {
	dotGit := filepath.Join(root, ".git")
	fix := "Restore this folder's own .git."
	if filepath.Base(gitDir) != ".git" && !slices.Contains([]string{"worktrees", "modules"}, filepath.Base(filepath.Dir(gitDir))) {
		// Nothing else can own a folder git keeps nowhere else, so it is most likely this
		// repository's own, moved away by `git init --separate-git-dir`.
		fix = "If it is this repository's own Git folder, move it back: rm " + dotGit + " && mv " + gitDir + " " +
			dotGit + " && git config --unset core.worktree"
	}
	parent := filepath.Dir(root)
	if parent == root {
		return redirectError(dotGit, gitDir, fix)
	}
	superGitDir, superCommonDir, err := resolveGitDirs(parent, false, read)
	if errors.Is(err, errNoRepository) {
		return redirectError(dotGit, gitDir, fix)
	}
	if err != nil {
		return fmt.Errorf("%s names %s, which only a submodule could use, and its superproject cannot be used: %w", dotGit, gitDir, err)
	}
	if !within(gitDir, filepath.Join(superGitDir, "modules")) && !within(gitDir, filepath.Join(superCommonDir, "modules")) {
		return redirectError(dotGit, gitDir, fix)
	}
	backlink, err := configuredWorktree(gitDir, read)
	if err != nil {
		return err
	}
	if backlink == "" {
		return redirectError(dotGit, gitDir, "Restore this folder's own .git, or run git submodule update --init in the superproject.")
	}
	if !filepath.IsAbs(backlink) {
		backlink = filepath.Join(gitDir, backlink)
	}
	if !sameFile(backlink, root) {
		return redirectError(dotGit, gitDir, "That Git folder belongs to the submodule at "+backlink+"; restore this folder's own .git.")
	}
	return nil
}

// configuredWorktree reads core.worktree from gitDir's config, or from its config.worktree, which
// wins as in git: `git sparse-checkout init` moves the setting there.
func configuredWorktree(gitDir string, read func(string) ([]byte, error)) (string, error) {
	worktree := ""
	for _, name := range []string{"config", "config.worktree"} {
		data, err := read(filepath.Join(gitDir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		entries, err := listGitConfig(context.Background(), data)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if entry[0] == "core.worktree" {
				worktree = entry[1]
			}
		}
	}
	return worktree, nil
}

// checkStoreLinks refuses links where git keeps a repository's objects and refs, any of which hands
// host git another repository's store: a linked pack or loose-object folder needs no object names,
// and linked refs, packed-refs or logs give them away. Coop's own clones and worktrees use none of
// them. gitDir is a linked worktree's own folder, or commonDir itself. Two pointers stay followed,
// since each yields an object only to one who already knows its name: alternates, which shared
// clones (`clone --shared/--reference`, companion sources among them) depend on, and single
// loose-object files, too many to walk on every command.
func checkStoreLinks(gitDir, commonDir string) error {
	var paths []string
	for _, name := range []string{"objects", "objects/info", "objects/pack", "packed-refs", "shallow", "index"} {
		paths = append(paths, filepath.Join(commonDir, name))
	}
	if gitDir != commonDir {
		for _, name := range []string{"index", "logs"} {
			paths = append(paths, filepath.Join(gitDir, name))
		}
	}
	for _, path := range paths {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return storeLinkError(path)
		}
	}
	// The 256 loose-object folders, from one listing of objects/: a check per name was 256 calls on
	// every host git command. Any link directly in objects/ is refused, whatever its name: git puts
	// none there, and a disk that ignores case would open `AB` for `ab`. A missing objects/ has
	// no folder to follow.
	// A listing that fails partway still gives the entries read so far: they are checked, and the
	// failure refuses the repository, since a link could be among the entries not read.
	entries, err := os.ReadDir(filepath.Join(commonDir, "objects"))
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			return storeLinkError(filepath.Join(commonDir, "objects", entry.Name()))
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("list %s: %w", filepath.Join(commonDir, "objects"), err)
	}
	// HEAD may be the link to refs/ that old git wrote (gitCanUse accepts it), but not one that
	// climbs back out, as refs/../../.git-credentials would: the view copies HEAD's contents.
	if target, err := os.Readlink(filepath.Join(gitDir, "HEAD")); err == nil &&
		(!filepath.IsLocal(target) || !strings.HasPrefix(filepath.Clean(target), "refs/")) {
		return storeLinkError(filepath.Join(gitDir, "HEAD"))
	}
	trees := []string{filepath.Join(commonDir, "objects", "pack")}
	for _, tree := range []string{"refs", "logs", "reftable"} {
		trees = append(trees, filepath.Join(commonDir, tree))
	}
	if gitDir != commonDir {
		trees = append(trees, filepath.Join(gitDir, "refs"), filepath.Join(gitDir, "logs"))
	}
	for _, root := range trees {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.Type()&fs.ModeSymlink != 0 {
				return storeLinkError(path)
			}
			// Git can block opening a pipe in place of a ref or log.
			if !entry.IsDir() && !entry.Type().IsRegular() {
				return fmt.Errorf("cannot use a special file in the Git store at %q", path)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func storeLinkError(path string) error {
	target, _ := os.Readlink(path)
	return redirectError(path, target, "Replace the link with the file or folder it names.")
}

// within reports whether path is dir or inside it. It compares identities, as sameFile does, so
// a case-insensitive disk or a linked folder spelling dir another way still matches; a path that
// does not exist yet is judged by the nearest folder above it that does.
func within(path, dir string) bool {
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		if sameFile(p, dir) {
			return true
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}

// checkLinkedWorktree refuses a linked worktree's git dir that is not root's; root is the
// worktree folder with its links resolved. Git keeps that dir at <common dir>/worktrees/<name>
// with a `gitdir` file naming the worktree's .git. A box can write a pointer to any repository's
// worktree, but not that repository's backlink, so the backlink is what proves the git dir is
// this worktree's. Views and `coop approve` both check with it; read is how each opens the
// backlink, reporting a missing one as os.ErrNotExist.
//
// `git worktree repair`, run in this worktree, makes the backlink name it. That restores a lost
// link, but against a git dir another worktree still uses it would hand that git dir to this
// folder, so the advice appears only when the backlink names nothing that exists.
func checkLinkedWorktree(root, gitDir, commonDir string, read func(string) ([]byte, error)) error {
	dotGit := filepath.Join(root, ".git")
	if filepath.Base(filepath.Dir(gitDir)) != "worktrees" || !sameFile(filepath.Dir(filepath.Dir(gitDir)), commonDir) {
		return fmt.Errorf("%s points at %s, which is not a worktree folder of the repository at %s", dotGit, gitDir, commonDir)
	}
	data, err := read(filepath.Join(gitDir, "gitdir"))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s points at %s, whose gitdir file is missing; run `git worktree repair` in this worktree to restore it", dotGit, gitDir)
	}
	if err != nil {
		return fmt.Errorf("%s points at %s, whose worktree cannot be checked: %w", dotGit, gitDir, err)
	}
	backlink := strings.TrimSpace(string(data))
	if backlink == "" {
		return fmt.Errorf("%s points at %s, whose gitdir file is empty; run `git worktree repair` in this worktree to restore it", dotGit, gitDir)
	}
	if !filepath.IsAbs(backlink) {
		backlink = filepath.Join(gitDir, backlink)
	}
	// Folders are compared, never the .git files: a box can replace its .git with a symbolic or
	// hard link to another worktree's, which is that very file. root holds no link, and a folder
	// cannot be hard-linked.
	if filepath.Base(backlink) == ".git" && sameFile(filepath.Dir(backlink), root) {
		return nil
	}
	if _, err := os.Lstat(backlink); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s points at %s, which git keeps for the worktree at %s, and that worktree is gone; "+
			"if this worktree was moved from there, run `git worktree repair` in it", dotGit, gitDir, filepath.Dir(backlink))
	}
	return fmt.Errorf("%s points at %s, which belongs to the worktree at %s", dotGit, gitDir, filepath.Dir(backlink))
}

// sameFile reports whether a and b name one existing file or folder. It compares identities, not
// spellings: a case-insensitive disk or a linked folder (/var is /private/var on macOS) spells one
// path several ways.
func sameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// selectBranch publishes an explicit choice to both copies of HEAD. The cached
// copy may have a later timestamp after a clock adjustment. Letting it win on
// the next reset would move the wrong branch. Leave ordinary refresh (including
// rebase recovery) to reconcileHead.
func selectBranch(ctx context.Context, dir, branch string, env []string) error {
	gitDir, common, err := gitDirsOf(dir)
	if err != nil {
		return err
	}
	v, err := cachedGitView(gitDir, common)
	if err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.operationInFlight() {
		return errors.New("cannot select a branch during a Git operation")
	}
	ref := "refs/heads/" + branch
	cmd := GitRefCommand(ctx, dir, "symbolic-ref", "HEAD", ref)
	if env != nil {
		cmd.Env = env
	}
	if err := cmd.Run(); err != nil {
		return err
	}
	head := []byte("ref: " + ref + "\n")
	if !viewFileHolds(filepath.Join(gitDir, "HEAD"), head) {
		return fmt.Errorf("expected Git to select %q", ref)
	}
	path := filepath.Join(v.dir, "HEAD")
	old, _, err := readGitMetadata(path, gitPointerLimit)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} // populate copies the real HEAD on first use.
	if err != nil {
		return err
	}
	if bytes.Equal(old, head) {
		return nil
	}
	return config.WriteFileAtomic(path, head)
}

// GitSwitchBranch puts dir on branch: HEAD is rewritten on the real git dir (a view would keep the
// rewrite to itself), then the index and files reset under the view, where the repository's config
// can name no filter for the checkout to run. The tree must be clean; nothing is discarded. env is the
// checkout's environment, such as CheckoutEnv.
func GitSwitchBranch(ctx context.Context, dir, branch string, env []string) error {
	if err := selectBranch(ctx, dir, branch, nil); err != nil {
		return err
	}
	cmd, err := GitCommandWithEnv(ctx, dir, env, "reset", "--hard", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return err
	}
	return cmd.Run()
}

// GitDetach is GitSwitchBranch for a detached HEAD at commit. Git LFS files stay pointers (CheckoutEnv).
func GitDetach(ctx context.Context, dir, commit string) error {
	if err := GitDetachHead(ctx, dir, commit, nil); err != nil {
		return err
	}
	cmd, err := GitCommandWithEnv(ctx, dir, CheckoutEnv(), "reset", "--hard", "--quiet", commit)
	if err != nil {
		return err
	}
	return cmd.Run()
}

// GitDetachHead detaches the real HEAD of dir at commit and touches neither the index nor a file:
// the first half of GitDetach, for a caller that checks the commit out its own way. A nil env is
// GitRefCommand's own. A caller outside this package writes a commit into HEAD through here, not
// through GitRefCommand, because the write needs settleGitViewHead before it.
func GitDetachHead(ctx context.Context, dir, commit string, env []string) error {
	if err := settleGitViewHead(ctx, dir); err != nil {
		return err
	}
	cmd := GitRefCommand(ctx, dir, "update-ref", "--no-deref", "HEAD", commit)
	if env != nil {
		cmd.Env = env
	}
	return cmd.Run()
}

// settleGitViewHead opens dir's view, which copies the view's HEAD to the real one when a view
// command wrote it last, as a finished or aborted rebase does when it puts HEAD back on its branch.
// A function that detaches the real HEAD calls it first: update-ref leaves a HEAD file that already
// holds the commit unwritten, so that older file would lose to the view's when the reset that
// follows opens the view, and the reset would move the view's branch to the commit.
func settleGitViewHead(ctx context.Context, dir string) error {
	_, _, err := openGitView(ctx, dir, nil)
	return err
}

// populate lays out the view once: the two stores that always exist as symlinks, `info/` as a
// real directory (never the agent-writable attributes), `logs/` as a real directory. Everything
// optional, plus HEAD and the config, is maintained by refresh.
func (v *gitView) populate(ctx context.Context) error {
	for _, name := range []string{"objects", "refs"} {
		if err := ensureSymlink(filepath.Join(v.dir, name), filepath.Join(v.commonDir, name), true); err != nil {
			return err
		}
	}
	for _, name := range []string{"info", "logs"} {
		if err := os.MkdirAll(filepath.Join(v.dir, name), 0o700); err != nil {
			return err
		}
	}
	return v.refresh(ctx)
}

// refresh brings the view up to date before a command: optional store entries the real repo may
// have gained or lost since (packed-refs after a pack, a shallow file, reflogs), the config
// projection (a legitimate new remote shows up; a driver never does), and HEAD — unless an
// operation in flight in this view owns HEAD, as a rebase does between its picks.
func (v *gitView) refresh(ctx context.Context) error {
	for _, link := range []struct{ name, source string }{
		{"packed-refs", filepath.Join(v.commonDir, "packed-refs")},
		{"shallow", filepath.Join(v.commonDir, "shallow")},
		{filepath.Join("info", "exclude"), filepath.Join(v.commonDir, "info", "exclude")},
		{filepath.Join("logs", "refs"), filepath.Join(v.commonDir, "logs", "refs")},
		{filepath.Join("logs", "HEAD"), filepath.Join(v.gitDir, "logs", "HEAD")},
	} {
		if err := ensureSymlink(filepath.Join(v.dir, link.name), link.source, false); err != nil {
			return err
		}
	}
	// The config is read for every command, but parsed only when its bytes changed: the projection
	// is git's parse of those bytes, so the same bytes give the same one, and each parse is a git
	// process of its own.
	source, err := readGitConfigSource(filepath.Join(v.commonDir, "config"))
	if err != nil {
		return err
	}
	if !v.projected || !bytes.Equal(source, v.configSource) {
		config, width, err := projectGitConfig(ctx, source)
		if err != nil {
			return err
		}
		v.configSource, v.config, v.projected, v.hashBytes = source, config, true, width
	}
	// Written only when the view's file differs: another process sharing the view may have left
	// its own projection, and an unchanged write would cost an fsync before every command.
	viewConfig := filepath.Join(v.dir, "config")
	if !viewFileHolds(viewConfig, v.config) {
		if err := config.WriteFileAtomic(viewConfig, v.config); err != nil {
			return err
		}
	}
	if v.operationInFlight() {
		return nil
	}
	return v.reconcileHead()
}

// viewFileHolds reports whether path is a regular file, not a link, holding exactly data.
func viewFileHolds(path string, data []byte) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
		return false
	}
	current, _, err := readGitMetadata(path, int64(len(data)))
	return err == nil && bytes.Equal(current, data)
}

// reconcileHead keeps the view's HEAD and the real one the same file's worth of truth. They
// diverge in two legitimate ways: a ref-store command on the real git dir moved HEAD (a
// symbolic-ref switch), or a view command did (a finished or aborted rebase re-attaching HEAD to
// its branch, a `checkout -b`). The later write wins, by modification time — both are written on
// this host, moments apart at most — and is copied over the other, so the real repository always
// records the branch its files and index are on.
func (v *gitView) reconcileHead() error {
	realPath, viewPath := filepath.Join(v.gitDir, "HEAD"), filepath.Join(v.dir, "HEAD")
	realHead, realInfo, err := readGitMetadata(realPath, gitPointerLimit)
	if err != nil {
		return err
	}
	viewHead, viewInfo, err := readGitMetadata(viewPath, gitPointerLimit)
	if errors.Is(err, os.ErrNotExist) {
		return config.WriteFileAtomic(viewPath, realHead)
	}
	if err != nil {
		return err
	}
	if string(viewHead) == string(realHead) {
		return nil
	}
	if viewInfo.ModTime().After(realInfo.ModTime()) {
		return config.WriteFileAtomic(realPath, viewHead)
	}
	return config.WriteFileAtomic(viewPath, realHead)
}

// operationInFlight reports whether git left the state of an unfinished rebase, merge, cherry-pick
// or revert in the view; that operation owns HEAD until it finishes or is aborted.
func (v *gitView) operationInFlight() bool { return viewHoldsOperation(v.dir) }

// viewOperationState is what git leaves in a view while a rebase, merge, cherry-pick or revert is
// unfinished. Only the view holds it, so a view holding any of it is never swept.
var viewOperationState = []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"}

func viewHoldsOperation(dir string) bool {
	for _, name := range viewOperationState {
		if fileExists(filepath.Join(dir, name)) {
			return true
		}
	}
	return false
}

func (v *gitView) clearOperationState() error {
	for _, name := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "ORIG_HEAD"} {
		if err := os.RemoveAll(filepath.Join(v.dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// DropViewOperation forgets the unfinished operation in repository's view and moves nothing: the view
// gets the repository's own HEAD back, and the branch, index and files stay as they are.
func DropViewOperation(repository string) error {
	gitDir, commonDir, err := gitDirsOf(repository)
	if err != nil {
		return err
	}
	view, err := cachedGitView(gitDir, commonDir)
	if err != nil {
		return err
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	head, _, err := readGitMetadata(filepath.Join(gitDir, "HEAD"), gitPointerLimit)
	if err != nil {
		return err
	}
	// HEAD first: without the operation's state the later written of the two HEAD files wins.
	if err := config.WriteFileAtomic(filepath.Join(view.dir, "HEAD"), head); err != nil {
		return err
	}
	return view.clearOperationState()
}

// ensureSymlink keeps path a symlink to source while source exists, and absent otherwise. A
// regular file where the link should be means a rename landed in the view — a packed-refs rewrite
// the ref-store runner was meant to keep on the real git dir — and is refused rather than hidden.
func ensureSymlink(path, source string, required bool) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink == 0:
		return fmt.Errorf("view entry %s is not a symlink: a rewrite landed in the view; remove it and retry", path)
	case err == nil:
		target, readErr := os.Readlink(path)
		if readErr != nil {
			// Another refresher may already have removed this now-unused optional link.
			if !required && !fileExists(source) {
				if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
					return nil
				}
			}
			return readErr
		}
		if target != source {
			return fmt.Errorf("view entry %s points to %s instead of %s", path, target, source)
		}
		if !fileExists(source) {
			if required {
				return fmt.Errorf("%s is missing", source)
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if !fileExists(source) {
		if required {
			return fmt.Errorf("%s is missing", source)
		}
		return nil
	}
	if err := os.Symlink(source, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			// Another process may have populated this persistent view after our lstat.
			if target, readErr := os.Readlink(path); readErr == nil && target == source {
				return nil
			}
		}
		return err
	}
	return nil
}

func (v *gitView) envFrom(base []string) []string {
	return append(withoutGitEnv(base),
		"GIT_DIR="+v.dir,
		"GIT_WORK_TREE="+v.workTree,
		"GIT_INDEX_FILE="+filepath.Join(v.gitDir, "index"),
	)
}

// withoutGitEnv drops the repository-locating variables a caller's shell may carry, so they cannot
// redirect a coop command at another repository or index.
func withoutGitEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES":
			continue
		}
		out = append(out, entry)
	}
	return out
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

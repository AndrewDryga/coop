package forkspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/safefile"
)

// Setup creates the clone and its branch (the git half of `coop fork <name>`, with no
// agent run — so the lifecycle is testable without a container).
func Setup(repo, name string) (string, error) {
	return SetupContext(context.Background(), repo, name)
}

func SetupContext(ctx context.Context, repo, name string) (ws string, err error) {
	return setupContext(ctx, repo, name, "", ordinaryFork)
}

// SetupPinnedContext creates a session workspace at an already-validated commit without using
// local transport. Ordinary forks copy local objects without repacking them.
func SetupPinnedContext(ctx context.Context, repo, name, commit string) (ws string, err error) {
	if !ValidObjectID(commit) {
		return "", errors.New("invalid pinned commit")
	}
	return setupContext(ctx, repo, name, commit, ordinaryFork)
}

// PrepareProjectedForkContext initializes only the private metadata of a newly
// projected read-only tree. It never checks out, resets or rewrites payloads.
// The caller owns an unpublished, independently configured projection and holds
// the fork lifecycle lock; ordinary writable forks continue through Setup.
func PrepareProjectedForkContext(ctx context.Context, repo, workspace, name, commit string) error {
	if !ValidName(name) || !ValidObjectID(commit) {
		return errors.New("invalid projected fork identity")
	}
	if err := RequireForkNameAvailable(repo, name); err != nil {
		return err
	}
	if err := ensureForkHome(repo); err != nil {
		return err
	}
	if err := GitRefCommand(ctx, workspace, "update-ref", "refs/heads/"+name, commit).Run(); err != nil {
		return err
	}
	if err := selectBranch(ctx, workspace, name, nil); err != nil {
		return err
	}
	if err := GitRefCommand(ctx, workspace, "config", "remote.origin.url", repo).Run(); err != nil {
		return err
	}
	if err := propagateGitEnvContext(ctx, repo, workspace); err != nil {
		return err
	}
	if err := Exclude(workspace, ".coop/"); err != nil {
		return err
	}
	return Exclude(workspace, "/"+GenerationMarkerName)
}

// SetupIsolatedContext additionally materializes independently owned unchanged
// submodules and LFS payloads, without running checkout drivers from host config.
func SetupIsolatedContext(ctx context.Context, repo, name, commit string) (string, error) {
	if err := QualifyDefaultLFSStorage(ctx, repo); err != nil {
		return "", err
	}
	if !ValidObjectID(commit) {
		return "", errors.New("invalid isolated commit")
	}
	return setupContext(ctx, repo, name, commit, isolatedFork)
}

type checkoutKind uint8

const (
	ordinaryFork checkoutKind = iota
	isolatedFork
	stagedWritableFork
)

// SetupStagedWritableContext creates a private writable fork of a worker-owned,
// grant-validated staged checkout at its exact admitted commit.
func SetupStagedWritableContext(ctx context.Context, repo, name, commit string) (string, error) {
	if !ValidObjectID(commit) {
		return "", errors.New("invalid staged commit")
	}
	return setupContext(ctx, repo, name, commit, stagedWritableFork)
}

func setupContext(ctx context.Context, repo, name, commit string, kind checkoutKind) (ws string, err error) {
	ws = Workspace(repo, name)
	// Production callers hold the fork lifecycle lock. Refuse before cloning so an interrupted
	// session discard cannot be hidden by a new, unanchored workspace at the same public name.
	// EnsureGenerationLocked repeats the check at the authority-publication boundary.
	if ValidExistingName(name) {
		if err := RequireForkNameAvailable(repo, name); err != nil {
			return ws, err
		}
	}
	if err := ensureForkHome(repo); err != nil {
		return ws, err
	}
	// Git LFS copies every payload a clone checks out from the project's store, withheld ones too.
	withheld, err := readWithheldLFS(ctx, repo)
	if err != nil {
		return ws, err
	}
	env := os.Environ()
	if withheld.any() {
		env = CheckoutEnv()
	}
	clone := func(ctx context.Context, src, dst string) error { return GitCloneContext(ctx, src, dst, env) }
	if commit != "" {
		clone = func(ctx context.Context, src, dst string) error {
			return GitClonePinnedContext(ctx, src, dst, commit)
		}
	}
	if err := clone(ctx, repo, ws); err != nil {
		return ws, fmt.Errorf("couldn't clone the repo into the fork workspace: %w", err)
	}
	complete := false
	defer func() {
		if complete {
			return
		}
		if cleanupErr := os.RemoveAll(ws); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove incomplete fork workspace %s: %w", ws, cleanupErr))
		} else if err != nil {
			err = errors.Join(err, removeStateFile(repo, name+forkPointersSuffix))
		}
	}()
	var checkoutErr error
	if kind == isolatedFork {
		checkoutErr = CheckoutIndependent(ctx, ws, commit, name)
	} else if commit == "" {
		checkoutErr = gitCheckoutNewBranchContext(ctx, ws, name)
	} else if checkoutErr = GitRefCommand(ctx, ws, "update-ref", "refs/heads/"+name, commit).Run(); checkoutErr == nil {
		if kind == stagedWritableFork {
			if err := checkoutStagedWritable(ctx, repo, ws, name, commit); err != nil {
				return ws, fmt.Errorf("check out staged workspace: %w", err)
			}
		} else {
			checkoutErr = GitSwitchBranch(ctx, ws, name, env)
		}
	}
	if ctx.Err() != nil {
		return ws, errors.Join(ctx.Err(), checkoutErr)
	}
	// An ordinary clone can already be on its requested branch. A pinned
	// clone still needs the checkout to finish even when HEAD matches.
	if commit != "" && checkoutErr != nil {
		return ws, fmt.Errorf("check out fork branch %q: %w", name, checkoutErr)
	}
	branch, branchErr := gitOutputContext(ctx, ws, "symbolic-ref", "--quiet", "HEAD")
	if branchErr != nil {
		return ws, fmt.Errorf("verify fork branch %q: %w", name, branchErr)
	}
	if branch != "refs/heads/"+name {
		if checkoutErr != nil {
			return ws, fmt.Errorf("check out fork branch %q: %w", name, checkoutErr)
		}
		return ws, fmt.Errorf("check out fork branch %q: HEAD is on %q", name, branch)
	}
	if err := propagateGitEnvContext(ctx, repo, ws); err != nil {
		return ws, err
	}
	if kind == isolatedFork {
		if err := MaterializeIndependentTree(ctx, repo, ws, commit, commit); err != nil {
			return ws, fmt.Errorf("isolated dependencies: %w", err)
		}
		// The clone names the parent checkout as its origin. Nothing of the parent may reach an
		// isolated fork after creation, and a person's `git fetch` there would fetch it, so the remote
		// goes; its origin/* branches stay, as the parent's branches at creation that origin/HEAD
		// readers (WorkspaceChanges, SetWorkspaceBase) use. Submodule copies drop theirs too.
		if err := GitRefCommand(ctx, ws, "config", "--remove-section", "remote.origin").Run(); err != nil {
			return ws, fmt.Errorf("forget the isolated fork's origin: %w", err)
		}
		if err := ValidateIndependentGit(ws); err != nil {
			return ws, err
		}
	}
	if err := Exclude(ws, ".coop/"); err != nil { // trusted setup only; never re-open agent-writable .git metadata later
		return ws, fmt.Errorf("exclude fork bookkeeping: %w", err)
	}
	if err := Exclude(ws, "/"+GenerationMarkerName); err != nil {
		return ws, fmt.Errorf("exclude fork identity marker: %w", err)
	}
	// Before any look at the forks: without the record, it takes what the clone came with for the fork's work.
	if err := startForkPointers(ctx, repo, name, ws); err != nil {
		return ws, fmt.Errorf("record the commits the fork starts with: %w", err)
	}
	if kind == ordinaryFork && !withheld.any() {
		// A land records what it withholds before the branch moves. One that came after the first look can be
		// in this clone, so its files are not to be trusted.
		if withheld, err = readWithheldLFS(ctx, repo); err != nil {
			return ws, err
		}
		if withheld.any() {
			if err := os.RemoveAll(ws); err != nil {
				return ws, fmt.Errorf("remove the fork workspace %s to start over: %w", ws, err)
			}
			complete = true // the second try cleans up after itself
			return setupContext(ctx, repo, name, commit, kind)
		}
	}
	if kind == ordinaryFork && withheld.any() && UsesLFS(ws) {
		if err := fillNewFork(ctx, repo, ws); err != nil {
			return ws, fmt.Errorf("copy the project's Git LFS files into the fork: %w", err)
		}
	}
	if kind == ordinaryFork {
		// Before the first box, which can move the branch. An isolated or staged fork gets its own payloads.
		if err := startForkBases(ctx, repo, name, ws); err != nil {
			return ws, fmt.Errorf("record the fork's base commit: %w", err)
		}
	}
	complete = true
	return ws, nil
}

// ValidObjectID accepts full lowercase SHA-1 or SHA-256 object identities.
// Callers still establish object existence and type in their own repository.
func ValidObjectID(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	for _, r := range commit {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// propagateGitEnvContext carries the parent's git environment into a fresh fork. A clone
// keeps no local identity and the box has no ambient ~/.gitconfig, so without this an
// agent couldn't commit and the user's global ignores wouldn't apply:
//   - user.name / user.email — so the agent's commits have an author;
//   - the global gitignore (core.excludesfile) content into .git/info/exclude — git's
//     local, uncommitted ignore file, so no host config path dangles inside the box.
func propagateGitEnvContext(ctx context.Context, repo, ws string) error {
	if err := PropagateGitIdentityContext(ctx, repo, ws); err != nil {
		return err
	}
	// Signing materials (key + format) travel to the fork so commits can be signed
	// with your key when they're rebased on land — on the host, where the key lives.
	// commit.gpgsign is deliberately NOT copied: the keyless box must commit unsigned.
	for _, k := range []string{"user.signingkey", "gpg.format"} {
		v, ok, err := gitConfigContext(ctx, repo, k)
		if err != nil {
			return fmt.Errorf("read parent Git %s: %w", k, err)
		}
		if ok && v != "" {
			if err := GitRefCommand(ctx, ws, "config", k, v).Run(); err != nil { // the fork's own config: the real git dir
				return fmt.Errorf("set fork Git %s: %w", k, err)
			}
		}
	}
	// Read core.excludesfile from your GLOBAL config, never the agent-writable repo: a poisoned
	// repo could otherwise point it at a host secret (e.g. ~/.ssh/id_rsa) and we'd copy that file's
	// content into the fork the agent reads. Unset, Git's default global ignore file applies.
	if gi := GlobalGitignorePath(); gi != "" {
		if data, err := os.ReadFile(gi); err == nil && len(data) > 0 {
			excl := filepath.Join(ws, ".git", "info", "exclude")
			// Pinned clones disable templates, so Git has not created info/ yet.
			if err := os.MkdirAll(filepath.Dir(excl), 0o755); err != nil {
				return fmt.Errorf("create fork Git excludes directory: %w", err)
			}
			if err := appendFile(excl, append([]byte("\n# carried from your global Git ignore file\n"), data...)); err != nil {
				return fmt.Errorf("carry global Git excludes into fork: %w", err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// PropagateGitIdentity gives a clone the trusted parent's resolved commit identity. Git clone does
// not copy local config, and a preview rebase must work even when the host has no global identity.
func PropagateGitIdentity(repo, ws string) error {
	return PropagateGitIdentityContext(context.Background(), repo, ws)
}

func PropagateGitIdentityContext(ctx context.Context, repo, ws string) error {
	for _, key := range []string{"user.email", "user.name"} {
		value, ok, err := gitConfigContext(ctx, repo, key)
		if err != nil {
			return fmt.Errorf("read parent Git %s: %w", key, err)
		}
		if ok && value != "" {
			if err := GitRefCommand(ctx, ws, "config", key, value).Run(); err != nil {
				return fmt.Errorf("set fork Git %s: %w", key, err)
			}
		}
	}
	return nil
}

func appendFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close())
}

// Destroy removes a fork's workspace and its review/<name> ref, unless a person committed to that
// branch (ReviewBranchHasOwnCommits), then what the fork leaves at its name
// and in the records folder (RemoveRemainsLocked). Best-effort on the ref so it works for
// partially-built forks. The caller holds the lifecycle lock and removes the generation record and
// the lock file after it.
//
// pinned is the workspace's FileInfo from Pin, taken when the caller proved the fork removable, and
// a workspace replaced since is refused. The workspace leaves the fork's name first, by one rename
// into the staging folder, and is deleted from there. A delete in place that something writing into
// the folder stopped partway left a folder at the name that no command could read, with every record
// of the fork kept; a delete of the moved folder that stops partway leaves its rest in the staging
// folder, which the next removal of the name finishes (PurgeStagedDiscards). nil pinned says the
// workspace is already gone from the name, missing or staged by the caller (sessionsvc).
//
// The fork's sibling SERVICES are the caller's job, before this (forkctl.DestroyFork):
// teardown is driven by the fork's own compose file, so once the workspace is deleted there is
// nothing left to drive it.
func Destroy(repo, name string, pinned os.FileInfo) error {
	ws := Workspace(repo, name)
	if err := RefuseImmutablePrimaryMutation(ws); err != nil {
		return err
	}
	identity, exists, err := ReadGeneration(repo, name)
	if err != nil {
		return err
	}
	isolated := false
	if exists {
		isolated, err = IsolatedGeneration(repo, identity)
		if err != nil {
			return err
		}
	}
	keepReview := false
	if pinned != nil {
		if tip := GitOut(repo, "rev-parse", "--verify", "--quiet", "refs/heads/review/"+name); !isolated && tip != "" {
			// Asked while the workspace is still here to say. A check that fails keeps the branch.
			own, err := ReviewBranchHasOwnCommits(context.Background(), repo, ws, tip)
			keepReview = own || err != nil
		}
		if _, err := StageWorkspaceDiscardLocked(repo, name, pinned); err != nil {
			return err
		}
	}
	if !isolated && !keepReview {
		_ = GitRefCommand(context.Background(), repo, "branch", "-q", "-D", "review/"+name).Run() // ordinary forks own this parent ref; isolated forks do not
	}
	if err := clearWorkspaceName(repo, name); err != nil {
		return err
	}
	return RemoveRemainsLocked(repo, name, identity)
}

// clearWorkspaceName removes what was made at fork name's path once its workspace left it: a link,
// which a box can put in the folder's place, unlinked through the forks folder's handle so what it
// points at stays, or a shell of empty folders (WorkspaceShell). Anything else holds files someone
// made there after the workspace moved, and Coop keeps them and says so.
func clearWorkspaceName(repo, name string) error {
	ws := Workspace(repo, name)
	info, err := os.Lstat(ws)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.Mode()&os.ModeSymlink != 0:
		home, err := safefile.OpenRoot(Home(repo))
		if err != nil {
			return err
		}
		defer home.Close()
		if err := unix.Unlinkat(int(home.Fd()), name, 0); err != nil {
			return fmt.Errorf("remove the link at %s: %w", ws, err)
		}
		return nil
	case info.IsDir() && WorkspaceShell(repo, name):
		return removeShell(repo, name)
	}
	return fmt.Errorf("%s holds files made after the fork's folder moved away, and co:op kept them — check them, then delete them with: coop fork rm %s --force", ws, name)
}

// RemoveRemainsLocked removes what is left of fork name once its workspace has left the name: a
// shell of empty folders at the name (WorkspaceShell), the trees a removal left in the staging folder
// (PurgeStagedDiscards), an empty forks folder, the fork's git view, and the records only the fork
// could use (RemoveLeftoverRecordsLocked). identity is the fork's, or the zero Identity for a fork
// with no generation record. The caller holds the lifecycle lock and removes the generation record
// and then the lock file after it.
func RemoveRemainsLocked(repo, name string, identity Identity) error {
	var problems []error
	if WorkspaceShell(repo, name) {
		problems = append(problems, removeShell(repo, name))
	}
	if _, err := PurgeStagedDiscards(repo, name); err != nil {
		problems = append(problems, err)
	}
	if entries, err := readFolder(Home(repo)); err == nil && len(entries) == 0 {
		_ = os.Remove(Home(repo))
	}
	// A new fork of this name gets the same git dir path, and so the same git view. The path is read
	// from the folder above the forks folder, which is there whether or not the workspace is.
	if parent, err := filepath.EvalSymlinks(filepath.Dir(repo)); err == nil {
		problems = append(problems, removeGitView(filepath.Join(parent, filepath.Base(Home(repo)), name, ".git")))
	}
	problems = append(problems, RemoveLeftoverRecordsLocked(repo, name, identity))
	return errors.Join(problems...)
}

// HasRemains reports whether anything of fork name is left besides a generation record: a shell at
// its name, a tree in the staging folder, or a record of its own in the records folder.
func HasRemains(repo, name string) bool {
	if WorkspaceShell(repo, name) {
		return true
	}
	if staged, err := StagedDiscards(repo, name); err != nil || len(staged) > 0 {
		return true // an unreadable staging folder is for the removal to report
	}
	for _, suffix := range append([]string{".pid", ".lock"}, leftoverRecordSuffixes...) {
		if pathExists(filepath.Join(StateDir(repo), name+suffix)) {
			return true
		}
	}
	return false
}

// shellFolderLimit bounds the folders WorkspaceShell reads. The shell a bind mount makes again at a
// removed fork's path is a folder or two; a tree with more counts as a fork.
const shellFolderLimit = 64

// errNotShell stops a shell walk at the first entry that is not a folder, or past shellFolderLimit.
var errNotShell = errors.New("the folder holds files")

// WorkspaceShell reports whether fork name's folder holds nothing but empty folders, such as the lone
// .git a box's bind mount makes again at a removed fork's path. It holds nothing a removal could
// lose, so the fork commands take a fork whose folder is a shell for one whose folder is gone.
func WorkspaceShell(repo, name string) bool {
	home, err := safefile.OpenRoot(Home(repo))
	if err != nil {
		return false
	}
	defer home.Close()
	budget := shellFolderLimit
	return walkShell(home, name, false, &budget) == nil
}

// WorkspaceGone reports whether fork name's folder is missing or is a shell (WorkspaceShell).
func WorkspaceGone(repo, name string) bool {
	_, err := os.Lstat(Workspace(repo, name))
	return errors.Is(err, os.ErrNotExist) || err == nil && WorkspaceShell(repo, name)
}

// PartlyRemoved reports whether fork name's folder is gone (WorkspaceGone) while its generation
// record stays, as a removal that stopped partway leaves it: coop fork rm removes the rest, and coop
// fork ls says so. Another record that names the fork, such as an assignment, is not enough: without
// a generation record coop fork rm may find nothing of the fork to remove.
func PartlyRemoved(repo, name string) bool {
	_, bound, err := ReadGeneration(repo, name)
	return err == nil && bound && WorkspaceGone(repo, name)
}

// PartlyRemovedNames lists the forks of repo that PartlyRemoved finds, in name order.
func PartlyRemovedNames(repo string) []string {
	identities, _ := GenerationIdentities(repo) // a record that does not read is for coop fork ls to report
	var names []string
	for _, identity := range identities {
		if WorkspaceGone(repo, identity.Name) {
			names = append(names, identity.Name)
		}
	}
	slices.Sort(names)
	return names
}

// removeShell removes the shell at fork name's folder. It removes folders only, each once the folders
// in it are gone, so a file that appears in the shell meanwhile stays, and fails the removal.
func removeShell(repo, name string) error {
	home, err := safefile.OpenRoot(Home(repo))
	if err != nil {
		return err
	}
	defer home.Close()
	budget := shellFolderLimit
	if err := walkShell(home, name, true, &budget); err != nil {
		return fmt.Errorf("remove the empty folders at %s: %w", Workspace(repo, name), err)
	}
	return nil
}

// walkShell checks that the folder name in parent holds only folders, never following a link, and
// with remove removes each of them after the folders in it.
func walkShell(parent *os.File, name string, remove bool, budget *int) error {
	if *budget--; *budget < 0 {
		return errNotShell
	}
	dir, err := safefile.OpenDir(parent, name)
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(*budget + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(entries) > *budget {
		return errNotShell
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			return errNotShell
		}
		if err := walkShell(dir, entry.Name(), remove, budget); err != nil {
			return err
		}
	}
	if remove {
		return unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
	}
	return nil
}

package box

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
)

// Git on the host runs the hooks in the folder core.hooksPath names. When Git tracks that folder
// (.githooks from coop init) a change a box makes shows in git diff like any other source, so it
// stays ordinary shared source. When Git tracks nothing in it (.husky/_, which Husky generates
// and ignores) no diff ever shows a change, and the person's next commit on the host would run
// what a box wrote there.
//
// So a box gets its own copy of such a folder, mounted over it at the same path and seeded from
// the host's files at launch. Husky's install, which rewrites the folder, and the box's own Git,
// which runs its hooks, work as before, in the copy. The copy lives in the launch's private
// folder and goes with the box; the host never reads it. The host's folder is frozen under the
// kernel rules (hostfiles_policy.go), which also keep the box from renaming a folder above it
// and from reaching it under another spelling. Mount protection has the copy and not those two
// rules: there it keeps ordinary work away from the host's folder and is no boundary.
//
// Nothing is proposed or approved: the person's own npm install makes the host's folder again.

const (
	// huskyHooksFolder is where Husky puts the hooks it generates and then points core.hooksPath.
	// It is taken as a hooks folder whenever .husky exists: in a fresh clone the setting is not
	// there yet, and a hook a box left in the folder would run once the person's own npm install
	// set it. Husky rewrites only the hooks it knows, so such a file would stay.
	huskyHooksFolder = ".husky/_"
	// maxHookFolderEntries and maxHookFolderBytes bound what a launch copies into a box. A larger
	// folder gives the box an empty copy.
	maxHookFolderEntries = 4096
	maxHookFolderBytes   = 64 << 20
)

// errHookFolderTooLarge says a hooks folder is past the bounds of a copy.
var errHookFolderTooLarge = errors.New("it holds more than 4096 entries or 64 MiB")

// hookFolderNames are the project paths host Git runs hooks from, or will with Husky, as the
// settings spell them.
func hookFolderNames(root string) []string {
	names := []string{huskyHooksFolder}
	if named := forkspace.HooksFolder(root); named != "" && named != huskyHooksFolder {
		names = append(names, named)
	}
	return names
}

// generatedHookFolders are the hooks folders of t's project that Git tracks nothing in, each as
// the path of the real folder with no link in it. A folder Git tracks a file in is source and is
// left out. So is one that does not exist: making it here could take the place of a folder that
// another branch tracks, and the files Git checks out would then land in the box's copy.
// makeHuskyHooksFolder makes Husky's, which Husky tells Git to ignore, before the launch reads
// the project.
func generatedHookFolders(t *hostFileTree, named gitTargets, unread *[]string) []string {
	if git, exists := t.child(".", ".git"); !exists || !(t.mode(git).IsDir() || t.mode(git).IsRegular()) {
		return nil
	}
	var out []string
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	seen := make(map[string]bool)
	var children []string
	fold := t.profile.Fold || foldsCase(filepath.Join(t.root, ".git"))
	for _, name := range append(hookFolderNames(t.root), named.hooks...) {
		at := t.resolve(name)
		if !at.ok || len(at.missing) > 0 || !coverableHookFolder(at.final) || !t.mode(at.final).IsDir() {
			continue
		}
		if t.inventory == nil && fold {
			actual, err := hookFolderSpelling(t.root, at.final)
			if err != nil {
				*unread = append(*unread, at.final+" stays shared because its spelling could not be checked: "+err.Error())
				continue
			}
			at.final = actual
		}
		// Asked last, since it starts Git: most projects have no such folder.
		if seen[at.final] {
			continue
		}
		seen[at.final] = true
		tracked, err := forkspace.HookFolderTracked(ctx, t.root, at.final, named.linkedConfig, fold)
		if err == nil && !tracked {
			if children == nil {
				children = t.linkedHookCheckouts(ctx, named.worktrees)
			}
			tracked, err = t.childHookTracked(ctx, at.final, children, fold)
		}
		if err != nil {
			*unread = append(*unread, at.final+" stays shared because Git could not check its history: "+err.Error())
		} else if !tracked {
			out = append(out, at.final)
		}
	}
	slices.Sort(out)
	// One copy covers a folder and what is in it.
	return slices.DeleteFunc(out, func(rel string) bool {
		return slices.ContainsFunc(out, func(above string) bool { return strings.HasPrefix(rel, above+"/") })
	})
}

// A submodule below the folder is already a gitlink in the parent
// index. A linked worktree can be completely absent from that index.
func (t *hostFileTree) linkedHookCheckouts(ctx context.Context, worktrees []string) []string {
	children := []string{}
	for i, store := range worktrees {
		if i == maxGitIncludeFiles || ctx.Err() != nil {
			break
		}
		if child := t.gitInputBase(store); child != "" && t.usesGitStore(child, store) {
			children = append(children, child)
		}
	}
	return children
}

// A project can point core.hooksPath into another checkout, including
// through a symlink. The parent's index has no entries under a gitlink.
// Covering source there silently diverts edits and checkouts into the
// disposable copy. Only consider registered stores with a return pointer.
func (t *hostFileTree) childHookTracked(ctx context.Context, rel string, children []string, fold bool) (bool, error) {
	for _, child := range children {
		if rel == child || strings.HasPrefix(child, rel+"/") {
			return true, nil
		}
	}
	left := maxGitIncludeFiles
	for dir := rel; dir != "."; dir = path.Dir(dir) {
		file, ok := t.child(dir, ".git")
		if !ok || !t.mode(file).IsRegular() {
			continue
		}
		if left == 0 || ctx.Err() != nil {
			break
		}
		left--
		store, ok := t.worktreePointer(file, "gitdir: ")
		if !ok || !(strings.HasPrefix(store, ".git/modules/") || strings.HasPrefix(store, ".git/worktrees/")) {
			continue
		}
		if t.gitInputBase(store) != dir || !t.usesGitStore(dir, store) {
			continue
		}
		if dir == rel {
			return true, nil // never mount a copy over a checkout
		}
		root := filepath.Join(t.root, filepath.FromSlash(dir))
		return forkspace.GitInputTracked(ctx, root, strings.TrimPrefix(rel, dir+"/"), fold)
	}
	return false, nil
}

func (t *hostFileTree) usesGitStore(dir, store string) bool {
	return forkspace.UsesGitStore(filepath.Join(t.root, dir), filepath.Join(t.root, store))
}

// The mount backend has no inventory. A Linux mount uses the actual name,
// even if a case-insensitive host accepted another spelling from Git.
func hookFolderSpelling(repo, rel string) (string, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return "", err
	}
	defer root.Close()
	profile := fsfilter.Profile{Fold: true, Normalize: true}
	dir := "."
	for name := range strings.SplitSeq(rel, "/") {
		want, err := root.Lstat(path.Join(dir, name))
		if err != nil {
			return "", err
		}
		if !want.IsDir() {
			return "", fs.ErrInvalid
		}
		names, err := fs.ReadDir(root.FS(), dir)
		if err != nil {
			return "", err
		}
		key := fsfilter.NormalizeName(name, profile)
		var found string
		for _, entry := range names {
			if !entry.IsDir() || fsfilter.NormalizeName(entry.Name(), profile) != key {
				continue
			}
			if info, err := entry.Info(); err == nil && os.SameFile(want, info) {
				found = entry.Name()
				break
			}
		}
		if found == "" {
			return "", fs.ErrNotExist
		}
		dir = path.Join(dir, found)
	}
	return dir, nil
}

// coverableHookFolder reports a project path a copy can be mounted over: not the project's top
// folder, nothing in Git's own folder (frozen whole already), and a name a mount option can spell.
func coverableHookFolder(rel string) bool {
	first, _, _ := strings.Cut(rel, "/")
	return rel != "." && !strings.EqualFold(first, ".git") &&
		!strings.ContainsFunc(rel, func(r rune) bool { return r == ':' || r == ',' || r < 0x20 || r == 0x7f })
}

// makeHuskyHooksFolder makes Husky's hooks folder in a project that has a .husky folder and no
// .husky/_ yet, so the launch finds it and gives the box a copy. Without it the first npm install
// in a box would make the folder on the host. An empty folder holds no hook, and Git does not
// show one. A fork gets none, as it gets no rules.
func makeHuskyHooksFolder(repo string) error {
	if !hookFoldersApply(repo) {
		return nil
	}
	t := &hostFileTree{root: repo, children: map[string]map[string]string{}}
	at := t.resolve(huskyHooksFolder)
	if !at.ok || len(at.links) > 0 || len(at.missing) != 1 || at.final == "." || !t.mode(at.final).IsDir() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tracked, err := forkspace.HookFolderTracked(ctx, repo, huskyHooksFolder, readGitTargets(t).linkedConfig, foldsCase(filepath.Join(repo, ".git")))
	if err != nil || tracked {
		return err
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	err = root.Mkdir(path.Join(at.final, at.missing[0]), 0o755)
	if errors.Is(err, fs.ErrExist) {
		return nil // a concurrent launch created it before the census
	}
	return err
}

// hookFoldersApply reports a checkout whose hooks the person's own Git runs: an ordinary
// checkout or linked worktree. A fork's hooks reach the project only through the merge
// review.
func hookFoldersApply(repo string) bool {
	if info, err := os.Lstat(filepath.Join(repo, ".git")); err != nil || !(info.IsDir() || info.Mode().IsRegular()) {
		return false
	}
	_, fork, err := forkspace.ResolveProjectBinding(repo)
	return err == nil && fork == nil
}

// mountHookFolders is the generated hooks folders of a launch under mount protection, which has
// no census: the disk is asked.
func mountHookFolders(repo string, unread *[]string) []string {
	if !hookFoldersApply(repo) {
		return nil
	}
	t := &hostFileTree{root: repo, children: map[string]map[string]string{}}
	named := readGitTargets(t)
	*unread = append(*unread, named.unread...)
	return generatedHookFolders(t, named, unread)
}

// hookFolderCopy is one generated hooks folder and the box's copy of it on the host.
type hookFolderCopy struct {
	rel, dir string
	seed     [sha256.Size]byte
}

// copyHookFolders gives each folder a new private copy under parent. hidden names a project path
// the box may not read: it is left out of the copy. A folder that cannot be copied is mounted
// empty and named in the result: the host's folder is frozen either way, and without a copy the
// box could not write its hooks at all.
func copyHookFolders(repo, parent string, folders []string, hidden func(rel string) bool) (copies []hookFolderCopy, failed []string, err error) {
folder:
	for _, rel := range folders {
		for ancestor := rel; ancestor != "."; ancestor = path.Dir(ancestor) {
			if hidden(ancestor) {
				continue folder
			}
		}
		dir, err := os.MkdirTemp(parent, "coop-git-hooks-")
		if err != nil {
			return copies, failed, err
		}
		copies = append(copies, hookFolderCopy{rel: rel, dir: dir})
		source := filepath.Join(repo, filepath.FromSlash(rel))
		var seed hash.Hash
		if rel == ".git/hooks" {
			seed = sha256.New()
		}
		copyErr := copyHookFolder(repo, rel, dir, func(name string) bool { return hidden(path.Join(rel, name)) }, seed)
		if seed != nil && copyErr == nil {
			copy(copies[len(copies)-1].seed[:], seed.Sum(nil))
		}
		if copyErr != nil {
			if err := os.RemoveAll(dir); err != nil {
				return copies, failed, err
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				return copies, failed, err
			}
			failed = append(failed, rel+": "+copyErr.Error())
		}
		// The box's user must be able to enter the folder as it enters the host's.
		mode := os.FileMode(0o755)
		if info, err := os.Lstat(source); err == nil {
			mode = info.Mode().Perm() | 0o700
		}
		if err := os.Chmod(dir, mode); err != nil {
			return copies, failed, err
		}
	}
	return copies, failed, nil
}

// copyHookFolder copies what src holds into the empty folder dst: folders, regular files with
// their permissions, and links as links. A box under an earlier co:op could write src, so no
// link in it is followed and a pipe is never opened.
// With no destination, repeat just the bounded read to verify a parked copy.
func copyHookFolder(repo, src, dst string, hidden func(name string) bool, seed hash.Hash) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	from, err := root.OpenRoot(src)
	if err != nil {
		return err
	}
	defer from.Close()
	var to *os.Root
	if dst != "" {
		to, err = os.OpenRoot(dst)
		if err != nil {
			return err
		}
		defer to.Close()
	}
	entries, left := 0, int64(maxHookFolderBytes)
	return fs.WalkDir(from.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if hidden(name) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entries++; entries > maxHookFolderEntries {
			return errHookFolderTooLarge
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if seed != nil {
			fmt.Fprintf(seed, "%q %o\n", name, info.Mode())
		}
		switch {
		case entry.IsDir():
			if to == nil {
				return nil
			}
			return to.Mkdir(name, info.Mode().Perm()|0o700)
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := from.Readlink(name)
			if err != nil {
				return err
			}
			if seed != nil {
				fmt.Fprintf(seed, "%q\n", target)
			}
			if to == nil {
				return nil
			}
			return to.Symlink(target, name)
		case !entry.Type().IsRegular():
			return nil
		}
		in, err := from.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer in.Close()
		if info, err := in.Stat(); err != nil || !info.Mode().IsRegular() {
			return errors.New("hook changed while preparing the box")
		}
		var out *os.File
		var writer io.Writer = io.Discard
		if to != nil {
			out, err = to.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
			if err != nil {
				return err
			}
			writer = out
		}
		if seed != nil {
			body := sha256.New()
			writer = io.MultiWriter(writer, body)
			defer func() { seed.Write(body.Sum(nil)) }()
		}
		n, err := io.Copy(writer, io.LimitReader(in, left+1))
		if left -= n; err == nil && left < 0 {
			err = errHookFolderTooLarge
		}
		if out == nil {
			return err
		}
		// The mode again, since the umask narrowed the one the file was made with: a hook that
		// lost its executable bit would not run.
		if err == nil {
			err = out.Chmod(info.Mode().Perm())
		}
		return errors.Join(err, out.Close())
	})
}

// hookFolderArgs are the runtime options that mount each copy over its folder in the box.
func hookFolderArgs(copies []hookFolderCopy, workdir string) []string {
	var args []string
	for _, c := range copies {
		args = append(args, "-v", c.dir+":"+path.Join(workdir, c.rel))
	}
	return args
}

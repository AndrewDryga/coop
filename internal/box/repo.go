package box

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsidentity"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"github.com/AndrewDryga/coop/internal/ui"
)

// ResolveRepo returns the repository to operate on: the override if set, else the repository that
// FindRepo finds, else the working directory.
//
// The override is followed through links to the folder they name. The secret scan walks the
// repository from its root and never follows a link, so a linked override would be mounted whole
// with no secret hidden; and the working directory never names a link, so everything keyed by the
// repository's path would see two projects. For the same reason the override takes the spelling the
// disk stores: on a disk that ignores letter case (a Mac's), COOP_REPO=~/projects/APP names the
// folder the working directory calls ~/Projects/app, and task leases, fork records and network
// approvals must not split between the two. An override that cannot be resolved, one that does not
// exist say, is kept as given, for the command that uses it to report.
//
// A link may not take the override to the home folder or a folder above it. A box that can write
// the folder above the override, a checkout kept inside the one it works in say, could swap the
// override for such a link, and the next launch would mount all the user's files read-write with
// only the secret names hidden. An override spelled as HOME spells the home folder, or as a folder
// above it, still names that folder when a link in that spelling changes its path, as /home does on
// some Linux systems: such a link sits above the home folder, and a box that could change it could
// already write the home folder.
func ResolveRepo(override string) (string, error) {
	if override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		resolved := canonicalWorkspace(abs)
		if stored, err := fsidentity.StoredPath(resolved); err == nil {
			resolved = stored
		}
		if resolved != abs {
			if home, above := shadowpath.HomeOrAbove(resolved); above {
				if rel, err := filepath.Rel(abs, home); err != nil || !filepath.IsLocal(rel) {
					return "", fmt.Errorf("COOP_REPO %s leads through a link to %s, your home folder or above. "+
						"Remove the link, or set COOP_REPO to the folder itself", abs, resolved)
				}
			}
		}
		return resolved, nil
	}
	repo, ok, err := FindRepo()
	if err != nil || ok {
		return repo, err
	}
	// The kernel's name for the working folder, as in FindRepo: a shell that entered a folder through
	// a link a box planted is in the folder the link leads to, which may be the home folder.
	wd, err := syscall.Getwd()
	if err != nil {
		return "", fmt.Errorf("find the working folder: %w", err)
	}
	if home, above := shadowpath.HomeOrAbove(wd); above {
		return "", fmt.Errorf("this folder, %s, is your home folder (%s) or above it. %w", wd, home, ErrHomeProject)
	}
	return wd, nil
}

// ErrHomeProject ends both refusals of a home folder, or a folder above it, as the project. A command
// that needs no project, such as building the shared image, tells this refusal from the others.
//
//lint:ignore ST1005 it ends a sentence, and Coop is a name
var ErrHomeProject = errors.New("Coop never uses one of those as a project: cd to your project folder (run `git init` there if it is new), or set COOP_REPO to it")

// ResolveBoxRepo is ResolveRepo for a command that starts a box on the project: coop run, shell, acp,
// loop and an agent. COOP_REPO may name the home folder, or a folder above it, for a command that only
// reads the project, such as coop tasks, but a box there could read and change all the user's files,
// so a launch refuses it here, before any Docker work. It refuses a project that holds Coop's own
// settings or state too (CheckCoopFolders).
func ResolveBoxRepo(cfg *config.Config) (string, error) {
	repo, err := ResolveRepo(cfg.RepoOverride)
	if err != nil {
		return "", err
	}
	if home, above := shadowpath.HomeOrAbove(repo); above {
		return "", fmt.Errorf("COOP_REPO, %s, is your home folder (%s) or above it. Coop never starts a box there, "+
			"because the box could read and change all your files. Set COOP_REPO to your project folder instead, "+
			"or unset it and cd there", repo, home)
	}
	if err := CheckCoopFolders(cfg, repo); err != nil {
		return "", err
	}
	return repo, nil
}

// CheckCoopFolders refuses a project folder that is, or holds, Coop's settings folder, a settings
// file or folder moved out of it, or one of its state folders. A box mounts its project read-write,
// and so may the project's services, so either could write COOP_RUN_ARGS=-v /:/host into coop.conf,
// or change the records Coop trusts, and the next launch would use them. Launches call it. A command
// that only reads the project, such as coop tasks, does not, and still works there. A project inside
// one of these folders passes: coop login works in a folder inside the agent settings folder. The
// state folder has two places, because some records stay in ~/.local/state/coop whatever
// XDG_STATE_HOME says (forkspace.PrivateStateRoot).
func CheckCoopFolders(cfg *config.Config, repo string) error {
	settings, err := config.RootDir()
	if err != nil {
		return err
	}
	private, err := forkspace.PrivateStateRoot()
	if err != nil {
		return err
	}
	for _, held := range []struct{ name, path, setting, changes string }{
		{"settings folder", settings, "COOP_HOME", "settings"},
		{"settings file", cfg.ConfFile(), "COOP_CONF", "settings"},
		{"agent settings folder", cfg.ConfigDir, "COOP_CONFIG_DIR", "settings"},
		{"presets folder", cfg.GlobalPresetsDir(), "COOP_PRESETS_DIR", "settings"},
		{"MCP server file", cfg.ChosenMCPFile(), "COOP_MCP_FILE", "settings"},
		{"state folder", config.LocalRoot(), "", "records"},
		{"state folder", private, "", "records"},
	} {
		// Load makes each path absolute; a Config built in code may leave one empty or relative.
		if !filepath.IsAbs(held.path) {
			continue
		}
		holds, linked := holdsPath(repo, held.path)
		if !holds {
			continue
		}
		cause := "This folder holds Coop's " + held.name + ", " + held.path + "."
		if SameFolder(repo, held.path) {
			cause = "This folder is Coop's " + held.name + ", " + held.path + "."
		}
		if linked {
			cause += "\nThat path leads here through a link."
		}
		cause += "\nA box or service here could change the " + held.changes + " the next launch uses."
		action := "Use a project folder that does not hold it."
		if held.setting != "" {
			action = "Use a project folder that does not hold it, or set " + held.setting + " to keep Coop's " + held.name + " elsewhere."
		}
		return ui.CommandFailed("Coop does not start a box or project services in "+repo, cause, [2]string{"", action})
	}
	return nil
}

// maxLinkHops is how many links one path may pass through, as on Linux (MAXSYMLINKS). The kernel
// gives up on a longer chain, so Coop could not reach what such a path names either.
const maxLinkHops = 40

// holdsPath reports whether repo is a folder that path passes through on its way to what it names,
// and whether a link led there. It follows the path's links one at a time, the way the kernel
// does, and compares folders, not spellings, so neither a link nor a case-insensitive disk hides a
// match. Every folder along the way counts: a link inside repo that the path passes through, which
// a box could point anywhere, and a link outside repo that leads into it, as a dotfiles checkout
// linked into ~/.config does. A name that does not exist yet, a dangling link's target included,
// counts by the folder it would be made in. path is absolute.
func holdsPath(repo, path string) (holds, linked bool) {
	want, err := os.Stat(repo)
	if err != nil {
		return false, false
	}
	is := func(dir string) bool {
		info, err := os.Stat(dir)
		return err == nil && os.SameFile(info, want)
	}
	// dir never passes through a link, so every folder above it was compared on the way down.
	dir, names, hops := "/", strings.Split(path, "/"), 0
	if is(dir) {
		return true, false
	}
	for len(names) > 0 {
		name := names[0]
		names = names[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		next := filepath.Join(dir, name)
		info, err := os.Lstat(next)
		if err != nil {
			return false, false
		}
		if info.Mode()&os.ModeSymlink == 0 {
			dir = next
			if is(dir) {
				return true, linked
			}
			continue
		}
		if hops++; hops > maxLinkHops {
			return false, false
		}
		target, err := os.Readlink(next)
		if err != nil {
			return false, false
		}
		linked = true
		if filepath.IsAbs(target) {
			dir = "/"
		}
		names = append(strings.Split(target, "/"), names...)
	}
	return false, false
}

// RepoRelative is path relative to repo, matching folders rather than spellings. repo is the path
// ResolveRepo gives, which normally holds no link, while a path the user hands Coop, the shell's
// working directory or an absolute COOP_TASKS, may reach the same folder through one. The lexical
// answer stands when it already lies inside repo, or when no folder at or above path is the
// repository.
func RepoRelative(repo, path string) (string, error) {
	rel, err := filepath.Rel(repo, path)
	if err != nil || filepath.IsLocal(rel) {
		return rel, err
	}
	if dir, ok := folderAtOrAbove(path, repo); ok {
		return filepath.Rel(dir, path)
	}
	return rel, nil
}

// SameFolder reports whether a and b name one folder, however each is spelled: through a link, or in
// another case on a case-insensitive disk. A path Coop recorded keeps the spelling it was written
// in, so it is matched to the one Coop derives now this way, never as a string.
func SameFolder(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// folderAtOrAbove returns the nearest folder at or above path that is the folder target names. It
// compares folders, not spellings, so neither a link nor a case-insensitive disk hides a match.
func folderAtOrAbove(path, target string) (string, bool) {
	want, err := os.Stat(target)
	if err != nil {
		return "", false
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, want) {
			return dir, true
		}
		if filepath.Dir(dir) == dir {
			return "", false
		}
	}
}

// FindRepo returns the nearest folder at or above the working directory that holds a .git; ok is
// false when none does. It never asks git: git's answer follows core.worktree and other settings in
// .git/config, which a box can write, so a planted core.worktree would have the next launch mount
// whatever it names, the user's home folder say, as the workspace. Like git, it refuses a
// repository another user owns. It also never climbs to a repository at the home folder or above
// it: a box that deletes its own .git moves the walk up to whatever repository holds it, a home
// folder kept in Git among them, and only the override can name one of those. The nearest .git
// wins even when a box planted it inside the real project; the .coopignore rules of the folders
// above still hide what they name there (shadowpath).
func FindRepo() (repo string, ok bool, err error) {
	// The kernel's name for the working directory, never $PWD's: on a case-insensitive disk $PWD
	// keeps the case the user typed, while everything keyed by the repository's path (leases,
	// Compose names, the case-sensitive mount in the box) needs the one spelling git reports.
	wd, err := syscall.Getwd()
	if err != nil {
		return "", false, fmt.Errorf("find the working folder: %w", err)
	}
	root, ok, err := forkspace.RepositoryRoot(wd)
	if err != nil || !ok {
		return "", false, err
	}
	if err := ownedRepository(root); err != nil {
		return "", false, err
	}
	if home, above := shadowpath.HomeOrAbove(root); above {
		return "", false, fmt.Errorf("the nearest Git repository to %s is %s, at your home folder (%s) or above it. %w", wd, root, home, ErrHomeProject)
	}
	return root, true, nil
}

// ownedRepository refuses, as git does, a repository whose folder or .git another user owns: on a
// shared host anyone can create /tmp/.git, and on macOS a hard link to one of your own gitfiles
// shows as yours, so the folder holding it has to be yours too.
func ownedRepository(root string) error {
	for _, path := range []string{root, filepath.Join(root, ".git")} {
		if info, err := os.Lstat(path); err == nil {
			if st, isUnix := info.Sys().(*syscall.Stat_t); isUnix && int(st.Uid) != os.Getuid() {
				return fmt.Errorf("the Git repository at %s belongs to another user, so Coop does not use it as a project: "+
					"set COOP_REPO to the folder to use", root)
			}
		}
	}
	return nil
}

// ServicesProject is the deterministic per-REPO base name: a lowercased, sanitized basename.
// ImageForRepo adds a native Linux user suffix for project images; Compose names stay repo-based.
func ServicesProject(repo string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(filepath.Base(repo)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	return "coop-" + b.String()
}

// ComposeProject is the per-WORKSPACE compose project (and network) name: the sanitized basename
// plus a short hash of the workspace's CANONICAL path. Distinct per checkout, so a fork and its
// parent — or two clones — never share one compose project (and its volumes). The path is
// canonicalized (symlinks resolved, e.g. macOS /var→/private/var) so the SAME physical workspace
// always yields the SAME name: its sidecar volumes persist across every run. Distinct from the
// image base name (ServicesProject); ImageForRepo adds a user suffix on native Linux.
func ComposeProject(workspacePath string) string {
	canon := canonicalWorkspace(workspacePath)
	sum := sha256.Sum256([]byte(canon))
	return ServicesProject(canon) + "-" + hex.EncodeToString(sum[:])[:8]
}

// ComposeProjectFor returns ComposeProject's name when owner is empty, and
// a private Compose project for one logical loop/session otherwise. The owner is hashed rather
// than embedded because run identifiers are host bookkeeping, not public Docker names.
func ComposeProjectFor(workspacePath, owner string) string {
	base := ComposeProject(workspacePath)
	if owner == "" {
		return base
	}
	sum := sha256.Sum256([]byte(owner))
	return base + "-run-" + hex.EncodeToString(sum[:])[:8]
}

func servicePortScope(workspacePath, owner string) string {
	if owner == "" {
		return canonicalWorkspace(workspacePath)
	}
	return canonicalWorkspace(workspacePath) + "#coop-service-owner:" + owner
}

// canonicalWorkspace resolves a workspace path to a stable canonical form (symlinks followed,
// cleaned) so the same physical checkout always hashes identically — the invariant behind stable
// per-workspace ports AND stable sidecar volumes. Falls back to a plain clean if the path can't be
// resolved (e.g. doesn't exist yet).
func canonicalWorkspace(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(r)
	}
	return filepath.Clean(path)
}

// ComposeFileAt returns the tracked compose file selected by a trusted project policy. The
// relative path has already been validated by project.Load; this helper keeps review-specific
// dependency stacks bound to the disposable candidate rather than the parent checkout.
func ComposeFileAt(workspace, relativePath string) string {
	f := filepath.Join(workspace, filepath.FromSlash(relativePath))
	if fi, err := os.Stat(f); err == nil && !fi.IsDir() && fi.Size() > 0 {
		return f
	}
	return ""
}

// fileExists reports whether path is an existing regular file (not a directory).
func fileExists(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

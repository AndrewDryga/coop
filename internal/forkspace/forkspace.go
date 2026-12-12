// Package forkspace is the fork ON-DISK CONTRACT: where a fork's workspace lives, what a fork may
// be named, the private state folder that holds its log/pidfile/lock, the lifecycle lock itself,
// the pidfile wire format that says who owns a fork right now, and the clone/destroy primitives
// that create and remove a workspace. With them lives the GIT POLICY every repo-touching command
// shares, because this leaf is the lowest thing in the tree that runs git: the hardening list, the
// trusted git view that closes its one residual (gitview.go), and the signing policy that re-enables
// signing on top of it with values read only from your trusted global config (git.go).
//
// Forks live in a sibling directory <repo>-forks/, one subdirectory per fork, with coop's own
// per-fork records in its private state folder (StateDir).
//
// It is deliberately a leaf: paths, names, files, flock, git, and process identity — no
// container runtime, no terminal output, no command wiring. Worker SUPERVISION (signalling a
// worker, killing it, reaping its box, orchestrating a detach) reads this contract but lives in
// internal/forkctl, so the fork commands and sessions service can share one layout without either
// owning it.
package forkspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Suffix names the sibling directory that holds a repo's forks.
const Suffix = "-forks"

// verbs are the canonical `coop fork` subcommands — the source for did-you-mean suggestions and
// the help Usage line, so those name only real, canonically-spelled commands. "acp" is here too:
// `coop fork <name> acp` fronts a fork over ACP, so a fork literally named "acp" would shadow it.
// They live with the name rule because Reserved is what keeps a fork from shadowing one.
var verbs = map[string]bool{
	"ls": true, "review": true, "merge": true, "rm": true, "open": true,
	"logs": true, "stop": true, "path": true, "acp": true, "rework": true,
}

// Reserved reports whether name is off-limits for a fork (ValidName refuses it), so no fork can
// shadow a subcommand.
func Reserved(name string) bool {
	return verbs[name]
}

// VerbList is the reserved fork subcommands as a sorted slice, for did-you-mean matching on a
// mistyped subcommand (so it isn't silently turned into a new fork name).
func VerbList() []string {
	v := make([]string, 0, len(verbs))
	for k := range verbs {
		v = append(v, k)
	}
	sort.Strings(v)
	return v
}

// Home is the sibling directory that holds every fork of repo.
func Home(repo string) string {
	return filepath.Join(filepath.Dir(repo), filepath.Base(repo)+Suffix)
}

// Workspace is the clone directory for one named fork.
func Workspace(repo, name string) string {
	return filepath.Join(Home(repo), name)
}

// Pin keeps the confirmed directory inode open through a destructive operation.
// Lstat rejects a swapped symlink, while the open handle prevents unlink/recreate inode reuse.
func Pin(path string) (*os.File, os.FileInfo, error) {
	entry, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errors.New("workspace is not a directory")
	}
	handle, err := OpenFolder(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := handle.Stat()
	if err != nil || !os.SameFile(entry, info) {
		_ = handle.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errors.New("workspace changed while opening")
	}
	return handle, info, nil
}

// SamePinned reports whether path is still the very inode Pin confirmed.
func SamePinned(path string, original os.FileInfo) bool {
	current, err := os.Lstat(path)
	return err == nil && current.IsDir() && current.Mode()&os.ModeSymlink == 0 && os.SameFile(original, current)
}

// ValidExistingName accepts path-safe references to existing forks, including names that became
// reserved after creation. ValidName adds the creation-time reserved-word policy.
func ValidExistingName(name string) bool {
	if name == "" {
		return false
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") ||
		strings.HasSuffix(name, ".lock") || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// ValidName reports whether a NEW fork may be created under this name.
func ValidName(name string) bool {
	return !Reserved(name) && ValidExistingName(name)
}

// OpenFolder opens the folder at path without waiting: a box can plant a FIFO in a folder's place in
// the forks tree, where a plain open would block until something writes to it, freezing coop fork
// ls, stop, merge and coop tasks watch. O_DIRECTORY and O_NONBLOCK fail on anything that is not a
// folder at once, and O_NOFOLLOW refuses a link in its place.
func OpenFolder(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

// readFolder is os.ReadDir through OpenFolder, refusing a link: the entries in name order.
func readFolder(path string) ([]os.DirEntry, error) {
	dir, err := OpenFolder(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, err
}

// Names lists the forks of repo: the folders in the forks home, skipping hidden ones such as the
// staging folder, and a folder that holds only empty folders (WorkspaceShell), which coop fork rm,
// coop fork ls and coop fork <name> take for a fork that is gone.
func Names(repo string) ([]string, error) {
	folders, err := WorkspaceFolders(repo)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range folders {
		if !WorkspaceShell(repo, name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// WorkspaceFolders lists every folder in the forks home that a fork's workspace can be, a shell
// included, in name order. A box can still have a shell mounted, so matching a container to its
// project reads these; listing forks reads Names.
func WorkspaceFolders(repo string) ([]string, error) {
	entries, err := readFolder(Home(repo))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read fork workspace root %s: %w", Home(repo), err)
	}
	var folders []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			folders = append(folders, e.Name())
		}
	}
	return folders, nil
}

// LifecycleNames includes pidfile-only forks whose workspace was removed after a worker crash.
// They remain visible until `coop fork stop` can finish exact-owner runtime cleanup.
func LifecycleNames(repo string) ([]string, error) {
	seen := map[string]bool{}
	names, err := Names(repo)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		seen[name] = true
	}
	entries, err := readFolder(StateDir(repo))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read fork lifecycle root %s: %w", StateDir(repo), err)
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".pid")
		if ok && !entry.IsDir() && ValidExistingName(name) {
			seen[name] = true
		}
	}
	names = make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// pathExists is forkspace's own three-line existence check, so the leaf owes internal/cli nothing.
func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

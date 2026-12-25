package scaffold

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// Pointing Git at a folder also enables hooks setup didn't write. Bind
// those to the same decision as the generated scripts, without copying
// their contents into the setup response.
type HookActivation struct {
	Root   string `json:"root"`
	Digest string `json:"sha256"`
}

type hookEntry struct {
	Generated bool `json:"-"`
	Mode      os.FileMode
	Sum       string
	Links     [][2]string
	Resolved  string
}

// HookChange describes a file setup intends to create.
type HookChange struct {
	Path, Action, Kind, Mode, AfterSum string
}

// InstalledHooks omits only genuine generated scripts from the names that
// need a decision. The digest still binds every file, mode and link.
func InstalledHooks(repo string, langs []string) (HookActivation, []string, error) {
	return setupHooks(repo, nil, map[string]string{
		".githooks/pre-commit":         preCommitHook(langs),
		".githooks/prepare-commit-msg": prepareCommitMsgChainHook,
	})
}

// PreviewHooks binds the projected hook tree to a setup plan.
func PreviewHooks(repo string, changes []HookChange) (HookActivation, []string, error) {
	return setupHooks(repo, changes, nil)
}

// Read the real checkout. The setup mirror omits special files and represents
// large files by size alone. For a new repository the worktree starts at repo.
func setupHooks(repo string, changes []HookChange, stock map[string]string) (HookActivation, []string, error) {
	var review HookActivation
	dir, found, err := forkspace.RepositoryRoot(repo)
	if err != nil {
		return review, nil, err
	}
	roots := []string{repo}
	if found {
		roots, err = forkspace.HookWorktrees(dir)
		if err != nil {
			return review, nil, err
		}
	} else {
		dir = repo
	}
	manifests := make(map[string]map[string]hookEntry)
	var kept []string
	budget := int64(128 << 20)
	for _, worktree := range roots {
		if !utf8.ValidString(worktree) || found && GitRoot(worktree) != worktree {
			return review, nil, errors.New("invalid worktree name")
		}
		entries, err := hookTree(worktree, repo, changes, &budget)
		if err != nil {
			return review, nil, err
		}
		manifests[worktree] = entries
		for name, entry := range entries {
			if filepath.Dir(name) != ".githooks" || entry.Mode&0111 == 0 {
				continue
			}
			if entry.Generated {
				continue
			}
			if body, ok := stock[name]; ok && len(entry.Links) == 0 && worktree == repo {
				expected := sha256.Sum256([]byte(body))
				if entry.Sum == hex.EncodeToString(expected[:]) {
					continue
				}
			}
			if worktree != repo {
				name = filepath.Join(worktree, name)
			}
			kept = append(kept, name)
		}
	}
	data, err := json.Marshal(manifests)
	if err != nil {
		return review, nil, err
	}
	sum := sha256.Sum256(data)
	sort.Strings(kept)
	return HookActivation{dir, hex.EncodeToString(sum[:])}, kept, nil
}

func hookTree(dir, repo string, changes []HookChange, budget *int64) (map[string]hookEntry, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries := map[string]hookEntry{}
	var visit func(string, int) error
	visit = func(name string, depth int) error {
		*budget -= int64(len(name) + 256)
		if *budget < 0 || depth > 32 || len(entries) >= 4096 || !utf8.ValidString(name) {
			return errors.New("cannot review the Git hook tree within setup limits")
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			entry, err := readHookEntry(root, name, budget)
			if err != nil {
				return err
			}
			entries[name] = entry
			return nil
		}
		entries[name] = hookEntry{Mode: os.ModeDir}
		d, err := root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		names, err := d.Readdirnames(4097)
		d.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		for _, child := range names {
			if err := visit(filepath.Join(name, child), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := root.Lstat(".githooks"); err == nil {
		if err := visit(".githooks", 0); err != nil {
			return nil, err
		}
		if entries[".githooks"].Mode != os.ModeDir {
			return nil, errors.New("expected a Git hooks directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// A relative hooksPath is rooted at the enclosing Git worktree even
	// when the user sets up a subdirectory.
	if dir == repo {
		for _, ch := range changes {
			if ch.Path != ".githooks" && !strings.HasPrefix(ch.Path, ".githooks/") {
				continue
			}
			if _, exists := entries[ch.Path]; exists || ch.Action != "create" {
				return nil, errors.New("the Git hooks changed during setup planning")
			}
			switch ch.Kind {
			case "file":
				mode, err := strconv.ParseUint(ch.Mode, 8, 32)
				if err != nil {
					return nil, err
				}
				entries[ch.Path] = hookEntry{Mode: os.FileMode(mode), Sum: ch.AfterSum, Generated: true}
			case "folder":
				entries[ch.Path] = hookEntry{Mode: os.ModeDir}
			default:
				return nil, errors.New("unexpected Git hook type")
			}
		}
	}
	return entries, nil
}

func readHookEntry(root *os.Root, name string, budget *int64) (hookEntry, error) {
	var entry hookEntry
	// Resolve links in filesystem order. A link followed by .. need not
	// point at the lexical parent. Bind each hop, including directory links.
	pending := strings.Split(name, "/")
	name = "."
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if name == "." {
				return entry, errors.New("the Git hook leaves the worktree")
			}
			name = filepath.Dir(name)
			continue
		}
		next := filepath.Join(name, part)
		info, err := root.Lstat(next)
		if err != nil {
			return entry, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if len(pending) > 0 && !info.IsDir() {
				return entry, ErrNotRegular
			}
			name = next
			continue
		}
		target, err := root.Readlink(next)
		if err != nil {
			return entry, err
		}
		if len(entry.Links) >= 32 || !utf8.ValidString(target) || filepath.IsAbs(target) {
			return entry, errors.New("cannot verify the Git hook link inside the checkout")
		}
		*budget -= int64(len(next) + len(target))
		if *budget < 0 {
			return entry, errors.New("too many Git hook links")
		}
		entry.Links = append(entry.Links, [2]string{next, target})
		pending = append(strings.Split(target, "/"), pending...)
	}
	if len(entry.Links) != 0 {
		entry.Resolved = name
	}
	info, err := root.Lstat(name)
	if err != nil {
		return entry, err
	}
	if !info.Mode().IsRegular() {
		return entry, ErrNotRegular
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return entry, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return entry, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return entry, ErrNotRegular
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, *budget+1))
	if err != nil {
		return entry, err
	}
	*budget -= n
	if *budget < 0 || n != info.Size() {
		return entry, errors.New("incomplete Git hook read")
	}
	entry.Mode = info.Mode().Perm()
	entry.Sum = hex.EncodeToString(hash.Sum(nil))
	return entry, nil
}

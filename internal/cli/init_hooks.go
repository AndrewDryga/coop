package cli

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
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Pointing Git at a folder also enables hooks setup didn't write. Bind
// those to the same decision as the generated scripts, without copying
// their contents into the setup response.
type initHookActivation struct {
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

func (p *initPlanJSON) reviewHooks(repo string) {
	review, kept, err := setupHooks(repo, p.Changes)
	if err != nil {
		p.heldHooks = &initNoticeJSON{Headline: "Git’s hook path stays unchanged", Reason: "co:op could not verify all the files and links in .githooks.", Action: "Check the hook folders before enabling them."}
		p.Notices = append(p.Notices, *p.heldHooks)
		return
	}
	for _, name := range kept {
		p.Effects = append(p.Effects, initEffectJSON{Kind: "git_hook", Detail: "Git can run the existing hook " + ui.SafeInline(strconv.Quote(name)) + "."})
	}
	p.Effects = append(p.Effects, initEffectJSON{Kind: "git_config", Detail: "Set this repository's core.hooksPath to .githooks, so Git runs the checks in .githooks before each commit", Hooks: &review})
}

func (p *initPlanJSON) activateHooks(repo string) error {
	for _, effect := range p.Effects {
		if effect.Hooks == nil {
			continue
		}
		actual, _, err := setupHooks(repo, nil)
		if err != nil || actual != *effect.Hooks {
			return errors.New("the Git hook files changed after review")
		}
		_, set, err := scaffold.ReadHooksPath(repo)
		if err != nil {
			return err
		}
		if set {
			return errors.New("the Git hooks path changed after review")
		}
		return scaffold.SetHooksPath(repo, ".githooks")
	}
	return nil
}

// Read the real checkout. The setup mirror omits special files and represents
// large files by size alone. For a new repository the worktree starts at repo.
func setupHooks(repo string, changes []initChangeJSON) (initHookActivation, []string, error) {
	var review initHookActivation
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
		if !utf8.ValidString(worktree) || found && scaffold.GitRoot(worktree) != worktree {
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
	return initHookActivation{dir, hex.EncodeToString(sum[:])}, kept, nil
}

func hookTree(dir, repo string, changes []initChangeJSON, budget *int64) (map[string]hookEntry, error) {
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
				return entry, errIrregular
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
	file, info, err := openRegular(root, name)
	if err != nil {
		return entry, err
	}
	defer file.Close()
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

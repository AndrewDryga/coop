package forkctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A merge takes only the fork's own branch, and deleting the fork deletes the rest: commits an agent
// left on a branch it made, a stash, and commits inside a submodule, which the project's commits
// name but do not carry.

// otherWork lists what the fork at ws holds that the parent does not have, besides its checked out
// commit: "branch <name>", "a stash" and "submodule <path>", in that order. A box writes the refs
// it reads, so they can only hide the box's own work from the person, never select anything of the
// parent's. landed is a commit of the fork whose work the parent has. A read that fails is an error,
// and the caller keeps the fork.
func otherWork(repo, ws, landed string) ([]string, error) {
	work, err := unlandedRefs(repo, ws, landed)
	if err != nil {
		return nil, err
	}
	modules, err := unpublishedSubmodules(repo, ws, 0)
	if err != nil {
		return nil, err
	}
	for _, path := range modules {
		work = append(work, "submodule "+ui.SafeInline(path))
	}
	return work, nil
}

// parentHas reports whether the parent's HEAD contains commit; one it does not know is not merged.
func parentHas(repo, commit string) bool {
	_, err := observed(repo, "merge-base", "--is-ancestor", commit, "HEAD")
	return err == nil
}

// unlandedRefs is otherWork's branches and stash. A rebase gives merged commits new names, so a
// branch still counts as merged when every commit it adds to landed is one of landed's by its
// change, as git cherry compares them. A merge commit never compares equal, which keeps the fork.
func unlandedRefs(repo, ws, landed string) ([]string, error) {
	out, err := observed(ws, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/stash")
	if err != nil {
		return nil, fmt.Errorf("list the fork's branches: %w", err)
	}
	var work []string
	merged := map[string]bool{landed: true}
	for line := range strings.SplitSeq(out, "\n") {
		sha, ref, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		branch, isBranch := strings.CutPrefix(ref, "refs/heads/")
		if !isBranch {
			work = append(work, "a stash")
			continue
		}
		done, seen := merged[sha]
		if !seen {
			done = parentHas(repo, sha)
			if !done {
				count, err := observed(ws, "rev-list", "--count", "--cherry-pick", "--right-only", landed+"..."+sha)
				if err != nil {
					return nil, fmt.Errorf("compare the fork's branch %s: %w", ui.SafeInline(branch), err)
				}
				done = count == "0"
			}
			merged[sha] = done
		}
		if !done {
			work = append(work, "branch "+ui.SafeInline(branch))
		}
	}
	return work, nil
}

// unpublishedSubmodules lists the fork's submodules that hold a commit which neither their own
// remote had when they last fetched nor the parent's copy of the submodule has. The fork's Git
// folder is then the only place that commit exists.
func unpublishedSubmodules(repo, ws string, depth int) ([]string, error) {
	if depth > 16 {
		return nil, errors.New("too many nested submodules")
	}
	links, err := forkspace.IndexedGitlinks(context.Background(), ws)
	if err != nil {
		return nil, fmt.Errorf("list the fork's submodules: %w", err)
	}
	var paths []string
	for path := range links {
		child, err := forkspace.SubmoduleDirectory(ws, path)
		if err != nil {
			continue // missing here, so nothing goes with it; ForkWorktreeClean refuses a redirected one
		}
		if _, err := os.Lstat(filepath.Join(child, ".git")); errors.Is(err, os.ErrNotExist) {
			continue // not initialized
		}
		out, err := observed(child, "rev-list", "--max-count=1", "HEAD", "--branches", "--not", "--remotes", "--tags")
		if err != nil {
			return nil, fmt.Errorf("read the commits of submodule %s: %w", ui.SafeInline(path), err)
		}
		if out != "" && !submoduleHasTips(filepath.Join(repo, path), child) {
			paths = append(paths, path)
		}
		nested, err := unpublishedSubmodules(filepath.Join(repo, path), child, depth+1)
		if err != nil {
			return nil, err
		}
		for _, inner := range nested {
			paths = append(paths, path+"/"+inner)
		}
	}
	slices.Sort(paths)
	return paths, nil
}

// submoduleHasTips reports whether the parent's copy of a submodule has every commit that child, the
// fork's copy, has checked out or on a branch.
func submoduleHasTips(parent, child string) bool {
	if _, err := os.Lstat(filepath.Join(parent, ".git")); err != nil {
		return false
	}
	tips, err := observed(child, "rev-parse", "HEAD", "--branches")
	if err != nil {
		return false
	}
	for tip := range strings.SplitSeq(tips, "\n") {
		if _, err := observed(parent, "cat-file", "-e", tip+"^{commit}"); err != nil {
			return false
		}
	}
	return true
}

// refuseUnheldCommits refuses to move a fork whose detached HEAD has commits no branch holds onto
// its own branch: the merge would not take them, and nothing but the reflog would name them after.
func refuseUnheldCommits(ws, name string) error {
	count, err := forkspace.GitOutErr(ws, "rev-list", "--count", "HEAD", "--not", "--branches")
	if err != nil {
		return fmt.Errorf("%s: reading the commits of its detached HEAD: %w", name, err)
	}
	if count == "0" {
		return nil
	}
	return ui.CommandFailed("Fork "+name+" has commits that are on no branch",
		"Its HEAD is detached at "+forkspace.GitOut(ws, "rev-parse", "--short=12", "HEAD")+", and a merge takes only its branch "+name+". Nothing was merged.",
		[2]string{"", "Put the commits on branch " + name + ", then merge again."},
		[2]string{"Open the fork:", "coop fork open " + name})
}

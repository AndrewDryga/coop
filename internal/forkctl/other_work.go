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
// left on a branch it made, under a tag, in a stash or in a worktree it added, and commits inside a
// submodule, which the project's commits name but do not carry.

// otherWork lists what the fork at ws holds that the parent does not have, besides its checked out
// commit: "branch <name>", "a stash", "tag <name>", "worktree <path>" and "submodule <path>". A box writes the refs
// it reads, so they can only hide the box's own work from the person, never select anything of the
// parent's. landed is a commit of the fork whose work the parent has. A read that fails is an error,
// and the caller keeps the fork.
func otherWork(repo, ws, landed string) ([]string, error) {
	work, err := unlandedRefs(repo, ws, landed)
	if err != nil {
		return nil, err
	}
	modules, err := unpublishedSubmodules(repo, ws, creationCommit(ws), 0)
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

// unlandedRefs is otherWork's branches, stash, tags and worktrees. A rebase gives merged commits new
// names, so one still counts as merged when every commit it adds to landed is one of landed's by its
// change, as git cherry compares them. A merge commit never compares equal, which keeps the fork.
func unlandedRefs(repo, ws, landed string) ([]string, error) {
	out, err := observed(ws, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/stash")
	if err != nil {
		return nil, fmt.Errorf("list the fork's branches: %w", err)
	}
	var work []string
	merged := map[string]bool{landed: true}
	add := func(sha, what string) error {
		done, seen := merged[sha]
		if !seen {
			done = parentHas(repo, sha)
			if !done {
				count, err := observed(ws, "rev-list", "--count", "--cherry-pick", "--right-only", landed+"..."+sha)
				if err != nil {
					return fmt.Errorf("compare the fork's %s: %w", what, err)
				}
				done = count == "0"
			}
			merged[sha] = done
		}
		if !done {
			work = append(work, what)
		}
		return nil
	}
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
		if err := add(sha, "branch "+ui.SafeInline(branch)); err != nil {
			return nil, err
		}
	}
	tags, err := ownTags(repo, ws)
	if err != nil {
		return nil, err
	}
	for _, tag := range tags {
		if err := add(tag.commit, "tag "+ui.SafeInline(tag.name)); err != nil {
			return nil, err
		}
	}
	worktrees, err := detachedWorktrees(ws)
	if err != nil {
		return nil, err
	}
	for _, tree := range worktrees {
		if err := add(tree.commit, "worktree "+ui.SafeInline(tree.name)); err != nil {
			return nil, err
		}
	}
	return work, nil
}

// heldCommit is a commit that something other than a branch keeps: a tag, or a worktree.
type heldCommit struct{ name, commit string }

// ownTags lists the fork's tags whose commit came from the fork: not those the parent has too, which
// its clone brought, nor one on a commit some remote had.
func ownTags(repo, ws string) ([]heldCommit, error) {
	list := func(dir string) ([]string, error) {
		out, err := observed(dir, "for-each-ref", "--format=%(objectname) %(refname)", "refs/tags")
		return strings.Split(out, "\n"), err
	}
	theirs, err := list(repo)
	if err != nil {
		return nil, fmt.Errorf("list the project's tags: %w", err)
	}
	ours, err := list(ws)
	if err != nil {
		return nil, fmt.Errorf("list the fork's tags: %w", err)
	}
	known := pathSet(theirs)
	var own []heldCommit
	for _, line := range ours {
		_, ref, ok := strings.Cut(line, " ")
		if !ok || known[line] {
			continue
		}
		name := strings.TrimPrefix(ref, "refs/tags/")
		commit, err := observed(ws, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
		if err != nil {
			continue // a tag on a file or folder, which holds no commit
		}
		out, err := observed(ws, "rev-list", "--max-count=1", commit, "--not", "--remotes")
		if err != nil {
			return nil, fmt.Errorf("read the commits of the fork's tag %s: %w", ui.SafeInline(name), err)
		}
		if out != "" {
			own = append(own, heldCommit{name, commit})
		}
	}
	return own, nil
}

// detachedWorktrees lists the fork's worktrees that have a commit checked out and no branch.
func detachedWorktrees(ws string) ([]heldCommit, error) {
	out, err := forkspace.GitRefCommand(context.Background(), ws, "worktree", "list", "--porcelain", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("list the fork's worktrees: %w", err)
	}
	var detached []heldCommit
	for record := range strings.SplitSeq(string(out), "\x00\x00") {
		var tree heldCommit
		for field := range strings.SplitSeq(record, "\x00") {
			key, value, _ := strings.Cut(field, " ")
			switch key {
			case "worktree":
				tree.name = value
			case "HEAD":
				tree.commit = value
			case "detached":
				if strings.Trim(tree.commit, "0") != "" {
					detached = append(detached, tree)
				}
			}
		}
	}
	return detached, nil
}

// unpublishedSubmodules lists the fork's submodules that hold a commit which neither their own
// remote had when they last fetched nor the parent's copy of the submodule has. The fork's Git
// folder is then the only place that commit exists. A submodule commit that the project named before
// the fork existed is not the fork's work, even one on no branch of its remote: pinned is the commit
// of ws whose submodules are such, or "". The parent's HEAD would not do, as a merge puts the fork's
// own submodule commits there.
func unpublishedSubmodules(repo, ws, pinned string, depth int) ([]string, error) {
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
		read := []string{"rev-list", "--max-count=1", "HEAD", "--branches", "--not", "--remotes", "--tags"}
		link := pinnedGitlink(ws, pinned, path, child)
		if link != "" {
			read = append(read, link)
		}
		out, err := observed(child, read...)
		if err != nil {
			return nil, fmt.Errorf("read the commits of submodule %s: %w", ui.SafeInline(path), err)
		}
		if out != "" && !submoduleHasTips(filepath.Join(repo, path), child) {
			paths = append(paths, path)
		}
		nested, err := unpublishedSubmodules(filepath.Join(repo, path), child, link, depth+1)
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

// creationCommit is the project's commit the fork was cloned at, from the first line of its reflog, or
// "" once Git has expired that line.
func creationCommit(ws string) string {
	out, err := forkspace.GitOutErr(ws, "log", "--walk-reflogs", "--format=%H %gs", "HEAD", "--") // a snapshot has no reflogs
	if err != nil {
		return ""
	}
	commit, message, _ := strings.Cut(out[strings.LastIndexByte(out, '\n')+1:], " ")
	if !strings.HasPrefix(message, "clone: from ") {
		return ""
	}
	return commit
}

// pinnedGitlink is the submodule commit that commit of ws names at path, if child has it, or "".
func pinnedGitlink(ws, commit, path, child string) string {
	if commit == "" {
		return ""
	}
	entry, err := observed(ws, "ls-tree", "-z", commit, "--", path)
	meta, _, _ := strings.Cut(entry, "\t")
	link, ok := strings.CutPrefix(meta, "160000 commit ")
	if err != nil || !ok {
		return ""
	}
	if _, err := observed(child, "cat-file", "-e", link+"^{commit}"); err != nil {
		return ""
	}
	return link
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

package forkctl

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// RebaseOnHost rebases the fork's branch name onto the commit onto in the fork's own clone ws of repo,
// on the host, for a fork whose box cannot: Git there sees a tracked file the box hides as modified
// and refuses to start. It runs under Coop's trusted Git view, like the merge's own rebase, so the
// fork's hooks and the filter, merge and diff drivers its config names never run, and it signs
// nothing: the merge signs what lands. The fork's loop holds the fork, so nothing else rebases it.
//
// A rebase that stops on a conflict is aborted, and conflicts names the paths Git could not merge,
// with the branch back on the commit it was on. err is a rebase that could not start or finish for
// another reason. A fork off its own branch, with uncommitted changes to tracked files or with a
// rebase in progress in its own git dir, a person's, is refused and left as it is; continueCmd is
// the command that runs its loop again.
func RebaseOnHost(repo, ws, name, onto, continueCmd string) (conflicts []string, err error) {
	if dir := untrustedRebaseState(ws); dir != "" {
		return nil, ui.CommandFailed("Fork "+name+" has a rebase in progress",
			"Its state ("+filepath.Base(dir)+") is in the fork's own git dir, which co:op does not run Git against. Nothing was rebased, reviewed or merged.",
			unfinishedRebaseRows(ws, [2]string{"Then run its loop again:", continueCmd})...)
	}
	if err := checkForkOperation(ws, name); err != nil {
		return nil, err
	}
	// Only Coop's trusted view holds this state, and only a host rebase of this kind or a merge's left
	// it: neither can still be running while the fork's loop holds the fork.
	if dir := leftoverRebaseState(ws); dir != "" {
		if _, err := clearLeftoverRebase(ws, name, dir); err != nil {
			return nil, fmt.Errorf("%s: abort the unfinished rebase co:op left in the fork: %w", name, err)
		}
	}
	before := forkspace.GitOut(ws, "rev-parse", "--verify", "--quiet", "refs/heads/"+name)
	if before == "" {
		return nil, ui.CommandFailed("Fork "+name+" has no branch "+name,
			"co:op rebases only the fork's own branch. Nothing was rebased, reviewed or merged.",
			[2]string{"Or discard its work:", "coop fork rm " + name + " --force"})
	}
	// Coop moves nothing else in the fork, so the person's answer to a conflict finds it as it was.
	if current := strings.TrimPrefix(forkspace.GitOut(ws, "symbolic-ref", "--quiet", "HEAD"), "refs/heads/"); current != name {
		on := "a detached HEAD"
		if current != "" {
			on = "the branch " + ui.SafeInline(current)
		}
		return nil, ui.CommandFailed("Fork "+name+" is not on its branch "+name,
			"It has "+on+" checked out. co:op rebases only the fork's own branch. Nothing was rebased, reviewed or merged.",
			[2]string{"Check out its branch:", GoBackCommand(ws, "checkout", name)}, ForkGitDrivers,
			[2]string{"Then run its loop again:", continueCmd})
	}
	if err := requireTrackedClean(ws, name); err != nil {
		var tracked *forkTrackedChangesError
		if !errors.As(err, &tracked) {
			return nil, err
		}
		return nil, ui.CommandFailed("Fork "+name+" has uncommitted changes to tracked files",
			"co:op rebases this fork on the host, and Git refuses to rebase over them. Nothing was rebased, reviewed or merged.",
			[2]string{"Commit or discard them in the fork:", ForkGitCommand(ws, "status")}, ForkGitDrivers,
			[2]string{"Then run its loop again:", continueCmd})
	}
	if err := checkForkOperation(ws, name); err != nil {
		return nil, err
	}
	files, err := beforeRebase(repo, ws, before, onto)
	if err != nil {
		return nil, fmt.Errorf("%s: prepare its Git LFS files for a rebase: %w", name, err)
	}
	defer func() { err = errors.Join(err, files.restore()) }()
	_, rebaseErr := forkGitOut(ws, "rebase", onto, name)
	if rebaseErr == nil {
		return nil, nil
	}
	// A rebase Git refused before it started, such as one that would overwrite an untracked file,
	// leaves no state to abort, and its own error says why.
	if leftoverRebaseState(ws) == "" {
		return nil, fmt.Errorf("%s: rebase onto %s: %w", name, onto, rebaseErr)
	}
	if err := checkForkOperation(ws, name); err != nil {
		return nil, err
	}
	conflicts = unmergedPaths(ws)
	if _, err := forkGitOut(ws, "rebase", "--abort"); err != nil {
		return conflicts, fmt.Errorf("%s: the rebase onto %s stopped (%v), and aborting it failed: %w", name, onto, rebaseErr, err)
	}
	if after := forkspace.GitOut(ws, "rev-parse", "--verify", "--quiet", "refs/heads/"+name); after != before {
		return conflicts, fmt.Errorf("%s: the aborted rebase left the branch on %s, not %s", name, after, before)
	}
	if len(conflicts) == 0 {
		return nil, fmt.Errorf("%s: rebase onto %s: %w", name, onto, rebaseErr)
	}
	return conflicts, nil
}

// HostRebaseConflictError is the person's part after RebaseOnHost stopped on conflicts: the fork is
// unchanged, and they rebase it by hand, then run its loop again, which checks and reviews the
// result. branch is the parent branch in words.
func HostRebaseConflictError(ws, name, branch, onto string, conflicts []string, continueCmd string) error {
	named := make([]string, len(conflicts))
	for i, path := range conflicts {
		named[i] = ui.SafeInline(path)
	}
	return ui.CommandFailed("Fork "+name+"'s commits conflict with "+branch,
		"Its box hides files Git tracks, so Git in the box cannot rebase, and no agent ran. co:op's rebase onto "+onto[:12]+" on the host stopped on conflicts in "+ui.List(named, "and")+" and was aborted: the fork is unchanged. Nothing was reviewed or merged.",
		[2]string{"Rebase it by hand and resolve the conflicts:", ForkGitCommand(ws, "rebase", onto, name)},
		[2]string{"After resolving them, continue:", continueRebaseCommand(ws)}, ForkGitDrivers,
		[2]string{"Then check and review it:", continueCmd},
		[2]string{"Or discard its work:", "coop fork rm " + name + " --force"})
}

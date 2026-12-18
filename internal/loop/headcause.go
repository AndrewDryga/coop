package loop

import (
	"fmt"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// noHeadCause says why the loop could not read HEAD: the folder is not a Git repository at all, or
// it is one with no commit yet. The fixes differ, and telling someone outside Git to commit sends
// them looking for a repository that does not exist.
func noHeadCause(repo string) string {
	if _, inGit, err := forkspace.RepositoryRoot(repo); err == nil && !inGit {
		return "This folder is not a Git repository.\nRun git init and commit the project files, then start the loop again."
	}
	return "This repository has no readable Git commit yet.\nCommit the initial project files, then start the loop again."
}

// RequireHead refuses a loop whose repository has no readable HEAD before anything is prepared:
// the container runtime, the base image and network access all come after it. Run reads HEAD
// again before its first box; this only moves the refusal ahead of that slow preparation.
func RequireHead(repo string) error {
	head, err := forkspace.GitOutErr(repo, "rev-parse", "HEAD")
	if err != nil {
		ui.Failure("Could not start the loop", noHeadCause(repo))
		return ui.Reported(fmt.Errorf("read HEAD of %s: %w", repo, err))
	}
	return RefuseShallowHistory(repo, head, "")
}

// RefuseShallowHistory refuses a loop in a shallow clone whose history the audit cannot read, before
// any agent runs: every completion reads head's whole history from raw commits, so none could pass.
// fork names the fork the loop works, "" for a local loop, which may still run in a fork's own
// folder. It changes only when the refusal comes.
//
// The way on for a fork is a new fork, never a fetch into this one: a fetch in the fork runs the
// transport programs (remote.<name>.uploadpack, core.gitProxy, core.askPass, credential.helper) its
// agent's config names (forkctl.RefuseShallowFork). Removing the fork comes last.
func RefuseShallowHistory(repo, head, fork string) error {
	if !tasks.ShallowCheckout(repo) || tasks.HistoryReadable(repo, head) {
		return nil
	}
	// Run in a fork's own folder, "this checkout" would be the fork: name the project's checkout.
	fetch := [2]string{"Fetch the full history into your checkout, if it is shallow too:", "git fetch --unshallow"}
	remove := "coop fork rm " + fork + " --force"
	if fork == "" {
		project, inFork := tasks.ForkFolder(repo)
		if inFork == "" {
			ui.Failure("Could not start the loop",
				"This checkout is a shallow clone, and co:op reads the whole history to check an attempt, so no task could be completed here. No agent ran.",
				[2]string{"Fetch the full history, then start the loop again:", "git fetch --unshallow"})
			return ui.Reported(fmt.Errorf("%s is a shallow clone whose history the audit cannot read", repo))
		}
		fork = inFork
		fetch[1] = ui.ShellLine([]string{"git", "-C", project, "fetch", "--unshallow"})
		remove = ui.ShellLine([]string{"cd", project}) + " && coop fork rm " + fork + " --force"
	}
	ui.Failure("Could not start the loop",
		"Fork "+fork+" was made from a shallow clone, and co:op reads the whole history to check an attempt, so no task could be completed in it. No agent ran, and the fork was not changed.",
		fetch,
		[2]string{"", "Then start a fork with a new name, from your checkout or from a full clone."},
		[2]string{"Its commits stay in fork " + fork + ". Copy one to your branch, in your checkout:", "git cherry-pick <commit>"},
		[2]string{"Or remove the fork and its work:", remove})
	return ui.Reported(fmt.Errorf("%s is a shallow clone whose history the audit cannot read", repo))
}

// ShallowHistoryUnreadable reports that repo is a shallow clone whose history the audit cannot read,
// so no task could be completed in it or in a fork of it. It only reads. A checkout whose HEAD
// cannot be read is not one: it has no commit yet, which is said elsewhere.
func ShallowHistoryUnreadable(repo string) bool {
	head, err := forkspace.GitOutErr(repo, "rev-parse", "HEAD")
	return err == nil && tasks.ShallowCheckout(repo) && !tasks.HistoryReadable(repo, head)
}

// RefuseShallowSource refuses a loop in a fork that is still to be made, when the checkout it would
// be made from is a shallow clone the audit cannot read. The caller asks before it makes the fork
// or takes a task, so the refusal leaves nothing behind. A checkout whose HEAD cannot be read is
// not refused here: making the fork says that.
func RefuseShallowSource(repo, fork string) error {
	if !ShallowHistoryUnreadable(repo) {
		return nil
	}
	ui.Failure("Could not start fork "+fork,
		"This checkout is a shallow clone, and co:op reads the whole history to check an attempt, so no task could be completed in a fork of it. No fork was made and no agent ran.",
		[2]string{"Fetch the full history, then start the fork again:", "git fetch --unshallow"})
	return ui.Reported(fmt.Errorf("%s is a shallow clone whose history the audit cannot read", repo))
}

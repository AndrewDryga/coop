package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/loop"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// makeForkLocked makes a new fork's workspace, whole. A co:op killed before the end leaves the record
// BeginCreation wrote, by which every fork command knows the folder is not a fork. The caller holds
// the lifecycle lock.
func makeForkLocked(cfg *config.Config, repo, name string, isolated bool) error {
	// A new fork starts with no log and no check run: a loop's restarts keep their output, so what
	// a fork of the same name left behind would read as this fork's.
	_ = forkspace.RemoveLog(repo, name)
	_ = forkspace.RemoveCheckRun(repo, name)
	if err := forkspace.BeginCreation(repo, name); err != nil {
		return fmt.Errorf("record the new fork: %w", err)
	}
	err := setupForkBoundary(cfg, repo, name, isolated)
	if err == nil {
		ws := forkspace.Workspace(repo, name)
		if err = box.CopyForkServiceFiles(repo, ws); err != nil {
			err = errors.Join(err, os.RemoveAll(ws))
		}
	}
	// A failure removed the folder; one it could not remove keeps the record.
	if err != nil && !forkspace.WorkspaceGone(repo, name) {
		return err
	}
	return errors.Join(err, forkspace.FinishCreation(repo, name))
}

func setupForkBoundary(cfg *config.Config, repo, name string, isolated bool) error {
	if err := cloneForkBoundary(repo, name, isolated); err != nil {
		if branch := forkspace.GitOut(repo, "symbolic-ref", "--short", "--quiet", "HEAD"); branch != "" &&
			forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", "HEAD") == "" {
			return ui.CommandFailed("Your branch "+ui.SafeInline(branch)+" has no commits yet",
				"A fork starts from your branch's last commit.",
				[2]string{"Make one, then create the fork again:", "git add <files> && git commit"})
		}
		return err
	}
	// An interactive fork of a shallow checkout is still created; its merge refuses it, so say it now
	// rather than after an agent has worked in it. A loop never gets here: forkCreate refuses it
	// before the fork is made (refuseShallowForkLoop).
	if tasks.ShallowCheckout(repo) {
		ui.Warn("this checkout is a shallow clone, so fork %s cannot be looped or merged until it has the full history: run git fetch --unshallow here, then start a new fork", name)
	}
	ws := forkspace.Workspace(repo, name)
	if err := box.SnapshotForkApprovals(context.Background(), cfg, repo, ws); err != nil {
		return errors.Join(fmt.Errorf("copy approvals into new fork: %w", err), os.RemoveAll(ws))
	}
	return nil
}

// refuseShallowForkLoop refuses a fork loop in which no task could be completed, because Coop reads
// the whole history to check an attempt: a fork still to be made from a shallow checkout, or a
// fork that exists and is shallow. It only reads, so a refusal leaves the fork and the queue as
// they were.
func refuseShallowForkLoop(repo, ws, name string, existing bool) error {
	if !existing {
		return loop.RefuseShallowSource(repo, name)
	}
	head, err := forkspace.GitOutErr(ws, "rev-parse", "HEAD")
	if err != nil {
		return nil // the loop itself says what is wrong with a fork whose HEAD cannot be read
	}
	return loop.RefuseShallowHistory(ws, head, name)
}

func cloneForkBoundary(repo, name string, isolated bool) error {
	if !isolated {
		if err := forkctl.RefuseOwnReviewBranch(repo, name, ""); err != nil {
			return err
		}
		if _, err := forkspace.Setup(repo, name); err != nil {
			return err
		}
		return warnForkPointers(repo)
	}
	output, err := forkspace.ObserveGit(context.Background(), repo, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("capture isolated fork base: %w", err)
	}
	// Git emits exactly one object ID followed by a newline.
	commit := string(output)
	if len(commit) > 0 && commit[len(commit)-1] == '\n' {
		commit = commit[:len(commit)-1]
	}
	if _, err = forkspace.SetupIsolatedContext(context.Background(), repo, name, commit); err != nil {
		return err
	}
	return warnForkPointers(repo)
}

// warnForkPointers says why the new fork has pointers in place of the project's Git LFS files, if it does.
func warnForkPointers(repo string) error {
	reason, err := forkspace.WaitingLFS(context.Background(), repo)
	if reason != nil {
		ui.Warn("%s", reason)
	}
	return err
}

func bindForkBoundary(repo, name string, isolated bool) (forkspace.Identity, error) {
	if err := forkspace.RefuseImmutablePrimaryMutation(forkspace.Workspace(repo, name)); err != nil {
		return forkspace.Identity{}, err
	}
	if isolated {
		return forkspace.EnsureIsolatedGenerationLocked(repo, name)
	}
	return forkspace.EnsureGenerationLocked(repo, name)
}

func forkBoundaryMode(repo, name string, requested, fresh bool) (bool, error) {
	if err := forkspace.RefuseImmutablePrimaryMutation(forkspace.Workspace(repo, name)); err != nil {
		return false, err
	}
	identity, present, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return false, err
	}
	exists := !forkspace.WorkspaceGone(repo, name)
	if !present && exists {
		identity, present, err = recoverForkBoundary(repo, name)
		if err != nil {
			return false, err
		}
	}
	var isolated bool
	if present {
		isolated, err = forkspace.IsolatedGeneration(repo, identity)
		if err != nil {
			return false, err
		}
	}
	if exists && requested && !isolated && !fresh {
		return false, fmt.Errorf("fork %s is not isolated — create a new fork with --isolated; its existing work is unchanged", name)
	}
	// Read surviving authority before orphan cleanup, even when the workspace is absent.
	return requested || isolated, nil
}

func recoverForkBoundary(repo, name string) (forkspace.Identity, bool, error) {
	if _, err := os.Lstat(filepath.Join(forkspace.Workspace(repo, name), forkspace.GenerationMarkerName)); errors.Is(err, os.ErrNotExist) {
		return forkspace.Identity{}, false, nil
	} else if err != nil {
		return forkspace.Identity{}, false, err
	}
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		return forkspace.Identity{}, false, err
	}
	defer unlock()
	identity, err := forkspace.EnsureGenerationLocked(repo, name)
	return identity, err == nil, err
}

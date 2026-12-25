package forkctl

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// HoldDesktopFork serializes desktop Git writes with loop starts, reservations,
// landing and removal. Closing the pipe (including on app exit) releases it.
func HoldDesktopFork(repo, name, path, operation string, done io.Reader, ready io.Writer) error {
	if !forkspace.ValidExistingName(name) || path != forkspace.Workspace(repo, name) || (operation != "edit" && operation != "pull") {
		return errors.New("invalid fork or operation")
	}
	unlock, err := lockForkForMerge(repo, name)
	if err != nil {
		return err
	}
	defer unlock()
	id, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !ok {
		return errors.New("cannot verify fork identity")
	}
	if err := forkspace.ValidateGenerationWorkspace(repo, id); err != nil {
		return err
	}
	if err := forkspace.RequireNoRebaseInstall(repo, id); err != nil {
		return err
	}
	if _, err := os.Lstat(forkspace.LandIntentPath(repo, id)); !os.IsNotExist(err) {
		return errors.New("fork landing has not finished")
	}
	isolated, err := forkspace.IsolatedGeneration(repo, id)
	if err != nil {
		return err
	}
	if isolated {
		if err := forkspace.ValidateIndependentGit(path); err != nil {
			return err
		}
	}
	if forkspace.GitOut(path, "symbolic-ref", "--quiet", "HEAD") != "refs/heads/"+name {
		return errors.New("fork branch changed")
	}
	if operation == "pull" {
		if err := ForkWorktreeClean(path); err != nil {
			return err
		}
	}
	if !isolated {
		if err := forkspace.EnsurePrivateObjectsLocked(repo, id); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(ready, "ready", isolated); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, done)
	return err
}

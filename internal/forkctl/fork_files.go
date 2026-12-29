package forkctl

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// forkGitOut is GitOutErr for a command that writes the fork's files. Git LFS under the trusted view
// finds none of the fork's payloads and stops Git halfway, so it leaves the pointers, and lfsFiles
// writes the payloads afterwards.
func forkGitOut(ws string, args ...string) (string, error) {
	return forkspace.GitOutErrWithEnv(ws, forkspace.CheckoutEnv(), args...)
}

// errPayloadsInterrupted is Ctrl-C while co:op reads or writes Git LFS payloads.
var errPayloadsInterrupted = errors.New("interrupted while writing Git LFS files — some may still be pointers")

// withPayloads runs do, which hashes or copies Git LFS payloads. A fork's box chooses how large those in
// its store are, so the context ends after forkspace.PayloadTimeLimit, and at Ctrl-C, which then comes
// back as errPayloadsInterrupted instead of ending co:op with a half-written file left behind.
func withPayloads(do func(context.Context) error) error {
	signaled, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signaled, forkspace.PayloadTimeLimit)
	defer cancel()
	err := do(ctx)
	if signaled.Err() != nil {
		return errPayloadsInterrupted
	}
	return err
}

// lfsFiles is the Git LFS files of the fork at ws that a move of its checkout may leave as pointers.
// onto is the project's commit that the fork is rebased onto.
type lfsFiles struct {
	repo, ws, onto string
	names          map[string]bool
}

// beforeRebase makes the fork's checkout ready for a rebase of its branch at tip onto onto. With Git
// LFS set up only in the project's config, the trusted view calls hydrated files changed, and the
// rebase would refuse them; they become pointers until restore.
func beforeRebase(repo, ws, tip, onto string) (lfsFiles, error) {
	files := lfsFiles{repo: repo, ws: ws, onto: onto, names: map[string]bool{}}
	// The rebase can drop commits that a pull already brought to the project.
	if err := withPayloads(func(ctx context.Context) error {
		return forkspace.RecordForkPointers(ctx, repo, filepath.Base(ws), onto)
	}); err != nil {
		return files, err
	}
	if forkspace.UsesLFS(repo) || forkspace.UsesLFS(ws) {
		names, err := forkspace.RebasedFiles(context.Background(), ws, tip, onto)
		if err != nil {
			return files, err
		}
		files.names = names
	}
	var pointers map[string]bool
	err := withPayloads(func(ctx context.Context) (err error) {
		pointers, err = forkspace.DehydrateForkLFSFiles(ctx, ws)
		return err
	})
	for name := range pointers {
		files.names[name] = true
	}
	if err != nil {
		_ = files.restore() // err stops the caller either way
	}
	return files, err
}

// SetForkBase records that the fork at ws now stands on the project's commit: for the change counts, and
// for the Git LFS files a later refused rebase puts back. Neither is worth failing a finished move for.
func SetForkBase(repo, ws, commit string) {
	_ = forkspace.SetWorkspaceBase(ws, commit)
	_ = forkspace.RecordForkBase(repo, filepath.Base(ws), commit)
}

// movedFiles is the files a checkout of the fork from one commit to the other writes.
func movedFiles(repo, ws, onto, from, to string) lfsFiles {
	files := lfsFiles{repo: repo, ws: ws, onto: onto}
	if forkspace.UsesLFS(repo) || forkspace.UsesLFS(ws) {
		files.names, _ = forkspace.ChangedFiles(context.Background(), ws, from, to)
	}
	return files
}

// restore writes the payloads that the fork has, or the project has for its own files, over the
// pointers. The commits are what they should be either way, so a file it cannot write is a warning. Its
// error is only errPayloadsInterrupted.
func (f lfsFiles) restore() error {
	if len(f.names) == 0 {
		return nil
	}
	var pointers []string
	head, err := forkspace.GitOutErr(f.ws, "rev-parse", "--verify", "HEAD^{commit}")
	if err == nil {
		err = withPayloads(func(ctx context.Context) (err error) {
			pointers, err = forkspace.HydrateForkLFSFiles(ctx, f.ws, head, f.names, forkspace.ForkLFS{Fork: f.ws, Project: f.repo, Onto: f.onto})
			return err
		})
	}
	dropErr := forkspace.DropViewLFSPayloads(f.ws)
	if errors.Is(err, errPayloadsInterrupted) {
		return err
	}
	if err = errors.Join(err, dropErr); err != nil {
		ui.Warn("could not write every Git LFS file of the fork at %s, so some may still be pointers (%s)", f.ws, ui.SafeInline(err.Error()))
	}
	warnForkPointers("the fork", pointers)
	return nil
}

// warnForkPointers names the files that hold a Git LFS pointer in the checkout called where. That can be
// a fork's pointer to a payload that only the project has, which co:op does not give it.
func warnForkPointers(where string, pointers []string) {
	if len(pointers) > 0 {
		ui.Warn("%s in %s — the fork does not have the contents: %s",
			ui.Count(len(pointers), "file is still a Git LFS pointer", "files are still Git LFS pointers"), where, fileList(pointers))
	}
}

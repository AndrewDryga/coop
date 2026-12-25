package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// Folders without Git still have host startup files. Pin the directory
// and the absence of a repository. Never ask Git to discover a parent.
func sessionBase(ctx context.Context, repo string) (localGitBase, error) {
	if _, err := os.Lstat(filepath.Join(repo, ".git")); errors.Is(err, os.ErrNotExist) {
		return observeFolder(repo)
	}
	return observeLocalBase(ctx, repo)
}

func observeFolder(repo string) (localGitBase, error) {
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return localGitBase{}, err
	}
	defer root.Close()
	id, err := draftIdentity(root)
	if err != nil {
		return localGitBase{}, err
	}
	if _, err := safefile.LstatMode(root, ".git"); !errors.Is(err, os.ErrNotExist) {
		return localGitBase{}, errors.Join(ErrHostFilesChanged, err)
	}
	return localGitBase{Folder: true, Checkout: fmt.Sprintf("folder-%x-%x", id[0], id[1])}, nil
}

func (base localGitBase) sameFolder(repo string) bool {
	observed, err := observeFolder(repo)
	return err == nil && observed == base
}

func (s *sessionBinding) validRevision(id string) bool {
	if s != nil && s.Folder {
		return id == ""
	}
	return forkspace.ValidObjectID(id)
}

func (g *GateCheckout) FolderSession() bool {
	return g.worker != nil && g.worker.session != nil && g.worker.session.Folder
}

func (base localGitBase) staged(ctx context.Context, repo string) (map[string]bool, error) {
	if base.Folder {
		return nil, nil
	}
	return localStaged(ctx, repo, base.Head)
}

func (p localPublication) checkSessionIndex(ctx context.Context, host string) error {
	if p.Base.Folder {
		if p.Staging == nil || p.Staging.Before != "" || p.Staging.After != "" || p.Tip != "" || !p.Base.sameFolder(host) {
			return ErrHostFilesChanged
		}
		return nil
	}
	return p.update().Check(ctx, host)
}

func (p localPublication) finishFolder(ctx context.Context, e *sourceEdits) error {
	if err := p.checked(ctx, e); err != nil {
		return err
	}
	if err := p.verifyFiles(e, true); err != nil {
		return err
	}
	if p.Authorized {
		host := e.roots[0]
		snap, err := captureRememberedFilesystemSnapshot(ctx, host.Name(), e.authority.profile, nil, e.views...)
		if err != nil {
			return err
		}
		policy, err := sourceRules(snap, e.private)
		if err != nil || !p.sameInputs(policy) {
			return errors.Join(err, ErrHostFilesChanged)
		}
		for _, item := range p.Paths {
			if err := p.checkHelpers(host, item); err != nil {
				return err
			}
		}
	}
	p.Phase = "installed"
	return p.save(e)
}

func SessionGitFacts(work string) *forkspace.GitFacts {
	if _, err := os.Lstat(filepath.Join(work, ".git")); err != nil {
		return nil
	}
	facts, _ := forkspace.CaptureGitFacts(work)
	return facts
}

func (g *GateCheckout) HasSessionGitWork(before *forkspace.GitFacts) bool {
	work := g.dir
	if _, err := os.Lstat(filepath.Join(work, ".git/info/sparse-checkout")); !errors.Is(err, os.ErrNotExist) {
		return true
	}
	if g.draft.edits.nested.Load() {
		return true
	}
	if before == nil {
		_, err := os.Lstat(filepath.Join(work, ".git"))
		return !errors.Is(err, os.ErrNotExist)
	}
	return before.HasPrivateRefs()
}

// A folder starts without metadata. A Git store created later inside
// that folder must meet the usual independence checks before reuse.
func validateWorkspaceStore(g *GateCheckout, workspace string) error {
	if g != nil && g.FolderSession() {
		if _, err := os.Lstat(filepath.Join(workspace, ".git")); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return forkspace.ValidateIndependentGit(workspace)
}

// Both service and adapter bind checks must exclude the entire original
// directory, even when there are no Git administration roots to add.
func (scope gateMountScope) folderParents(workspace string) ([]string, error) {
	parent, err := canonicalProjectDir(scope.fork)
	if err != nil || !sameDirectory(workspace, scope.draft) || !scope.folder.sameFolder(parent) {
		return nil, errors.Join(err, ErrHostFilesChanged)
	}
	parents := []string{parent}
	if scope.parent != scope.fork {
		repo, id, err := forkspace.ResolveProjectBinding(scope.fork)
		if err != nil || id == nil || repo != scope.parent {
			return nil, errors.Join(err, ErrHostFilesChanged)
		}
		if _, err := os.Lstat(filepath.Join(repo, ".git")); errors.Is(err, os.ErrNotExist) {
			root, err := canonicalProjectDir(repo)
			if err != nil {
				return nil, err
			}
			parents = append(parents, root)
		} else {
			roots, err := excludedProjectRoots(repo)
			if err != nil {
				return nil, err
			}
			parents = append(parents, roots...)
		}
	}
	if _, err := os.Lstat(filepath.Join(workspace, ".git")); !errors.Is(err, os.ErrNotExist) {
		if err := forkspace.ValidateIndependentGit(workspace); err != nil {
			return nil, err
		}
	}
	return parents, nil
}

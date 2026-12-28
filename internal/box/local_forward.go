package box

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
)

// ErrUnfinishedDraft is a parked checkout whose agent stopped in the middle of a Git operation.
var ErrUnfinishedDraft = errors.New("its Git work is unfinished")

// ParkedWork reports a parked assignment that could not follow the project from
// Base to its new commit. Dir is the private checkout, which keeps all its work.
type ParkedWork struct {
	Dir, Base string
	Err       error
}

// parkedWork is err as a ParkedWork, unless it says nothing about whether the draft can follow: a
// stop, or files or Git state that moved or failed their check. Those still end the run.
func parkedWork(ctx context.Context, dir, base string, err error) error {
	if ctx.Err() != nil || errors.Is(err, ErrHostFilesChanged) {
		return err
	}
	return &ParkedWork{Dir: dir, Base: base, Err: err}
}

func (e *ParkedWork) Error() string { return e.Err.Error() }
func (e *ParkedWork) Unwrap() error { return e.Err }

// Uncommit is the command that turns the checkout's own commits back into staged changes, so the
// next run can bring the checkout to the project's new commit. It is empty for a path that cannot
// be shown as one line of shell, or a Base that is no commit ID.
func (e *ParkedWork) Uncommit() string {
	if !shellPlain(e.Dir) || !forkspace.ValidObjectID(e.Base) {
		return ""
	}
	return "git -C " + shellQuote(e.Dir) + " reset --soft " + e.Base
}

// UndoOperation is the command that gives up the Git operation an agent left unfinished in the
// checkout. It is empty when none is the reason, or when the command cannot be shown.
func (e *ParkedWork) UndoOperation() string {
	var paused *forkspace.GitOperationError
	if !errors.Is(e.Err, ErrUnfinishedDraft) || !errors.As(e.Err, &paused) || !shellPlain(e.Dir) {
		return ""
	}
	switch paused.Name {
	case "merge", "rebase", "cherry-pick", "revert":
		return "git -C " + shellQuote(e.Dir) + " " + paused.Name + " --abort"
	}
	return ""
}

// A parked assignment can follow a dependency without resetting its worktree.
// Record the exact incoming files before touching the private checkout. On
// restart each path must still be at one of the two recorded versions.
func (e *sourceEdits) advanceLocal(ctx context.Context, before, tip string) error {
	host, work := e.roots[0].Name(), e.roots[1].Name()
	if _, err := e.readPublication(); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(err, errors.New("finish the earlier task publication before advancing its draft"))
	}
	if e.Host.Head == tip {
		return nil // common.json was saved just before the draft record
	}
	if e.Host.Head != before {
		return ErrHostFilesChanged
	}
	if _, err := forkspace.ObserveGit(ctx, host, "merge-base", "--is-ancestor", before, tip); err != nil {
		return errors.New("host history diverged from the parked task, kept its private checkout")
	}
	// An agent that died in the middle of a merge left the draft unable to follow. Nothing on the
	// host changed, so this is the draft's own state, never ErrHostFilesChanged.
	if err := forkspace.CheckGitPublication(work); err != nil {
		return fmt.Errorf("%w: %w", ErrUnfinishedDraft, err)
	}
	want := e.Host
	want.Head = tip
	valid := func(ctx context.Context) bool {
		base, err := observeLocalBase(ctx, host)
		return err == nil && base == want && forkspace.CheckGitPublication(host) == nil && forkspace.CheckGitPublication(work) == nil
	}
	if !valid(ctx) {
		return ErrHostFilesChanged
	}
	staged, err := localStaged(ctx, host, tip)
	if err != nil {
		return err
	}
	if e.Incoming == nil {
		p, err := e.incomingPaths(ctx, tip, staged)
		if err != nil {
			return err
		}
		// Never re-enable live writes for private staging that paused
		// the watcher before the dependency landed.
		privateBase, err := forkspace.ObserveSourceBase(ctx, work)
		if err != nil {
			return err
		}
		if e.Git[1] != privateBase {
			e.Git[1] = ""
		}
		e.Incoming = &p
		if err := e.save(); err != nil {
			return err
		}
	}
	p := e.Incoming
	if p.Tip != tip || p.Base.Head != before || p.Base.Branch != want.Branch {
		return ErrHostFilesChanged
	}
	installed := p.installed(ctx, work)
	if !installed {
		base, err := observeLocalBase(ctx, work)
		if err != nil || base != p.Base {
			return errors.Join(ErrHostFilesChanged, err)
		}
	}
	for _, item := range p.Paths {
		src, found := readWorkingSource(e.roots[0], item.Name, false)
		dst, ok := readWorkingSource(e.roots[1], item.Name, false)
		if !ok || !found || !src.matches(item.After.Sum, item.After.Mode) || staged[hostsurface.Key(item.Name)] {
			return ErrHostFilesChanged
		}
		if !dst.matches(item.After.Sum, item.After.Mode) {
			if installed || !dst.matches(item.Before.Sum, item.Before.Mode) {
				return fmt.Errorf("preserved pending work at %q", item.Name)
			}
			if err := e.transfer(ctx, 1, item.Name, src, dst, nil, valid); err != nil {
				return err
			}
		}
	}
	if !valid(ctx) {
		return ErrHostFilesChanged
	}
	if !installed {
		move := forkspace.GitRefCommand(ctx, work, "update-ref", "--no-deref", p.Base.Branch, tip, before)
		if err := move.Run(); err != nil {
			return err
		}
	}
	check := func() bool { return valid(ctx) && p.installed(ctx, work) }
	if len(p.Paths) != 0 {
		applied, err := p.update().Applied(ctx, work, p.names())
		if err != nil {
			return err
		}
		if !applied {
			if err := p.update().Apply(ctx, work, p.Index, func() bool { return p.installed(ctx, work) }); err != nil {
				return err
			}
		}
	}
	for i, root := range e.roots {
		if i == 1 && e.Git[i] == "" {
			continue
		}
		e.Git[i], e.Index[i], err = forkspace.ObserveSourceIndex(ctx, root.Name())
		if err != nil {
			return err
		}
	}
	now, err := localStaged(ctx, host, tip)
	if err != nil || !maps.Equal(now, staged) || !check() {
		return errors.Join(err, ErrHostFilesChanged)
	}
	for _, item := range p.Paths {
		e.Original[item.Name], e.Common[item.Name] = item.After, item.After
	}
	maps.Copy(e.Outside, staged)
	e.Host, e.Incoming = want, nil
	return e.save()
}

func (e *sourceEdits) incomingPaths(ctx context.Context, tip string, staged map[string]bool) (localPublication, error) {
	host, work := e.roots[0].Name(), e.roots[1].Name()
	base, err := observeLocalBase(ctx, work)
	p := localPublication{Base: base, Tip: tip}
	if err != nil || base.Head != e.Host.Head || base.Branch != e.Host.Branch {
		return p, errors.Join(err, errors.New("the parked task has its own history, preserving its private checkout"))
	}
	p.Index, err = forkspace.IndexGeneration(ctx, work)
	if err != nil {
		return p, err
	}
	private, err := localStaged(ctx, work, base.Head)
	if err != nil {
		return p, err
	}
	seen := map[string]bool{}
	budget := sourceFileBudget
	err = forkspace.VisitTreeDelta(ctx, host, base.Head, tip, func(header, name string) error {
		fields, key := strings.Fields(header), hostsurface.Key(name)
		if len(fields) != 5 || !utf8.ValidString(name) || !filepath.IsLocal(name) || filepath.Clean(name) != name || seen[key] || len(seen) >= 100000 {
			return errors.New("invalid incoming paths")
		}
		seen[key] = true
		if staged[key] || private[key] || e.Outside[key] || e.Outside[name] || !e.authority.allows(name) || hasNestedStore(e.roots[0], name) || hasNestedStore(e.roots[1], name) {
			return fmt.Errorf("cannot advance the parked task over %q", name)
		}
		old, err := checkoutVersion(ctx, work, fields[2], name, strings.TrimPrefix(fields[0], ":"), &budget, false)
		if err != nil {
			return err
		}
		next, err := checkoutVersion(ctx, host, fields[3], name, fields[1], &budget, false)
		if err != nil {
			return err
		}
		src, found := readWorkingSource(e.roots[0], name, false)
		dst, ok := readWorkingSource(e.roots[1], name, false)
		common := e.Common[name]
		if !ok || !found || !dst.matches(common.Sum, common.Mode) || !common.matchesGit(old) || !e.Original[name].matchesGit(old) || !(sourceVersion{src.sha256, src.mode}).matchesGit(next) {
			return fmt.Errorf("preserving changes at %q while resuming the parked task", name)
		}
		next.Mode = src.mode
		p.Paths = append(p.Paths, localPath{Name: name, Before: common, After: next})
		return nil
	})
	if err != nil {
		return p, err
	}
	return p, p.update().Check(ctx, work)
}

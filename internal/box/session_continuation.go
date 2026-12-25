package box

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
)

// The standalone Git store is a real repository. Share only the same
// per-key settings that survive ordinary box exits. Never replace its
// config with the host's raw file or run a host-provided Git program.
func (d *workerDraft) seedSessionSettings(ctx context.Context, repo, dir string) error {
	view := gitConfigView{}
	host, source, err := view.read(repo, nil, nil)
	if err != nil {
		return nil
	} // linked worktree or covered host config
	root, err := gitSettingsRoot(repo)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	s := gitSettings{repo: repo, root: root, start: gitSettingsStart{Source: source}}
	path := filepath.Join(dir, ".git", "config")
	initial, ok := readBoxGitConfig(dir)
	if !ok {
		return ErrHostFilesChanged
	}
	tree := hostFileTree{root: dir}
	seed, err := forkspace.SessionConfig(ctx, host, initial, func(value string) bool {
		if value == "" || filepath.IsAbs(value) || strings.HasPrefix(value, "~") || strings.HasPrefix(value, "%(prefix)") {
			return false
		}
		at := tree.resolve(".git/" + value)
		return at.ok && len(at.missing) == 0 && tree.mode(at.final).IsRegular()
	})
	if err != nil {
		return err
	}
	if !bytes.Equal(seed, initial) {
		if err := os.WriteFile(path, seed, 0600); err != nil {
			return err
		}
	}
	if err := s.applySavedGitSettings(path, host); err != nil {
		return err
	}
	data, ok := readBoxGitConfig(dir)
	if !ok {
		return errors.New("the session Git config could not be read back")
	}
	s.start.Initial = data
	d.record.Settings = &s.start
	return nil
}

func (d *workerDraft) saveSessionSettings(repo, dir string) {
	if d.record.Settings == nil {
		return
	}
	root, err := gitSettingsRoot(repo)
	if err != nil {
		return
	}
	harvestGitSettings(root, repo, dir, *d.record.Settings, gitConfigView{})
}

var ErrPendingSession = errors.New("finish the saved session update before running more commands")

// ContinueSession prepares an explicitly selected, stopped checkout for
// another command. A fresh command never executes against an unfinished
// publication. Changing the host-only stage pointer is the single commit
// point for the next baseline. Before it, replay still sees the old one.
func (g *GateCheckout) ContinueSession(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.draft
	if d == nil || d.record.Session == nil || d.edits == nil || d.record.Owner != [2]string{} {
		return ErrHostFilesChanged
	}
	if err := g.validateLocked(); err != nil {
		return err
	}
	e := d.edits
	p, err := e.readPublication()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.Staging == nil || p.Staging.Before != d.record.InitialIndex || p.Base != e.Host {
		return ErrHostFilesChanged
	}
	switch p.Phase {
	case "declined":
		if p.Authorized || p.Attempted != 0 {
			return ErrHostFilesChanged
		}
		d.record.DeclinedProposal = p.sessionProposal()
		if editorKind(d.record.Session.Kind) {
			d.record.Declined, _ = e.editorVersion(ctx)
		}
		if err := d.write(); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(e.stage.Name(), sessionTasksFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(filepath.Join(e.stage.Name(), localJournal)); err != nil {
			return err
		}
		return e.stage.Sync()
	case "installed":
		if !p.tasksFinished() {
			return ErrPendingSession
		}
		if !p.installed(ctx, g.parent) {
			if err := g.followSessionSigning(ctx, &p); err != nil {
				return err
			}
		}
	default:
		return ErrPendingSession
	}
	owner, index := e.Host, ""
	if !e.Host.Folder {
		owner, err = observeLocalBase(ctx, g.dir)
		if err != nil || owner.Branch != p.Base.Branch || owner.Head != p.Tip {
			return errors.Join(err, ErrHostFilesChanged)
		}
		index, err = forkspace.PrivateIndexTree(ctx, g.dir)
		if err != nil || index != p.Staging.After {
			return errors.Join(err, ErrHostFilesChanged)
		}
	}
	next := d.record
	next.Declined, next.DeclinedProposal = "", ""
	next.Base, next.InitialIndex, next.EditsID = p.Tip, index, randid.Hex(8)
	if err := d.state.Mkdir(next.editsName(), 0700); err != nil {
		return err
	}
	stage := filepath.Join(filepath.Dir(e.stage.Name()), next.editsName())
	fresh, err := openSourceBaseline(ctx, g.parent, g.dir, stage, e.views, e.private, false, e, e.Host.Folder, nil)
	if err != nil {
		return err
	}
	if fresh.Host.Head != p.Tip || fresh.Host.Branch != owner.Branch || fresh.Host.Checkout != p.Base.Checkout {
		fresh.close()
		return ErrHostFilesChanged
	}
	if next.Settings != nil {
		if data, ok := readBoxGitConfig(g.dir); ok {
			start := *next.Settings
			start.Initial = data
			next.Settings = &start
		}
	}
	previous := d.record
	d.record = next
	if err := d.write(); err != nil {
		d.record = previous
		fresh.close()
		return err
	}
	d.edits = fresh
	e.close()
	return nil
}

// PrepareSigning records the exact host-verified replacement before
// the ref swap. A failed swap leaves the unsigned tip usable. A resume
// after a successful swap can follow only this replacement.
func (s SessionCommits) PrepareSigning(old, signed string) error {
	if s.stage == "" {
		return nil
	}
	if old != s.Tip || !forkspace.ValidObjectID(old) || !forkspace.ValidObjectID(signed) {
		return ErrHostFilesChanged
	}
	return config.WriteFileAtomicMode(filepath.Join(s.stage, "signed-"+old), []byte(signed), 0600)
}

func (g *GateCheckout) followSessionSigning(ctx context.Context, p *localPublication) error {
	if !forkspace.ValidObjectID(p.Tip) {
		return ErrHostFilesChanged
	}
	data, err := forkspace.ReadRecord(filepath.Join(g.draft.edits.stage.Name(), "signed-"+p.Tip), "session signing", 64)
	old := p.Tip
	p.Tip = string(data)
	if err != nil || !forkspace.ValidObjectID(p.Tip) || !p.installed(ctx, g.parent) {
		return ErrHostFilesChanged
	}
	current, err := observeLocalBase(ctx, g.dir)
	if err != nil || current.Branch != p.Base.Branch {
		return errors.Join(err, ErrHostFilesChanged)
	}
	if current.Head == p.Tip {
		return nil
	} // retry after advancing the private branch
	if current.Head != old {
		return ErrHostFilesChanged
	}
	if err := forkspace.GitFetchPinnedContext(ctx, g.parent, g.dir, p.Tip); err != nil {
		return err
	}
	before, err := forkspace.GitOutErr(g.dir, "rev-parse", "--verify", old+"^{tree}")
	if err != nil {
		return err
	}
	after, err := forkspace.GitOutErr(g.dir, "rev-parse", "--verify", p.Tip+"^{tree}")
	if err != nil || before != after || !p.installed(ctx, g.parent) {
		return errors.Join(err, ErrHostFilesChanged)
	}
	return forkspace.GitRefCommand(ctx, g.dir, "update-ref", "--no-deref", current.Branch, p.Tip, old).Run()
}

package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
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
		return errPrivateConfig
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
		return errNoSavedSession
	}
	if err := g.validateLocked(); err != nil {
		return err
	}
	e := d.edits
	moved := false
	p, err := e.readPublication()
	left := p.unfinished(p.tips(e)) // before p follows its signed copy
	if d.record.Retired && (errors.Is(err, os.ErrNotExist) || p.Phase == "declined" || p.Phase == "installed" && p.tasksFinished()) {
		return errSharingChanged // it can hold files the project stopped sharing
	}
	if errors.Is(err, os.ErrNotExist) {
		return g.followContinued(ctx)
	}
	if err != nil {
		return err
	}
	if p.Staging == nil || p.Staging.Before != d.record.InitialIndex || p.Base != e.Host {
		return errSavedUpdate
	}
	switch p.Phase {
	case "declined":
		if p.Authorized || p.Attempted != 0 {
			return errSavedUpdate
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
			// The project is at the signed copy of this update, or someone
			// committed after it. Continue from the update and follow them.
			if signed := p; g.followSessionSigning(ctx, &signed) == nil {
				p = signed
			} else if now, err := observeLocalBase(ctx, g.parent); err != nil || now.Checkout != p.Base.Checkout || now.Branch != p.Base.Branch || now.Unborn {
				if err == nil && now.Checkout == p.Base.Checkout && now.Branch != p.Base.Branch {
					err = errProjectBranch
				}
				return errors.Join(err, ErrHostFilesChanged)
			} else {
				moved = true
			}
		}
	default:
		return ErrPendingSession
	}
	owner, index := e.Host, ""
	if !e.Host.Folder {
		owner, err = observeLocalBase(ctx, g.dir)
		if err != nil || owner.Branch != p.Base.Branch || owner.Head != p.Tip {
			return causeOr(err, errPrivateMoved)
		}
		index, err = forkspace.PrivateIndexTree(ctx, g.dir)
		if err != nil || index != p.Staging.After {
			return causeOr(err, errPrivateMoved)
		}
	}
	next := d.record
	next.EditorHold, next.HeldFile = "", ""
	next.Declined, next.DeclinedProposal = "", ""
	next.Unfinished = append(slices.Clone(next.Unfinished), left...)
	if n := len(next.Unfinished); n > 100 {
		next.Unfinished = next.Unfinished[n-100:]
	}
	next.Base, next.InitialIndex, next.EditsID = p.Tip, index, randid.Hex(8)
	if err := d.state.Mkdir(next.editsName(), 0700); err != nil {
		return err
	}
	stage := filepath.Join(filepath.Dir(e.stage.Name()), next.editsName())
	e.following = moved
	fresh, err := openSourceBaseline(ctx, g.parent, g.dir, stage, e.views, e.private, false, e, e.Host.Folder, nil, nil)
	if err != nil {
		return err
	}
	if moved {
		// The checkout is still at its own update. Record that as the
		// base, and let the follow below bring the project's commits.
		fresh.Host = p.Base
		fresh.Host.Head, fresh.Host.Unborn = p.Tip, false
		err = fresh.save()
	}
	if err != nil || fresh.Host.Head != p.Tip || fresh.Host.Branch != owner.Branch || fresh.Host.Checkout != p.Base.Checkout {
		fresh.close()
		return causeOr(err, ErrHostFilesChanged)
	}
	if next.Settings != nil {
		if data, ok := readBoxGitConfig(g.dir); ok {
			start := *next.Settings
			start.Initial = data
			next.Settings = &start
		}
	}
	next.Modules = slices.Clone(next.Modules)
	for i := range next.Modules {
		if err := refreshModuleSetting(ctx, e, p.Paths, &next.Modules[i]); err != nil {
			fresh.close()
			return err
		}
	}
	previous := d.record
	d.record = next
	if err := d.write(); err != nil {
		d.record = previous
		fresh.close()
		return err
	}
	fresh.bases.initialIndex = next.InitialIndex
	d.edits = fresh
	e.close()
	if moved {
		return g.followContinued(ctx)
	}
	return nil
}

// followContinued starts the next command from the project's current
// commit. A follow that needs a choice leaves the checkout as it was, for
// its agent to resolve. Only an unfinished one must not run on.
func (g *GateCheckout) followContinued(ctx context.Context) error {
	release, err := g.worker.session.lockWorkspace(g.parent)
	if err != nil {
		if g.draft.edits.Follow != nil {
			return err
		}
		return nil // a busy fork follows at its next publication
	}
	defer release()
	if err := g.followSession(ctx); err != nil {
		if g.draft.edits.Follow != nil {
			return err
		}
		_ = g.holdFollow(ctx, err)
	}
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
		return errSigningCommit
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

// Only refresh the exact projection we wrote. A user may have edited a
// module's local config independently while changing its linked source.
func refreshModuleSetting(ctx context.Context, e *sourceEdits, paths []localPath, setting *forkspace.ModuleSetting) error {
	for _, change := range paths {
		if !change.Review || change.Name != setting.Source {
			continue
		}
		draft := e.roots[1]
		current, ok := readSource(draft, setting.Private)
		if !ok || !current.exists {
			return nil
		}
		src, ok := readSource(draft, change.Name)
		if !ok || !src.matches(change.After.Sum, change.After.Mode) {
			return errPrivateMoved
		}
		data, err := setting.Project(ctx, draft.Name(), src.data, func(rel string) bool {
			key := fsfilter.NormalizeName(rel, e.authority.profile)
			return !privateServicePath(rel) && hostsurface.Key(filepath.Base(rel)) != ".git" &&
				!e.authority.private[key] && e.authority.flags[key]&fsfilter.Secret == 0 && !foldedSecretName(filepath.Base(key), e.authority.profile)
		})
		sum := fmt.Sprintf("%x", sha256.Sum256(data))
		// A retry can find the replacement already installed before
		// the draft record advanced. Carry its digest forward too.
		if current.sha256 != setting.Initial && (err != nil || current.sha256 != sum) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.sha256 != sum {
			install := hostFileInstall{expected: current.sha256, expectedMode: current.mode}
			if err := replaceFileAt(draft, e.stage, nil, setting.Private, data, current.mode, install); err != nil {
				return err
			}
		}
		setting.Initial = sum
	}
	return nil
}

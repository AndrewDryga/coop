package box

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
)

type localGitBase struct {
	Folder                 bool `json:",omitempty"`
	Checkout, Branch, Head string
	Unborn                 bool `json:",omitempty"`
}

func observeLocalBase(ctx context.Context, host string) (localGitBase, error) {
	id, head, branch, err := forkspace.PublicationHead(ctx, host)
	if err != nil {
		return localGitBase{}, err
	}
	if head == "" {
		name, empty, err := forkspace.UnbornBranch(ctx, host)
		if err != nil {
			return localGitBase{}, err
		}
		return localGitBase{Checkout: id, Branch: name, Head: empty, Unborn: true}, nil
	}
	return localGitBase{Checkout: id, Branch: branch, Head: head}, nil
}

// Include intent-to-add and index flags even when the staged bytes match
// a candidate. The worker cannot claim an owner's staged paths as its own.
func localStaged(ctx context.Context, host, head string) (map[string]bool, error) {
	staged := map[string]bool{}
	data, err := forkspace.ObserveGit(ctx, host, "diff-index", "--cached", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", head, "--")
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(string(data), "\x00") {
		if name != "" {
			staged[hostsurface.Key(name)] = true
		}
	}
	entries, err := forkspace.ObserveStaged(ctx, host, true)
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(entries, "\x00") {
		if line == "" || strings.HasPrefix(line, "H ") {
			continue
		}
		_, name, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, errors.New("invalid staging entry")
		}
		staged[hostsurface.Key(name)] = true
	}
	return staged, nil
}

const localJournal = "publication.json"

type localPath struct {
	Name, Object, GitMode string
	Before, After         sourceVersion
	Review                bool
	Owner                 bool `json:",omitempty"` // the person staged it: their index entry stays
	Helpers               []hostHelper
	Git                   []string `json:",omitempty"` // its names in Git, when Name is not the only one
	// Set while a parked task follows the project: After joins the task's own
	// change with this version, which is the project's. Literal says that
	// Object holds the working bytes, not what Git stores.
	Project *sourceVersion `json:",omitempty"`
	Literal bool           `json:",omitempty"`
	Marked  bool           `json:"-"` // After has conflict markers
	// Open is set when the project's folder held an edit on top of that version.
	Open     bool `json:",omitempty"`
	Preceded bool `json:"-"` // that edit is older than the task
}

// gitName is the file's present name in Git.
func (f localPath) gitName() string {
	if len(f.Git) != 0 {
		return f.Git[len(f.Git)-1]
	}
	return f.Name
}

type localPublication struct {
	TaskRequests []json.RawMessage `json:",omitempty"`
	TaskResults  []bool            `json:",omitempty"`
	TaskReasons  []string          `json:",omitempty"` // why a finished request left its task open
	TaskRetries  []int             `json:",omitempty"` // see UnfinishedTask.Retries
	// A session can leave partially staged files. Task workers instead
	// publish the accepted commit's tree as their entire index delta.
	Staging *forkspace.ReviewedIndexUpdate `json:",omitempty"`
	// Selected is what the project's index gets of Staging: all but the
	// files the person staged.
	Selected                  *forkspace.ReviewedIndexUpdate `json:",omitempty"`
	Base                      localGitBase
	Task                      forkspace.ExecutionTaskRef
	Draft, Tip, Index         string
	Own                       string `json:"-"` // the draft's own commit an advance undoes
	OriginalBase              string
	Paths                     []localPath
	Phase                     string
	Attempted                 int
	Policy, Request, Approval string
	Display                   string `json:",omitempty"`
	Authorized                bool
	Parents                   hostFileParents
	Inputs                    string
	DeletionInputs            map[int]string `json:",omitempty"`
	sized                     bool           // checkSizes ran just now
}

func (p localPublication) save(e *sourceEdits) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(filepath.Join(e.stage.Name(), localJournal), data, 0600)
}

// Git stores only the owner executable bit. The working copy and
// recovery journal still keep the actual permissions of each version.
func (v sourceVersion) matchesGit(blob sourceVersion) bool {
	return v.Sum == blob.Sum && v.Mode&0100 == blob.Mode&0100
}

type checkoutHash struct {
	hash.Hash
	budget    *int
	remaining int
}

func (h *checkoutHash) Write(data []byte) (int, error) {
	if len(data) > h.remaining || len(data) > *h.budget {
		return 0, errors.New("checkout content exceeds the comparison limit")
	}
	h.remaining -= len(data)
	*h.budget -= len(data)
	return h.Hash.Write(data)
}

func checkoutVersion(ctx context.Context, repo, object, name, mode string, budget *int, review bool) (sourceVersion, error) {
	var v sourceVersion
	switch mode {
	case "000000":
		return v, nil
	case "100644":
		v.Mode = 0644
	case "100755":
		v.Mode = 0755
	default:
		return v, fmt.Errorf("keep the private checkout for the file type change at %q", name)
	}
	buf := &checkoutHash{Hash: sha256.New(), budget: budget, remaining: sourceFileBudget}
	if review {
		buf.remaining = maxHostFileBytes
	}
	if err := forkspace.ObserveCheckoutBlob(ctx, repo, object, name, buf); err != nil {
		return v, err
	}
	v.Sum = hex.EncodeToString(buf.Sum(nil))
	return v, nil
}

func (p localPublication) installed(ctx context.Context, host string) bool {
	if p.Base.Folder {
		return p.Tip == "" && p.Base.sameFolder(host)
	}
	base, err := observeLocalBase(ctx, host)
	expected := p.Base
	expected.Head = p.Tip
	expected.Unborn = p.Base.Unborn && p.Tip == p.Base.Head
	return err == nil && base == expected
}

var errHostBranchMoved = errors.New("host branch moved, preserving the worker draft")

func (p localPublication) checked(ctx context.Context, e *sourceEdits) error {
	if p.Base.Folder {
		if e.Host != p.Base || p.Tip != "" || !p.Base.sameFolder(e.roots[0].Name()) {
			return ErrHostFilesChanged
		}
		return nil
	}
	if err := forkspace.CheckGitPublication(e.roots[0].Name()); err != nil {
		return err
	}
	base, err := observeLocalBase(ctx, e.roots[0].Name())
	if err != nil {
		return err
	}
	if base != p.Base {
		return errHostBranchMoved
	}
	return nil
}

func (p localPublication) verifyFiles(e *sourceEdits, finished bool) error {
	for i, file := range p.Paths {
		state, ok := e.readProject(file.Name, file.Review)
		if !ok || !state.matches(file.After.Sum, file.After.Mode) && (finished || i < p.Attempted || !state.matches(file.Before.Sum, file.Before.Mode)) {
			return fmt.Errorf("%w: host edit at %q", ErrHostFilesChanged, file.Name)
		}
	}
	return nil
}

func (p localPublication) names() []string {
	names := make([]string, 0, len(p.Paths))
	for _, f := range p.Paths {
		if f.Git != nil {
			names = append(names, f.Git...)
		} else {
			names = append(names, f.Name)
		}
	}
	return names
}

// indexNames are the names whose index entry this update moves.
func (p localPublication) indexNames() []string {
	p.Paths = slices.DeleteFunc(slices.Clone(p.Paths), func(f localPath) bool { return f.Owner })
	return p.names()
}

func (p localPublication) update() forkspace.ReviewedIndexUpdate {
	if p.Selected != nil {
		return *p.Selected
	}
	if p.Staging != nil {
		return *p.Staging
	}
	return forkspace.ReviewedIndexUpdate{Before: p.Base.Head, After: p.Tip}
}

// PersonsEdit is a file that a finished task changes while the project's folder holds an edit of it
// that nobody has committed. Neither checkout changed.
type PersonsEdit struct{ Path, reason string }

func (e *PersonsEdit) Error() string { return fmt.Sprintf("%s at %q", e.reason, e.Path) }

type localUpdateKind uint8

const (
	localTask localUpdateKind = iota
	localRepair
	localCommand
)

// Only an already verified task range is eligible. The canonical checkout
// may have unrelated work. No read-tree, checkout or reset touches its files.
func (g *GateCheckout) prepareLocal(ctx context.Context, tip string, kind localUpdateKind, replay LocalReplay) (localPublication, error) {
	e := g.draft.edits
	p := localPublication{Base: e.Host, OriginalBase: e.Host.Head, Task: g.worker.task, Draft: g.draft.record.Name, Tip: tip, Phase: "prepared", sized: true}
	if replay.tip != "" {
		p.Base.Head, p.Tip = replay.parent, replay.tip
	}
	if err := p.checked(ctx, e); err != nil {
		return p, err
	}
	if e.Host.Branch == "HEAD" || !forkspace.ValidObjectID(tip) || e.Host.Head != g.draft.record.Base {
		return p, ErrHostFilesChanged
	}
	if err := forkspace.CheckGitPublication(g.dir); err != nil {
		return p, err
	}
	list, err := forkspace.ObserveGit(ctx, g.dir, "rev-list", "--parents", "-1", tip)
	if kind == localCommand {
		// A failed command may have left intermediate commits. A later
		// revert must not conceal an earlier startup file or gitlink.
		if _, _, err := e.sessionChanges(ctx, tip, forkspace.ReviewedIndexUpdate{}); err != nil {
			return p, err
		}
	} else if err != nil || (kind != localRepair && !slices.Equal(strings.Fields(string(list)), []string{tip, e.Host.Head})) {
		// A crash recovery can amend the last task binding without
		// changing either its tree or its parents.
		if err != nil || !g.recoveryAmend(ctx, p.Base.Head, tip) {
			return p, errors.New("the worker commit must directly follow the assigned base")
		}
	}
	if current, err := forkspace.ObserveGit(ctx, g.dir, "rev-parse", "--verify", "HEAD^{commit}"); err != nil || strings.TrimSpace(string(current)) != tip {
		return p, ErrHostFilesChanged
	}
	host := g.parent
	staged, err := localStaged(ctx, host, p.Base.Head)
	if err != nil {
		return p, err
	}
	snap, err := captureSourceSnapshot(ctx, host, e.authority.profile, e.views...)
	if err != nil {
		return p, err
	}
	now, err := sourceRules(snap, e.private)
	if err != nil {
		return p, err
	}
	budget := sourceFileBudget
	changes, clash, err := e.treeChanges(ctx, g.dir, e.Host.Head, tip)
	if err != nil {
		return p, err
	}
	if clash != "" {
		return p, twoSpellings(clash)
	}
	for _, change := range changes {
		name := change.Name
		for _, at := range append(change.Git, name) {
			if key := hostsurface.Key(at); staged[key] || e.Outside[key] || e.Outside[at] {
				return p, &PersonsEdit{at, "preserving outside staging or edits"}
			}
		}
		review := false
		for _, at := range change.Git {
			review = review || !now.allows(at) || !e.authority.allows(at)
		}
		if hasNestedStore(e.roots[0], name) || hasNestedStore(e.roots[1], name) || review && slices.ContainsFunc(change.Git, func(at string) bool {
			return !now.eligible(at, true) || !e.authority.eligible(at, true)
		}) {
			return p, fmt.Errorf("kept %q for protected file review", name)
		}
		old, err := checkoutVersion(ctx, host, change.Old.ID, change.was(), cmp.Or(change.Old.Mode, "000000"), &budget, review)
		if err != nil {
			return p, err
		}
		next, err := checkoutVersion(ctx, g.dir, change.New.ID, change.now(), cmp.Or(change.New.Mode, "000000"), &budget, review)
		if err != nil {
			return p, err
		}
		if original := e.Original[name]; !original.matchesGit(old) {
			return p, &PersonsEdit{name, "preserving changes that preceded this task"}
		}
		draft, ok := readWorkingSource(e.roots[1], name, review)
		if !ok || !(sourceVersion{draft.sha256, draft.mode}).matchesGit(next) {
			return p, fmt.Errorf("worker still has uncommitted changes at %q", name)
		}
		next.Mode = draft.mode
		// An ordinary save may have reached the owner before the commit.
		// Compare against the last common bytes, never a fresh host baseline.
		common := e.Common[name]
		live, ok := e.readProject(name, review)
		if !ok || !live.matches(common.Sum, common.Mode) {
			return p, &PersonsEdit{name, "host file changed"}
		}
		p.Paths = append(p.Paths, localPath{Name: name, Git: change.names(), Object: change.New.ID, GitMode: cmp.Or(change.New.Mode, "000000"), Before: common, After: next, Review: review})
	}
	slices.SortStableFunc(p.Paths, func(a, b localPath) int { return removalsFirst(a.After, b.After) })
	if err := forkspace.WithholdAbsentLFS(ctx, g.dir, host, e.Host.Head, tip); err != nil {
		return p, err
	}
	if err := forkspace.ImportIsolatedObjects(ctx, g.dir, host, tip); err != nil {
		return p, err
	}
	if err := p.update().Check(ctx, host); err != nil {
		return p, err
	}
	for _, item := range p.Paths {
		if item.Review {
			if err := p.requestReview(ctx, e); err != nil {
				return p, err
			}
			break
		}
	}
	return p, p.save(e)
}

// PublishLocalWorker runs after checking the task binding and acquiring
// host ref authority. A retry can finish an installed ref but never play
// an uncertain ref move a second time.
func (g *GateCheckout) PublishLocalWorker(ctx context.Context, tip string) error {
	return g.publishLocal(ctx, tip, localTask, LocalReplay{})
}

// PublishLocalCommand preserves a custom command's unbound draft commits
// after the controller verifies the only task binding in the whole range.
func (g *GateCheckout) PublishLocalCommand(ctx context.Context, tip string) error {
	return g.publishLocal(ctx, tip, localCommand, LocalReplay{})
}

// PublishLocalRepair is only for a verified audit reopen. The host has
// checked the repair and the replay of every following task in the range.
func (g *GateCheckout) PublishLocalRepair(ctx context.Context, tip string) error {
	return g.publishLocal(ctx, tip, localRepair, LocalReplay{})
}

func (g *GateCheckout) publishLocal(ctx context.Context, tip string, kind localUpdateKind, replay LocalReplay) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.edits == nil || g.worker == nil || g.worker.localQueues == nil || !forkspace.ValidObjectID(tip) {
		return errors.New("missing local worker checkout")
	}
	if err := g.retireServices(); err != nil {
		return err
	}
	if err := g.validateLocked(); err != nil {
		return err
	}
	e := g.draft.edits
	p, err := e.readPublication()
	base, target := e.Host, tip
	if replay.tip != "" {
		base.Head, target = replay.parent, replay.tip
	}
	if err == nil && p.Tip != target && p.Task == g.worker.task && p.Draft == g.draft.record.Name && !p.Authorized && p.Attempted == 0 && p.Phase == "prepared" {
		if err = e.retireInvitation(ctx, p); err != nil {
			return err
		}
		err = os.ErrNotExist
	}
	if errors.Is(err, os.ErrNotExist) {
		p, err = g.prepareLocal(ctx, tip, kind, replay)
	}
	if err != nil {
		return err
	}
	if p.Tip != target || p.Base != base || p.OriginalBase != e.Host.Head || p.Task != g.worker.task || p.Draft != g.draft.record.Name {
		return ErrHostFilesChanged
	}
	if p.Request == "" {
		return p.finish(ctx, e)
	}
	home, err := hostFilesHome(hostFilesProject(g.parent))
	if err != nil {
		return err
	}
	return withHostFilesLock(ctx, home, func() error {
		if setupWriters(g.parent) {
			return errors.New("finish other boxes and services before publishing startup files")
		}
		if err := p.authorize(ctx, e, home); err != nil {
			if !p.Authorized && (errors.Is(err, ErrLocalDeclined) || errors.Is(err, ErrHostFilesChanged)) {
				return errors.Join(err, e.removeInvitation(home, p))
			}
			return err
		}
		if err := p.finish(ctx, e); err != nil {
			return err
		}
		if err := os.Remove(localAnswerName(home, p.Request)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

// checkSizes looks at the Git LFS pointers of a saved update again. The project can have got a payload since, and
// git checkout would then delete it for a pointer with a wrong size.
func (p localPublication) checkSizes(ctx context.Context, e *sourceEdits) error {
	if p.sized || p.Base.Folder {
		return nil
	}
	if err := forkspace.CheckLFSSizes(ctx, e.roots[0].Name(), p.Tip); err != nil || p.Staging == nil {
		return err
	}
	return e.withheld.SaveStaged(ctx, e.roots[1].Name(), p.Staging.Before, p.Staging.After)
}

func (p localPublication) finish(ctx context.Context, e *sourceEdits) error {
	host := e.roots[0].Name()
	update := p.update()
	if p.Phase == "prepared" {
		if err := p.checked(ctx, e); err != nil {
			return err
		}
		if err := p.checkSizes(ctx, e); err != nil {
			return err
		}
		if err := p.verifyFiles(e, false); err != nil {
			return err
		}
		if err := p.checkSessionIndex(ctx, host); err != nil {
			return err
		}
		snap, err := captureSourceSnapshot(ctx, host, e.authority.profile, e.views...)
		if err != nil {
			return err
		}
		current, err := sourceRules(snap, e.private)
		if err != nil {
			return err
		}
		if p.Authorized && !p.sameInputs(current) {
			return ErrHostFilesChanged
		}
		budget := sourceFileBudget
		staging, err := p.Base.staged(ctx, host)
		if err != nil {
			return err
		}
		for _, item := range p.Paths {
			if staging[hostsurface.Key(item.Name)] != item.Owner {
				return fmt.Errorf("host staging changed at %q", item.Name)
			}
			src, ok := readWorkingSource(e.roots[1], item.Name, item.Review)
			if !ok || !src.matches(item.After.Sum, item.After.Mode) {
				return ErrHostFilesChanged
			}
			if p.Staging == nil {
				want, err := checkoutVersion(ctx, host, item.Object, item.gitName(), item.GitMode, &budget, item.Review)
				if err != nil || !item.After.matchesGit(want) {
					return errors.Join(err, fmt.Errorf("checkout conversion differs at %q", item.Name))
				}
			}
			if p.Authorized && p.Attempted > 0 && (current.allows(item.Name) || current.eligible(item.Name, true)) {
				continue
			}
			if item.Review && !p.Authorized || !current.eligible(item.Name, item.Review) || !e.authority.eligible(item.Name, item.Review) {
				return ErrHostFilesChanged
			}
		}
		for i, item := range p.Paths {
			if err := p.checkHelpers(e.roots[0], item); err != nil {
				return err
			}
			live, ok := e.readProject(item.Name, item.Review)
			if ok && live.matches(item.After.Sum, item.After.Mode) {
				continue
			}
			src, found := readWorkingSource(e.roots[1], item.Name, item.Review)
			if !ok || !found || !src.matches(item.After.Sum, item.After.Mode) || !live.matches(item.Before.Sum, item.Before.Mode) {
				return ErrHostFilesChanged
			}
			if i < p.Attempted {
				return ErrHostFilesChanged
			}
			if p.Parents != nil && src.exists {
				dir, err := p.Parents.walk(e.roots[0], filepath.Dir(item.Name), createParent)
				if err != nil {
					return err
				}
				dir.Close()
			}
			p.Attempted = i + 1
			if err := p.save(e); err != nil {
				return err
			}
			if err := e.transfer(ctx, 0, item.Name, src, live, p.Parents, func(ctx context.Context) bool {
				return p.checked(ctx, e) == nil && p.checkHelpers(e.roots[0], item) == nil
			}); err != nil {
				return err
			}
			if err := publishStep("local-file", nil, item.Name); err != nil {
				return err
			}
		}
		folders := map[string]bool{}
		for _, item := range p.Paths {
			if item.Git != nil {
				allowed := func(name string) bool { return e.authority.allows(name) && current.allows(name) }
				valid := func() bool { return p.checked(ctx, e) == nil }
				e.mirrorFolders(item.Name, folders, allowed, valid)
				e.mirrorSpelling(item.Name, allowed, valid)
			}
		}
		if err := p.verifyFiles(e, true); err != nil {
			return err
		}
		if p.Base.Folder {
			return p.finishFolder(ctx, e)
		}
		generation, err := forkspace.IndexGeneration(ctx, host)
		if err != nil {
			return err
		}
		staged, err := localStaged(ctx, host, p.Base.Head)
		if err != nil {
			return err
		}
		for _, item := range p.Paths {
			if staged[hostsurface.Key(item.Name)] != item.Owner {
				return fmt.Errorf("host staging changed at %q", item.Name)
			}
		}
		if err := p.checked(ctx, e); err != nil {
			return err
		}
		p.Index, p.Phase = generation, "moving"
		if err := p.save(e); err != nil {
			return err
		}
		if err := p.checked(ctx, e); err != nil {
			return err
		}
		if err := publishStep("local-branch", nil, ""); err != nil {
			return err
		}
		if err := p.verifyFiles(e, true); err != nil {
			return err
		}
		if version, err := forkspace.IndexGeneration(ctx, host); err != nil || version != p.Index {
			return errors.Join(ErrHostFilesChanged, err)
		}
		if err := p.checked(ctx, e); err != nil {
			return err
		}
		for _, item := range p.Paths {
			if err := p.checkHelpers(e.roots[0], item); err != nil {
				return err
			}
		}
		if p.Tip != p.Base.Head {
			old := p.Base.Head
			if p.Base.Unborn {
				old = strings.Repeat("0", len(old))
			}
			move := forkspace.GitRefCommand(ctx, host, "update-ref", "--no-deref", p.Base.Branch, p.Tip, old)
			if err := move.Run(); err != nil && !p.installed(ctx, host) {
				return errors.Join(errors.New("could not confirm worker commit, kept both checkouts"), err)
			}
		}
		if err := publishStep("local-index", nil, ""); err != nil {
			return err
		}
	}
	if p.Base.Folder && p.Phase == "installed" {
		return p.finishFolder(ctx, e)
	}
	if p.Phase != "moving" && p.Phase != "installed" {
		return errors.New("unknown local publication phase")
	}
	if err := forkspace.CheckGitPublication(host); err != nil {
		return err
	}
	if !p.installed(ctx, host) {
		return errors.New("cannot confirm the published worker tip, kept both checkouts")
	}
	if err := p.verifyFiles(e, true); err != nil {
		return err
	}
	if p.Authorized {
		snap, err := captureSourceSnapshot(ctx, host, e.authority.profile, e.views...)
		if err != nil {
			return err
		}
		current, err := sourceRules(snap, e.private)
		if err != nil || !p.sameInputs(current) {
			return errors.Join(err, ErrHostFilesChanged)
		}
		for _, item := range p.Paths {
			if err := p.checkHelpers(e.roots[0], item); err != nil {
				return err
			}
		}
	}
	// A verified decision commit may have the same tree as its parent.
	names := p.indexNames()
	if len(names) == 0 {
		p.Phase = "installed"
		return p.save(e)
	}
	applied, err := update.Applied(ctx, host, names)
	if err != nil {
		return err
	}
	if !applied {
		if p.Phase == "installed" {
			return errors.New("host staged another change after publication")
		}
		if err := update.Apply(ctx, host, p.Index, func() bool { return p.installed(ctx, host) }); err != nil {
			return err
		}
		if err := publishStep("local-installed", nil, ""); err != nil {
			return err
		}
	}
	if err := forkspace.CheckGitPublication(host); err != nil {
		return err
	}
	if !p.installed(ctx, host) {
		return ErrHostFilesChanged
	}
	p.Phase = "installed"
	return p.save(e)
}

func (g *GateCheckout) recoveryAmend(ctx context.Context, base, tip string) bool {
	var previous string
	for _, head := range []string{base, tip} {
		raw, err := forkspace.ObserveGit(ctx, g.dir, "log", "-1", "--no-show-signature", "--format=%T%x00%P%x00%(trailers:key=Coop-Task,valueonly,separator=%x00)", head)
		if err != nil {
			return false
		}
		key := strings.TrimSuffix(string(raw), "\n")
		fields := strings.Split(key, "\x00")
		if len(fields) != 3 || fields[2] != g.worker.task.ID || previous != "" && previous != key {
			return false
		}
		previous = key
	}
	return true
}

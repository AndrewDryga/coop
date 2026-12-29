package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// The parent holds both the lease and the assignment record. Only its
// randomly named checkout is mounted. Never locate a draft from its files.
type workerDraft struct {
	initial       commandTree
	edits         *sourceEdits
	covers        []string
	state         *os.Root
	lock          *os.File
	record        workerDraftRecord
	resumed       bool
	borrowed      bool
	policyAliases bool
	rewritten     string // see GateCheckout.RewrittenBase
}

type workerDraftRecord struct {
	HeldFile                  string                    `json:",omitempty"`
	EditorHold                string                    `json:",omitempty"`
	Retired                   bool                      `json:",omitempty"` // see GateCheckout.ChangeSharing
	Offers                    []SharedCommits           `json:",omitempty"` // see GateCheckout.OfferCommits
	DeclinedProposal          string                    `json:",omitempty"`
	Declined                  string                    `json:",omitempty"`
	Session                   *sessionBinding           `json:",omitempty"`
	EditsID                   string                    `json:",omitempty"`
	BuildOutput               []string                  `json:",omitempty"`
	Modules                   []forkspace.ModuleSetting `json:",omitempty"`
	Settings                  *gitSettingsStart         `json:",omitempty"`
	InitialIndex              string                    `json:",omitempty"`
	Completion                json.RawMessage           `json:",omitempty"`
	Held                      *sessionHeld              `json:",omitempty"`
	Unfinished                []UnfinishedTask          `json:",omitempty"` // of earlier updates
	ReplayParent              string                    `json:",omitempty"`
	Version                   int
	Owner                     [2]string
	Fork                      forkspace.Identity
	Task                      forkspace.ExecutionTaskRef
	Base, Name                string
	Root, Git                 [2]uint64
	Private, Withheld, Shares []string
}

const workerDraftLimit = 8 << 20
const workerDraftFile = "draft.json"
const workerRecordTemp = ".record-"

// firstRecord reports a record that no writer, publication or task has
// changed since the copy was made.
func (r workerDraftRecord) firstRecord() bool {
	return r.Owner == [2]string{} && r.EditsID == "" && r.EditorHold == "" && r.HeldFile == "" && r.Declined == "" && r.DeclinedProposal == "" && len(r.Completion) == 0 && r.ReplayParent == "" && len(r.Offers) == 0
}

func (r workerDraftRecord) editsName() string {
	if r.EditsID == "" {
		return r.Name + "-edits"
	}
	if !randid.IsHex(r.EditsID, 16) {
		return ""
	}
	return r.Name + "-edits-" + r.EditsID
}

func lockDraft(parent string, id forkspace.Identity, w workerAssignment) (*workerDraft, error) {
	var sub string
	if w.reviewKey != "" {
		sub = filepath.Join("local-reviews", w.reviewKey)
	} else if w.session != nil {
		sub = filepath.Join("local-sessions", w.session.Key)
	} else if w.localQueues != nil {
		sub = filepath.Join("local-workers", w.task.QueueID, w.task.TaskID)
	} else {
		sub = filepath.Join(forkspace.WorkerDraftKey(id), w.task.Assignment)
	}
	state, err := forkspace.OpenStateRoot(parent, sub, true)
	if err != nil {
		return nil, err
	}
	lock, err := state.Open(".")
	if err == nil {
		if w.session != nil && w.editorLease == nil {
			err = lockSession(lock)
		} else {
			err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		}
		if w.editorLease != nil {
			if !ownsEditorLease(lock, w.editorLease, err) {
				err = ErrHostFilesChanged
			} else {
				err = nil
			}
		}
	}
	if err != nil {
		if lock != nil {
			_ = lock.Close()
		}
		return nil, errors.Join(errors.New("worker draft is unavailable"), err, state.Close())
	}
	return &workerDraft{state: state, lock: lock, borrowed: w.editorLease != nil}, nil
}

func (d *workerDraft) close() error {
	if d == nil {
		return nil
	}
	if d.edits != nil {
		d.edits.close()
	}
	return errors.Join(d.lock.Close(), d.state.Close())
}

func (d *workerDraft) write() error {
	data, err := json.Marshal(d.record)
	if err != nil || len(data) > workerDraftLimit {
		return errors.Join(errors.New("worker draft record exceeds limit"), err)
	}
	f, name, err := forkspace.CreateTempIn(d.state, workerRecordTemp)
	if err != nil {
		return err
	}
	defer d.state.Remove(name)
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := d.state.Rename(name, workerDraftFile); err != nil {
		return err
	}
	return d.lock.Sync()
}

func draftIdentity(f *os.File) ([2]uint64, error) {
	info, err := f.Stat()
	if err != nil {
		return [2]uint64{}, err
	}
	id, ok := identityOf(info)
	if !ok || !info.IsDir() {
		return [2]uint64{}, errors.New("unrecognized worker draft directory")
	}
	return [2]uint64{id.dev, id.ino}, nil
}

// Git collapses wholly ignored trees into directory entries. Leave tracked
// descendants, explicitly shared inputs and arbitrary ignored files alone.
// Persist these omissions for live saves and resume, separately from mounts.
func editorBuildOutput(ctx context.Context, repo string) ([]string, error) {
	out, err := forkspace.ObserveGit(ctx, repo, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z", "--")
	if err != nil {
		return nil, err
	}
	shared := sharedIgnoredFiles(repo)
	var omit []string
	for item := range strings.SplitSeq(string(out), "\x00") {
		dir, ok := strings.CutSuffix(item, "/")
		if !ok || !filepath.IsLocal(dir) {
			continue
		}
		switch filepath.Base(dir) {
		case "target", "build", "_build", "dist", "coverage", ".next":
			if !slices.ContainsFunc(shared, func(name string) bool { return strings.HasPrefix(name, item) }) {
				omit = append(omit, dir)
			}
		}
	}
	return omit, nil
}

func (d *workerDraft) open(ctx context.Context, parent string, id forkspace.Identity, worker workerRequest, head string, private []string, withheld *[]string, shares *checkShares, populate func(string, []string, func(*filesystemSnapshot) error) error) (_ *GateCheckout, err error) {
	data, err := forkspace.ReadRecordIn(d.state, workerDraftFile, "worker draft", workerDraftLimit)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var freshStage, preparing string
	d.resumed = err == nil
	if worker.expected != "" && !d.resumed {
		return nil, errors.New("worker publication is missing its checkout")
	}
	if d.resumed {
		if err = json.Unmarshal(data, &d.record); err != nil {
			return nil, err
		}
		r := d.record
		if !worker.session.matches(r.Session) || worker.session != nil && (!worker.session.validRevision(r.InitialIndex) || worker.expected == "") {
			return nil, errors.New("session binding changed")
		}
		if worker.expected != "" && (r.Name != worker.expected || r.Base != head) || r.Version != 1 || r.Fork != id || r.Task != worker.task || !worker.session.validRevision(r.Base) || !slices.Equal(r.Private, private) ||
			!validCheckoutName(r.Name) {
			return nil, errors.New("the fork, assignment or private folders changed, keeping the previous worker draft")
		}
		if worker.session != nil {
			// A stop right after the first record leaves the marker. From
			// here on the copy is in use, so it must never look abandoned.
			if err = d.state.Remove(preparingMarker(r.Name, r.Root)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		*withheld, shares.paths = r.Withheld, r.Shares
	} else {
		// The deferred cleanup must observe the named return error.
		var name string
		name, err = forkspace.MkdirTempIn(d.state, "checkout-")
		if err != nil {
			return nil, err
		}
		d.record = workerDraftRecord{Version: 1, Session: worker.session, Fork: id, Task: worker.task, Base: head, Private: private, Name: name}
		defer func() {
			if err != nil {
				if _, e := d.state.Lstat(workerDraftFile); errors.Is(e, os.ErrNotExist) {
					err = errors.Join(err, d.state.RemoveAll(name))
					if preparing != "" {
						_ = d.state.Remove(preparing)
					}
					if freshStage != "" {
						err = errors.Join(err, d.state.RemoveAll(freshStage))
					}
				} else if e != nil {
					err = errors.Join(err, e)
				}
			}
		}()
	}
	base, err := filepath.EvalSymlinks(d.state.Name())
	if err != nil || !gateDirectoryMatches(base, d.lock) {
		return nil, errors.Join(errors.New("worker state folder changed"), err)
	}
	dir := filepath.Join(base, d.record.Name)
	if d.borrowed {
		if !d.resumed || d.record.Owner == [2]string{} || worker.session == nil || !editorKind(worker.session.Kind) {
			return nil, ErrHostFilesChanged
		}
		if _, err := d.startWriter(ctx, worker.rt); err != nil {
			return nil, err
		}
	} else if err := d.recoverWriters(ctx, worker.rt, dir); err != nil {
		return nil, err
	}
	g := &GateCheckout{dir: dir, parent: parent, worker: &worker.workerAssignment}
	defer func() {
		if err == nil {
			return
		}
		if g.git != nil {
			_ = g.git.Close()
		}
		if g.root != nil {
			_ = g.root.Close()
		}
	}()
	g.root, err = safefile.OpenDir(d.lock, d.record.Name)
	if err != nil {
		return nil, err
	}
	rootID, err := draftIdentity(g.root)
	if err != nil || !gateDirectoryMatches(dir, g.root) || d.resumed && d.record.Root != rootID {
		return nil, errors.Join(errors.New("worker draft was replaced"), err)
	}
	var copied *filesystemSnapshot
	if !d.resumed {
		if worker.session != nil && editorKind(worker.session.Kind) && !g.FolderSession() {
			d.record.BuildOutput, err = editorBuildOutput(ctx, parent)
			if err != nil {
				return nil, err
			}
		}
		if worker.session != nil {
			// Only this pre-writer window is safe to collect after a crash.
			// Missing draft.json alone could also mean interrupted retirement.
			preparing = preparingMarker(d.record.Name, rootID)
			if err := d.state.Mkdir(preparing, 0700); err != nil {
				return nil, err
			}
		}
		// The host inventory taken to establish the common ancestor can
		// also revalidate the copy. No draft is published until both pass.
		verify := (*filesystemSnapshot).revalidateFull
		if worker.localQueues != nil && worker.session != nil && parent == shares.source {
			verify = func(s *filesystemSnapshot) error { copied = s; return nil }
		}
		if err := populate(dir, d.record.BuildOutput, verify); err != nil {
			return nil, err
		}
	}
	var gitID [2]uint64
	if !g.FolderSession() {
		g.git, err = safefile.OpenDir(g.root, ".git")
		if err != nil {
			return nil, err
		}
		gitID, err = draftIdentity(g.git)
		if err != nil || d.resumed && d.record.Git != gitID {
			return nil, errors.Join(errors.New("worker Git store was replaced"), err)
		}
	}
	if err := g.Validate(); err != nil {
		return nil, err
	}
	if worker.localQueues != nil {
		stage := d.record.editsName()
		if stage == "" {
			return nil, ErrHostFilesChanged
		}
		if !d.resumed {
			// Create empty session mount points before the stage dates the copy.
			// A later directory change can be the only trace of a deleted sibling.
			// The normal mount pass still reviews the policy before launch.
			if worker.session != nil && len(private) > 0 {
				hidden := NewShadowDecider(dir)
				for _, folder := range private {
					if err := preparePrivateFolder(dir, folder, hidden); err != nil {
						return nil, err
					}
				}
			}
			if err := d.state.Mkdir(stage, 0700); err != nil {
				return nil, err
			}
			freshStage = stage
		}
		d.edits, err = openSourceBaseline(ctx, parent, dir, filepath.Join(base, stage), worker.views(), slices.Concat(private, d.record.BuildOutput), d.resumed, nil, g.FolderSession(), nil, copied)
		if err != nil {
			return nil, err
		}
	}
	if base := worker.editorBase; base != nil {
		host := d.edits.Host
		host.Head = base.Head // A concurrent commit is handled separately below.
		if host != *base {
			return nil, ErrHostFilesChanged
		}
	}
	if worker.session == nil && d.edits != nil && (d.edits.Host.Branch == "HEAD" || d.edits.Host.Unborn) {
		return nil, errors.New("local task workers need a checked out branch")
	}
	if d.borrowed {
		if err := unix.Flock(int(d.edits.stage.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
			return nil, err
		}
		latest, err := forkspace.ReadRecordIn(d.state, workerDraftFile, "editor draft", workerDraftLimit)
		if err != nil || !bytes.Equal(latest, data) {
			return nil, errors.Join(ErrHostFilesChanged, err)
		}
	}
	// A declined replay still owns its original private history. The
	// same receipted host parent may carry the worker's correction. On
	// any other commit the draft follows like every parked one. One that a
	// stopped run left between two commits finishes that move first, also
	// when the project is back at the commit it came from.
	between := d.edits != nil && (d.edits.Incoming != nil || d.edits.Host.Head != d.record.Base)
	if d.resumed && worker.session == nil && (d.record.Base != head || between) && d.record.ReplayParent != head && len(d.record.Completion) == 0 {
		// Import the exact new objects. Fork workers integrate them in
		// their own branch. Local workers follow disjoint owner commits.
		ws := parent
		if worker.localQueues == nil {
			ws = forkspace.Workspace(parent, id.Name)
		}
		if tip, err := forkspace.GitOutErr(ws, "rev-parse", "--verify", "HEAD^{commit}"); err != nil || tip != head {
			return nil, errors.Join(errors.New("fork changed during worker resume"), err)
		}
		if err := forkspace.GitFetchPinnedContext(ctx, ws, dir, head); err != nil {
			return nil, err
		}
		sources := []forkspace.LFSSource{forkspace.ProjectLFS(parent, head)}
		if ws != parent {
			sources = []forkspace.LFSSource{forkspace.OwnLFS(ws), forkspace.ProjectLFS(parent)}
		}
		if err := forkspace.CopyRebaseTargetLFS(ctx, dir, head, sources...); err != nil {
			return nil, err
		}
		if d.edits != nil {
			before := d.edits.Host.Head
			if err := d.edits.advanceLocal(ctx, head); err != nil {
				// It may have finished an earlier advance first.
				if at := d.edits.Host.Head; d.edits.Incoming == nil && at != d.record.Base {
					d.record.Base = at
					err = errors.Join(err, d.write())
				}
				return nil, parkedWork(ctx, dir, d.record.Base, err)
			}
			if rewritten(ctx, dir, before, head) {
				d.rewritten = before
			}
		}
		d.record.Base, d.record.ReplayParent = head, ""
		if err := d.write(); err != nil {
			return nil, err
		}
	}
	// A session that was interrupted while following the project finishes that first.
	if e := d.edits; e != nil && (e.Follow == nil || worker.session == nil) && (e.Incoming != nil || e.Host.Head != d.record.Base) {
		if !d.resumed && e.Incoming == nil && worker.editorBase != nil {
			return nil, forkspace.CheckoutMoved{Head: e.Host.Head}
		}
		return nil, errors.New("host changed during a parked task update, preserving both checkouts")
	}
	if !d.resumed {
		if worker.session != nil && !g.FolderSession() {
			d.record.Modules = shares.settings
			if err := d.seedSessionSettings(ctx, parent, dir); err != nil {
				return nil, err
			}
			d.record.InitialIndex, err = forkspace.PrivateIndexTree(ctx, dir)
			if err != nil {
				return nil, err
			}
		}
		d.record.Root, d.record.Git = rootID, gitID
		d.record.Withheld, d.record.Shares = *withheld, shares.paths
		if err := d.write(); err != nil {
			return nil, err
		}
		// The record comes first. A stop between the two leaves a complete
		// copy that is still marked as never used, not one with neither.
		if err := publishStep("session-record", nil, d.record.Name); err != nil {
			return nil, err
		}
		if preparing != "" {
			if err := d.state.Remove(preparing); err != nil {
				return nil, err
			}
		}
	}
	if d.edits != nil {
		d.edits.bases.initialIndex = d.record.InitialIndex
	}
	g.draft = d
	return g, nil
}

// ParkWorker retires writers, leaving the original assignment record and
// all private Git state available to the same assignment on its next run.
func (g *GateCheckout) ParkWorker() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.parkLocked()
}

func (g *GateCheckout) parkLocked() error {
	if g.draft == nil || g.root == nil {
		return errors.New("not an active worker draft")
	}
	err := g.retireServices()
	err = errors.Join(err, g.validateLocked())
	if g.git != nil {
		err = errors.Join(err, g.git.Close())
	}
	err = errors.Join(err, g.root.Close(), g.draft.close())
	g.root, g.git, g.draft = nil, nil, nil
	return err
}

// A fresh read-only mount looks like a replacement to Git, which then
// tries to unlink an unchanged policy during rebase --abort. Reuse the
// same private inode for exactly the same bytes, path and Git mode.
func (d *workerDraft) pinPolicies(mounts []Mount) error {
	d.covers = nil
	base, err := filepath.EvalSymlinks(d.state.Name())
	if err != nil || !gateDirectoryMatches(base, d.lock) {
		return ErrHostFilesChanged
	}
	for i, m := range mounts {
		if m.Kind != Policy {
			continue
		}
		data, err := os.ReadFile(m.Source)
		if err != nil {
			return err
		}
		info, err := os.Stat(m.Source)
		if err != nil {
			return err
		}
		mode := os.FileMode(0600) | info.Mode()&0100
		digest := sha256.Sum256(append([]byte(m.Target+"\x00"), data...))
		name := fmt.Sprintf("%o-%x", mode, digest)
		dir := d.record.Name + "-policies"
		legacy := filepath.Join(dir, name)
		// Git may have indexed another spelling. All aliases must keep the
		// same inode, including an existing pin made before the upgrade.
		prior, err := d.state.Lstat(dir)
		if err == nil {
			if !prior.IsDir() {
				return errors.New("worker policy folder was replaced")
			}
			_, err = d.state.Lstat(legacy)
		}
		missing := errors.Is(err, os.ErrNotExist)
		if err != nil && !missing {
			return err
		}
		var store *os.Root
		if len(m.Spellings) > 0 {
			d.policyAliases = true
		}
		if missing && len(m.Spellings) > 0 {
			store, err = forkspace.OpenWorkerPolicies(d.state, d.record.Name)
			if err != nil {
				return err
			}
			name = fmt.Sprintf("%o-%s", mode, base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:]))
		} else {
			if prior == nil {
				if err := d.state.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
					return err
				}
			}
			info, err := d.state.Lstat(dir)
			if err != nil || !info.IsDir() {
				return errors.Join(errors.New("worker policy folder was replaced"), err)
			}
			legacyStore, err := d.state.OpenRoot(dir)
			if err != nil {
				return err
			}
			if actual, err := legacyStore.Stat("."); err != nil || !os.SameFile(info, actual) {
				legacyStore.Close()
				return ErrHostFilesChanged
			}
			store = legacyStore
		}
		source, err := pinWorkerPolicy(store, name, data, mode)
		if err = errors.Join(err, store.Close()); err != nil {
			return err
		}
		mounts[i].Source = source
		d.covers = append(d.covers, source)
	}
	return nil
}

func pinWorkerPolicy(root *os.Root, name string, data []byte, mode os.FileMode) (string, error) {
	previous, err := forkspace.ReadRecordIn(root, name, "worker policy", coopIgnoreSnapshotLimit)
	if errors.Is(err, os.ErrNotExist) {
		if err := publishWorkerPolicy(root, name, data, mode); err != nil {
			return "", err
		}
		previous, err = forkspace.ReadRecordIn(root, name, "worker policy", coopIgnoreSnapshotLimit)
	}
	if err != nil || !bytes.Equal(previous, data) {
		return "", errors.Join(errors.New("worker policy copy changed"), err)
	}
	stored, err := root.Lstat(name)
	if err != nil || !stored.Mode().IsRegular() || stored.Mode().Perm() != mode {
		return "", errors.Join(errors.New("worker policy mode changed"), err)
	}
	dir, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	actual, err := os.Lstat(path)
	if err != nil || !os.SameFile(stored, actual) {
		return "", ErrHostFilesChanged
	}
	return path, nil
}

func publishWorkerPolicy(root *os.Root, name string, data []byte, mode os.FileMode) error {
	f, tmp, err := forkspace.CreateTempIn(root, ".policy-")
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(data)
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	// A hard link followed by an unlink can leave a second name after a
	// crash, or make a simultaneous editor reject this single-link pin.
	parent, err := root.Open(".")
	if err != nil {
		return err
	}
	defer parent.Close()
	fd := int(parent.Fd())
	if err = safefile.RenameNew(fd, tmp, fd, name); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err = parent.Sync(); err != nil {
		return err
	}
	return nil
}

// Persist the daemon before a foreground process or service can mount the
// checkout. Only a successful retirement clears this crash marker.
func (d *workerDraft) startWriter(ctx context.Context, rt runtime.Runtime) (runtime.Runtime, error) {
	bound, owner, err := workerRuntime(ctx, rt)
	if err != nil {
		return runtime.Runtime{}, err
	}
	if d.record.Owner != [2]string{} {
		if owner != d.record.Owner {
			return runtime.Runtime{}, errors.New("worker runtime changed while services were running")
		}
		return bound, nil
	}
	return bound, d.setOwner(owner)
}

func workerRuntime(ctx context.Context, rt runtime.Runtime) (runtime.Runtime, [2]string, error) {
	rt, err := rt.FreezeCompose(ctx)
	if err != nil {
		return rt, [2]string{}, err
	}
	endpoint, id := rt.ComposeBinding()
	if id == "" {
		return rt, [2]string{}, errors.New("could not identify the worker runtime")
	}
	return rt, [2]string{endpoint, id}, nil
}

func (d *workerDraft) retire() error {
	if d.borrowed {
		return nil
	}
	if d.record.Owner == [2]string{} {
		return nil
	}
	if d.record.Session != nil && d.record.Held == nil {
		// Its commits wait until a publication ends. A stop before that must
		// not make the checkout look published, see savedWork.
		d.record.Held = &sessionHeld{}
	}
	return d.setOwner([2]string{})
}

func (d *workerDraft) setOwner(owner [2]string) error {
	previous := d.record.Owner
	d.record.Owner = owner
	if err := d.write(); err != nil {
		d.record.Owner = previous
		return err
	}
	return nil
}

// The host lease dies with the controller, a container might not. Before
// exposing a recovered checkout even to validation or cleanup, require the
// same daemon and confirm it has no remaining writable consumer.
func (d *workerDraft) recoverWriters(ctx context.Context, rt runtime.Runtime, dir string) error {
	if d.record.Owner == [2]string{} {
		return nil
	}
	bound, owner, err := workerRuntime(ctx, rt)
	if err != nil || owner != d.record.Owner {
		return errors.Join(errors.New("resume this assignment with the runtime that last used its private checkout"), err)
	}
	binds, err := bound.BindMountsByLabels(ctx, nil, true, true)
	if err != nil {
		return err
	}
	for _, bind := range binds {
		if pathContains(dir, bind.Source) || pathContains(bind.Source, dir) {
			return fmt.Errorf("container %s still holds the worker draft at %s", bind.Container, dir)
		}
	}
	return d.retire()
}

// ArchiveWorker retires just the active pointer. An accepted change can
// still leave private branches, ignored files or a stash. Keep these until
// explicit fork removal. The caller holds the publication controller.
func ArchiveWorker(parent string, id forkspace.Identity, assignment, name string) error {
	if !forkspace.ValidGeneration(id.Generation) || !randid.IsHex(assignment, 32) ||
		!validCheckoutName(name) {
		return errors.New("invalid completed worker identity")
	}
	state, err := forkspace.OpenStateRoot(parent, filepath.Join(forkspace.WorkerDraftKey(id), assignment), false)
	if err != nil {
		return err
	}
	defer state.Close()
	archived := name + ".json"
	data, err := forkspace.ReadRecordIn(state, workerDraftFile, "worker draft", workerDraftLimit)
	replayed := errors.Is(err, os.ErrNotExist)
	if replayed {
		data, err = forkspace.ReadRecordIn(state, archived, "completed worker", workerDraftLimit)
	}
	if err != nil {
		return err
	}
	var r workerDraftRecord
	if err := json.Unmarshal(data, &r); err != nil || r.Version != 1 || r.Fork != id || r.Task.Assignment != assignment || r.Name != name || r.Owner != [2]string{} {
		return errors.Join(errors.New("completed worker draft changed"), err)
	}
	if !replayed {
		if err := state.Rename(workerDraftFile, archived); err != nil {
			return err
		}
	}
	dir, err := state.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// LocalCompletion returns the host-only checkpoint for a paused handoff.
// No pending assignment may run a box until this checkpoint is settled.
func (g *GateCheckout) LocalCompletion() (data []byte, base, parent string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.edits == nil {
		return nil, "", "", errors.New("no local assignment")
	}
	return slices.Clone(g.draft.record.Completion), g.draft.record.Base, g.draft.record.ReplayParent, nil
}

func (g *GateCheckout) SaveLocalCompletion(data []byte, parent string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.edits == nil || len(data) > 0 && !json.Valid(data) {
		return errors.New("invalid local completion")
	}
	if err := g.validateLocked(); err != nil {
		return err
	}
	if !forkspace.ValidObjectID(parent) {
		return errors.New("invalid task publication parent")
	}
	if parent != g.draft.record.Base {
		g.draft.record.ReplayParent = parent
	}
	g.draft.record.Completion = slices.Clone(data)
	return g.draft.write()
}

// ArchiveLocalWorker retires the assignment only after the receipt. Keep
// the private Git store for recovery of stashes and other unsubmitted work.
func (g *GateCheckout) ArchiveLocalWorker() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.edits == nil || g.draft.record.Owner != [2]string{} {
		return errors.New("local worker has not stopped")
	}
	if err := g.validateLocked(); err != nil {
		return err
	}
	return g.draft.archive()
}

func (d *workerDraft) archive() error {
	if err := d.state.Rename(workerDraftFile, d.record.Name+".json"); err != nil {
		return err
	}
	return d.lock.Sync()
}

// RetireLandedUpdate archives an assignment whose commit is in the project at head, below commits made
// since. Its journal can no longer finish, because it expects the project at its own commit. The
// caller starts the task again at head, where its agent finds that commit.
func (g *GateCheckout) RetireLandedUpdate(ctx context.Context, head string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.draft
	if d == nil || d.edits == nil || d.record.Owner != [2]string{} {
		return false, errors.New("missing stopped local assignment")
	}
	if err := g.validateLocked(); err != nil {
		return false, err
	}
	p, err := d.edits.readPublication()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if p.Task != g.worker.task || p.Draft != d.record.Name || p.Tip == p.Base.Head || p.Tip == head {
		return false, nil
	}
	if _, err := forkspace.ObserveGit(ctx, g.parent, "merge-base", "--is-ancestor", p.Tip, head); err != nil {
		return false, ctx.Err()
	}
	// A stop between the branch and the index leaves the task's files out of the index. Only the
	// person can say what they staged since.
	if p.Phase == "moving" && len(p.Paths) != 0 {
		if applied, err := p.update().Applied(ctx, g.parent, p.names()); err != nil || !applied {
			return false, err
		}
	} else if p.Phase != "moving" && p.Phase != "installed" {
		return false, nil
	}
	return true, d.archive()
}

// ForgetLocalCompletion drops only an unstarted request. An unreadable
// journal may describe a partial install and must survive error handling.
func (g *GateCheckout) ForgetLocalCompletion(ctx context.Context, cancelInvitation bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.draft
	if d == nil || d.edits == nil || d.record.Owner != [2]string{} {
		return errors.New("missing stopped local assignment")
	}
	if err := g.validateLocked(); err != nil {
		return err
	}
	p, err := d.edits.readPublication()
	if err == nil {
		if !cancelInvitation || p.Authorized || p.Phase != "prepared" || p.Attempted != 0 {
			return nil
		}
		if p.Task != g.worker.task || p.Draft != d.record.Name {
			return ErrHostFilesChanged
		}
		if err := d.edits.retireInvitation(ctx, p); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.record.Completion = nil
	return d.write()
}

// LocalReviewDeclined reports whether a person said no to the update that
// waits for them. That answer stands also when the update is given up.
func (g *GateCheckout) LocalReviewDeclined() (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.edits == nil {
		return false, errors.New("missing stopped local assignment")
	}
	p, err := g.draft.edits.readPublication()
	if errors.Is(err, os.ErrNotExist) || err == nil && p.Request == "" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	home, err := hostFilesHome(hostFilesProject(g.parent))
	if err != nil {
		return false, err
	}
	d, err := readLocalDecision(home, p.Request)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && d.Answer == "no", err
}

// RecoverLocalCompletion runs under the task's crash lock. Only a receipt
// for that exact assignment permits retiring its active draft pointer.
func RecoverLocalCompletion(repo string, ref forkspace.ExecutionTaskRef, received bool, matches func([]byte) bool) (bool, error) {
	if !randid.IsHex(ref.QueueID, 32) || !randid.IsHex(ref.TaskID, 32) {
		return false, errors.New("invalid local task identity")
	}
	state, err := forkspace.OpenStateRoot(repo, filepath.Join("local-workers", ref.QueueID, ref.TaskID), false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer state.Close()
	dir, err := state.Open(".")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false, err
	}
	data, err := forkspace.ReadRecordIn(state, workerDraftFile, "worker draft", workerDraftLimit)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var r workerDraftRecord
	if err := json.Unmarshal(data, &r); err != nil || r.Version != 1 || r.Task != ref ||
		!validCheckoutName(r.Name) {
		return false, errors.Join(errors.New("local worker identity changed"), err)
	}
	if len(r.Completion) == 0 {
		return false, nil
	}
	if r.Owner != [2]string{} || !matches(r.Completion) {
		return false, errors.New("local worker completion changed")
	}
	if received {
		if err := state.Rename(workerDraftFile, r.Name+".json"); err != nil {
			return false, err
		}
		return true, dir.Sync()
	}
	return true, nil
}

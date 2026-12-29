package box

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"github.com/AndrewDryga/coop/internal/ui"
)

// ErrUnfinishedDraft is a parked checkout whose agent stopped in the middle of a Git operation. It
// cannot follow the project until its agent has finished that or given it up.
var ErrUnfinishedDraft = errors.New("its Git work is unfinished")

// ErrOwnCommits is a parked checkout whose own commits do not start from the task's base, so undoing
// them could also undo the project's.
// Overlapping paths are not this: undoing the commits does not help there.
var ErrOwnCommits = errors.New("its own commits cannot be moved onto the new commit")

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
// next run can bring the checkout to the project's new commit. The box wrote that checkout's Git
// settings, so the command turns off what they could run. A soft reset reads no file through a
// filter, the one kind of program the flags cannot turn off. It is empty for a path that cannot be
// shown as one line of shell, or a Base that is no commit ID.
func (e *ParkedWork) Uncommit() string {
	if !shellPlain(e.Dir) || !forkspace.ValidObjectID(e.Base) {
		return ""
	}
	return ui.ShellLine(forkspace.PersonGitArgs(e.Dir, "reset", "--soft", e.Base))
}

// ReplayedCommit is the task's own private commit that was put back as staged changes on a new
// project commit, or empty; moved says this open did it. Nothing built from that commit may reach
// the project until the agent has checked and committed it again. It stays recorded until the draft
// is retired: a run can stop between the move and the agent's new commit.
func (g *GateCheckout) ReplayedCommit() (own string, moved bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.edits == nil {
		return "", false
	}
	return g.draft.edits.Replayed, g.draft.edits.replayedNow
}

// RewrittenBase is the project commit that the checkout moved away from when this open found the
// project on a commit that does not build on it and holds other files, or empty.
func (g *GateCheckout) RewrittenBase() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil {
		return ""
	}
	return g.draft.rewritten
}

// rewritten reports that to does not descend from from and has another tree. A new signature or
// message replaces the commit too, but gives the task nothing to know about.
func rewritten(ctx context.Context, repo, from, to string) bool {
	if _, err := forkspace.ObserveGit(ctx, repo, "merge-base", "--is-ancestor", from, to); err == nil {
		return false
	}
	_, err := forkspace.ObserveGit(ctx, repo, "diff-tree", "--quiet", from, to, "--")
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1
}

// A parked assignment can follow a dependency without resetting its worktree.
// Record the exact incoming files before touching the private checkout. On
// restart each path must still be at one of the two recorded versions.
//
// A draft with its own commits follows too. Its branch goes back to its old base, so what it committed is
// staged on tip, its files keep any later change, and Replayed names the undone commit.
//
// tip need not descend from that base: an amend, a rebase or a re-sign replaces the commit the draft
// started from. What the draft takes is the difference between the two trees either way.
func (e *sourceEdits) advanceLocal(ctx context.Context, tip string) error {
	host, work := e.roots[0].Name(), e.roots[1].Name()
	if _, err := e.readPublication(); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(err, errors.New("finish the earlier task publication before advancing its draft"))
	}
	if e.Host.Head == tip && e.Incoming == nil {
		return nil // common.json was saved just before the draft record
	}
	before := e.Host.Head // later than the draft record when an earlier advance ended just before it
	// A run stopped during an earlier advance, and the project has moved again since.
	stale := e.Incoming != nil && e.Incoming.Tip != tip
	reached := before
	if stale {
		reached = e.Incoming.Tip
	}
	// An agent that died in the middle of a merge left the draft unable to follow. Nothing on the
	// host changed, so this is the draft's own state, never ErrHostFilesChanged.
	if err := forkspace.CheckGitPublication(work); err != nil {
		return fmt.Errorf("%w: %w", ErrUnfinishedDraft, err)
	}
	// Conflicted entries outlive the operation: a stash can leave them, or a merge given up with --quit.
	if left, err := forkspace.ObserveGit(ctx, work, "ls-files", "--unmerged", "-z", "--"); err != nil {
		return err
	} else if len(left) != 0 {
		return fmt.Errorf("%w: its Git index has unresolved conflicts", ErrUnfinishedDraft)
	}
	if stale {
		if err := e.applyIncoming(ctx, before, nil, nil); err != nil {
			return err
		}
		before = reached
	}
	// Git may have removed a commit that the project's branch no longer reaches.
	if _, err := forkspace.ObserveGit(ctx, host, "cat-file", "-e", before+"^{commit}"); err != nil {
		if err := forkspace.ImportIsolatedObjects(ctx, work, host, before); err != nil {
			return err
		}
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
		p, err := e.incomingPaths(ctx, tip)
		if err != nil {
			return err
		}
		// Name the commit, undo it, then record the update. A controller that dies in between
		// leaves an uncommitted draft on its old base that still counts as moved.
		if p.Own != "" {
			e.Replayed = p.Own
			if err := e.save(); err != nil {
				return err
			}
			if err := forkspace.GitRefCommand(ctx, work, "update-ref", "--no-deref", p.Base.Branch, before, p.Own).Run(); err != nil {
				return err
			}
			e.replayedNow = true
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
		for _, item := range p.Paths {
			if item.Marked && !slices.Contains(e.Marked, item.Name) {
				e.Marked = append(e.Marked, item.Name)
			}
			if item.Preceded {
				e.Outside[item.Name] = true
			}
		}
		e.Incoming = &p
		if err := e.save(); err != nil {
			return err
		}
	}
	return e.applyIncoming(ctx, before, staged, valid)
}

// applyIncoming brings the private checkout to the recorded update, from wherever an earlier run
// left it. A nil valid says the project has moved past that update. A project file that no longer
// holds the recorded version, for that reason or because the person edits it, is not read: the
// draft gets the commit's own version from Git's objects, and live saves bring the edit.
func (e *sourceEdits) applyIncoming(ctx context.Context, before string, staged map[string]bool, valid func(context.Context) bool) error {
	host, work := e.roots[0].Name(), e.roots[1].Name()
	p, past := e.Incoming, valid == nil
	if past {
		valid = func(context.Context) bool { return forkspace.CheckGitPublication(work) == nil }
	}
	if p.Base.Head != before || p.Base.Branch != e.Host.Branch {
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
		if !ok {
			return ErrHostFilesChanged
		}
		if dst.matches(item.After.Sum, item.After.Mode) {
			continue
		}
		if installed || !dst.matches(item.Before.Sum, item.Before.Mode) {
			return fmt.Errorf("preserved pending work at %q", item.Name)
		}
		var err error
		if item.Project == nil && !past && found && src.matches(item.After.Sum, item.After.Mode) {
			err = e.transfer(ctx, 1, item.Name, src, dst, nil, valid)
		} else {
			err = e.installIncoming(ctx, p.Tip, item, dst)
		}
		if err != nil {
			return err
		}
	}
	folders := map[string]bool{}
	for _, item := range p.Paths {
		if item.Git != nil {
			e.respellAll(item.Name, folders, e.authority.allows, func() bool { return valid(ctx) })
		}
	}
	if !valid(ctx) {
		return ErrHostFilesChanged
	}
	if !installed {
		move := forkspace.GitRefCommand(ctx, work, "update-ref", "--no-deref", p.Base.Branch, p.Tip, before)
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
	var err error
	for i, root := range e.roots {
		if i == 0 && past || i == 1 && e.Git[i] == "" {
			continue
		}
		e.Git[i], e.Index[i], err = forkspace.ObserveSourceIndex(ctx, root.Name())
		if err != nil {
			return err
		}
	}
	if !past {
		now, err := localStaged(ctx, host, p.Tip)
		if err != nil || !maps.Equal(now, staged) {
			return errors.Join(err, ErrHostFilesChanged)
		}
	}
	if !check() {
		return ErrHostFilesChanged
	}
	for _, item := range p.Paths {
		shared := e.Common[item.Name]
		e.Original[item.Name], e.Common[item.Name] = item.project(), item.project()
		if item.Open && item.Project != nil {
			// The draft's file can still hold an edit the person has yet to commit.
			if item.After == item.Before && item.After == shared {
				e.Common[item.Name] = shared
			}
			continue
		}
		// The draft has nothing from the project beyond its new commit.
		delete(e.Outside, item.Name)
		delete(e.Outside, hostsurface.Key(item.Name))
	}
	maps.Copy(e.Outside, staged)
	e.Host.Head, e.Incoming = p.Tip, nil
	return e.save()
}

// gitFile is one file as Git stores it. The zero value is no file.
type gitFile struct{ Mode, ID string }

func (f gitFile) row(name string, width int) string {
	if f.ID == "" {
		return "0 " + strings.Repeat("0", width) + "\t" + name + "\x00"
	}
	return f.Mode + " " + f.ID + "\t" + name + "\x00"
}

// incomingPaths plans how the parked draft takes every file the project changed between its old
// commit and tip. A file only the project changed is brought over. One that the task changed too is
// merged, and where both changed the same lines it gets conflict markers for the task's agent. An edit
// in the project that nobody has committed is no part of this.
func (e *sourceEdits) incomingPaths(ctx context.Context, tip string) (localPublication, error) {
	host, work := e.roots[0].Name(), e.roots[1].Name()
	var own string
	base, err := observeLocalBase(ctx, work)
	if err == nil && base.Branch != e.Host.Branch {
		err = errors.New("the private checkout is on another branch")
	}
	if err != nil {
		return localPublication{}, err
	}
	if base.Head != e.Host.Head {
		own, base.Head = base.Head, e.Host.Head
		if _, err := forkspace.ObserveGit(ctx, work, "merge-base", "--is-ancestor", base.Head, own); err != nil {
			return localPublication{}, fmt.Errorf("%w: they do not descend from the commit the task started from", ErrOwnCommits)
		}
	}
	p := localPublication{Base: base, Tip: tip, Own: own}
	p.Index, err = forkspace.IndexGeneration(ctx, work)
	if err != nil {
		return p, err
	}
	private, err := localStaged(ctx, work, base.Head)
	if err != nil {
		return p, err
	}
	// The draft's index as a tree, and what it stages. Only a path that both sides changed needs them.
	var index string
	var drafted map[string]gitFile
	var gone, rows strings.Builder // Git adds no file where the index still has a folder
	removed := map[string]bool{}
	hidden := shadowpath.NewDecider(host)
	budget := sourceFileBudget
	changes, clash, err := e.treeChanges(ctx, host, base.Head, tip)
	if err != nil {
		return p, err
	}
	if clash != "" {
		return p, twoSpellings(clash)
	}
	take := func(change treeChange) error {
		name, key := change.Name, hostsurface.Key(change.now())
		for _, at := range change.Git {
			if !e.authority.allows(at) || hasNestedStore(e.roots[0], at) || hasNestedStore(e.roots[1], at) {
				return fmt.Errorf("cannot advance the parked task over %q", at)
			}
			if skip, err := hidden(at); skip || err != nil {
				return errors.Join(fmt.Errorf("cannot advance the parked task over %q", at), err)
			}
		}
		before, after := change.Old, change.New
		old, err := checkoutVersion(ctx, work, before.ID, change.was(), cmp.Or(before.Mode, "000000"), &budget, false)
		if err != nil {
			return err
		}
		next, err := checkoutVersion(ctx, host, after.ID, change.now(), cmp.Or(after.Mode, "000000"), &budget, false)
		if err != nil {
			return err
		}
		src, found := readWorkingSource(e.roots[0], name, false)
		dst, ok := readWorkingSource(e.roots[1], name, false)
		if !ok || !found {
			return fmt.Errorf("preserving changes at %q while resuming the parked task", name)
		}
		open := !workingVersion(src).matchesGit(next)
		if src.exists && next.Sum != "" && src.mode&0100 == next.Mode&0100 {
			next.Mode = src.mode
		}
		entry := before
		if private[key] {
			if drafted == nil {
				if index, err = forkspace.PrivateIndexTree(ctx, work); err != nil {
					return err
				}
				drafted = map[string]gitFile{}
				if err := forkspace.VisitTreeDelta(ctx, work, base.Head, index, func(header, name string) error {
					if fields := strings.Fields(header); len(fields) == 5 {
						drafted[name] = treeFile(fields[1], fields[3])
					}
					return nil
				}); err != nil {
					return err
				}
			}
			_, respelled := drafted[change.now()]
			if entry, ok = drafted[change.was()]; !ok || respelled && len(change.Git) > 1 {
				return fmt.Errorf("cannot advance the parked task over %q", name)
			}
		}
		item := localPath{Name: name, Git: change.names(), Before: workingVersion(dst), After: next, Open: open}
		mine, common := item.Before, e.Common[name]
		// The draft has the project's version when both are the same file, or when it still has the
		// version both folders last shared: the project's commit was then made on top of it.
		unshared := entry != before && common.matchesGit(old)
		if !mine.matchesGit(next) && (mine != common || unshared) {
			item.Project = &next
			if after, err = e.mergeIncoming(ctx, &item, dst, before, after, entry, &budget); err != nil {
				return err
			}
		} else {
			if open && mine == common && mine == workingVersion(src) {
				// Both folders hold the same edit on top of the commit. Part of it can be the task's
				// own, so it stays, with what is known about whose it is.
				item.Project, item.After = &next, mine
			}
			if entry != before {
				// What the task staged can differ from its file. It stays staged when it joins the
				// project's change. The same lines were changed on top of it.
				joined, conflict, err := mergeFile(ctx, work, before, after, entry)
				if err != nil && !errors.Is(err, errCannotJoin) {
					return err
				}
				if err == nil && !conflict {
					after = joined
				}
			}
		}
		// An edit from before the task started is the person's, also after they committed part of it.
		original := e.Original[name]
		item.Preceded = open && item.Project != nil && !original.matchesGit(old) && !original.matchesGit(next)
		if after.ID == "" || len(change.Git) > 1 {
			gone.WriteString(gitFile{}.row(change.was(), len(tip)))
		}
		if after.ID != "" {
			rows.WriteString(after.row(change.now(), len(tip)))
		}
		removed[name] = item.After.Sum == ""
		p.Paths = append(p.Paths, item)
		return nil
	}
	for _, change := range changes {
		if err := take(change); err != nil {
			return p, err
		}
	}
	if index != "" {
		// The update starts from what the draft staged, not from its commit.
		tree, err := forkspace.ReplaceTreeEntries(ctx, work, index, []byte(gone.String()+rows.String()))
		if err != nil {
			return p, err
		}
		p.Staging = &forkspace.ReviewedIndexUpdate{Before: index, After: tree}
	}
	slices.SortStableFunc(p.Paths, func(a, b localPath) int { return removalsFirst(a.After, b.After) })
	for _, item := range p.Paths {
		if item.After.Sum != "" && item.Before.Sum == "" && holdsFolder(e.roots[1], item.Name) {
			if _, err := e.emptyFolders(e.roots[1], item.Name, removed); err != nil {
				return p, fmt.Errorf("cannot advance the parked task over the folder %q", item.Name)
			}
		}
	}
	return p, p.update().Check(ctx, work)
}

func treeFile(mode, id string) gitFile {
	if mode == "000000" {
		return gitFile{}
	}
	return gitFile{mode, id}
}

// mergeIncoming fills item with the draft's own change to a file on top of the project's, and returns
// the file's new index entry. The staged and the working version differ when the agent staged part of
// its work, so each is merged for itself.
func (e *sourceEdits) mergeIncoming(ctx context.Context, item *localPath, dst hostFileState, before, after, entry gitFile, budget *int) (gitFile, error) {
	host, work := e.roots[0].Name(), e.roots[1].Name()
	kept := fmt.Errorf("both the project and the task changed %q", item.Name)
	if dst.exists && dst.data == nil {
		return after, kept // too large to join in memory
	}
	staged, marked := after, false
	if entry != before {
		version, err := checkoutVersion(ctx, work, entry.ID, item.Name, cmp.Or(entry.Mode, "000000"), budget, false)
		if err != nil {
			return after, err
		}
		if staged, marked, err = mergeFile(ctx, work, before, after, entry); err != nil {
			return after, err
		}
		same := item.Before.matchesGit(version)
		if marked && !same {
			return after, kept
		}
		if same {
			if marked && staged.ID == "" {
				return after, kept
			}
			if item.After, err = checkoutVersion(ctx, work, staged.ID, item.Name, cmp.Or(staged.Mode, "000000"), budget, false); err != nil {
				return after, err
			}
			item.Object = staged.ID
			keepMode(item, dst)
			if marked {
				// An unresolved file is never staged.
				item.Marked, staged = true, after
			}
			return staged, nil
		}
	}
	// The working file is merged as the bytes a person sees. Turning them back into what Git stores
	// is left to the agent's own Git.
	var files [3]gitFile
	for i, side := range []struct {
		repo string
		file gitFile
	}{{work, before}, {host, after}} {
		if side.file.ID == "" {
			continue
		}
		var data bytes.Buffer
		if err := forkspace.ObserveCheckoutBlob(ctx, side.repo, side.file.ID, item.Name, &data); err != nil {
			return after, err
		}
		id, err := writeObject(ctx, work, "blob", data.Bytes())
		if err != nil {
			return after, err
		}
		files[i] = gitFile{side.file.Mode, id}
	}
	if dst.exists {
		id, err := writeObject(ctx, work, "blob", dst.data)
		if err != nil {
			return after, err
		}
		files[2] = gitFile{"100644", id}
		if dst.mode&0100 != 0 {
			files[2].Mode = "100755"
		}
	}
	merged, marked, err := mergeFile(ctx, work, files[0], files[1], files[2])
	if err != nil {
		return after, err
	}
	item.Object, item.Literal, item.Marked = merged.ID, true, marked
	item.After = sourceVersion{}
	if merged.ID != "" {
		var data bytes.Buffer
		if err := forkspace.ObserveBlob(ctx, work, merged.ID, &data); err != nil {
			return after, err
		}
		sum := sha256.Sum256(data.Bytes())
		item.After = sourceVersion{hex.EncodeToString(sum[:]), 0644}
		if merged.Mode == "100755" {
			item.After.Mode = 0755
		}
	}
	keepMode(item, dst)
	return staged, nil
}

// keepMode leaves the permissions of the draft's file alone when only its bytes changed.
func keepMode(item *localPath, dst hostFileState) {
	if dst.exists && item.After.Sum != "" && dst.mode&0100 == item.After.Mode&0100 {
		item.After.Mode = dst.mode
	}
}

// These lines start and end every conflict that mergeFile leaves in a file.
const (
	mergeMarker    = "<<<<<<< the project's new commit"
	mergeMarkerEnd = ">>>>>>> this task"
)

var errCannotJoin = errors.New("the project and the task changed one file in ways co:op cannot join")

// mergeFile joins two versions of one file. Lines that both changed are left between conflict
// markers, and marked is set. It fails when markers cannot show the conflict, as in a binary file or
// one that only one side deleted.
func mergeFile(ctx context.Context, repo string, before, ours, theirs gitFile) (_ gitFile, marked bool, err error) {
	switch {
	case theirs == before || theirs == ours:
		return ours, false, nil
	case ours == before:
		return theirs, false, nil
	}
	// The trees hold one file under a neutral name, so no attributes apply to the merge.
	var trees [3]string
	for i, file := range []gitFile{before, ours, theirs} {
		var tree []byte
		if file.ID != "" {
			id, err := hex.DecodeString(file.ID)
			if err != nil {
				return gitFile{}, false, err
			}
			tree = append([]byte(file.Mode+" file\x00"), id...)
		}
		if trees[i], err = writeObject(ctx, repo, "tree", tree); err != nil {
			return gitFile{}, false, err
		}
	}
	commits, err := mergeCommits(ctx, repo, trees)
	if err != nil {
		return gitFile{}, false, err
	}
	tree, conflict, err := forkspace.MergeTrees(ctx, repo, commits[1], commits[2])
	if err != nil {
		return gitFile{}, false, err
	}
	out, err := forkspace.ObserveGit(ctx, repo, "ls-tree", "-z", tree)
	if err != nil {
		return gitFile{}, false, err
	}
	var merged gitFile
	for row := range strings.SplitSeq(string(out), "\x00") {
		header, name, _ := strings.Cut(row, "\t")
		if fields := strings.Fields(header); name == "file" && len(fields) == 3 {
			merged = gitFile{fields[0], fields[2]}
		}
	}
	if conflict == "" {
		return merged, false, nil
	}
	if merged.ID == "" {
		return gitFile{}, false, errCannotJoin
	}
	var data bytes.Buffer
	if err := forkspace.ObserveBlob(ctx, repo, merged.ID, &data); err != nil {
		return gitFile{}, false, err
	}
	// Git labels the two sides with the commits made above. The file's own text can hold markers
	// from another merge, as a test fixture does, and those stay as they are.
	label := regexp.MustCompile(`(?m)^(?:<<<<<<< ` + commits[1] + `|>>>>>>> ` + commits[2] + `)`)
	text := label.ReplaceAllFunc(data.Bytes(), func(label []byte) []byte {
		if label[0] == '<' {
			return []byte(mergeMarker)
		}
		return []byte(mergeMarkerEnd)
	})
	if !hasMergeMarker(text) {
		return gitFile{}, false, errCannotJoin
	}
	merged.ID, err = writeObject(ctx, repo, "blob", text)
	return merged, true, err
}

func hasMergeMarker(text []byte) bool {
	return slices.ContainsFunc([]string{mergeMarker, mergeMarkerEnd}, func(marker string) bool {
		return bytes.HasPrefix(text, []byte(marker)) || bytes.Contains(text, []byte("\n"+marker))
	})
}

// MarkedFiles returns a check that names the files where following the project left conflict markers
// that nobody has resolved yet. It names a file that became a link, a folder or another special file
// separately: that is no conflict, but co:op cannot bring it to the project. The check may run while
// a box uses the checkout.
func (g *GateCheckout) MarkedFiles() func() (marked, special []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draft == nil || g.draft.edits == nil {
		return func() ([]string, []string) { return nil, nil }
	}
	dir, names := g.dir, slices.Clone(g.draft.edits.Marked)
	return func() (marked, special []string) {
		if len(names) == 0 {
			return nil, nil
		}
		root, err := safefile.OpenRoot(dir)
		if err != nil {
			return names, nil
		}
		defer root.Close()
		for _, name := range names {
			var text bytes.Buffer
			if _, err := copySourceLimited(root, name, &text, sourceFileBudget); err != nil {
				special = append(special, name)
			} else if hasMergeMarker(text.Bytes()) {
				marked = append(marked, name)
			}
		}
		return marked, special
	}
}

// project is the project's version of an incoming file.
func (item localPath) project() sourceVersion {
	if item.Project != nil {
		return *item.Project
	}
	return item.After
}

// installIncoming writes an incoming file from Git's objects: a file that joins the project's change
// with the task's, or the plain version of tip.
func (e *sourceEdits) installIncoming(ctx context.Context, tip string, item localPath, dst hostFileState) error {
	root := e.roots[1]
	if item.After.Sum == "" {
		dir, _, err := openParentAt(root, item.Name, false)
		if err != nil {
			return err
		}
		defer dir.Close()
		return removeReviewed(e.stage, dir, item.Name, dst.sha256, dst.mode)
	}
	object := item.Object
	if item.Project == nil {
		out, err := forkspace.ObserveGit(ctx, root.Name(), "rev-parse", "--verify", "--end-of-options", tip+":"+item.gitName())
		if err != nil {
			return err
		}
		object = strings.TrimSpace(string(out))
	}
	var data bytes.Buffer
	var err error
	if item.Literal {
		err = forkspace.ObserveBlob(ctx, root.Name(), object, &data)
	} else {
		err = forkspace.ObserveCheckoutBlob(ctx, root.Name(), object, item.gitName(), &data)
	}
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(data.Bytes()); hex.EncodeToString(sum[:]) != item.After.Sum {
		return fmt.Errorf("the recorded version of %q changed", item.Name)
	}
	return replaceFileAt(root, e.stage, nil, item.Name, data.Bytes(), item.After.Mode,
		hostFileInstall{create: !dst.exists, expected: dst.sha256, expectedMode: dst.mode, step: func(step string, _ *os.File, _ string) error {
			if step != "staged" || dst.exists {
				return nil
			}
			return e.clearFolder(root, item.Name)
		}})
}

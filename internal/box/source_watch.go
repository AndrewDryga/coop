package box

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// Names and timestamps only schedule work. Every transfer still compares
// the actual files and requires the approved paths and both Git baselines.
type sourceStamp struct {
	id      fileIdentity
	size    int64
	changed unix.Timespec
}

type sourceCensus map[string][2]sourceStamp

func stampOf(st *unix.Stat_t) sourceStamp {
	return sourceStamp{fileIdentity{uint64(st.Dev), st.Ino}, st.Size, st.Ctim}
}

func (e *sourceEdits) census(ctx context.Context) (sourceCensus, error) {
	return e.watchedCensus(ctx, nil, nil)
}

// linkCensus lists the symbolic links on each side. Sync never carries one.
type linkCensus [2]map[string]sourceStamp

// next is an empty census with room for as many links as the last one.
func (l linkCensus) next() *linkCensus {
	return &linkCensus{make(map[string]sourceStamp, len(l[0])), make(map[string]sourceStamp, len(l[1]))}
}

func (e *sourceEdits) watchedCensus(ctx context.Context, subscribe func(*os.File), links *linkCensus) (sourceCensus, error) {
	files := make(sourceCensus, len(e.Original))
	for i, r := range e.roots {
		// CloneDir may share the seek offset. Reopen for a fresh listing.
		dir, err := safefile.OpenRoot(r.Name())
		if err != nil {
			return nil, err
		}
		if !sameOpenDir(dir, r) {
			dir.Close()
			return nil, ErrHostFilesChanged
		}
		err = files.walk(ctx, dir, ".", i, 0, e, subscribe, links)
		dir.Close()
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (files sourceCensus) walk(ctx context.Context, dir *os.File, base string, side, depth int, e *sourceEdits, subscribe func(*os.File), links *linkCensus) error {
	if depth > 256 || len(files) > 1000000 {
		return errors.New("working copy exceeds live source limits")
	}
	if subscribe != nil {
		subscribe(dir)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.Readdirnames(512)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, leaf := range entries {
			if strings.HasPrefix(leaf, ".") {
				switch hostsurface.Key(leaf) {
				case ".git", ".coop":
					continue
				}
			}
			name := leaf
			if base != "." {
				name = base + "/" + leaf
			}
			var st unix.Stat_t
			if err := unix.Fstatat(int(dir.Fd()), leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
				var stamps [2]sourceStamp
				if side == 1 {
					stamps = files[name]
				}
				stamps[side] = stampOf(&st)
				files[name] = stamps
			case unix.S_IFLNK:
				if links != nil {
					links[side][name] = stampOf(&st)
				}
			case unix.S_IFDIR:
				// A private host tree cannot supply a save. Still inspect the
				// draft side for nested Git stores with independent baselines.
				if side == 0 {
					if key := fsfilter.NormalizeName(name, e.authority.profile); e.authority.private[key] || e.authority.apart[key] {
						continue
					}
				}
				if leaf == "tasks" || leaf == "tmp" {
					if path.Base(base) == ".agent" {
						continue
					}
				}
				child, err := safefile.OpenDir(dir, leaf)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				// A service can close its own data folder in its copy.
				closable := side == 0 || e.service != nil
				if closable && errors.Is(err, os.ErrPermission) {
					if err := e.skipFolder(side, name, err); err != nil {
						return err
					}
					continue
				}
				if err != nil {
					return err
				}
				_, err = safefile.LstatMode(child, ".git")
				if closable {
					// Some folders list their names but open none of them.
					if errors.Is(err, os.ErrPermission) {
						child.Close()
						if err := e.skipFolder(side, name, err); err != nil {
							return err
						}
						continue
					}
					e.closed(side).readable(name)
				}
				// A nested store has its own Git baseline.
				if !errors.Is(err, os.ErrNotExist) {
					if side == 1 {
						e.nested.Store(true)
					}
					child.Close()
					continue
				}
				err = files.walk(ctx, child, name, side, depth+1, e, subscribe, links)
				child.Close()
				if err != nil {
					return err
				}
			}
		}
	}
}

func hasNestedStore(root *os.File, name string) bool {
	for rel := path.Dir(name); rel != "."; rel = path.Dir(rel) {
		dir, err := safefile.OpenDir(root, rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			if belowFile(root, name) {
				continue
			}
			return true
		}
		_, err = safefile.LstatMode(dir, ".git")
		dir.Close()
		if !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// belowFile reports whether a regular file occupies a folder name needs.
func belowFile(root *os.File, name string) bool {
	for rel := path.Dir(name); rel != "."; rel = path.Dir(rel) {
		if st, found, err := lstatSource(root, rel); err == nil && found {
			return st.Mode&unix.S_IFMT == unix.S_IFREG
		}
	}
	return false
}

// Each side has its own disposable Git view. Only reuse the names if
// the entire fingerprint matches the baseline they came from.
func (e *sourceEdits) observeIndexes(ctx context.Context) ([2]string, [2]forkspace.SourceIndex, error) {
	var check sync.WaitGroup
	var full [2]string
	var failures [2]error
	index := e.Index
	var editorBase string
	if e.editor && !e.Host.Unborn {
		editorBase = e.Host.Head
	}
	for i, root := range e.roots {
		check.Go(func() {
			now, changed, err := forkspace.ObserveSourceIndexChange(ctx, root.Name(), e.Git[i], editorBase)
			full[i], failures[i] = now, err
			if now != e.Git[i] {
				index[i] = changed
			}
		})
	}
	check.Wait()
	return full, index, errors.Join(failures[:]...)
}

func (e *sourceEdits) matchesGit(ctx context.Context, observed [2]string) bool {
	if e.Host.Folder {
		return e.Host.sameFolder(e.roots[0].Name())
	}
	var check sync.WaitGroup
	var matched [2]bool
	for i, root := range e.roots {
		check.Go(func() {
			now, err := forkspace.ObserveSourceBase(ctx, root.Name())
			matched[i] = err == nil && now == observed[i]
		})
	}
	check.Wait()
	return matched[0] && matched[1]
}

// An index operation on a different file must not freeze the whole
// editor. A changed branch or active operation still holds every path.
// Never adopt the transient index as a publication or recovery baseline.
func (e *sourceEdits) independentSaves(ctx context.Context, names []string) ([]string, [2]string) {
	observed := e.Git
	if len(names) == 0 {
		return names, observed
	}
	if e.Host.Folder {
		if !e.Host.sameFolder(e.roots[0].Name()) {
			return nil, observed
		}
		return names, observed
	}
	observed, indexes, err := e.observeIndexes(ctx)
	if err != nil {
		return nil, observed
	}
	if observed == e.Git {
		// A resumed session can already have a sparse index. Do not
		// mirror absences across an unchanged sparse boundary either.
		var skipped map[string]bool
		hold := func(name string) error {
			if skipped == nil {
				skipped = map[string]bool{}
			}
			skipped[hostsurface.Key(name)] = true
			return nil
		}
		for i, index := range e.Index {
			if index.Checkout == "" {
				// The staged shortcut has a size limit. Keep ordinary
				// transfers available even beyond it.
				if err := forkspace.VisitIndexFlags(ctx, e.roots[i].Name(), e.editor, hold); err != nil {
					return nil, observed
				}
			}
			for _, name := range index.Skipped {
				_ = hold(name)
			}
			if e.editor {
				for _, name := range index.Flagged {
					_ = hold(name)
				}
			}
		}
		if skipped != nil {
			ready := names[:0]
			for _, name := range names {
				if !skipped[hostsurface.Key(name)] {
					ready = append(ready, name)
				}
			}
			names = ready
		}
		return names, observed
	}
	held, parents := map[string]bool{}, map[string]bool{}
	for i, after := range indexes {
		before := e.Index[i]
		// Editors can carry outstanding private staging through a follow.
		// The checkout identity and the fresh transfer fingerprints still
		// have to match. Other workers pause until publication.
		if before.Checkout == "" || e.Git[i] == "" && !(e.editor && i == 1) {
			return nil, observed
		}
		// A long-lived service may outlive any number of host commits.
		// Both endpoints still have to match this scan at transfer time.
		// A private commit is never a host save.
		if after.Checkout == "" || after.Checkout != before.Checkout && (e.service == nil || i != 0) {
			return nil, observed
		}
		if observed[i] == e.Git[i] || e.service != nil && i == 0 && after.Checkout != before.Checkout {
			before.Staged = nil
		}
		heldPaths := [][]string{before.Staged, after.Staged}
		if e.editor {
			// Staging snapshots the file. Keep exchanging later saves against
			// Common without writing either index or claiming the staged work.
			heldPaths = [][]string{before.Skipped, after.Skipped, before.Flagged, after.Flagged}
		}
		for _, changes := range heldPaths {
			for _, name := range changes {
				key := hostsurface.Key(name)
				if !fs.ValidPath(key) || key == "." {
					return nil, observed
				}
				held[key] = true
				for k := path.Dir(key); k != "."; k = path.Dir(k) {
					parents[k] = true
				}
			}
		}
	}
	ready := names[:0]
	for _, name := range names {
		key := hostsurface.Key(name)
		if !fs.ValidPath(key) || key == "." || parents[key] {
			continue
		}
		for key != "." && !held[key] {
			key = path.Dir(key)
		}
		if key == "." {
			ready = append(ready, name)
		}
	}
	return ready, observed
}

type sourceWatch struct {
	edits       *sourceEdits
	last        sourceCensus
	pending     map[string]bool
	transferred bool
	walk        time.Duration
	followUp    bool
	events      *sourceEvents
	pollOnly    bool
	recent      string
	until       time.Time
	links       linkCensus
	compared    bool // the first scan of this watch has finished
	// blocked holds, by held file, the folder that stood in its place when
	// co:op last tried to remove it.
	blocked map[string]string
}

func (w *sourceWatch) scan(ctx context.Context) error {
	w.transferred = false
	var request []byte
	stage := w.edits.stage
	if w.edits.service != nil {
		file, err := safefile.OpenRegular(stage, "refresh")
		if err == nil {
			request, err = io.ReadAll(io.LimitReader(file, 33))
			file.Close()
			if err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	err := w.exchange(ctx)
	if errors.Is(err, errSourceTransition) {
		return nil
	}
	if err == nil && len(request) == 32 {
		return config.WriteCacheFile(filepath.Join(stage.Name(), "scanned"), request)
	}
	return err
}

// A build that replaces a folder can fail any single walk of the tree.
// Only a failure that repeats says something about the checkout itself.
func (w *sourceWatch) settle(ctx context.Context) error {
	for attempt := 1; ; attempt++ {
		err := w.scan(ctx)
		if err == nil || attempt == 5 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (w *sourceWatch) exchange(ctx context.Context) error {
	start := time.Now()
	var subscribe func(*os.File)
	if w.events != nil {
		subscribe = func(dir *os.File) {
			if w.events != nil && !w.events.add(dir) {
				w.disarm()
				w.pollOnly = true
			}
		}
	}
	var links *linkCensus
	if w.edits.editor {
		links = w.links.next()
	}
	files, err := w.edits.watchedCensus(ctx, subscribe, links)
	// Descriptor pressure must never turn optional hints into a failed save.
	if subscribe != nil && (errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE)) {
		w.disarm()
		w.pollOnly = true
		if links != nil {
			links = w.links.next()
		}
		files, err = w.edits.watchedCensus(ctx, nil, links)
	}
	w.walk = time.Since(start)
	if err != nil {
		return err
	}
	missing := len(w.last)
	for name, stamp := range files {
		old, seen := w.last[name]
		if seen {
			missing--
		}
		if stamp != old {
			w.pending[name] = true
		}
	}
	// Equal sizes alone cannot rule out a rename.
	if missing > 0 {
		for name := range w.last {
			if _, ok := files[name]; !ok {
				w.pending[name] = true
			}
		}
	}
	w.last = files
	for _, name := range w.edits.holdWaiting(ctx) {
		w.pending[name] = true
	}
	for _, at := range w.edits.releasedFolders() {
		w.respell(at)
	}
	for _, at := range w.edits.freeStranded() {
		w.compareFolder(at)
	}
	for name, was := range w.blocked {
		if !w.edits.conflicts[name] {
			delete(w.blocked, name)
		} else if w.edits.folderState(name) != was {
			w.pending[name] = true
		}
	}
	if links != nil {
		w.edits.holdLinks(w.links, *links)
		w.links = *links
	}
	return w.exchangePending(ctx)
}

func (w *sourceWatch) exchangePending(ctx context.Context) error {
	files, first := w.last, !w.compared
	if w.pending[w.recent] {
		w.until = time.Time{}
	}
	if len(w.pending) == 0 {
		w.compared = true
		return nil
	}
	var names []string
	for name := range w.pending {
		if w.edits.kept.covers(name) {
			// The service's own data, and no save that waits for a review. An
			// opened folder gives each file a new stamp here.
			delete(w.pending, name)
			delete(w.edits.conflicts, name)
			continue
		}
		if w.edits.service != nil && !w.edits.service.covers(name) || !w.edits.authority.allows(name) {
			w.edits.holdName(name, files[name])
			delete(w.pending, name)
			w.retryFolders(name)
			continue
		}
		names = append(names, name)
	}
	names, observed := w.edits.independentSaves(ctx, names)
	if len(names) == 0 {
		return ctx.Err()
	}
	blocked := map[string]string{}
	for _, name := range names {
		if stamps := files[name]; stamps[0] == (sourceStamp{}) || stamps[1] == (sourceStamp{}) {
			if state := w.edits.folderState(name); state != "" {
				blocked[w.edits.sharedName(name)] = state
			}
		}
	}
	// A completed transfer on the next census is a no-op. A conflict
	// waits for another change to either version, independently of others.
	result, err := w.edits.reconcileAt(ctx, names, observed)
	if err != nil {
		return err
	}
	for _, name := range names {
		delete(w.pending, name)
		delete(w.edits.conflicts, name)
		delete(w.edits.conflicts, w.edits.sharedName(name))
	}
	for _, name := range result.Unlisted {
		w.pending[name] = true
	}
	if w.edits.service != nil {
		for _, name := range result.Private {
			w.edits.conflicts[name] = true
		}
	}
	w.retryHeld(names, result.Conflicts)
	for _, name := range result.Conflicts {
		w.edits.conflicts[name] = true
		if state := blocked[name]; state != "" {
			if w.blocked == nil {
				w.blocked = map[string]string{}
			}
			w.blocked[name] = state
		}
	}
	w.edits.holdFiles(ctx, names, result, first)
	for _, name := range w.edits.holdWaiting(ctx) {
		w.pending[name] = true
	}
	w.compared = true
	w.transferred = len(result.Sent)+len(result.Received) > 0
	// Suppress only our own write. A fresh stat alone could hide a
	// same-size editor save after the rename. Keep the original stamp
	// on the sending side so concurrent edits there get another scan.
	for dst, names := range [2][]string{result.Sent, result.Received} {
		for _, name := range names {
			base := w.edits.Common[name]
			file, ok := w.edits.checkEdit(w.edits.roots[dst], name)
			if !ok || !file.matches(base.Sum, base.Mode) {
				w.pending[name] = true
				continue
			}
			name = w.edits.listedName(name)
			stamp := w.last[name]
			stamp[dst] = file.stamp
			if stamp == [2]sourceStamp{} {
				delete(w.last, name)
			} else {
				w.last[name] = stamp
				if w.edits.editor && len(result.Sent)+len(result.Received) == 1 {
					w.recent, w.until = name, time.Now().Add(time.Second)
				}
			}
		}
	}
	return nil
}

// respell compares again the files that only one side lists below a folder,
// which gives the folder the new spelling the other side has.
func (w *sourceWatch) respell(folder string) {
	profile := w.edits.authority.profile
	below := fsfilter.NormalizeName(folder, profile) + "/"
	for name, stamps := range w.last {
		if (stamps[0] == sourceStamp{}) != (stamps[1] == sourceStamp{}) && strings.HasPrefix(fsfilter.NormalizeName(name, profile), below) {
			w.pending[name] = true
		}
	}
}

// compareFolder compares every file below a folder again.
func (w *sourceWatch) compareFolder(folder string) {
	profile := w.edits.authority.profile
	below := fsfilter.NormalizeName(folder, profile) + "/"
	compare := func(name string) {
		if strings.HasPrefix(fsfilter.NormalizeName(name, profile), below) {
			w.pending[name] = true
		}
	}
	for name := range w.last {
		compare(name)
	}
	for name := range w.edits.Common { // a file both sides lost meanwhile
		compare(name)
	}
}

// retryHeld compares held files again after names were settled. A settled
// file can be what kept the files of a folder with its name, or the file
// that takes the place of its folder.
func (w *sourceWatch) retryHeld(names, conflicts []string) {
	if len(w.edits.conflicts) == 0 {
		return
	}
	settled := make(map[string]bool, len(names))
	for _, name := range names {
		settled[name] = true
	}
	for _, name := range conflicts {
		delete(settled, name)
	}
	for name := range settled {
		w.retryFolders(name)
	}
	for held := range w.edits.conflicts {
		for dir := path.Dir(held); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if settled[dir] {
				w.pending[held] = true
				break
			}
		}
	}
}

// retryFolders compares a held file again after a change below its name.
func (w *sourceWatch) retryFolders(name string) {
	if len(w.edits.conflicts) == 0 {
		return
	}
	for dir := path.Dir(name); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if w.edits.conflicts[dir] {
			w.pending[dir] = true
		}
	}
}

// An immediate reply only needs to schedule the last file. Leave the
// other stamps and the next full scan alone. A rename, alias, removal
// or uncertain spelling always goes through both complete listings.
func (w *sourceWatch) queueReply() bool {
	name, e := w.recent, w.edits
	if !e.editor || !w.compared || len(w.pending) != 0 || name == "" || e.Common[name].Sum == "" || e.listedName(name) != name {
		return false
	}
	var pair [2]sourceStamp
	for i, root := range e.roots {
		st, found, err := lstatSource(root, name)
		if err != nil || !found || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
			return false
		}
		pair[i] = stampOf(&st)
	}
	if pair == w.last[name] {
		return false
	}
	if e.authority.profile.Fold || e.authority.profile.Normalize {
		for _, root := range e.roots {
			for at := name; at != "."; at = path.Dir(at) {
				dir, leaf, err := openParentAt(root, at, false)
				if err != nil {
					return false
				}
				exact := e.entrySpelling(dir, leaf) == leaf
				dir.Close()
				if !exact {
					return false
				}
			}
		}
	}
	w.last[name], w.pending[name] = pair, true
	return true
}

// A formatter or the other editor can reply in place without a directory
// event. Probe just the last file for one second, even in polling mode.
// A mismatch only wakes the normal scan. Never adopt a stamp here.
func (w *sourceWatch) replyChanged() bool {
	for i, root := range w.edits.roots {
		dir, leaf, err := openParentAt(root, w.recent, false)
		if err != nil {
			return true
		}
		var st unix.Stat_t
		err = unix.Fstatat(int(dir.Fd()), leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
		dir.Close()
		if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || stampOf(&st) != w.last[w.recent][i] {
			return true
		}
	}
	return false
}

func (w *sourceWatch) wait(next time.Time) time.Duration {
	delay := time.Until(next)
	if time.Now().Before(w.until) {
		return min(delay, 20*time.Millisecond)
	}
	if w.events != nil {
		return min(delay, 50*time.Millisecond)
	}
	return delay
}

// Editor and agent can take turns saving. Pace each reply by the walk
// without charging the previous transfer's checks a second time.
// Other workers get one fast follow-up before backing off.
func (w *sourceWatch) nextScan(elapsed time.Duration) time.Duration {
	w.followUp = w.transferred && (w.edits.editor || !w.followUp)
	if w.transferred {
		if w.followUp {
			elapsed = w.walk
		}
		return max(25*time.Millisecond, elapsed)
	}
	return max(150*time.Millisecond, elapsed)
}

func (w *sourceWatch) disarm() {
	if w.events != nil {
		w.events.close()
		w.events = nil
	}
}

// Even without an edit a service start must acknowledge a fresh census.
func (w *sourceWatch) wake() bool {
	if w.edits.service != nil {
		_, err := safefile.LstatMode(w.edits.stage, "refresh")
		if !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return w.events != nil && w.events.changed() || time.Now().Before(w.until) && w.replyChanged()
}

func (e *sourceEdits) watch(ctx context.Context) (func() error, error) {
	return e.watchUntil(ctx, nil)
}
func (e *sourceEdits) watchUntil(ctx context.Context, ended chan struct{}) (func() error, error) {
	return e.watchChanges(ctx, ended, newSourceEvents)
}

func (e *sourceEdits) watchChanges(ctx context.Context, ended chan struct{}, subscribe func() *sourceEvents) (func() error, error) {
	// Include files removed while parked. A first scan is mandatory:
	// adopting current timestamps would lose edits since the handoff.
	e.conflicts, e.pending = map[string]bool{}, map[string]bool{}
	// The baseline already verified both open files. Compare the first
	// census to those exact reads, never to a later walk. Parked sessions
	// have no in-memory stamps and recheck their whole baseline.
	for name := range e.Common {
		if _, seen := e.first[name]; !seen {
			e.pending[name] = true
		}
	}
	w := sourceWatch{edits: e, last: e.first, pending: e.pending}
	e.first = nil
	if err := w.settle(ctx); err != nil {
		return nil, err
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		if ended != nil {
			defer close(ended)
		}
		next := time.Now().Add(150 * time.Millisecond)
		full := next
		timer := time.NewTimer(w.wait(next))
		defer timer.Stop()
		failures := 0
		defer w.disarm()
		for {
			select {
			case <-ctx.Done():
				done <- ctx.Err()
				return
			case <-stop:
				w.disarm()
				done <- w.settle(ctx)
				return
			case <-timer.C:
				if time.Now().Before(next) && !w.wake() {
					timer.Reset(w.wait(next))
					continue
				}
				// Repeated saves can arrive faster than a walk. The full
				// scan still runs on schedule even during a long burst.
				if time.Now().Before(full) && time.Now().Before(w.until) && w.queueReply() {
					w.transferred = false
					if err := w.exchangePending(ctx); err == nil && len(w.pending) == 0 {
						next = full
						timer.Reset(w.wait(next))
						continue
					}
				}
				w.disarm()
				// Arm during the walk so a change behind the scanner wakes it.
				// Never defer retrying a pending transfer or an unstable baseline.
				if !w.pollOnly && (!w.transferred || e.editor) && len(w.pending) == 0 {
					w.events = subscribe()
					w.pollOnly = w.events == nil
				}
				start := time.Now()
				err := w.scan(ctx)
				e.held.scanned(err)
				if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrHostFilesChanged) {
					failures = 0
				} else {
					// Nobody watches an editor's sync between turns, so giving
					// up here would hold back every later save. A failed scan
					// moved nothing it did not verify. Services report a relay
					// that ends, so they still stop when the failure repeats.
					failures++
					if ctx.Err() != nil || e.service != nil && failures == 5 {
						done <- err
						return
					}
				}
				if err != nil {
					w.transferred = false
					w.disarm()
				}
				elapsed := time.Since(start)
				delay := w.nextScan(elapsed)
				if failures > 0 {
					delay = max(delay, min(5*time.Second, 75*time.Millisecond<<min(failures, 7)))
				}
				if w.events == nil || w.transferred || len(w.pending) != 0 {
					w.disarm()
				} else {
					delay = max(sourceRecheck, delay)
				}
				next = time.Now().Add(delay)
				full = time.Now().Add(150 * time.Millisecond)
				wait := w.wait(next)
				if !e.editor && w.events != nil {
					wait = max(elapsed, wait)
				}
				timer.Reset(wait)
			}
		}
	}()
	return func() error {
		close(stop)
		err := <-done
		if len(e.held.recovered) > 0 {
			return errors.Join(err, errors.Join(e.held.recovered...))
		}
		return err
	}, nil
}

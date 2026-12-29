package box

import (
	"cmp"
	"context"
	"crypto/sha256"
	"hash"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// HeldFile is a file whose project and private versions stay different,
// with the reason as the end of a sentence about it.
type HeldFile struct{ Path, Reason string }

// Conflict reports whether both sides changed the file, so either can settle it.
func (f HeldFile) Conflict() bool { return f.Reason == heldConflict }

const (
	heldConflict = "changed on both sides"
	heldLink     = "is a symbolic link"
	heldHardLink = "has another hard link"
	heldLarge    = "is larger than 128 MiB"
	heldSpecial  = "has permissions or a type that cannot be shared"
	heldName     = "has a name that cannot be shared"
	heldFolder   = "was renamed on one side and holds a hidden file, so nothing in it syncs"
)

// heldFiles tells the editor's supervisor what the watcher only records.
// It never decides what is carried.
type heldFiles struct {
	mu        sync.Mutex
	files     map[string]string
	err       error
	failures  int
	since     time.Time
	recovered []error // Older open files saved after a swap survive successful retries.
}

// TakeRecoveredSaves reports late saves once, including any that arrived
// during the final scan after the editor's last poll.
func (e *EditorCheckout) TakeRecoveredSaves() []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop == nil {
		last := e.lastSaves
		e.lastSaves = nil
		return last
	}
	held := &e.g.draft.edits.held
	held.mu.Lock()
	defer held.mu.Unlock()
	fresh := slices.Clone(held.recovered[e.reported:])
	e.reported = len(held.recovered)
	return fresh
}

func (h *heldFiles) set(name, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if reason == "" {
		delete(h.files, name)
		return
	}
	if h.files == nil {
		h.files = map[string]string{}
	}
	h.files[name] = reason
}

func (h *heldFiles) scanned(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err = err; err == nil {
		h.failures = 0
	} else if h.failures++; h.failures == 1 {
		h.since = time.Now()
	}
}

// A build can fail a few scans in a row. Sync has stopped only when none
// succeeds for a while.
func (h *heldFiles) stopped() error {
	if h.failures < 3 || time.Since(h.since) < 10*time.Second {
		return nil
	}
	return h.err
}

// HeldFiles lists what this session no longer keeps equal, sorted by path,
// and why sync as a whole has stopped, if it has.
func (e *EditorCheckout) HeldFiles() ([]HeldFile, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop == nil {
		return nil, errCheckoutStopped
	}
	held := &e.g.draft.edits.held
	held.mu.Lock()
	defer held.mu.Unlock()
	files := make([]HeldFile, 0, len(held.files))
	for name, reason := range held.files {
		files = append(files, HeldFile{name, reason})
	}
	slices.SortFunc(files, func(a, b HeldFile) int { return cmp.Compare(a.Path, b.Path) })
	return files, held.stopped()
}

// Unignored drops build output and other files Git ignores: nobody expects
// those to match. Without an answer from Git every file counts.
func (e *EditorCheckout) Unignored(ctx context.Context, files []HeldFile) []HeldFile {
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = file.Path
	}
	ignored, err := forkspace.IgnoredPaths(ctx, e.g.parent, names)
	if err != nil {
		return files
	}
	return slices.DeleteFunc(slices.Clone(files), func(file HeldFile) bool { return ignored[file.Path] })
}

// holdFiles records the outcome of one exchange. On the first scan an
// unsupported file with the same size on both sides came from the same copy.
func (e *sourceEdits) holdFiles(ctx context.Context, names []string, result sourceChanges, first bool) {
	if !e.editor {
		return
	}
	for _, name := range names {
		e.held.set(name, "")
		e.held.set(e.sharedName(name), "")
	}
	for _, name := range result.Conflicts {
		e.held.set(name, heldConflict)
	}
	unlisted := ""
	if err := e.withheld.Readable(ctx); err != nil && len(result.Unlisted) != 0 {
		unlisted = "is a Git LFS file, and " + err.Error()
	}
	budget := int64(sourceFileBudget)
	for _, name := range result.Unsupported {
		if reason := result.Refused[name]; reason != "" {
			e.held.set(name, reason)
			continue
		}
		reason := ""
		for _, root := range e.roots {
			reason = cmp.Or(reason, unsupportedReason(root, name))
		}
		if reason == "" && slices.Contains(result.Unlisted, name) {
			reason = unlisted
		}
		if reason != "" && !e.sameUnsupported(ctx, name, first, &budget) {
			e.held.set(name, reason)
		}
	}
}

// waitingFiles is the Git LFS files that the box has as pointers only because co:op cannot read a fork.
type waitingFiles struct {
	mu    sync.Mutex
	names map[string]bool
}

func (w *waitingFiles) add(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.names == nil {
		w.names = map[string]bool{}
	}
	w.names[name] = true
}

func (w *waitingFiles) drop(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.names, name)
}

// holdWaiting reports the waiting files. Once nothing keeps them, it returns their names, so that they are
// compared again without a change.
func (e *sourceEdits) holdWaiting(ctx context.Context) (ready []string) {
	e.waiting.mu.Lock()
	names := slices.Collect(maps.Keys(e.waiting.names))
	e.waiting.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	reason := e.withheld.Waiting(ctx)
	if reason == nil {
		e.waiting.mu.Lock()
		clear(e.waiting.names)
		e.waiting.mu.Unlock()
		return names
	}
	if e.editor {
		for _, name := range names {
			e.held.set(name, "is a Git LFS file, and "+reason.Error())
		}
	}
	return nil
}

func unsupportedReason(root *os.File, name string) string {
	st, found, err := lstatSource(root, name)
	switch {
	case err != nil || !found:
		return "" // a link or file above it has its own entry
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return heldLink
	case st.Mode&unix.S_IFMT == unix.S_IFDIR:
		return ""
	case st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07000 != 0:
		return heldSpecial
	case st.Nlink != 1:
		return heldHardLink
	case st.Size > sourceFileBudget:
		return heldLarge
	}
	return "" // it changed while it was read, and the next scan reads it again
}

// sameUnsupported compares two files sync itself refuses to read. Saves wait
// for the answer, so one exchange reads at most budget bytes of each side. A
// file past that counts as equal only with the same size and time.
func (e *sourceEdits) sameUnsupported(ctx context.Context, name string, bySize bool, budget *int64) bool {
	var files [2]*os.File
	var stats [2]os.FileInfo
	for i, root := range e.roots {
		dir, leaf, err := openParentAt(root, name, false)
		if err != nil {
			return false
		}
		defer dir.Close()
		if files[i], err = safefile.OpenRegular(dir, leaf); err != nil {
			return false
		}
		defer files[i].Close()
		if stats[i], err = files[i].Stat(); err != nil {
			return false
		}
	}
	size := stats[0].Size()
	switch {
	case size != stats[1].Size():
		return false
	case bySize:
		return true
	case size > *budget:
		return stats[0].ModTime().Equal(stats[1].ModTime())
	}
	*budget -= size
	var sums [2]hash.Hash
	for i, file := range files {
		sums[i] = sha256.New()
		for left := size; left > 0; left -= 1 << 20 {
			if ctx.Err() != nil {
				return false
			}
			if _, err := io.CopyN(sums[i], file, min(left, 1<<20)); err != nil {
				return false
			}
		}
	}
	return string(sums[0].Sum(nil)) == string(sums[1].Sum(nil))
}

// holdLinks compares only the links that changed since the last scan. The
// first scan has them all, and a package manager makes many in one folder.
func (e *sourceEdits) holdLinks(before, now linkCensus) {
	changed := map[string]bool{}
	for side := range now {
		for name, stamp := range now[side] {
			if before[side][name] != stamp {
				changed[name] = true
			}
		}
		for name := range before[side] {
			if _, found := now[side][name]; !found {
				changed[name] = true
			}
		}
	}
	var dirs [2]*os.File
	var at string
	leave := func() {
		for side, dir := range dirs {
			if dir != nil {
				dir.Close()
				dirs[side] = nil
			}
		}
	}
	defer leave()
	for _, name := range slices.SortedFunc(maps.Keys(changed), func(a, b string) int {
		return cmp.Or(cmp.Compare(path.Dir(a), path.Dir(b)), cmp.Compare(a, b))
	}) {
		if !e.authority.allows(name) {
			continue
		}
		if parent := path.Dir(name); parent != at {
			leave()
			at = parent
		}
		var targets [2]string
		for side, root := range e.roots {
			if _, found := now[side][name]; !found {
				continue
			}
			if dirs[side] == nil {
				dir, _, err := openParentAt(root, name, false)
				if err != nil {
					continue
				}
				dirs[side] = dir
			}
			targets[side], _ = safefile.ReadLink(dirs[side], path.Base(name))
		}
		reason := ""
		if targets[0] != targets[1] {
			reason = heldLink
		}
		e.held.set(name, reason)
	}
}

// holdName reports a file only its name keeps private. Ask the sharing
// rules about the nearest usable name, so a hidden file is never listed.
func (e *sourceEdits) holdName(name string, stamps [2]sourceStamp) {
	if !e.editor || e.service != nil || utf8.ValidString(name) && !strings.Contains(name, "\\") {
		return
	}
	usable := strings.ReplaceAll(strings.ToValidUTF8(name, "_"), "\\", "_")
	if stamps == [2]sourceStamp{} || !e.authority.allows(usable) || stamps[0] != (sourceStamp{}) && stamps[1] != (sourceStamp{}) && stamps[0].size == stamps[1].size {
		e.held.set(name, "")
		return
	}
	e.held.set(name, heldName)
}

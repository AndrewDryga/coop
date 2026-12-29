package box

import (
	"context"
	"crypto/sha256"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

// Live source scans intentionally omit ignored files and Git stores. Neither
// a clean index nor an empty publication proves that a checkout is disposable.
// Keep a bounded, in-memory inventory for one fresh local command or editor.
type commandEntry struct {
	id                fileIdentity
	changed, modified unix.Timespec
	mode, uid, gid    uint32
	size              int64
	content           [sha256.Size]byte
}

type commandTree map[string]commandEntry

// Lend each concurrent subtree its own map and buffer. A full pool walks
// inline so a deep tree can never deadlock waiting for another reader.
type commandReader struct {
	files commandTree
	buf   [32 << 10]byte
}

type commandWalk struct {
	free   chan *commandReader
	count  atomic.Int32
	left   atomic.Int64
	failed atomic.Bool
}

func inventoryCommand(ctx context.Context, root *os.File) commandTree {
	dir, err := safefile.CloneDir(root)
	if err != nil {
		return nil
	}
	defer dir.Close()
	var top unix.Stat_t
	if unix.Fstat(int(dir.Fd()), &top) != nil {
		return nil
	}
	w := &commandWalk{free: make(chan *commandReader, 3)}
	w.left.Store(512 << 20)
	for range cap(w.free) {
		w.free <- &commandReader{files: commandTree{}}
	}
	first := commandReader{files: commandTree{}}
	if !first.walk(ctx, dir, ".", top, 0, w) {
		return nil
	}
	for range cap(w.free) {
		sub := (<-w.free).files
		want := len(first.files) + len(sub)
		maps.Copy(first.files, sub)
		if len(first.files) != want {
			return nil
		}
	}
	return first.files
}

func commandStat(st unix.Stat_t) commandEntry {
	return commandEntry{
		id: fileIdentity{uint64(st.Dev), st.Ino}, changed: st.Ctim, modified: st.Mtim,
		mode: uint32(st.Mode), uid: st.Uid, gid: st.Gid, size: st.Size,
	}
}

func (r *commandReader) walk(ctx context.Context, dir *os.File, base string, top unix.Stat_t, depth int, w *commandWalk) (complete bool) {
	var pending sync.WaitGroup
	defer func() {
		if !complete {
			w.failed.Store(true)
			pending.Wait()
		}
	}()
	if depth > 128 || ctx.Err() != nil || w.failed.Load() {
		return false
	}
	r.files[base] = commandStat(top)
	for {
		names, err := dir.Readdirnames(256)
		if err == io.EOF {
			// Recheck the parent only after its last reader has finished.
			pending.Wait()
			var end unix.Stat_t
			return !w.failed.Load() && ctx.Err() == nil && unix.Fstat(int(dir.Fd()), &end) == nil && commandStat(end) == r.files[base]
		}
		if err != nil {
			return false
		}
		for _, leaf := range names {
			var st unix.Stat_t
			if w.failed.Load() || w.count.Add(1) >= 100000 || ctx.Err() != nil || unix.Fstatat(int(dir.Fd()), leaf, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Dev != top.Dev {
				return false
			}
			name := path.Join(base, leaf)
			item := commandStat(st)
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				child, err := safefile.OpenDir(dir, leaf)
				if err != nil {
					return false
				}
				select {
				case other := <-w.free:
					pending.Go(func() {
						other.walk(ctx, child, name, st, depth+1, w)
						child.Close()
						w.free <- other
					})
					continue
				default:
				}
				ok := r.walk(ctx, child, name, st, depth+1, w)
				child.Close()
				if !ok {
					return false
				}
				continue
			case unix.S_IFLNK:
				dest, err := safefile.ReadLink(dir, leaf)
				if err != nil {
					return false
				}
				item.content = sha256.Sum256([]byte(dest))
			case unix.S_IFREG:
				if st.Size < 0 || st.Size > 512<<20 || st.Nlink != 1 || w.left.Add(-st.Size) < 0 {
					return false
				}
				f, err := safefile.OpenRegular(dir, leaf)
				if err != nil {
					return false
				}
				h := sha256.New()
				n, err := io.CopyBuffer(h, io.LimitReader(f, st.Size+1), r.buf[:])
				var end unix.Stat_t
				ok := err == nil && n == st.Size && unix.Fstat(int(f.Fd()), &end) == nil && commandStat(end) == item
				f.Close()
				if !ok {
					return false
				}
				copy(item.content[:], h.Sum(nil))
			default:
				return false
			}
			r.files[name] = item
		}
	}
}

func objectFile(name string) bool {
	rel, ok := strings.CutPrefix(name, ".git/objects/")
	if !ok {
		return false
	}
	if pack, ok := strings.CutPrefix(rel, "pack/pack-"); ok {
		id, suffix := strings.CutSuffix(pack, ".pack")
		return suffix && forkspace.ValidObjectID(id)
	}
	prefix, rest, ok := strings.Cut(rel, "/")
	return ok && len(prefix) == 2 && forkspace.ValidObjectID(prefix+rest)
}

// Git write-tree can freshen an existing pack or loose tree object.
// Only accept a timestamp refresh inside that call. The final walk still
// verifies the object's identity, metadata and every byte against launch.
func (files commandTree) objectTimes(git *os.File, after bool) bool {
	if git == nil {
		return true
	}
	for name, item := range files {
		if !objectFile(name) {
			continue
		}
		f, err := safefile.OpenRegular(git, strings.TrimPrefix(name, ".git/"))
		if err != nil {
			return false
		}
		var st unix.Stat_t
		err = unix.Fstat(int(f.Fd()), &st)
		f.Close()
		if err != nil {
			return false
		}
		if after && st.Ctim != item.changed && st.Mtim != item.modified {
			item.changed, item.modified = st.Ctim, st.Mtim
			files[name] = item
		}
		now := commandStat(st)
		now.content = item.content
		if now != item {
			return false
		}
	}
	return true
}

// Pin the session parent and compare the key itself against the lease.
func idleKey(repo, key string, lock *os.File) (*os.Root, bool) {
	parent, err := forkspace.OpenStateRoot(repo, "local-sessions", false)
	if err != nil {
		return nil, false
	}
	info, err := parent.Lstat(key)
	held, statErr := lock.Stat()
	if err != nil || statErr != nil || !info.IsDir() || !os.SameFile(info, held) {
		parent.Close()
		return nil, false
	}
	return parent, true
}

// CloseIdleCommand is opt-in after a successful command and publication.
// A crash, failed check or ordinary Close always leaves the draft recoverable.
func (g *GateCheckout) CloseIdleCommand(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.draft
	if d == nil || d.initial == nil || d.resumed || d.borrowed || d.record.Owner != [2]string{} || d.record.EditsID != "" ||
		d.record.ReplayParent != "" || len(d.record.Completion) != 0 || len(d.record.Offers) != 0 || g.stopServices != nil || g.checkRoots() != nil {
		return nil
	}
	e := d.edits
	if !gateDirectoryMatches(e.stage.Name(), e.stage) {
		return nil
	}
	parent, ok := idleKey(g.parent, d.record.Session.Key, d.lock)
	if !ok {
		return nil
	}
	defer parent.Close()
	p, err := e.readPublication()
	if err != nil || p.Base != e.Host || !idlePublication(p, d.record.InitialIndex) {
		return nil
	}
	release, ok := idleStage(e.stage)
	if !ok {
		return nil
	}
	defer release()
	if !maps.Equal(d.initial, inventoryCommand(ctx, g.root)) || ctx.Err() != nil || g.checkRoots() != nil {
		return nil
	}
	return g.closeLocked(parent)
}

func idlePublication(p localPublication, index string) bool {
	return p.Phase == "installed" && p.Tip == p.Base.Head && p.Staging != nil &&
		p.Staging.Before == index && p.Staging.Before == p.Staging.After &&
		p.Request == "" && len(p.Paths) == 0 && len(p.TaskRequests) == 0
}

func idleStage(held *os.File) (func(), bool) {
	// A failed live save can leave a displaced file beside the journal.
	stage, err := safefile.CloneDir(held)
	if err != nil {
		return nil, false
	}
	defer stage.Close()
	names, err := stage.Readdirnames(4)
	// The task journal can leave an empty lock file on a read-only turn.
	release := func() {}
	if slices.Contains(names, "task-requests.lock") {
		f, openErr := safefile.OpenRegular(stage, "task-requests.lock")
		if openErr != nil {
			return nil, false
		}
		release = func() { f.Close() }
		if info, statErr := f.Stat(); statErr != nil || info.Size() != 0 || unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
			release()
			return nil, false
		}
		names = slices.DeleteFunc(names, func(n string) bool { return n == "task-requests.lock" })
	}
	slices.Sort(names)
	if err != nil || !slices.Equal(names, []string{"common.json", localJournal}) {
		release()
		return nil, false
	}
	return release, true
}

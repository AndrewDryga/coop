package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// A status watcher reads every project again and again, and nearly all of a read is the archive:
// a few thousand done tasks that do not change. A process that asks for it keeps what it read of
// a done task and gives that again while the files it came from are the same files, unchanged.
// A file is the same by its device and inode, and unchanged by its size and its two times: the
// change time moves on every write and no program can set it. Anything else is read again in
// full, with every check of the folder. Nothing is kept for an open task, and nothing outlives
// the process.

var keepArchived atomic.Bool

// KeepArchivedTasks makes this process keep what it reads of done tasks between reads.
func KeepArchivedTasks() { keepArchived.Store(true) }

// archivedMaxAge is how long a kept reading is used before the task is read again whatever its
// files say.
const archivedMaxAge = 5 * time.Minute

// fileStamp is what tells one reading of a file from the next.
type fileStamp struct {
	present     bool
	dev, ino    uint64
	mode        os.FileMode
	size        int64
	modified    int64
	csec, cnsec int64
}

// stampIn stamps name inside root without following a link at its end. An absent file has the
// zero stamp. ok is false when the file cannot be inspected.
func stampIn(root *os.Root, name string) (stamp fileStamp, ok bool) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return fileStamp{}, true
	}
	if err != nil {
		return fileStamp{}, false
	}
	stat, isStat := info.Sys().(*syscall.Stat_t)
	if !isStat {
		return fileStamp{}, false
	}
	sec, nsec := statChangeTime(stat)
	return fileStamp{true, uint64(stat.Dev), uint64(stat.Ino), info.Mode(), info.Size(), info.ModTime().UnixNano(), sec, nsec}, true
}

// archivedStamps stamps a done task's folder and the named files in it, from the open state
// folder. ok is false unless the folder is a real directory and the first file a regular one:
// only such a task is kept.
func archivedStamps(state *os.Root, task string, files ...string) (stamps [3]fileStamp, ok bool) {
	if stamps[0], ok = stampIn(state, task); !ok || !stamps[0].present || !stamps[0].mode.IsDir() {
		return stamps, false
	}
	for i, file := range files {
		if stamps[i+1], ok = stampIn(state, task+"/"+file); !ok {
			return stamps, false
		}
	}
	return stamps, stamps[1].present && stamps[1].mode.IsRegular()
}

type archivedTask struct {
	at     time.Time
	stamps [3]fileStamp
	item   Item
	taskID string
}

var archived = struct {
	sync.Mutex
	items      map[string]archivedTask // task folder → its parsed task.md
	identities map[string]archivedTask // task folder → its durable identity
	swept      time.Time
}{items: map[string]archivedTask{}, identities: map[string]archivedTask{}}

func archivedHit(kept map[string]archivedTask, dir string, stamps [3]fileStamp) (archivedTask, bool) {
	archived.Lock()
	defer archived.Unlock()
	hit, ok := kept[dir]
	return hit, ok && hit.stamps == stamps && clock().Sub(hit.at) < archivedMaxAge
}

func archivedKeep(kept map[string]archivedTask, dir string, entry archivedTask) {
	archived.Lock()
	defer archived.Unlock()
	now := clock()
	entry.at = now
	kept[dir] = entry
	// A task folder that is gone is never asked for again: let its reading go.
	if now.Sub(archived.swept) > archivedMaxAge {
		archived.swept = now
		for _, all := range []map[string]archivedTask{archived.items, archived.identities} {
			for dir, entry := range all {
				if now.Sub(entry.at) > 2*archivedMaxAge {
					delete(all, dir)
				}
			}
		}
	}
}

// archivedFullReads counts the done tasks read in full by a process that keeps the archive, for
// the tests.
var archivedFullReads atomic.Int64

func cloneItem(item Item) Item {
	item.Subtasks, item.SubtaskLabels, item.Labels = slices.Clone(item.Subtasks), slices.Clone(item.SubtaskLabels), slices.Clone(item.Labels)
	return item
}

// stampsOf stamps an opened task folder and the named files in it, through that one handle, so
// the stamps are of the folder a reading comes from whatever its name points at by then.
func stampsOf(opened *os.Root, files ...string) (stamps [3]fileStamp, ok bool) {
	info, err := opened.Stat(".")
	if err != nil {
		return stamps, false
	}
	stat, isStat := info.Sys().(*syscall.Stat_t)
	if !isStat || !info.IsDir() {
		return stamps, false
	}
	sec, nsec := statChangeTime(stat)
	stamps[0] = fileStamp{true, uint64(stat.Dev), uint64(stat.Ino), info.Mode(), info.Size(), info.ModTime().UnixNano(), sec, nsec}
	for i, file := range files {
		if stamps[i+1], ok = stampIn(opened, file); !ok {
			return stamps, false
		}
	}
	return stamps, stamps[1].present && stamps[1].mode.IsRegular()
}

// archivedQuiet is how long a file must have been left alone before a reading of it is kept. A
// file system that counts time in coarse steps gives two writes in one step the same times, so a
// file changed just now could change again and look the same.
var archivedQuiet = 2 * time.Second

// settled reports whether every stamped file was last changed long enough ago to keep.
func settled(stamps [3]fileStamp) bool {
	latest := time.Now().Add(-archivedQuiet)
	for _, stamp := range stamps {
		if stamp.present && (time.Unix(stamp.csec, stamp.cnsec).After(latest) || time.Unix(0, stamp.modified).After(latest)) {
			return false
		}
	}
	return true
}

// parseArchivedEntry is parseTaskEntry for a done task in a process that keeps the archive. A
// full read goes through one handle of the task folder: the files are stamped through it before
// and after, and the reading is kept only when nothing moved between the two and the name still
// leads to that folder.
func parseArchivedEntry(state *os.Root, stateDir, name, taskState string) (Item, bool, error) {
	dir := filepath.Join(stateDir, name)
	named, stamped := archivedStamps(state, name, "task.md", "decision.md")
	if stamped {
		if hit, ok := archivedHit(archived.items, dir, named); ok {
			return cloneItem(hit.item), true, nil
		}
	}
	archivedFullReads.Add(1)
	opened, err := openRealSubroot(state, name)
	if err != nil {
		return Item{}, false, err
	}
	defer opened.Close()
	before, stamped := stampsOf(opened, "task.md", "decision.md")
	item, ok, err := parseTaskFolderIn(opened, dir, taskState)
	if err != nil || !ok || !stamped {
		return item, ok, err
	}
	// A screenshots folder that appears changes the task folder, which ends this reading.
	screens, inspected := stampIn(opened, "screenshots")
	after, still := stampsOf(opened, "task.md", "decision.md")
	if now, _ := archivedStamps(state, name, "task.md", "decision.md"); still && after == before && now == before && settled(before) {
		kept := cloneItem(item)
		kept.noScreenshots = inspected && !screens.present
		archivedKeep(archived.items, dir, archivedTask{stamps: before, item: kept})
	}
	return item, ok, err
}

// archivedInstanceAt is taskInstanceAt for a done task in a process that keeps the archive. Only
// the identity the task's file holds is kept, under the same rule as a task's text: the folder's
// own identity is read each time.
func archivedInstanceAt(state *os.Root, queue queueIdentityRecord, item Item) (TaskInstance, error) {
	named, stamped := archivedStamps(state, item.ID, TaskIdentityFile)
	if stamped {
		if hit, ok := archivedHit(archived.identities, item.Dir, named); ok {
			return TaskInstance{
				Ref:        TaskRef{QueueID: queue.ID, TaskID: hit.taskID, ID: item.ID},
				Generation: TaskGeneration{Device: named[0].dev, Inode: named[0].ino},
			}, nil
		}
	}
	archivedFullReads.Add(1)
	opened, err := openRealSubroot(state, item.ID)
	if err != nil {
		return TaskInstance{}, err
	}
	defer opened.Close()
	before, stamped := stampsOf(opened, TaskIdentityFile)
	task, err := readTaskIdentityIn(opened)
	if err != nil {
		return TaskInstance{}, err
	}
	// openRealSubroot checked that this is the real folder it named, not a link.
	info, err := opened.Stat(".")
	if err != nil {
		return TaskInstance{}, err
	}
	generation, err := folderGeneration(item.Dir, info)
	if err != nil {
		return TaskInstance{}, err
	}
	instance := TaskInstance{Ref: TaskRef{QueueID: queue.ID, TaskID: task.ID, ID: item.ID}, Generation: generation}
	if !stamped {
		return instance, nil
	}
	after, still := stampsOf(opened, TaskIdentityFile)
	if now, _ := archivedStamps(state, item.ID, TaskIdentityFile); still && after == before && now == before && settled(before) &&
		generation == (TaskGeneration{Device: before[0].dev, Inode: before[0].ino}) {
		archivedKeep(archived.identities, item.Dir, archivedTask{stamps: before, taskID: task.ID})
	}
	return instance, nil
}

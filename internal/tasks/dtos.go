package tasks

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// TaskCounts tallies a task queue by state (todo/in_progress/blocked/done).
type TaskCounts struct {
	Todo    int `json:"todo"`
	Doing   int `json:"in_progress"`
	Done    int `json:"done"`
	Blocked int `json:"blocked"`
}

// Total sums every state's count.
func (c TaskCounts) Total() int { return c.Todo + c.Doing + c.Done + c.Blocked }

// QueuedTask is a task item plus the queue root (Root) it was read from — the multi-queue
// callers (the loop assignment, the status/telemetry views) need to know which host a task
// came from, not just its parsed fields.
type QueuedTask struct {
	Root string
	Item Item
}

// QueueProgress sums the task counts of the queues. Unlike CountTasks it reads each open task.md, so
// the loop stops on one it cannot read.
func QueueProgress(hosts []string) (TaskCounts, error) {
	var total TaskCounts
	for _, h := range hosts {
		items, err := ReadOpenTaskTree(h)
		if err != nil {
			return TaskCounts{}, err
		}
		for i := range items {
			total.count(items[i].State)
		}
	}
	return total, nil
}

// QueueStamps fingerprints the queues' state folders. A task added, moved between states or
// removed changes a state folder's time, so a poller can skip the whole-tree read (a few file calls
// per archived task) while the stamps hold. A change inside one task's folder does not show here.
func QueueStamps(hosts []string) string {
	var b strings.Builder
	for _, root := range hosts {
		for _, state := range []string{"", StateTodo, StateInProgress, StateBlocked, StateDone} {
			stampPath(&b, filepath.Join(root, state))
		}
	}
	return b.String()
}

// openTaskStampScan bounds how many entries of one folder OpenTaskStamps looks at.
const openTaskStampScan = 512

// OpenTaskStamps fingerprints what changes inside a task that is not done: its task.md (a ticked
// subtask), its decision.md (a question or its answer) and its screenshots folder with each
// view's folder in it (a new picture). The backlog drawer is stamped with each idea's task.md. With
// QueueStamps a poller sees every change to the open work without reading the archive.
func OpenTaskStamps(hosts []string) string {
	var b strings.Builder
	names := func(dir string) []string {
		folder, err := os.Open(dir)
		if err != nil {
			return nil
		}
		defer folder.Close()
		found, _ := folder.Readdirnames(openTaskStampScan)
		slices.Sort(found)
		return found
	}
	stamp := func(path string) bool {
		if info, err := os.Stat(path); err == nil {
			fmt.Fprintf(&b, "%s %d %d\n", path, info.ModTime().UnixNano(), info.Size())
			return info.IsDir()
		}
		return false
	}
	for _, root := range hosts {
		backlog := filepath.Join(root, StateBacklog)
		stampPath(&b, backlog)
		// An idea's retitled or relabeled task.md changes no folder.
		for _, name := range names(backlog) {
			stamp(filepath.Join(backlog, name, "task.md"))
		}
		for _, state := range []string{StateTodo, StateInProgress, StateBlocked} {
			dir := filepath.Join(root, state)
			for _, name := range names(dir) {
				task := filepath.Join(dir, name)
				stamp(filepath.Join(task, "task.md"))
				stamp(filepath.Join(task, "decision.md"))
				screens := filepath.Join(task, "screenshots")
				if !stamp(screens) {
					continue
				}
				for _, view := range names(screens) {
					stamp(filepath.Join(screens, view))
				}
			}
		}
	}
	return b.String()
}

func stampPath(b *strings.Builder, path string) {
	if info, err := os.Stat(path); err == nil {
		fmt.Fprintf(b, "%s %d %d\n", path, info.ModTime().UnixNano(), info.Size())
	} else {
		fmt.Fprintf(b, "%s -\n", path)
	}
}

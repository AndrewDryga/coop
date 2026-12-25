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

// QueueState reads the queue union once, tallying it and selecting the authoritative next task.
// An interrupted task wins globally, even when an earlier subproject queue still has todo work;
// a todo task's priority comes next, and ties preserve queue order and ReadTaskTree's stable ID
// order — the order AssignLoopTaskExcept claims in, so cli's banner cannot disagree about what's
// next.
func QueueState(hosts []string) (TaskCounts, QueuedTask, bool, error) {
	var total TaskCounts
	var firstTodo, firstDoing QueuedTask
	haveTodo, haveDoing := false, false
	for _, h := range hosts {
		items, err := ReadTaskTree(h)
		if err != nil {
			return TaskCounts{}, QueuedTask{}, false, err
		}
		for _, t := range items {
			switch t.State {
			case StateTodo:
				total.Todo++
				if !haveTodo || byPriority(t, firstTodo.Item) < 0 {
					firstTodo, haveTodo = QueuedTask{Root: h, Item: t}, true
				}
			case StateInProgress:
				total.Doing++
				if !haveDoing {
					firstDoing, haveDoing = QueuedTask{Root: h, Item: t}, true
				}
			case StateBlocked:
				total.Blocked++
			case StateDone:
				total.Done++
			}
		}
	}
	if haveDoing {
		return total, firstDoing, true, nil
	}
	return total, firstTodo, haveTodo, nil
}

// QueueProgress sums task counts across the queue(s) and returns the authoritative next task's
// title, sharing QueueState with the loop assignment so cli's banner cannot disagree with the box.
func QueueProgress(hosts []string) (TaskCounts, string, error) {
	total, next, ok, err := QueueState(hosts)
	if err != nil {
		return TaskCounts{}, "", err
	}
	if !ok {
		return total, "", nil
	}
	return total, next.Item.Title, nil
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
	for _, root := range hosts {
		stampPath(&b, filepath.Join(root, StateBacklog))
		// An idea's retitled or relabeled task.md changes no folder.
		for _, name := range names(filepath.Join(root, StateBacklog)) {
			if info, err := os.Stat(filepath.Join(root, StateBacklog, name, "task.md")); err == nil {
				fmt.Fprintf(&b, "%s %d %d\n", filepath.Join(root, StateBacklog, name, "task.md"), info.ModTime().UnixNano(), info.Size())
			}
		}
		for _, state := range []string{StateTodo, StateInProgress, StateBlocked} {
			for _, name := range names(filepath.Join(root, state)) {
				task := filepath.Join(root, state, name)
				paths := []string{filepath.Join(task, "task.md"), filepath.Join(task, "decision.md"), filepath.Join(task, "screenshots")}
				for _, view := range names(filepath.Join(task, "screenshots")) {
					paths = append(paths, filepath.Join(task, "screenshots", view))
				}
				for _, path := range paths {
					if info, err := os.Stat(path); err == nil {
						fmt.Fprintf(&b, "%s %d %d\n", path, info.ModTime().UnixNano(), info.Size())
					}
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

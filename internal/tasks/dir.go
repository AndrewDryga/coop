package tasks

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/taskstate"
)

// The folder-based task system. A task is a FOLDER under .agent/tasks/<state>/<id>/
// holding a task.md (a small YAML-ish frontmatter + a markdown body) and, optionally,
// spec.md / log.md / state.md / decision.md / screenshots/ / artifacts/ / tmp/. A task's
// workflow state is the parent directory it sits in — there is no status field, so
// nothing can drift. Moving the folder between state dirs IS the state change.
// The contract is in AGENTS.md.

// TasksRoot is the repo-relative task queue directory every reader works against.
const TasksRoot = ".agent/tasks"

// Task state directories, in lifecycle order. The directory name IS the status. Each carries a
// numeric sort-key prefix so a plain `ls .agent/tasks` lists the states in lifecycle order
// (todo → in_progress → blocked → done) instead of alphabetically; done uses "99_" so it always
// sorts last. The names live in internal/taskstate — the one source the scaffold shares (cli
// imports scaffold, so scaffold can't import back) — and these are local aliases so call sites
// read unchanged. StateLabel strips the prefix for human-facing output; paths use the dir name.
const (
	StateTodo       = taskstate.Todo
	StateInProgress = taskstate.InProgress
	StateBlocked    = taskstate.Blocked
	StateDone       = taskstate.Done
	// StateBacklog is the staging drawer for unscheduled ideas (`coop backlog`). It lives OUTSIDE
	// TaskStates on purpose, so ReadTaskTree/FindTask/the loop/counters never see it — only the
	// ReadBacklog-based `coop backlog` commands do. See taskstate.Backlog.
	StateBacklog = taskstate.Backlog
)

// TaskStates is the canonical ordered set of state directories.
var TaskStates = taskstate.All

// Item is one parsed task folder.
type Item struct {
	ID            string   // = folder name; the stable handle (constant across moves)
	Title         string   // frontmatter `title:`, else the body H1, else the ID
	State         string   // one of TaskStates — the parent directory
	Dir           string   // absolute path to the task folder
	Subtasks      []bool   // one per body checkbox; true = checked/done
	SubtaskLabels []string // SubtaskLabels[i] is the text of Subtasks[i]; empty for an Item built in memory
	HasDecision   bool     // a decision.md is present (must hold iff State == blocked)
	Priority      string   // frontmatter `priority:` as written, "" without one; see priorityRank
	Rank          int      // frontmatter `rank:`, a todo task's place among its queue's tasks of its priority; 0 without one
	Labels        []string // frontmatter `labels:`, sanitized like the title
	WaitsOn       string   // frontmatter `waits_on:`, the task id this one must not start before (wait.go)
	NeedsHost     string   // frontmatter `needs_host:`, why a host session must resume this task
	// Updated is frontmatter `updated:` when it is an RFC 3339 time, else the later modification
	// time of task.md and decision.md: when the task last changed.
	Updated time.Time
	// skimmed says only ID, State and Dir were read, from the folder (see ReadOpenTaskTree).
	skimmed bool
	// noScreenshots says a kept done task's folder held no screenshots folder when it was read,
	// and the folder has not changed since (see archive_cache.go).
	noScreenshots bool
	// instance holds the task's identity and log as its folder held it when the item was read, kept only by a
	// read that asked for it (readTaskTreeWithInstances), so a snapshot opens each folder once.
	instance *readInstance
	// NotBefore is frontmatter `not_before:`, the time this task must not start before (wait.go).
	// Zero without one, and for a value that is not an RFC 3339 time: a typo must not hide a task
	// for good, so such a task does not wait, and coop tasks lint names the value.
	NotBefore time.Time
}

// taskPriorities are the values of the optional `priority:` frontmatter field, in the order the
// loop claims them. A task without the field is normal.
var taskPriorities = []string{"high", "normal", "low"}

// priorityRank orders todo tasks for the loop's next claim: high, then normal, then low, each in
// folder order. A missing or unknown value counts as normal, so a typo never moves a task; coop
// tasks lint names it.
func priorityRank(t Item) int {
	switch t.Priority {
	case "high":
		return 0
	case "low":
		return 2
	}
	return 1
}

// rankField is the optional `rank:` frontmatter line `coop tasks edit --before/--after` writes: a
// positive number that orders a queue's todo tasks of one priority, lowest first.
const rankField = "rank"

// parseRank reads a rank: value. Anything but a positive number counts as no rank, so a typo never
// hides a task; coop tasks lint names it.
func parseRank(value string) int {
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// rankKey puts a ranked task before every unranked one, which keep their folder order after them.
func rankKey(t Item) int {
	if t.Rank > 0 {
		return t.Rank
	}
	return math.MaxInt
}

// byPriority is the stable sort key for one queue's todo tasks in folder order: priority, then the
// rank a person set. It is not a total order across queues (tasks of different queues compare
// equal), so a list of several queues sorts with claimOrder, which orders the queues first.
func byPriority(a, b Item) int {
	if d := priorityRank(a) - priorityRank(b); d != 0 {
		return d
	}
	if queueOfItem(a) != queueOfItem(b) {
		return 0
	}
	return cmp.Compare(rankKey(a), rankKey(b))
}

// queueOfItem is the queue folder that holds a task: its folder's state directory's parent.
func queueOfItem(t Item) string { return filepath.Dir(filepath.Dir(t.Dir)) }

// claimOrder sorts todo tasks, given in the order the loop reads them (its queues in order, each in
// folder order), into the order it claims them: a person's priority first, that read order within
// each, and a task that waits for another or for its time (index.waiting) after all the rest, since
// the loop skips it. ready is how many come before those. The tasks board lists Up next with it
// too, so the board cannot name another next task.
func claimOrder(todo []QueuedTask, index queueIndex) (ready int) {
	// Each queue keeps its place in the order they came in; ranks order tasks inside one queue.
	queues := map[string]int{}
	for _, task := range todo {
		if _, ok := queues[task.Root]; !ok {
			queues[task.Root] = len(queues)
		}
	}
	slices.SortStableFunc(todo, func(a, b QueuedTask) int {
		if d := priorityRank(a.Item) - priorityRank(b.Item); d != 0 {
			return d
		}
		if d := queues[a.Root] - queues[b.Root]; d != 0 {
			return d
		}
		return cmp.Compare(rankKey(a.Item), rankKey(b.Item))
	})
	var waiting []QueuedTask
	for _, task := range todo {
		if index.waiting(task.Item) {
			waiting = append(waiting, task)
			continue
		}
		todo[ready] = task
		ready++
	}
	copy(todo[ready:], waiting)
	return ready
}

// doneSubtasks returns how many of the task's subtask checkboxes are checked.
func (t Item) doneSubtasks() int {
	n := 0
	for _, d := range t.Subtasks {
		if d {
			n++
		}
	}
	return n
}

// openSubtaskLabels returns the text of each unchecked item in task order, or nil when the item
// carries no labels to match its checkboxes.
func (t Item) openSubtaskLabels() []string {
	if len(t.SubtaskLabels) != len(t.Subtasks) {
		return nil
	}
	var open []string
	for i, done := range t.Subtasks {
		if !done {
			open = append(open, t.SubtaskLabels[i])
		}
	}
	return open
}

func taskQueueExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect task queue %s: %w", path, err)
	}
	return true, nil
}

// subtaskRe matches a markdown checkbox list item (a subtask) and captures its marker.
// It allows leading indentation so nested steps still count; the marker is one char.
var subtaskRe = regexp.MustCompile(`^[ \t]*[-*] \[(.)\] `)

// SplitFrontmatter separates a leading `---` … `---` YAML-ish header from the body.
// It parses only flat `key: value` lines (enough for id/title/updated/priority/waits_on/not_before);
// comment (`#`) and blank lines are skipped. With no well-formed header, all of content
// is the body and fields is empty.
func SplitFrontmatter(content string) (fields map[string]string, body string) {
	lines, body, _ := frontmatterLines(content)
	return frontmatterFields(lines), body
}

func frontmatterFields(lines []string) map[string]string {
	fields := map[string]string{}
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if k, v, ok := strings.Cut(t, ":"); ok {
			fields[strings.TrimSpace(k)] = unquoteScalar(strings.TrimSpace(v))
		}
	}
	return fields
}

// FrontmatterList reads a list-valued frontmatter field in the three shapes a task file uses: a
// YAML flow list (`paths: [a, b]`), a block list (`paths:` followed by `- a` lines), and the bare
// space- or comma-separated scalar (`paths: a b`). Items are unquoted; a missing field yields nil.
func FrontmatterList(content, key string) []string {
	lines, _, _ := frontmatterLines(content)
	return frontmatterList(lines, key)
}

func frontmatterList(lines []string, key string) []string {
	var items []string
	add := func(item string) {
		if item = unquoteScalar(strings.TrimSpace(item)); item != "" {
			items = append(items, item)
		}
	}
	for i, l := range lines {
		k, v, found := strings.Cut(strings.TrimSpace(l), ":")
		if !found || strings.TrimSpace(k) != key {
			continue
		}
		v = strings.TrimSpace(v)
		switch {
		case v == "":
			for _, next := range lines[i+1:] {
				n := strings.TrimSpace(next)
				if !strings.HasPrefix(n, "-") {
					break
				}
				add(strings.TrimPrefix(n, "-"))
			}
		case strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]"):
			for _, part := range strings.Split(v[1:len(v)-1], ",") {
				add(part)
			}
		default:
			for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
				add(part)
			}
		}
		return items
	}
	return nil
}

// frontmatterLines returns the lines between the leading `---` fences and the body after them.
// The frontmatter is the first fence — but `coop tasks add` seeds task.md with a leading
// `<!-- … -->` header (and a hand-written file may have blank lines) before it, so skip those
// first. Without this a seeded task's title/labels/status field would go unparsed.
func frontmatterLines(content string) (lines []string, body string, ok bool) {
	all := strings.Split(content, "\n")
	start, end, ok := frontmatterFences(all)
	if !ok {
		return nil, strings.TrimPrefix(content, utf8BOM), false
	}
	// Slice off the header without copying the whole body.
	for range end + 1 {
		_, content, _ = strings.Cut(content, "\n")
	}
	return all[start+1 : end], content, true
}

// frontmatterFences finds the indexes of the opening and closing `---` lines frontmatterLines reads
// between, so a writer edits exactly the block a reader parses. A byte order mark an editor wrote is
// no part of the first line; a writer keeps it with that line.
func frontmatterFences(all []string) (start, end int, ok bool) {
	if first, marked := strings.CutPrefix(all[0], utf8BOM); marked {
		all = slices.Clone(all)
		all[0] = first
	}
	start = 0
	for start < len(all) && strings.TrimSpace(all[start]) == "" {
		start++
	}
	if start < len(all) && strings.HasPrefix(strings.TrimSpace(all[start]), "<!--") {
		for start < len(all) {
			closed := strings.Contains(all[start], "-->")
			start++
			if closed {
				break
			}
		}
		for start < len(all) && strings.TrimSpace(all[start]) == "" {
			start++
		}
	}
	if start >= len(all) || strings.TrimSpace(all[start]) != "---" {
		return 0, 0, false
	}
	for i := start + 1; i < len(all); i++ {
		if strings.TrimSpace(all[i]) == "---" {
			return start, i, true
		}
	}
	return 0, 0, false // no closing fence — treat the whole thing as body
}

// unquoteScalar strips a YAML scalar's surrounding quotes. A title that opens with a flow
// indicator — `title: "[DEAD] …"` — MUST be quoted in the frontmatter, so the raw value arrives
// with the quotes; return the text the author meant.
func unquoteScalar(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		if s, err := strconv.Unquote(v); err == nil { // handles \" \\ \n … for the common case
			return s
		}
		return v[1 : len(v)-1] // a malformed escape: at least drop the outer quotes
	}
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		return strings.ReplaceAll(v[1:len(v)-1], "''", "'") // YAML single-quote: '' is an escaped '
	}
	return v
}

// firstH1 returns the first level-1 markdown heading in body (outside code fences), or "".
func firstH1(body string) string {
	inFence := false
	for line := range strings.SplitSeq(body, "\n") {
		if fenceMarker(line) {
			inFence = !inFence
			continue
		}
		if !inFence && strings.HasPrefix(line, "# ") {
			return strings.TrimSpace(line[len("# "):])
		}
	}
	return ""
}

// scanSubtasks returns the body's subtask checkboxes (outside code fences) as done-flags and
// their labels, index for index. A marker of x/X counts as done; anything else (space, w, /, …)
// is not done.
func scanSubtasks(body string) (done []bool, labels []string) {
	items := ScanChecklist(body)
	done = make([]bool, 0, len(items))
	labels = make([]string, 0, len(items))
	for _, item := range items {
		done = append(done, item.Checked)
		labels = append(labels, item.Label)
	}
	return done, labels
}

// ChecklistItem is one subtask checkbox with the label that follows its marker.
type ChecklistItem struct {
	Label   string
	Checked bool
}

// ScanChecklist is scanSubtasks with the labels kept: the same lines, the same fence rule and
// the same done marker, so the labels line up one-to-one with Item.Subtasks and a checkpoint's
// subtask booleans. Labels are sanitized like titles, because task.md is agent-authored.
func ScanChecklist(body string) []ChecklistItem {
	var items []ChecklistItem
	inFence := false
	for line := range strings.SplitSeq(body, "\n") {
		if fenceMarker(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := subtaskRe.FindStringSubmatch(line); m != nil {
			items = append(items, ChecklistItem{
				Label:   sanitizeCell(strings.TrimSpace(line[len(m[0]):])),
				Checked: strings.EqualFold(m[1], "x"),
			})
		}
	}
	return items
}

// parseTaskFolder reads dir/task.md into an Item, with State set by the caller. It returns
// ok=false only when a real task folder has no task.md, so an ordinary stray folder is skipped;
// present but unsafe or unreadable metadata is an error.
func parseTaskFolder(dir, state string) (Item, bool, error) {
	root, err := OpenTaskMetadataRoot(dir)
	if err != nil {
		return Item{}, false, err
	}
	defer root.Close()
	return parseTaskFolderIn(root, dir, state)
}

// parseTaskFolderIn is parseTaskFolder for a task folder the caller already opened as root.
func parseTaskFolderIn(root *os.Root, dir, state string) (Item, bool, error) {
	item, _, ok, err := readTaskFolderIn(root, dir, state)
	return item, ok, err
}

// readTaskFolderIn is parseTaskFolderIn that also returns task.md's text.
func readTaskFolderIn(root *os.Root, dir, state string) (_ Item, text string, ok bool, _ error) {
	info, err := root.Lstat("task.md")
	if errors.Is(err, os.ErrNotExist) {
		return Item{}, "", false, nil
	} else if err != nil {
		return Item{}, "", false, fmt.Errorf("inspect task.md: %w", err)
	}
	modified := info.ModTime()
	data, err := ReadTaskMetadataFile(root, "task.md")
	if err != nil {
		return Item{}, "", false, fmt.Errorf("read task.md: %w", err)
	}
	lines, body, _ := frontmatterLines(string(data))
	fields := frontmatterFields(lines)
	id := filepath.Base(dir)
	title := fields["title"]
	if title == "" {
		title = firstH1(body)
	}
	if title == "" {
		title = id
	}
	title = sanitizeCell(title) // task.md can be agent-authored — keep control chars/ANSI out of output
	hasDecision := false
	if info, err := root.Lstat("decision.md"); err == nil {
		if info.ModTime().After(modified) {
			modified = info.ModTime()
		}
		if _, err := ReadTaskMetadataFile(root, "decision.md"); err != nil {
			return Item{}, "", false, fmt.Errorf("read decision.md: %w", err)
		}
		hasDecision = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return Item{}, "", false, fmt.Errorf("inspect decision.md: %w", err)
	}
	subtasks, labels := scanSubtasks(body)
	notBefore, _ := parseNotBefore(fields[notBeforeField]) // zero when it does not parse: see Item.NotBefore
	updated, err := time.Parse(time.RFC3339, fields["updated"])
	if err != nil {
		updated = modified
	}
	var taskLabels []string
	for _, label := range frontmatterList(lines, "labels") {
		if label = sanitizeCell(label); label != "" {
			taskLabels = append(taskLabels, label)
		}
	}
	return Item{
		ID:            id,
		Title:         title,
		State:         state,
		Dir:           dir,
		Subtasks:      subtasks,
		SubtaskLabels: labels,
		HasDecision:   hasDecision,
		Priority:      fields["priority"],
		Rank:          parseRank(fields[rankField]),
		Labels:        taskLabels,
		Updated:       updated,
		WaitsOn:       sanitizeCell(strings.TrimSpace(fields[waitsOnField])),
		NeedsHost:     sanitizeCell(strings.TrimSpace(fields[needsHostField])),
		NotBefore:     notBefore,
	}, string(data), true, nil
}

// ReadTaskTree enumerates every task folder under root's state directories, sorted by
// state (lifecycle order) then ID, so callers get a stable ordering. A missing state
// dir is simply empty. root is typically <repo>/.agent/tasks.
func ReadTaskTree(root string) ([]Item, error) { return readTaskTree(root) }

// ReadOpenTaskTree is ReadTaskTree with each done task known by its folder alone: its ID, State and
// Dir, and its ID as its Title. The archive only grows, so a reader that needs no more of a done task
// (a listing, a lookup, a wait, the loop's next pick) opens no archived task.md; ParsedTask reads one.
func ReadOpenTaskTree(root string) ([]Item, error) { return readTaskTree(root, StateDone) }

func (c *TaskCounts) count(state string) {
	switch state {
	case StateTodo:
		c.Todo++
	case StateInProgress:
		c.Doing++
	case StateBlocked:
		c.Blocked++
	case StateDone:
		c.Done++
	}
}

// CountTasks tallies the queues by state from folder names alone, the counts ReadTaskTree gives
// without reading any task.md.
func CountTasks(hosts []string) (TaskCounts, error) { return countStates(hosts, TaskStates) }

// CountOpenTasks is CountTasks without the archive, which it never lists, so Done stays 0: coop
// prompt runs it on every shell prompt, and shows no done tasks.
func CountOpenTasks(hosts []string) (TaskCounts, error) {
	return countStates(hosts, []string{StateTodo, StateInProgress, StateBlocked})
}

func countStates(hosts, states []string) (TaskCounts, error) {
	var total TaskCounts
	for _, h := range hosts {
		items, err := readTree(h, states, states, false)
		if err != nil {
			return TaskCounts{}, err
		}
		for i := range items {
			total.count(items[i].State)
		}
	}
	return total, nil
}

// ParsedTask is t read in full: t itself when it already was, else its folder's task.md parsed.
func ParsedTask(t Item) (Item, error) {
	if !t.skimmed {
		return t, nil
	}
	full, ok, err := parseTaskFolder(t.Dir, t.State)
	if err == nil && !ok {
		err = os.ErrNotExist
	}
	if err != nil {
		return Item{}, fmt.Errorf("read task %s/%s: %w", t.State, t.ID, err)
	}
	return full, nil
}

// readTaskTree reads the queue at root, knowing the tasks in the skim states by folder alone.
func readTaskTree(root string, skim ...string) ([]Item, error) {
	return readTree(root, TaskStates, skim, false)
}

// readTaskTreeWithInstances also reads each task's identity while its folder is open.
func readTaskTreeWithInstances(root string) ([]Item, error) {
	return readTree(root, TaskStates, nil, true)
}

// readTree reads the tasks in the given states, listed in lifecycle order.
func readTree(root string, states, skim []string, instances bool) ([]Item, error) {
	for attempt := 0; attempt < 3; attempt++ {
		items, retry, err := readTaskTreeOnce(root, states, skim, instances)
		if err != nil || !retry {
			return items, err
		}
	}
	return nil, fmt.Errorf("task queue %s kept changing while it was read; retry", root)
}

// ReadTaskTreeBelow is ReadTaskTree for a queue inside top, a folder a running box mounts and can
// change anything in: the in-box task tool reads its queues this way, and the loop checks them with
// it at startup. It reads the queue at root only when every folder from top down to root is a real
// folder (requireRealFolders): a box that swapped one for a link, a fork's assignment folder or
// .agent, would otherwise have the tool list another project's tasks, and a subproject folder that
// is a link leads there too. ReadTaskTree itself refuses a link only at the queue root and below.
func ReadTaskTreeBelow(top, root string) ([]Item, error) {
	if err := requireRealFolders(top, root); err != nil {
		return nil, fmt.Errorf("refusing task queue %s: %w", root, err)
	}
	return ReadTaskTree(root)
}

// ReadOpenTaskTreeBelow is ReadOpenTaskTree with ReadTaskTreeBelow's check of the folders above root.
func ReadOpenTaskTreeBelow(top, root string) ([]Item, error) {
	if err := requireRealFolders(top, root); err != nil {
		return nil, fmt.Errorf("refusing task queue %s: %w", root, err)
	}
	return ReadOpenTaskTree(root)
}

// FindTaskByID is exactTask for a queue inside top, with ReadTaskTreeBelow's check that every
// folder from top down to root is a real folder. It opens only <root>/<state>/<id> in each state
// and lists the names in the task's state folder, so a box tool that names one task reads no other
// task, and it still refuses an id found in two states or under another letter case.
func FindTaskByID(top, root, id string) (Item, bool, error) {
	if err := requireRealFolders(top, root); err != nil {
		return Item{}, false, fmt.Errorf("refusing task queue %s: %w", root, err)
	}
	return exactTask(root, id)
}

// TaskTreeReads reports how many whole-queue reads this process has made, so a test in another
// package can show that a lookup by id reads no whole queue.
func TaskTreeReads() int64 { return taskTreeReads.Load() }

// readStateEntries lists folder, a state folder opened as a real folder.
func readStateEntries(folder *os.Root) ([]os.DirEntry, error) {
	dir, err := folder.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, err
}

// parseTaskEntry reads the task folder name inside the open state folder. Opening it from that
// handle, not by path, also finds the task in the same state folder the listing came from, and
// skips re-opening the queue and the state folder for each archived task, which made a read of
// 1,300 tasks take about twice as long.
func parseTaskEntry(folder *os.Root, stateDir, name, state string) (Item, bool, error) {
	root, err := openRealSubroot(folder, name)
	if err != nil {
		return Item{}, false, err
	}
	defer root.Close()
	return parseTaskFolderIn(root, filepath.Join(stateDir, name), state)
}

// readInstance keeps the identity and periods read through one open task folder.
type readInstance struct {
	states     []StatePeriod
	blocks     []BlockedPeriod
	taskID     string
	generation TaskGeneration
	err        error
}

// parseTaskEntryWithInstance is parseTaskEntry that also reads the task's identity and its log
// through the same open folder, with the checks taskInstanceAt and taskPeriods make. A snapshot opened every task folder a
// second time for it, which was a third of a first read of a large archive.
func parseTaskEntryWithInstance(folder *os.Root, stateDir, name, state string) (Item, bool, error) {
	root, err := openRealSubroot(folder, name)
	if err != nil {
		return Item{}, false, err
	}
	defer root.Close()
	item, ok, err := parseTaskFolderIn(root, filepath.Join(stateDir, name), state)
	if err != nil || !ok {
		return item, ok, err
	}
	read := &readInstance{}
	if task, err := readTaskIdentityIn(root); err != nil {
		read.err = err
	} else if info, err := root.Stat("."); err != nil {
		// openRealSubroot checked that this is the real folder it named, not a link.
		read.err = err
	} else {
		read.taskID = task.ID
		read.generation, read.err = folderGeneration(item.Dir, info)
	}
	item.instance = read
	read.states, read.blocks = taskPeriodsIn(root, item)
	return item, ok, nil
}

// taskTreeReads counts whole-tree reads. A queue keeps every archived task, so a read costs a few
// file calls per task; the tests hold a project snapshot to one read per queue with it.
var taskTreeReads atomic.Int64

func readTaskTreeOnce(root string, states, skim []string, instances bool) ([]Item, bool, error) {
	taskTreeReads.Add(1)
	var items []Item
	info, err := lstatTaskPath(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("inspect task queue %s: %w", root, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("task queue %s is not a real directory", root)
	}
	// One handle for the whole read: a state folder is found in it, never by name again.
	queue, err := openQueueRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open task queue %s: %w", root, err)
	}
	defer queue.Close()
	// The four ReadDir calls below aren't one atomic snapshot, so a task being moved between state
	// dirs (an os.Rename) can be read in BOTH — once in the source dir, once in the destination.
	// Dedup by id, keeping the first (lifecycle-earliest) occurrence, so a torn read can't inflate
	// the counts (coop tasks watch) or flash a false "✓ done" as the last task finishes. A
	// PERSISTENT duplicate (a copy mistake, not a rename in flight) is an error: no caller may pick
	// one copy as lifecycle authority. The second look below still tolerates an atomic move that
	// completed while the four directories were scanned.
	seen := map[string]string{}
	duplicates := map[string][]string{}
	for _, state := range states {
		stateDir := filepath.Join(root, state)
		info, err := queue.Lstat(state)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("inspect lifecycle state %s: %w", stateDir, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, false, fmt.Errorf("lifecycle state %s is not a real directory", stateDir)
		}
		folder, err := openRealSubroot(queue, state)
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("read lifecycle state %s: %w", stateDir, err)
		}
		var retry bool
		items, retry, err = readStateFolder(items, folder, stateDir, state, slices.Contains(skim, state), instances, seen, duplicates)
		folder.Close()
		if err != nil || retry {
			return nil, retry, err
		}
	}
	for id, states := range duplicates {
		var still []string
		for _, state := range states {
			_, err := queue.Lstat(filepath.Join(state, id, "task.md"))
			if err == nil {
				still = append(still, state)
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, false, fmt.Errorf("recheck duplicate task %s in %s: %w", id, state, err)
			}
		}
		if len(still) > 1 {
			return nil, false, fmt.Errorf("task %s exists in multiple lifecycle states: %s", id, strings.Join(still, ", "))
		}
		if len(still) != len(states) {
			return nil, true, nil
		}
	}
	// states is in lifecycle order and readStateEntries sorts each state by ID.
	return items, false, nil
}

// readOneTask is readTaskTreeOnce for one id: the same queue and state-folder checks, then a look
// for <state>/<id> in each state instead of a parse of every folder. An id found in two states is
// the same error the whole read gives, after the same second look that tolerates a move in flight.
func readOneTask(root, id string) (Item, bool, bool, error) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return Item{}, false, false, nil // never a folder name in a state folder
	}
	info, err := lstatTaskPath(root)
	if errors.Is(err, os.ErrNotExist) {
		return Item{}, false, false, nil
	}
	if err != nil {
		return Item{}, false, false, fmt.Errorf("inspect task queue %s: %w", root, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Item{}, false, false, fmt.Errorf("task queue %s is not a real directory", root)
	}
	queue, err := openQueueRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return Item{}, false, true, nil
	}
	if err != nil {
		return Item{}, false, false, fmt.Errorf("open task queue %s: %w", root, err)
	}
	defer queue.Close()
	var found []Item
	for _, state := range TaskStates {
		stateDir := filepath.Join(root, state)
		info, err := queue.Lstat(state)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Item{}, false, false, fmt.Errorf("inspect lifecycle state %s: %w", stateDir, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return Item{}, false, false, fmt.Errorf("lifecycle state %s is not a real directory", stateDir)
		}
		folder, err := openRealSubroot(queue, state)
		if errors.Is(err, os.ErrNotExist) {
			return Item{}, false, true, nil
		}
		if err != nil {
			return Item{}, false, false, fmt.Errorf("read lifecycle state %s: %w", stateDir, err)
		}
		item, ok, err := lookupTaskEntry(folder, stateDir, id, state)
		folder.Close()
		if errors.Is(err, os.ErrNotExist) {
			return Item{}, false, true, nil
		}
		if err != nil {
			return Item{}, false, false, err
		}
		if ok {
			found = append(found, item)
		}
	}
	switch len(found) {
	case 0:
		return Item{}, false, false, nil
	case 1:
		return found[0], true, false, nil
	}
	var still []string
	for _, item := range found {
		_, err := queue.Lstat(filepath.Join(item.State, id, "task.md"))
		if err == nil {
			still = append(still, item.State)
		} else if !errors.Is(err, os.ErrNotExist) {
			return Item{}, false, false, fmt.Errorf("recheck duplicate task %s in %s: %w", id, item.State, err)
		}
	}
	if len(still) > 1 {
		return Item{}, false, false, fmt.Errorf("task %s exists in multiple lifecycle states: %s", id, strings.Join(still, ", "))
	}
	return Item{}, false, true, nil
}

// lookupTaskEntry is readStateFolder's handling of one entry, for the entry named id: absent or a
// stray regular file is no task, anything else that is not a real folder is refused.
func lookupTaskEntry(folder *os.Root, stateDir, id, state string) (Item, bool, error) {
	info, err := folder.Lstat(id)
	if errors.Is(err, os.ErrNotExist) {
		return Item{}, false, nil
	}
	if err != nil {
		return Item{}, false, fmt.Errorf("read task %s/%s: %w", state, id, err)
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			return Item{}, false, nil
		}
		return Item{}, false, fmt.Errorf("task entry %s is not a real directory", filepath.Join(stateDir, id))
	}
	item, ok, err := parseTaskEntry(folder, stateDir, id, state)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Item{}, false, fmt.Errorf("read task %s/%s: %w", state, id, err)
	}
	return item, ok, err
}

// skimTaskEntry is parseTaskEntry from the folder alone: a task whose task.md is there, known by its
// ID. ErrNotExist is a folder that moved away, as parseTaskEntry reports it.
func skimTaskEntry(folder *os.Root, stateDir, name, state string) (Item, bool, error) {
	if _, err := folder.Lstat(filepath.Join(name, "task.md")); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Item{}, false, err
		}
		if _, err := folder.Lstat(name); err != nil {
			return Item{}, false, err
		}
		return Item{}, false, nil // a folder with no task.md is no task
	}
	return Item{ID: name, Title: name, State: state, Dir: filepath.Join(stateDir, name), skimmed: true}, true, nil
}

// readStateFolder parses every task folder in one open state folder, recording ids in seen and
// a second sighting in duplicates. retry reports a folder that moved away mid-read. With skim it
// only checks that each folder holds a task.md, all a parse needs to count it as a task.
func readStateFolder(items []Item, folder *os.Root, stateDir, state string, skim, instances bool, seen map[string]string, duplicates map[string][]string) ([]Item, bool, error) {
	entries, err := readStateEntries(folder)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read lifecycle state %s: %w", stateDir, err)
	}
	parse := parseTaskEntry
	if skim {
		parse = skimTaskEntry
	} else if state == StateDone && keepArchived.Load() {
		parse = parseArchivedEntry
	} else if instances {
		parse = parseTaskEntryWithInstance
	}
	// A cold archive can mean thousands of independent reads. Keep the
	// work bounded and consume results in directory order, including
	// failures and retries for a task that moved during the read.
	type result struct {
		item Item
		ok   bool
		err  error
	}
	items = slices.Grow(items, len(entries))
	const batchSize = 128
	parallel := state == StateDone && len(entries) >= 64
	var results []result
	if parallel {
		results = make([]result, min(len(entries), batchSize))
	}
	for batch := range slices.Chunk(entries, batchSize) {
		if parallel {
			var readers sync.WaitGroup
			const workers = 4
			for start := range workers {
				readers.Go(func() {
					for i := start; i < len(batch); i += workers {
						if batch[i].IsDir() {
							r := &results[i]
							r.item, r.ok, r.err = parse(folder, stateDir, batch[i].Name(), state)
						}
					}
				})
			}
			readers.Wait()
		}
		for i, e := range batch {
			if !e.IsDir() {
				if e.Type().IsRegular() {
					// A stray regular file (a Finder .DS_Store from browsing the queue, an editor swap
					// file) cannot redirect lifecycle authority the way a symlink can, so it must not
					// hide the whole queue; `coop tasks lint` names the non-dotfile ones as misplaced work.
					continue
				}
				return nil, false, fmt.Errorf("task entry %s is not a real directory", filepath.Join(stateDir, e.Name()))
			}
			var t Item
			var ok bool
			if results == nil {
				t, ok, err = parse(folder, stateDir, e.Name(), state)
			} else {
				r := results[i]
				t, ok, err = r.item, r.ok, r.err
			}
			if errors.Is(err, os.ErrNotExist) {
				return nil, true, nil
			}
			if err != nil {
				return nil, false, fmt.Errorf("read task %s/%s: %w", state, e.Name(), err)
			}
			if !ok {
				continue
			}
			if first, exists := seen[t.ID]; exists {
				if len(duplicates[t.ID]) == 0 {
					duplicates[t.ID] = append(duplicates[t.ID], first)
				}
				duplicates[t.ID] = append(duplicates[t.ID], state)
			} else {
				seen[t.ID] = state
				items = append(items, t)
			}
		}
	}
	return items, false, nil
}

// eachArchived calls read for each of items, a few at a time, since an archive holds thousands of
// tasks that are read independently. It returns the error of the first item, in order, that has one.
func eachArchived(items []Item, read func(i int, task Item) error) error {
	errs := make([]error, len(items))
	var readers sync.WaitGroup
	const workers = 4
	for start := range workers {
		readers.Go(func() {
			for i := start; i < len(items); i += workers {
				errs[i] = read(i, items[i])
			}
		})
	}
	readers.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// ReadBacklog enumerates the task folders under root's xx_backlog/, sorted by id. It reads ONE state
// dir — unlike ReadTaskTree, which walks the four lifecycle states and deliberately skips backlog —
// so it's the only path that surfaces backlog items (the `coop backlog` commands). A missing dir is
// simply empty. No cross-state dedup is needed: a backlog item lives only here until it's promoted
// (an atomic os.Rename out), so it can't be read in two states at once.
func ReadBacklog(root string) ([]Item, error) {
	var items []Item
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect task queue %s: %w", root, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("task queue %s is not a real directory", root)
	}
	backlog := filepath.Join(root, StateBacklog)
	info, err = os.Lstat(backlog)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect backlog %s: %w", backlog, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("backlog %s is not a real directory", backlog)
	}
	entries, err := os.ReadDir(backlog)
	if err != nil {
		return nil, fmt.Errorf("read backlog %s: %w", backlog, err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			if e.Type().IsRegular() {
				continue // same as the lifecycle dirs: a stray file cannot redirect authority
			}
			return nil, fmt.Errorf("backlog entry %s is not a real directory", filepath.Join(backlog, e.Name()))
		}
		t, ok, err := parseTaskFolder(filepath.Join(backlog, e.Name()), StateBacklog)
		if errors.Is(err, os.ErrNotExist) {
			continue // promotion is one atomic rename out of the backlog
		}
		if err != nil {
			return nil, fmt.Errorf("read backlog item %s: %w", e.Name(), err)
		}
		if ok {
			items = append(items, t)
		}
	}
	return items, nil
}

// ScaffoldStateDirs creates the four task-state dirs (00_todo/10_in_progress/50_blocked/99_done)
// under root. The move-a-folder-between-states protocol relies on every target dir existing: a bare
// `mv 00_todo/x 10_in_progress/` with no 10_in_progress/ *renames* the task folder to a file called
// 10_in_progress, silently corrupting the queue. Canonical queue and one-task projection producers
// call this before any move (`coop init` scaffolds the same four its own way). Idempotent — MkdirAll
// on an existing dir is a no-op.
func ScaffoldStateDirs(root string) error {
	for _, st := range TaskStates {
		if err := os.MkdirAll(filepath.Join(root, st), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// StateLabel is a state's human-readable name with the on-disk sort prefix stripped
// ("00_todo" → "todo", "99_done" → "done"). Output uses it; filesystem paths use the
// dir name verbatim (so a path coop prints is one you can actually cd into).
func StateLabel(state string) string {
	if _, name, ok := strings.Cut(state, "_"); ok {
		return name
	}
	return state
}

// QueueCounts reads a task queue directory (.agent/tasks) and returns its counts and active
// task — the one seam the status and loop readers funnel through. A missing/empty dir
// reads as all-zero.
func QueueCounts(dir string) (TaskCounts, string, error) {
	items, err := ReadTaskTree(dir)
	if err != nil {
		return TaskCounts{}, "", err
	}
	counts, active := TaskTreeCounts(items)
	return counts, active, nil
}

// ForkReviewedTask is one done task of a fork's reviewed candidate: its folder in the fork's
// execution projection, and the project's own title for it.
type ForkReviewedTask struct {
	Item  Item
	Title string
}

// ForkReviewedTasks lists the done tasks of a fork's reviewed candidate, read through the generation
// registry, because a fork owns no copy of the .agent/tasks tree.
func ForkReviewedTasks(repo, name string) ([]ForkReviewedTask, error) {
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !ok {
		return nil, err
	}
	assignments, err := ForkAssignments(repo, identity)
	if err != nil {
		return nil, err
	}
	var found []ForkReviewedTask
	for _, assignment := range assignments {
		owner := assignment.Record.Fork
		if owner.Phase != ForkAssignmentReviewing && owner.Phase != ForkAssignmentReady {
			continue
		}
		item, ok, err := CurrentTask(owner.Projection, assignment.Item.ID)
		if err != nil {
			return nil, err
		}
		if ok && item.State == StateDone {
			found = append(found, ForkReviewedTask{Item: item, Title: assignment.Item.Title})
		}
	}
	return found, nil
}

// TaskScreenshots is the pictures in a task folder's screenshots/, as coop status --json lists them.
func TaskScreenshots(dir string) []string { return taskScreenshots(dir) }

// TaskArtifacts is the regular files under a task folder's artifacts/, as paths relative to it.
// Links are left out: one could name anything on the host.
func TaskArtifacts(dir string) []string {
	root := filepath.Join(dir, "artifacts")
	var files []string
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() {
			if rel, relErr := filepath.Rel(root, path); relErr == nil {
				files = append(files, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return files
}

// ForkTaskNote is what the worker of one task in a fork's reviewed candidate wrote in its log.md.
type ForkTaskNote struct {
	ID    string
	Title string // the project's own title for the task, never the fork's copy of it
	Notes string
}

// ForkTaskNotes reads the reviewed execution projections through the generation registry, because
// a fork owns no copy of the .agent/tasks tree. Every done task of the fork's candidate comes back
// with the last n lines of its log.md, oldest log first. A task whose log holds nothing past Coop's
// own template and notes is left out.
func ForkTaskNotes(repo, name string, n int) ([]ForkTaskNote, error) {
	reviewed, err := ForkReviewedTasks(repo, name)
	if err != nil {
		return nil, err
	}
	type notedTask struct {
		ForkTaskNote
		written time.Time
	}
	var found []notedTask
	for _, task := range reviewed {
		item := task.Item
		info, err := os.Lstat(filepath.Join(item.Dir, "log.md"))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		opened, err := OpenTaskMetadataRoot(item.Dir)
		if err != nil {
			continue
		}
		data, err := ReadTaskMetadataFile(opened, "log.md")
		_ = opened.Close()
		if err != nil {
			continue
		}
		if notes := workerNotes(string(data), n); notes != "" {
			found = append(found, notedTask{ForkTaskNote{ID: item.ID, Title: task.Title, Notes: notes}, info.ModTime()})
		}
	}
	slices.SortFunc(found, func(a, b notedTask) int {
		if byTime := a.written.Compare(b.written); byTime != 0 {
			return byTime
		}
		return strings.Compare(a.ID, b.ID)
	})
	notes := make([]ForkTaskNote, len(found))
	for i, task := range found {
		notes[i] = task.ForkTaskNote
	}
	return notes, nil
}

// workerNotes is the last n lines of a log.md without Coop's template comment and title line. It is
// empty when the log holds no entry past the template and the notes Coop writes itself.
func workerNotes(log string, n int) string {
	if !LogHasEntry(log) {
		return ""
	}
	body := strings.TrimSpace(withoutHTMLComments(log))
	if title, rest, _ := strings.Cut(body, "\n"); strings.HasPrefix(title, "# ") {
		body = strings.TrimSpace(rest)
	}
	// Timeline events must not take up the limited space for the worker's notes.
	lines := slices.DeleteFunc(strings.Split(body, "\n"), func(line string) bool {
		text, bullet := strings.CutPrefix(line, "- ")
		_, transition := parseStateNote(text)
		return bullet && transition
	})
	return lastLines(strings.TrimSpace(strings.Join(lines, "\n")), n)
}

// TaskTreeCounts tallies a task tree into the shared TaskCounts and returns the "active"
// task title — the first in_progress task, or failing that the todo task the loop claims next —
// so the status and loop views agree on what a queue is "working on".
func TaskTreeCounts(items []Item) (TaskCounts, string) {
	var c TaskCounts
	active, firstTodo := "", ""
	var next Item
	for _, t := range items {
		switch t.State {
		case StateTodo:
			c.Todo++
			if firstTodo == "" || byPriority(t, next) < 0 {
				firstTodo, next = t.Title, t
			}
		case StateInProgress:
			c.Doing++
			if active == "" {
				active = t.Title
			}
		case StateBlocked:
			c.Blocked++
		case StateDone:
			c.Done++
		}
	}
	if active == "" {
		active = firstTodo
	}
	return c, active
}

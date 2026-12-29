package tasks

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/AndrewDryga/coop/internal/prose"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop tasks edit` and the --priority/--label options of `coop tasks add`: the header lines a
// person or a program sets on a task without opening task.md. Only the priority:, labels: and
// updated: lines change; every other byte of the file stays as it was.

const (
	priorityField = "priority"
	labelsField   = "labels"
	labelLimit    = 64
)

// taskHeader is the optional frontmatter `add` writes with a new task.md, never after it, so no
// loop can take the task before its priority is set.
type taskHeader struct {
	notBefore string   // not_before as typed, or ""
	waitsOn   string   // waits_on, a task id CheckNewWaitsOn accepted, or ""
	priority  string   // high or low; "" or normal writes no line
	labels    []string // written as `labels: [a, b]`; nil keeps the template's line
}

func (h taskHeader) apply(content string) string {
	if h.notBefore != "" {
		content = withFrontmatterField(content, notBeforeField, h.notBefore)
	}
	if h.waitsOn != "" {
		content = withFrontmatterField(content, waitsOnField, h.waitsOn)
	}
	if h.priority != "" && h.priority != "normal" {
		content = withFrontmatterField(content, priorityField, h.priority)
	}
	if len(h.labels) > 0 {
		content = withLabels(content, h.labels)
	}
	return content
}

// validLabel is a label that reads back the same from a flow list: letters, digits and - _ . /,
// with no spaces, commas, brackets or quotes.
func validLabel(label string) bool {
	if label == "" || len(label) > labelLimit {
		return false
	}
	for _, r := range label {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_./", r) {
			return false
		}
	}
	return true
}

func invalidLabel(value, option, command, example string) error {
	return ui.InvalidOptionValue(value, option, command,
		fmt.Sprintf("Use letters, digits, and - _ . / only, at most %d bytes.", labelLimit), example)
}

func invalidPriority(value, command, allowed, example string) error {
	return ui.InvalidOptionValue(value, "--priority", command, "Use "+allowed+".", example)
}

// withLabels rewrites the labels: line of content's frontmatter as a flow list, dropping a block
// list's `- item` lines, or adds the line at the end of the frontmatter when there is none.
func withLabels(content string, labels []string) string {
	all := strings.Split(content, "\n")
	start, end, ok := frontmatterFences(all)
	if !ok {
		return content
	}
	items := make([]string, len(labels))
	for i, l := range labels {
		items[i] = l
		if !validLabel(l) { // a label written by hand keeps its text
			items[i] = strconv.Quote(l)
		}
	}
	line := labelsField + ": [" + strings.Join(items, ", ") + "]"
	out := append([]string{}, all[:start+1]...)
	lines := all[start+1 : end]
	written := false
	for i := 0; i < len(lines); i++ {
		k, v, found := strings.Cut(strings.TrimSpace(lines[i]), ":")
		if !found || strings.TrimSpace(k) != labelsField {
			out = append(out, lines[i])
			continue
		}
		if strings.TrimSpace(v) == "" {
			for i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "-") {
				i++
			}
		}
		if !written {
			out, written = append(out, line), true
		}
	}
	if !written {
		out = append(out, line)
	}
	return strings.Join(append(out, all[end:]...), "\n")
}

type editArgs struct {
	id          string
	priority    string // "" when not given
	add, remove []string
	next        string // --before or --after: the todo task this one moves next to
	after       bool   // next names the task it moves after
	waitsOn     string // --waits-on: the task this one must not start before
	noWaitsOn   bool   // --no-waits-on
	json        bool
}

const editUsage = "coop tasks edit <task-id> [--priority high|low|normal] [--before|--after <task-id>] [--label <name>]... [--no-label <name>]... [--waits-on <task-id>|--no-waits-on] [--json]"

var editOptions = []string{"--priority", "--before", "--after", "--label", "--no-label", "--waits-on", "--no-waits-on", "--json"}

func parseEditArgs(args []string) (editArgs, error) {
	const cmd = "coop tasks edit"
	var e editArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--json" {
			e.json = true
			continue
		}
		if a == "--no-waits-on" {
			if e.waitsOn != "" {
				return e, ui.ConflictingOptions("--waits-on", "--no-waits-on", cmd)
			}
			e.noWaitsOn = true
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if e.id != "" {
				return e, ui.UnexpectedArgument(a, cmd, editUsage)
			}
			e.id = a
			continue
		}
		flag, val, hasEq := strings.Cut(a, "=")
		if !slices.Contains(editOptions, flag) || flag == "--json" || flag == "--no-waits-on" {
			return e, ui.UnknownOptionAmong(a, cmd, editOptions)
		}
		example := "coop tasks edit login-retries " + flag + " " + map[string]string{"--priority": "high", "--before": "cache-warmup", "--after": "cache-warmup", "--label": "ui", "--no-label": "ui", "--waits-on": "cache-warmup"}[flag]
		if !hasEq {
			if i+1 >= len(args) {
				return e, ui.MissingOptionValue(flag, cmd, example)
			}
			i++
			val = args[i]
		}
		switch flag {
		case "--priority":
			if e.priority != "" {
				return e, ui.RepeatedOption(flag, cmd)
			}
			if !slices.Contains(taskPriorities, val) {
				return e, invalidPriority(val, cmd, "high, normal or low", example)
			}
			e.priority = val
		case "--before", "--after":
			if e.next != "" {
				return e, ui.ConflictingOptions("--before", "--after", cmd)
			}
			if strings.TrimSpace(val) == "" {
				return e, ui.MissingOptionValue(flag, cmd, example)
			}
			e.next, e.after = val, flag == "--after"
		case "--waits-on":
			if e.noWaitsOn {
				return e, ui.ConflictingOptions("--waits-on", "--no-waits-on", cmd)
			}
			if e.waitsOn != "" {
				return e, ui.RepeatedOption(flag, cmd)
			}
			if strings.TrimSpace(val) == "" {
				return e, ui.MissingOptionValue(flag, cmd, example)
			}
			e.waitsOn = val
		case "--label", "--no-label":
			if !validLabel(val) {
				return e, invalidLabel(val, flag, cmd, example)
			}
			if flag == "--label" {
				e.add = append(e.add, val)
			} else {
				e.remove = append(e.remove, val)
			}
		}
	}
	if e.id == "" {
		return e, ui.MissingArgument("task ID", cmd, editUsage)
	}
	if e.priority != "" && e.next != "" {
		return e, ui.ConflictingOptions("--priority", map[bool]string{false: "--before", true: "--after"}[e.after], cmd)
	}
	if e.priority == "" && e.next == "" && len(e.add) == 0 && len(e.remove) == 0 && e.waitsOn == "" && !e.noWaitsOn {
		return e, &ui.UsageError{
			Headline: fmt.Sprintf("Missing --priority, --before, --after, --label, --no-label, --waits-on or --no-waits-on for %q", cmd),
			Rows:     [][2]string{{"Usage:", editUsage}, {"Help:", ui.HelpCommand(cmd)}},
		}
	}
	for _, l := range e.add {
		if slices.Contains(e.remove, l) {
			return e, ui.ConflictingOptions("--label "+l, "--no-label "+l, cmd)
		}
	}
	return e, nil
}

// findEditableTask resolves id as the lifecycle commands do, and falls back to the backlog when no
// task matches, since an idea's priority and labels travel with it when it is promoted.
func findEditableTask(root, id string, items []Item) (Item, error) {
	if len(bestMatches(items, id)) == 0 {
		if ideas, err := ReadBacklog(root); err == nil && len(bestMatches(ideas, id)) > 0 {
			return MatchTask(ideas, id, "coop backlog")
		}
	}
	return MatchTask(items, id, "coop tasks")
}

// editQueueOf is the queue among rels that holds the task or idea id names, for a project with
// several queues: a task anywhere wins over an idea.
func editQueueOf(repo string, rels []string, id string) (string, error) {
	rel, err := queueOfTask(repo, rels, id)
	if err == nil {
		return rel, nil
	}
	for _, r := range rels {
		items, rerr := ReadOpenTaskTree(filepath.Join(repo, r))
		if rerr != nil || len(bestMatches(items, id)) > 0 {
			return "", err
		}
	}
	if idea, ierr := queueOfTaskWith(repo, rels, id, "coop backlog", ReadBacklog); ierr == nil {
		return idea, nil
	}
	return "", err
}

func tasksFolderEdit(root string, args []string) (int, error) {
	return tasksFolderEditAmong(root, []string{root}, args)
}

// tasksFolderEditAmong edits a task or idea of the queue at root. queues are all the project's, root
// included: a task may wait for one in any of them, as the loop reads a wait.
func tasksFolderEditAmong(root string, queues, args []string) (int, error) {
	e, err := parseEditArgs(args)
	if err != nil {
		return 2, err
	}
	items, err := ReadOpenTaskTree(root)
	if err != nil {
		return lookupExit(err), err
	}
	t, err := findEditableTask(root, e.id, items)
	if err != nil {
		return lookupExit(err), err
	}
	if t, err = ParsedTask(t); err != nil {
		return 1, err
	}
	// A finished task keeps its record. Its labels are how a person files it, so they alone
	// can still change.
	labelsOnly := (len(e.add) > 0 || len(e.remove) > 0) && e.priority == "" && e.next == "" && e.waitsOn == "" && !e.noWaitsOn
	if t.State == StateDone && !labelsOnly {
		return 1, ui.CommandFailed("Could not edit "+ui.SafeInline(t.ID), "Its state is done.")
	}
	on, waitNote, code, err := editWaitsOn(queues, items, t, e)
	if err != nil {
		return code, err
	}
	dir, err := OpenTaskMetadataRoot(t.Dir)
	if err != nil {
		return -1, err
	}
	defer dir.Close()
	data, err := ReadTaskMetadataFile(dir, "task.md")
	if err != nil {
		return -1, err
	}
	content := string(data)
	if _, _, ok := frontmatterLines(content); !ok {
		return 1, ui.CommandFailed("Could not edit "+ui.SafeInline(t.ID), "Its task.md has no frontmatter.",
			[2]string{"See it:", "coop tasks path " + ui.SafeInline(t.ID)})
	}
	edited := content
	if e.priority != "" {
		value := e.priority
		if value == "normal" {
			value = ""
		}
		// A rank orders a task among those of one priority; under a new one it has no place yet.
		if priorityRank(Item{Priority: value}) != priorityRank(t) {
			edited = withFrontmatterField(edited, rankField, "")
		}
		edited = withFrontmatterField(edited, priorityField, value)
	}
	var others []rankMove
	if e.next != "" {
		priority, rank, moves, code, err := rankNextTo(items, t, e.next, e.after)
		if err != nil {
			return code, err
		}
		edited = withFrontmatterField(edited, priorityField, priority)
		edited = withFrontmatterField(edited, rankField, strconv.Itoa(rank))
		others = moves
	}
	labels := FrontmatterList(content, labelsField)
	if len(e.add) > 0 || len(e.remove) > 0 {
		next := slices.DeleteFunc(slices.Clone(labels), func(l string) bool { return slices.Contains(e.remove, l) })
		for _, l := range e.add {
			if !slices.Contains(next, l) {
				next = append(next, l)
			}
		}
		if !slices.Equal(next, labels) {
			edited = withLabels(edited, next)
		}
		labels = next
	}
	if waitNote != "" {
		edited = withFrontmatterField(edited, waitsOnField, on)
	}
	// The wait's note follows task.md, and a note that cannot be written puts task.md back.
	var before map[string]taskMetadataSnapshot
	if waitNote != "" {
		if before, err = snapshotTaskMetadata(t.Dir, "task.md", "log.md"); err != nil {
			return -1, err
		}
	}
	if edited != content {
		edited = withFrontmatterField(edited, "updated", clock().Format(time.RFC3339))
		if err := AtomicWriteTaskFile(dir, "task.md", []byte(edited)); err != nil {
			return -1, err
		}
	}
	if waitNote != "" {
		if err := AppendTaskLogStrict(t.Dir, waitNote); err != nil {
			return -1, errors.Join(err, restoreTaskMetadata(t.Dir, before))
		}
	}
	// The moved task is written first. A task the loop claims meanwhile leaves todo, and its
	// rank no longer matters, so a folder that has gone is passed over.
	for _, move := range others {
		if err := writeRank(move.item, move.rank); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return -1, err
		}
	}
	if e.json {
		return 0, printEditedTask(t, edited, labels)
	}
	if t.State == StateBacklog {
		ui.OK("Updated idea: %s", t.Title)
	} else {
		ui.OK("Updated task: %s", t.Title)
	}
	return 0, nil
}

// editWaitsOn checks --waits-on and --no-waits-on as SetWaitsOn does, in the project's queues, for the
// person at the terminal or the program that runs the command. The other task is matched as --before
// matches one, a task of t's own queue (items) before an equal match in another, and task.md keeps its exact id. It returns the waits_on value and log.md note to
// write ("" when nothing changes), or the exit code and error of a refusal. It writes nothing.
func editWaitsOn(queues []string, items []Item, t Item, e editArgs) (string, string, int, error) {
	if e.waitsOn == "" && !e.noWaitsOn {
		return "", "", 0, nil
	}
	on := ""
	if e.waitsOn != "" {
		candidates, err := waitCandidates(queues, items, e.waitsOn)
		if err != nil {
			return "", "", 1, err
		}
		target, err := MatchTask(candidates, e.waitsOn, "coop tasks")
		if err != nil {
			return "", "", lookupExit(err), err
		}
		on = target.ID
	}
	by := JournalActor(captureClaimActor(realClaimActorProbe, os.Getppid(), ui.IsTerminal(os.Stdin), ClaimActor{}))
	note, err := waitsOnChange(queues, t, on, by)
	if err != nil {
		cause := err.Error()
		if !strings.HasPrefix(cause, t.ID) && (on == "" || !strings.HasPrefix(cause, on)) { // an id keeps its letters
			cause = prose.Start(cause)
		}
		return "", "", 1, ui.CommandFailed("Could not edit "+ui.SafeInline(t.ID), ui.SafeInline(cause)+".")
	}
	return on, note, 0, nil
}

// waitCandidates is the tasks id names best among the project's queues (matchRank), those of the
// task's own queue (items) alone when it holds one of them. An ID that several queues hold is there
// once; waitsOnChange then refuses it, as the loop would.
func waitCandidates(queues []string, items []Item, id string) ([]Item, error) {
	if len(queues) < 2 {
		return items, nil
	}
	own, all := map[string]bool{}, slices.Clone(items)
	for _, t := range items {
		own[t.ID] = true
	}
	seen := maps.Clone(own)
	for _, root := range queues {
		others, err := ReadOpenTaskTree(root)
		if err != nil {
			return nil, err
		}
		for _, t := range others {
			if !seen[t.ID] {
				seen[t.ID] = true
				all = append(all, t)
			}
		}
	}
	hits := bestMatches(all, id)
	if slices.ContainsFunc(hits, func(t Item) bool { return own[t.ID] }) {
		hits = slices.DeleteFunc(hits, func(t Item) bool { return !own[t.ID] })
	}
	return hits, nil
}

// rankMove is a rank: line one task's task.md needs.
type rankMove struct {
	item Item
	rank int
}

// rankNextTo places todo task t just before (or after) the todo task next names in t's queue. t
// takes that task's priority, and every todo task of that priority in the queue gets a rank: line
// that keeps the order they had, with t moved. It returns t's priority (as written, "" for normal)
// and rank, and the rank lines the other tasks need, or the exit code and error. It writes nothing.
func rankNextTo(items []Item, t Item, next string, after bool) (string, int, []rankMove, int, error) {
	failed := func(cause string, rows ...[2]string) error {
		return ui.CommandFailed("Could not move "+ui.SafeInline(t.ID), cause, rows...)
	}
	if t.State != StateTodo {
		return "", 0, nil, 1, failed("Only a todo task moves in the queue. Its state is " + StateLabel(t.State) + ".")
	}
	target, err := MatchTask(items, next, "coop tasks")
	if err != nil {
		return "", 0, nil, lookupExit(err), err
	}
	if target.ID == t.ID {
		return "", 0, nil, 1, failed("It cannot move next to itself.")
	}
	if target.State != StateTodo {
		return "", 0, nil, 1, failed(ui.SafeInline(target.ID) + " is " + StateLabel(target.State) + ", not todo.")
	}
	if queueOfItem(target) != queueOfItem(t) {
		return "", 0, nil, 1, failed(ui.SafeInline(target.ID) + " is in another queue.")
	}
	var group []Item
	for _, item := range items {
		if item.State == StateTodo && item.ID != t.ID && priorityRank(item) == priorityRank(target) {
			group = append(group, item)
		}
	}
	slices.SortStableFunc(group, byPriority)
	at := slices.IndexFunc(group, func(item Item) bool { return item.ID == target.ID })
	if after {
		at++
	}
	group = slices.Insert(group, at, t)
	var moves []rankMove
	for i, item := range group {
		if item.ID != t.ID && item.Rank != i+1 {
			moves = append(moves, rankMove{item, i + 1})
		}
	}
	return target.Priority, at + 1, moves, 0, nil
}

// writeRank sets one task's rank: line and keeps every other byte of its task.md. A task.md with no
// frontmatter is left alone: lint names that, and a rank cannot be read from it.
func writeRank(t Item, rank int) error {
	dir, err := OpenTaskMetadataRoot(t.Dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	data, err := ReadTaskMetadataFile(dir, "task.md")
	if err != nil {
		return err
	}
	if _, _, ok := frontmatterLines(string(data)); !ok {
		return nil
	}
	return AtomicWriteTaskFile(dir, "task.md", []byte(withFrontmatterField(string(data), rankField, strconv.Itoa(rank))))
}

// printEditedTask is coop tasks edit --json: the task's header as it now reads.
func printEditedTask(t Item, content string, labels []string) error {
	fields, _ := SplitFrontmatter(content)
	priority := cmp.Or(fields[priorityField], "normal")
	state := StateLabel(t.State)
	if labels == nil {
		labels = []string{}
	}
	body, err := json.MarshalIndent(struct {
		Version  int      `json:"version"`
		ID       string   `json:"id"`
		Path     string   `json:"path"`
		State    string   `json:"state"`
		Priority string   `json:"priority"`
		Labels   []string `json:"labels"`
		Rank     int      `json:"rank,omitempty"`
		WaitsOn  string   `json:"waits_on,omitempty"`
	}{1, t.ID, filepath.Join(t.Dir, "task.md"), state, priority, labels, parseRank(fields[rankField]), fields[waitsOnField]}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

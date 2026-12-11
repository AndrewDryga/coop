package tasks

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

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
	priority  string   // high or low; "" or normal writes no line
	labels    []string // written as `labels: [a, b]`; nil keeps the template's line
}

func (h taskHeader) apply(content string) string {
	if h.notBefore != "" {
		content = withFrontmatterField(content, notBeforeField, h.notBefore)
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
	json        bool
}

const editUsage = "coop tasks edit <task-id> [--priority high|low|normal] [--label <name>]... [--no-label <name>]... [--json]"

var editOptions = []string{"--priority", "--label", "--no-label", "--json"}

func parseEditArgs(args []string) (editArgs, error) {
	const cmd = "coop tasks edit"
	var e editArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--json" {
			e.json = true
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
		if !slices.Contains(editOptions, flag) || flag == "--json" {
			return e, unknownOptionErr(a, cmd, editOptions)
		}
		example := "coop tasks edit login-retries " + flag + " " + map[string]string{"--priority": "high", "--label": "ui", "--no-label": "ui"}[flag]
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
	if e.priority == "" && len(e.add) == 0 && len(e.remove) == 0 {
		return e, &ui.UsageError{
			Headline: fmt.Sprintf("Missing --priority, --label or --no-label for %q", cmd),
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
func findEditableTask(root, id string) (Item, error) {
	items, err := ReadTaskTree(root)
	if err != nil {
		return Item{}, err
	}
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
		items, rerr := ReadTaskTree(filepath.Join(repo, r))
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
	e, err := parseEditArgs(args)
	if err != nil {
		return 2, err
	}
	t, err := findEditableTask(root, e.id)
	if err != nil {
		return lookupExit(err), err
	}
	if t.State == StateDone {
		return 1, ui.CommandFailed("Could not edit "+ui.SafeInline(t.ID), "Its state is done.")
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
		edited = withFrontmatterField(edited, priorityField, value)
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
	if edited != content {
		edited = withFrontmatterField(edited, "updated", clock().Format(time.RFC3339))
		if err := AtomicWriteTaskFile(dir, "task.md", []byte(edited)); err != nil {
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
	}{1, t.ID, filepath.Join(t.Dir, "task.md"), state, priority, labels}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

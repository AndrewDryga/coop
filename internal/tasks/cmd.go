package tasks

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	osuser "os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/prose"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Folder-mode `coop tasks` subcommands. A task's state is its parent directory, so every
// transition is a folder move (atomic os.Rename) in gitignored local working state.
// Dispatched from CmdTasks when the resolved source is a .agent/tasks directory.

// taskArgSpec declares a structured subcommand's allowed flags and max positional count.
type taskArgSpec struct {
	flags  []string // the options this subcommand accepts, and the ones a correction may suggest
	maxPos int      // how many positionals it takes
	usage  string   // its syntax line, shown when an argument is missing or extra
}

// taskArgSpecs validates the structured `coop tasks` subcommands so an unsupported flag or a stray
// argument fails loudly instead of being silently ignored or mistaken for an id. add takes a
// free-form title that may start with "-"; block, claim, decisions, lease, park, rm and unblock
// parse their own grammar (free text, valued flags, sub-verbs or exclusive modes), so those
// commands are intentionally absent, and so is ls (parseListArgs).
var taskArgSpecs = map[string]taskArgSpec{
	"lint":    {nil, 0, "coop tasks lint"},
	"release": {nil, 1, "coop tasks release <task-id>"}, "path": {nil, 1, "coop tasks path <task-id>"},
	"done":   {[]string{"--force", "--from-fork"}, 1, "coop tasks done <task-id>"},
	"resume": {[]string{"--json"}, 1, resumeUsage},
}

// lsFlags are the flags `coop tasks ls` accepts besides --project, which CmdTasks takes first:
// --all (uncap the todo list and the done archive), a per-state filter and --label <label>. The
// filter flags name the lifecycle states (todo/in-progress/blocked/done); pass several to union
// them.
var lsFlags = []string{"--all", "--todo", "--in-progress", "--blocked", "--done", "--label"}

const lsUsage = "coop tasks ls [<text>] [<options>]"

// listRequest is what `coop tasks ls` was asked to show.
type listRequest struct {
	all   bool
	only  []string // the states to show, in lifecycle order; empty shows every state
	label string   // only tasks with this label, in any letter case
	text  string   // only tasks whose title or id holds this text, in any letter case
	scope string   // the --tasks or --project options that chose the queues, for the commands it prints
}

// parseListArgs reads `coop tasks ls` arguments: its flags and at most one text to match. The
// single-queue listing and the umbrella roll-up both parse with it, so both accept the same set.
func parseListArgs(args []string) (listRequest, error) {
	const command = "coop tasks ls"
	var r listRequest
	var states []string
	for i := 0; i < len(args); i++ {
		if v, n, ok, err := ui.FlagValue(args, i, "--label"); ok {
			if err != nil {
				return r, ui.MissingOptionValue("--label", command, command+" --label cli")
			}
			if r.label != "" {
				return r, ui.RepeatedOption("--label", command)
			}
			r.label, i = v, i+n-1
			continue
		}
		switch a := args[i]; {
		case a == "--all":
			r.all = true
		case lsStateFlags[a] != "":
			states = append(states, a)
		case strings.HasPrefix(a, "-") && a != "-":
			return r, unknownOptionErr(a, command, lsFlags)
		case r.text != "":
			return r, ui.UnexpectedArgument(a, command, lsUsage)
		default:
			r.text = a
		}
	}
	r.only = taskStateFilter(states)
	return r, nil
}

// filtered reports a label or text filter, which shows every match uncapped.
func (r listRequest) filtered() bool { return r.label != "" || r.text != "" }

// readsArchive reports a request that needs every done task's title and labels: to print them all,
// or to match them.
func (r listRequest) readsArchive() bool {
	return (r.all || r.filtered()) && (len(r.only) == 0 || slices.Contains(r.only, StateDone))
}

// readQueue reads the queue at root for this request. An archive it needs in full is read then, with
// the queue's folders open and several at a time, not one by one as each done task prints.
func (r listRequest) readQueue(root string) ([]Item, error) {
	if r.readsArchive() {
		if items, err := ReadTaskTree(root); err == nil {
			return items, nil
		}
		// A done task nobody can read must not hide the open ones: they print, and printTaskTree
		// reports it when it comes to that task.
	}
	return ReadOpenTaskTree(root)
}

// matches reports whether t passes the label and text filters. Tasks and backlog ideas share it.
func (r listRequest) matches(t Item) bool {
	if r.label != "" && !slices.ContainsFunc(t.Labels, func(l string) bool { return strings.EqualFold(l, r.label) }) {
		return false
	}
	text := strings.ToLower(r.text)
	return strings.Contains(strings.ToLower(t.Title), text) || strings.Contains(strings.ToLower(t.ID), text)
}

// noMatch is the note for a listing that shows nothing: "No blocked tasks labeled cli matching "auth"."
func (r listRequest) noMatch() string {
	note := "No"
	if len(r.only) > 0 {
		note += " " + filterLabel(r.only)
	}
	note += " tasks"
	if r.label != "" {
		note += " labeled " + ui.SafeInline(r.label)
	}
	if r.text != "" {
		note += fmt.Sprintf(" matching %q", r.text)
	}
	return note + "."
}

// lsStateFlags maps each ls filter flag to the lifecycle state it selects.
var lsStateFlags = map[string]string{
	"--todo":        StateTodo,
	"--in-progress": StateInProgress,
	"--blocked":     StateBlocked,
	"--done":        StateDone,
}

// taskStateFilter reads the --todo/--in-progress/--blocked/--done flags out of args into the set of
// states to show, in lifecycle order. Empty (no filter flag given) means "show every state".
func taskStateFilter(args []string) []string {
	want := map[string]bool{}
	for flag, state := range lsStateFlags {
		if slices.Contains(args, flag) {
			want[state] = true
		}
	}
	var states []string
	for _, state := range TaskStates { // emit in lifecycle order, deduped
		if want[state] {
			states = append(states, state)
		}
	}
	return states
}

// filterLabel names the filtered states for the "No <…> tasks." note when a filter matches nothing.
// It reads the states as a person writes them before a noun — "in-progress", not "in_progress".
func filterLabel(only []string) string {
	labels := make([]string, len(only))
	for i, s := range only {
		labels[i] = strings.ReplaceAll(StateLabel(s), "_", "-")
	}
	return strings.Join(labels, "/")
}

// validateArgs enforces a subcommand's grammar from its spec: any token starting with "-" must be
// one of its options, and at most spec.maxPos positionals are allowed. So `coop tasks ls --bogus` or
// `coop tasks release a b` is refused — naming the FIRST extra argument — rather than quietly doing
// the wrong thing. cmd is the command path without "coop".
func validateArgs(cmd string, args []string, spec taskArgSpec) error {
	pos := 0
	for _, a := range args {
		if strings.HasPrefix(a, "-") && a != "-" {
			if !slices.Contains(spec.flags, a) {
				return unknownOptionErr(a, "coop "+cmd, spec.flags)
			}
			continue
		}
		pos++
		if pos > spec.maxPos {
			return ui.UnexpectedArgument(a, "coop "+cmd, spec.usage)
		}
	}
	return nil
}

// CmdTasksFolder routes `coop tasks <sub>` against a folder-mode tree rooted at root
// (absolute path to .agent/tasks). No sub-command lists the tree.
func CmdTasksFolder(repo, root string, rest []string) (int, error) {
	code, err := cmdTasksFolder(repo, root, rest)
	if refusal := earlierForkRefusal(rest, err); refusal != nil {
		return 1, refusal
	}
	return code, err
}

// earlierForkRefusal draws the refusal of a command on a task that a fork was assigned on an earlier
// folder of it (staleClaimError), or returns nil for any other error. Deleting the fork ends that
// assignment, and nothing else does. Only the host commands name it: a box cannot run it.
func earlierForkRefusal(rest []string, err error) error {
	var stale *staleClaimError
	if !errors.As(err, &stale) || stale.record.Kind != TaskOwnerFork || stale.record.Fork == nil || len(rest) == 0 {
		return nil
	}
	verb, ok := earlierForkVerbs[rest[0]]
	if !ok {
		return nil
	}
	id, fork := ui.SafeInline(stale.record.TaskID), ui.SafeInline(stale.record.Fork.Fork.Name)
	return &drawnRefusal{
		usage: ui.CommandFailed("Could not "+verb+" "+id,
			"It was assigned to fork "+fork+" on an earlier folder of this task, since deleted or replaced.\n"+
				"That assignment ends only when fork "+fork+" is deleted.",
			[2]string{"Delete the fork:", "coop fork rm " + fork + " --force"}),
		err: err,
	}
}

// earlierForkVerbs are the commands that act on one task, with the word their refusal uses.
var earlierForkVerbs = map[string]string{
	"claim": "claim", "release": "release", "block": "block", "unblock": "unblock", "done": "complete",
	"rm": "delete", "lease": "lease", "park": "park", "reopen": "reopen", "resume": "resume",
}

func cmdTasksFolder(repo, root string, rest []string) (int, error) {
	sub := ""
	var args []string
	if len(rest) > 0 {
		sub = rest[0]
		args = rest[1:]
	}
	// Reject unsupported flags / stray arguments up front for the structured subcommands (see
	// taskArgSpecs); add/rm/unblock/decisions own their argument parsing.
	if spec, ok := taskArgSpecs[sub]; ok {
		if err := validateArgs("tasks "+sub, args, spec); err != nil {
			return 2, err
		}
	}
	switch sub {
	case "":
		return tasksFolderList(root, false) // bare `coop tasks` lists the queue (a useful default view; see rule)
	case "ls":
		r, err := parseListArgs(args)
		if err != nil {
			return 2, err
		}
		return listTasks(root, r)
	case "lint":
		return tasksFolderLint(root)
	case "add":
		return tasksFolderAddWithProject(root, args, StateTodo, "tasks add", repo)
	case "claim":
		return tasksFolderClaim(repo, root, args)
	case "release":
		return tasksFolderRelease(root, args)
	case "lease":
		return tasksFolderLease(root, args)
	case "block":
		return tasksFolderBlock(root, args)
	case "unblock":
		return tasksFolderUnblock(repo, root, args)
	case "park":
		return tasksFolderPark(root, args)
	case "done":
		id := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--force" || a == "--from-fork" })
		forceClose, fromFork, interactive := slices.Contains(args, "--force"), slices.Contains(args, "--from-fork"), stdinIsTerminal()
		if forceClose && !interactive {
			return 2, errForceCloseNeedsTerminal
		}
		if fromFork && !interactive {
			return 2, errFromForkNeedsTerminal
		}
		return tasksFolderMoveWith(root, id, StateDone, "done", claimOptions{
			actor:      captureClaimActor(realClaimActorProbe, os.Getppid(), interactive, ClaimActor{}),
			forceClose: forceClose,
			fromFork:   fromFork,
			project:    repo,
		})
	case "reopen":
		return tasksFolderReopen(repo, root, args)
	case "resume":
		return tasksFolderResume(repo, root, args)
	case "edit":
		return tasksFolderEdit(root, args)
	case "path":
		return tasksFolderPath(root, args)
	case "rm":
		return tasksFolderRemove(root, args)
	case "decisions":
		return tasksFolderDecisions(repo, root, args)
	default:
		return 2, unknownSubcommandErr("tasks", sub, TasksVerbs)
	}
}

// TasksVerbs are the canonical `coop tasks` subcommands (primary spellings, no aliases): the single
// source for the unknown-subcommand suggester and isTasksSubcommand, so the two can't drift. `watch`
// belongs here even though CmdTasks (not CmdTasksFolder) handles it — a mistype of it should suggest it.
var TasksVerbs = []string{"ls", "lint", "add", "claim", "release", "lease", "block", "unblock", "park", "done", "reopen", "resume", "edit", "watch", "queues", "path", "rm", "decisions"}

// isTasksSubcommand reports whether s names a `coop tasks` subcommand. CmdTasks uses it to catch
// `coop tasks --tasks <sub>`, where --tasks swallows the subcommand as a queue path.
func isTasksSubcommand(s string) bool {
	return slices.Contains(TasksVerbs, s)
}

// matchRank is how well id names the task t, the lower the better, or -1 when it does not: 0 its
// exact ID, 1 its ID or its slug (the ID without its date) in any case, 2 a part of its ID in any
// case. A lookup takes the tasks at the best rank any task has, so "idea" names 2026-11-06-idea even
// beside 2026-11-06-idea2, and "W", the title coop tasks ls shows, names 2026-11-06-w.
func matchRank(t Item, id string) int {
	switch {
	case t.ID == id:
		return 0
	case strings.EqualFold(t.ID, id) || strings.EqualFold(idSlug(t.ID), id):
		return 1
	case strings.Contains(strings.ToLower(t.ID), strings.ToLower(id)):
		return 2
	}
	return -1
}

// idSlug is a task ID without the date coop tasks add puts in front of it: 2026-11-06-idea is idea.
func idSlug(id string) string {
	const date = "2006-01-02"
	if len(id) > len(date)+1 && id[len(date)] == '-' {
		if _, err := time.Parse(date, id[:len(date)]); err == nil {
			return id[len(date)+1:]
		}
	}
	return id
}

// bestMatches is the items id names at the best rank any of them has (matchRank).
func bestMatches(items []Item, id string) []Item {
	best := -1
	var hits []Item
	for _, t := range items {
		switch rank := matchRank(t, id); {
		case rank < 0:
		case best < 0 || rank < best:
			best, hits = rank, []Item{t}
		case rank == best:
			hits = append(hits, t)
		}
	}
	return hits
}

// MatchTask resolves id against a set of task items: its exact ID or slug wins, ignoring case, else
// a unique part of an ID (so a slug fragment works); see matchRank. Ambiguous or absent is refused
// as rejected input (see lookupExit). listCmd names the command that lists this set ("coop tasks" /
// "coop backlog"), so the refusal points at the right listing. Shared by FindTask (the lifecycle
// tree) and findBacklogTask (xx_backlog).
func MatchTask(items []Item, id, listCmd string) (Item, error) {
	if id == "" {
		// An empty fragment would substring-match every task ("" is in everything); refuse it
		// instead of silently acting on the first/only one.
		return Item{}, taskLookupRefusal("Missing "+lookupNoun(listCmd)+" ID", listCmd)
	}
	hits := bestMatches(items, id)
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Item{}, taskLookupRefusal(fmt.Sprintf("No %s matching %q", lookupNoun(listCmd), id), listCmd)
	default:
		refusal := &ui.UsageError{
			Headline: fmt.Sprintf("%s match %q", ui.Count(len(hits), lookupNoun(listCmd)), id),
			Rows:     [][2]string{{"", "Use one of these IDs."}},
		}
		for _, h := range hits {
			refusal.Choices = append(refusal.Choices, ui.SafeInline(h.ID)) // a folder name can come from a box
		}
		return Item{}, refusal
	}
}

// lookupNoun is what the listing listCmd names holds: the backlog keeps ideas, the queue tasks.
func lookupNoun(listCmd string) string {
	if listCmd == "coop backlog" {
		return "idea"
	}
	return "task"
}

// taskLookupRefusal refuses an ID that names no task or idea, pointing at the listing that shows the IDs.
func taskLookupRefusal(headline, listCmd string) *ui.UsageError {
	label := "Tasks:"
	if listCmd == "coop backlog" {
		label = "Ideas:"
	}
	return &ui.UsageError{Headline: headline, Rows: [][2]string{{label, listCmd}}}
}

// lookupExit is the exit code for a task lookup that failed: 2 when the ID itself is the problem (it
// matches no task, or several), 1 when a queue could not be read.
func lookupExit(err error) int {
	var refused *ui.UsageError
	if errors.As(err, &refused) {
		return 2
	}
	return 1
}

// FindTask locates a task by ID across the lifecycle state dirs (see MatchTask). Backlog
// (xx_backlog) is deliberately NOT searched: it's off to the side, so the active id-commands
// (claim/done/…) can't accidentally act on an un-promoted idea. See findBacklogTask. A miss that
// names an idea there says so, with the command that promotes it.
func FindTask(root, id string) (Item, error) {
	// An exact ID opens only that task's folders, so the lookup costs the same with any number of
	// archived tasks. Anything else, and any doubt, takes the open read: it ranks a slug or a part of
	// an ID, which the archive's folder names answer too, and names the error.
	if item, ok, err := exactTask(root, id); ok && err == nil {
		return item, nil
	}
	items, err := ReadOpenTaskTree(root)
	if err != nil {
		return Item{}, err
	}
	if id != "" && len(bestMatches(items, id)) == 0 {
		if refusal := parkedIdeaRefusal(fmt.Sprintf("No task matching %q", id), []string{root}, id); refusal != nil {
			return Item{}, refusal
		}
	}
	t, err := MatchTask(items, id, "coop tasks")
	if err != nil {
		return Item{}, err
	}
	return ParsedTask(t)
}

// exactTask is the task whose folder is named exactly id, read alone (CurrentTask, which also refuses
// the id in two states), and the names in its state folder. The state folder must list the name as
// typed: a case-insensitive file system, as macOS has by default, opens a folder by any case of its
// name, or by another Unicode form of it, and the item would carry the typed name as its ID, so a
// folder found by another name is an error. The records that own a task (its lease, claim and
// receipt) are keyed by its ID, so a box tool given another case would pass a lease or a claim on
// the task, and a move would rename its folder to that case.
func exactTask(root, id string) (Item, bool, error) {
	var state string
	// A folder that moved to another state after CurrentTask found it is not listed either, so the
	// lookup is tried again, as CurrentTask and ReadTaskTree retry a task that kept moving.
	for attempt := 0; attempt < 3; attempt++ {
		item, ok, err := CurrentTask(root, id)
		if err != nil || !ok {
			return Item{}, false, err
		}
		listed, err := stateFolderLists(root, item.State, id)
		if err != nil {
			return Item{}, false, err
		}
		if listed {
			return item, true, nil
		}
		state = item.State
	}
	return Item{}, false, &inexactTaskNameError{state: state, id: id}
}

// inexactTaskNameError is exactTask's refusal of an id its state folder does not list as typed.
type inexactTaskNameError struct{ state, id string }

func (e *inexactTaskNameError) Error() string {
	return fmt.Sprintf("%s does not list task %s under that exact name", e.state, e.id)
}

// stateFolderLists reports whether the state folder of root lists name exactly.
func stateFolderLists(root, state, name string) (bool, error) {
	queue, err := openQueueRoot(root)
	if err != nil {
		return false, err
	}
	defer queue.Close()
	folder, err := openRealSubroot(queue, state)
	if err != nil {
		return false, err
	}
	defer folder.Close()
	dir, err := folder.Open(".")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	return slices.Contains(names, name), err
}

// parkedIdeaRefusal is the refusal of a task ID that names no task but names an idea in the backlog
// of one of roots, or nil when it names none: a parked task is an idea until it is promoted. A
// backlog that cannot be read gives no hint; the plain refusal still stands.
func parkedIdeaRefusal(headline string, roots []string, id string) *ui.UsageError {
	var ideas []Item
	for _, root := range roots {
		items, err := ReadBacklog(root)
		if err != nil {
			return nil
		}
		ideas = append(ideas, items...)
	}
	hits := bestMatches(ideas, id)
	switch len(hits) {
	case 0:
		return nil
	case 1:
		return &ui.UsageError{Headline: headline, Cause: hits[0].ID + " is an idea in the backlog.",
			Rows: [][2]string{{"Make it a task:", "coop backlog promote " + hits[0].ID}, {"Ideas:", "coop backlog"}}}
	}
	return &ui.UsageError{Headline: headline, Cause: fmt.Sprintf("It matches %d ideas in the backlog.", len(hits)),
		Rows: [][2]string{{"Ideas:", "coop backlog"}}}
}

// findBacklogTask locates a backlog item by ID under root's xx_backlog/ — the backlog analog of
// FindTask, so `coop backlog rm/promote` accept a slug fragment and error clearly on absent/ambiguous.
func findBacklogTask(root, id string) (Item, error) {
	items, err := ReadBacklog(root)
	if err != nil {
		return Item{}, err
	}
	return MatchTask(items, id, "coop backlog")
}

// slugify turns a title into a lowercase, hyphenated id fragment: runs of non-letter/digit
// become a single "-", trimmed, capped to keep folder names sane. Letters and digits are
// taken Unicode-wide (unicode.IsLetter/IsDigit), so a Cyrillic or CJK title yields a real
// slug instead of being dropped to "" — git and every modern filesystem store UTF-8 paths.
func slugify(s string) string {
	var b strings.Builder
	lastDash := true // suppress a leading dash
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	// Hard-cap the length for a sane folder name — a plain rune cut, NOT truncate (whose
	// "…" ellipsis has no place in a path); re-trim any dash left dangling at the cut.
	if r := []rune(slug); len(r) > 48 {
		slug = strings.Trim(string(r[:48]), "-")
	}
	return slug
}

// taskSection names the required sections shared by structured add flags and lint. Their initial
// text and checklist come from the selected queue's README template, not this list.
type taskSection struct{ heading, flag string }

var taskSections = []taskSection{
	{"Context", "context"},
	{"Acceptance criteria", "acceptance"},
	{"Approach", "approach"},
}

// addOptions are the options `coop tasks add` / `coop backlog add` accept, derived from the section
// flags that ARE the task shape — so a correction can never suggest a flag the parser would refuse.
var addOptions = func() []string {
	out := make([]string, 0, len(taskSections)+1)
	for _, s := range taskSections {
		out = append(out, "--"+s.flag)
	}
	return append(out, "--subtask", "--priority", "--label")
}()

// sectionsFilled reports whether every required section came from structured flags.
func sectionsFilled(values map[string]string) bool {
	for _, s := range taskSections {
		if strings.TrimSpace(values[s.heading]) == "" {
			return false
		}
	}
	return true
}

// newTaskFiles is the set of starter files `coop tasks add` writes into a new task folder: the
// required task.md plus a seeded log.md and state.md. log.md and state.md always open with an
// HTML-comment header that explains the file and shows its format, so the file is self-documenting
// yet renders clean once filled. task.md's header is the fill-me INSTRUCTION, so it's seeded only
// for the placeholder scaffold: a task that arrives already filled (structured `add` flags, an
// imported fork proposal) has nothing to replace, and the header would be the first thing its agent
// reads telling it to redo work that's done. The full reference with worked examples is
// .agent/tasks/README.md. decision.md is NOT seeded here — `block` writes it, since a pending
// decision is what moves a task to 50_blocked/ (and an unanswered decision.md on a todo task is a lint error).
// values/subtasks fill the body from structured `add` flags; pass nil/empty for the scaffold.
func newTaskFiles(template taskTemplate, id, title, now string, values map[string]string, subtasks []string) (map[string]string, error) {
	taskMD, err := template.render(id, title, now, values, subtasks)
	if err != nil {
		return nil, err
	}
	if !sectionsFilled(values) {
		taskMD = "<!-- Describe the work before changing code.\n" +
			"     Fill in the problem, completion criteria, approach and subtasks.\n" +
			"     If a decision prevents this, use this run's task tools to record the question\n" +
			"     and block the task. On the host: coop tasks block " + id + "\n" +
			"     Format and examples: .agent/tasks/README.md -->\n" + taskMD
	}
	return map[string]string{
		"task.md": taskMD,
		"log.md": "<!-- Append progress, decisions and problems here.\n" +
			"     Keep earlier entries. Put the latest resume summary in state.md. -->\n\n" +
			"# Log — " + title + "\n",
		"state.md": "<!-- Replace this short summary at each checkpoint so another session can continue.\n" +
			"     Keep the detailed history in log.md. -->\n\n" +
			"# State — " + title + "\n\n" +
			"**Status:** not started\n" +
			"**Done so far:** —\n" +
			"**Next action:** <the next concrete step>\n" +
			"**Traps:** <anything the next session needs to watch for, or —>\n",
	}, nil
}

// tasksFolderAddWithProject creates a task folder under root/state (StateTodo for `coop tasks add`,
// StateBacklog for `coop backlog add` — the two share every bit of parsing/validation). cmdLabel is
// the command as typed ("tasks add" / "backlog add"), so error and usage lines name the right
// command. project is the folder that owns the queue: a queue that does not exist yet is set up in
// it the way coop init would (see createTaskFolder).
func tasksFolderAddWithProject(root string, args []string, state, cmdLabel, project string) (int, error) {
	// Optional structured flags carve the title from the body: with any of
	// --context/--acceptance/--approach/--subtask the task is created FILLED and validated up front;
	// with none, it's the placeholder scaffold you edit. The flag names ARE the shape (taskSections).
	sectionByFlag := map[string]string{}
	for _, s := range taskSections {
		sectionByFlag[s.flag] = s.heading
	}
	// --json reports the new task for a program: its id, task.md and state, on stdout.
	asJSON := slices.Contains(args, "--json")
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == "--json" })
	var titleWords, subtasks []string
	values := map[string]string{}
	structured := false
	// --not-before is for a task only: an idea in the backlog has no start to hold back.
	options, notBefore := addOptions, ""
	var header taskHeader
	var startAt time.Time
	if state == StateTodo {
		options = append(slices.Clone(addOptions), "--not-before")
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			titleWords = append(titleWords, a)
			continue
		}
		flag, val, hasEq := strings.TrimPrefix(a, "--"), "", false
		if eq := strings.IndexByte(flag, '='); eq >= 0 {
			flag, val, hasEq = flag[:eq], flag[eq+1:], true
		}
		if !slices.Contains(options, "--"+flag) {
			return 2, unknownOptionErr(a, "coop "+cmdLabel, options)
		}
		example := `"<text>"`
		switch flag {
		case "not-before":
			example = notBeforeExample
		case "priority":
			example = "high"
		case "label":
			example = "ui"
		}
		example = fmt.Sprintf(`coop %s "Fix login retries" --%s %s`, cmdLabel, flag, example)
		if !hasEq {
			if i+1 >= len(args) {
				return 2, ui.MissingOptionValue("--"+flag, "coop "+cmdLabel, example)
			}
			i++
			val = args[i]
		}
		if flag == "not-before" {
			// The task waits for its time whether or not its text is filled in, so this is not one
			// of the text options that must come together.
			if notBefore != "" {
				return 2, ui.RepeatedOption("--not-before", "coop "+cmdLabel)
			}
			at, err := CheckNotBefore(val)
			if errors.Is(err, errNotBeforeFormat) {
				return 2, ui.InvalidOptionValue(val, "--not-before", "coop "+cmdLabel, "Use an RFC 3339 time: the date, the time with seconds, and a zone.", example)
			}
			// The example is a time still ahead, since the fixed one passes too.
			if err != nil {
				ahead := clock().Add(24 * time.Hour).UTC().Truncate(time.Hour).Format(time.RFC3339)
				return 2, ui.InvalidOptionValue(val, "--not-before", "coop "+cmdLabel,
					"co:op read it as "+startTime(at)+", which has already passed.\nUse a time that is still ahead, or leave the option out for a task that can start now.",
					fmt.Sprintf(`coop %s "Fix login retries" --not-before %s`, cmdLabel, ahead))
			}
			notBefore, startAt = val, at
			continue
		}
		// Priority and labels are header lines, not text, so they do not make the task structured.
		if flag == "priority" {
			if header.priority != "" {
				return 2, ui.RepeatedOption("--priority", "coop "+cmdLabel)
			}
			if val != "high" && val != "low" {
				return 2, invalidPriority(val, "coop "+cmdLabel, "high or low; leave the option out for normal", example)
			}
			header.priority = val
			continue
		}
		if flag == "label" {
			if !validLabel(val) {
				return 2, invalidLabel(val, "--label", "coop "+cmdLabel, example)
			}
			if !slices.Contains(header.labels, val) {
				header.labels = append(header.labels, val)
			}
			continue
		}
		heading := sectionByFlag[flag]
		structured = true
		if flag == "subtask" {
			subtasks = append(subtasks, val)
		} else if values[heading] != "" {
			// Repeated section flag (e.g. several --acceptance): ACCUMULATE, don't overwrite. A silent
			// last-wins would lose a multi-clause paste; paragraphs keep each clause under its heading.
			values[heading] += "\n\n" + val
		} else {
			values[heading] = val
		}
	}
	title := strings.TrimSpace(strings.Join(titleWords, " "))
	if title == "" {
		return 2, ui.MissingArgument("title", "coop "+cmdLabel, "coop "+cmdLabel+` "<title>"`)
	}
	slug := slugify(title)
	if slug == "" {
		return 2, &ui.UsageError{
			Headline: fmt.Sprintf("Invalid title for %q", "coop "+cmdLabel),
			Cause:    "Use at least one letter or digit. The task ID is made from the title's words.",
			Rows: [][2]string{
				{"Example:", "coop " + cmdLabel + ` "Fix login retries"`},
				{"Help:", ui.HelpCommand("coop " + cmdLabel)},
			},
		}
	}
	// Structured mode is all-or-nothing: every section flag must be given, so we never create a task
	// that's half-filled and half-<…>-placeholder. Omit all the flags to get the placeholder scaffold.
	if structured {
		var missing, every, usage []string
		for _, s := range taskSections {
			every = append(every, "--"+s.flag)
			usage = append(usage, "--"+s.flag+" <text>")
			if strings.TrimSpace(values[s.heading]) == "" {
				missing = append(missing, "--"+s.flag)
			}
		}
		if len(missing) > 0 {
			return 2, &ui.UsageError{
				Headline: fmt.Sprintf("Missing %s for %q", ui.List(missing, "and"), "coop "+cmdLabel),
				Cause: "If you use any text option, include " + ui.List(every, "and") + ".\n" +
					"Without the text options, co:op creates a template for you to fill in.",
				Rows: [][2]string{
					{"Usage:", "coop " + cmdLabel + ` "<title>" ` + strings.Join(usage, " ") + " [--subtask <text>...]"},
					{"Help:", ui.HelpCommand("coop " + cmdLabel)},
				},
			}
		}
	}
	header.notBefore = notBefore
	id, setup, err := createTaskFolder(project, root, state, newTaskID(slug), title, values, subtasks, header)
	if err != nil {
		if exists := (taskExistsError{}); errors.As(err, &exists) {
			return 1, exists.refusal(root, cmdLabel)
		}
		return -1, err
	}
	printQueueSetup(root, setup)
	if asJSON {
		return 0, printAddedTask(id, filepath.Join(root, state, id, "task.md"), state)
	}
	if state == StateBacklog {
		// A saved idea reports what was saved and where; only the unfilled scaffold asks for notes,
		// because only it has placeholders left to replace.
		ui.OK("Saved idea: %s", title)
		ui.Note("\n  %s", displayPath(filepath.Join(root, state, id, "task.md")))
		if !structured {
			ui.Note("\nAdd your notes to this file.")
		}
		return 0, nil
	}
	ui.OK("Created task: %s", title)
	ui.Note("\n  %s", displayPath(filepath.Join(root, state, id, "task.md")))
	if clock().Before(startAt) {
		// The time as Coop read it, in the reader's zone: a wrong offset shows here, not weeks later.
		ui.Note("  It waits until %s.", startTime(startAt))
	}
	if structured {
		return 0, nil // it arrived filled; there is nothing left to tell the author to do
	}
	// The scaffold's result is also the lesson: the command that would have filled it in, with this
	// task's own title and placeholders rather than an example about some other task.
	ui.Note("\nDescribe the problem, completion criteria, approach, and subtasks in this file.")
	ui.Note("Next time, you can fill them in when creating the task:\n")
	ui.Note("  coop tasks add %q \\", title)
	ui.Note(`    --context "<context>" \`)
	ui.Note(`    --acceptance "<acceptance>" \`)
	ui.Note(`    --approach "<approach>" \`)
	ui.Note(`    --subtask "<subtask>"`)
	ui.Note("\nFor more details see:")
	ui.Note("  coop help tasks add")
	return 0, nil
}

// taskExistsError is the id-collision refusal `coop tasks add` reports as a user error (exit 1).
// Its message is what the in-box task channel reports; refusal is the CLI's drawn block.
type taskExistsError struct{ msg, id, state string }

func (e taskExistsError) Error() string { return e.msg }

// refusal is the collision as the CLI draws it: where the task is, and how to go on.
func (e taskExistsError) refusal(root, cmdLabel string) *ui.UsageError {
	id := ui.SafeInline(e.id)
	another := [2]string{"Or use another title:", "coop " + cmdLabel + ` "<title>"`}
	if e.state == StateBacklog && cmdLabel == "backlog add" {
		// Saving the idea again is no reason to make it a task; coop tasks path cannot find an idea,
		// so the folder itself is the way to see it.
		return ui.CommandFailed("Idea "+id+" already exists", "It is in the backlog.",
			[2]string{"See it:", ui.SafeInline(displayPath(filepath.Join(root, StateBacklog, e.id)))}, another)
	}
	if e.state == StateBacklog {
		return ui.CommandFailed("Task "+id+" already exists", "It is an idea in the backlog.",
			[2]string{"Promote it:", "coop backlog promote " + id})
	}
	return ui.CommandFailed("Task "+id+" already exists", "Its state is "+stateWords(e.state)+".",
		[2]string{"See it:", "coop tasks path " + id}, another)
}

// createTaskFolder writes a new task folder <date>-<slug> under root/state from the given body values
// and returns its id, for `coop tasks add` and `coop backlog add`. A queue that does not exist yet is
// made first: `add` is how a project starts tasks before coop init, and how a secondary --tasks queue
// starts. In project it gets coop init's queue part, the README.md task.md points to and the
// .gitignore lines that keep task folders out of Git; setup says what that wrote. The text is checked
// before any of it, so a refused add leaves no empty queue behind for `coop loop` to take. header
// holds the not_before, priority and labels lines written with task.md.
func createTaskFolder(project, root, state, id, title string, values map[string]string, subtasks []string, header taskHeader) (string, scaffold.QueueSetup, error) {
	var setup scaffold.QueueSetup
	if err := checkTaskText(title, subtasks); err != nil {
		return "", setup, err
	}
	if exists, err := taskQueueExists(root); err != nil {
		return "", setup, err
	} else if !exists && project != "" {
		if setup, err = scaffold.InitQueue(project, root); err != nil {
			return "", setup, fmt.Errorf("set up the task queue %s: %w", displayPath(root), err)
		}
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", setup, err
	}
	// Opened as a real folder (or through its pin), as every reader opens it: a queue root a box
	// swapped for a link is refused, never written through.
	queue, err := openQueueRoot(root)
	if err != nil {
		return "", setup, err
	}
	defer queue.Close()
	err = createTaskFolderIn(queue, state, id, title, values, subtasks, header)
	return id, setup, err
}

// printQueueSetup says what setting up a new queue wrote, before the task it made room for.
func printQueueSetup(root string, setup scaffold.QueueSetup) {
	if !setup.Readme && !setup.Gitignore {
		return
	}
	ui.Note("Set up a task queue in %s", displayPath(root))
	if setup.Readme {
		ui.Note("  Added README.md, which explains how tasks work")
	}
	if setup.Gitignore {
		ui.Note("  Updated .gitignore to keep task folders out of Git")
	}
	ui.Note("")
}

// newTaskID is the ID a task made today from a title with slug gets.
func newTaskID(slug string) string { return time.Now().Format("2006-01-02") + "-" + slug }

// createTaskFolderIn is createTaskFolder in the queue folder queue, the one the in-box task channel
// also creates through, so every path creates the same files with the same collision rule. Each
// state folder must be a real folder, and the task folder and its files are made through queue,
// never by name: a box can swap a state folder for a link to another project's, or plant a link in
// the new folder before its files are written. The header lines are written with task.md, never
// added after it, so no loop can take the task in between.
func createTaskFolderIn(queue *os.Root, state, id, title string, values map[string]string, subtasks []string, header taskHeader) error {
	template, err := loadTaskTemplate(queue)
	if err != nil {
		return err
	}
	files, err := newTaskFiles(template, id, title, time.Now().Format(time.RFC3339), values, subtasks)
	if err != nil {
		return err
	}
	files["task.md"] = header.apply(files["task.md"])
	files["log.md"] += taskLogNote(transitionNote("new", state))
	// An id is a stable, unique handle, so reject a collision in ANY state — the four lifecycle dirs
	// AND xx_backlog — else a re-add (or a promote) would make two folders share an id, and
	// FindTask/findBacklogTask would silently shadow one.
	for _, st := range append(slices.Clone(TaskStates), StateBacklog) {
		dir, err := openRealSubroot(queue, st)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = dir.Lstat(id)
		dir.Close()
		switch {
		case err == nil && st == StateBacklog:
			return taskExistsError{fmt.Sprintf("task %q already exists in %s/ — promote it (coop backlog promote %s) instead of re-adding", id, StateBacklog, id), id, st}
		case err == nil:
			return taskExistsError{fmt.Sprintf("task %q already exists in %s/", id, st), id, st}
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
	}
	// Ensure all four state dirs exist (the queue may be fresh, or missing one), so the
	// move-a-folder-between-states protocol always has a real dir to move into — same guarantee as
	// `coop init`. Then the task's own state dir: xx_backlog is created on demand here (like a fresh
	// secondary queue), so `coop init` never has to scaffold an empty backlog drawer.
	for _, st := range TaskStates {
		dir, err := ensureRealSubroot(queue, st, 0o755)
		if err != nil {
			return err
		}
		dir.Close()
	}
	stateDir, err := ensureRealSubroot(queue, state, 0o755)
	if err != nil {
		return err
	}
	defer stateDir.Close()
	if err := stateDir.Mkdir(id, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return taskExistsError{fmt.Sprintf("task %q already exists in %s/", id, state), id, state}
		}
		return err
	}
	if err := writeTaskFiles(stateDir, id, files); err != nil {
		return err
	}
	return nil
}

// writeTaskFiles writes files, in name order, into id, the task folder just made in stateDir. Each
// file is created exclusively, so a file planted in the folder first is refused, never followed or
// overwritten. If a file cannot be written, the files written so far and then the empty folder are
// removed through stateDir, so retrying the same title is not refused as a duplicate. A folder that
// still holds anything this call did not write is left in place.
func writeTaskFiles(stateDir *os.Root, id string, files map[string]string) error {
	dir, err := openRealSubroot(stateDir, id)
	if err != nil {
		return errors.Join(err, stateDir.Remove(id))
	}
	defer dir.Close()
	var written []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			written = append(written, name)
			_, err = f.Write([]byte(files[name]))
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			for _, made := range written {
				err = errors.Join(err, dir.Remove(made))
			}
			return errors.Join(err, stateDir.Remove(id))
		}
	}
	return nil
}

// taskOwnerIdentity is the best-effort "who is claiming this" pair `coop tasks claim` records: no
// network call, no config lookup, nothing that could block or slow a claim down — a claim that
// can't identify its human still durably reserves the task, it just reserves it for "unknown".
func taskOwnerIdentity() (user, host string) {
	for _, key := range []string{"USER", "LOGNAME"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			user = v
			break
		}
	}
	if user == "" {
		if u, err := osuser.Current(); err == nil {
			user = strings.TrimSpace(u.Username)
		}
	}
	if user == "" {
		user = "unknown"
	}
	if h, err := os.Hostname(); err == nil {
		host = strings.TrimSpace(h)
	}
	if host == "" {
		host = "unknown"
	}
	return user, host
}

// claimOptions is what `coop tasks claim` learned from its flags and its own process tree: the
// actor the claim binds to (zero for a person at a terminal) and whether a live competing claim
// may be taken over. Done takes the same actor, plus the project folder whose history the audit
// of a reopened task reads.
type claimOptions struct {
	actor      ClaimActor
	force      bool // claim --force: take over a live competing claim
	forceClose bool // done --force: a person closes a task whose checklist is unfinished
	fromFork   bool // done --from-fork: a person takes a fork's task whose commit already landed
	project    string
}

// stdinIsTerminal is the terminal check done --force and --from-fork make, and the one that tells a
// person's lease from an agent's; tests replace it.
var stdinIsTerminal = func() bool { return ui.IsTerminal(os.Stdin) }

// errForceCloseNeedsTerminal keeps `coop tasks done --force` a person's tool. An agent's shell
// has no terminal, so an unattended run gets this instead of a way past the checklist.
var errForceCloseNeedsTerminal = &ui.UsageError{
	Headline: "coop tasks done --force needs a person at a terminal",
	Cause:    "It closes a task as it stands, whatever is still open.\nAn agent leaves unfinished items open, or blocks the task.",
	Rows:     [][2]string{{"", "A person who checked the work runs the same command in a terminal."}},
}

var errTaskClaimedByOther = errors.New("task is claimed by another live process")

// competingClaim reports whether an existing process-bound claim blocks a new one: only a claim
// bound to a process that is still alive and is not the claimer's own does. A claim whose process is
// gone is taken over without --force — the point of binding is to tell "someone is on this" from
// "someone was". A person's claim (no process) is not one: a person re-takes their own, and
// claimTaskOwnerRecord refuses an agent's plain claim over it. The result says whose it replaced.
func competingClaim(existing TaskOwnerRecord, actor ClaimActor) bool {
	if existing.Kind != TaskOwnerHuman || existing.ActorPID == 0 || !ownerProcessLive(existing) {
		return false
	}
	return existing.ActorPID != actor.PID || !processidentity.Same(existing.ActorStart, actor.StartToken)
}

// claimTakeover is the claim a new claim replaced: one whose process had stopped, a person's that an
// agent's claim replaced, one made on an earlier folder of the task, or, with --force, one whose
// process still runs. A nil from replaced nothing worth naming.
type claimTakeover struct {
	from    *TaskOwnerRecord
	live    bool
	earlier bool // from was made on an earlier folder of the task (staleClaimError)
}

// earlierClaim is the sentence a claim refusal adds when the claim it names was made on an earlier
// folder of the task.
const earlierClaim = "The claim was made on an earlier folder of this task."

// note is the claim result's line about the claim this one replaced.
func (c claimTakeover) note(leaseEnded bool) string {
	who := claimHolder(*c.from, true)
	switch {
	case c.earlier && leaseEnded:
		return "Replaced the claim " + who + " made on an earlier folder of this task, and ended its lease."
	case c.earlier:
		return "Replaced the claim " + who + " made on an earlier folder of this task."
	case c.from.ActorPID == 0: // a person's claim has no process to have stopped and no lease to end
		return "Took over from " + who + "."
	case !c.live:
		return "Took over from " + who + ", whose process has stopped."
	case leaseEnded:
		return "Took over from " + who + " and ended its lease."
	}
	return "Took over from " + who + "."
}

// claimTaskOwnerRecord writes durable evidence that a HUMAN — not a loop-adopted process — owns
// this task, so AssignLoopTaskExcept refuses to adopt it even long after the `coop tasks claim`
// process that called this has exited. Called ONLY from the interactive claim path below: the
// loop's own todo->in_progress adoption (AssignLoopTaskExcept -> MoveTaskDir) must never call this, or
// the loop would lock itself out of its own resumed work. It returns the claim it took over, so the
// caller can say whose it was and end the lease of a process --force displaced.
func claimTaskOwnerRecord(root, id string, opts claimOptions) (claimTakeover, error) {
	lock, err := lockTaskOwner(root, id)
	if err != nil {
		return claimTakeover{}, err
	}
	defer lock.Close()
	previous, ok, earlier, err := lock.readClaim()
	if err != nil {
		return claimTakeover{}, err
	}
	var takeover claimTakeover
	var refused error // read once, as it checks liveness: the switch must not see it change
	if ok && !opts.force {
		refused = takenOverRefusal("claim", previous, opts.actor)
	}
	switch {
	case !ok:
	case previous.Kind == TaskOwnerFork:
		return claimTakeover{}, fmt.Errorf("%w: %s", ErrTaskSandboxOwned, TaskOwnerLabel(previous))
	case previous.ActorPID != 0 && !ownerProcessLive(previous):
		takeover = claimTakeover{from: &previous}
	case refused != nil:
		return claimTakeover{}, refused
	case previous.ActorPID == 0 && opts.actor.PID != 0:
		// A claim made at a terminal is a person saying the task is theirs, so an agent's claim takes
		// it only with --force, as in a box. It has no process to mark as displaced, so the mark below
		// stays as it was; the claim over it still says whose it was.
		if !opts.force {
			return claimTakeover{}, personClaimRefusal(id, previous, earlier)
		}
		takeover = claimTakeover{from: &previous}
	case competingClaim(previous, opts.actor):
		if !opts.force {
			return claimTakeover{}, liveClaimRefusal("claim", id, previous, earlier)
		}
		takeover = claimTakeover{from: &previous, live: true}
	}
	if earlier {
		// Its folder is gone, so the result names that claim even when its own claimant takes the task.
		takeover.from, takeover.earlier = &previous, true
	}
	item, found, err := CurrentTask(root, id)
	if err != nil {
		return claimTakeover{}, err
	}
	if !found {
		return claimTakeover{}, errors.New("task changed before its claim could be recorded")
	}
	record, err := humanClaimRecord(root, item, opts.actor)
	if err != nil {
		return claimTakeover{}, err
	}
	switch {
	case takeover.live:
		record.TakenFromPID, record.TakenFromStart = previous.ActorPID, previous.ActorStart
	case ok && !takenFrom(previous, opts.actor):
		// A later claim keeps the mark, until the marked process takes the task back with --force.
		record.TakenFromPID, record.TakenFromStart = previous.TakenFromPID, previous.TakenFromStart
	}
	return takeover, lock.Write(record)
}

// liveClaimRefusal refuses to claim or release a task another live process holds. Only --force
// takes such a claim over, so that is the one command offered; a release can follow it.
func liveClaimRefusal(verb, id string, record TaskOwnerRecord, earlier bool) error {
	running := "which is still running"
	if claimantElsewhere(record) {
		running = "which co:op cannot check from here"
	}
	safe := ui.SafeInline(id)
	rows := [][2]string{{"Take it over:", "coop tasks claim " + safe + " --force"}}
	if verb == "release" {
		rows = append(rows, [2]string{"Then release it:", "coop tasks release " + safe})
	}
	cause := "It is " + TaskOwnerLabel(record) + ", " + running + "."
	if earlier {
		cause += "\n" + earlierClaim
	}
	return &drawnRefusal{
		usage: ui.CommandFailed("Could not "+verb+" "+safe, cause, rows...),
		err:   fmt.Errorf("%w: %s is %s", errTaskClaimedByOther, id, TaskOwnerLabel(record)),
	}
}

// personClaimRefusal refuses an agent's plain claim of a task a person claimed at a terminal. That
// claim stays until the person releases or finishes it; --force takes it over.
func personClaimRefusal(id string, record TaskOwnerRecord, earlier bool) error {
	safe := ui.SafeInline(id)
	cause := ui.SafeInline(claimHolder(record, false)) + " claimed it at a terminal, and it stays theirs until they release or finish it."
	if earlier {
		cause += "\n" + earlierClaim
	}
	return &drawnRefusal{
		usage: ui.CommandFailed("Could not claim "+safe, cause,
			[2]string{"Take it over:", "coop tasks claim " + safe + " --force"}),
		err: fmt.Errorf("%w: %s is %s", errTaskClaimedByOther, id, TaskOwnerLabel(record)),
	}
}

// claimedBy names the actor a claim bound to, for the result's "Claimed by:" row. A claim at a
// terminal binds to nothing and has no label — the row is omitted rather than filled with a guess.
func claimedBy(actor ClaimActor) string {
	switch {
	case actor.PID != 0 && actor.Label != "":
		return fmt.Sprintf("%s (PID %d)", actor.Label, actor.PID)
	case actor.PID != 0:
		return fmt.Sprintf("PID %d", actor.PID)
	case actor.Label != "":
		return actor.Label
	}
	return ""
}

// claimSuffix names the actor a lease bound to, for `coop tasks lease`'s progress lines.
func claimSuffix(actor ClaimActor) string {
	if who := claimedBy(actor); who != "" {
		return " as " + who
	}
	return ""
}

// parseClaimArgs reads `coop tasks claim <id> [--as <label>] [--pid <n>] [--force]`.
func parseClaimArgs(args []string) (string, claimOptions, error) {
	var id string
	var opts claimOptions
	for i := 0; i < len(args); i++ {
		key, value, hasValue := strings.Cut(args[i], "=")
		switch key {
		case "--as", "--pid":
			if !hasValue {
				if i+1 >= len(args) {
					return "", opts, ui.MissingOptionValue(key, "coop tasks claim", actorOptionExample("coop tasks claim", key))
				}
				i++
				value = args[i]
			}
			if key == "--as" {
				if label := claimActorLabel(value); label == "" || label != value {
					return "", opts, invalidActorLabel(value, "coop tasks claim")
				}
				opts.actor.Label = value
				continue
			}
			n, err := strconv.Atoi(value)
			if err != nil || n <= 1 {
				return "", opts, invalidActorPID(value, "coop tasks claim", "claiming")
			}
			opts.actor.PID = n
		case "--force":
			if hasValue { // --force=false must not force a takeover
				return "", opts, ui.InvalidOptionValue(value, "--force", "coop tasks claim", "--force takes no value.", "coop tasks claim login-retries --force")
			}
			opts.force = true
		default:
			if strings.HasPrefix(args[i], "-") && args[i] != "-" {
				return "", opts, unknownOptionErr(key, "coop tasks claim", []string{"--as", "--pid", "--force"})
			}
			if id != "" {
				return "", opts, ui.UnexpectedArgument(args[i], "coop tasks claim", "coop tasks claim <task-id>")
			}
			id = args[i]
		}
	}
	if id == "" {
		return "", opts, ui.MissingArgument("task ID", "coop tasks claim", "coop tasks claim <task-id>")
	}
	return id, opts, nil
}

// actorOptionExample is a spelling of --as or --pid that works, for the commands that take them.
func actorOptionExample(command, option string) string {
	if option == "--pid" {
		return command + " login-retries --pid 4242"
	}
	return command + " login-retries --as reviewer"
}

func invalidActorLabel(value, command string) error {
	return ui.InvalidOptionValue(value, "--as", command, "Use a short label made of letters, digits and the characters -_@.:", actorOptionExample(command, "--as"))
}

func invalidActorPID(value, command, role string) error {
	return ui.InvalidOptionValue(value, "--pid", command, "Use the process ID of the "+role+" agent.", actorOptionExample(command, "--pid"))
}

func noLiveActorProcess(pid int) error {
	return ui.CommandFailed(fmt.Sprintf("No live process with a readable identity at PID %d", pid), "It is not running, or its identity cannot be read.")
}

// tasksFolderClaim is the `coop tasks claim` entry: it binds the claim to the process that made it
// (see captureClaimActor) before the move so the queue can show who holds the task and whether
// they are still alive.
func tasksFolderClaim(project, root string, args []string) (int, error) {
	id, opts, err := parseClaimArgs(args)
	if err != nil {
		return 2, err
	}
	opts.project = project
	requested := opts.actor.PID
	opts.actor = captureClaimActor(realClaimActorProbe, os.Getppid(), ui.IsTerminal(os.Stdin), opts.actor)
	if requested != 0 && opts.actor.PID == 0 {
		return 1, noLiveActorProcess(requested)
	}
	return tasksFolderMoveWith(root, []string{id}, StateInProgress, "claim", opts)
}

// tasksFolderMoveWith moves a task to newState, which is StateInProgress (claim) or StateDone (done).
// opts carries the claim's actor and takeover choice, or the done's --force, --from-fork and project.
func tasksFolderMoveWith(root string, args []string, newState, verb string, opts claimOptions) (int, error) {
	if len(args) < 1 {
		return 2, ui.MissingArgument("task ID", "coop tasks "+verb, "coop tasks "+verb+" <task-id>")
	}
	t, err := FindTask(root, args[0])
	if err != nil {
		return lookupExit(err), err
	}
	if newState == StateInProgress {
		if err := claimRefusal(t); err != nil {
			return 1, err
		}
	}
	completion := completionOptions{force: opts.forceClose, actor: opts.actor, refuse: func(record TaskOwnerRecord) error {
		return takenOverRefusal("complete", record, opts.actor)
	}}
	// A task nobody ever wrote closes as it stands. --force and --from-fork keep their own rules.
	unwritten := newState == StateDone && !opts.forceClose && !opts.fromFork && neverWritten(opts.project, t)
	completion.unwritten = unwritten
	var closed *closeNotes     // what the close waived or accepted, from the close itself
	var landed *LandedForkTask // the fork a --from-fork completion took the task from
	var takeover claimTakeover // the claim this claim replaced
	complete := func() (*closeNotes, error) {
		if !opts.fromFork {
			return completeTrustedTask(opts.project, root, t, completion)
		}
		closed, from, err := completeLandedForkTask(opts.project, root, t, completion)
		for _, id := range from.Discovered {
			ui.OK("Added discovered task: %s", id)
		}
		if err == nil {
			landed = &from
		}
		return closed, err
	}
	if t.State == newState {
		switch newState {
		case StateDone:
			if closed, err = complete(); err != nil {
				return -1, trustedCompletionError(err, t, opts)
			}
			ui.Note("%s is already done.", t.Title)
			noteClose(closed)
			noteLandedFork(landed)
			WarnTaskBulk(root, t.Dir)
		case StateInProgress:
			// Re-claiming a task already in progress (yours, or one the loop currently holds) is a
			// legitimate take-over, not a no-op: it (re)asserts durable ownership regardless of who
			// put it there.
			takeover, err = claimTaskOwnerRecord(root, t.ID, opts)
			if errors.Is(err, errTaskClaimedByOther) || errors.Is(err, ErrTaskTakenOver) {
				return 1, err
			}
			if err != nil {
				return -1, fmt.Errorf("%s is already in progress, but recording your claim failed: %w", t.ID, err)
			}
			note := "Already in progress; the claim now belongs to you."
			var stopErr error
			if takeover.from != nil {
				holder := 0
				if takeover.live {
					// The displaced process may still hold the task's lease. End it, as the task moving
					// would, so the task has one holder and that process stops working on it.
					holder, stopErr = stopLeaseHolderBoundTo(root, t, takeover.from.ActorPID, takeover.from.ActorStart)
				}
				note = takeover.note(holder != 0)
			}
			logClaim(t.Dir, opts.actor, takeover)
			printClaimResult(t, opts.actor, note)
			if stopErr != nil {
				return 1, fmt.Errorf("the claim is yours, but the lease of %s did not end: %w", claimHolder(*takeover.from, true), stopErr)
			}
			noteClaimedTask(opts.project, root, t.ID)
		}
		return 0, nil
	}
	if newState == StateDone {
		// --from-fork is exempt: it is a person's command too, and the work has already landed.
		if !opts.forceClose && !opts.fromFork {
			if err := openDecisionRefusal(t, doneRetry(t, opts)); err != nil {
				return 1, err
			}
		}
		// Refuse known unfinished work before stopping this caller's lease
		// holder; trusted completion rechecks current metadata under authority.
		if err := RequireCompletedChecklist(t); err != nil && !opts.forceClose && !unwritten {
			return -1, trustedCompletionError(err, t, opts)
		}
		// The record a box's tasks_complete demands, and lint checks in the archive. Not for
		// --from-fork: the fork kept its notes in its own copy, not in this folder's state.md. Not
		// for a task nobody wrote either: its template state.md is part of what makes it one.
		if !opts.fromFork && !unwritten {
			if err := stateTemplateRefusal(t, doneRetry(t, opts)); err != nil {
				return 1, err
			}
		}
		if err := stopOwnLeaseHolder(root, t, opts.actor); err != nil {
			return -1, err
		}
		if opts.forceClose || unwritten {
			// A loop killed during its final review leaves its window behind, and a close would be
			// enrolled in that dead review. Settle it the way a loop's start does; a live one is skipped.
			if _, err := ReconcileCompletionWindowsWithActivity([]string{root}); err != nil {
				// Recovery settled and only reports archived tasks someone edited: that is about
				// those tasks, and a person's close of this one goes on.
				edited := OnlyBaselineMutations(err)
				if edited == nil {
					return -1, fmt.Errorf("settle a completion window an earlier command left behind: %w — then retry: %s", err, doneRetry(t, opts))
				}
				noteEditedArchivedTasks(edited)
			}
		}
		if closed, err = complete(); err != nil {
			return -1, trustedCompletionError(err, t, opts)
		}
	} else {
		// A human claim must protect the task from the INSTANT it starts, not from whenever the
		// folder move happens to land — so the record is written FIRST, before the move, and rolled
		// back if the move then fails. A claim that didn't take must not leave a phantom owner
		// blocking the loop forever: fail-closed cuts both ways here (no gap while claiming, no
		// orphan record when claiming fails).
		if newState == StateInProgress {
			if takeover, err = claimTaskOwnerRecord(root, t.ID, opts); err != nil {
				if errors.Is(err, errTaskClaimedByOther) || errors.Is(err, ErrTaskTakenOver) {
					return 1, err
				}
				return -1, fmt.Errorf("record claim ownership for %s: %w", t.ID, err)
			}
		}
		if err := MoveTaskDir(root, t, newState); err != nil {
			if newState == StateInProgress {
				_ = removeTaskOwnerRecord(root, t.ID) // best-effort: the claim never took effect
			}
			return -1, err
		}
	}
	switch newState {
	case StateInProgress:
		note := "" // a lease covers only work in progress, so a todo task has none to end
		if takeover.from != nil {
			note = takeover.note(false)
		}
		logClaim(filepath.Join(root, StateInProgress, t.ID), opts.actor, takeover)
		printClaimResult(t, opts.actor, note)
		noteClaimedTask(opts.project, root, t.ID)
	case StateDone:
		dir := filepath.Join(root, StateDone, t.ID)
		ui.OK("Completed task: %s", t.Title)
		ui.Note("\n  %s", ui.SafeInline(displayPath(dir)))
		noteClose(closed)
		noteLandedFork(landed)
		WarnTaskBulk(root, dir)
	}
	return 0, nil
}

// claimRefusal is why a claim cannot take t, or nil for todo and in-progress work. A blocked task
// returns to todo only through unblock, the one path that records the human's answer and spends any
// audit authority, so a claim never moves it, answered or not. A done task stays in the archive. A
// todo task is not started before its not_before time, and no flag claims it sooner: the line is a
// person's to change. A task already in progress has started, so its claim can still change hands.
func claimRefusal(t Item) error {
	switch t.State {
	case StateTodo:
		if at, early := t.notYet(); early {
			return ui.CommandFailed(t.Title+" cannot start yet",
				"It can start "+startTime(at)+", the not_before time in its task.md.\nTo start it sooner, change or delete that line.")
		}
	case StateBlocked:
		then := [2]string{"Then claim it:", "coop tasks claim " + t.ID}
		if t.HasDecision && !answeredDecision(t) {
			return ui.CommandFailed(t.Title+" is blocked", "Its decision is waiting for your answer.",
				[2]string{"Answer it:", "coop tasks unblock " + t.ID + ` "<answer>"`}, then)
		}
		cause := "Its decision is answered. Unblock returns it to todo."
		if !t.HasDecision {
			cause = "It has no decision to answer. Unblock returns it to todo."
		}
		return ui.CommandFailed(t.Title+" is blocked", cause, [2]string{"Return it to todo:", "coop tasks unblock " + t.ID}, then)
	case StateDone:
		return ui.CommandFailed(t.Title+" is done", "Completed work stays in the archive.",
			[2]string{"For more work, add a task:", `coop tasks add "<title>"`})
	}
	return nil
}

// openDecisionRefusal refuses a plain close of a blocked task whose decision still waits for an
// answer, as claim and the box's tasks_complete do: the question belongs to a person. Their answer
// lets the close go on, and so does their --force, which closes the task as it stands.
func openDecisionRefusal(t Item, retry string) error {
	if t.State != StateBlocked || !t.HasDecision || answeredDecision(t) {
		return nil
	}
	return ui.CommandFailed(t.Title+" is blocked", "Its decision is waiting for a person's answer.",
		[2]string{"See it:", "coop tasks decisions"},
		[2]string{"Answer it:", "coop tasks unblock " + ui.SafeInline(t.ID) + ` "<answer>"`},
		[2]string{"", "Or a person who checked the work closes it as it stands: " + retry + " --force"})
}

// logClaim journals who took the task in its log.md, as park, block and unblock journal theirs,
// and whose claim that replaced. Best-effort: the claim already holds, and a journal line is no
// reason to undo it.
func logClaim(dir string, actor ClaimActor, takeover claimTakeover) {
	line := "Claimed by " + JournalActor(actor)
	switch {
	case takeover.earlier:
		line += ", replacing the claim " + claimHolder(*takeover.from, true) + " made on an earlier folder of this task"
	case takeover.from != nil:
		line += ", taking it over from " + claimHolder(*takeover.from, true)
	}
	appendTaskLog(dir, line)
}

// JournalActor is who a log.md note names for actor: an agent with its PID, or the person at a
// terminal, whose claim binds to no process, as user@host.
func JournalActor(actor ClaimActor) string {
	if who := claimedBy(actor); who != "" {
		return who
	}
	user, host := taskOwnerIdentity()
	return user + "@" + host
}

// printClaimResult is the claim's result: who now holds the task, anything exceptional about how
// the claim was taken, and the id. A claim made at a terminal binds to no process, so it has no
// actor row to print — nothing is invented to fill the space.
func printClaimResult(t Item, actor ClaimActor, note string) {
	ui.OK("Claimed task: %s", t.Title)
	ui.Note("") // the headline's own blank line: what follows is conditional, so it can't carry it
	if who := claimedBy(actor); who != "" {
		ui.Note("  Claimed by: %s", who)
	}
	if note != "" {
		ui.Note("  %s", note)
	}
	ui.Note("  %s", ui.SafeInline(t.ID))
}

// tasksFolderRelease is the explicit hand-back for a claim (the counterpart to claim): it returns
// the folder to 00_todo/ and drops the durable owner record, so the next agent — a loop iteration
// or a human — takes it as ordinary ready work. The task's instructions, state.md, log.md, decision
// history, evidence and tmp travel with the folder; only the claim is given up.
func tasksFolderRelease(root string, args []string) (int, error) {
	if len(args) < 1 {
		return 2, ui.MissingArgument("task ID", "coop tasks release", "coop tasks release <task-id>")
	}
	t, err := FindTask(root, args[0])
	if err != nil {
		return lookupExit(err), err
	}
	switch t.State {
	case StateTodo:
		// Only an UNCLAIMED todo task is already returned: a claim on a todo task is still a claim
		// to give up, and takes the same guarded path below, as does one made on an earlier folder.
		if _, owned, err := ReadTaskClaim(root, t.ID); err != nil {
			return -1, fmt.Errorf("read owner record for %s: %w", t.ID, err)
		} else if !owned {
			ui.Note("%s is already in todo.", t.Title)
			return 0, nil
		}
	case StateInProgress:
	default:
		return 1, fmt.Errorf("%s is %s. %s", t.Title, StateLabel(t.State), releaseStateRemedy(t.State))
	}
	if err := ReleaseTrustedTask(root, t, captureClaimActor(realClaimActorProbe, os.Getppid(), ui.IsTerminal(os.Stdin), ClaimActor{})); err != nil {
		if errors.Is(err, ErrTaskLeased) || errors.Is(err, ErrTaskSandboxOwned) || errors.Is(err, errTaskClaimedByOther) ||
			errors.Is(err, ErrTaskTakenOver) || errors.Is(err, errTaskChangedBeforeRelease) {
			return 1, err
		}
		return -1, err
	}
	ui.OK("Returned task to todo: %s", t.Title)
	ui.Note("\nIts progress and handoff notes are kept.")
	return 0, nil
}

// releaseStateRemedy says what to do instead for a task release will not touch.
func releaseStateRemedy(state string) string {
	if state == StateBlocked {
		return "Resolve its decision before returning it to todo."
	}
	return "Completed work stays in the archive."
}

var errTaskChangedBeforeRelease = errors.New("task changed before it could be returned to todo")

// ReleaseTrustedTask returns a live task to 00_todo/ under host task authority — the release
// counterpart of BlockTrustedTask, and deliberately the same shape (releaseUnderAuthority). It
// stands down an own lease helper first. A fork-owned task, a task another controller leases, a
// claim held by another live process, and a task a forced claim took from the caller are refused —
// release gives up YOUR claim; it never overrides someone else's, never stops a box, and never
// clears a fork assignment.
func ReleaseTrustedTask(root string, t Item, actor ClaimActor) error {
	if err := stopOwnLeaseHolder(root, t, actor); err != nil {
		return err
	}
	return releaseUnderAuthority(root, t, func(record TaskOwnerRecord, earlier bool) error {
		if err := takenOverRefusal("release", record, actor); err != nil {
			return err
		}
		if !competingClaim(record, actor) {
			return nil
		}
		return liveClaimRefusal("release", t.ID, record, earlier)
	})
}

// doneRetry is the `coop tasks done` a refusal offers again: it keeps the call's --force and
// --from-fork, and a plain call's refusal never suggests --force.
func doneRetry(t Item, opts claimOptions) string {
	retry := "coop tasks done " + ui.SafeInline(t.ID)
	if opts.forceClose {
		retry += " --force"
	}
	if opts.fromFork {
		retry += " --from-fork"
	}
	return retry
}

// trustedCompletionError draws a refused completion, with doneRetry as its retry.
func trustedCompletionError(err error, t Item, opts claimOptions) error {
	var recovery auditCompletionRecoveryError
	if errors.As(err, &recovery) {
		return err
	}
	retry := doneRetry(t, opts)
	var held *forkHeldError
	if errors.As(err, &held) {
		return &drawnRefusal{usage: held.completionRefusal(), err: err}
	}
	if errors.Is(err, ErrTaskTakenOver) {
		return err // drawn already, and a retry cannot help: the task is someone else's now
	}
	if errors.Is(err, errFinalReviewRunning) {
		return ui.CommandFailed("Could not complete "+ui.SafeInline(t.ID),
			"A loop's final review is running, and it could reopen this task for its open items.",
			[2]string{"", "Try again when that review ends: " + retry})
	}
	if errors.Is(err, errLoopRunning) {
		return ui.CommandFailed("Could not complete "+ui.SafeInline(t.ID),
			"A loop is running in this queue, and its final review cannot take a task that several commits are bound to.",
			[2]string{"", "Try again when the loop ends: " + retry})
	}
	var commits *PendingReviewCommitsError
	if errors.As(err, &commits) {
		return ui.CommandFailed("Could not complete "+ui.SafeInline(t.ID), commits.Cause(),
			[2]string{"", commits.Remedy() + ", then retry: " + retry})
	}
	var extra *ExtraBindingsError
	if errors.As(err, &extra) {
		rows := [][2]string{{"", extra.Remedy() + ", then retry: " + retry}}
		if !opts.forceClose && !opts.fromFork && !extra.Running && !extra.Transient {
			// --force is already in a forced retry, --from-fork needs exactly one commit whatever the
			// flags, a forced close waits for a running loop too, and another close finishing needs only
			// a rerun; an agent's shell is refused --force before this point.
			rows = append(rows, [2]string{"", "Or a person who checked the work closes it as it stands: " + retry + " --force"})
		}
		return ui.CommandFailed("Could not complete "+ui.SafeInline(t.ID), extra.Cause(), rows...)
	}
	var checklist *IncompleteChecklistError
	if errors.As(err, &checklist) {
		return &drawnRefusal{usage: checklistUsage(checklist, t, retry), err: checklist}
	}
	return fmt.Errorf("%w — fix the obstruction, then retry: %s", err, retry)
}

// noteLandedFork tells the person which fork no longer holds the task, and why.
func noteLandedFork(landed *LandedForkTask) {
	switch {
	case landed == nil:
	case landed.Predates:
		ui.Note("  Commit %s carrying its trailer was on this branch before fork %s took the task, and this branch has every commit the fork made since. Fork %s no longer holds it.",
			shortCommit(landed.Commit), landed.Fork, landed.Fork)
	default:
		ui.Note("  Commit %s carrying its trailer is on this branch, so fork %s no longer holds it.",
			shortCommit(landed.Commit), landed.Fork)
	}
}

// noteEditedArchivedTasks tells the person what leftover-window recovery found on the way to their
// forced close: archived tasks whose files changed after an interrupted command counted them done.
func noteEditedArchivedTasks(ids []string) {
	safe := make([]string, len(ids))
	for i, id := range ids {
		safe[i] = ui.SafeInline(id)
	}
	noun, verb, stays := "task", "was", "stays"
	if len(ids) > 1 {
		noun, verb, stays = "tasks", "were", "stay"
	}
	ui.Note("  An earlier command was interrupted, and the archived %s %s %s edited since. co:op cleared that leftover record; the %s %s in done.",
		noun, strings.Join(safe, ", "), verb, noun, stays)
}

// noteClose tells the person what the close left in the task's log: what --force waived, that nobody
// ever wrote the task, and a final review that still waits on a task committed before the several
// commits the close accepted.
func noteClose(notes *closeNotes) {
	if notes == nil {
		return
	}
	noteForcedClose(notes.forced)
	if notes.unwritten {
		ui.Note("  Closed without ever being written. Its log.md says so.")
	}
	if earlier := notes.earlierReviews(); earlier != "" {
		ui.Note("  %s", earlier)
	}
}

// noteForcedClose tells the person what a forced close left in the task's log.
func noteForcedClose(f *forcedClose) {
	if f == nil {
		return
	}
	switch e := f.checklist; {
	case e == nil:
		ui.Note("  Closed with --force. Its log.md names the %d commits that carry its trailer. A later review cannot reopen it.", f.bindings.Found)
		return
	case e.Total == 0:
		ui.Note("  Closed with --force. Its log.md notes that it had no checklist.")
	case e.Total-e.Done == 1:
		ui.Note("  Closed with --force. Its log.md names the checklist item still open.")
	default:
		ui.Note("  Closed with --force. Its log.md names the %d checklist items still open.", e.Total-e.Done)
	}
	if f.bindings != nil {
		ui.Note("  Its log.md names the %d commits that carry its trailer. A later review cannot reopen it.", f.bindings.Found)
	}
}

// drawnRefusal is a refusal drawn for the person that still matches the error it draws, such as
// ErrIncompleteChecklist or ErrTaskSandboxOwned, so a caller can tell why it was refused.
type drawnRefusal struct {
	usage *ui.UsageError
	err   error
}

func (e *drawnRefusal) Error() string   { return e.usage.Error() }
func (e *drawnRefusal) Unwrap() []error { return []error{e.usage, e.err} }

// checklistUsage is the person's view of an unfinished checklist: what is still open, the task.md
// that holds it, and retry, the command to run once it is ticked (doneRetry, so it keeps the call's
// flags).
func checklistUsage(e *IncompleteChecklistError, t Item, retry string) *ui.UsageError {
	// A folder name can come from a box, so the id and path are escaped like any other refusal.
	id, file := ui.SafeInline(t.ID), ui.SafeInline(displayPath(filepath.Join(t.Dir, "task.md")))
	headline, again := "Could not complete "+id, [2]string{"Then run:", retry}
	if t.State == StateDone {
		headline = id + " is already done, but its checklist is unfinished"
	}
	if e.Total == 0 {
		return ui.CommandFailed(headline,
			"It has no checklist.\nList its work as checklist items and tick only what is finished.",
			[2]string{"Add them to:", file}, again)
	}
	open := e.Total - e.Done
	cause := fmt.Sprintf("%d of %d checklist items are still open", open, e.Total)
	tick := "Finish them, then tick them in:"
	if open == 1 {
		cause = fmt.Sprintf("1 of %d checklist items is still open", e.Total)
		tick = "Finish it, then tick it in:"
	}
	shown, more := e.shownOpen()
	if len(shown) == 0 {
		cause += "."
	} else {
		cause += ":"
		for _, label := range shown {
			cause += "\n[ ] " + label
		}
		if more > 0 {
			cause += fmt.Sprintf("\n…and %d more", more)
		}
	}
	return ui.CommandFailed(headline, cause, [2]string{tick, file}, again)
}

// tasksFolderPath prints a task's resolved folder — the id-command companion to `coop fork path`,
// so `cat "$(coop tasks path <id>)/task.md"` works for humans and hooks. Reuses FindTask, so a slug
// fragment resolves and an absent/ambiguous id errors exactly like claim/done.
func tasksFolderPath(root string, args []string) (int, error) {
	if len(args) < 1 {
		return 2, ui.MissingArgument("task ID", "coop tasks path", "coop tasks path <task-id>")
	}
	t, err := FindTask(root, args[0])
	if err != nil {
		return lookupExit(err), err
	}
	fmt.Println(t.Dir)
	return 0, nil
}

// unblockRequest is what `coop tasks unblock` was given: the task, the answer ("" for none) and the
// number of the question it answers (from 1; 0 for the first open one).
type unblockRequest struct {
	id, answer string
	expected   string // desktop snapshot of the question, including the alternatives
	question   int
}

// parseTaskUnblockArgs reads `coop tasks unblock <id> ["<answer>"] [--question <n>]`: the first word
// is the task, the rest is the answer, and --question may stand anywhere after the command.
func parseTaskUnblockArgs(args []string) (unblockRequest, error) {
	const command, usage = "coop tasks unblock", `coop tasks unblock <task-id> ["<answer>"] [--question <n>]`
	var req unblockRequest
	var words []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		key, value, hasValue := strings.Cut(arg, "=")
		if key == "--if-question" && hasValue {
			if req.expected != "" || !validFeedbackDigest(value) {
				return req, errors.New("invalid question reference. Refresh the task and answer again")
			}
			req.expected = value
			continue
		}
		if key == "--question" {
			if req.question != 0 {
				return req, ui.RepeatedOption(key, command)
			}
			if !hasValue {
				if i+1 >= len(args) {
					return req, ui.MissingOptionValue(key, command, `coop tasks unblock login-retries --question 2 "<answer>"`)
				}
				i++
				value = args[i]
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return req, ui.InvalidOptionValue(value, key, command, "Use the number of a question in decision.md, from 1.", `coop tasks unblock login-retries --question 2 "<answer>"`)
			}
			req.question = n
			continue
		}
		if arg != "-" && strings.HasPrefix(arg, "-") {
			return req, unknownOptionErr(arg, command, []string{"--question"})
		}
		if req.id == "" {
			req.id = arg
			continue
		}
		words = append(words, arg)
	}
	if req.id == "" {
		return req, ui.MissingArgument("task ID", command, usage)
	}
	req.answer = strings.TrimSpace(strings.ReplaceAll(strings.Join(words, " "), "\r\n", "\n"))
	// Recording a note that the answer is still to come would put the task in todo with its question
	// open, the state lint rejects, under a line saying the answer was saved.
	if req.answer != "" && !resolutionIsAnswer(req.answer) {
		return req, &ui.UsageError{
			Headline: fmt.Sprintf("%q reads as no answer yet", req.answer),
			Cause:    waitingAnswerNote,
			Rows:     [][2]string{{"Example:", fmt.Sprintf("coop tasks unblock %s \"<answer>\"", req.id)}, {"Help:", "coop help tasks unblock"}},
		}
	}
	if req.question != 0 && req.answer == "" {
		return req, &ui.UsageError{
			Headline: fmt.Sprintf("Option \"--question\" needs an answer in %q", command),
			Cause:    "Give the answer to that question after the task ID.",
			Rows:     [][2]string{{"Example:", fmt.Sprintf("coop tasks unblock %s --question %d \"<answer>\"", req.id, req.question)}, {"Help:", "coop help tasks unblock"}},
		}
	}
	return req, nil
}

func parseTaskParkArgs(args []string) (id, reason string, err error) {
	if len(args) < 1 {
		return "", "", ui.MissingArgument("task ID", "coop tasks park", `coop tasks park <task-id> ["<reason>"]`)
	}
	for _, arg := range args[1:] {
		if arg != "-" && strings.HasPrefix(arg, "-") {
			return "", "", unknownOptionErr(arg, "coop tasks park", nil)
		}
	}
	return args[0], strings.TrimSpace(strings.Join(args[1:], " ")), nil
}

// tasksFolderPark sets a todo or blocked task aside without answering a blocked task's decision: the
// folder moves to the backlog drawer with its log (and a blocked task's decision.md), so neither the
// loop nor a preflight can pick it up (the drawer is never scanned). `coop backlog promote` later
// brings it back to todo, or to blocked while its question is still open.
func tasksFolderPark(root string, args []string) (int, error) {
	id, reason, err := parseTaskParkArgs(args)
	if err != nil {
		return 2, err
	}
	t, err := FindTask(root, id)
	if err != nil {
		return lookupExit(err), err
	}
	actor := captureClaimActor(realClaimActorProbe, os.Getppid(), ui.IsTerminal(os.Stdin), ClaimActor{})
	if err := parkTask(root, t, reason, actor); err != nil {
		var refusal *ui.UsageError
		if errors.As(err, &refusal) {
			return 1, err
		}
		return -1, err
	}
	ui.OK("Parked: %s", t.Title)
	if t.State == StateBlocked {
		ui.Note("\n  It's in the backlog now, and its decision stays open.")
	} else {
		ui.Note("\n  It's in the backlog now.")
	}
	ui.Note("  Bring it back: coop backlog promote %s", ui.SafeInline(t.ID))
	return 0, nil
}

// parkedBy opens the log.md note a park writes, before who parked the task (coopLogNotes).
const parkedBy = "Parked in the backlog by "

// parkTask moves a todo or blocked task into the backlog, holding its owner record's lock so a
// concurrent claim can't land mid-move. It refuses a task with audit authority (only an explicit
// unblock may spend that) or a live claim, each as a ui.UsageError that says what to run instead,
// and records who parked it (actor, named as a claim names its holder) and their reason in log.md
// before the move. A todo task needs no decision to be set aside, so none is written.
func parkTask(root string, t Item, reason string, actor ClaimActor) error {
	id := ui.SafeInline(t.ID) // a folder name can come from a box
	refuse := func(cause string, rows ...[2]string) error {
		return ui.CommandFailed("Could not park "+id, cause, rows...)
	}
	switch t.State {
	case StateTodo, StateBlocked:
	case StateInProgress:
		return refuse("It is in progress.", [2]string{"Release it first:", "coop tasks release " + id}, [2]string{"Then park it:", "coop tasks park " + id})
	default:
		return refuse("It is "+StateLabel(t.State)+". Only a todo or blocked task can be parked.",
			[2]string{"Tasks you can park:", "coop tasks ls --todo --blocked"})
	}
	if _, audited, err := ReadAuditReopenRecord(root, t.ID); err != nil {
		return fmt.Errorf("inspect audit authority for %s: %w", t.ID, err)
	} else if audited {
		return refuse("A loop's review reopened it. Only coop tasks unblock can answer it.",
			[2]string{"Answer it:", "coop tasks unblock " + id + ` "<answer>"`})
	}
	owner, err := lockTaskOwner(root, t.ID)
	if err != nil {
		return err
	}
	defer owner.Close()
	if record, claimed, err := owner.Read(); err != nil {
		return err
	} else if claimed && record.Kind == TaskOwnerFork {
		// Release refuses a fork's task, so its advice would be a dead end here.
		cause := "It is " + ui.SafeInline(TaskOwnerLabel(record)) + ", and a fork's task cannot be parked."
		if t.State == StateBlocked {
			return refuse(cause, [2]string{"Answer it:", "coop tasks unblock " + id + ` "<answer>"`})
		}
		return refuse(cause)
	} else if claimed {
		return refuse("It is claimed.", [2]string{"Release it first:", "coop tasks release " + id}, [2]string{"Then park it:", "coop tasks park " + id})
	}
	note := parkedBy + JournalActor(actor)
	switch {
	case reason != "":
		note += ": " + reason
	case t.State == StateBlocked:
		note += "; the decision stays open."
	default:
		note += "."
	}
	if err := AppendTaskLogStrict(t.Dir, note); err != nil {
		return fmt.Errorf("record the park in %s's log: %w", t.ID, err)
	}
	return MoveTaskDir(root, t, StateBacklog)
}

// tasksFolderUnblock moves a task out of 50_blocked/ back to 00_todo/ — but only if it's
// actually blocked, so a fat-fingered id can't silently reopen a done (or todo) task.
func tasksFolderUnblock(project, root string, args []string) (int, error) {
	req, parseErr := parseTaskUnblockArgs(args)
	if parseErr != nil {
		return 2, parseErr
	}
	answer := req.answer
	t, err := FindTask(root, req.id)
	if err != nil {
		return lookupExit(err), err
	}
	if req.expected != "" && (t.State != StateBlocked || answer == "") {
		return 2, errDecisionChanged
	}
	fork := taskForkName(root, t)
	decision := filepath.Join(t.Dir, "decision.md")
	if t.State == StateTodo {
		record, ok, readErr := ReadAuditReopenRecord(root, t.ID)
		if readErr != nil {
			return -1, fmt.Errorf(
				"inspect interrupted audit unblock for %s failed: %w — task remains todo; repair the host authority registry, then retry: coop tasks unblock %s",
				t.ID, readErr, t.ID,
			)
		}
		if ok && record.UnblockPending {
			if answer != "" {
				sections, err := readDecisionSections(decision)
				if err != nil {
					return -1, err
				}
				// A retry repeats the answer it gave, so on a task whose questions are all answered the
				// answer may replace one already there.
				question, refusal := answerQuestion(t, sections, req.question, answer, true)
				if refusal != nil {
					return 2, refusal
				}
				if err := recordAnswerLocked(root, t.ID, decision, question, sections[question].revision(), answer, hostAnswer); err != nil {
					return -1, fmt.Errorf(
						"update interrupted audit unblock decision %q failed: %w — task remains todo with non-authorizing pending authority; repair the decision file, then retry: coop tasks unblock %s \"<answer>\"",
						decision, err, t.ID,
					)
				}
			}
			committed, err := finishPendingAuditUnblock(project, root, t, record)
			if err != nil && committed {
				return -1, fmt.Errorf(
					"interrupted audit unblock for %s activated and the task remains todo, but releasing its authority lock failed: %w — do not retry; inspect the current task path: coop tasks path %s",
					t.ID, err, t.ID,
				)
			}
			if err != nil {
				return -1, fmt.Errorf(
					"finish interrupted audit unblock for %s failed: %w — task remains todo with non-authorizing pending authority; repair the host authority or Git history named by the error, then retry: coop tasks unblock %s",
					t.ID, err, t.ID,
				)
			}
			ui.OK("Finished unblocking task: %s", t.Title)
			ui.Note("\n  Its pending audit authority is active. The task is in todo.")
			return 0, nil
		}
		if recovered, recoverErr := finishInterruptedForkUnblock(root, t); recoverErr != nil {
			return -1, fmt.Errorf("finish interrupted fork unblock for %s: %w", t.ID, recoverErr)
		} else if recovered {
			ui.OK("Finished unblocking task: %s", t.Title)
			ui.Note("\n  Its fork assignment is paused. The task is in todo.")
			noteForkResume(project, fork)
			return 0, nil
		}
	}
	if t.State == StateInProgress {
		if record, owned, err := ReadTaskOwnerRecord(root, t.ID); err != nil {
			return -1, err
		} else if owned && record.Kind == TaskOwnerFork && record.Fork != nil {
			return unblockForkHead(project, root, t, *record.Fork, req)
		}
	}
	if t.State != StateBlocked {
		// A task already back at work may hold answers the host never recorded: written by hand, or
		// saved by a version that kept no record. With no answer given, the command records them.
		// A task whose answers the host already holds as the person's has nothing to record, and
		// is refused as any task that is not blocked.
		if answer == "" && req.question == 0 && t.HasDecision && (t.State == StateTodo || t.State == StateInProgress) {
			sourced, _, err := SourcedTaskDecisions(root, t.ID, t.Dir)
			if err != nil {
				return -1, err
			}
			if slices.ContainsFunc(sourced, func(d SourcedDecision) bool { return d.Answered && d.Source != AnswerFromHost }) {
				confirmed, err := confirmFileAnswersLocked(root, t.ID, decision)
				if err != nil {
					return -1, err
				}
				ui.OK("Recorded the answers in decision.md: %s", t.Title)
				printConfirmedAnswers(confirmed)
				return 0, nil
			}
		}
		return 1, fmt.Errorf("%s is not blocked (it's %s) — nothing to unblock", t.ID, StateLabel(t.State))
	}
	// The optional inline answer makes deciding one command — no open-file/edit/save round-trip.
	// Don't unblock into a state lint rejects: a todo task with an UNRESOLVED decision.md is the
	// inconsistency lint flags. Require every question answered — inline, or pre-written in
	// decision.md — or the task stays blocked.
	sections, err := readDecisionSections(decision)
	if err != nil {
		return -1, err
	}
	question := 0
	if answer != "" {
		var refusal error
		if question, refusal = answerQuestion(t, sections, req.question, answer, false); refusal != nil {
			return 2, refusal
		}
		if req.expected != "" && (sections[question].Answered || sections[question].snapshotKey != req.expected) {
			return 2, errDecisionChanged
		}
	} else if t.HasDecision && !allAnswered(sections) {
		refusal := &ui.UsageError{
			Headline: fmt.Sprintf("Task %q has no resolution yet", t.ID),
			Cause:    "Write the answer on the Resolution line of its decision.md, or give it here.\n" + waitingAnswerNote,
			Rows:     [][2]string{{"Example:", fmt.Sprintf("coop tasks unblock %s \"<answer>\"", req.id)}, {"Help:", "coop help tasks unblock"}},
		}
		if len(sections) > 1 {
			refusal.Headline = fmt.Sprintf("Task %q has %d of %d questions answered", t.ID, answeredCount(sections), len(sections))
			refusal.Cause = "Write each answer on its question's Resolution line in decision.md, or give it here.\n" + waitingAnswerNote
			refusal.Choices = questionList(t, sections, true)
			refusal.Rows[0][1] = fmt.Sprintf("coop tasks unblock %s --question <n> \"<answer>\"", req.id)
		}
		return 2, refusal
	}
	// With no answer given, the answers are the ones already in decision.md. The person running
	// this command on the host takes them as theirs, so the host records them, and the lines below
	// show exactly what it recorded.
	var confirmed []ConfirmedAnswer
	if answer == "" && t.HasDecision {
		if confirmed, err = confirmFileAnswersLocked(root, t.ID, decision); err != nil {
			return -1, unblockRetryError(t.ID, false, &unblockStageError{stage: "decision answer record", state: StateBlocked, err: err})
		}
	}
	outcome, err := resolveAndUnblock(project, root, t, question, sections[question].revision(), answer)
	if err != nil {
		return -1, unblockRetryError(t.ID, answer != "", err)
	}
	if outcome.open != nil {
		ui.OK("Saved your answer to question %d of %d: %s", question+1, len(outcome.open), questionText(t, outcome.open[question]))
		ui.Note("\n  %d of %d answered. Still open:", answeredCount(outcome.open), len(outcome.open))
		for i, s := range outcome.open {
			if !s.Answered {
				ui.Note("\n  %d. %s\n     coop tasks unblock %s --question %d \"<answer>\"", i+1, questionText(t, s), ui.SafeInline(t.ID), i+1)
			}
		}
		return 0, nil
	}
	commit := outcome.commit
	ui.OK("Unblocked task: %s", t.Title)
	if answer != "" {
		ui.Note("\nYour answer is saved in decision.md. The task is back in todo.")
	} else {
		ui.Note("\n  The task is back in todo.")
		printConfirmedAnswers(confirmed)
	}
	if commit != "" {
		ui.Note("%s\n  %s", closesWithoutACommitNote, commit)
	}
	noteClaimedTask(project, root, t.ID)
	noteForkResume(project, fork)
	return 0, nil
}

// unblockForkHead is unblock on a task a fork holds in progress: a person at a terminal accepts the
// commit at the fork's HEAD as the task's work (acceptForkHeadCommit). It takes no answer, since no
// question is open.
func unblockForkHead(project, root string, t Item, owner ForkTaskOwner, req unblockRequest) (int, error) {
	if !stdinIsTerminal() {
		return 2, errAcceptForkHeadNeedsTerminal
	}
	id := ui.SafeInline(t.ID)
	if req.answer != "" || req.question != 0 {
		return 2, &ui.UsageError{
			Headline: fmt.Sprintf("Task %q is in progress in fork %s and takes no answer", t.ID, owner.Fork.Name),
			Rows:     [][2]string{{"Accept the fork's commit:", "coop tasks unblock " + id}, {"Help:", "coop help tasks unblock"}},
		}
	}
	commit, err := acceptForkHeadCommit(project, root, t, owner)
	if err != nil {
		var refusal *ui.UsageError
		if errors.As(err, &refusal) {
			return 1, err
		}
		return -1, err
	}
	ui.OK("Accepted the fork's commit for task: %s", t.Title)
	ui.Note("%s\n  %s", closesWithoutACommitNote, commit)
	noteForkResume(project, owner.Fork.Name)
	return 0, nil
}

// answerQuestion is the question (0-based) an answer given to coop tasks unblock goes to: question n
// when n is given, else the first open one, else the only one there is, whose answer is replaced as
// before several questions existed. It refuses a number past the last question, a question that holds
// a different answer unless replace allows it, an answer a question already holds while another is
// open (repeatedAnswer), and, on a task whose several questions are all answered, an answer that
// does not say which it is for.
func answerQuestion(t Item, sections []decisionSection, n int, answer string, replace bool) (int, error) {
	id := ui.SafeInline(t.ID)
	help := [2]string{"Help:", "coop help tasks unblock"}
	nextStep := func() [2]string {
		for i, s := range sections {
			if !s.Answered {
				return [2]string{"Answer an open one:", fmt.Sprintf("coop tasks unblock %s --question %d \"<answer>\"", id, i+1)}
			}
		}
		return [2]string{"Finish it:", "coop tasks unblock " + id}
	}
	switch {
	case n > len(sections):
		return 0, &ui.UsageError{
			Headline: fmt.Sprintf("Task %q has no question %d", t.ID, n),
			Cause:    fmt.Sprintf("Its decision.md asks %s.", ui.Count(len(sections), "question")),
			Choices:  questionList(t, sections, false),
			Rows:     [][2]string{{"Example:", fmt.Sprintf("coop tasks unblock %s --question 1 \"<answer>\"", id)}, help},
		}
	case n > 0:
		if s := sections[n-1]; s.Answered && s.Answer != answer && !replace {
			return 0, &ui.UsageError{
				Headline: fmt.Sprintf("Question %d of task %q is already answered", n, t.ID),
				Cause:    fmt.Sprintf("Its answer is %q.\nTo change it, edit its Resolution line in decision.md.", sanitizeCell(s.Answer)),
				Rows:     [][2]string{nextStep(), help},
			}
		}
		return n - 1, nil
	}
	if k, retry, ok := repeatedAnswer(sections, answer); ok {
		if retry {
			return k, nil
		}
		return 0, &ui.UsageError{
			Headline: fmt.Sprintf("Question %d of task %q already has this answer", k+1, t.ID),
			Cause:    "Name the question this answer is for: its number saves it again, or give an open question's number.",
			Choices:  questionList(t, sections, false),
			Rows:     [][2]string{{"Example:", fmt.Sprintf("coop tasks unblock %s --question <n> \"<answer>\"", id)}, help},
		}
	}
	for i, s := range sections {
		if !s.Answered {
			return i, nil
		}
	}
	if len(sections) == 1 {
		return 0, nil
	}
	refusal := &ui.UsageError{
		Headline: fmt.Sprintf("Every question of task %q is answered", t.ID),
		Cause:    "To change an answer, edit its Resolution line in decision.md.",
		Choices:  questionList(t, sections, false),
		Rows:     [][2]string{nextStep(), help},
	}
	if replace {
		refusal.Cause = "Name the question this answer replaces."
		refusal.Rows[0] = [2]string{"Example:", fmt.Sprintf("coop tasks unblock %s --question <n> \"<answer>\"", id)}
	}
	return 0, refusal
}

// questionText is a question as a person reads it: sanitized, and named by the task's title when its
// section has no heading to ask it.
func questionText(t Item, s decisionSection) string {
	if s.Question == "" {
		return sanitizeCell(t.Title)
	}
	return sanitizeCell(s.Question)
}

// questionList is a task's questions as numbered lines for a refusal, each answered one with its
// answer; onlyOpen keeps the open ones.
func questionList(t Item, sections []decisionSection, onlyOpen bool) []string {
	var list []string
	for i, s := range sections {
		if onlyOpen && s.Answered {
			continue
		}
		line := fmt.Sprintf("%d. %s", i+1, questionText(t, s))
		if s.Answered {
			line += " — answered: " + sanitizeCell(s.Answer)
		}
		list = append(list, line)
	}
	return list
}

// closesWithoutACommitNote introduces the commit an answered unblock lets the next worker close the
// task over, so the person sees which commit their answer covers.
const closesWithoutACommitNote = "The next worker may close it without a new commit, since its commit is already in history:"

// taskForkName is the fork that holds a task in the project's queue, or "" when none does or its
// owner record cannot be read: the name only labels what a person sees, and the commands that act
// on the task read the record themselves.
func taskForkName(root string, item Item) string {
	record, owned, err := readTaskOwnerRecordOf(root, item)
	if err != nil || !owned || record.Kind != TaskOwnerFork || record.Fork == nil {
		return ""
	}
	return record.Fork.Fork.Name
}

// forkResumeNote tells a person who answered a fork's decision how the fork goes on: its loop picks
// the task up by itself, and a stopped loop resumes with the board's restart command. The person
// types that command in the folder they are in, so outside the project, in the fork's own checkout
// say, it starts with a cd to the project.
func forkResumeNote(project, fork string) string {
	restart := "coop fork " + fork + " --loop -d"
	if project != "" {
		here, _, _ := box.FindRepo() // "" outside a project
		restart = box.CommandIn(here, project, restart)
	}
	return "Fork " + fork + " picks it up on its next pass. If its loop has stopped, resume it: " + restart
}

func noteForkResume(project, fork string) {
	if fork != "" {
		ui.Note("\n  %s", forkResumeNote(project, fork))
	}
}

// noteBoundTask tells a person who unblocks or claims a task that its commit is already in history.
func noteBoundTask(project, id string) {
	if fact, remedy := boundTaskNote(project, id); fact != "" {
		ui.Note("\n  %s\n  %s", fact, remedy)
	}
}

// noteClaimedTask is noteBoundTask for a claim, and for an unblock that sends a task a final review
// reopened back to todo. On such a task the reopen's rule replaces the advice that further commits
// may carry the trailer: such a commit strands it.
func noteClaimedTask(project, root, id string) {
	reopened := ReopenedClaimNote(root, id)
	if reopened == "" {
		noteBoundTask(project, id)
		return
	}
	if fact, _ := boundTaskNote(project, id); fact != "" {
		ui.Note("\n  %s\n  %s", fact, reopened)
		return
	}
	ui.Note("\n  %s", reopened)
}

// resolutionIsAnswer reports whether text on the Resolution line is an answer: not empty, not a
// comment or <…> placeholder, not punctuation alone, and not a note that the answer is still to come.
func resolutionIsAnswer(r string) bool {
	if strings.HasPrefix(r, "<!--") || isPlaceholder(r) {
		return false
	}
	words := strings.FieldsFunc(strings.ToLower(r), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) })
	return len(words) > 0 && !waitingResolution.MatchString(strings.Join(words, " "))
}

// waitingResolution matches a Resolution, reduced to its lowercase words, that opens by saying the
// answer has not come yet. Agents have filled the line with notes such as "pending owner direction",
// and the owner took them for answers. Only the opening is read, because a note can run on ("Pending
// the user's answer. The work so far is committed.") while an answer leads with the decision
// ("Publish it, the pending review is fine"). That asks "Pending review is fine, publish it" again:
// nothing here can tell it from a note, and asking is the safe way to be wrong.
//
// Words that decide nothing may come first ("owner decision pending"). The last group counts only
// alone, since each of them also starts a real answer ("None of them", "Not yet, after the launch").
// An apostrophe splits a word in two, hence the "s" of "owner's" and "hasn t".
var waitingResolution = regexp.MustCompile(
	`^(((the|your|this) )?(([0-9]+|blocked|still|currently|remains|open|is|has|owner|user|human|s|` +
		`question|answer|decision|resolution|response|input|direction|approval|review) )+)?` +
		`((pending|await(ing|ed|s)|wait(ing|s) (for|on|to)|tbd|tbc|undecided|unanswered|unresolved|open question|` +
		`to be (decided|determined|answered|confirmed|resolved|filled)|` +
		`(not|hasn t) (yet )?(answered|decided|resolved|responded)|` +
		`(no (answer|decision|resolution|response)|none|nothing) yet|` +
		`needs? ((your|an?|the|owner|user|human|s) )*(answer|decision|input|direction|response))( |$)|` +
		`(waiting|todo|to do|open|none|not yet|no (answer|decision|resolution|response))$)`)

// waitingAnswerNote is what a person is told wherever an answer is refused for reading as a note.
const waitingAnswerNote = "Start the answer with what to do: text that opens with a word like pending, awaiting or TBD reads as still to come."

type unblockStageError struct {
	stage, artifact, state string
	answerSaved            bool // the person's answer is already in decision.md
	err                    error
}

func (e *unblockStageError) Error() string { return e.err.Error() }
func (e *unblockStageError) Unwrap() error { return e.err }

func unblockRetryError(id string, hasAnswer bool, err error) error {
	var failure *unblockStageError
	if errors.As(err, &failure) && failure.state == StateTodo {
		return fmt.Errorf(
			"unblock %s moved the task to todo, but %s failed: %w — do not retry; inspect the current task path: coop tasks path %s",
			id, failure.stage, err, id,
		)
	}
	if failure != nil && failure.state == "" {
		return fmt.Errorf(
			"unblock %s failed during %s and could not restore a known task state: %w — inspect the current path before retrying: coop tasks path %s",
			id, failure.stage, err, id,
		)
	}
	command := "coop tasks unblock " + id
	blocked := "task remains blocked"
	if failure != nil && failure.answerSaved {
		blocked = "task remains blocked, and your answer is saved in decision.md"
	} else if hasAnswer {
		command += ` "<answer>"`
	}
	stage := "unblock transition"
	remedy := "fix the task state named by the error"
	if errors.As(err, &failure) {
		stage = failure.stage
		switch failure.stage {
		case "audit authority validation":
			remedy = "inspect the commits and review authority named by the error"
		case "decision write":
			remedy = fmt.Sprintf("make %q a writable regular decision file", failure.artifact)
		case "fork decision copy":
			remedy = "repair the fork's copy of the task named by the error"
		case "task folder move":
			remedy = "remove or repair the source/destination task folder named by the error"
		case "audit authority persistence":
			remedy = "repair the host task-authority registry entry named by the error"
		}
	}
	return fmt.Errorf(
		"unblock %s failed during %s: %w — %s; %s, then retry: %s",
		id, stage, err, blocked, remedy, command,
	)
}

// unblockOutcome is what resolveAndUnblock did: open holds the task's questions when the answer left
// some of them open and the task stays blocked; otherwise the task is in todo, and commit is the one
// the next worker may close it over ("" when the unblock allows no such close).
type unblockOutcome struct {
	commit string
	open   []decisionSection
}

// resolveAndUnblock records answer (if non-empty) as the answer to question i (0-based) of the task's
// decision.md while that question still has the digest asked (recordAnswer), then, once every question is
// answered, returns the task to 00_todo/ — NOT
// 10_in_progress/: in_progress is the "an agent is on this" lock taken by `claim`, so a
// just-unblocked task with nobody on it belongs in the queue as available work; the resolved
// decision.md rides along as the audit trail. Shared by `unblock` and the -i browser. An answer that
// leaves another question open leaves the task blocked, since an unanswered question is still a
// one-way door nobody decided.
//
// The answer is saved before anything can refuse the unblock, so a refusal never loses what the
// person typed. A saved answer alone moves no task with audit authority: the loop's pre-flight
// leaves those to this command (UnblockResolved). Only an answer given here lets the next worker
// close, without a new commit, a task its own attempt committed and then blocked.
func resolveAndUnblock(project, root string, t Item, i int, asked, answer string) (unblockOutcome, error) {
	decision := filepath.Join(t.Dir, "decision.md")
	if answer != "" {
		// An interactive unblock holds the owner lock while it saves its answer and moves
		// the folder. Keep this write on the blocked side of that same move.
		if err := recordAnswerLocked(root, t.ID, decision, i, asked, answer, hostAnswer); err != nil {
			return unblockOutcome{}, &unblockStageError{stage: "decision write", artifact: decision, state: StateBlocked, err: err}
		}
		sections, err := readDecisionSections(decision)
		if err != nil {
			return unblockOutcome{}, &unblockStageError{stage: "decision read", artifact: decision, state: StateBlocked, answerSaved: true, err: err}
		}
		if !allAnswered(sections) {
			return unblockOutcome{open: sections}, nil
		}
	}
	commit, err := returnBlockedToTodo(project, root, t, answer != "")
	var failure *unblockStageError
	if answer != "" && errors.As(err, &failure) {
		failure.answerSaved = true
	}
	return unblockOutcome{commit: commit}, err
}

// returnBlockedToTodo is the unblock itself, once any answer is in decision.md.
func returnBlockedToTodo(project, root string, t Item, answered bool) (string, error) {
	transition, err := prepareBlockedAuditReopenUnblock(project, root, t, answered)
	if err != nil {
		return "", &unblockStageError{stage: "audit authority validation", state: StateBlocked, err: err}
	}
	// A fork works from its own copy of the task and reads the answer there, so the answer goes
	// into that copy too. The lease the transition holds keeps the fork's worker off it meanwhile.
	// Any other assignment phase is refused below, as before.
	owner, owned, err := ReadTaskClaim(root, t.ID)
	if err != nil {
		return "", &unblockStageError{stage: "owner record inspection", state: StateBlocked, err: transition.finish(err)}
	}
	if owned && owner.Kind == TaskOwnerFork && owner.Fork != nil &&
		(owner.Fork.Phase == ForkAssignmentBlocked || owner.Fork.Phase == ForkAssignmentPaused) {
		if err := syncForkDecision(project, root, t.ID, *owner.Fork, false); err != nil {
			err = fmt.Errorf("copy the answer into fork %s's copy of the task under %s: %w", owner.Fork.Fork.Name, owner.Fork.Projection, err)
			return "", &unblockStageError{stage: "fork decision copy", state: StateBlocked, err: transition.finish(err)}
		}
	}
	if err := moveBlockedAuditUnblock(root, t, transition); err != nil {
		return "", err
	}
	// Journal the answer the task came back with. Best-effort: the unblock already holds.
	dir := filepath.Join(root, StateTodo, t.ID)
	recorded, _ := recordedAnswers(filepath.Join(dir, "decision.md"))
	appendTaskLog(dir, unblockedNote(recorded))
	if note := transition.movedNote(); note != "" {
		appendTaskLog(dir, note)
	}
	commit := transition.answeredCommit()
	if commit != "" {
		appendTaskLog(dir, "Unblock lets the next worker close this task without a new commit, since its commit is already in history: "+commit)
	}
	return commit, nil
}

// confirmFileAnswersLocked is confirmFileAnswers under the task's owner lock.
func confirmFileAnswersLocked(root, id, decPath string) ([]ConfirmedAnswer, error) {
	owner, err := lockTaskOwner(root, id)
	if err != nil {
		return nil, err
	}
	confirmed, err := confirmFileAnswers(root, id, decPath)
	return confirmed, errors.Join(err, owner.Close())
}

// printConfirmedAnswers prints each answer coop tasks unblock took from decision.md and recorded as
// the person's, one line each.
func printConfirmedAnswers(confirmed []ConfirmedAnswer) {
	for _, c := range confirmed {
		ui.Note("  Recorded as your answer to question %d: %s", c.Number, sanitizeCell(answerLine(c.Answer)))
	}
}

// unblockedNote is the log line an unblock leaves: the answers the task came back with
// (joinedAnswers), if it has any.
func unblockedNote(answer string) string {
	if answer == "" {
		return "Unblocked"
	}
	return "Unblocked: " + answer
}

// changedAnswer opens the log.md note for an answer typed in `coop tasks decisions -i` after the task
// was back in todo, which replaced the answer it came back with (coopLogNotes).
const changedAnswer = "Answer changed: "

// moveBlockedAuditUnblock writes a non-authorizing pending record, moves the folder, then activates
// the replacement. A crash at either boundary remains fail-closed: blocked+pending is explicitly
// retryable, while todo+pending requires the explicit host unblock recovery under the same lock.
func moveBlockedAuditUnblock(root string, t Item, transition *blockedAuditUnblock) error {
	if err := transition.markPending(); err != nil {
		return &unblockStageError{
			stage: "audit authority persistence", state: StateBlocked,
			err: transition.finish(err),
		}
	}
	ownerLock, err := lockTaskOwner(root, t.ID)
	if err != nil {
		return &unblockStageError{
			stage: "owner record lock", state: StateBlocked,
			err: transition.finish(errors.Join(err, transition.restorePrevious())),
		}
	}
	ownerRecord, owned, earlier, err := ownerLock.readClaim()
	if err != nil {
		return &unblockStageError{
			stage: "owner record inspection", state: StateBlocked,
			err: transition.finish(errors.Join(err, ownerLock.Close(), transition.restorePrevious())),
		}
	}
	ownerChanged := false
	rollbackOwner := func() error {
		// A claim made on an earlier folder cannot be written on this one, so it stays cleared.
		if !ownerChanged || earlier {
			return nil
		}
		return ownerLock.Write(ownerRecord)
	}
	if owned && ownerRecord.Kind == TaskOwnerFork {
		if ownerRecord.Fork == nil || (ownerRecord.Fork.Phase != ForkAssignmentBlocked && ownerRecord.Fork.Phase != ForkAssignmentPaused) {
			return &unblockStageError{
				stage: "owner record validation", state: StateBlocked,
				err: transition.finish(errors.Join(fmt.Errorf("fork assignment is not blocked or paused"), ownerLock.Close(), transition.restorePrevious())),
			}
		}
		if ownerRecord.Fork.Phase == ForkAssignmentBlocked {
			next := ownerRecord
			fork := *ownerRecord.Fork
			next.Fork = &fork
			next.Fork.Phase = ForkAssignmentPaused
			next.Fork.CandidateID = ""
			next.Fork.ProjectionDigest = ""
			next.Fork.UpdatedAt = time.Now().UTC()
			if err := ownerLock.Write(next); err != nil {
				return &unblockStageError{
					stage: "fork assignment resume", state: StateBlocked,
					err: transition.finish(errors.Join(err, ownerLock.Close(), transition.restorePrevious())),
				}
			}
			ownerChanged = true
		}
	} else if owned {
		if err := removeTaskOwnerRecordFile(root, t.ID); err != nil {
			return &unblockStageError{
				stage: "owner record cleanup", state: StateBlocked,
				err: transition.finish(errors.Join(err, ownerLock.Close(), transition.restorePrevious())),
			}
		}
		ownerChanged = true
	}
	if err := renameTaskDir(root, t, StateTodo); err != nil {
		return &unblockStageError{
			stage: "task folder move", state: StateBlocked,
			err: transition.finish(errors.Join(err, rollbackOwner(), ownerLock.Close(), transition.restorePrevious())),
		}
	}
	moved := t
	moved.State = StateTodo
	moved.Dir = filepath.Join(root, StateTodo, t.ID)
	if err := transition.persist(); err != nil {
		rollbackErr := renameTaskDir(root, moved, StateBlocked)
		var recordRollbackErr error
		if rollbackErr == nil {
			recordRollbackErr = errors.Join(rollbackOwner(), transition.restorePrevious())
		}
		state := StateBlocked
		if rollbackErr != nil {
			state = ""
		}
		return &unblockStageError{
			stage: "audit authority persistence", state: state,
			err: transition.finish(errors.Join(err, rollbackErr, recordRollbackErr, ownerLock.Close())),
		}
	}
	noteTaskMove(root, t, StateTodo)
	// This unblock answered the note. One left behind only lets a later unblock check the same commit
	// again, so failing to remove it keeps the unblock.
	if transition.committedBlock != "" {
		if err := removeCommittedBlock(root, transition.committedBlock); err != nil {
			return &unblockStageError{stage: "committed-block note cleanup", state: StateTodo, err: transition.finish(errors.Join(err, ownerLock.Close()))}
		}
	}
	if err := ownerLock.Close(); err != nil {
		return &unblockStageError{stage: "owner record lock release", state: StateTodo, err: transition.finish(err)}
	}
	if err := transition.finish(nil); err != nil {
		return &unblockStageError{stage: "host authority lock release", state: StateTodo, err: err}
	}
	return nil
}

// MoveTaskDir renames a task's folder into root/newState, creating the state dir if needed. If the
// id already exists in newState (a torn move or a stray duplicate across states), it refuses with an
// actionable message rather than letting os.Rename fail with a raw "file exists" and stranding the
// task. (ReadTaskTree dedups such a duplicate on the READ side; this guards the WRITE side.) The
// queue is opened once and both state folders from it, each a real folder, and the rename goes
// through their handles: a box that swaps a state folder for a link cannot send the task elsewhere.
func MoveTaskDir(root string, t Item, newState string) error {
	if err := renameTaskDir(root, t, newState); err != nil {
		return err
	}
	noteTaskMove(root, t, newState)
	return nil
}

// A transaction can rename first and record the move only once it commits.
// Rolling a rename back must not add a transition to the restored log.
func renameTaskDir(root string, t Item, newState string) error {
	fromState := filepath.Base(filepath.Dir(t.Dir))
	if filepath.Clean(t.Dir) != filepath.Join(root, fromState, t.ID) {
		return fmt.Errorf("can't move %s: its folder %q is not in the task queue %q", t.ID, t.Dir, root)
	}
	queue, err := openQueueRoot(root)
	if err != nil {
		return fmt.Errorf("open task queue: %w", err)
	}
	defer queue.Close()
	if _, err := queue.Lstat(filepath.Join(fromState, t.ID)); err == nil && fromState == newState {
		return nil
	}
	err = moveBetweenStates(queue, root, fromState, newState, t.ID)
	if err == nil {
		return nil
	}
	// Whatever step failed, a source folder that is gone means a concurrent move won the race, also
	// one to the SAME state, whose folder is then no duplicate. Report it as the actionable message
	// this guard promises, not a raw ENOENT.
	if _, gone := queue.Lstat(filepath.Join(fromState, t.ID)); errors.Is(gone, os.ErrNotExist) {
		return fmt.Errorf("can't move %s: it %w — re-run 'coop tasks'", t.ID, errTaskMoved)
	}
	return err
}

// errTaskMoved is a task another process moved to another state first.
var errTaskMoved = errors.New("changed state under us (a concurrent move won)")

func moveBetweenStates(queue *os.Root, root, fromState, newState, id string) error {
	if _, err := queue.Lstat(filepath.Join(newState, id)); err == nil {
		return fmt.Errorf("can't move %s to %s/: a task folder with that ID already exists at %q. Review both task folders and resolve the duplicate before retrying", id, StateLabel(newState), filepath.Join(root, newState, id))
	}
	if err := queue.Mkdir(newState, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return moveProjectedTask(queue, fromState, newState, id)
}

func noteTaskMove(root string, t Item, newState string) {
	fromState := filepath.Base(filepath.Dir(t.Dir))
	if fromState == newState {
		return
	}
	dest := filepath.Join(root, newState, t.ID)
	// Recording a transition is best effort, like the timed block notes.
	_ = AppendTaskLogStrict(dest, transitionNote(fromState, newState))
	if fromState == StateBlocked || newState == StateBlocked {
		noteBlockedMove(dest, newState == StateBlocked)
	}
	// The host's record of the person's answers belongs to one stay in 50_blocked/.
	if newState == StateBlocked {
		decisionAnswersEnteredBlocked(root, t.ID)
	} else if fromState == StateBlocked {
		decisionAnswersLeftBlocked(root, t.ID)
	}
}

// openRealRoot opens path, which must be a real folder and not a link, as an os.Root.
func openRealRoot(path string) (*os.Root, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a link or not a real directory", path)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	if after, err := root.Stat("."); err != nil || !os.SameFile(before, after) {
		root.Close()
		return nil, errors.Join(err, fmt.Errorf("%s changed while it was opened", path))
	}
	return root, nil
}

// removeTaskFolder deletes t's folder through its state folder's handle, so a state folder a box
// swapped for a link cannot point the deletion at another folder.
func removeTaskFolder(root string, t Item) error {
	fromState := filepath.Base(filepath.Dir(t.Dir))
	if filepath.Clean(t.Dir) != filepath.Join(root, fromState, t.ID) {
		return fmt.Errorf("can't delete %s: its folder %q is not in the task queue %q", t.ID, t.Dir, root)
	}
	queue, err := openQueueRoot(root)
	if err != nil {
		return fmt.Errorf("open task queue: %w", err)
	}
	defer queue.Close()
	state, err := openRealSubroot(queue, fromState)
	if err != nil {
		return err
	}
	defer state.Close()
	if info, err := state.Lstat(t.ID); err != nil {
		return err
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("task folder %q is a link or not a real directory", t.Dir)
	}
	return state.RemoveAll(t.ID)
}

// removeTaskTmp deletes only taskDir/tmp, through the task folder's handle (OpenTaskMetadataRoot):
// the task folder and its state folder must be real folders, not links, and a tmp link is unlinked
// without following it, as are links nested below a real tmp. Missing tmp is the normal case.
func removeTaskTmp(taskDir string) error {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return fmt.Errorf("inspect task folder: %w", err)
	}
	defer root.Close()
	tmpDir := filepath.Join(taskDir, "tmp")
	if _, err := root.Lstat("tmp"); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect %q: %w", tmpDir, err)
	}
	if err := root.RemoveAll("tmp"); err != nil {
		return fmt.Errorf("remove %q: %w", tmpDir, err)
	}
	if _, err := root.Lstat("tmp"); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return fmt.Errorf("remove %q: path still exists", tmpDir)
		}
		return fmt.Errorf("verify removal of %q: %w", tmpDir, err)
	}
	return nil
}

// taskTmpCleaner is a narrow test seam for proving that every completion path propagates a cleanup
// error. Production always uses removeTaskTmp.
var taskTmpCleaner = removeTaskTmp

const (
	taskStateStatus = "**Status:**"
	taskStateDone   = "**Done so far:**"
	taskStateNext   = "**Next action:**"
	taskStateTraps  = "**Traps:**"
)

func normalizeCompletedTaskState(id, taskDir string) error {
	return NormalizeTaskState(id, taskDir, "complete", "none", "—", "—")
}

// NormalizeTaskState atomically replaces only Coop-owned lifecycle fields in a valid state.md.
// Agent-authored summaries, traps, headings, and surrounding prose remain byte-for-byte apart
// from those two values, each with the lines it wraps onto (replaceStateValue). A state.md without each of the four fields once, in the order ReadTaskState
// reads them, is rewritten whole: a Done so far or Traps field found once keeps all its lines, and
// the old lines the new file does not keep are quoted in log.md (keepRewrittenStateText), so the
// rewrite loses nothing the agent wrote.
func NormalizeTaskState(id, taskDir, statusValue, nextValue, doneFallback, trapsFallback string) error {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := normalizeTaskStateRoot(id, root, statusValue, nextValue, doneFallback, trapsFallback); err != nil {
		return fmt.Errorf("normalize %q: %w", filepath.Join(taskDir, "state.md"), err)
	}
	return nil
}

func normalizeTaskStateRoot(id string, root *os.Root, statusValue, nextValue, doneFallback, trapsFallback string) error {
	body, err := ReadTaskMetadataFile(root, "state.md")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read state.md: %w", err)
	}
	lines := strings.Split(string(body), "\n")
	status := labeledLineIndexes(lines, taskStateStatus)
	done := labeledLineIndexes(lines, taskStateDone)
	next := labeledLineIndexes(lines, taskStateNext)
	traps := labeledLineIndexes(lines, taskStateTraps)
	var out string
	// Once each is not enough: ReadTaskState also needs the four in this order, and a file left with
	// them in another one would stay unreadable to it after every move.
	if err == nil && len(status) == 1 && len(done) == 1 && len(next) == 1 && len(traps) == 1 &&
		status[0] < done[0] && done[0] < next[0] && next[0] < traps[0] {
		// The later field first, so the earlier one's index still holds.
		lines = replaceStateValue(lines, next[0], taskStateNext+" "+nextValue)
		lines = replaceStateValue(lines, status[0], taskStateStatus+" "+statusValue)
		out = strings.Join(lines, "\n")
	} else {
		title := "# State — " + id
		doneField, trapsField := keptField(lines, taskStateDone), keptField(lines, taskStateTraps)
		out = fmt.Sprintf("%s\n\n%s %s\n%s\n%s %s\n%s\n", title,
			taskStateStatus, statusValue, cmp.Or(doneField, taskStateDone+" "+doneFallback),
			taskStateNext, nextValue, cmp.Or(trapsField, taskStateTraps+" "+trapsFallback))
		// Before the write: a rewrite that stops between the two finds the old file again.
		keepRewrittenStateText(root, lines, title+"\n"+doneField+"\n"+trapsField)
	}
	if err == nil && string(body) == out {
		return nil
	}
	if err := AtomicWriteTaskFile(root, "state.md", []byte(out)); err != nil {
		return fmt.Errorf("write state.md: %w", err)
	}
	return nil
}

// stateRewriteNote opens every log.md note about a rewritten state.md (coopLogNotes), whatever the
// note goes on to say. stateUnkept names the old lines such a note is about. stateQuote starts each
// quoted line, so no old line reads as a field of state.md, or as a bullet or a heading of its own
// in log.md.
const (
	stateRewriteNote = "co:op rewrote state.md because it did not have Status, Done so far, Next action and Traps once each"
	stateUnkept      = "that the new file does not keep and this log has not quoted before"
	stateQuote       = "  > "
)

// stateNote is a note about a rewritten state.md that goes on to say rest.
func stateNote(rest string) string { return stateRewriteNote + ", in that order. " + rest }

// keepRewrittenStateText appends one note to log.md that quotes the lines of old, a state.md about
// to be rewritten, that are neither in kept, the lines the new file keeps from it, nor quoted in
// log.md by an earlier note of this kind. The note never stops the rewrite, which a task's move
// depends on: when log.md cannot take it, state.md is still written, and when only part fits, the
// note says how much.
//
// The rewrites of one task add to log.md only what is new to it. A rewrite repeated over the same
// old file, after a stop or at a fork's next hand-back, adds nothing, and a file its agent wrote
// again with one line changed adds that line. So kept leaves out the Status and Next action the
// caller sets and the text it gives a field without one: an old line that happens to match one of
// them is quoted too, or the same old file would quote other lines under another caller's values.
func keepRewrittenStateText(root *os.Root, old []string, kept string) {
	// A log that cannot be read counts as empty here. The append makes its own checks.
	log, _, _ := readOptionalTaskMetadataFile(root, "log.md")
	held := stateLinesQuotedIn(string(log))
	for _, line := range strings.Split(kept, "\n") {
		held[line] = true
	}
	var rest []string
	for _, line := range old {
		if strings.TrimSpace(line) != "" && !held[line] {
			rest = append(rest, line)
		}
	}
	if len(rest) == 0 {
		return
	}
	note := stateNote("The old lines "+stateUnkept+":") + quotedStateLines(rest)
	// Half the room log.md has left, so the notes after this one still fit. A log at its limit
	// refuses every later note, and the moves that record one fail on that.
	if room := (taskMetadataFileLimit - len(log)) / 2; len(taskLogNote(note)) > room {
		note = shortenedStateNote(rest, room)
	}
	// A note with the count alone quotes no line to tell it by, so the log is asked for all of it.
	if note == "" || strings.Contains(string(log), taskLogNote(note)) {
		return
	}
	_ = appendTaskLogNoteIn(root, note)
}

func quotedStateLines(lines []string) string {
	var b strings.Builder
	for _, line := range lines {
		b.WriteString("\n" + stateQuote + line)
	}
	return b.String()
}

// stateLinesQuotedIn are the lines that log, a log.md, quotes under its notes about a rewritten
// state.md, each without its stateQuote. A line quoted under anything else is not one of them: only
// Coop's note says the line was in a state.md.
func stateLinesQuotedIn(log string) map[string]bool {
	quoted := make(map[string]bool)
	underNote := false
	for _, line := range strings.Split(log, "\n") {
		if text, ok := strings.CutPrefix(line, stateQuote); ok && underNote {
			quoted[text] = true
			continue
		}
		underNote = strings.HasPrefix(line, "- "+stateRewriteNote)
	}
	return quoted
}

// shortenedStateNote is the note for rest when it does not fit in room bytes of log.md: the first
// lines that do, with a count of all of them, or the count alone when no line does. It is "" when
// room does not take that either.
func shortenedStateNote(rest []string, room int) string {
	all := ui.Count(len(rest), "old line")
	first := func(n int) string {
		return stateNote(fmt.Sprintf("Only the first %d of %s %s fit in log.md:", n, all, stateUnkept))
	}
	left := room - len(taskLogNote(first(len(rest)))) // the longest this line gets: no n has more digits
	n := 0
	for ; n < len(rest) && len(stateQuote)+len(rest[n])+1 <= left; n++ {
		left -= len(stateQuote) + len(rest[n]) + 1
	}
	if n > 0 {
		return first(n) + quotedStateLines(rest[:n])
	}
	none := stateNote("log.md has no room for " + all + " " + stateUnkept + ".")
	if len(taskLogNote(none)) > room {
		return ""
	}
	return none
}

// replaceStateValue puts field in place of the field at lines[at] and of the lines its value wraps
// onto. An agent wraps a long value at a fixed width; replacing only the first line would leave
// the rest of the old sentence under the new value. The wrapped lines end at a blank line, the next
// "**Key:**" field, a heading, a list item or a quote, so a paragraph of its own stays.
func replaceStateValue(lines []string, at int, field string) []string {
	end := at + 1
	for end < len(lines) && continuesStateValue(lines[end]) {
		end++
	}
	return slices.Concat(lines[:at], []string{field}, lines[end:])
}

func continuesStateValue(line string) bool {
	text := strings.TrimSpace(line)
	if text == "" {
		return false
	}
	return !slices.ContainsFunc([]string{"**", "#", "- ", "* ", ">"}, func(start string) bool {
		return strings.HasPrefix(text, start)
	})
}

// keptField is label's field as a rewritten state.md keeps it: the label's line and the lines under
// it up to the next label, as they were. It is "" when lines do not have the label once or the field
// says nothing, and the caller's own text takes its place.
func keptField(lines []string, label string) string {
	indexes := labeledLineIndexes(lines, label)
	if len(indexes) != 1 {
		return ""
	}
	start, end := indexes[0], indexes[0]+1
	for end < len(lines) && !startsTaskStateField(lines[end]) {
		end++
	}
	for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
		end-- // the blank lines before the next field are not its text
	}
	field := strings.Join(lines[start:end], "\n")
	if strings.TrimSpace(strings.TrimPrefix(field, label)) == "" {
		return ""
	}
	return field
}

func startsTaskStateField(line string) bool {
	return slices.ContainsFunc([]string{taskStateStatus, taskStateDone, taskStateNext, taskStateTraps}, func(label string) bool {
		return strings.HasPrefix(line, label)
	})
}

// resetTaskState replaces the whole state.md snapshot, for a task whose recorded progress no longer
// exists (its fork's work was discarded). Only a unique Traps value carries over: it is about the
// task, not about the work that went.
func resetTaskState(id, taskDir, statusValue, doneValue, nextValue, trapsFallback string) error {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	body, err := ReadTaskMetadataFile(root, "state.md")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %q: %w", filepath.Join(taskDir, "state.md"), err)
	}
	trapsValue := uniqueLabeledValue(strings.Split(string(body), "\n"), taskStateTraps, trapsFallback)
	out := fmt.Sprintf("# State — %s\n\n%s %s\n%s %s\n%s %s\n%s %s\n",
		id, taskStateStatus, statusValue, taskStateDone, doneValue, taskStateNext, nextValue, taskStateTraps, trapsValue)
	if err == nil && string(body) == out {
		return nil
	}
	if err := AtomicWriteTaskFile(root, "state.md", []byte(out)); err != nil {
		return fmt.Errorf("write %q: %w", filepath.Join(taskDir, "state.md"), err)
	}
	return nil
}

func labeledLineIndexes(lines []string, label string) []int {
	var indexes []int
	for i, line := range lines {
		if strings.HasPrefix(line, label) {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

func uniqueLabeledValue(lines []string, label, fallback string) string {
	indexes := labeledLineIndexes(lines, label)
	if len(indexes) != 1 {
		return fallback
	}
	value := strings.TrimSpace(strings.TrimPrefix(lines[indexes[0]], label))
	if value == "" {
		return fallback
	}
	return value
}

const taskMetadataFileLimit = 1 << 20

// OpenTaskMetadataRoot opens the task folder taskDir as an os.Root for its files. It opens the queue
// above it once and the state folder and the task folder from there, each a real folder and not a
// link, so a box that swaps either for a link cannot send a host write into another folder.
func OpenTaskMetadataRoot(taskDir string) (*os.Root, error) {
	if taskDir == "" {
		return nil, errors.New("open task folder: no folder given") // never the working directory
	}
	taskDir = filepath.Clean(taskDir)
	if root, ok, err := openPinned(taskDir); ok {
		if err != nil {
			return nil, fmt.Errorf("open task folder %s: %w", taskDir, err)
		}
		return root, nil
	}
	queue, err := openRealRoot(filepath.Dir(filepath.Dir(taskDir)))
	if err != nil {
		return nil, fmt.Errorf("open task folder %s: %w", taskDir, err)
	}
	defer queue.Close()
	root, err := openRealSubroot(queue, filepath.Join(filepath.Base(filepath.Dir(taskDir)), filepath.Base(taskDir)))
	if err != nil {
		return nil, fmt.Errorf("open task folder %s: %w", taskDir, err)
	}
	return root, nil
}

// ReadTaskMetadataFile stays bounded and no-follow: a box can write task folders, so a task file
// may be a link, a FIFO or huge. Coop's own host-only records use config.ReadRecord instead.
func ReadTaskMetadataFile(root *os.Root, name string) ([]byte, error) {
	return readTaskMetadataFile(root, name)
}

// readTaskMetadataFile is ReadTaskMetadataFile in folder. AtomicWriteTaskFile renames a new file
// over name while coop tasks, coop tasks watch and every loop read the queue without a lock, so a
// file replaced or removed during the read is looked up again (forkspace.ReadSettled), not refused
// for its link count.
func readTaskMetadataFile(folder forkspace.RecordFolder, name string) ([]byte, error) {
	return forkspace.ReadSettled(fmt.Sprintf("task metadata file %q", name), func() ([]byte, error) {
		return readTaskMetadataFileOnce(folder, name)
	})
}

func readTaskMetadataFileOnce(folder forkspace.RecordFolder, name string) ([]byte, error) {
	before, err := folder.Lstat(name)
	if err != nil {
		return nil, err
	}
	if forkspace.NoLinkLeft(before) {
		return nil, forkspace.ErrRecordChanged
	}
	if err := validateTaskMetadataFile(name, before); err != nil {
		return nil, err
	}
	f, err := folder.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// Replaced between the lookup and the open, or between the open and this second status.
	if !os.SameFile(before, after) || forkspace.NoLinkLeft(after) {
		return nil, forkspace.ErrRecordChanged
	}
	if err := validateTaskMetadataFile(name, after); err != nil {
		return nil, err
	}
	data, err := safefile.ReadAtMost(f, taskMetadataFileLimit+1, after.Size())
	if err != nil {
		return nil, err
	}
	if len(data) > taskMetadataFileLimit {
		return nil, fmt.Errorf("task metadata file %q exceeds %d bytes", name, taskMetadataFileLimit)
	}
	return data, nil
}

// readOptionalTaskMetadataFile is ReadTaskMetadataFile for a file that need not be there: a missing
// one, or one removed during the read, is exists false.
func readOptionalTaskMetadataFile(folder forkspace.RecordFolder, name string) ([]byte, bool, error) {
	data, err := readTaskMetadataFile(folder, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func readOptionalTaskMetadataPath(path string) ([]byte, bool, error) {
	root, err := OpenTaskMetadataRoot(filepath.Dir(path))
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	return readOptionalTaskMetadataFile(root, filepath.Base(path))
}

func validateTaskMetadataFile(name string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || !ok || stat.Nlink != 1 {
		return fmt.Errorf("task metadata file %q is not a single-link regular file", name)
	}
	if info.Size() < 0 || info.Size() > taskMetadataFileLimit {
		return fmt.Errorf("task metadata file %q exceeds %d bytes", name, taskMetadataFileLimit)
	}
	return nil
}

func AtomicWriteTaskFile(root *os.Root, name string, body []byte) error {
	return stageTaskFile(root, name, body, 0644, func(tmp string) error { return root.Rename(tmp, name) })
}

func stageTaskFile(root *os.Root, name string, body []byte, mode os.FileMode, publish func(string) error) error {
	var f *os.File
	var tmp string
	var err error
	for attempt := 0; attempt < 100; attempt++ {
		tmp = fmt.Sprintf(".%s-%d-%d-%d", name, os.Getpid(), time.Now().UnixNano(), attempt)
		f, err = root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err == nil || !errors.Is(err, os.ErrExist) {
			break
		}
	}
	if err != nil {
		return err
	}
	// Publication can exchange this name with an editor save. Only
	// clean up the temporary file that we created.
	created, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return statErr
	}
	defer func() {
		if info, err := root.Lstat(tmp); err == nil && os.SameFile(created, info) {
			_ = root.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return publish(tmp)
}

// finalizeCompletedTask is the single post-move completion boundary. Check the current checklist
// before normalizing state or cleaning tmp; failed validation retains evidence for repair.
func finalizeCompletedTask(id, taskDir string) error {
	// The loop also reaches this boundary after a direct folder move. Never
	// turn that move into a receipt using an earlier, stale checklist.
	if err := requireCurrentCompletedChecklist(taskDir); err != nil {
		return err
	}
	return finishCompletedTask(id, taskDir)
}

// finishCompletedTask normalizes a done task's state.md and removes its tmp/. Only a person's
// forced close reaches it without the checklist check above.
func finishCompletedTask(id, taskDir string) error {
	if err := normalizeCompletedTaskState(id, taskDir); err != nil {
		return fmt.Errorf("task %s reached done, but its state finalization failed: %w", id, err)
	}
	if err := taskTmpCleaner(taskDir); err != nil {
		return fmt.Errorf("task %s reached done, but its tmp cleanup failed: %w", id, err)
	}
	removeReappearedDoneTmp(filepath.Dir(taskDir), filepath.Base(taskDir))
	return nil
}

const (
	// doneTmpSweepLimit bounds how many other done tasks lose a tmp/ per completion, so one
	// completion in a queue of thousands of done tasks stays quick; the next one takes the rest.
	doneTmpSweepLimit = 20
	// doneTmpQuietFor skips a done task whose folder changed this recently. A task a box moved to
	// done waits for the host to finalize it, and a failed finalization returns it to in progress
	// with its tmp/; moving, normalizing state.md and creating tmp/ all change the folder.
	doneTmpQuietFor = 24 * time.Hour
)

// removeReappearedDoneTmp removes tmp/ from up to doneTmpSweepLimit other tasks in doneDir. Done
// removes a task's tmp/ once, but a script kept in its artifacts/ can write tmp/ again after that,
// and nothing else ever looks again. Best effort: another task's leftover never fails this
// completion, and removeTaskTmp keeps each removal inside that task's real folder.
func removeReappearedDoneTmp(doneDir, except string) {
	entries, err := os.ReadDir(doneDir)
	if err != nil {
		return
	}
	removed := 0
	for _, entry := range entries {
		if removed == doneTmpSweepLimit {
			return
		}
		if !entry.IsDir() || entry.Name() == except {
			continue
		}
		taskDir := filepath.Join(doneDir, entry.Name())
		// tmp/ first: almost no archived task has one, so each costs a single look.
		if _, err := os.Lstat(filepath.Join(taskDir, "tmp")); err != nil {
			continue
		}
		if info, err := os.Lstat(taskDir); err != nil || time.Since(info.ModTime()) < doneTmpQuietFor {
			continue
		}
		if removeTaskTmp(taskDir) == nil {
			removed++
		}
	}
}

// ErrTaskLeased is the refusal every host mutation shares when another live controller holds the
// task's authority flock: "task <id> is leased by another controller".
var ErrTaskLeased = errors.New("leased by another controller")

var errTaskChangedBeforeBlock = errors.New("task changed before it could be blocked")

// BlockTrustedTask moves a live (non-done) task into 50_blocked/ under host task authority: it
// stands down an own lease holder, takes the authority flock, and holds it together with the owner
// lock through check, move, and owner-record removal, so an assignment cannot appear after a stale
// precheck and become stranded in blocked. Used by `coop tasks block`; a task another controller
// leases is refused with ErrTaskLeased, and a task a forced claim took from the caller with
// ErrTaskTakenOver.
func BlockTrustedTask(root string, t Item, actor ClaimActor) error {
	return blockTrustedTask(root, t, actor, func(record TaskOwnerRecord) error {
		return takenOverRefusal("block", record, actor)
	})
}

// blockTrustedTask is BlockTrustedTask with refuse, when set, judging an existing owner record under
// the owner lock; a box's tools refuse a task someone else holds (BlockBoxTask).
func blockTrustedTask(root string, t Item, actor ClaimActor, refuse func(TaskOwnerRecord) error) error {
	if err := stopOwnLeaseHolder(root, t, actor); err != nil {
		return err
	}
	authority, err := lockLeaseAuthority(root, t.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("task %s is %w", t.ID, ErrTaskLeased)
		}
		return err
	}
	ownerLock, err := lockTaskOwner(root, t.ID)
	if err != nil {
		return errors.Join(err, unlockLeaseFile(authority))
	}
	current, ok, err := CurrentTask(root, t.ID)
	if err != nil {
		return errors.Join(err, ownerLock.Close(), unlockLeaseFile(authority))
	}
	if !ok || current.State != t.State || current.Dir != t.Dir {
		return errors.Join(errTaskChangedBeforeBlock, ownerLock.Close(), unlockLeaseFile(authority))
	}
	record, owned, err := ownerLock.Read()
	if err != nil {
		return errors.Join(err, ownerLock.Close(), unlockLeaseFile(authority))
	}
	if owned && record.Kind == TaskOwnerFork {
		return errors.Join(
			fmt.Errorf("%w: cannot block %s while it is %s", ErrTaskSandboxOwned, t.ID, TaskOwnerLabel(record)),
			ownerLock.Close(), unlockLeaseFile(authority),
		)
	}
	if owned && refuse != nil {
		if err := refuse(record); err != nil {
			return errors.Join(err, ownerLock.Close(), unlockLeaseFile(authority))
		}
	}
	if current.State != StateBlocked {
		if err := MoveTaskDir(root, current, StateBlocked); err != nil {
			return errors.Join(err, ownerLock.Close(), unlockLeaseFile(authority))
		}
	}
	if owned {
		if err := removeTaskOwnerRecordFile(root, t.ID); err != nil {
			return errors.Join(fmt.Errorf("task %s is now blocked, but clearing its owner record failed: %w", t.ID, err), ownerLock.Close(), unlockLeaseFile(authority))
		}
	}
	return errors.Join(ownerLock.Close(), unlockLeaseFile(authority))
}

// blockRequest is what `coop tasks block` learned from its arguments: the task, and — when the
// structured text flags are used — the complete decision request to save.
type blockRequest struct {
	id       string
	decision Decision
	filled   bool // a text flag was given, so Coop writes the decision instead of an editable stub
}

// blockTextFlags are the flags that carry a decision request. They are optional as a SET: with none
// of them `block` seeds the editable template, and with any of them the request must be complete.
var blockTextFlags = []string{"--question", "--why", "--option", "--recommendation"}

// parseBlockArgs reads `coop tasks block <id> [--question <text>] [--why <text>] [--option <text>]... [--recommendation <text>]`,
// each also in its `--flag=value` spelling. Every check here runs BEFORE the task moves — including
// in the multi-queue dispatcher, which parses the same way — so a malformed request can never leave
// a task parked on a decision Coop could not write.
func parseBlockArgs(args []string) (blockRequest, error) {
	var req blockRequest
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if req.id != "" {
				return req, ui.UnexpectedArgument(arg, "coop tasks block", "coop tasks block <task-id>")
			}
			req.id = arg
			continue
		}
		flag, value, hasValue := strings.Cut(arg, "=")
		if !slices.Contains(blockTextFlags, flag) {
			return req, unknownOptionErr(flag, "coop tasks block", blockTextFlags)
		}
		if !hasValue {
			if i+1 >= len(args) {
				return req, ui.MissingOptionValue(flag, "coop tasks block", `coop tasks block login-retries --question "<question>" --why "<why>" --option "<option>" --recommendation "<choice>"`)
			}
			i++
			value = args[i]
		}
		if flag != "--option" && seen[flag] {
			return req, ui.RepeatedOption(flag, "coop tasks block")
		}
		seen[flag] = true
		req.filled = true
		value = strings.TrimSpace(value)
		switch flag {
		case "--question":
			req.decision.Question = value
		case "--why":
			req.decision.Why = value
		case "--recommendation":
			req.decision.Recommendation = value
		case "--option":
			if value != "" {
				req.decision.Options = append(req.decision.Options, value)
			}
		}
	}
	if req.id == "" {
		return req, ui.MissingArgument("task ID", "coop tasks block", "coop tasks block <task-id>")
	}
	if req.filled {
		var missing []string
		if req.decision.Question == "" {
			missing = append(missing, "--question")
		}
		if req.decision.Why == "" {
			missing = append(missing, "--why")
		}
		if len(req.decision.Options) == 0 {
			missing = append(missing, "--option")
		}
		if req.decision.Recommendation == "" {
			missing = append(missing, "--recommendation")
		}
		if len(missing) > 0 {
			return req, &ui.UsageError{
				Headline: fmt.Sprintf("Missing %s for \"coop tasks block\"", strings.Join(missing, ", ")),
				Cause:    "A decision request needs a question, why the task is blocked, at least one option and a recommendation.\nGive them all, or none to write decision.md yourself.",
				Rows:     [][2]string{{"Help:", "coop help tasks block"}},
			}
		}
		// The question is decision.md's heading, which is one line.
		if strings.ContainsAny(req.decision.Question, "\r\n") {
			return req, &ui.UsageError{
				Headline: "Option \"--question\" must be one line in \"coop tasks block\"",
				Cause:    "Put the explanation in --why.",
				Rows:     [][2]string{{"Help:", "coop help tasks block"}},
			}
		}
	}
	return req, nil
}

func tasksFolderBlock(root string, args []string) (int, error) {
	req, err := parseBlockArgs(args)
	if err != nil {
		return 2, err
	}
	// Before anything moves: text that would forge the human's answer, or a recommendation that
	// names none of the options, is refused, not parked.
	if req.filled {
		if err := CheckDecisionRequest(req.decision); err != nil {
			return 2, err
		}
	}
	t, err := FindTask(root, req.id)
	if err != nil {
		return lookupExit(err), err
	}
	// A plain block would park the human's answer as a fresh question — it happened: a re-run block,
	// its first success hidden by `| tail`, asked again about something already decided. Refuse
	// before anything moves; a new question (--question) is still asked, keeping the answer.
	if !req.filled && t.HasDecision {
		sections, err := readDecisionSections(filepath.Join(t.Dir, "decision.md"))
		if err != nil {
			return -1, err
		}
		answer := joinedAnswers(sections)
		if allAnswered(sections) && t.State == StateBlocked {
			return 1, fmt.Errorf("%s is already answered (%q) — finish it instead of blocking it again: coop tasks unblock %s", t.ID, answer, t.ID)
		}
		if allAnswered(sections) {
			return 1, fmt.Errorf("%s was already answered (%q) — work it instead of blocking it again; to ask something new, block it with --question", t.ID, answer)
		}
	}
	// A plain block of a blocked task has nothing to do; saying "Blocked" would claim a move.
	if !req.filled && t.State == StateBlocked {
		ui.Note("%s is already blocked.", t.Title)
		if t.HasDecision {
			ui.Note("\n  %s", ui.SafeInline(displayPath(filepath.Join(t.Dir, "decision.md"))))
		}
		return 0, nil
	}
	if t.State == StateDone {
		if err := refuseForkTaskOwner(root, t.ID, "block"); err != nil {
			return 1, err
		}
		if err := moveTrustedTaskFromDone(root, t, StateBlocked); err != nil {
			return -1, err
		}
	} else if err := BlockTrustedTask(root, t, captureClaimActor(realClaimActorProbe, os.Getppid(), ui.IsTerminal(os.Stdin), ClaimActor{})); err != nil {
		if errors.Is(err, ErrTaskLeased) || errors.Is(err, ErrTaskSandboxOwned) || errors.Is(err, ErrTaskTakenOver) ||
			errors.Is(err, errTaskChangedBeforeBlock) {
			return 1, err
		}
		return -1, err
	}
	taskDir := filepath.Join(root, StateBlocked, t.ID)
	dec := filepath.Join(taskDir, "decision.md")
	var added DecisionAdded
	if req.filled {
		if added, err = AddDecision(taskDir, t.ID, t.Title, req.decision); err != nil {
			// The move already happened and is durable; say so, and say the request is not saved.
			// A conflict is the human's to resolve (1); anything else is a real failure (-1).
			code := -1
			if errors.Is(err, errDecisionAlreadyWritten) {
				code = 1
			}
			if t.State == StateBlocked {
				// Nothing moved: say so, not that this command blocked it.
				return code, fmt.Errorf("%s was already blocked, and this decision request was not saved: %w", t.ID, err)
			}
			return code, fmt.Errorf("%s is blocked, but its decision request was not saved: %w", t.ID, err)
		}
	} else if err := writeDecisionScaffold(taskDir, t.ID, t.Title); err != nil {
		return -1, fmt.Errorf("%s is blocked, but its decision.md was not written: %w", t.ID, err)
	}
	// An agent often writes decision.md before it blocks; only the template still needs writing.
	written := req.filled
	if !written {
		body, exists, err := readOptionalTaskMetadataPath(dec)
		written = err == nil && exists && !decisionUnwritten(string(body))
	}
	if req.filled {
		appendTaskLog(taskDir, "Blocked: "+req.decision.Question)
	} else {
		appendTaskLog(taskDir, "Blocked for a decision in decision.md")
	}
	ui.OK("Blocked task: %s", t.Title)
	ui.Note("\n  %s", ui.SafeInline(displayPath(dec)))
	if added.Total > 1 {
		ui.Note("\n  It is question %d of %d in decision.md.", added.Number, added.Total)
	}
	if added.EarlierAnswers != "" {
		ui.Note("\nIt had been answered (%q); that decision is kept in its log.md.", added.EarlierAnswers)
	}
	if !written {
		ui.Note("\nWrite the question, why the task is blocked, the options, and your recommendation in this file.")
		ui.Note("To fill them in as you block a task, see:")
		ui.Note("\n  coop help tasks block")
	}
	return 0, nil
}

// taskRemoveSpec is `coop tasks rm`'s grammar: one id or --all-done, each optionally unattended.
var taskRemoveSpec = taskArgSpec{[]string{"--all-done", "--yes", "-y"}, 1, "coop tasks rm <task-id> [--yes]"}

// decisionScaffoldMarker is the placeholder the editable stub leaves where the question goes. Its
// presence is how `block --question …` tells "nobody has written this decision yet" from "a human
// or an earlier agent wrote one", which it must never overwrite.
const decisionScaffoldMarker = "<what needs to be chosen and why you cannot safely proceed>"

// decisionUnwritten reports whether a decision.md body is still the editable stub: nobody wrote its
// question, so `coop tasks decisions` has no question to show, only the file to fill in.
func decisionUnwritten(body string) bool { return strings.Contains(body, decisionScaffoldMarker) }

// decisionResolutionLine is the last line of every decision.md, stub or filled: the one place a
// human writes the answer, and the command that saves it for them.
const decisionResolutionLine = decisionResolutionPrefix + " <!-- Human: write your answer here, or use coop tasks unblock. -->\n"

// decisionResolutionPrefix opens that line — the one structural line an agent may never write.
const decisionResolutionPrefix = "**Resolution:**"

// writeDecisionScaffold seeds a blocked task's decision.md for a human to fill in, unless it already
// has one: an agent often writes it before blocking. The file is created new through the task
// folder's handle and never through a link, so a link a box planted there is refused.
func writeDecisionScaffold(taskDir, id, title string) error {
	root, err := OpenTaskMetadataRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile("decision.md", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o644)
	if errors.Is(err, os.ErrExist) {
		_, readErr := ReadTaskMetadataFile(root, "decision.md")
		return readErr
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString(renderDecisionScaffold(id, title))
	return errors.Join(err, f.Close())
}

func renderDecisionScaffold(id, title string) string {
	return "<!-- Explain the choice and your recommendation. A human supplies the answer.\n" +
		"     To save the answer and return this task to todo:\n" +
		"     coop tasks unblock " + id + " \"<answer>\" -->\n\n" +
		"# Decision: " + title + "?\n\n" +
		"**Blocks:** this task (" + id + ").\n\n" +
		"**Why it is blocked:** <what happened, and why the task cannot go on without an answer>\n\n" +
		"**The decision:** " + decisionScaffoldMarker + "\n\n" +
		"**Options:**\n\n" +
		"- **A.** <short name>: <consequence>\n" +
		"- **B.** <short name>: <consequence>\n\n" +
		"**Recommendation:** <the letter of your choice, as in \"A.\", then why>\n\n" +
		"---\n\n" +
		decisionResolutionLine
}

// errDecisionAlreadyWritten is the refusal that protects a decision somebody already wrote but did
// not finish as questions Coop can add to (AddDecision). It is the caller's to resolve, not a failure.
var errDecisionAlreadyWritten = errors.New("the task already carries a decision somebody wrote")

// answeredDecision reports whether a blocked task already carries the human's answer to every
// question — it waits only for `coop tasks unblock`, so it is no question to ask again. An
// unreadable decision counts as unanswered: the listing then asks, which is the safe way to be wrong.
func answeredDecision(t Item) bool {
	if t.State != StateBlocked || !t.HasDecision {
		return false
	}
	answered, err := decisionResolved(filepath.Join(t.Dir, "decision.md"))
	return err == nil && answered
}

// displayPath renders an absolute path the way a person reading the output sees it: relative to the
// working directory when it sits beneath it (the ordinary case — coop runs at the project root),
// else the absolute path. The second attempt is for a symlinked working directory (macOS's
// /tmp -> /private/tmp): the task tree is resolved, the shell's cwd may not be, and printing an
// absolute path because of that alone would be noise.
func displayPath(abs string) string {
	cwd, err := os.Getwd()
	if err != nil {
		return abs
	}
	if rel, ok := relativeTo(cwd, abs); ok {
		return rel
	}
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil && resolved != cwd {
		if rel, ok := relativeTo(resolved, abs); ok {
			return rel
		}
	}
	return abs
}

// relativeTo reports path relative to base, and whether it actually sits beneath it.
func relativeTo(base, path string) (string, bool) {
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

type taskRemoveArgs struct {
	id      string
	allDone bool
	yes     bool
}

// Keep syntax independent of discovery: a typo must not reach an archive scan,
// confirmation or deletion, even when the archive is empty or spans many queues.
func parseTaskRemoveArgs(args []string) (taskRemoveArgs, error) {
	if err := validateArgs("tasks rm", args, taskRemoveSpec); err != nil {
		return taskRemoveArgs{}, err
	}
	var request taskRemoveArgs
	for _, a := range args {
		switch a {
		case "--all-done":
			request.allDone = true
		case "--yes", "-y":
			request.yes = true
		default:
			if a == "" || a == "-" {
				return taskRemoveArgs{}, taskRemoveUsage(fmt.Sprintf("Unexpected argument %q for %q", a, "coop tasks rm"))
			}
			request.id = a
		}
	}
	switch {
	case request.allDone && request.id != "":
		return taskRemoveArgs{}, taskRemoveUsage(`Cannot combine a task ID and "--all-done" in "coop tasks rm"`)
	case !request.allDone && request.id == "":
		return taskRemoveArgs{}, taskRemoveUsage(`Missing task ID for "coop tasks rm"`)
	}
	return request, nil
}

// taskRemoveUsage refuses rm's arguments with its spellings: one task or the whole archive.
func taskRemoveUsage(headline string) *ui.UsageError {
	return &ui.UsageError{
		Headline: headline,
		Rows: [][2]string{
			{"Usage:", "coop tasks rm <task-id> [--yes]"},
			{ui.Continuation, "coop tasks rm --all-done [--yes]"},
			{"Help:", ui.HelpCommand("coop tasks rm")},
		},
	}
}

// tasksFolderRemove deletes task folders — `rm <id>` for one (any state), or
// `rm --all-done` to clear the 99_done/ archive. It is a MANUAL, human action: the
// loop and skills only ever MOVE a finished task to 99_done/, never delete it.
func tasksFolderRemove(root string, args []string) (int, error) {
	request, err := parseTaskRemoveArgs(args)
	if err != nil {
		return 2, err
	}
	if request.allDone {
		n, err := countDone(root)
		if err != nil {
			return -1, err
		}
		if n == 0 {
			ui.Note("No completed tasks to delete.")
			return 0, nil
		}
		// The blast radius before the question: how many, from exactly which archive, and what is
		// lost with them.
		ui.Note("Delete %s\n", ui.Count(n, "completed task"))
		ui.Note("  %s", displayPath(filepath.Join(root, StateDone)))
		ui.Note("  Their instructions, progress and saved evidence will be permanently deleted.\n")
		if err := ui.DestroyGate("Delete these tasks", request.yes); err != nil {
			return ui.DeclineExit(err), cancelledDeletion(err, "coop tasks rm", "No tasks deleted.")
		}
		removed, err := removeAllDone(root)
		if err != nil {
			// Partial deletion is durable: say exactly how many are gone before anything else.
			return -1, fmt.Errorf(
				"deleted %s, then stopped: %w — re-run 'coop tasks rm --all-done --yes'",
				ui.Count(removed, "completed task"), err,
			)
		}
		ui.OK("Deleted %s", ui.Count(removed, "completed task"))
		return 0, nil
	}
	t, err := FindTask(root, request.id) // resolve the (possibly substring) match first, so the gate names it
	if err != nil {
		return lookupExit(err), err
	}
	ui.Note("Permanently delete %q, including its instructions,\nprogress, and saved evidence.\n", t.Title)
	ui.Note("  %s\n", ui.SafeInline(displayPath(t.Dir)))
	if err := ui.DestroyGate("Delete this task", request.yes); err != nil {
		return ui.DeclineExit(err), cancelledDeletion(err, "coop tasks rm", "No tasks deleted.")
	}
	removed, err := removeTaskFolderAndRecords(root, t)
	if err != nil && removed {
		// The folder IS gone; only the lock cleanup is owed. Say which of the two happened.
		ui.Warn("Task deleted; cleanup incomplete")
		return -1, fmt.Errorf("%s was deleted, but its final lock cleanup failed: %w", t.ID, err)
	}
	if err != nil {
		return -1, fmt.Errorf("delete task %s: %w — task not removed; re-run 'coop tasks rm %s'", t.ID, err, t.ID)
	}
	ui.OK("Deleted task: %s", t.Title)
	return 0, nil
}

// cancelledDeletion turns the shared gate's bare "cancelled" into the family's decline result: a
// declined deletion is not a failure to report with a red ✗, it is an answer — so it prints what did
// NOT happen and returns the already-reported sentinel. A gate nothing could answer (a pipe with no
// --yes) is refused in the shared block, pointing at command's page.
func cancelledDeletion(err error, command, nothing string) error {
	if errors.Is(err, ui.ErrCancelled) {
		ui.Note("Cancelled. %s", nothing)
		return ui.ErrReported
	}
	if errors.Is(err, ui.ErrNeedsConfirmation) {
		return ui.ConfirmationRequired(command)
	}
	return err
}

// removeTaskFolderAndRecords is the single post-confirmation deletion boundary. Completion-window
// snapshots take the index lock too, and every controller shares the persistent task-authority
// inode, so holding both through RemoveAll makes the folder and its host records disappear as one
// serialized operation. A box-side deletion bypasses this helper and still fails closed at replay.
func removeTaskFolderAndRecords(root string, task Item) (removed bool, err error) {
	if err := refuseForkTaskOwner(root, task.ID, "remove"); err != nil {
		return false, err
	}
	indexFile, index, err := lockCompletionWindowIndex(root)
	if err != nil {
		return false, err
	}
	defer func() {
		err = errors.Join(err, unlockLeaseFile(indexFile))
	}()

	authority, err := lockLeaseAuthority(root, task.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return false, errors.New("task is still leased by a live controller; stop it before deleting")
		}
		return false, err
	}
	defer func() {
		err = errors.Join(err, unlockLeaseFile(authority))
	}()

	current, ok, err := CurrentTask(root, task.ID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, errors.New("task disappeared before deletion")
	}
	if current.Dir != task.Dir {
		return false, fmt.Errorf("task changed state from %s to %s before deletion", StateLabel(task.State), StateLabel(current.State))
	}

	changed := false
	var deadWindows []string
	for windowID, record := range index.Windows {
		if record.OnlyTask == task.ID {
			// A one-task window watches this task alone, so a dead one has nothing left to recover once
			// the task is gone: delete it. A live one is a close still running; it closes its own window.
			// Never clear OnlyTask itself: an empty one turns the window into a whole-archive window
			// with a one-task baseline, and its recovery would judge every archived task as changed.
			live, err := completionWindowOwnerLive(root, windowID)
			if err != nil {
				return false, err
			}
			if !live {
				delete(index.Windows, windowID)
				deadWindows = append(deadWindows, windowID)
				changed = true
				continue
			}
		}
		if _, ok := record.Baseline[task.ID]; ok {
			delete(record.Baseline, task.ID)
			changed = true
		}
		if before := len(record.AllowedDoneDepartures); before > 0 {
			record.AllowedDoneDepartures = slices.DeleteFunc(record.AllowedDoneDepartures, func(candidate string) bool {
				return candidate == task.ID
			})
			changed = changed || len(record.AllowedDoneDepartures) != before
		}
		if before := len(record.BaselineMutations); before > 0 {
			record.BaselineMutations = slices.DeleteFunc(record.BaselineMutations, func(candidate string) bool {
				return candidate == task.ID
			})
			changed = changed || len(record.BaselineMutations) != before
		}
		if before := len(record.RecoveredDepartures); before > 0 {
			record.RecoveredDepartures = slices.DeleteFunc(record.RecoveredDepartures, func(candidate string) bool {
				return candidate == task.ID
			})
			changed = changed || len(record.RecoveredDepartures) != before
		}
		if before := len(record.ReviewSubjects); before > 0 {
			record.ReviewSubjects = slices.DeleteFunc(record.ReviewSubjects, func(candidate string) bool {
				return candidate == task.ID
			})
			if len(record.ReviewSubjects) != before {
				// Keep subject-scoped review semantics after the final subject id is
				// authoritatively deleted; an empty unscoped review remains strict.
				record.ReviewSubjectScoped = true
				changed = true
			}
		}
		if record.WorkSubject == task.ID {
			record.WorkSubject = ""
			changed = true
		}
		index.Windows[windowID] = record
	}
	if changed {
		err = writeCompletionWindowIndex(root, index)
	}
	if err != nil {
		return false, err
	}
	for _, windowID := range deadWindows {
		if err := removeLeaseAuthorityLock(root, completionWindowLockPrefix+windowID); err != nil {
			return false, err
		}
	}
	if err := errors.Join(
		clearLeaseCompletionReceipt(authority),
		removePendingReviewRecord(root, task.ID),
		removeLeaseAuthorityMetadata(root, task.ID),
		removeLeaseHolderRecord(root, task.ID),
		removeAuditReopenRecord(root, task.ID),
		removeTaskFeedback(root, task.ID),
		removeDecisionAnswers(root, task.ID),
		removeCommittedBlock(root, task.ID),
		removeTrustedDoneDeparture(root, task.ID),
		removeTaskOwnerRecord(root, task.ID),
	); err != nil {
		return false, err
	}
	if err := removeTaskFolder(root, task); err != nil {
		return false, err
	}
	if survivor, ok, readErr := CurrentTask(root, task.ID); readErr != nil {
		return false, readErr
	} else if ok {
		return false, fmt.Errorf("task changed state during deletion and survives in %s", StateLabel(survivor.State))
	}
	return true, nil
}

// removeAllDone deletes every task folder in root's 99_done/ archive, returning how many went.
// Shared by the single-queue `rm --all-done` and the multi-queue roll-up.
func removeAllDone(root string) (int, error) {
	removed := 0
	items, err := ReadTaskTree(root)
	if err != nil {
		return 0, err
	}
	for _, t := range items {
		if t.State != StateDone {
			continue
		}
		taskRemoved, err := removeTaskFolderAndRecords(root, t)
		if taskRemoved {
			removed++
		}
		if err != nil && taskRemoved {
			return removed, fmt.Errorf("delete task %s: task was removed, but final lock cleanup failed: %w", t.ID, err)
		}
		if err != nil {
			return removed, fmt.Errorf("delete task %s: %w — task not removed", t.ID, err)
		}
	}
	return removed, nil
}

// countDone reports how many done tasks removeAllDone would delete — for the pre-delete blast-radius
// prompt, so `rm --all-done` can say the count before the (unrecoverable) removal, not after.
func countDone(root string) (int, error) {
	n := 0
	items, err := ReadTaskTree(root)
	if err != nil {
		return 0, err
	}
	for _, t := range items {
		if t.State == StateDone {
			n++
		}
	}
	return n, nil
}

// byCompletion orders done tasks by when they finished, the last one last: when each folder arrived
// in 99_done/ (FolderChanged), then by id. A task created weeks ago and finished today is news. No
// record keeps a completion time, so a later file added in the folder itself counts as a finish.
func byCompletion(done []Item) []Item {
	at := make(map[string]time.Time, len(done))
	for _, t := range done {
		at[t.ID] = FolderChanged(t.Dir)
	}
	done = slices.Clone(done)
	slices.SortStableFunc(done, func(a, b Item) int { return at[a.ID].Compare(at[b.ID]) })
	return done
}

// doneListCap caps how many done tasks `coop tasks ls` shows, the ones finished last — the
// done archive only grows, and the live todo/in-progress/blocked work shouldn't scroll off below it.
// The full count stays in the section header + summary; `--all` shows everything.
const doneListCap = 5

// todoListCap caps the todo tasks a bare `coop tasks ls` shows, the next ones the loop claims, so
// the work in progress above them and the blocked tasks below stay on one screen when hundreds
// wait. --todo and --all show every one.
const todoListCap = 10

// inClaimOrder is one queue's todo tasks in the order the loop claims them (claimOrder): a task that
// waits for another or for its time comes after the ready ones, so the capped section starts with
// the task the loop takes next.
func inClaimOrder(todo []Item, waits queueIndex) []Item {
	queued := make([]QueuedTask, len(todo))
	for i, t := range todo {
		queued[i] = QueuedTask{Root: queueOfItem(t), Item: t}
	}
	claimOrder(queued, waits)
	ordered := make([]Item, len(queued))
	for i, q := range queued {
		ordered[i] = q.Item
	}
	return ordered
}

// listStateOrder is the order the listing shows its sections: the way work moves through the queue
// as a person reads it — what is being worked on, what is ready next, what is parked on a decision,
// then the archive. (TaskStates is the LIFECYCLE order, which the counters and the loop use.)
var listStateOrder = []string{StateInProgress, StateTodo, StateBlocked, StateDone}

// tasksFolderList prints the queue, then warns about anything left at the queue root that is not
// part of it (see warnQueueRootStrays).
func tasksFolderList(root string, all bool, only ...string) (int, error) {
	return listTasks(root, listRequest{all: all, only: only})
}

// listTasks is tasksFolderList for the whole request, its label and text filters included.
func listTasks(root string, r listRequest) (int, error) {
	items, err := r.readQueue(root)
	if err != nil {
		return -1, err
	}
	code, err := printTaskTree(root, "Tasks", items, indexOf(items), r)
	if err == nil {
		warnQueueRootStrays(root)
	}
	return code, err
}

// printTaskTree prints the queue's items grouped by state, under heading ("" when the caller already
// named the queue). waits holds every task a wait may name, which says whether a task still waits.
// r.only narrows it to the given states (a --blocked/--todo/… filter), empty showing every state, and
// a label or text filter to the tasks that match, every one of them. Each task is three lines at
// most — its title, the facts that are exceptional about it, and its id as an OSC 8 hyperlink to
// its folder, so it opens on click in a supporting terminal and stays plain text in a pipe. There
// is no count footer: the section headings already carry the counts.
func printTaskTree(root, heading string, items []Item, waits queueIndex, r listRequest) (int, error) {
	all, only := r.all || r.filtered(), r.only
	p := ui.For(os.Stdout)
	if len(items) == 0 {
		// Saved ideas are not tasks, but "no tasks" alone would hide them. The count is best-effort:
		// `coop backlog` is where an unreadable drawer is reported.
		ideas, _ := ReadBacklog(root)
		headline := "No tasks yet."
		if len(ideas) > 0 {
			headline += " The backlog holds " + ui.Count(len(ideas), "idea") + "."
		}
		fmt.Printf("%s\n\n", p.Bold(headline))
		fmt.Printf("  Create one: coop tasks add %q\n", "Describe the work")
		if len(ideas) > 0 {
			fmt.Printf("  See ideas:  coop backlog\n")
		}
		return 0, nil
	}
	show := map[string]bool{}
	for _, s := range only {
		show[s] = true
	}
	var unread error // the first task that could not be read, reported after the readable ones
	if r.filtered() {
		// A done task's title and labels are read only to match it, and only when done is shown.
		var matched []Item
		for _, t := range items {
			if len(show) > 0 && !show[t.State] {
				continue
			}
			t, err := ParsedTask(t)
			if err != nil {
				unread = cmp.Or(unread, err)
				continue
			}
			if r.matches(t) {
				matched = append(matched, t)
			}
		}
		items = matched
	}
	byState := map[string][]Item{}
	for _, t := range items {
		byState[t.State] = append(byState[t.State], t)
	}
	printed := false
	for _, state := range listStateOrder {
		if len(show) > 0 && !show[state] { // a filter narrows which sections render
			continue
		}
		ts := byState[state]
		if len(ts) == 0 { // an empty lifecycle section is not an empty heading
			continue
		}
		switch state {
		case StateTodo:
			ts = inClaimOrder(ts, waits)
		case StateDone:
			ts = byCompletion(ts)
		}
		if !printed && heading != "" {
			fmt.Printf("%s\n", p.Bold(heading))
		}
		printed = true
		// The state label is colored by state (the shared key — cyan todo · yellow in progress ·
		// red blocked · green done), so a section is findable by its color; the count rides dim.
		heading := strings.ToUpper(strings.ReplaceAll(StateLabel(state), "_", " "))
		fmt.Printf("\n%s%s\n", p.Bold(paintState(p, state, heading)), p.Dim(fmt.Sprintf(" · %d", len(ts))))
		total := len(ts)
		more := ""
		switch {
		case state == StateDone && !all && total > doneListCap:
			ts = ts[total-doneListCap:] // the ones finished last
			more = fmt.Sprintf("Showing %d of %d completed tasks. See all: coop tasks ls%s --done --all", doneListCap, total, r.scope)
		case state == StateTodo && !all && len(show) == 0 && total > todoListCap:
			ts = ts[:todoListCap] // the next ones the loop claims
			more = fmt.Sprintf("Showing %d of %d todo tasks. See all: coop tasks ls%s --todo", todoListCap, total, r.scope)
		}
		for _, t := range ts {
			t, err := ParsedTask(t) // a done task is read only when it is shown
			if err != nil {
				unread = cmp.Or(unread, err)
				continue
			}
			// Title-first (what a human scans), wrapped across as many lines as it needs so the
			// whole title is readable. Then only what is exceptional about this task, then the id —
			// a long machine handle you need only to claim/done — faint, linking to its folder.
			for _, tl := range ui.WrapLines(t.Title, titleWrapWidth()) {
				fmt.Printf("  %s\n", tl)
			}
			if m := listMarkers(p, t, waits); m != "" {
				fmt.Printf("    %s\n", m)
			}
			fmt.Printf("    %s\n", p.Link(fileURI(t.Dir), p.Faint(ui.SafeInline(t.ID))))
		}
		if more != "" {
			fmt.Printf("  %s\n", p.Dim(more))
		}
	}
	if unread != nil {
		return -1, unread
	}
	if !printed {
		// A filter that matched nothing — say so plainly rather than an empty block.
		fmt.Println(r.noMatch())
		return 0, nil
	}
	// The actions the listing can offer. A blocked task is waiting on a human; an answered one waits
	// only for its unblock, which its own row names. A final review a stopped loop left is waiting
	// on a loop, and shows wherever the done tasks do.
	var actions []string
	waiting := 0
	for _, t := range byState[StateBlocked] {
		if !answeredDecision(t) {
			waiting++
		}
	}
	if waiting > 0 && (len(show) == 0 || show[StateBlocked]) {
		actions = append(actions, "Answer blocked tasks: coop tasks decisions -i")
	}
	if len(show) == 0 || show[StateDone] {
		actions = append(actions, pendingReviewActions(root, items)...)
	}
	if len(actions) > 0 {
		fmt.Printf("\n%s\n", strings.Join(actions, "\n"))
	}
	return 0, nil
}

// fileURI renders an absolute path as a file:// URL for an OSC 8 hyperlink — percent-encoding
// spaces and other unsafe characters so a task folder like ".../a b" links correctly.
func fileURI(abs string) string {
	return (&url.URL{Scheme: "file", Path: abs}).String()
}

// paintState colors s by task state — the one key shared across the list (the state headings
// and the summary counts): cyan todo · yellow in progress · red blocked · green done.
func paintState(p ui.Palette, state, s string) string {
	switch state {
	case StateInProgress:
		return p.Yellow(s)
	case StateBlocked:
		return p.Red(s)
	case StateDone:
		return p.Green(s)
	default: // todo
		return p.Cyan(s)
	}
}

// titleWrapWidth is the column budget for wrapping a task title: the terminal width less the
// 2-space indent, clamped so it reads on a wide terminal and fits a narrow one. When stdout is NOT
// a terminal (a pipe/redirect) it returns a very large width, so the title prints on ONE line and
// the full text stays greppable instead of being split across lines.
func titleWrapWidth() int {
	w := ui.TermWidthRaw(os.Stdout)
	if w <= 0 {
		return 1 << 30 // not a terminal: don't wrap — emit the whole title on one line
	}
	if w > 120 {
		w = 120
	}
	w -= 2 // the 2-space indent
	if w < 12 {
		w = 12 // floor so a genuinely narrow pane still wraps to a usable width
	}
	return w
}

// bannerWidth is the column span for the list's header/footer rules — the terminal width,
// clamped like titleWrapWidth so a rule neither overruns a narrow pane nor stretches across an
// ultra-wide one. Only consulted on a terminal (rules are drawn only when color is on).
func bannerWidth() int {
	w := ui.TermWidthRaw(os.Stdout)
	switch {
	case w <= 0:
		return 80 // width unknown (not a terminal)
	case w > 120:
		return 120
	case w < 20:
		return 20 // floor: keeps the footer rule (width-2) positive and the banner readable
	}
	return w
}

// banner renders a queue's section header for the monorepo roll-up. On a terminal it's a cyan
// marker + bold path + a dim rule filling the width — a clean divider between queues; piped, it is
// the queue's path alone, the same name its folder has. The path comes from project.yaml, which a
// box can write, so it is escaped before it reaches the terminal.
func banner(p ui.Palette, path string) string {
	path = ui.SafeInline(path)
	if !p.Enabled() {
		return path
	}
	visible := "▸ " + path + " "
	rule := ""
	if pad := bannerWidth() - len([]rune(visible)); pad > 0 {
		rule = p.Dim(strings.Repeat("─", pad))
	}
	return p.Cyan("▸") + " " + p.Bold(path) + " " + rule
}

// decisionDivider is the header BETWEEN decisions in the interactive browser (`coop tasks
// decisions -i`): a heavy rule, "Question N of M", the same rule again, then the task it belongs
// to. The three head lines are bold cyan so one question is clearly bordered off from the previous
// as you scroll — but the rule is drawn in plain text too, so the border survives NO_COLOR and a
// redirect (color never carries the only meaning). where is the task id, optionally "queue · id".
func decisionDivider(p ui.Palette, n, total int, where string) string {
	// A HEAVY rule (━, vs the queue banner's light ─) so the interactive divider reads as a strong
	// border between questions.
	rule := strings.Repeat("━", decisionDividerWidth())
	head := p.Bold(p.Cyan(rule)) + "\n" +
		p.Bold(p.Cyan(fmt.Sprintf("Question %d of %d", n, total))) + "\n" +
		p.Bold(p.Cyan(rule))
	return head + "\n  " + where
}

// decisionDividerWidth is the divider's span: the terminal's width, capped at 72 columns so the
// border frames the question instead of stretching across an ultra-wide pane, and floored so a
// narrow one still shows a border.
func decisionDividerWidth() int {
	w := ui.TermWidthRaw(os.Stdout)
	switch {
	case w <= 0, w > 72:
		return 72 // width unknown (not a terminal), or wider than the cap
	case w < 20:
		return 20
	}
	return w
}

// listMarkers renders what is EXCEPTIONAL about a task, on its own line between the title and the
// id: a high or low priority, subtask progress, a blocked task's waiting answer, a done task whose
// loop stopped before Coop accepted it, an in-progress task's owner or reservation, and a wait for
// another task that is not done or, on a todo task, for a time still ahead (waits, as the loop and
// the board read it) — joined with " · ", or "" when there is nothing to say. An ordinary todo
// task, and an in-progress task nobody has claimed or reserved, carry no marker at all: a row that
// always says something says nothing (see rule tag-exceptions-not-every-row).
func listMarkers(p ui.Palette, t Item, waits queueIndex) string {
	var parts []string
	if t.State != StateDone {
		switch priorityRank(t) {
		case 0:
			parts = append(parts, "High priority")
		case 2:
			parts = append(parts, p.Gray("Low priority"))
		}
	}
	if n := len(t.Subtasks); n > 0 {
		prog := fmt.Sprintf("%d/%d subtasks", t.doneSubtasks(), n)
		if t.doneSubtasks() == n {
			prog = p.Gray(prog) // fully done — recede the count
		}
		parts = append(parts, prog)
	}
	if answeredDecision(t) {
		parts = append(parts, p.Yellow("Answered · finish it: coop tasks unblock "+ui.SafeInline(t.ID)))
	} else if t.State == StateBlocked {
		parts = append(parts, p.Red("Needs your answer"))
	}
	if unacceptedCompletion(t) {
		// No record keeps the stopped loop's own command before Coop accepts the task (a final
		// review's plan is written with the acceptance), so the plain command stands in.
		parts = append(parts, p.Yellow("Its loop stopped before co:op accepted it · finish it: coop loop"))
	}
	if t.State == StateInProgress {
		if m := inProgressMarker(t); m != "" {
			parts = append(parts, p.Dim(m))
		}
	}
	if t.State != StateDone {
		for _, note := range waits.waitNotes(t) {
			parts = append(parts, p.Dim(note))
		}
	}
	return strings.Join(parts, p.Dim(" · "))
}

// inProgressMarker labels an in-progress task with the one fact that explains whether the loop will
// touch it next: a durable human claim beats the lease-derived reservation, because a claimed task
// with nobody actively holding its lease would otherwise read as free work (it never is: see
// AssignLoopTaskExcept). A claim whose process has died is the exception worth flagging on its own —
// nobody is on it, and the loop needs `coop loop --preflight` to take it back. An unclaimed,
// unreserved task says nothing: that IS the ordinary in-progress row. A read error falls back to
// the reservation: ls is a display, not the adoption gate, so it degrades instead of failing.
func inProgressMarker(t Item) string {
	root := filepath.Dir(filepath.Dir(t.Dir))
	lease := observeTaskLease(t, time.Now())
	if rec, owned, err := ReadTaskClaim(root, t.ID); err == nil && owned {
		if rec.Kind == TaskOwnerHuman && rec.ActorPID != 0 && !ownerProcessLive(rec) {
			if committedUnclosed(root, t) {
				return "⚠ Owner process has stopped · " + committedMarker(t)
			}
			return "⚠ Owner process has stopped"
		}
		if lease.State != leaseUnleased {
			return TaskOwnerLabel(rec) + " · " + leaseReservation(lease) // claimed AND actively held
		}
		return TaskOwnerLabel(rec)
	} else if err == nil && lease.State == leaseUnleased {
		if _, ended, err := readReleasedClaim(root, t); err == nil && ended && committedUnclosed(root, t) {
			return committedMarker(t)
		}
	}
	return leaseReservation(lease)
}

func committedUnclosed(root string, t Item) bool {
	n := len(t.Subtasks)
	return n > 0 && t.doneSubtasks() == n && len(CommitsForTask(root, "", t.ID)) > 0
}

func committedMarker(t Item) string {
	return "Work is committed · close it: coop tasks done " + ui.SafeInline(t.ID)
}

// unacceptedCompletion reports a done task that a loop moved to done and then stopped before Coop
// accepted the move: the loop's lease record is still there, nothing holds the lease, and no
// completion receipt names the folder. The next loop's start settles it
// (RecoverInterruptedCompletions). Only a task with a lease record left behind pays for more than
// one look, and the lock probe never waits: a running loop's own task reads as held and says nothing.
func unacceptedCompletion(t Item) bool {
	root := filepath.Dir(filepath.Dir(t.Dir))
	if t.State != StateDone || !leaseAuthorityMetadataExists(root, t.ID) {
		return false
	}
	_, accepted, busy := inspectTaskCompletionReceipt(root, t)
	return !accepted && !busy
}

// leaseReservation says who is holding the task's work lock right now — a RESERVATION, not a claim
// and not proof of a running agent. Nobody holding it is the ordinary case and says nothing.
func leaseReservation(o TaskLeaseObservation) string {
	switch o.State {
	case leaseStalled:
		return "Reserved by " + o.Provider + " (stalled)"
	case leaseBusy:
		return "Reserved by " + o.Provider
	default:
		return ""
	}
}

func tasksFolderDecisions(project, root string, args []string) (int, error) {
	interactive := false
	for _, a := range args {
		switch a {
		case "-i", "--interactive":
			interactive = true
		default:
			return 2, decisionsArgumentErr(a)
		}
	}
	items, err := ReadOpenTaskTree(root)
	if err != nil {
		return -1, err
	}
	return queueDecisions(project, root, items, interactive, readyMerges(project, []string{root}))
}

// queueDecisions lists or walks one queue's open decisions, then the forks ready to merge. The
// multi-queue roll-up passes no merges and lists them once after every queue.
func queueDecisions(project, root string, items []Item, interactive bool, merges []readyMerge) (int, error) {
	var decisions, answered []Item
	for _, t := range items {
		switch {
		case answeredDecision(t):
			answered = append(answered, t)
		case t.State == StateBlocked:
			decisions = append(decisions, t)
		}
	}
	p := ui.For(os.Stdout)
	if interactive && len(decisions)+len(merges) > 0 {
		code, err := decisionsInteractive(project, root, decisions, merges)
		printAnsweredDecisions(p, answered, true)
		return code, err
	}
	if len(decisions) == 0 {
		ui.Note("No questions waiting for your answer.")
		printAnsweredDecisions(p, answered, false)
		printReadyMerges(p, merges, len(answered) > 0)
		return 0, nil
	}
	type blockedDecision struct {
		task      Item
		sections  []decisionSection
		unwritten bool // missing, or still the scaffold: one file to write, not questions to answer
	}
	var blocked []blockedDecision
	questions := 0
	for _, t := range decisions {
		body, exists, err := readOptionalTaskMetadataPath(filepath.Join(t.Dir, "decision.md"))
		if err != nil {
			return -1, err
		}
		d := blockedDecision{task: t, sections: parseDecisions(string(body)), unwritten: !exists || decisionUnwritten(string(body))}
		if d.unwritten {
			questions++
		} else {
			questions += len(d.sections) - answeredCount(d.sections)
		}
		blocked = append(blocked, d)
	}
	fmt.Printf("%s%s\n", p.Bold("Questions waiting for your answer"), p.Dim(fmt.Sprintf(" · %d", questions)))
	several := false
	for _, d := range blocked {
		t := d.task
		decisionID := ui.SafeInline(t.ID) // the handle unblock takes, then the fork that asked
		if fork := taskForkName(root, t); fork != "" {
			decisionID += " · in fork " + fork
		}
		if d.unwritten {
			// The scaffold's "<title>?" and its placeholders are no question: name the file to write.
			fmt.Printf("\n  %s\n", sanitizeCell(t.Title))
			fmt.Printf("    %s %s\n", p.Dim("Decision not written yet:"), ui.SafeInline(displayPath(filepath.Join(t.Dir, "decision.md"))))
			fmt.Printf("    %s\n", p.Faint(decisionID))
			continue
		}
		// One entry per open question. Question first (what you weigh), the recommendation under it,
		// then the id (the handle you `unblock` with) — the same title/markers/id shape as the task
		// list. A task with several questions names which one each is.
		for i, s := range d.sections {
			if s.Answered {
				continue
			}
			fmt.Printf("\n  %s\n", questionText(t, s))
			if rec := s.Recommendation; rec != "" && !isPlaceholder(rec) {
				fmt.Printf("    %s %s\n", p.Dim("Recommendation:"), sanitizeCell(rec))
			}
			if len(d.sections) > 1 {
				several = true
				fmt.Printf("    %s\n", p.Dim(fmt.Sprintf("%s — question %d of %d", sanitizeCell(t.Title), i+1, len(d.sections))))
			}
			fmt.Printf("    %s\n", p.Faint(decisionID))
		}
	}
	fmt.Print("\nAnswer one: coop tasks unblock <id> \"<answer>\"\n")
	if several {
		fmt.Print("Answer question n: coop tasks unblock <id> --question <n> \"<answer>\"\n")
	}
	fmt.Print("Read and answer each: coop tasks decisions -i\n")
	printAnsweredDecisions(p, answered, true)
	printReadyMerges(p, merges, true)
	return 0, nil
}

// printAnsweredDecisions lists blocked tasks the human already answered — never a question to ask
// again — each with the one command that finishes it. gap separates it from a listing above.
func printAnsweredDecisions(p ui.Palette, answered []Item, gap bool) {
	if len(answered) == 0 {
		return
	}
	if gap {
		fmt.Print("\n")
	}
	fmt.Printf("%s%s\n", p.Bold("Answered, still blocked"), p.Dim(fmt.Sprintf(" · %d", len(answered))))
	for _, t := range answered {
		sections, _ := readDecisionSections(filepath.Join(t.Dir, "decision.md"))
		fmt.Printf("\n  %s\n", sanitizeCell(t.Title))
		for i, s := range sections {
			label := "Answer:"
			if len(sections) > 1 {
				label = fmt.Sprintf("Answer %d:", i+1)
			}
			fmt.Printf("    %s %s\n", p.Dim(label), sanitizeCell(s.Answer))
		}
		fmt.Printf("    Finish it: coop tasks unblock %s\n", ui.SafeInline(t.ID))
	}
}

// decisionRef locates one open question for the browser: the queue root that owns it, the task id
// (re-resolved on each visit, so a concurrent move is caught), the index of the question in its
// decision.md, and a display label naming the queue in a multi-queue session ("" when there is only
// one queue — no label needed). A ref with a merge is a fork ready to merge instead.
type decisionRef struct {
	root, label, id string
	question        int // its index in decision.md, from 0
	merge           *readyMerge
}

// decisionRefs turns one queue's blocked tasks into browser refs, one for each open question, or for
// each question when every one is answered, labeled for the roll-up. A decision not written yet, or
// one it cannot read, is one ref: its page says what to write, or reports the read error.
func decisionRefs(root, label string, decisions []Item) []decisionRef {
	var refs []decisionRef
	for _, t := range decisions {
		body, exists, err := readOptionalTaskMetadataPath(filepath.Join(t.Dir, "decision.md"))
		if err != nil || !exists || decisionUnwritten(string(body)) {
			refs = append(refs, decisionRef{root: root, label: label, id: t.ID})
			continue
		}
		sections := parseDecisions(string(body))
		for i, s := range sections {
			if !s.Answered || allAnswered(sections) {
				refs = append(refs, decisionRef{root: root, label: label, id: t.ID, question: i})
			}
		}
	}
	return refs
}

// decisionsArgumentErr refuses an argument coop tasks decisions does not take.
func decisionsArgumentErr(arg string) error {
	if strings.HasPrefix(arg, "-") {
		return unknownOptionErr(arg, "coop tasks decisions", []string{"-i", "--interactive"})
	}
	return ui.UnexpectedArgument(arg, "coop tasks decisions", "coop tasks decisions [-i]")
}

func decisionsNeedTerminalErr() error {
	return &ui.UsageError{
		Headline: "\"coop tasks decisions -i\" needs an interactive terminal",
		Cause:    "Run it directly in your terminal, or answer one decision with coop tasks unblock.",
		Rows:     [][2]string{{"Example:", "coop tasks unblock login-retries \"<answer>\""}, {"Help:", "coop help tasks decisions"}},
	}
}

// decisionsInteractive walks the open decisions one at a time on a tty (`coop tasks decisions -i`):
// each is shown in full, an answer is read and recorded (unblocking the task), and :n / :p move
// between them, :q stops. The forks ready to merge follow, each offering its review and merge. It
// needs a real terminal — in a pipe or the unattended loop there's nobody to answer, so it errors
// instead of hanging.
func decisionsInteractive(project, root string, decisions []Item, merges []readyMerge) (int, error) {
	if !ui.IsTerminal(os.Stdin) {
		return 2, decisionsNeedTerminalErr()
	}
	refs := append(decisionRefs(root, "", decisions), mergeRefs(merges)...)
	return runDecisionBrowser(project, refs, os.Stdin, os.Stdout)
}

// unknownBrowserCommand reports a line shaped like a browser command, a colon and letters only,
// that the question page does not know.
func unknownBrowserCommand(line string) bool {
	if len(line) < 2 || line[0] != ':' {
		return false
	}
	for _, r := range line[1:] {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return true
}

// runDecisionBrowser is the interactive loop with its I/O injected, so it can be driven in a
// test. Each ref carries its own queue root, so one session can span several queues of the one
// project whose history an answer's unblock audits.
func runDecisionBrowser(project string, refs []decisionRef, in io.Reader, out io.Writer) (int, error) {
	p := ui.For(os.Stdout)
	sc := bufio.NewScanner(in)
	answered, returned, changed, parked, deleted, merged := 0, 0, 0, 0, 0, 0
	questions := 0
	for _, ref := range refs {
		if ref.merge == nil {
			questions++
		}
	}
	for i := 0; i >= 0; {
		ref := refs[i]
		if ref.merge != nil {
			// A fork ready to merge is no question: its page runs the fork's own review and merge
			// commands, then reads back whether the merge happened.
			fmt.Fprintf(out, "\n%s\n", decisionDivider(p, i+1, len(refs), "fork "+ref.merge.fork))
			fprintMergePage(out, p, *ref.merge)
			if !sc.Scan() {
				break // EOF / ^D ends the session
			}
			switch strings.TrimSpace(sc.Text()) {
			case ":r":
				runForkFrom(out, "review", ref.merge.fork)
			case ":m":
				runForkFrom(out, "merge", ref.merge.fork)
				if !forkReadyToMerge(project, ref.merge.fork) {
					merged++
					refs = append(refs[:i], refs[i+1:]...)
				}
			case ":q", ":quit":
				i = -1
			case ":p":
				if i > 0 {
					i--
				}
			case ":n", "":
				i++
			default:
				fmt.Fprintf(out, "  Type :r to review the fork, :m to merge it, or press Enter to skip it.\n")
			}
			if i >= len(refs) {
				i = -1
			}
			continue
		}
		t, err := FindTask(ref.root, ref.id)
		if err != nil {
			return -1, err
		}
		fork := taskForkName(ref.root, t)
		decPath := filepath.Join(t.Dir, "decision.md")
		body, exists, err := readOptionalTaskMetadataPath(decPath)
		if err != nil {
			return -1, err
		}
		sections := parseDecisions(string(body))
		question := ref.question
		if question < 0 || question >= len(sections) {
			// Somebody removed the question since the list was made: there is nothing left to answer.
			fmt.Fprintf(out, "  %s no longer has question %d; skipped.\n", sanitizeCell(t.ID), question+1)
			if refs = slices.Delete(refs, i, i+1); i >= len(refs) {
				i = -1
			}
			continue
		}
		section := sections[question]
		where := t.ID
		if ref.label != "" {
			where = ref.label + " · " + t.ID // say which queue this decision lives in
		}
		if fork != "" {
			where += " · in fork " + fork
		}
		if len(sections) > 1 {
			where += fmt.Sprintf(" · question %d of %d", question+1, len(sections))
		}
		fmt.Fprintf(out, "\n%s\n", decisionDivider(p, i+1, len(refs), sanitizeCell(where)))
		if !exists || decisionUnwritten(string(body)) {
			fmt.Fprintf(out, "\n%s\n  %s %s\n", p.Bold(sanitizeCell(t.Title)), p.Dim("Decision not written yet:"), sanitizeCell(displayPath(decPath)))
		} else {
			fprintDecisionBody(out, p, string(body)[section.start:section.end])
		}
		prompt := "Your answer (Enter to skip):"
		if answer := section.Answer; answer != "" {
			// The existing answer is shown, and Enter keeps it — the safe key must never be the
			// one that silently discards a decision somebody already made.
			fmt.Fprintf(out, "  %s %s\n", p.Dim("Answered:"), sanitizeCell(answer))
			prompt = "Your answer (Enter to keep it):"
		}
		key := func(k string) string { return p.Cyan(k) }
		fmt.Fprintf(out, "\n%s\n  %s%s%s%s%s%s%s%s%s\n%s ",
			prompt,
			key(":n"), p.Dim(" next · "), key(":p"), p.Dim(" previous · "),
			key(":b"), p.Dim(" park in backlog · "),
			key(":d"), p.Dim(" delete task · "), key(":q")+p.Dim(" quit"), p.Dim(">"))
		if !sc.Scan() {
			break // EOF / ^D ends the session
		}
		line := strings.TrimSpace(sc.Text())
		// :d deletes (drops) the current decision's task — an unrecoverable folder removal, so route
		// the browser's own scanner through the shared destruction gate (default No, so a stray Enter
		// cancels). A declined confirm is a safe no-op that stays on the current decision. Deleting
		// the folder also drops its ref, so :p/:n never revisit a gone task.
		if line == ":d" {
			readConfirmation := false
			gateErr := ui.DestroyGate("Delete task "+ui.SafeInline(t.ID), false, func(prompt string) bool {
				// The permanent loss, in the future tense, BEFORE the question — the same shape
				// every other destructive preview uses.
				fmt.Fprintf(out, "\n  Its instructions, progress and saved evidence will be permanently deleted.\n\n")
				fmt.Fprintf(out, "%s [y/N]: ", p.Red(prompt))
				if !sc.Scan() {
					return false
				}
				readConfirmation = true
				return ui.ConfirmationResponse(sc.Text(), false)
			})
			if !readConfirmation {
				break // EOF at the confirm ends the session — nothing deleted
			}
			if gateErr != nil {
				continue // declined: stay on the current decision
			}
			removedTask, err := removeTaskFolderAndRecords(ref.root, t)
			if err != nil && removedTask {
				return -1, fmt.Errorf("delete task %s: task was removed, but final lock cleanup failed: %w", t.ID, err)
			}
			if err != nil {
				return -1, fmt.Errorf("delete task %s: %w — task not removed", t.ID, err)
			}
			deleted++
			refs, i = withoutTask(refs, i) // drop the gone task's refs, so :p/:n never revisit it
			continue
		}
		// :b parks the task in the backlog with its decision still open (coop tasks park), so a
		// "not now" answer doesn't re-queue it. A refused park says why and stays on this decision.
		// Only a person at a terminal answers here, so the park is theirs, bound to no process.
		if line == ":b" {
			if err := parkTask(ref.root, t, "", ClaimActor{}); err != nil {
				var refusal *ui.UsageError
				if !errors.As(err, &refusal) {
					return -1, err
				}
				fmt.Fprint(out, refusal.Render(p))
				continue
			}
			parked++
			refs, i = withoutTask(refs, i)
			continue
		}
		switch line {
		case ":q", ":quit":
			i = -1
		case ":p":
			if i > 0 {
				i--
			}
		case ":n", "":
			i++
		default:
			// A mistyped command (:m and :r work only on a fork's merge page) is not an answer:
			// saving it would unblock the task with ":m" as the decision.
			if unknownBrowserCommand(line) {
				fmt.Fprintf(out, "  %s is not a command here. Type your answer, :b to park the task, :d to delete it, :q to quit, or press Enter to skip it.\n", sanitizeCell(line))
				continue
			}
			if !resolutionIsAnswer(line) {
				fmt.Fprintf(out, "  %s\n", waitingAnswerNote)
				continue // nothing saved: ask this question again
			}
			// The answer is for the question this page showed: when another writer changed it
			// meanwhile, nothing is saved, and the page shows the question as it is now.
			changedQuestion := func(err error) bool {
				if !errors.Is(err, errDecisionChanged) {
					return false
				}
				fmt.Fprintf(out, "  The question changed while you answered; nothing was saved. Here it is again.\n")
				return true
			}
			// One line says the answer was saved and where that left the task, before the next
			// question's header: without it the page just changed, and only :q told you anything.
			if t.State == StateBlocked {
				outcome, err := resolveAndUnblock(project, ref.root, t, question, section.revision(), line)
				if changedQuestion(err) {
					continue
				}
				if err != nil {
					return -1, unblockRetryError(t.ID, true, err)
				}
				answered++
				if outcome.open != nil {
					fmt.Fprintf(out, "%s Saved. %s stays blocked: %d of %d questions answered.\n", p.Green("✓"), sanitizeCell(t.Title),
						answeredCount(outcome.open), len(outcome.open))
				} else {
					returned++
					fmt.Fprintf(out, "%s Saved. %s is back in todo.\n", p.Green("✓"), sanitizeCell(t.Title))
					if outcome.commit != "" {
						fmt.Fprintf(out, "  %s\n    %s\n", closesWithoutACommitNote, outcome.commit)
					}
					if fork != "" {
						fmt.Fprintf(out, "\n  %s\n", forkResumeNote(project, fork))
					}
				}
			} else {
				if err := recordAnswerLocked(ref.root, t.ID, decPath, question, section.revision(), line, hostAnswer); changedQuestion(err) {
					continue
				} else if err != nil {
					return -1, err
				}
				appendTaskLog(t.Dir, changedAnswer+line) // best-effort, like the unblock's: the answer is saved
				changed++
				fmt.Fprintf(out, "%s Saved your new answer to %s.\n", p.Green("✓"), sanitizeCell(t.Title))
			}
			i++
		}
		if i >= len(refs) {
			i = -1 // past the last decision → done
		}
	}
	if err := sc.Err(); err != nil {
		return -1, fmt.Errorf("read decision answer: %w", err)
	}
	// Answers, parks, deletions and merges are counted separately: they are different outcomes, and
	// a session that did several must not report any one of them as the whole story.
	var outcomes []string
	switch {
	case answered > 0 && returned == answered:
		outcomes = append(outcomes, fmt.Sprintf("answered %s — %s returned to todo", ui.Count(answered, "question"), pluralTasks(answered)))
	case answered > 0:
		// A task with several questions returns to todo with its last answer, so the counts differ.
		outcomes = append(outcomes, fmt.Sprintf("answered %s — %s returned to todo", ui.Count(answered, "question"), ui.Count(returned, "task")))
	}
	// A new answer for a task already back in todo is saved too, though nothing was unblocked, so the
	// closing line counts it rather than say no answer was saved.
	if changed > 0 {
		outcomes = append(outcomes, "changed "+ui.Count(changed, "answer"))
	}
	if parked > 0 {
		outcomes = append(outcomes, "parked "+ui.Count(parked, "task")+" in the backlog")
	}
	if deleted > 0 {
		outcomes = append(outcomes, "deleted "+ui.Count(deleted, "task"))
	}
	if merged > 0 {
		outcomes = append(outcomes, "merged "+ui.Count(merged, "fork"))
	}
	if len(outcomes) == 0 && questions == 0 {
		ui.Note("No forks merged.")
		return 0, nil
	}
	if len(outcomes) == 0 {
		ui.Note("No answers saved. Tasks are still blocked.")
		return 0, nil
	}
	summary := strings.Join(outcomes, " · ")
	ui.OK("%s", prose.Start(summary))
	return 0, nil
}

// withoutTask drops every ref of the task the ref at i asks about, since a park or a delete takes all
// of its questions with it, and returns where the browser goes on: the first ref after i that is
// left, or -1 when none is.
func withoutTask(refs []decisionRef, i int) ([]decisionRef, int) {
	gone := refs[i]
	var kept []decisionRef
	next := -1
	for j, ref := range refs {
		if ref.merge == nil && ref.root == gone.root && ref.id == gone.id {
			continue
		}
		if next < 0 && j > i {
			next = len(kept)
		}
		kept = append(kept, ref)
	}
	return kept, next
}

// pluralTasks says "task"/"tasks" for the answered count without repeating the number.
func pluralTasks(n int) string {
	if n == 1 {
		return "task"
	}
	return "tasks"
}

// fprintDecisionBody renders a decision.md for the browser: HTML comments stripped, the
// `# Decision:` question bold, the Blocks / Resolution / `---` lines dropped (the id is in the
// header and the answer is what we're collecting), a line's leading `**Label:**` printed as text,
// bold when color is on, the way `coop tasks decisions` prints its Recommendation, and the rest
// indented as written.
func fprintDecisionBody(out io.Writer, p ui.Palette, content string) {
	prevBlank := true // the divider's task id ends the header — the question starts its own block
	// An agent in a box can write this file, and this prints to the terminal of the person answering.
	for _, raw := range strings.Split(stripHTMLComments(content), "\n") {
		line := strings.TrimSpace(sanitizeCell(raw))
		if line == "" {
			prevBlank = true
			continue
		}
		if strings.HasPrefix(line, "**Resolution:**") || strings.HasPrefix(line, "**Blocks:**") || line == "---" {
			continue
		}
		if prevBlank {
			fmt.Fprintln(out)
		}
		prevBlank = false
		if q, ok := strings.CutPrefix(line, "# Decision:"); ok {
			fmt.Fprintln(out, p.Bold(strings.TrimSpace(q)))
		} else if bullet, label, rest, ok := markdownLabel(line); ok {
			fmt.Fprintln(out, "  "+bullet+p.Bold(label)+rest)
		} else {
			fmt.Fprintln(out, "  "+line)
		}
	}
}

// markdownLabel splits a line that opens with a bold label — "**Why it is blocked:** text", or an
// option "- **A.** text" or "- **A — disk:** text" — into its bullet, the label without its
// asterisks, and the rest exactly as written. Only that leading label is markup to drop; the text
// after it is not touched. A label ends with a colon; the letter Coop writes before an option
// ("A.") is a label only on a bullet, so bold text that opens a sentence stays as written.
func markdownLabel(line string) (bullet, label, rest string, ok bool) {
	if after, cut := strings.CutPrefix(line, "- "); cut {
		bullet, line = "- ", after
	}
	inner, ok := strings.CutPrefix(line, "**")
	if !ok {
		return "", "", "", false
	}
	label, rest, ok = strings.Cut(inner, "**")
	if !ok || strings.TrimSpace(label) == ":" {
		return "", "", "", false
	}
	if !strings.HasSuffix(label, ":") && (bullet == "" || !optionLetterLabel.MatchString(label)) {
		return "", "", "", false
	}
	return bullet, label, rest, true
}

// optionLetterLabel is the label Coop writes before each option, inside its asterisks: "A.".
var optionLetterLabel = regexp.MustCompile(`^[A-Z]{1,2}\.$`)

// stripHTMLComments removes <!-- … --> spans (the per-file header coop seeds and the inline
// placeholder on the Resolution line), so the browser shows only human-meaningful content.
func stripHTMLComments(s string) string {
	for {
		i := strings.Index(s, "<!--")
		if i < 0 {
			return s
		}
		end := strings.Index(s[i:], "-->")
		if end < 0 {
			return s[:i] // unterminated — drop the rest
		}
		s = s[:i] + s[i+end+len("-->"):]
	}
}

// taskShapeIssues reports a required section (taskSections) whose **Heading:** is absent from a
// task.md body — the structural half of "self-contained"; unfilledParts is the other half. Derived
// from taskSections so lint and the scaffold share one shape source.
func taskShapeIssues(body string) []string {
	var issues []string
	for _, s := range taskSections {
		if !strings.Contains(body, "**"+s.heading+":**") {
			issues = append(issues, "missing the **"+s.heading+"** section")
		}
	}
	return issues
}

// unfilledParts names what a task.md still leaves to write: each required section that is empty or
// wholly a template placeholder, then "a subtask" when a checklist item is one. A fresh scaffold is
// all placeholders. The loop still takes such a task, because the scaffold's header tells its agent
// to fill them in before any other work, but lint names it so a person sees what is unwritten.
func unfilledParts(content string) []string {
	var parts []string
	for _, s := range taskSections {
		if text, ok := sectionText(content, s.heading); ok && (text == "" || isPlaceholder(text)) {
			parts = append(parts, s.heading)
		}
	}
	for _, item := range ScanChecklist(content) {
		if isPlaceholder(item.Label) {
			return append(parts, "a subtask")
		}
	}
	return parts
}

// sectionText is the text of the **heading:** section in content: the rest of its line and the
// lines under it, up to the next required section or markdown heading outside a code fence. ok is
// false when there is no such section.
func sectionText(content, heading string) (text string, ok bool) {
	var lines []string
	inFence := false
	for _, line := range strings.Split(content, "\n") {
		boundary := !inFence && (strings.HasPrefix(line, "#") || startsTaskSection(line))
		if fenceMarker(line) {
			inFence = !inFence
		}
		switch {
		case ok && boundary:
			return strings.TrimSpace(strings.Join(lines, "\n")), true
		case ok:
			lines = append(lines, line)
		case boundary && strings.HasPrefix(line, "**"+heading+":**"):
			ok = true
			lines = append(lines, strings.TrimPrefix(line, "**"+heading+":**"))
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), ok
}

func startsTaskSection(line string) bool {
	for _, s := range taskSections {
		if strings.HasPrefix(line, "**"+s.heading+":**") {
			return true
		}
	}
	return false
}

// isPlaceholder reports whether s is wholly one <…> placeholder, as the templates write them. Text
// that only uses angle brackets, such as "The <div> wrapper" or "<Button> renders <Icon>", is not.
func isPlaceholder(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 2 && s[0] == '<' && s[len(s)-1] == '>' && !strings.ContainsAny(s[1:len(s)-1], "<>")
}

func tasksFolderLint(root string) (int, error) {
	known, err := taskIDsIn([]string{root})
	if err != nil {
		return -1, err
	}
	return lintTaskQueue(root, known)
}

// taskIDsIn is every task id the queues at roots hold, backlog included: what a waits_on line may
// name. Several queues are linted against all of them, as the loop resolves a wait across them.
func taskIDsIn(roots []string) (map[string]bool, error) {
	ids := map[string]bool{}
	for _, root := range roots {
		items, err := readTaskTree(root, TaskStates...) // the ids alone: the lint reads each task itself
		if err != nil {
			return nil, err
		}
		ideas, err := ReadBacklog(root)
		if err != nil {
			return nil, err
		}
		for _, t := range append(items, ideas...) {
			ids[t.ID] = true
		}
	}
	return ids, nil
}

// lintStatusField: a status field is forbidden, because the directory IS the status.
const lintStatusField = "has a `status:` field — remove it; the parent directory is the status"

// lintArchivedTasks reads each finished task once, through one open folder, and adds its findings in
// order. A done task is the shipped record: it says what was done, not what Coop's scaffold asked
// for. A state.md without the four fields is skipped here rather than guessed at. An empty log.md is
// not named: completion refuses one now, and listing the archive's old ones would bury the findings
// someone can act on.
func lintArchivedTasks(items []Item, add func(id, msg string)) error {
	if len(items) == 0 {
		return nil
	}
	done, err := openStateFolder(filepath.Dir(items[0].Dir))
	if err != nil {
		return err
	}
	defer done.Close()
	found := make([][]string, len(items))
	err = eachArchived(items, func(i int, t Item) error {
		root, err := openRealSubroot(done, t.ID)
		if err != nil {
			return fmt.Errorf("read task %s/%s: %w", t.State, t.ID, err)
		}
		defer root.Close()
		_, body, exists, err := readTaskFolderIn(root, t.Dir, t.State)
		if err != nil {
			return fmt.Errorf("read task %s/%s: %w", t.State, t.ID, err)
		}
		if !exists {
			return fmt.Errorf("task %s lost task.md while linting", t.ID)
		}
		if fields, _ := SplitFrontmatter(body); fields["status"] != "" {
			found[i] = append(found[i], lintStatusField)
		}
		if fields, err := readTaskStateIn(root); err == nil {
			// A task closed as never written keeps its template state.md, and its log says why.
			if labels := StateTemplateFields(fields); len(labels) > 0 && !closedUnwritten(t.Dir) {
				found[i] = append(found[i], StateTemplateText(labels)+" — write "+stateTemplateFix)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i, t := range items {
		for _, msg := range found[i] {
			add(t.ID, msg)
		}
	}
	return nil
}

// lintTaskQueue is coop tasks lint for the queue at root; known holds every task id a waits_on
// line there may name.
func lintTaskQueue(root string, known map[string]bool) (int, error) {
	items, err := ReadOpenTaskTree(root) // lintArchivedTasks reads the finished ones
	if err != nil {
		return -1, err
	}
	var findings []string
	// A box names the folders, so a name is escaped before it reaches the terminal.
	add := func(id, msg string) { findings = append(findings, fmt.Sprintf("  %s: %s", ui.SafeInline(id), msg)) }
	// Every queue needs all four state dirs, or the move-a-folder-between-states protocol renames a
	// task into a missing dir and silently corrupts the queue (see ScaffoldStateDirs). Flag any queue
	// that lacks one.
	if fi, err := os.Stat(root); err == nil && fi.IsDir() {
		for _, st := range TaskStates {
			if s, e := os.Stat(filepath.Join(root, st)); e != nil || !s.IsDir() {
				add(st, "state directory is missing. Run 'coop init' to restore it")
			}
		}
	}
	// ReadTaskTree and ReadBacklog skip a regular file where only task folders belong (a Finder
	// .DS_Store must not hide the queue) and a folder with no task.md, so lint is where either
	// becomes visible instead of staying silently unread: a task someone wrote as a file, or evidence
	// saved into a folder that is no task (a shell writes to an unmatched glob as a literal name).
	// Dot-named entries are tool scratch, Coop's own staging folders included.
	for _, st := range append(slices.Clone(TaskStates), StateBacklog) {
		if info, err := os.Lstat(filepath.Join(root, st)); err != nil || !info.IsDir() {
			continue // a missing state dir is reported above; ReadTaskTree and coop backlog refuse a linked one
		}
		entries, err := os.ReadDir(filepath.Join(root, st))
		if err != nil {
			return -1, err
		}
		for _, e := range entries {
			name := e.Name()
			switch {
			case strings.HasPrefix(name, "."):
			case e.Type().IsRegular():
				add(st+"/"+name, "is a file, not a task folder — every task is a folder holding a task.md; move it into one or remove it")
			case e.IsDir():
				if _, err := os.Lstat(filepath.Join(root, st, name, "task.md")); errors.Is(err, os.ErrNotExist) {
					add(st+"/"+name, "is a folder with no task.md, so co:op does not see it as a task — move its files into the task folder they belong to, or remove it")
				} else if err != nil {
					return -1, err
				}
			}
		}
	}
	// A listing has the archive last, and so do the findings.
	archived := slices.IndexFunc(items, func(t Item) bool { return t.State == StateDone })
	if archived < 0 {
		archived = len(items)
	}
	for _, t := range items[:archived] {
		bodyBytes, exists, err := readOptionalTaskMetadataPath(filepath.Join(t.Dir, "task.md"))
		if err != nil {
			return -1, err
		}
		if !exists {
			return -1, fmt.Errorf("task %s lost task.md while linting", t.ID)
		}
		body := string(bodyBytes)
		// blocked ⇒ a decision.md is present. A RESOLVED decision.md rides along as the audit trail
		// once unblocked (todo→in_progress→done); only an UNRESOLVED one on a non-blocked task is the
		// inconsistency — an open one-way door waiting in the queue instead of parked in 50_blocked/.
		if t.State == StateBlocked && !t.HasDecision {
			add(t.ID, "blocked but has no decision.md — add one, or unblock it")
		}
		// A blocked task waits on its question, so a decision.md with none asks a person nothing:
		// coop tasks decisions shows it only as a file to write. An answered one waits for unblock.
		if t.State == StateBlocked && t.HasDecision {
			decision, _, err := readOptionalTaskMetadataPath(filepath.Join(t.Dir, "decision.md"))
			if err != nil {
				return -1, err
			}
			const fill = " — write the question, why it is blocked, the options and your recommendation in it"
			switch body := string(decision); {
			case strings.TrimSpace(body) == "":
				add(t.ID, "blocked but its decision.md is empty"+fill)
			case decisionUnwritten(body) && !allAnswered(parseDecisions(body)):
				add(t.ID, "blocked but its decision.md is still the template"+fill)
			}
		}
		if t.WaitsOn != "" && !known[t.WaitsOn] {
			add(t.ID, "waits_on names "+ui.SafeInline(t.WaitsOn)+", but no task has that id — fix the id, or delete the waits_on line")
		}
		if t.State == StateTodo && t.HasDecision {
			resolved, err := decisionResolved(filepath.Join(t.Dir, "decision.md"))
			if err != nil {
				return -1, err
			}
			if !resolved {
				add(t.ID, "has an unresolved decision.md but is todo — block it, or write its Resolution")
			}
		}
		fields, _ := SplitFrontmatter(body)
		if fields["status"] != "" {
			add(t.ID, lintStatusField)
		}
		// the loop reads an unknown priority as normal, so a typo would silently change nothing
		if v, ok := fields["priority"]; ok && !slices.Contains(taskPriorities, v) {
			add(t.ID, fmt.Sprintf("has priority %q — use high, normal or low", v))
		}
		// A rank that is not a positive number orders nothing, so the task keeps its folder place.
		if v, ok := fields[rankField]; ok && parseRank(v) == 0 {
			add(t.ID, fmt.Sprintf("has rank %q, which is not a positive number, so it orders nothing — move it with coop tasks edit --before or --after, or delete the line", v))
		}
		// A not_before Coop cannot read holds nothing back, so the task can start now: hiding it
		// until someone noticed the typo would be worse. This is where the typo is named.
		if v, ok := fields[notBeforeField]; ok {
			if _, err := parseNotBefore(v); err != nil {
				add(t.ID, fmt.Sprintf("has not_before %q, which is not an RFC 3339 time, so the task does not wait and can start now — write it like %s, or delete the line", v, notBeforeExample))
			}
		}
		// self-contained: frontmatter, every shape section present, and none still the template's
		// placeholder (not for done, which is the shipped record).
		if _, _, ok := frontmatterLines(body); !ok {
			add(t.ID, "task.md has no frontmatter — start it with the --- block of id, title, labels and updated")
		}
		for _, issue := range taskShapeIssues(body) {
			add(t.ID, "not self-contained: "+issue)
		}
		if parts := unfilledParts(body); len(parts) > 0 {
			add(t.ID, "not filled in yet: "+ui.List(parts, "and")+" (an agent that takes the task fills them in first)")
		}
	}
	if err := lintArchivedTasks(items[archived:], add); err != nil {
		return -1, err
	}
	if len(findings) == 0 {
		if len(items) == 0 {
			ui.Note("No tasks to check.")
		} else {
			ui.OK("Checked %s — no task-file issues", ui.Count(len(items), "task"))
		}
		return 0, nil
	}
	for _, f := range findings {
		fmt.Println(f)
	}
	ui.Error("Found %s", ui.Count(len(findings), "task-file issue"))
	return 1, nil
}

// printAddedTask is coop tasks add --json and coop backlog add --json: the new task as a program
// reads it. state is the folder it was created in: todo, or backlog for an idea.
func printAddedTask(id, path, state string) error {
	word := "todo"
	if state == StateBacklog {
		word = "backlog"
	}
	body, err := json.MarshalIndent(struct {
		Version int    `json:"version"`
		ID      string `json:"id"`
		Path    string `json:"path"`
		State   string `json:"state"`
	}{1, id, path, word}, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

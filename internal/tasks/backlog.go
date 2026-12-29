package tasks

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

// coop backlog — the staging drawer for unscheduled ideas, kept as task folders under
// .agent/tasks/xx_backlog/. An idea that's ready becomes live work with `coop backlog promote <id>` —
// a folder move to 00_todo/, not a hand-rewrite. xx_backlog lives OUTSIDE the lifecycle states
// (taskstate.All), so the loop, the Stop hook, and every counter ignore it; only the commands here
// read it (ReadBacklog/findBacklogTask).
// Queue resolution and the monorepo roll-up mirror CmdTasks, so backlog behaves the same across queues.

// BacklogVerbs are the canonical `coop backlog` subcommands — the source for the unknown-subcommand
// suggester (a bare `coop backlog` lists the drawer, so it isn't a verb).
var BacklogVerbs = []string{"ls", "add", "rm", "promote"}

// backlogArgSpecs validates the structured backlog subcommands (like taskArgSpecs for tasks); add takes
// a free-form title, so it's intentionally absent and validates its own args in tasksFolderAdd.
// ls takes a text to match (parseBacklogListArgs), and CmdBacklog takes its --project first.
var backlogArgSpecs = map[string]taskArgSpec{
	"rm":      {[]string{"--yes", "-y"}, 1, "coop backlog rm <task-id> [--if-unchanged <sha256> --tasks <path>] [--yes]"},
	"promote": {nil, 1, "coop backlog promote <task-id>"},
}

// CmdBacklog drives `coop backlog` — the staging drawer for unscheduled ideas.
func CmdBacklog(cfg *config.Config, args []string) (int, error) {
	flags, rest, err := ExtractTasksFlags("coop backlog", args)
	if err != nil {
		return 2, err
	}
	// A leading flag is the default listing with that flag: `coop backlog --foo` means `coop
	// backlog ls --foo`, not a subcommand named "--foo". --tasks is already pulled out, so
	// anything flag-shaped still at the front is an ls flag, validated before queue dispatch.
	// See rule bare-flag-routes-to-default-view.
	if len(rest) > 0 && strings.HasPrefix(rest[0], "-") && rest[0] != "-" {
		rest = append([]string{"ls"}, rest...)
	}
	// A mistyped verb is the answer wherever it is typed, before the project check below.
	if len(rest) > 0 && !slices.Contains(BacklogVerbs, rest[0]) {
		return 2, ui.UnknownSubcommand("backlog", rest[0], BacklogVerbs)
	}
	repo, err := box.ResolveRepo(cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	project, err := projectFolder(cfg, repo)
	if err != nil {
		return -1, err
	} else if project == "" {
		return 1, noProject(repo)
	}
	sub := ""
	if len(rest) > 0 {
		sub = rest[0]
	}
	projectName := ""
	if sub == "ls" {
		var args []string
		if projectName, args, err = extractProjectFlag(rest[1:], "coop backlog ls"); err != nil {
			return 2, err
		}
		rest = append([]string{"ls"}, args...)
	}
	rels, err := TaskQueues(cfg, repo, flags)
	if err != nil {
		return 2, err
	}
	if projectName != "" {
		ch, err := projectQueue(cfg, repo, flags, "coop backlog ls", projectName)
		if err != nil {
			return 2, err
		}
		rels = []string{ch.Rel}
	}
	var expected string
	if at := slices.Index(rest, "--if-unchanged"); sub == "rm" && at > 0 {
		if at+1 >= len(rest) || rest[at+1] == "" || !validDigest(rest[at+1]) {
			return 2, taskLookupRefusal("Use the SHA-256 of task.md with --if-unchanged", "coop help backlog rm")
		}
		expected = rest[at+1]
		rest = append(rest[:at:at], rest[at+2:]...)
	}
	if spec, ok := backlogArgSpecs[sub]; ok {
		if err := validateArgs("backlog "+sub, rest[1:], spec); err != nil {
			return 2, err
		}
	}
	// A click in a previously drawn panel must never search another queue,
	// even when the selected idea has since moved.
	if expected != "" {
		if len(flags) != 1 || flags[0] == "" || len(rels) != 1 {
			return 2, taskLookupRefusal("Choose one queue with --tasks for an exact deletion", "coop help backlog rm")
		}
		root := filepath.Join(repo, rels[0])
		release, err := PinQueues(repo, []string{root})
		if err != nil {
			return -1, err
		}
		defer release()
		return removeBacklogIdea(root, rest[1:], expected)
	}
	if len(rels) > 1 {
		// A monorepo configures several queues (the same set coop tasks/loop drain), each with its own
		// xx_backlog. ls rolls up across them; the id commands (rm/promote) find the item in whichever
		// queue holds it; only add — which CREATES into a queue — needs one unambiguous target.
		switch sub {
		case "", "ls":
			text, err := parseBacklogListArgs(rest[min(1, len(rest)):])
			if err != nil {
				return 2, err
			}
			return backlogListAll(repo, rels, text)
		case "rm", "promote":
			return backlogAcrossQueues(repo, rels, rest)
		case "add":
			return 2, &ui.UsageError{
				Headline: "Choose a queue for this idea",
				Cause:    "This repository has more than one task queue.",
				Rows: [][2]string{
					{"Example:", `coop backlog add "Redesign account permissions" --tasks ` + exampleQueue(rels)},
					{"Help:", "coop help backlog add"},
				},
			}
		default:
			return 2, ui.UnknownSubcommand("backlog", sub, BacklogVerbs)
		}
	}
	if len(rels) == 0 {
		return 2, noQueueConfigured("coop backlog")
	}
	return cmdBacklogFolder(project, filepath.Join(repo, rels[0]), rest)
}

// cmdBacklogFolder dispatches `coop backlog <sub>` against a single queue root (…/.agent/tasks). A bare
// `coop backlog` lists the drawer (the useful default, like bare `coop tasks`); add/rm/promote are the
// verbs. The queue need not exist yet — `add` creates xx_backlog on demand, setting a new queue up in
// project the way `coop tasks add` does.
func cmdBacklogFolder(project, root string, rest []string) (int, error) {
	// A leading flag is the default listing with that flag, same as CmdBacklog's own check —
	// kept here too so this dispatcher is correct on its own, not just via that caller. See rule
	// bare-flag-routes-to-default-view.
	if len(rest) > 0 && strings.HasPrefix(rest[0], "-") && rest[0] != "-" {
		rest = append([]string{"ls"}, rest...)
	}
	sub := ""
	var args []string
	if len(rest) > 0 {
		sub = rest[0]
		args = rest[1:]
	}
	if spec, ok := backlogArgSpecs[sub]; ok {
		if err := validateArgs("backlog "+sub, args, spec); err != nil {
			return 2, err
		}
	}
	switch sub {
	case "", "ls":
		text, err := parseBacklogListArgs(args)
		if err != nil {
			return 2, err
		}
		return backlogFolderList(root, text)
	case "add":
		return tasksFolderAddWithProject(root, args, StateBacklog, "backlog add", project)
	case "rm":
		return backlogFolderRemove(root, args)
	case "promote":
		return backlogFolderPromote(root, args)
	default:
		return 2, ui.UnknownSubcommand("backlog", sub, BacklogVerbs)
	}
}

// backlogFolderList prints one queue's backlog drawer: title-first, id faint below — the task list's
// shape, but without state grouping (everything here is one state) and without the subtask/blocked
// markers (a parked idea's placeholder subtask is noise, and nothing here is blocked). Empty is a note.
func backlogFolderList(root, text string) (int, error) {
	items, err := ReadBacklog(root)
	if err != nil {
		return -1, err
	}
	if len(items) == 0 {
		ui.Note("No saved ideas yet.")
		ui.Note("")
		ui.Note(`  Save one: coop backlog add "Describe the idea"`)
		return 0, nil
	}
	printBacklog(items, text)
	return 0, nil
}

// parseBacklogListArgs reads `coop backlog ls` arguments after --project: at most one text to match.
func parseBacklogListArgs(args []string) (string, error) {
	const command, usage = "coop backlog ls", "coop backlog ls [<text>] [<options>]"
	text := ""
	for i, a := range args {
		switch {
		case strings.HasPrefix(a, "-") && a != "-":
			return "", ui.UnknownOptionAmong(a, command, []string{"--project"})
		case i > 0:
			return "", ui.UnexpectedArgument(a, command, usage)
		}
		text = a
	}
	return text, nil
}

// printBacklog prints a queue's ideas whose title or id holds text, in any letter case.
func printBacklog(items []Item, text string) {
	p := ui.For(os.Stdout)
	match := listRequest{text: text}
	items = slices.DeleteFunc(slices.Clone(items), func(t Item) bool { return !match.matches(t) })
	if len(items) == 0 {
		fmt.Printf("No saved ideas matching %q.\n", text)
		return
	}
	heading := ui.Count(len(items), "idea")
	if text != "" {
		heading += fmt.Sprintf(" matching %q", text)
	}
	fmt.Printf("%s · %s\n", p.Bold("Backlog"), heading)
	for _, t := range items {
		fmt.Println() // one blank line between items
		for _, tl := range ui.WrapLines(t.Title, titleWrapWidth()) {
			fmt.Printf("  %s\n", tl)
		}
		fmt.Printf("    %s\n", p.Faint(t.ID))
	}
	fmt.Print("\n")
	fmt.Println("Ready to start: coop backlog promote <id>")
}

// backlogFolderRemove deletes a backlog item (a discarded idea). Reuses the ui.DestroyGate confirmation, so
// a fat-fingered id can't silently drop an idea and a piped run must opt in with --yes. A person who
// answers no gets exit 1, as every declined confirmation does (ui.DeclineExit).
func backlogFolderRemove(root string, args []string) (int, error) {
	return removeBacklogIdea(root, args, "")
}

func removeBacklogIdea(root string, args []string, expected string) (int, error) {
	yes := ui.HasYes(args)
	var pos []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
		}
	}
	if len(pos) != 1 {
		return 2, ui.MissingArgument("task ID", "coop backlog rm", "coop backlog rm <task-id> [--yes]")
	}
	t, err := findBacklogTask(root, pos[0]) // resolve the (possibly substring) match first, so the gate names it
	if err != nil {
		return lookupExit(err), err
	}
	if expected != "" && t.ID != pos[0] {
		return 2, taskLookupRefusal(fmt.Sprintf("Idea %q is no longer in this backlog", pos[0]), "coop backlog")
	}
	// The blast radius before the question: which idea, its exact folder, and what goes with it.
	ui.Note("Delete idea: %s", t.Title)
	ui.Note("")
	ui.Note("  %s", displayPath(t.Dir))
	ui.Note("  Its notes and saved files will be permanently deleted.")
	ui.Note("")
	if err := ui.DestroyGate("Delete this idea", yes); err != nil {
		return ui.DeclineExit(err), backlogCancelled(err)
	}
	if expected != "" {
		body, err := readTaskFile(t.Dir)
		if err != nil {
			return -1, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(body)) != expected {
			return 1, taskLookupRefusal("The idea changed. Read it again before deleting it", "coop backlog")
		}
	}
	if err := removeTaskFolder(root, t); err != nil {
		return -1, err
	}
	ui.OK("Deleted idea: %s", t.Title)
	return 0, nil
}

// backlogFolderPromote moves a backlog item into 00_todo/ — the whole point of the drawer: an idea
// that's ready becomes live work by a folder move (its id, log, and notes travel with it), not a
// hand-rewrite. Reuses MoveTaskDir, so a torn move / id collision in todo is caught the same way.
func backlogFolderPromote(root string, args []string) (int, error) {
	if len(args) < 1 {
		return 2, ui.MissingArgument("task ID", "coop backlog promote", "coop backlog promote <task-id>")
	}
	t, err := findBacklogTask(root, args[0])
	if err != nil {
		return lookupExit(err), err
	}
	// A parked task (coop tasks park) comes back with its question: an open decision returns it to
	// blocked, since a todo task with an unanswered decision.md is what lint rejects.
	dest := StateTodo
	if t.HasDecision {
		resolved, err := decisionResolved(filepath.Join(t.Dir, "decision.md"))
		if err != nil {
			return -1, err
		}
		if !resolved {
			dest = StateBlocked
		}
	}
	if err := MoveTaskDir(root, t, dest); err != nil {
		return -1, err
	}
	if dest == StateBlocked {
		ui.OK("Moved to blocked: %s", t.Title)
		ui.Note("")
		ui.Note("  Its decision is still open: coop tasks decisions -i")
		return 0, nil
	}
	ui.OK("Moved to todo: %s", t.Title)
	ui.Note("")
	ui.Note("  %s", displayPath(filepath.Join(root, StateTodo, t.ID, "task.md")))
	return 0, nil
}

// backlogListAll rolls up `coop backlog` across the configured queues (a monorepo), each under its
// rel-path banner — the backlog analog of tasksListAll.
func backlogListAll(repo string, rels []string, text string) (int, error) {
	p := ui.For(os.Stdout)
	for i, rel := range rels {
		if i > 0 {
			fmt.Println() // one blank line between queues, as between the sections inside one
		}
		fmt.Println(banner(p, rel))
		root := filepath.Join(repo, rel)
		items, err := ReadBacklog(root)
		if err != nil {
			return -1, err
		}
		if len(items) == 0 {
			fmt.Println(p.Gray("  No saved ideas yet."))
			continue
		}
		printBacklog(items, text)
	}
	return 0, nil
}

// backlogAcrossQueues routes `coop backlog rm|promote <id>` in a monorepo: find which queue's backlog
// holds the id, then run the single-queue handler against it — the backlog analog of tasksAcrossQueues.
func backlogAcrossQueues(repo string, rels []string, rest []string) (int, error) {
	args := rest[1:]
	id := ""
	for _, x := range args {
		if !strings.HasPrefix(x, "-") {
			id = x
			break
		}
	}
	if id == "" {
		// No id: delegate to the first queue so the handler's own usage error is what the user sees.
		return cmdBacklogFolder("", filepath.Join(repo, rels[0]), rest)
	}
	rel, err := queueOfBacklogTask(repo, rels, id)
	if err != nil {
		return lookupExit(err), err
	}
	return cmdBacklogFolder("", filepath.Join(repo, rel), rest) // rm and promote never make a queue
}

// queueOfBacklogTask finds which configured queue's xx_backlog holds the id — the backlog analog of
// queueOfTask, sharing its exact/substring precedence and duplicate-across-queues handling.
func queueOfBacklogTask(repo string, rels []string, id string) (string, error) {
	return queueOfTaskWith(repo, rels, id, "coop backlog", ReadBacklog)
}

// exampleQueue is the queue an ambiguous `coop backlog add` suggests: a real configured one, and
// preferably a subproject's — the root queue is the one the user already tried by default.
func exampleQueue(rels []string) string {
	for _, rel := range rels {
		if !strings.HasPrefix(rel, TasksRoot) {
			return rel
		}
	}
	return rels[0]
}

// backlogCancelled turns a declined confirmation into the sentence a person expects, and refuses a
// gate nothing could answer (a pipe with no --yes) in the shared block. It runs BEFORE any
// deletion, so it can truthfully say the idea was kept.
func backlogCancelled(err error) error {
	if errors.Is(err, ui.ErrCancelled) {
		ui.Note("")
		ui.Note("Cancelled. The idea was kept.")
		return ui.Reported(err)
	}
	if errors.Is(err, ui.ErrNeedsConfirmation) {
		return ui.ConfirmationRequired("coop backlog rm")
	}
	return err
}

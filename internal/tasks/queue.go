package tasks

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// ExtractTasksFlags pulls every `--tasks <path>` (or `--tasks=<path>`) out of args,
// returning the collected paths and the remaining args. Shared by `coop tasks` and
// `coop loop` so they accept the same repeatable flag. A trailing `--tasks` with no path
// is an error, not a silently-dropped flag. Everything from a bare `--` on belongs to a command
// the caller runs (coop tasks lease <id> -- <command>), so it is passed through untouched.
func ExtractTasksFlags(command string, args []string) (tasks []string, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			return tasks, append(rest, args[i:]...), nil
		}
		if v, n, ok, e := ui.FlagValue(args, i, "--tasks"); ok {
			if e != nil {
				return nil, nil, ui.MissingOptionValue("--tasks", command, command+" --tasks .agent/tasks")
			}
			tasks = append(tasks, v)
			i += n - 1
			continue
		}
		rest = append(rest, args[i])
	}
	return tasks, rest, nil
}

// extractProjectFlag pulls `--project <name>` (or `--project=<name>`) out of the args of command:
// coop tasks add, coop tasks ls or coop backlog ls. It is intentionally separate from
// ExtractTasksFlags: --tasks targets a raw queue path for every tasks command, while --project is
// the friendly umbrella-project selector for the commands that create or list.
func extractProjectFlag(args []string, command string) (projectName string, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		if v, n, ok, e := ui.FlagValue(args, i, "--project"); ok {
			if e != nil {
				return "", nil, ui.MissingOptionValue("--project", command, command+" --project web"+projectExampleTail(command))
			}
			if projectName != "" {
				return "", nil, ui.RepeatedOption("--project", command)
			}
			projectName = v
			i += n - 1
			continue
		}
		rest = append(rest, args[i])
	}
	return projectName, rest, nil
}

// projectExampleTail is what follows --project <name> in an example of command: add needs a title.
func projectExampleTail(command string) string {
	if strings.HasSuffix(command, " add") {
		return ` "Fix login retries"`
	}
	return ""
}

// projectQueue resolves `--project <name>` for command to the root or subproject queue it names.
// --tasks and COOP_TASKS choose queues too, so either refuses it, as does a project with no
// subprojects or a name that matches no single queue.
func projectQueue(cfg *config.Config, repo string, flags []string, command, name string) (taskProjectChoice, error) {
	if len(flags) > 0 {
		return taskProjectChoice{}, ui.ConflictingOptions("--project", "--tasks", command)
	}
	if len(cfg.TasksFiles) > 0 {
		return taskProjectChoice{}, &ui.UsageError{
			Headline: `Cannot use "--project" while COOP_TASKS is set`,
			Cause:    "COOP_TASKS already chooses the task queue. Unset it, or leave out --project.",
			Rows:     [][2]string{{"Help:", ui.HelpCommand(command)}},
		}
	}
	choices, umbrella, err := taskProjectChoices(repo)
	if err != nil {
		return taskProjectChoice{}, err
	}
	if !umbrella {
		return taskProjectChoice{}, &ui.UsageError{
			Headline: fmt.Sprintf("No subprojects for %q in %q", "--project", command),
			Cause:    ".agent/project.yaml lists no subprojects, so this repository has one task queue.\nLeave out --project.",
			Rows:     [][2]string{{"Help:", ui.HelpCommand(command)}},
		}
	}
	ch, ok := findTaskProjectChoice(choices, name)
	if !ok {
		return taskProjectChoice{}, taskProjectError(command, name, choices)
	}
	return ch, nil
}

type taskProjectChoice struct {
	Name string
	Rel  string
	Note string
}

// taskProjectChoices returns the add targets for an umbrella project. The root queue is always an
// explicit choice for repo-wide/cross-project work, even if it has not been created yet; add can
// bootstrap it just like any other queue.
func taskProjectChoices(repo string) ([]taskProjectChoice, bool, error) {
	p, err := project.Load(repo)
	if err != nil {
		return nil, false, err
	}
	if len(p.Subprojects) == 0 {
		return nil, false, nil
	}
	choices := []taskProjectChoice{{
		Name: "root",
		Rel:  filepath.Join(".agent", "tasks"),
		Note: "repo-wide or cross-project work",
	}}
	for _, sub := range p.Subprojects {
		choices = append(choices, taskProjectChoice{
			Name: sub,
			Rel:  filepath.Join(sub, ".agent", "tasks"),
		})
	}
	return choices, true, nil
}

// findTaskProjectChoice resolves --project by full path first, then by BASENAME when that is
// unambiguous. Members are repo-relative paths, and a nested one is a mouthful
// (terraform/environments/va1) — typing the last segment is what anyone actually reaches for. The
// shorthand only resolves when exactly one member ends in that segment: with two (apps/web and
// site/web) the name is genuinely ambiguous and picking one silently would file work in the wrong
// queue, so it stays an error listing the candidates.
func findTaskProjectChoice(choices []taskProjectChoice, name string) (taskProjectChoice, bool) {
	for _, ch := range choices {
		if ch.Name == name {
			return ch, true
		}
	}
	var matches []taskProjectChoice
	for _, ch := range choices {
		if ch.Name != "root" && path.Base(ch.Name) == name {
			matches = append(matches, ch)
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return taskProjectChoice{}, false
}

// workingSubproject is the umbrella member holding the working folder, the nearest one when members
// nest. The shell may reach the repository through a link, so the folder is matched, not spelled.
func workingSubproject(repo string, choices []taskProjectChoice) (taskProjectChoice, bool) {
	cwd, err := os.Getwd()
	if err != nil {
		return taskProjectChoice{}, false
	}
	rel, err := box.RepoRelative(repo, cwd)
	if err != nil || !filepath.IsLocal(rel) {
		return taskProjectChoice{}, false
	}
	var members []string
	for _, ch := range choices {
		if ch.Name != "root" {
			members = append(members, ch.Name)
		}
	}
	member, ok := project.NearestSubproject(members, rel)
	if !ok {
		return taskProjectChoice{}, false
	}
	return findTaskProjectChoice(choices, member)
}

// ambiguousTaskProjects returns the members a shorthand name matches when there is more than one,
// so the error can name them instead of just saying "unknown".
func ambiguousTaskProjects(choices []taskProjectChoice, name string) []string {
	var matches []string
	for _, ch := range choices {
		if ch.Name != "root" && path.Base(ch.Name) == name {
			matches = append(matches, ch.Name)
		}
	}
	if len(matches) < 2 {
		return nil
	}
	return matches
}

// taskProjectError refuses command in an umbrella project when it cannot tell which queue is meant:
// coop tasks add with no --project at the repository root, or a --project that names no single
// queue. The queues are the answer, so the block lists them. Names and paths come from
// .agent/project.yaml, which a box can write, so they are escaped.
func taskProjectError(command, name string, choices []taskProjectChoice) error {
	example := "root"
	names, rels := make([]string, len(choices)), make([]string, len(choices))
	nameWidth, relWidth := 0, 0
	for i, ch := range choices {
		names[i], rels[i] = ui.SafeInline(ch.Name), ui.SafeInline(filepath.ToSlash(ch.Rel))
		nameWidth, relWidth = max(nameWidth, len([]rune(names[i]))), max(relWidth, len([]rune(rels[i])))
		if example == "root" && ch.Name != "root" {
			example = names[i]
		}
	}
	refusal := &ui.UsageError{}
	switch dupes := ambiguousTaskProjects(choices, name); {
	case name == "":
		refusal.Headline = fmt.Sprintf("Choose a project for %q", command)
		refusal.Cause = "This repository has " + ui.Count(len(choices), "task queue") + ". Choose one with --project.\n" +
			"Inside a subproject's folder, add uses that subproject."
	case dupes != nil:
		for i := range dupes {
			dupes[i] = ui.SafeInline(dupes[i])
		}
		refusal.Headline = fmt.Sprintf("Project %q matches %d projects in %q", name, len(dupes), command)
		refusal.Cause = "It could be " + ui.List(dupes, "or") + ". Use the full path."
		example = dupes[0]
	default:
		refusal.Headline = fmt.Sprintf("Unknown project %q for %q", name, command)
		refusal.Cause = "Choose one of this repository's task queues."
	}
	for i, ch := range choices {
		row := padRight(names[i], nameWidth) + "  " + rels[i]
		if ch.Note != "" {
			row = padRight(names[i], nameWidth) + "  " + padRight(rels[i], relWidth) + "  " + ch.Note
		}
		refusal.Choices = append(refusal.Choices, row)
	}
	usage := command + " --project <project> [<options>]"
	if projectExampleTail(command) != "" {
		usage = command + ` --project <project> "<title>" [<options>]`
	}
	refusal.Rows = [][2]string{
		{"Usage:", usage},
		{"Example:", command + " --project " + example + projectExampleTail(command)},
		{"Help:", ui.HelpCommand(command)},
	}
	return refusal
}

// TaskQueues resolves the task-queue path(s) for a command — the repeated --tasks flags if
// any, else COOP_TASKS (cfg.TasksFiles, default .agent/tasks) — into repo-relative paths. A
// relative path is taken relative to the repo root (where the box runs); an absolute one must
// live inside the repo, for coop tasks, coop backlog and coop loop alike: a loop's box sees only
// the project. Only a fork loop takes a queue outside it, through its own --tasks. The repo-relative
// form is what the loop's prompt names and the host joins with the repo to read.
func TaskQueues(cfg *config.Config, repo string, flags []string) ([]string, error) {
	given := flags
	if len(given) == 0 {
		given = cfg.TasksFiles
	}
	if len(given) == 0 {
		// No --tasks and no COOP_TASKS: derive from .agent/project.yaml — a monorepo's subproject
		// queues (so you don't hand-maintain COOP_TASKS), or just .agent/tasks for a single repo.
		derived, err := project.TaskDirs(repo)
		if err != nil {
			return nil, err
		}
		given = derived
	}
	var rels []string
	for _, g := range given {
		rel := g
		if filepath.IsAbs(g) {
			// By folder: a COOP_TASKS written through a link to the project still lies in the
			// folder ResolveRepo named, which never holds a link.
			r, err := box.RepoRelative(repo, g)
			if err != nil {
				return nil, err
			}
			rel = r
		}
		rel = filepath.Clean(rel)
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, queueOutsideRepo(g, len(flags) > 0)
		}
		rels = append(rels, rel)
	}
	return rels, nil
}

// queueOutsideRepo refuses a task queue path that leaves the repository. fromFlag says --tasks
// named it; otherwise COOP_TASKS did, and the person may not remember setting it.
func queueOutsideRepo(path string, fromFlag bool) error {
	headline := fmt.Sprintf("Invalid value %q in COOP_TASKS", path)
	if fromFlag {
		headline = fmt.Sprintf("Invalid value %q for %q", path, "--tasks")
	}
	return &ui.UsageError{
		Headline: headline,
		Cause: "A task queue must be a folder inside this repository, such as .agent/tasks.\n" +
			"Only a fork loop can work a queue outside it.",
		Rows: [][2]string{{"Fork loop:", "coop fork <name> --loop --tasks " + path}},
	}
}

// CmdTasks drives the folder task queue (.agent/tasks): one folder per task, its state the
// parent directory. The subcommands (ls/lint/add/claim/release/block/unblock/done/rm/
// decisions) live in cmd.go; a bare `coop tasks` lists the queue.
func CmdTasks(host Host, cfg *config.Config, args []string) (int, error) {
	flags, rest, err := ExtractTasksFlags("coop tasks", args)
	if err != nil {
		return 2, err
	}
	// A leading flag is the default listing with that flag: `coop tasks --blocked` means
	// `coop tasks ls --blocked`, not a subcommand named "--blocked". --tasks is already pulled out,
	// so anything flag-shaped still at the front is an ls filter (validated as one downstream). See
	// rule bare-flag-routes-to-default-view.
	if len(rest) > 0 && strings.HasPrefix(rest[0], "-") && rest[0] != "-" {
		rest = append([]string{"ls"}, rest...)
	}
	// A mistyped verb is the answer wherever it is typed, before the project check below.
	if len(rest) > 0 && !isTasksSubcommand(rest[0]) {
		return 2, unknownSubcommandErr("tasks", rest[0], TasksVerbs)
	}
	if len(rest) > 0 && rest[0] == "rm" {
		// A mistyped option is refused before the project check below.
		if _, err := parseTaskRemoveArgs(rest[1:]); err != nil {
			return 2, err
		}
	}
	repo, err := box.ResolveRepo(cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	// A fork's tasks live in its project's queues, and a queue in the fork's own checkout is the box's
	// to write, so unblock and resume run in that checkout act on the task in the project.
	if len(rest) > 0 && (rest[0] == "unblock" || rest[0] == "resume") {
		checkout := repo
		if repo, _, err = forkspace.ResolveProjectBinding(checkout); err != nil {
			return -1, fmt.Errorf("cannot tell which project the fork checkout %s belongs to: %w", checkout, err)
		}
	}
	project, err := projectFolder(cfg, repo)
	if err != nil {
		return -1, err
	} else if project == "" {
		return 1, noProject(repo)
	}
	projectName := ""
	if len(rest) > 0 && (rest[0] == "add" || rest[0] == "ls") {
		var args []string
		projectName, args, err = extractProjectFlag(rest[1:], "coop tasks "+rest[0])
		if err != nil {
			return 2, err
		}
		rest = append([]string{rest[0]}, args...)
	}
	explicitQueues := len(flags) > 0 || len(cfg.TasksFiles) > 0
	projectRel := ""
	if projectName != "" {
		ch, err := projectQueue(cfg, repo, flags, "coop tasks "+rest[0], projectName)
		if err != nil {
			return 2, err
		}
		if rest[0] == "add" {
			return tasksAddInQueue(repo, project, ch.Rel, rest[1:])
		}
		projectRel = ch.Rel
	} else if len(rest) > 0 && rest[0] == "add" && !explicitQueues {
		choices, umbrella, err := taskProjectChoices(repo)
		if err != nil {
			return 2, err
		}
		if umbrella {
			// Inside a subproject's folder, the work belongs to it, as `coop context` scopes it.
			if ch, ok := workingSubproject(repo, choices); ok {
				return tasksAddInQueue(repo, project, ch.Rel, rest[1:])
			}
			return 2, taskProjectError("coop tasks add", "", choices)
		}
	}
	rels, err := TaskQueues(cfg, repo, flags)
	if err != nil {
		return 2, err
	}
	if projectRel != "" {
		rels = []string{projectRel}
	}
	// A listing's "See all" command keeps the options that chose its queues.
	scope := ""
	for _, f := range flags {
		scope += " --tasks " + ui.SafeInline(f)
	}
	if projectName != "" {
		scope += " --project " + ui.SafeInline(projectName)
	}
	sub := ""
	if len(rest) > 0 {
		sub = rest[0]
	}
	queues := make([]string, len(rels))
	for i, rel := range rels {
		queues[i] = filepath.Join(repo, rel)
	}
	ReleaseEndedClaims(context.Background(), repo, queues)
	// A fork started with --tasks works a queue the project's task commands do not search, yet its
	// decision.md says to answer with coop tasks unblock <id>, so unblock looks there too. Its host
	// wait names coop tasks resume <id>, so resume does as well.
	if (sub == "unblock" || sub == "resume") && !explicitQueues {
		rels = append(rels, forkQueuesBeyond(repo, rels)...)
	}
	// Aggregate commands may never reach CmdTasksFolder, and id routing performs a lookup first.
	// Reject malformed structured arguments before either path (and before taking a done lock).
	if spec, ok := taskArgSpecs[sub]; ok {
		if err := validateArgs("tasks "+sub, rest[1:], spec); err != nil {
			return 2, err
		}
	}
	if sub == "ls" {
		if _, err := parseListArgs(rest[1:]); err != nil {
			return 2, err
		}
	}
	if sub == "watch" {
		// The live board watches the queue(s) themselves draining, task-centric across however many
		// are configured and including active forks.
		if len(rels) == 0 {
			return 2, noQueueConfigured("coop tasks watch")
		}
		jsonOutput := false
		for _, arg := range rest[1:] {
			switch {
			case arg == "--json" && jsonOutput:
				return 2, ui.RepeatedOption(arg, "coop tasks watch")
			case arg == "--json":
				jsonOutput = true
			case strings.HasPrefix(arg, "-"):
				return 2, unknownOptionErr(arg, "coop tasks watch", []string{"--json"})
			default:
				return 2, ui.UnexpectedArgument(arg, "coop tasks watch", "coop tasks watch [--json]")
			}
		}
		return TasksWatch(host, repo, rels, jsonOutput)
	}
	if sub == "queues" {
		extra := rest[1:]
		listings := []string{"--held", "--waiting"} // one of them at most
		listing := ""
		if len(extra) > 0 && slices.Contains(listings, extra[0]) {
			listing, extra = extra[0], extra[1:]
		}
		if len(extra) > 0 {
			// A second listing is not an unknown option: suggesting it back would explain nothing.
			if strings.HasPrefix(extra[0], "-") && !slices.Contains(listings, extra[0]) {
				return 2, unknownOptionErr(extra[0], "coop tasks queues", listings)
			}
			return 2, ui.UnexpectedArgument(extra[0], "coop tasks queues", "coop tasks queues [--held | --waiting]")
		}
		var roots []string
		for _, rel := range rels {
			roots = append(roots, filepath.Join(repo, rel))
		}
		// Print each configured queue's absolute path, one per line — a stable primitive for scripts
		// and the sweep queue guard, which counts actionable tasks across every queue. --held and
		// --waiting print the task folders the guard must leave alone instead: in-progress ones
		// someone else holds, and todo ones that cannot start yet.
		var err error
		switch listing {
		case "--held":
			roots, err = heldTaskFolders(roots, processAncestry())
		case "--waiting":
			roots, err = waitingTaskFolders(roots)
		}
		if err != nil {
			return 1, err
		}
		for _, root := range roots {
			fmt.Println(root)
		}
		return 0, nil
	}
	if sub == "done" || sub == "reopen" {
		// completeTrustedTask's audit-reopen branch validates against HEAD and consumes authority
		// operations later — this host-driven completion path takes the same ref-authority lock as
		// the work loop's own validate→consume window, so `coop tasks done` can never land mid-loop
		// (and a running loop can never make this refuse by moving HEAD underneath it). A reopen
		// captures its review authority from HEAD, so it takes the same lock.
		// A person's reopen waits a bounded time for it (lockForReopen); a close fails fast.
		if sub == "reopen" {
			release, code, lockErr := lockForReopen(cfg, repo, rels, rest[1:])
			if lockErr != nil {
				return code, lockErr
			}
			defer release()
		} else {
			release, lockErr := LockRefAuthority(cfg, repo)
			if lockErr != nil {
				return -1, fmt.Errorf("acquire ref authority for %s: %w", repo, lockErr)
			}
			defer release()
		}
	}
	if len(rels) > 1 {
		// A monorepo can configure several queues (COOP_TASKS, or repeated --tasks) — the same set
		// `coop loop` drains. The roll-ups span them all (each under a header) and the
		// id-addressed commands find their task in whichever queue holds it; only the commands that
		// CREATE into a queue (add) needs one unambiguous target.
		switch sub {
		case "ls":
			return tasksListAll(repo, rels, rest[1:], scope)
		case "lint":
			return tasksLintAll(repo, rels)
		case "decisions":
			return tasksDecisionsAll(repo, rels, rest[1:])
		case "claim", "release", "lease", "block", "unblock", "park", "done", "reopen", "resume", "edit", "path", "rm":
			return tasksAcrossQueues(repo, rels, sub, rest)
		case "":
			return tasksListAll(repo, rels, nil, scope)
		default:
			return 2, &ui.UsageError{
				Headline: fmt.Sprintf("%q works one queue at a time", "coop tasks "+sub),
				Cause:    fmt.Sprintf("This project has %s.", ui.Count(len(rels), "task queue")),
				Rows: [][2]string{
					{"Usage:", "coop tasks --tasks <path> " + sub},
					{"Help:", ui.HelpCommand("coop tasks")},
				},
			}
		}
	}
	if len(rels) == 0 {
		return 2, noQueueConfigured("coop tasks")
	}
	return tasksInQueue(repo, rels[0], rest, flags, explicitQueues, scope)
}

// tasksInQueue runs a command on the one queue at rel. explicit says the queue was named (--tasks or
// COOP_TASKS) rather than found in the project.
func tasksInQueue(repo, rel string, rest, flags []string, explicit bool, scope string) (int, error) {
	sub := ""
	if len(rest) > 0 {
		sub = rest[0]
	}
	root := filepath.Join(repo, rel)
	exists, err := taskQueueExists(root)
	if err != nil {
		return -1, err
	}
	if !exists {
		// `coop tasks --tasks done` greedily eats `done` as the queue path, leaving no subcommand.
		// If the swallowed value names a subcommand, the user almost certainly meant `coop tasks <sub>`.
		if sub == "" && len(flags) == 1 && isTasksSubcommand(flags[0]) {
			return 2, ui.UnknownValue("queue folder", flags[0], "coop tasks --tasks", "", "coop tasks "+flags[0])
		}
		switch {
		case sub == "add":
			// add makes the queue and sets it up as coop init would (see createTaskFolder): that is
			// how a project starts tasks before coop init, and how a secondary --tasks queue starts.
		case (sub == "" || sub == "ls") && !explicit:
			// The project's own queue before its first task: the empty listing, bare or not.
		case sub != "" && !isTasksSubcommand(sub):
			// A mistyped command is refused as one, whether or not a queue exists yet.
		case sub == "decisions" && !explicit:
			if len(rest) == 1 {
				ui.Note("No questions waiting for your answer.")
				return 0, nil
			}
		default:
			start := `coop tasks add "<title>"`
			if len(flags) > 0 {
				start = "coop tasks --tasks " + rel + ` add "<title>"`
			}
			return 1, ui.CommandFailed("No task queue at "+rel, "", [2]string{"Add the first task:", start})
		}
	}
	if sub == "" || sub == "ls" {
		r, err := parseListArgs(rest[min(1, len(rest)):])
		if err != nil {
			return 2, err
		}
		r.scope = scope
		return listTasks(root, r)
	}
	return CmdTasksFolder(repo, root, rest)
}

func tasksAddInQueue(repo, project, rel string, args []string) (int, error) {
	return tasksFolderAddWithProject(filepath.Join(repo, rel), args, StateTodo, "tasks add", project)
}

// projectFolder is the project task commands work in: the override Coop's own code set, else the Git
// repository holding the working folder, or "" when there is neither. ResolveRepo falls back to the
// working folder, but a queue there holds tasks no project owns, so the task commands refuse it,
// one that exists as well as a new one: `coop tasks add` in ~/Downloads must not start a queue, and
// --tasks must not reach around that. Only a fork loop takes a queue outside its project.
func projectFolder(cfg *config.Config, repo string) (string, error) {
	if cfg.RepoOverride != "" {
		return repo, nil
	}
	if _, found, err := box.FindRepo(); err != nil || !found {
		return "", err
	}
	return repo, nil
}

// noProject refuses a task command in a folder that is no project.
func noProject(dir string) error {
	return ui.CommandFailed("No project here",
		dir+" is not inside a Git repository.\nRun co:op in your project folder, or set one up here.",
		[2]string{"Set up a project here:", "coop init"})
}

// tasksListAll rolls up `coop tasks ls` across several configured queues (a monorepo with a
// per-project .agent/tasks each), printing every queue under its rel-path header. A queue that
// doesn't exist yet is noted, not fatal — the mutating commands still require a single target.
func tasksListAll(repo string, rels []string, args []string, scope string) (int, error) {
	// Validate ls flags here too — the umbrella roll-up doesn't route through CmdTasksFolder, so
	// without this an unknown flag (or a typo like --blockd) would be silently ignored.
	r, err := parseListArgs(args)
	if err != nil {
		return 2, err
	}
	r.scope = scope
	// A task may wait for one in another queue, as the loop and the board read it, so one index
	// spans them all.
	roots := make([]string, len(rels))
	for i, rel := range rels {
		roots[i] = filepath.Join(repo, rel)
	}
	waits := queueIndex{}
	queues := make([][]Item, len(roots))
	for i, root := range roots {
		items, err := r.readQueue(root)
		if err != nil {
			return -1, err
		}
		for _, item := range items {
			waits.add(item)
		}
		queues[i] = items
	}
	p := ui.For(os.Stdout)
	for i, rel := range rels {
		if i > 0 {
			fmt.Println() // one blank line between queues, as between the sections inside one
		}
		fmt.Println(banner(p, rel))
		root := roots[i]
		// Empty/absent queues print a plain gray line (not ui.Info) so the whole roll-up stays one
		// clean stdout block — no "coop:" prefix mid-list, and `coop tasks ls > file` keeps it all.
		exists, err := taskQueueExists(root)
		if err != nil {
			return -1, err
		}
		if !exists {
			fmt.Println(p.Gray("  (no task queue here yet)"))
			continue
		}
		items := queues[i]
		if len(items) == 0 {
			fmt.Println(p.Gray("  (no tasks)"))
			warnQueueRootStrays(root)
			continue
		}
		// The banner already names the queue, so its listing carries no "Tasks" heading of its own.
		if _, err := printTaskTree(root, "", items, waits, r); err != nil {
			return -1, err
		}
		warnQueueRootStrays(root)
	}
	return 0, nil
}

// tasksAcrossQueues routes an id-addressed subcommand (claim/release/block/unblock/done/path/rm) when several
// queues are configured: find which queue holds the id, then run the normal single-queue handler
// against that queue — so `coop tasks done <id>` just works in a monorepo. `rm --all-done` is the
// id-less exception: it clears every queue's done archive.
func tasksAcrossQueues(repo string, rels []string, sub string, rest []string) (int, error) {
	args := rest[1:]
	var removal taskRemoveArgs
	if sub == "rm" {
		var err error
		removal, err = parseTaskRemoveArgs(args)
		if err != nil {
			return 2, err
		}
	}
	if sub == "rm" && removal.allDone {
		total := 0
		counts := make([]int, len(rels))
		for i, rel := range rels {
			n, err := countDone(filepath.Join(repo, rel))
			if err != nil {
				return -1, err
			}
			counts[i], total = n, total+n
		}
		if total == 0 {
			ui.Note("No completed tasks to delete.")
			return 0, nil
		}
		// Each queue's exact archive path and count, then ONE confirmation for the lot.
		ui.Note("Delete %s\n", ui.Count(total, "completed task"))
		for i, rel := range rels {
			ui.Note("  %s — %s", filepath.Join(rel, StateDone), ui.Count(counts[i], "completed task"))
		}
		ui.Note("  Their instructions, progress and saved evidence will be permanently deleted.\n")
		if err := ui.DestroyGate("Delete these tasks", removal.yes); err != nil {
			return ui.DeclineExit(err), cancelledDeletion(err, "coop tasks rm", "No tasks deleted.")
		}
		removed := 0
		for _, rel := range rels {
			n, err := removeAllDone(filepath.Join(repo, rel))
			removed += n
			if err != nil {
				return -1, fmt.Errorf(
					"deleted %s across the configured queues, then stopped: %w — re-run 'coop tasks rm --all-done --yes'",
					ui.Count(removed, "completed task"), err,
				)
			}
		}
		ui.OK("Deleted %s across %s", ui.Count(removed, "completed task"), ui.Count(len(rels), "queue"))
		return 0, nil
	}
	// The id is the first positional token; with none, delegate as-is so the subcommand's own
	// usage error (e.g. "usage: coop tasks claim <id>") is what the user sees.
	id := removal.id
	switch sub {
	case "rm":
	case "claim":
		// claim's flags take values (--as codex), so the first non-flag token is not the id.
		parsed, _, err := parseClaimArgs(args)
		if err != nil {
			return 2, err
		}
		id = parsed
	case "lease":
		parsed, err := parseLeaseArgs(args)
		if err != nil {
			return 2, err
		}
		id = parsed.id
	case "block":
		// block's decision flags take values too, and the whole request is validated HERE — before
		// the queue is even chosen — so a malformed one never moves a task in any queue.
		parsed, err := parseBlockArgs(args)
		if err != nil {
			return 2, err
		}
		id = parsed.id
	case "unblock":
		// --question takes a value and may come before the id.
		parsed, err := parseTaskUnblockArgs(args)
		if err != nil {
			return 2, err
		}
		id = parsed.id
	case "edit":
		// edit's options take values, and an idea in a backlog can be edited too.
		parsed, err := parseEditArgs(args)
		if err != nil {
			return 2, err
		}
		rel, err := editQueueOf(repo, rels, parsed.id)
		if err != nil {
			return lookupExit(err), err
		}
		queues := make([]string, len(rels))
		for i, r := range rels {
			queues[i] = filepath.Join(repo, r)
		}
		return tasksFolderEditAmong(filepath.Join(repo, rel), queues, args)
	default:
		for _, x := range args {
			if !strings.HasPrefix(x, "-") {
				id = x
				break
			}
		}
	}
	if id == "" {
		return CmdTasksFolder(repo, filepath.Join(repo, rels[0]), rest)
	}
	rel, err := queueOfTask(repo, rels, id)
	if err != nil {
		return lookupExit(err), err
	}
	return CmdTasksFolder(repo, filepath.Join(repo, rel), rest)
}

// forkQueuesBeyond is every queue a fork works that rels does not already name, repo-relative like
// rels. The host's fork assignment index says where each fork's tasks live; an index it cannot read
// adds nothing, and the command that then acts on a task checks the task's owner itself. Queues are
// compared as folders, since the index and rels may reach one through different paths.
func forkQueuesBeyond(repo string, rels []string) []string {
	indexes, _ := AllIndexedForkAssignments(repo)
	var known []os.FileInfo
	for _, rel := range rels {
		if info, err := os.Stat(filepath.Join(repo, rel)); err == nil {
			known = append(known, info)
		}
	}
	var extra []string
	for _, index := range indexes {
		info, err := os.Stat(index.CanonicalRoot)
		if err != nil || slices.ContainsFunc(known, func(seen os.FileInfo) bool { return os.SameFile(seen, info) }) {
			continue
		}
		rel, err := filepath.Rel(repo, index.CanonicalRoot)
		if err != nil {
			continue
		}
		known = append(known, info)
		extra = append(extra, rel)
	}
	return extra
}

// queueOfTask finds which configured queue holds the task id — the multi-queue analog of
// FindTask, with the same precedence (an exact id match beats substring matches). It errors when
// the id is absent everywhere, or matches in more than one queue. Explicit or monorepo queues may
// still contain duplicate ids, so acting on an arbitrary one would silently touch the wrong tree.
func queueOfTask(repo string, rels []string, id string) (string, error) {
	if hit, ok := exactTaskAcrossQueues(repo, rels, id); ok {
		return hit.rel, nil
	}
	return queueOfTaskWith(repo, rels, id, "coop tasks", ReadOpenTaskTree)
}

// exactTaskAcrossQueues is FindTask's exact lookup (exactTask) in every queue. It reports a task only
// when exactly one queue holds a folder named id and no lookup failed, so the same ID in two queues,
// and any doubt, still take the whole read and its refusal.
func exactTaskAcrossQueues(repo string, rels []string, id string) (queueTask, bool) {
	var hits []queueTask
	for _, rel := range rels {
		item, ok, err := exactTask(filepath.Join(repo, rel), id)
		if err != nil {
			return queueTask{}, false
		}
		if ok {
			hits = append(hits, queueTask{rel, item})
		}
	}
	if len(hits) != 1 {
		return queueTask{}, false
	}
	return hits[0], true
}

// queueOfTaskWith is queueOfTask parametrized by the per-queue reader, so the lifecycle tree
// (ReadTaskTree) and the backlog drawer (ReadBacklog) share one resolver. read maps a queue root to
// its items; listCommand names the matching listing in missing-item guidance.
func queueOfTaskWith(repo string, rels []string, id, listCommand string, read func(string) ([]Item, error)) (string, error) {
	hit, err := findTaskAcrossQueuesWith(repo, rels, id, listCommand, read)
	return hit.rel, err
}

// FindTaskAcrossQueues uses the same identity resolution as the lifecycle commands,
// retaining the selected Item so readers need not flatten queues or resolve it again.
func FindTaskAcrossQueues(repo string, rels []string, id string) (Item, error) {
	if len(rels) == 1 {
		return FindTask(filepath.Join(repo, rels[0]), id)
	}
	if id == "" {
		return Item{}, taskLookupRefusal("Missing task ID", "coop tasks")
	}
	hit, err := findTaskAcrossQueuesWith(repo, rels, id, "coop tasks", ReadOpenTaskTree)
	if err != nil {
		return Item{}, err
	}
	return ParsedTask(hit.task)
}

type queueTask struct {
	rel  string
	task Item
}

// findTaskAcrossQueuesWith resolves id in every queue at once, by the rank MatchTask uses
// (matchRank): the best match in any queue wins, so a task's exact ID in one queue is never
// ambiguous with a part of an ID in another.
func findTaskAcrossQueuesWith(repo string, rels []string, id, listCommand string, read func(string) ([]Item, error)) (queueTask, error) {
	best := -1
	var pick []queueTask
	for _, rel := range rels {
		items, err := read(filepath.Join(repo, rel))
		if err != nil {
			return queueTask{}, err
		}
		for _, t := range items {
			switch rank := matchRank(t, id); {
			case rank < 0:
			case best < 0 || rank < best:
				best, pick = rank, []queueTask{{rel, t}}
			case rank == best:
				pick = append(pick, queueTask{rel, t})
			}
		}
	}
	switch len(pick) {
	case 1:
		return pick[0], nil
	case 0:
		headline := fmt.Sprintf("No %s matching %q in %s", lookupNoun(listCommand), id, ui.Count(len(rels), "task queue"))
		if listCommand == "coop tasks" {
			roots := make([]string, len(rels))
			for i, rel := range rels {
				roots[i] = filepath.Join(repo, rel)
			}
			if refusal := parkedIdeaRefusal(headline, roots, id); refusal != nil {
				return queueTask{}, refusal
			}
		}
		return queueTask{}, taskLookupRefusal(headline, listCommand)
	}
	// Each match names its queue, since the same ID can sit in two of them. Paths and folder names
	// are escaped: a folder name can come from a box.
	width := 0
	for _, h := range pick {
		width = max(width, len([]rune(ui.SafeInline(h.rel))))
	}
	refusal := &ui.UsageError{
		Headline: fmt.Sprintf("%s match %q across the task queues", ui.Count(len(pick), lookupNoun(listCommand)), id),
		Rows:     [][2]string{{"", "Pick the queue with --tasks <path>."}},
	}
	for _, h := range pick {
		refusal.Choices = append(refusal.Choices, padRight(ui.SafeInline(h.rel), width)+"  "+ui.SafeInline(h.task.ID))
	}
	return queueTask{}, refusal
}

// tasksLintAll rolls `coop tasks lint` up across the configured queues, each under its banner.
// The exit code is the worst of the per-queue runs, so CI still fails on any issue anywhere. A
// waits_on line may name a task in any of them, as the loop resolves it.
func tasksLintAll(repo string, rels []string) (int, error) {
	p := ui.For(os.Stdout)
	var roots []string
	for _, rel := range rels {
		root := filepath.Join(repo, rel)
		exists, err := taskQueueExists(root)
		if err != nil {
			return -1, err
		}
		if exists {
			roots = append(roots, root)
		}
	}
	known, err := taskIDsIn(roots)
	if err != nil {
		return -1, err
	}
	worst := 0
	first := true
	for _, rel := range rels {
		root := filepath.Join(repo, rel)
		if !slices.Contains(roots, root) {
			continue
		}
		if !first {
			fmt.Println() // one blank line between queues, as between the sections inside one
		}
		first = false
		fmt.Println(banner(p, rel))
		code, err := lintTaskQueue(root, known)
		if err != nil {
			return code, err
		}
		if code > worst {
			worst = code
		}
	}
	if first {
		ui.Note("No task queues found across %s", ui.Count(len(rels), "configured path"))
	}
	return worst, nil
}

// tasksDecisionsAll rolls up `coop tasks decisions` across several configured queues, each under
// its header (only queues that exist are shown); -i walks every queue's open decisions in one
// interactive session, each header naming the queue the decision lives in. The forks ready to
// merge belong to the project, not to one queue, so they come once, after every queue.
func tasksDecisionsAll(repo string, rels []string, args []string) (int, error) {
	interactive := false
	for _, a := range args {
		switch a {
		case "-i", "--interactive":
			interactive = true
		default:
			return 2, decisionsArgumentErr(a)
		}
	}
	roots := make([]string, len(rels))
	for i, rel := range rels {
		roots[i] = filepath.Join(repo, rel)
	}
	merges := readyMerges(repo, roots)
	if interactive {
		var refs []decisionRef
		var answered []Item
		for _, rel := range rels {
			root := filepath.Join(repo, rel)
			exists, err := taskQueueExists(root)
			if err != nil {
				return -1, err
			}
			if !exists {
				continue
			}
			items, err := ReadOpenTaskTree(root)
			if err != nil {
				return -1, err
			}
			var open []Item
			for _, t := range items {
				switch {
				case answeredDecision(t):
					answered = append(answered, t)
				case t.State == StateBlocked:
					open = append(open, t)
				}
			}
			refs = append(refs, decisionRefs(root, rel, open)...)
		}
		refs = append(refs, mergeRefs(merges)...)
		// A task the human already answered is not a question to browse, but it is still theirs to
		// finish — so it is named here too, with the one command that finishes it.
		p := ui.For(os.Stdout)
		if len(refs) == 0 {
			ui.Note("No questions waiting for your answer.")
			printAnsweredDecisions(p, answered, false)
			return 0, nil
		}
		if !ui.IsTerminal(os.Stdin) {
			return 2, decisionsNeedTerminalErr()
		}
		code, err := runDecisionBrowser(repo, refs, os.Stdin, os.Stdout)
		printAnsweredDecisions(p, answered, true)
		return code, err
	}
	return tasksDecisionsRollup(repo, rels, merges)
}

// tasksDecisionsRollup is the non-interactive multi-queue decisions listing.
func tasksDecisionsRollup(repo string, rels []string, merges []readyMerge) (int, error) {
	p := ui.For(os.Stdout)
	first := true
	for _, rel := range rels {
		root := filepath.Join(repo, rel)
		exists, err := taskQueueExists(root)
		if err != nil {
			return -1, err
		}
		if !exists {
			continue
		}
		// Only surface a queue that actually has an open decision, so the roll-up never prints a
		// bare "# path" header over nothing (the per-queue "none" note goes to stderr).
		items, err := ReadOpenTaskTree(root)
		if err != nil {
			return -1, err
		}
		if !slices.ContainsFunc(items, func(t Item) bool { return t.State == StateBlocked }) {
			continue
		}
		if !first {
			fmt.Println() // one blank line between queues, as between the sections inside one
		}
		first = false
		fmt.Println(banner(p, rel))
		if _, err := queueDecisions(repo, root, items, false, nil); err != nil {
			return -1, err
		}
	}
	if first {
		ui.Note("No open decisions across %s", ui.Count(len(rels), "configured queue"))
	}
	printReadyMerges(p, merges, !first)
	return 0, nil
}

// noQueueConfigured is the refusal when nothing told Coop WHICH queue to work: no COOP_TASKS, no
// --tasks, and no queue in this project. command is the one the person typed, so its page is the
// one they are sent to.
func noQueueConfigured(command string) error {
	return &ui.UsageError{
		Headline: fmt.Sprintf("No task queue configured for %q", command),
		Cause:    "co:op needs to know which queue to work.",
		Rows: [][2]string{
			{"Usage:", command + " --tasks <path>"},
			{"Help:", ui.HelpCommand(command)},
		},
	}
}

// heldTaskFolders lists the in-progress task folders in roots that someone else holds, for the
// sweep queue guard (`coop tasks queues --held`): a fork's assignment, another live process's
// claim, or a held lease. A claim by a process in own (this command's ancestry, so the agent the
// guard runs for) is not held: that agent finishes or blocks its own task. A person's claim, a claim
// whose process has stopped, and one made on another system (a pid this host cannot check) leave
// the task to the sweep.
func heldTaskFolders(roots []string, own []int) ([]string, error) {
	var held []string
	for _, root := range roots {
		items, err := ReadOpenTaskTree(root)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.State != StateInProgress {
				continue
			}
			record, owned, err := ReadTaskClaim(root, item.ID)
			if err != nil {
				return nil, err
			}
			switch {
			case owned && record.Kind == TaskOwnerFork:
			case owned && record.Kind == TaskOwnerHuman && record.ActorPID != 0 && !claimantElsewhere(record) && ownerProcessLive(record):
				if slices.Contains(own, record.ActorPID) {
					continue
				}
			case observeTaskLease(item, time.Now()).State != leaseUnleased:
			default:
				continue
			}
			held = append(held, item.Dir)
		}
	}
	return held, nil
}

// waitingTaskFolders lists the todo task folders in roots that cannot start yet, for the sweep
// queue guard (`coop tasks queues --waiting`): a task whose waits_on task is not done, or whose
// not_before time is ahead, as the loop reads them (queueIndex.wait). Such a wait ends by itself,
// so a sweep has nothing to finish in the task and no reason to block it. A wait nothing will meet
// is not listed: that task needs a person, so it stays the sweep's to block.
func waitingTaskFolders(roots []string) ([]string, error) {
	todo, index, err := todoTasks(roots)
	if err != nil {
		return nil, err
	}
	var waiting []string
	for _, item := range todo {
		if status, _ := index.wait(item); status == waitPending {
			waiting = append(waiting, item.Dir)
		}
	}
	return waiting, nil
}

// processAncestry is this process's parent chain, nearest first.
func processAncestry() []int {
	var pids []int
	for pid := os.Getppid(); pid > 1 && len(pids) < 64; pid = processidentity.Parent(pid) {
		pids = append(pids, pid)
	}
	return pids
}

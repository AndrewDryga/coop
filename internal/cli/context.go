package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/contextc"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/prose"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// cmdContext compiles the committed docs relevant to a deterministic scope: canonical
// AGENTS.md/CLAUDE.md (always) plus the context.routes whose globs match a touched path. Scope is
// gathered from explicit paths, --changed (git), --task <id> (a task's declared paths), and the
// current subproject — never inferred from a free-form prompt.
//
//	coop context [--changed] [--task <id> [--tasks <path>...]] [--json | --rendered] [<path>...]
func (a *app) cmdContext(args []string) (int, error) {
	// Validate original token boundaries before queue-flag extraction can turn
	// `--task --tasks queue id` into the different, apparently valid `--task id`.
	for i := 0; i < len(args); i++ {
		if v, n, ok, err := ui.FlagValue(args, i, "--task"); ok {
			if err != nil || v == "" || strings.HasPrefix(v, "-") {
				return 2, ui.MissingOptionValue("--task", "coop context", "coop context --task 2026-09-11-fix-login-retries")
			}
			i += n - 1
		}
	}
	queueFlags, args, err := tasks.ExtractTasksFlags("coop context", args)
	if err != nil {
		return 2, err
	}
	for _, path := range queueFlags {
		if path == "" {
			return 2, ui.MissingOptionValue("--tasks", "coop context", "coop context --task login-retries --tasks web/.agent/tasks")
		}
	}
	var changed, asJSON, rendered bool
	var taskID string
	var taskSet bool
	var paths []string
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--changed":
			changed = true
		case arg == "--json":
			asJSON = true
		case arg == "--rendered":
			rendered = true
		case arg == "--task", strings.HasPrefix(arg, "--task="):
			if taskSet {
				return 2, ui.RepeatedOption("--task", "coop context")
			}
			taskSet = true
			if arg == "--task" {
				taskID, i = args[i+1], i+1
			} else {
				taskID = strings.TrimPrefix(arg, "--task=")
			}
		case strings.HasPrefix(arg, "-") && arg != "-":
			return 2, unknownOptionErr(arg, "coop context", []string{"--changed", "--task", "--tasks", "--json", "--rendered"})
		default:
			paths = append(paths, arg)
		}
	}
	if asJSON && rendered {
		return 2, ui.ConflictingOptions("--json", "--rendered", "coop context")
	}
	if len(queueFlags) > 0 && taskID == "" {
		return 2, &ui.UsageError{
			Headline: `Missing --task for "coop context"`,
			Cause:    "--tasks chooses where --task looks for its task.",
			Rows: [][2]string{
				{"Usage:", "coop context --task <id> --tasks <path>"},
				{"Help:", ui.HelpCommand("coop context")},
			},
		}
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	// Config comes from the resolved repo's committed project.yaml — which a fork carries too (it's
	// committed), so a fork gets the parent's routes while its scope (below) comes from its own tree.
	p, err := project.Load(repo)
	if err != nil {
		return -1, err // a broken project.yaml is a command failure (exit 1), as for every command
	}
	scope, err := a.contextScope(repo, p, paths, changed, taskID, queueFlags)
	if err != nil {
		return refusalExit(err), err
	}
	sel, err := contextc.Compile(repo, p.Context.Routes, scope, p.Subprojects)
	if err != nil {
		// A route that names a file nobody wrote is a project-configuration problem, not an empty
		// selection: say which file, and where the route that names it lives.
		ui.Failure("Could not load project instructions", contextFailureCause(err),
			[2]string{"Check:", project.File})
		return 1, ui.Reported(err)
	}
	switch {
	case asJSON:
		return contextJSON(scope, sel)
	case rendered:
		return contextRendered(repo, sel)
	default:
		contextReport(scope, sel)
		return 0, nil
	}
}

// contextScope gathers the deterministic touched-path set, repo-relative and deduped: the current
// subproject (from cwd), any explicit paths, --changed git paths, and a task's declared paths.
func (a *app) contextScope(repo string, p *project.Project, paths []string, changed bool, taskID string, queueFlags []string) ([]string, error) {
	var scope []string
	seen := map[string]bool{}
	add := func(rel string) {
		rel = filepath.ToSlash(rel)
		if rel == "" || rel == "." || seen[rel] {
			return
		}
		seen[rel] = true
		scope = append(scope, rel)
	}
	cwd, _ := os.Getwd()
	// Current subproject: if cwd sits inside a declared subproject, that subproject dir is in scope.
	// Members can nest, so a cwd under terraform/environments/va1/blitz-apps is inside two of them;
	// the NEAREST one is the queue that path belongs to, and only it goes in scope. The shell's cwd
	// may reach the repository through a link that repo never contains, so match it by folder.
	here := "" // the working folder below the repository root, repo-relative
	if rel, err := box.RepoRelative(repo, cwd); err == nil && !strings.HasPrefix(rel, "..") {
		if sub, ok := project.NearestSubproject(p.Subprojects, rel); ok {
			add(sub)
		}
		if rel != "." {
			here = rel
		}
	}
	// Explicit paths are repo-relative (that's what --changed/--task emit too). Absolute paths are
	// rejected, and nothing may escape the repo.
	for _, arg := range paths {
		clean := filepath.Clean(arg)
		if filepath.IsAbs(arg) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return nil, &ui.UsageError{
				Headline: fmt.Sprintf("Invalid path %q for %q", arg, "coop context"),
				Cause:    "Use a path inside the repository, relative to its root.",
				Rows: [][2]string{
					{"Example:", "coop context src/app.ts"},
					{"Help:", ui.HelpCommand("coop context")},
				},
			}
		}
		add(clean)
		warnFolderRelativePath(repo, here, clean)
	}
	// Resolve identity and metadata before optional Git work, but retain the
	// original append order: scope order also determines route explanations.
	var taskPaths []string
	if taskID != "" {
		var err error
		taskPaths, err = a.taskScopePaths(repo, taskID, queueFlags)
		if err != nil {
			return nil, err
		}
	}
	if changed {
		changedPaths, err := gitChangedPaths(repo)
		if err != nil {
			return nil, err
		}
		for _, c := range changedPaths {
			add(c)
		}
	}
	for _, tp := range taskPaths {
		add(tp)
	}
	return scope, nil
}

// warnFolderRelativePath warns when path, read from the repository root as coop context reads every
// path, names nothing there while the same path from the working folder here names something:
// shell completion offers paths from the working folder, so that is likely the file meant.
func warnFolderRelativePath(repo, here, path string) {
	if here == "" {
		return
	}
	if _, err := os.Lstat(filepath.Join(repo, path)); err == nil {
		return
	}
	inFolder := filepath.Join(here, path)
	if _, err := os.Lstat(filepath.Join(repo, inFolder)); err != nil {
		return
	}
	ui.Warning("Paths are relative to the repository root",
		filepath.ToSlash(path)+" is read from the root, not from "+filepath.ToSlash(here)+".",
		"For the file in this folder: coop context "+filepath.ToSlash(inFolder))
}

// gitChangedPaths returns the repo-relative paths git reports as changed (staged, unstaged, or
// untracked). A requested --changed scope must not look empty when Git actually failed.
func gitChangedPaths(repo string) ([]string, error) {
	out, err := gitOutputBytes(repo, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if detail := strings.TrimSpace(string(exitErr.Stderr)); detail != "" {
				return nil, fmt.Errorf("git status: %w: %s", err, detail)
			}
		}
		return nil, fmt.Errorf("git status: %w", err)
	}
	return parseGitStatusPaths(out)
}

func parseGitStatusPaths(out []byte) ([]string, error) {
	if len(out) == 0 {
		return nil, nil
	}
	if out[len(out)-1] != 0 {
		return nil, errors.New("git status returned a malformed non-NUL-terminated record")
	}
	records := bytes.Split(out[:len(out)-1], []byte{0})
	var paths []string
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 || record[2] != ' ' {
			return nil, errors.New("git status returned a malformed porcelain record")
		}
		paths = append(paths, filepath.ToSlash(string(record[3:])))
		if record[0] == 'R' || record[0] == 'C' || record[1] == 'R' || record[1] == 'C' {
			i++ // -z emits the source path as the next bare record; scope keeps the target path.
			if i >= len(records) || len(records[i]) == 0 {
				return nil, errors.New("git status returned a rename without its source path")
			}
		}
	}
	return paths, nil
}

// taskScopePaths reads a task's declared scope: a `paths:` frontmatter list in its task.md — a YAML
// flow list, a block list, or a bare space/comma-separated scalar. A task without one contributes
// nothing, and says so.
func (a *app) taskScopePaths(repo, id string, queueFlags []string) ([]string, error) {
	rels, err := tasks.TaskQueues(a.cfg, repo, queueFlags)
	if err != nil {
		return nil, err
	}
	t, err := tasks.FindTaskAcrossQueues(repo, rels, id)
	if err != nil {
		if asUsage(err) == nil { // a queue that could not be read, not an ID that matched nothing
			return nil, ui.CommandFailed("Cannot read the task queue", safeErrorText(err))
		}
		return nil, err
	}
	metadata, err := tasks.OpenTaskMetadataRoot(t.Dir)
	if err != nil {
		return nil, ui.CommandFailed(fmt.Sprintf("Cannot read task %q", t.ID), safeErrorText(err))
	}
	defer metadata.Close()
	data, err := tasks.ReadTaskMetadataFile(metadata, "task.md")
	if err != nil {
		return nil, ui.CommandFailed(fmt.Sprintf("Cannot read task %q", t.ID), safeErrorText(err))
	}
	declared := tasks.FrontmatterList(string(data), "paths")
	if len(declared) == 0 {
		// Otherwise the answer reads exactly like a run without --task, as if the task were ignored.
		// On stderr, so --json and --rendered output stays only the answer.
		ui.Note("Task %s lists no paths, so it adds no files to the selection.", ui.SafeInline(t.ID))
	}
	return declared, nil
}

// contextReport answers "which instructions apply to this work" — the selected work at the top,
// then each file with the reason it was selected, in the order an agent would read them. With no
// selected work it is a plain answer about the shared instructions, plus the one thing to type next.
func contextReport(scope []string, sel []contextc.Selected) {
	p := ui.For(os.Stdout)
	if len(sel) == 0 {
		if len(scope) == 0 {
			fmt.Println("No shared agent instructions found.")
			fmt.Println()
			fmt.Println("  Select work: coop context <path>")
			return
		}
		fmt.Println("No instruction files found for this selection.")
		return
	}
	switch {
	case len(scope) == 0:
		// Nothing was selected, so there are no routes to explain: the shared files ARE the answer.
		fmt.Println("Shared agent instructions")
		fmt.Println()
		for _, s := range sel {
			fmt.Printf("  %s\n", ui.SafeInline(s.File))
		}
		fmt.Println()
		fmt.Println("  Select work: coop context <path>")
		return
	case len(scope) == 1:
		fmt.Printf("Instructions for %s\n", ui.SafeInline(scope[0]))
	default:
		// Two lists, each under its own heading, so the paths never read as instruction files.
		fmt.Println("Selected work")
		for _, path := range scope {
			fmt.Printf("  %s\n", ui.SafeInline(path))
		}
		fmt.Println()
		fmt.Println("Instructions")
	}
	for _, s := range sel {
		fmt.Println()
		fmt.Printf("  %s\n", ui.SafeInline(s.File))
		fmt.Printf("    %s\n", p.Faint(ui.SafeInline(selectionReason(s.Reason, len(scope) > 1))))
	}
	fmt.Println()
	fmt.Printf("  %s selected\n", ui.Count(len(sel), "file"))
}

// selectionReason turns the machine reason into the sentence a person reads. The machine spelling
// ("canonical", "route <glob> → <path>") is the --json contract and stays exactly as it is, so the
// human wording is derived here rather than by changing what the schema carries.
func selectionReason(reason string, manyPaths bool) string {
	if reason == "canonical" {
		return "Shared agent instructions"
	}
	if sub, ok := strings.CutPrefix(reason, "subproject "); ok {
		return "Instructions for the subproject " + sub
	}
	rest, ok := strings.CutPrefix(reason, "route ")
	if !ok {
		return reason
	}
	glob, path, ok := strings.Cut(rest, " → ")
	if !ok {
		return reason
	}
	if manyPaths {
		return path + " matches " + glob
	}
	return "Matches " + glob
}

// contextFailureCause states the concrete reason under the shared headline, as a sentence.
func contextFailureCause(err error) string {
	cause := strings.TrimPrefix(err.Error(), "context: ")
	return prose.Start(cause) + "."
}

func contextJSON(scope []string, sel []contextc.Selected) (int, error) {
	if scope == nil {
		scope = []string{}
	}
	if sel == nil {
		sel = []contextc.Selected{}
	}
	b, err := json.MarshalIndent(map[string]any{"scope": scope, "files": sel}, "", "  ")
	if err != nil {
		return 1, err
	}
	fmt.Println(string(b))
	return 0, nil
}

// contextRendered prints the compiled context itself: each file's content under a header, in
// selection order — the text an agent would read, canonical instructions first and whole.
func contextRendered(repo string, sel []contextc.Selected) (int, error) {
	for _, s := range sel {
		data, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(s.File)))
		if err != nil {
			return 1, ui.CommandFailed(fmt.Sprintf("Cannot read %q", s.File), safeErrorText(err))
		}
		// The separator is Coop's; everything between separators is the file, preserved whole.
		fmt.Printf("──── %s ────\n%s\n\n", s.File, strings.TrimRight(string(data), "\n"))
	}
	return 0, nil
}

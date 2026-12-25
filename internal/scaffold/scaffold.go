// Package scaffold writes the Coop working set into a repo: AGENTS.md, the
// .agent/ queue and agent fallbacks, optional project adapters, the workflow
// skills, and optionally a per-project .agent/Dockerfile + .agent/compose.yml.
// Every template is embedded in the binary, so one `coop` binary can scaffold
// any repo with no extra files.
package scaffold

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/taskstate"
)

//go:embed all:templates
var templates embed.FS

// ErrNotRegular is the one scaffold refusal that is not an OS error: the path a template would
// occupy, or a file coop edits in place, is already something else — a symlink, a directory — and
// replacing it is the caller's call, not coop's. Exported because the remedy differs: this one is
// not fixed by permissions.
var ErrNotRegular = errors.New("an existing entry is not a regular file")

// Init scaffolds the working set into repo. The toolchain is driven by
// .tool-versions: with no --stack a present .tool-versions auto-scaffolds the asdf
// .agent/Dockerfile; `--stack asdf` forces it. gateLangs are the stacks the commit hooks
// check (from DetectStacks, or the caller's interactive prompt); empty means a neutral gate.
// Routine per-artifact progress is NOT printed: the caller states the outcome once and lists
// the actions it left. Only an exception a person must act on (a hooks path or prepare hook
// coop refused to take over) speaks. Existing files are never clobbered.
func Init(repo, stack string, gateLangs, agentDirs []string, services ...string) ([]Notice, error) {
	return initProject(repo, stack, gateLangs, agentDirs, true, services...)
}

// InitFiles leaves Git configuration alone while a reviewed setup verifies
// the files it has just written. Preserve all normal hook composition notices.
func InitFiles(repo, stack string, gateLangs, agentDirs []string, services ...string) ([]Notice, error) {
	return initProject(repo, stack, gateLangs, agentDirs, false, services...)
}

func initProject(repo, stack string, gateLangs, agentDirs []string, configure bool, services ...string) ([]Notice, error) {
	dockerfile, err := initDockerfile(repo, stack)
	if err != nil {
		return nil, err
	}
	s := &scaffolder{repo: repo}
	// A first init over the project's own AGENTS.md keeps it, so the instructions every agent reads
	// lack Coop's contract unless the person adds it. Checked before anything is written; a re-init
	// over the file init wrote, or the person's edit of it, says nothing.
	agentsInfo, statErr := os.Lstat(filepath.Join(repo, "AGENTS.md"))
	ownInstructions := statErr == nil && !Initialized(repo)
	// A linked AGENTS.md is the project's own too, and is kept like a regular one: the link is
	// never followed, written through or replaced, and ProposeInstructions gives the reason
	// Coop's instructions cannot be added to it.
	linkedInstructions := statErr == nil && agentsInfo.Mode()&os.ModeSymlink != 0
	// A per-agent dir (.claude/.codex/.agents/.grok) is scaffolded only for agents in agentDirs — the ones
	// you actually use. A repo that drops the others stays clean: a box synthesizes a missing agent's
	// skills from the repo's shared source on demand (see box.synthSkillsMounts). agentDirs is the
	// signed-in set (or `coop init --agents …`); empty means .agent/ only.
	has := func(a string) bool { return slices.Contains(agentDirs, a) }
	skillsRoot := skillsSource(repo)
	dirs := []string{
		filepath.Join(repo, ".agent", "kb", "rules"),
		skillsRoot,
		filepath.Join(repo, ".agent", "presets"), // orchestration recipes live here (coop presets init writes one)
	}
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		layout := ag.Scaffold().Fallback
		if has(name) {
			layout = ag.Scaffold().Project
		}
		if layout.Dir != "" {
			dirs = append(dirs, filepath.Join(repo, layout.Dir))
		}
		for _, dir := range layout.Dirs {
			dirs = append(dirs, filepath.Join(repo, dir))
		}
	}
	// The task-queue state dirs come from the shared taskstate package, so `coop init` can never
	// scaffold a name the cli can't read. The numeric prefix sorts `ls .agent/tasks` by lifecycle.
	for _, st := range taskstate.All {
		dirs = append(dirs, filepath.Join(repo, ".agent", "tasks", st))
	}
	if err := mkdirs(repo, dirs...); err != nil {
		return s.notices, err
	}

	type scaffFile struct {
		dest, src string
		perm      os.FileMode
	}
	files := []scaffFile{
		{filepath.Join(repo, "AGENTS.md"), "templates/AGENTS.md", 0o644},
		{filepath.Join(repo, ".agent", "tasks", "README.md"), "templates/agent/tasks/README.md", 0o644},
		// One committed loop config (fully commented → no behavior change until you uncomment a key).
		{filepath.Join(repo, ".agent", "loop.yaml"), "templates/agent/loop.yaml", 0o644},
	}
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		layout := ag.Scaffold().Fallback
		if has(name) {
			layout = ag.Scaffold().Project
		}
		if gate := ag.Scaffold().CommitGate; gate != nil && layout.CommitGatePath != "" {
			// A settings file may turn on a script the project already has.
			// Install and check its target before writing the settings.
			body := GeneratedGate(name, gateLangs)
			if err := s.writeContentIfAbsent(filepath.Join(repo, layout.CommitGatePath), body, 0o755); err != nil {
				return s.notices, err
			}
			if has(name) && len(layout.Files) == 1 && (!configure || !stockGate(repo, layout.CommitGatePath, body)) {
				if _, err := os.Lstat(filepath.Join(repo, layout.Files[0].Path)); errors.Is(err, os.ErrNotExist) {
					s.notices = append(s.notices, Notice{
						Headline:    "co:op kept your " + name + " commit hook",
						Reason:      "Creating " + layout.Files[0].Path + " would enable an existing script.",
						Action:      "Run coop approve to review it first.",
						PendingGate: name,
					})
					continue
				}
			}
		}
		for _, f := range layout.Files {
			files = append(files, scaffFile{filepath.Join(repo, f.Path), f.Template, f.Mode})
		}
	}
	for _, f := range files {
		if linkedInstructions && f.src == "templates/AGENTS.md" {
			continue
		}
		if err := s.writeIfAbsent(f.dest, f.src, f.perm); err != nil {
			return s.notices, err
		}
	}
	if statErr == nil {
		// A file that lacks the sections is said once, on the first init: an addition made in
		// this run, or the file init wrote, says nothing. A section another Coop version added
		// is said on every init until it is updated, since no other run reports it.
		lacks := "It already existed, so it lacks co:op's instructions for agents: the task queue and one commit per task."
		switch p := ProposeInstructions(repo); {
		case p.Replaces != "":
			s.notices = append(s.notices, Notice{
				Headline: "co:op kept your AGENTS.md",
				Reason:   "Its co:op instructions section was added by another co:op version, and this version's text differs.",
				Action:   "To see the changed lines and update the section, run coop init --add-instructions.",
			})
		case !ownInstructions:
		case p.Add:
			s.notices = append(s.notices, Notice{
				Headline: "co:op kept your AGENTS.md",
				Reason:   lacks,
				Action:   "To see them and add them below your own text, run coop init --add-instructions.",
			})
		case p.Reason != "":
			s.notices = append(s.notices, Notice{
				Headline: "co:op kept your AGENTS.md",
				Reason:   lacks + " " + p.Reason,
				Action:   "To see the text to add yourself, run coop init --add-instructions.",
			})
		}
	}

	// One brain, every agent: AGENTS.md is canonical and CLAUDE.md symlinks to it.
	// Workflow skills likewise keep one established source: .agent/skills normally, or an existing
	// real .claude/skills. A real instruction file, skills dir, or valid skills link is never clobbered.
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		if !has(name) || ag.Scaffold().Project.Dir == "" {
			continue
		}
		if instruction := ag.InstructionFile(); instruction != "" && instruction != "AGENTS.md" {
			if err := s.linkIfAbsent("AGENTS.md", filepath.Join(repo, instruction), nil); err != nil {
				return s.notices, err
			}
		}
		if !ag.SkillsCapable() {
			continue
		}
		dir := ag.Scaffold().Project.Dir
		link := filepath.Join(repo, dir, "skills")
		target, err := filepath.Rel(filepath.Dir(link), skillsRoot)
		if err != nil {
			return s.notices, err
		}
		if err := s.linkSkillsIfAbsent(target, link); err != nil {
			return s.notices, err
		}
	}

	// Keep the guide available to the first task without seeding project-owned skills.
	if skillsRoot == filepath.Join(repo, ".agent", "skills") {
		if err := s.copySkills(); err != nil {
			return s.notices, err
		}
	} else if err := s.writeIfAbsent(filepath.Join(repo, setupGuide), setupSkill, 0o644); err != nil {
		return s.notices, err
	}
	// The committed per-project config (serve ports, monorepo members). Never clobbers an existing one.
	subs, err := DetectSubprojects(repo)
	if err != nil {
		return s.notices, err
	}
	if _, err := WriteProject(repo, subs, services...); err != nil {
		return s.notices, err
	}
	if _, err := s.updateGitignore(agentDirs, "", writeAndSync); err != nil {
		return s.notices, err
	}
	// The shared Claude fallback needs the same stack-aware commit gate even when the repo keeps no
	// project .claude/ adapter. A selected Claude adapter also receives its project copy.
	if err := s.installGitHooks(gateLangs, configure); err != nil {
		return s.notices, err
	}

	if dockerfile != "" {
		dest := filepath.Join(repo, filepath.FromSlash(project.DefaultDockerfile))
		created, err := writeNewRepoFile(repo, dest, []byte(dockerfile), 0o644, writeAndSync)
		if err != nil {
			return s.notices, err
		}
		// The image copies one file, so its build context is that file. Without this, every
		// file of the project is a build input and an edited test asks for another build. A
		// Dockerfile a person wrote or changed copies what they chose, and gets no such file.
		// A linked .tool-versions keeps the whole context, which holds the link's target.
		if (created || Stock(repo, project.DefaultDockerfile)) && regularFile(repo, ".tool-versions") {
			if err := s.writeContentIfAbsent(dest+".dockerignore", ToolchainDockerignore, 0o644); err != nil {
				return s.notices, err
			}
		}
	}

	// The result line, the optional Docker-box suggestion, and the next actions are all printed
	// by the caller (cmdInit), which has the full picture (agents, languages, services) and
	// orders them as one block. The notices returned here are the exceptions it could not know
	// about: something coop declined to take over, which only the person can finish.
	return s.notices, nil
}

// Notice is something coop deliberately did NOT do, with what the person has to do instead. It
// travels back to the caller rather than printing here, so one command owns one block of output.
type Notice struct {
	Headline string
	Reason   string
	Action   string
	// PendingGate identifies the adapter whose settings need review.
	PendingGate string
}

// Validate and render before any scaffold or Git hook writes. Re-init follows the
// same prerequisite contract even when a customized Dockerfile already exists.
func initDockerfile(repo, stack string) (string, error) {
	switch stack {
	case "":
		if _, err := os.Stat(filepath.Join(repo, ".tool-versions")); err != nil {
			return "", nil
		}
	case "asdf":
	default:
		// coop init refuses any other --stack as a bad argument before it gets here.
		return "", fmt.Errorf("unknown stack %q", stack)
	}
	toolVersionsPath := filepath.Join(repo, ".tool-versions")
	if _, err := os.Stat(toolVersionsPath); err != nil {
		// Name the exact file coop looked for: "needs a .tool-versions" leaves the reader
		// guessing which directory it was expected in when init ran from a subdirectory.
		return "", fmt.Errorf("%s does not exist", toolVersionsPath)
	}
	tools, err := toolVersions(repo)
	if err != nil {
		return "", err
	}
	return asdfDockerfile(tools)
}

// CheckStack validates a --stack argument and its prerequisites without writing or printing
// anything, so the caller can refuse an unusable value BEFORE it names the project it is about to
// change or asks the user a single first-run question. Init re-checks it on the write path.
func CheckStack(repo, stack string) error {
	_, err := initDockerfile(repo, stack)
	return err
}

// Initialized reports whether repo already carries a coop scaffold. `coop init` uses it to stay
// quiet on a re-run: with the working set already in place there is nothing an interactive prompt
// could change (every write is no-clobber), so asking again is pure friction — and the first-run
// "next steps" are the wrong advice for a repo that's been building for weeks.
func Initialized(repo string) bool {
	for _, rel := range []string{"AGENTS.md", filepath.Join(".agent", "tasks")} {
		if _, err := os.Lstat(filepath.Join(repo, rel)); err != nil {
			return false
		}
	}
	return true
}

type scaffolder struct {
	repo string
	// notices are the exceptions the caller must print: an artifact coop refused to take over.
	notices []Notice
}

// skillsSource keeps an established shared source instead of creating a competing skill tree.
func skillsSource(repo string) string {
	agentSkills := filepath.Join(repo, ".agent", "skills")
	if info, err := os.Stat(agentSkills); err == nil && info.IsDir() {
		return agentSkills
	}
	for _, rel := range agents.EstablishedSkillsSources() {
		path := filepath.Join(repo, rel)
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			return path
		}
	}
	return agentSkills
}

func (s *scaffolder) writeIfAbsent(dest, embedPath string, perm os.FileMode) error {
	data, err := templates.ReadFile(embedPath)
	if err != nil {
		return err
	}
	return s.writeNewFile(dest, data, perm)
}

// writeContentIfAbsent writes generated content to dest (like writeIfAbsent, but from a
// string rather than an embedded template), never clobbering an existing file.
func (s *scaffolder) writeContentIfAbsent(dest, content string, perm os.FileMode) error {
	return s.writeNewFile(dest, []byte(content), perm)
}

// writeNewFile writes data to dest with perm (creating parent dirs), unless dest already
// exists — then it's left untouched, silently. Shared tail of the two IfAbsent wrappers, which
// differ only in their byte source.
func (s *scaffolder) writeNewFile(dest string, data []byte, perm os.FileMode) error {
	_, err := writeNewRepoFile(s.repo, dest, data, perm, writeAndSync)
	return err
}

type scaffoldFileWrite func(*os.File, []byte) error

func writeAndSync(file *os.File, data []byte) error {
	if _, err := file.Write(data); err != nil {
		return err
	}
	if scratchRuns.Load() > 0 {
		return nil
	}
	return file.Sync()
}

// scratchRuns counts the Scratch calls in progress.
var scratchRuns atomic.Int32

// Scratch runs setup in a temporary copy that is deleted afterwards, a preview's mirror, and
// skips flushing each file it writes to the disk. A flush is what keeps a project's new files
// across a power cut, and on a Mac it takes a few milliseconds per file, which is most of the
// time a preview takes. Nothing reads a scratch copy after a crash.
func Scratch(run func() error) error {
	scratchRuns.Add(1)
	defer scratchRuns.Add(-1)
	return run()
}

// writeNewRepoFile is the one create-only boundary for scaffolded repository files. os.Root keeps
// parent traversal inside repo; O_EXCL and O_NOFOLLOW make the final entry no-clobber. Existing
// regular files are the supported re-init no-op, while links and unsupported entries are errors.
// The parent is opened once and the file is created, checked and removed by name through it: a
// box that fails the write and then swaps a parent for a link cannot point the cleanup at a
// same-named file elsewhere, such as one .coopignore hides from it.
func writeNewRepoFile(repo, dest string, data []byte, perm os.FileMode, write scaffoldFileWrite) (bool, error) {
	parent, rel, err := openRepoParent(repo, dest)
	if err != nil {
		return false, err
	}
	defer parent.Close()
	name := filepath.Base(rel)
	file, err := parent.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		if info, statErr := parent.Lstat(name); statErr == nil {
			if info.Mode().IsRegular() {
				return false, nil
			}
			// Shaped like every other create failure so the caller renders one sentence for all
			// of them: the path it could not produce, and why.
			return false, &fs.PathError{Op: "create", Path: dest, Err: ErrNotRegular}
		}
		return false, fmt.Errorf("create scaffold file %s: %w", dest, repoPath(err, rel))
	}
	created, statErr := file.Stat()
	if statErr != nil {
		_ = file.Close()
		_ = parent.Remove(name)
		return false, fmt.Errorf("inspect new scaffold file %s: %w", dest, repoPath(statErr, dest))
	}
	removePartial := func() {
		if current, currentErr := parent.Lstat(name); currentErr == nil && os.SameFile(created, current) {
			_ = parent.Remove(name)
		}
	}
	if err := write(file, data); err != nil {
		_ = file.Close()
		removePartial()
		return false, fmt.Errorf("write scaffold file %s: %w", dest, repoPath(err, dest))
	}
	if err := file.Close(); err != nil {
		removePartial()
		return false, fmt.Errorf("close scaffold file %s: %w", dest, repoPath(err, dest))
	}
	return true, nil
}

// openRepoParent opens the folder that holds path once, inside repo, creating it if it is missing,
// and returns that handle with path relative to repo. A caller that takes every later step on the
// entry by name through the handle stays in one folder even if a box swaps a parent for a link in
// between; walking the path again for a step could reach a same-named entry in another folder.
func openRepoParent(repo, path string) (*os.Root, string, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, "", fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	rel, err := repoRelativePath(repo, path)
	if err != nil {
		return nil, "", err
	}
	dir := filepath.Dir(rel)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return nil, "", fmt.Errorf("create scaffold parent for %s: %w", path, err)
		}
	}
	parent, err := openDir(root, dir)
	if err != nil {
		return nil, "", fmt.Errorf("open scaffold parent for %s: %w", path, err)
	}
	return parent, rel, nil
}

// openDir opens the existing folder dir inside root as "<dir>/.", which makes os.Root open every
// folder on the way with O_DIRECTORY. os.Root opens the last part of a path without it, so opening
// the folder by its own name would block on a FIFO a box swapped in until something wrote to it.
// An error names dir, and the open rather than the system call that made it.
func openDir(root *os.Root, dir string) (*os.Root, error) {
	opened, err := root.OpenRoot(dir + string(filepath.Separator) + ".")
	if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return nil, &fs.PathError{Op: "open", Path: dir, Err: err}
	}
	return opened, nil
}

// repoPath puts the path a person knows on an error from a parent handle. The handle reports a
// bare name when it cannot create a file, and spells the files it opened "<dir>/./<name>".
func repoPath(err error, path string) error {
	if pathErr, ok := err.(*fs.PathError); ok {
		pathErr.Path = path
	}
	return err
}

func repoRelativePath(repo, dest string) (string, error) {
	repoAbs, err := filepath.Abs(repo)
	if err != nil {
		return "", fmt.Errorf("resolve scaffold root %s: %w", repo, err)
	}
	destAbs, err := filepath.Abs(dest)
	if err != nil {
		return "", fmt.Errorf("resolve scaffold path %s: %w", dest, err)
	}
	rel, err := filepath.Rel(repoAbs, destAbs)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("scaffold path %s is not a file inside %s", dest, repo)
	}
	return rel, nil
}

// linkIfAbsent creates a symlink, replacing an existing symlink but never a real
// file (which usually holds content a symlink would silently destroy). An existing link also
// stays when keepLink, if given, accepts it. The link is checked, removed and created by name
// through one parent handle: a box that swaps the parent for a link after the check cannot point
// the removal at a same-named entry elsewhere, such as ~/.claude/skills or one .coopignore hides.
func (s *scaffolder) linkIfAbsent(target, link string, keepLink func() bool) error {
	parent, rel, err := openRepoParent(s.repo, link)
	if err != nil {
		return err
	}
	defer parent.Close()
	name := filepath.Base(rel)
	fi, err := parent.Lstat(name)
	isLink := err == nil && fi.Mode()&os.ModeSymlink != 0
	current := ""
	if isLink {
		current, _ = parent.Readlink(name)
	}
	switch {
	case isLink && (current == target || keepLink != nil && keepLink()):
		// Already the symlink we'd create, or one the caller keeps: a re-run leaves it alone.
	case os.IsNotExist(err), isLink:
		_ = parent.Remove(name)
		if err := parent.Symlink(target, name); err != nil {
			// The handle names the link by its bare name. Shaped like the other create failures,
			// so coop init says which link it could not make.
			var linkErr *os.LinkError
			if errors.As(err, &linkErr) {
				err = linkErr.Err
			}
			return &fs.PathError{Op: "create", Path: link, Err: err}
		}
	}
	return nil
}

// linkSkillsIfAbsent also preserves a symlink to another existing project skills directory.
func (s *scaffolder) linkSkillsIfAbsent(target, link string) error {
	return s.linkIfAbsent(target, link, func() bool {
		// Following the link means walking its path, since the folder it names may be outside the
		// repository. A parent a box swaps meanwhile can only change whether the link stays: the
		// removal and the new link still go through linkIfAbsent's handle.
		resolved, err := os.Stat(link)
		return err == nil && resolved.IsDir()
	})
}

const (
	setupGuide = ".agent/kb/coop-setup.md"
	setupSkill = "templates/skills/coop-setup/SKILL.md"
)

func (s *scaffolder) copySkills() error {
	entries, err := templates.ReadDir("templates/skills")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		dest := filepath.Join(s.repo, ".agent", "skills", name)
		// Stat the SKILL.md, not the directory: an empty leftover folder — a half-removed skill, a
		// `git clean` that took the ignored files but left the dir — would otherwise pass for an
		// existing skill forever while the skill stayed empty and every .../skills symlink pointed
		// at nothing. copyEmbedDir restores only what's missing, so a customized file survives.
		if _, err := os.Stat(filepath.Join(dest, "SKILL.md")); err == nil {
			continue
		}
		if err := s.copyEmbedDir("templates/skills/"+name, dest); err != nil {
			return err
		}
	}
	return nil
}

// installGitHooks generates the tracked git hooks and Claude's commit gate — the project-scoped
// copy when the repo keeps a .claude/ adapter, the .agent/claude/ fallback otherwise. A repo with
// no detected stack gets a neutral gate. A user's custom hooksPath or existing hook is never clobbered.
func (s *scaffolder) installGitHooks(langs []string, configure bool) error {
	if err := s.writeContentIfAbsent(filepath.Join(s.repo, ".githooks", "pre-commit"), preCommitHook(langs), 0o755); err != nil {
		return err
	}
	preparePath := filepath.Join(s.repo, ".githooks", "prepare-commit-msg")
	prepareExists, prepareIsStock := false, false
	if info, err := os.Lstat(preparePath); err == nil {
		prepareExists = true
		prepareIsStock = info.Mode().IsRegular() && isStockPrepareHook(s.repo)
	}
	// An existing prepare hook may deliberately be a project-owned symlink. It is the one scaffold
	// path whose documented composition contract preserves non-regular entries.
	if !prepareExists {
		if err := s.writeContentIfAbsent(preparePath, prepareCommitMsgChainHook, 0o755); err != nil {
			return err
		}
	}
	if GitRoot(s.repo) == "" {
		// Nothing to point core.hooksPath at. coop init stops in a folder outside Git before it
		// writes anything, so only a repository git itself cannot open gets here.
		return nil
	}
	current, set, err := ReadHooksPath(s.repo)
	if err != nil {
		return err
	}
	switch {
	case !set, current == ".githooks":
		if configure && !set {
			if err := SetHooksPath(s.repo, ".githooks"); err != nil {
				return err
			}
		}
		// The two hook exceptions still speak: coop declined to take something over, so only the
		// user can finish the composition. Everything else it did is routine and stays silent.
		if prepareExists && !prepareIsStock {
			s.notices = append(s.notices, Notice{
				Headline: "co:op kept your prepare-commit-msg hook",
				Reason:   ".githooks/prepare-commit-msg already contains a custom hook.",
				Action:   "Chain $HOME/.coop-git-hooks/prepare-commit-msg from it for box attribution.",
			})
		}
	default:
		s.notices = append(s.notices, Notice{
			Headline: "co:op kept your Git hooks",
			Reason:   "core.hooksPath points to " + current + ".",
			Action:   "Add or chain .githooks/pre-commit and .githooks/prepare-commit-msg there.",
		})
	}
	return nil
}

// isStockPrepareHook reports whether repo's .githooks/prepare-commit-msg is Coop's own executable
// chain hook. A box can swap the hook for a FIFO or a link after installGitHooks looked at it, so
// the hook is opened without waiting on a FIFO or following a link, and read no further than the
// stock hook's length. A hook coop cannot read this way is one it keeps.
func isStockPrepareHook(repo string) bool {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return false
	}
	defer root.Close()
	rel := filepath.Join(".githooks", "prepare-commit-msg")
	file, info, err := openRegular(root, rel, rel)
	if err != nil {
		return false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, int64(len(prepareCommitMsgChainHook))+1))
	return err == nil && string(data) == prepareCommitMsgChainHook && info.Mode()&0o100 != 0
}

// GitRoot reports the effective worktree, which core.worktree can redirect.
func GitRoot(repo string) string {
	cmd := exec.Command("git", "-C", repo, "rev-parse", "--show-toplevel")
	cmd.Env = forkspace.SetupGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(out), "\n")
}

// ReadHooksPath distinguishes an absent setting from a Git read failure.
// Preserve spaces in custom paths, including values that consist of spaces.
func ReadHooksPath(repo string) (string, bool, error) {
	cmd := exec.Command("git", "-C", repo, "config", "--null", "--get", "core.hooksPath")
	cmd.Env = forkspace.SetupGitEnv()
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read core.hooksPath: %w", err)
	}
	return strings.TrimSuffix(string(out), "\x00"), true, nil
}

// HooksPath is repo's core.hooksPath as Git reports it, or "" when it is not set. A setup
// preview copies it into its scratch repository, because it decides what setup does.
func HooksPath(repo string) string { v, _, _ := ReadHooksPath(repo); return v }

// SetHooksPath sets core.hooksPath in repo's own config.
func SetHooksPath(repo, value string) error { return gitConfigSet(repo, "core.hooksPath", value) }

// gitConfigSet sets a git config key in repo's local config.
func gitConfigSet(repo, key, value string) error {
	cmd := exec.Command("git", "-C", repo, "config", "--local", key, value)
	cmd.Env = forkspace.SetupGitEnv()
	return cmd.Run()
}

// The stanzas coop maintains in .gitignore, each in load-bearing order — git resolves a path by
// its LAST matching rule, so a line's position is part of its meaning.
//
// **/.agent/* ignores .agent/ state at any depth, so a monorepo member's working state (its
// tasks/backlog) is ignored too. Committed KNOWLEDGE — kb/ (descriptive cards plus the normative
// rules/ inside it), skills/presets and the loop.yaml
// config — is un-ignored at any depth as well, since a large monorepo member may carry its own;
// only project.yaml is TOP-LEVEL (the single subprojects+serve config), so its un-ignore stays
// root-anchored. tasks/ needs the three-step dance because git never descends into an excluded
// directory: re-include the dir, re-exclude its contents, then rescue the one committed doc.
func coopIgnoreStanza() []string {
	lines := []string{
		"# coop working state (commit knowledge, ignore state)",
		"**/.agent/*", "!**/.agent/kb/", "!**/.agent/skills/", "!**/.agent/presets/",
	}
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		lines = append(lines, ag.Scaffold().KnowledgeIgnore...)
	}
	return append(lines,
		"!**/.agent/loop.yaml", "!**/.agent/compose.yml", "!**/.agent/Dockerfile", "!**/.agent/Dockerfile.dockerignore", "!.agent/project.yaml",
		"# the queue is local state, but its layout doc is a BOOT entry point — commit just that",
		"!**/.agent/tasks/", "**/.agent/tasks/*", "!**/.agent/tasks/README.md",
	)
}

// CheckGitignore refuses a .gitignore that coop init could not edit, without writing anything: one
// hidden from the box or behind a .coopignore coop cannot read, a link or another entry that is not
// a regular file. The caller checks first so init stops before it changes the repository, not
// halfway through; the edit checks again.
func CheckGitignore(repo string) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	before, present, err := readProjectFile(root, ".gitignore", ".gitignore")
	if present {
		_ = before.dir.Close()
	}
	return err
}

// queueIgnoreStanza is the lines that keep the task folders of the queue at rel (repo-relative,
// slash-separated) out of Git while its README.md stays committable, or nil when coop's own stanza
// already does that: it covers every .agent/tasks. Another queue, such as q2 or .agent/tasks-b,
// gets lines anchored to its own folder.
func queueIgnoreStanza(rel string) []string {
	if rel == "" || path.Base(rel) == "tasks" && path.Base(path.Dir(rel)) == ".agent" {
		return nil
	}
	if strings.ContainsAny(rel, "\r\n") {
		return nil // no .gitignore line can name it
	}
	// A folder name may hold a character .gitignore reads as a pattern.
	escaped := strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(rel)
	return []string{
		"# the task queue " + rel + ": commit its README.md, keep its tasks local",
		"!/" + escaped + "/", "/" + escaped + "/*", "!/" + escaped + "/README.md",
	}
}

// updateGitignore edits .gitignore through the rooted reader and staged replacement the other
// in-place edits use, and reports whether it changed the file. queue is the repo-relative folder of
// a task queue being set up, or "" for none; it gets its own lines when coop's stanza does not cover
// it (queueIgnoreStanza). A box can write the repository, so .gitignore may be a link it planted to
// a host file such as ~/.zshrc: the read refuses a link or any other non-regular entry, and the edit
// is renamed into place rather than written through whatever the name points to by then.
func (s *scaffolder) updateGitignore(agentDirs []string, queue string, write scaffoldFileWrite) (bool, error) {
	root, err := os.OpenRoot(s.repo)
	if err != nil {
		return false, fmt.Errorf("open scaffold root %s: %w", s.repo, err)
	}
	defer root.Close()
	dest := filepath.Join(s.repo, ".gitignore")
	before, present, err := readProjectFile(root, ".gitignore", ".gitignore")
	if err != nil {
		return false, err
	}
	if present {
		defer before.dir.Close()
	}
	orig := string(before.data) // missing file → empty; we create it below
	var lines []string
	if orig != "" {
		lines = strings.Split(strings.TrimSuffix(orig, "\n"), "\n")
	}

	if !hasIgnoreLine(lines, "**/.agent/*") {
		lines = appendIgnoreStanza(lines, coopIgnoreStanza())
	} else {
		// Splice into an older stanza only what it lacks, each after the line it must follow. The
		// order here is the stanza's own, so an anchor is always in place before the rule that needs it.
		anchor := "**/.agent/*"
		for _, line := range coopIgnoreStanza() {
			if strings.HasPrefix(line, "#") || line == anchor {
				continue
			}
			lines = insertIgnoreLineAfter(lines, line, anchor)
			anchor = line
		}
	}
	for _, name := range agents.Names() {
		ag, _ := agents.Get(name)
		spec := ag.Scaffold()
		stanzas := [][]string{spec.AlwaysIgnore}
		if slices.Contains(agentDirs, name) {
			stanzas = append(stanzas, spec.SelectedIgnore)
		}
		for _, stanza := range stanzas {
			if len(stanza) > 0 && !hasIgnoreLine(lines, stanza[len(stanza)-1]) {
				lines = appendIgnoreStanza(lines, stanza)
			}
		}
	}
	// The queue's rules work only in their order, so a queue missing any of them gets all three.
	missing := func(rule string) bool { return !hasIgnoreLine(lines, rule) }
	if stanza := queueIgnoreStanza(queue); stanza != nil && slices.ContainsFunc(stanza[1:], missing) {
		lines = appendIgnoreStanza(lines, stanza)
	}

	out := strings.Join(lines, "\n") + "\n"
	if out == orig {
		return false, nil // already up to date
	}
	if present {
		return true, replaceProjectFile(before, dest, []byte(out), write)
	}
	created, err := writeNewRepoFile(s.repo, dest, []byte(out), 0o644, write)
	if err == nil && !created { // a file appeared after the read; an exclusive create never overwrites it
		return false, fmt.Errorf("%s already exists", dest)
	}
	return err == nil, err
}

func hasIgnoreLine(lines []string, want string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return strings.TrimSpace(l) == want })
}

func appendIgnoreStanza(lines, stanza []string) []string {
	if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
		lines = append(lines, "")
	}
	return append(lines, stanza...)
}

// insertIgnoreLineAfter puts line directly after anchor — unless line is already present anywhere
// (a re-init is a no-op) or anchor is missing (nothing to anchor an ordered rule to).
func insertIgnoreLineAfter(lines []string, line, anchor string) []string {
	if hasIgnoreLine(lines, line) {
		return lines
	}
	for i, l := range lines {
		if strings.TrimSpace(l) == anchor {
			return slices.Insert(lines, i+1, line)
		}
	}
	return lines
}

func (s *scaffolder) copyEmbedDir(src, dest string) error {
	return fs.WalkDir(templates, src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if d.IsDir() {
			return mkdirs(s.repo, target)
		}
		data, err := templates.ReadFile(p)
		if err != nil {
			return err
		}
		_, err = writeNewRepoFile(s.repo, target, data, 0o644, writeAndSync)
		return err
	})
}

func mkdirs(repo string, paths ...string) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	for _, p := range paths {
		rel, err := repoRelativePath(repo, p)
		if err != nil {
			return err
		}
		if err := root.MkdirAll(rel, 0o755); err != nil {
			return fmt.Errorf("create scaffold directory %s: %w", p, err)
		}
	}
	return nil
}

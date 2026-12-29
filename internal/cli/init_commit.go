package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A fork starts from the project's last commit, and plain init commits nothing. So the first fork of
// a project that was just set up lacks the files setup wrote, writes its own, and its merge
// conflicts with the ones in the checkout. `coop init --plan --json` therefore lists the setup
// files that are not committed, and `coop init --commit` commits exactly those files on the
// person's yes: nothing else that is staged, changed or untracked. No commit hook runs.

// setupCommitMessage is the subject of the commit coop init --commit makes.
const setupCommitMessage = "Set up co:op"

// setupFiles lists every path setup can write in repo, by slash-separated relative path. There
// is no second list to keep in step with setup: the paths are the ones setup writes when it
// runs. It runs twice, in one scratch repository:
//
//   - On a copy of the project without what the folders Coop owns hold, with no agent chosen,
//     for the files the project's own content decides (the box Dockerfile, a member's task
//     queue) and the files an agent gets when it is not chosen.
//   - In an empty folder, with every agent and service, for the files a choice decides and the
//     ones at the top of a project, which the copy already has and setup would not write again.
//
// So the answer does not depend on the choices of this run, and the list a person was shown is
// the list a later command works out. from is the folder the copy is made of: the project, or
// a mirror of it a plan already made, which holds everything setup reads and is far smaller to
// walk. The desktop app asks often, so the cost matters.
func (a *app) setupFiles(repo, from string) ([]string, error) {
	dir, err := forkspace.GitScratchDir(repo)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	at := filepath.Join(dir, filepath.Base(repo))
	if err := os.Mkdir(at, 0o755); err != nil {
		return nil, err
	}
	if err := scaffold.MirrorInputs(from, at); err != nil {
		return nil, err
	}
	// Setup's Git commands must find this folder's own repository, never one above it.
	if err := gitInitFolder(at, "--template=").Run(); err != nil {
		return nil, fmt.Errorf("git could not create a scratch repository")
	}
	langs := scaffold.DetectStacks(repo)
	found := map[string]bool{}
	run := func(at string, c initChoices) error {
		before, err := scaffold.Tree(at)
		if err != nil {
			return err
		}
		if err := scaffold.Scratch(func() error {
			_, err := a.scaffoldProject(at, c)
			return err
		}); err != nil {
			return err
		}
		after, err := scaffold.Tree(at)
		if err != nil {
			return err
		}
		for p, now := range after {
			if was, existed := before[p]; now.Kind != "folder" && (!existed || was != now) {
				found[p] = true
			}
		}
		return nil
	}
	if err := run(at, initChoices{langs: langs}); err != nil {
		return nil, err
	}
	// Inside the scratch repository, and made after the first run has been compared.
	empty := filepath.Join(at, ".coop-empty-project")
	if err := os.Mkdir(empty, 0o755); err != nil {
		return nil, err
	}
	if err := run(empty, initChoices{langs: langs, agentDirs: agents.Scaffoldable(), services: slices.Clone(scaffold.ComposeServices)}); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(found))
	for p := range found {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// uncommittedSetup is the setup files of a project that its last commit does not hold as they
// are now.
type uncommittedSetup struct {
	paths  []string
	digest string
	// reads holds what each path held when the digest was worked out, in the order of paths. The
	// commit stores these bytes, never the path as it is by then.
	reads []pathRead
}

// pathRead is one path in a project as one read of it found it: a regular file's bytes, or a
// link's target, and the mode the commit records.
type pathRead struct {
	path string
	mode string // 100644, 100755 or 120000
	text []byte
}

// uncommittedSetupFiles lists the setup files that exist in repo and are untracked or differ
// from the last commit. It reads only: git status runs under the trusted view, which turns
// optional locks off, so the index is not refreshed. A path Git ignores is never listed. A folder
// that is not a repository, and a project setup has not written to, have none.
func (a *app) uncommittedSetupFiles(repo string) (uncommittedSetup, error) {
	if !setupFilesApply(repo) {
		return uncommittedSetup{}, nil
	}
	files, err := a.setupFiles(repo, repo)
	if err != nil {
		return uncommittedSetup{}, err
	}
	return uncommittedAmong(repo, files)
}

// setupFilesApply is whether repo can have setup files that are not committed: it is the top
// folder of a repository, and setup has written to it. A project Coop finds itself is always the
// top folder. One named by a caller can be a folder inside a repository, where Git names every
// path from the top: none is listed there, and coop init --commit refuses.
func setupFilesApply(repo string) bool {
	return repositoryTop(repo) && scaffold.Initialized(repo)
}

// repositoryTop is whether repo is the top folder of a Git repository.
func repositoryTop(repo string) bool {
	top, inGit, err := forkspace.RepositoryRoot(repo)
	return err == nil && inGit && filepath.Clean(top) == filepath.Clean(repo)
}

// uncommittedAmong is uncommittedSetupFiles for a list of setup files already worked out.
func uncommittedAmong(repo string, files []string) (uncommittedSetup, error) {
	var out uncommittedSetup
	if !repositoryTop(repo) {
		return out, nil
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return out, err
	}
	defer root.Close()
	// Only a file or a link that is there: a folder at a setup file's path would stand for
	// everything in it, and Coop wrote none of that.
	args := []string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--"}
	if len(files) > 0 && setupPinnedTools(repo) {
		files = append(slices.Clone(files), toolVersionsFile)
	}
	listed := 0
	for _, p := range files {
		if info, err := root.Lstat(filepath.FromSlash(p)); err == nil && (info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
			args = append(args, ":(literal)"+p)
			listed++
		}
	}
	if listed == 0 {
		return out, nil
	}
	status, err := forkspace.GitOutput(repo, args...)
	if err != nil {
		return out, err
	}
	for _, entry := range strings.Split(status, "\x00") {
		if len(entry) < 4 {
			continue
		}
		p := entry[3:]
		if !slices.Contains(out.paths, p) {
			out.paths = append(out.paths, p)
		}
	}
	sort.Strings(out.paths)
	if len(out.paths) == 0 {
		return out, nil
	}
	// The digest names these paths with what each holds now, so a commit made for a digest is a
	// commit of what the person was shown.
	out.reads, err = readPaths(root, out.paths)
	if err != nil {
		return uncommittedSetup{}, err
	}
	out.digest = readsDigest(out.reads)
	return out, nil
}

// setupFileLimit is the largest setup file Coop reads. Setup writes none near it.
const setupFileLimit = 1 << 20

// readPaths reads each of paths in root once: a link's target, or a regular file's bytes and
// whether it is executable. Anything else is refused.
func readPaths(root *os.Root, paths []string) ([]pathRead, error) {
	reads := make([]pathRead, 0, len(paths))
	for _, p := range paths {
		rel := filepath.FromSlash(p)
		info, err := root.Lstat(rel)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := root.Readlink(rel)
			if err != nil {
				return nil, err
			}
			reads = append(reads, pathRead{path: p, mode: "120000", text: []byte(target)})
			continue
		}
		file, info, err := openRegular(root, rel)
		if err != nil {
			return nil, fmt.Errorf("%s %w", p, err)
		}
		// Read in every plan, so a file of any size a box made never fills memory.
		text, err := io.ReadAll(io.LimitReader(file, setupFileLimit+1))
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		if len(text) > setupFileLimit {
			return nil, fmt.Errorf("%s is larger than 1 MiB", p)
		}
		mode := gitFileMode(info.Mode())
		reads = append(reads, pathRead{path: p, mode: mode, text: text})
	}
	return reads, nil
}

var (
	errLinkedFile = errors.New("is a link, and co:op commits only a regular file")
	errIrregular  = errors.New("is not a regular file")
)

// openRegular opens the regular file rel in root, refusing anything else. It is checked before the
// open, so a device or a FIFO is never opened, and after it on what was opened: the open refuses a
// link and does not wait on a FIFO that took the file's place in between.
func openRegular(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	switch info, err := root.Lstat(rel); {
	case err != nil:
		return nil, nil, err
	case info.Mode()&os.ModeSymlink != 0:
		return nil, nil, errLinkedFile
	case !info.Mode().IsRegular():
		return nil, nil, errIrregular
	}
	opened, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, nil, errLinkedFile
	} else if err != nil {
		return nil, nil, err
	}
	info, err := opened.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errIrregular
	}
	if err != nil {
		_ = opened.Close()
		return nil, nil, err
	}
	return opened, info, nil
}

// readsDigest names each read path with what it held: a link's target, or whether a file is
// executable and the sum of its bytes.
func readsDigest(reads []pathRead) string {
	sum := sha256.New()
	for _, r := range reads {
		if r.mode == "120000" {
			fmt.Fprintf(sum, "link\x00%s\x00%s\x00", r.path, r.text)
			continue
		}
		fmt.Fprintf(sum, "file\x00%s\x00%t\x00%x\x00", r.path, r.mode == "100755", sha256.Sum256(r.text))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// toolVersionsRead is the project's .tool-versions as committed from text: always a plain file,
// since the preview shows no mode.
func toolVersionsRead(text []byte) pathRead {
	return pathRead{path: toolVersionsFile, mode: "100644", text: text}
}

const toolVersionsFile = ".tool-versions"

// setupPinnedTools is whether the project's .tool-versions is a setup file for now: setup's
// --pin-tools added its last lines, and the last commit does not hold them. The file is the
// project's own, so it is listed only then, and an edit a person made never is. The answer is read
// from the file and the last commit, so the plan and a later --commit agree.
func setupPinnedTools(repo string) bool {
	if !fileExists(filepath.Join(repo, toolVersionsFile)) {
		return false
	}
	var committed []byte
	tracked := false
	if head := forkspace.GitOut(repo, "rev-parse", "--quiet", "--verify", "HEAD^{commit}"); head != "" {
		// "<mode> <type> <object> <size>\t<path>", or nothing when the commit has no such file.
		entry, err := forkspace.GitOutput(repo, "ls-tree", "-z", "--long", head, "--", toolVersionsFile)
		if err != nil {
			return false
		}
		if meta, _, found := strings.Cut(entry, "\t"); found {
			f := strings.Fields(meta)
			// A link, a submodule, or a file larger than setup reads is not one setup added to.
			if len(f) != 4 || f[1] != "blob" || f[0] == "120000" {
				return false
			}
			if size, err := strconv.Atoi(f[3]); err != nil || size > 1<<20 {
				return false
			}
			text, err := forkspace.GitOutput(repo, "cat-file", "blob", f[2])
			if err != nil {
				return false
			}
			committed, tracked = []byte(text), true
		}
	}
	return scaffold.SetupPinnedTools(repo, scaffold.DetectStacks(repo), committed, tracked)
}

// toolVersionsNeverCommitted is the notice for a project whose box Dockerfile copies
// .tool-versions while the last commit has no such file. A fork starts from that commit, so its
// box cannot be built. The file is the person's own and setup did not write it, so
// coop init --commit leaves it out, and the notice carries the command that commits that one
// path and nothing else that is staged. It is nil when the folder is not the top of a
// repository, the file is missing, or the last commit has it.
func toolVersionsNeverCommitted(repo string) *initNoticeJSON {
	if !repositoryTop(repo) {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(repo, toolVersionsFile)); err != nil {
		return nil
	}
	if head := forkspace.GitOut(repo, "rev-parse", "--quiet", "--verify", "HEAD^{commit}"); head != "" {
		entry, err := forkspace.GitOutput(repo, "ls-tree", "-z", head, "--", toolVersionsFile)
		if err != nil || entry != "" {
			return nil
		}
	}
	status, err := forkspace.GitOutput(repo, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--no-renames", "--", ":(literal)"+toolVersionsFile)
	if err != nil {
		return nil
	}
	// Git adds a path the project ignores only when forced.
	add := "git add "
	if strings.HasPrefix(status, "!! ") {
		add += "-f "
	}
	return &initNoticeJSON{
		Headline: "A fork's box cannot be built until .tool-versions is committed",
		Reason:   "The box Dockerfile copies .tool-versions, and a fork starts from the last commit, which does not have the file.",
		Action:   "Commit it: " + add + toolVersionsFile + " && git commit -m \"Add .tool-versions\" -- " + toolVersionsFile,
	}
}

// toolVersionsCommitMessage is the subject of the commit coop init --commit --tool-versions makes.
const toolVersionsCommitMessage = "Add .tool-versions"

// initToolVersionsJSON is git.tool_versions in coop init --plan --json: the .tool-versions the
// notice above names, as coop init --commit <digest> --tool-versions --json commits it. It is
// present only with that notice, and only for a file that command commits.
type initToolVersionsJSON struct {
	Path string `json:"path"`
	// Text is the file's whole content, which is what the commit holds.
	Text   string `json:"text"`
	Digest string `json:"digest"`
}

// The largest .tool-versions Coop commits: small enough that every line of it is shown before the
// commit.
const (
	toolVersionsLimit     = 64 << 10
	toolVersionsLineLimit = 500
)

// toolVersionsHiddenRune is a character the preview of .tool-versions could not show as it is: a
// control character other than a tab or a line end (a carriage return included), a bidirectional
// control or a zero-width one.
func toolVersionsHiddenRune(r rune) bool {
	switch {
	case r == '\t' || r == '\n':
		return false
	case unicode.IsControl(r):
		return true
	case r >= 0x200B && r <= 0x200F, r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0xFEFF:
		return true
	}
	return false
}

// toolVersionsCommit is the project's .tool-versions as coop init --commit --tool-versions commits
// it: that one path with the digest of the bytes read, and those bytes. The text shown, the digest
// and the commit all come from them, so none of them can describe another version. The error says
// why the file is not one to commit: the folder is not the top of a repository, the file is
// missing, is a link or not a regular file, is larger than 64 KiB or 500 lines, is not text or has
// a character the preview cannot show, or the last commit already has it.
func toolVersionsCommit(repo string) (uncommittedSetup, error) {
	var out uncommittedSetup
	if !repositoryTop(repo) {
		return out, errors.New("this folder is not the top folder of a Git repository")
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return out, err
	}
	defer root.Close()
	opened, _, err := openRegular(root, toolVersionsFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return out, errors.New("this folder has no .tool-versions")
	case errors.Is(err, errLinkedFile), errors.Is(err, errIrregular):
		return out, fmt.Errorf("%s %w", toolVersionsFile, err)
	case err != nil:
		return out, err
	}
	defer opened.Close()
	text, err := io.ReadAll(io.LimitReader(opened, toolVersionsLimit+1))
	switch {
	case err != nil:
		return out, err
	case len(text) > toolVersionsLimit:
		return out, errors.New(".tool-versions is larger than 64 KiB")
	case bytes.Count(bytes.TrimSuffix(text, []byte("\n")), []byte("\n")) >= toolVersionsLineLimit:
		return out, fmt.Errorf(".tool-versions has more than %d lines", toolVersionsLineLimit)
	case !utf8.Valid(text):
		return out, errors.New(".tool-versions is not UTF-8 text")
	}
	for n, line := range strings.Split(string(text), "\n") {
		if strings.ContainsFunc(line, toolVersionsHiddenRune) {
			return out, fmt.Errorf(".tool-versions has a control or invisible character on line %d, and co:op commits only plain text", n+1)
		}
	}
	if head := forkspace.GitOut(repo, "rev-parse", "--quiet", "--verify", "HEAD^{commit}"); head != "" {
		entry, err := forkspace.GitOutput(repo, "ls-tree", "-z", head, "--", toolVersionsFile)
		if err != nil {
			return out, err
		}
		if entry != "" {
			return out, errors.New("the last commit already has .tool-versions")
		}
	}
	out.paths, out.reads = []string{toolVersionsFile}, []pathRead{toolVersionsRead(text)}
	out.digest = readsDigest(out.reads)
	return out, nil
}

// toolVersionsToCommit is git.tool_versions for a plan that carries the notice, or nil.
func toolVersionsToCommit(repo string) *initToolVersionsJSON {
	setup, err := toolVersionsCommit(repo)
	if err != nil {
		return nil
	}
	return setup.toolVersionsJSON()
}

// toolVersionsJSON is git.tool_versions for the setup toolVersionsCommit returned.
func (s uncommittedSetup) toolVersionsJSON() *initToolVersionsJSON {
	return &initToolVersionsJSON{Path: toolVersionsFile, Text: string(s.reads[0].text), Digest: s.digest}
}

// initCommitJSON is coop init --commit --json.
type initCommitJSON struct {
	Version   int  `json:"version"`
	Committed bool `json:"committed"`
	// Commit is the new commit's full ID, and Paths are the files in it.
	Commit string   `json:"commit,omitempty"`
	Paths  []string `json:"paths"`
	// HooksRun is always false: Coop makes the commit without running the repository's commit
	// hooks, so the project's own checks did not see it.
	HooksRun bool `json:"hooks_run"`
	// Stale is true when the files changed since the digest was made. Nothing was committed, and
	// Uncommitted and UncommittedDigest are the setup files as they are now, or with
	// --tool-versions ToolVersions is .tool-versions as it is now.
	Stale             bool                  `json:"stale"`
	Uncommitted       []string              `json:"uncommitted"`
	UncommittedDigest string                `json:"uncommitted_digest"`
	ToolVersions      *initToolVersionsJSON `json:"tool_versions,omitempty"`
}

const (
	setupCommitFailed        = "Could not commit the setup files"
	toolVersionsCommitFailed = "Could not commit .tool-versions"
)

// initCommit is coop init --commit: one commit of the setup files that are not committed, and of
// nothing else, or with toolVersions of the project's own .tool-versions alone. digest is what the
// caller was shown; without one a person at a terminal is shown the list or the file and asked.
func (a *app) initCommit(repo string, p initPreview) (int, error) {
	digest, asJSON, toolVersions := p.commitDigest, p.json, p.toolVersions
	failed, message := setupCommitFailed, setupCommitMessage
	if toolVersions {
		failed, message = toolVersionsCommitFailed, toolVersionsCommitMessage
	}
	if _, inGit, err := forkspace.RepositoryRoot(repo); err != nil {
		return 1, initFailed(failed, sentence(firstLine(err)), "No files were changed.")
	} else if !inGit {
		return 1, initFailed(failed, "This folder is not a Git repository.", "No files were changed.")
	}
	if !repositoryTop(repo) {
		return 1, initFailed(failed, "This folder is inside a Git repository, and is not its top folder.", "No files were changed.")
	}
	if err := forkspace.CheckGitPublication(repo); err != nil {
		return 1, initFailed(failed, sentence(ui.SafeInline(firstLine(err))),
			"Check git status and finish any pending Git operation, then run coop init --commit again.", "No files were changed.")
	}
	if digest != "" {
		p.request = p.publicationKey(initChoices{})
		recovered, err := a.recoverSetup(repo, p.request)
		if err != nil {
			return 1, initFailed("Could not finish the previous setup commit", sentence(ui.SafeInline(firstLine(err))), "Check git --no-optional-locks status and git diff --cached before committing again.")
		}
		if recovered != nil {
			return p.reportSetupCommit(recovered.Tip, recovered.Paths, message)
		}
	}
	checkout := currentSetupBase(repo)
	var setup uncommittedSetup
	var err error
	if toolVersions {
		if setup, err = toolVersionsCommit(repo); err != nil {
			return 1, initFailed(failed, sentence(ui.SafeInline(firstLine(err))), "No files were changed.")
		}
	} else {
		if setup, err = a.uncommittedSetupFiles(repo); err != nil {
			return 1, initFailed(failed, sentence(ui.SafeInline(firstLine(err))), "No files were changed.")
		}
		if len(setup.paths) == 0 {
			return 1, initFailed("No setup files to commit", "The last commit holds every setup file as it is now.", "No files were changed.")
		}
	}
	switch {
	case digest != "" && digest != setup.digest:
		if asJSON {
			out := initCommitJSON{Version: 1, Paths: []string{}, Stale: true, Uncommitted: setup.paths, UncommittedDigest: setup.digest}
			if toolVersions {
				out.Uncommitted, out.UncommittedDigest = []string{}, ""
				out.ToolVersions = setup.toolVersionsJSON()
			}
			if err := printInitJSON(out); err != nil {
				return 1, err
			}
			return 1, nil
		}
		if toolVersions {
			return 1, initFailed(failed, ".tool-versions changed since it was shown.", "Show it again: coop init --plan --json", "No files were changed.")
		}
		return 1, initFailed(failed, "The setup files changed since they were shown.", "Show them again: coop init --plan --json", "No files were changed.")
	case digest == "":
		ask, atTerminal := askTerminal()
		if !atTerminal {
			rows := [][2]string{{"List them:", "coop init --plan --json"}, {"Commit them:", "coop init --commit <digest>"}}
			if toolVersions {
				rows = [][2]string{{"Show it:", "coop init --plan --json"}, {"Commit it:", "coop init --commit <digest> --tool-versions"}}
			}
			return 2, &ui.UsageError{Headline: "Committing " + commitWhat(toolVersions) + " requires a terminal", Rows: append(rows, [2]string{"Help:", ui.HelpCommand("coop init")})}
		}
		question := fmt.Sprintf("\nCommit %s as “%s”? [y/N]: ", theseFiles(len(setup.paths)), message)
		if toolVersions {
			ui.Note("%s", ui.Bold(toolVersionsFile+" to commit"))
			for _, line := range strings.Split(strings.TrimSuffix(string(setup.reads[0].text), "\n"), "\n") {
				// The file is the project's, and a box can write it, so each line is shown escaped.
				ui.Note("  %s", ui.SafeInline(line))
			}
			question = fmt.Sprintf("\nCommit %s as “%s”? [y/N]: ", toolVersionsFile, message)
		} else {
			ui.Note("%s", ui.Bold("Setup files to commit"))
			for _, p := range setup.paths {
				// A box can name a member's folder, so a path is shown escaped.
				ui.Note("  %s", ui.SafeInline(p))
			}
		}
		answer, ok := askOneOK(ask, question)
		if !ok || !ui.ConfirmationResponse(answer, false) {
			ui.Note("")
			ui.Note("No commit was made.")
			return 0, nil
		}
	}
	if digest == "" {
		p.fresh = true
		p.commitDigest = setup.digest
		p.request = p.publicationKey(initChoices{})
	}
	id, err := a.commitPaths(repo, p, &setup, message, checkout)
	if err != nil {
		var refused *ui.UsageError
		if errors.As(err, &refused) {
			return 1, err
		}
		kept := "The setup files are as they were."
		if toolVersions {
			kept = ".tool-versions is as it was."
		}
		return 1, initFailed(failed, sentence(ui.SafeInline(firstLine(err))), "No commit was made.", kept)
	}
	if digest == "" {
		ui.Note("")
	}
	return p.reportSetupCommit(id, setup.paths, message)
}

func (p initPreview) reportSetupCommit(id string, paths []string, message string) (int, error) {
	if p.json {
		out := initCommitJSON{Version: 1, Committed: true, Commit: id, Paths: paths, Uncommitted: []string{}}
		return 0, printInitJSON(out)
	}
	if p.toolVersions {
		ui.OK(toolVersionsFile + " committed")
	} else {
		ui.OK("Setup files committed")
	}
	ui.Note("  Commit: %s %s", shortCommitID(id), message)
	ui.Note("  Files:  %d", len(paths))
	// The project's commit checks are hooks, and this commit ran none.
	ui.Note("  Hooks:  not run")
	return 0, nil
}

func commitWhat(toolVersions bool) string {
	if toolVersions {
		return toolVersionsFile
	}
	return "the setup files"
}

type setupBase struct{ branch, head, identity string }

func (b setupBase) current(repo string) bool {
	return b.identity != "" && *currentSetupBase(repo) == b && forkspace.CheckGitPublication(repo) == nil
}

var errSetupCheckoutChanged = errors.New("the Git checkout changed during setup. Review the files before committing")

func currentSetupBase(repo string) *setupBase {
	identity, _ := forkspace.PublicationCheckout(context.Background(), repo)
	return &setupBase{
		identity: identity,
		branch:   forkspace.GitOut(repo, "symbolic-ref", "-q", "HEAD"),
		head:     forkspace.GitOut(repo, "rev-parse", "--quiet", "--verify", "HEAD^{commit}"),
	}
}

// commitApplied excludes any path carrying earlier work, even a setup file.
// Compare the original bytes with Git, and commit only the exact reviewed result.
func (a *app) commitApplied(repo string, p initPreview, plan *initPlanJSON, before map[string]scaffold.TreeEntry, base *setupBase) (string, error) {
	if !repositoryTop(repo) || plan.Fork != nil || forkspace.CheckGitPublication(repo) != nil {
		return "", errors.New("finish any Git operation and commit from the project root")
	}
	changes := map[string]initChangeJSON{}
	var paths []string
	for _, c := range plan.Changes {
		if c.Kind == "link" || c.After != nil {
			paths = append(paths, c.Path)
			changes[c.Path] = c
		}
	}
	pending, err := uncommittedAmong(repo, paths)
	if err != nil || len(pending.paths) == 0 {
		return "", err
	}
	// Never use a live index as the baseline. It can change under us.
	var specs []string
	for _, path := range pending.paths {
		specs = append(specs, ":(literal)"+path)
	}
	entries := map[string]string{}
	if base.head != "" {
		tree, err := forkspace.GitOutput(repo, append([]string{"ls-tree", "-z", base.head, "--"}, specs...)...)
		if err != nil {
			return "", err
		}
		for entry := range strings.SplitSeq(tree, "\x00") {
			if meta, p, ok := strings.Cut(entry, "\t"); ok {
				entries[p] = meta
			}
		}
	}
	staged, err := forkspace.GitOutput(repo, append([]string{"diff", "--cached", "--no-renames", "--name-only", "-z", "--"}, specs...)...)
	if err != nil {
		return "", err
	}
	blobs, err := forkspace.GitBlobs(context.Background(), repo)
	if err != nil {
		return "", err
	}
	defer blobs.Close()
	var selected uncommittedSetup
	for _, read := range pending.reads {
		c, planned := changes[read.path]
		if !planned || strings.Contains("\x00"+staged, "\x00"+read.path+"\x00") {
			continue
		}
		old, exists := before[read.path]
		meta, tracked := entries[read.path]
		if exists != tracked || exists != (c.Action == "change") {
			continue
		}
		if exists {
			fields := strings.Fields(meta)
			if len(fields) != 3 || fields[1] != "blob" || old.Kind != "file" || !old.HasTxt ||
				old.Sum != c.BeforeSum || fields[0] != gitFileMode(old.Mode) {
				continue
			}
			previous, err := blobs.Read(fields[2], setupFileLimit)
			if err != nil {
				return "", err
			}
			if string(previous) != old.Text {
				continue
			}
		}
		if c.Kind == "link" {
			if read.mode != "120000" || string(read.text) != c.Target {
				continue
			}
		} else if read.mode != gitFileModeFromPlan(c.Mode) || string(read.text) != *c.After {
			continue
		}
		selected.paths = append(selected.paths, read.path)
		selected.reads = append(selected.reads, read)
	}
	if len(selected.paths) == 0 {
		return "", nil
	}
	selected.digest = readsDigest(selected.reads)
	return a.commitPaths(repo, p, &selected, setupCommitMessage, base)
}

func gitFileModeFromPlan(mode string) string {
	perm, err := strconv.ParseUint(mode, 8, 32)
	if err != nil {
		return ""
	}
	return gitFileMode(os.FileMode(perm))
}

func gitFileMode(mode os.FileMode) string {
	if mode&0o100 != 0 {
		return "100755"
	}
	return "100644"
}

// beforeSetupStore is nil except in a test, which changes a path between the read and the store.
var beforeSetupStore func()

// commitPaths makes the commit of setup's paths with message and returns its ID. Host Git never
// runs code from the repository, and a hook is that: .githooks is in a folder a box can write, and
// setup itself points core.hooksPath at it. So this is not `git commit`. It is Git's plumbing under
// the trusted view, which finds no hook, driver or setting of the repository's:
//
//  1. The tree is built in an index file of Coop's own, from the last commit's tree with the
//     paths added. Check the delta against a snapshot of staging before signing.
//  2. commit-tree writes the commit, with the host signer only when requested.
//  3. update-ref moves the branch only if it is still where step 1 read it.
//  4. The person's index gets the entries of the paths as committed, so status shows them as
//     committed and still shows everything else that was staged.
//
// Git never reads the paths. Step 1 stores the bytes that were read for the digest, with no filter
// of .gitattributes, and refuses before step 2 when the stored blobs are not what the digest names.
// If the person staged another version of a changed path, refuse the commit. Step 4 checks
// again under Git’s index lock and leaves even intervening edits intact.
func (a *app) commitPaths(repo string, p initPreview, setup *uncommittedSetup, message string, checkout *setupBase) (string, error) {
	toolVersions := p.toolVersions
	ctx := context.Background()
	failed := setupCommitFailed
	if toolVersions {
		failed = toolVersionsCommitFailed
	}
	// Asked first, so a missing name or email refuses before anything is written. Git would
	// otherwise make one up from the account and the machine's name.
	if _, err := forkspace.GitOutErr(repo, "-c", "user.useConfigOnly=true", "var", "GIT_COMMITTER_IDENT"); err != nil {
		return "", initFailed(failed, "Git has no user.name and user.email for the commit.", "No files were changed.")
	}
	// The branch HEAD names now, so a switch while the commit is made cannot move another one;
	// empty for a detached HEAD.
	branch := forkspace.GitOut(repo, "symbolic-ref", "-q", "HEAD")
	tip := "HEAD"
	if branch != "" {
		tip = branch
	}
	// Empty in a repository with no commit, where this commit is the first.
	head := forkspace.GitOut(repo, "rev-parse", "--quiet", "--verify", tip+"^{commit}")
	if checkout.head != head || checkout.branch != branch || forkspace.CheckGitPublication(repo) != nil {
		return "", errSetupCheckoutChanged
	}
	dir, err := forkspace.GitScratchDir(repo)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	index := filepath.Join(dir, "index")
	private := func(stdin string, args ...string) (string, error) {
		cmd, err := forkspace.GitCommandWithIndex(ctx, repo, index, args...)
		if err != nil {
			return "", err
		}
		cmd.Stdin = strings.NewReader(stdin)
		var said bytes.Buffer
		cmd.Stderr = &said
		out, err := cmd.Output()
		if err = forkspace.GitStalled(cmd, err); err != nil {
			return "", fmt.Errorf("git %s: %s", args[0], lastLine(said.String(), err))
		}
		return string(out), nil
	}
	if head != "" {
		if _, err := private("", "read-tree", head); err != nil {
			return "", err
		}
	}
	base := head
	if toolVersions {
		// The branch may have gained the file since the plan was checked.
		entry, err := private("", "ls-files", "-z", "--", toolVersionsFile)
		if err != nil {
			return "", err
		}
		if entry != "" {
			return "", initFailed(failed, "The last commit already has .tool-versions.", "No commit was made.")
		}
	}
	if head == "" {
		empty, err := private("", "write-tree")
		if err != nil {
			return "", err
		}
		base = strings.TrimSpace(empty)
	}
	if beforeSetupStore != nil {
		beforeSetupStore()
	}
	var added strings.Builder
	for _, r := range setup.reads {
		store, err := forkspace.GitCommand(ctx, repo, "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return "", err
		}
		store.Stdin = bytes.NewReader(r.text)
		blob, err := store.Output()
		if err = forkspace.GitStalled(store, err); err != nil {
			return "", fmt.Errorf("git hash-object: %w", err)
		}
		added.WriteString(r.mode + " " + strings.TrimSpace(string(blob)) + "\t" + r.path + "\x00")
	}
	if _, err := private(added.String(), "update-index", "--add", "-z", "--index-info"); err != nil {
		return "", err
	}
	tree, err := private("", "write-tree")
	if err != nil {
		return "", err
	}
	// Check the exact entries before signing. Only the resulting tree
	// difference is eligible to advance the live index.
	entries, err := private("", "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	if err := stillShown(repo, *setup, entries, toolVersions); err != nil {
		return "", err
	}
	update := forkspace.ReviewedIndexUpdate{Before: base, After: strings.TrimSpace(tree)}
	// Status includes a staged-only change even when the working file
	// matches HEAD. Never report or suggest unstaging it. Also refuse a
	// file replacing a tracked directory with unreviewed descendants.
	delta, err := forkspace.GitOutput(repo, "diff-tree", "-r", "-z", "--no-renames", "--name-only", base, update.After, "--")
	if err != nil {
		return "", err
	}
	if delta == "" {
		return "", initFailed("No setup files to commit", "The last commit holds every setup file as it is now.", "No files were changed.")
	}
	paths := strings.Split(strings.TrimSuffix(delta, "\x00"), "\x00")
	for _, path := range paths {
		if !slices.Contains(setup.paths, path) {
			return "", errSetupCheckoutChanged
		}
	}
	setup.paths = paths
	if !checkout.current(repo) {
		return "", errSetupCheckoutChanged
	}
	checkIndex := func() error {
		if err := update.Check(ctx, repo); err != nil {
			return initFailed(failed, "Cannot merge the reviewed files with the current staging area.", "Check what is staged: git diff --cached -- "+ui.SafeInline(shellword.Join(setup.paths)), "No commit was made.")
		}
		return nil
	}
	if err := checkIndex(); err != nil {
		return "", err
	}
	args := []string{"-c", "user.useConfigOnly=true", "commit-tree"}
	if p.sign {
		args = append(forkspace.TrustedSignArgs(), args...)
		args = append(args, "-S")
	}
	args = append(args, "-m", message)
	if head != "" {
		args = append(args, "-p", head)
	}
	id, err := forkspace.GitOutErr(repo, append(args, strings.TrimSpace(tree))...)
	if err != nil {
		if p.sign {
			// Git's error includes the command line, including private signer settings.
			return "", errors.New("could not sign the setup commit. Check your host Git identity and signing key")
		}
		return "", err
	}
	// The branch moves only from the commit the tree was built on. A repository with no commit
	// has no branch yet, and the zero ID says it must still have none.
	old := head
	if old == "" {
		old = strings.Repeat("0", len(id))
	}
	move := forkspace.GitRefCommand(ctx, repo, "update-ref", "-m", "commit: "+message, branch, id, old)
	if branch == "" {
		move = forkspace.GitRefCommand(ctx, repo, "update-ref", "-m", "commit: "+message, "--no-deref", "HEAD", id, old)
	}
	release, err := tasks.LockRefAuthority(a.cfg, repo)
	if err != nil {
		return "", err
	}
	defer release()
	// Signing can wait for a person. Check for competing staged edits
	// again before moving the branch, even if HEAD has not moved.
	if p.sign {
		if err := checkIndex(); err != nil {
			return "", err
		}
	}
	if !checkout.current(repo) {
		return "", errSetupCheckoutChanged
	}
	state, err := forkspace.OpenStateRoot(repo, "setup", true)
	if err != nil {
		return "", err
	}
	defer state.Close()
	version, err := forkspace.IndexGeneration(ctx, repo)
	if err != nil {
		return "", err
	}
	record := setupPublication{Request: p.request, Checkout: checkout.identity, Branch: branch, Parent: head, Tip: id, Index: version, Update: update, Paths: setup.paths, Notices: p.notices}
	if err := record.save(state, p.fresh); err != nil {
		return "", err
	}
	if !checkout.current(repo) {
		return "", errors.Join(errSetupCheckoutChanged, state.Remove(p.request))
	}
	published := *checkout
	published.head = id
	if _, err := move.CombinedOutput(); err != nil && *currentSetupBase(repo) != published {
		if p.commitChanges {
			return "", fmt.Errorf("%w for commit %s", errSetupRefUncertain, shortCommitID(id))
		}
		return "", initFailed("Could not confirm the setup commit", "Git did not confirm the branch update.",
			"Check git --no-optional-locks status and commit "+shortCommitID(id)+" before retrying.", p.retryAdvice())
	}
	checkStaging := "Check what is still staged: git diff --cached -- " + ui.SafeInline(shellword.Join(setup.paths))
	if !published.current(repo) {
		return id, initFailed("Committed "+commitWhat(toolVersions)+", and the checkout changed",
			"The staging area was left alone.", "Commit: "+shortCommitID(id)+" "+message, checkStaging, p.retryAdvice())
	}
	err = update.Apply(ctx, repo, version, func() bool { return *currentSetupBase(repo) == published })
	if err != nil {
		// Name a path-limited repair only if the same change would still
		// merge. A reset could otherwise discard a competing staged edit.
		if current, checkErr := forkspace.IndexGeneration(ctx, repo); checkErr == nil && current == version &&
			!toolVersions && p.apply == "" && published.current(repo) && update.Check(ctx, repo) == nil {
			checkStaging = "Update the index: git reset -- " + ui.SafeInline(shellword.Join(setup.paths))
		}
		return id, initFailed("Committed "+commitWhat(toolVersions)+", and could not update the index",
			sentence(ui.SafeInline(firstLine(err))), "Commit: "+shortCommitID(id)+" "+message, checkStaging, p.retryAdvice())
	}
	if err := state.Remove(p.request); err != nil {
		return id, initFailed("Committed "+commitWhat(toolVersions)+", and could not clear the recovery record", "Commit: "+shortCommitID(id)+" "+message, checkStaging, p.retryAdvice())
	}
	return id, nil
}

// stillShown refuses the commit when the blobs Coop's own index holds for setup's paths are not
// what the digest names, and with toolVersions also when the person staged a version of the file
// other than the one the commit holds. entries is Coop's own index with the paths added.
func stillShown(repo string, setup uncommittedSetup, entries string, toolVersions bool) error {
	changed := initFailed(setupCommitFailed, "The setup files changed since they were shown.", "Show them again: coop init --plan --json", "No files were changed.")
	if toolVersions {
		changed = initFailed(toolVersionsCommitFailed, ".tool-versions changed since it was shown.", "Show it again: coop init --plan --json", "No files were changed.")
	}
	stored := map[string][]string{}
	for _, entry := range strings.Split(entries, "\x00") {
		// "<mode> <object> <stage>\t<path>"
		if meta, p, ok := strings.Cut(entry, "\t"); ok {
			stored[p] = strings.Fields(meta)
		}
	}
	reads := make([]pathRead, 0, len(setup.paths))
	for _, p := range setup.paths {
		fields := stored[p]
		if len(fields) != 3 || fields[2] != "0" {
			return changed
		}
		blob, err := forkspace.GitOutput(repo, "cat-file", "blob", fields[1])
		if err != nil {
			return err
		}
		reads = append(reads, pathRead{path: p, mode: fields[0], text: []byte(blob)})
	}
	if readsDigest(reads) != setup.digest {
		return changed
	}
	if !toolVersions {
		return nil
	}
	if err := toolVersionsStagedAs(repo, entries); err != nil {
		return initFailed(toolVersionsCommitFailed, "Another version of .tool-versions is staged.",
			"Stage the file as it is: git add .tool-versions", "Or unstage it: git rm --cached .tool-versions", "No files were changed.")
	}
	return nil
}

// toolVersionsEntry is the .tool-versions entry of `ls-files --stage -z` output, or "".
func toolVersionsEntry(entries string) string {
	for _, entry := range strings.Split(entries, "\x00") {
		if _, p, ok := strings.Cut(entry, "\t"); ok && p == toolVersionsFile {
			return entry
		}
	}
	return ""
}

// toolVersionsStagedAs is an error when the person's index holds a version of .tool-versions other
// than the one in entries, Coop's own index.
func toolVersionsStagedAs(repo, entries string) error {
	staged, err := forkspace.ObserveStaged(context.Background(), repo, false, toolVersionsFile)
	if err != nil {
		return err
	}
	if staged != "" && staged != toolVersionsEntry(entries)+"\x00" {
		return errors.New("another version of .tool-versions is staged")
	}
	return nil
}

func theseFiles(n int) string {
	if n == 1 {
		return "this file"
	}
	return fmt.Sprintf("these %d files", n)
}

func shortCommitID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

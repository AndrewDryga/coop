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
	"github.com/AndrewDryga/coop/internal/ui"
)

// A fork starts from the project's last commit, and setup commits nothing. So the first fork of
// a project that was just set up lacks the files setup wrote, writes its own, and its merge
// conflicts with the ones in the checkout. `coop init --plan --json` therefore lists the setup
// files that are not committed, and `coop init --commit` commits exactly those files on the
// person's yes: nothing else that is staged, changed or untracked. No commit hook runs.

// setupCommitMessage is the subject of the commit coop init --commit makes.
const setupCommitMessage = "Set up Coop"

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
	dir, err := os.MkdirTemp("", "coop-init-files-")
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
	out.digest, err = pathsDigest(root, out.paths)
	return out, err
}

// pathsDigest names paths in root with what each holds now: a link's target, or whether a file
// is executable and the sum of its bytes.
func pathsDigest(root *os.Root, paths []string) (string, error) {
	sum := sha256.New()
	for _, p := range paths {
		rel := filepath.FromSlash(p)
		info, err := root.Lstat(rel)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := root.Readlink(rel)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(sum, "link\x00%s\x00%s\x00", p, target)
			continue
		}
		file, err := root.Open(rel)
		if err != nil {
			return "", err
		}
		content := sha256.New()
		_, err = io.Copy(content, file)
		_ = file.Close()
		if err != nil {
			return "", err
		}
		fileDigestEntry(sum, p, info.Mode()&0o100 != 0, content.Sum(nil))
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// fileDigestEntry is a regular file's part of a pathsDigest. Git records whether a file is
// executable, and nothing else of its mode.
func fileDigestEntry(sum io.Writer, p string, executable bool, contentSum []byte) {
	fmt.Fprintf(sum, "file\x00%s\x00%t\x00%x\x00", p, executable, contentSum)
}

// toolVersionsDigest is pathsDigest of .tool-versions alone, for content already read.
func toolVersionsDigest(file toolVersionsRead) string {
	content := sha256.Sum256(file.text)
	sum := sha256.New()
	// The commit records it as 100644 whatever its mode, so the digest names it so.
	fileDigestEntry(sum, toolVersionsFile, false, content[:])
	return hex.EncodeToString(sum.Sum(nil))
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

// toolVersionsRead is the project's .tool-versions as one read of it found it. The text shown, the
// digest and the commit all come from these bytes, so none of them can describe another version.
type toolVersionsRead struct {
	text []byte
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
// it: that one path with the digest of the bytes read, and those bytes. The error says why the file
// is not one to commit: the folder is not the top of a repository, the file is missing, is a link
// or not a regular file, is larger than 64 KiB or 500 lines, is not text or has a character the
// preview cannot show, or the last commit already has it.
func toolVersionsCommit(repo string) (uncommittedSetup, toolVersionsRead, error) {
	var out uncommittedSetup
	var file toolVersionsRead
	if !repositoryTop(repo) {
		return out, file, errors.New("this folder is not the top folder of a Git repository")
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return out, file, err
	}
	defer root.Close()
	// Checked before the open too, so a device or a FIFO is never opened.
	switch info, err := root.Lstat(toolVersionsFile); {
	case errors.Is(err, os.ErrNotExist):
		return out, file, errors.New("this folder has no .tool-versions")
	case err != nil:
		return out, file, err
	case info.Mode()&os.ModeSymlink != 0:
		return out, file, errors.New(".tool-versions is a link, and Coop commits only a regular file")
	case !info.Mode().IsRegular():
		return out, file, errors.New(".tool-versions is not a regular file")
	}
	// One open that refuses a link and does not wait on a FIFO, and the checks on what it opened.
	opened, err := root.OpenFile(toolVersionsFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return out, file, errors.New(".tool-versions is a link, and Coop commits only a regular file")
	} else if err != nil {
		return out, file, err
	}
	defer opened.Close()
	info, err := opened.Stat()
	switch {
	case err != nil:
		return out, file, err
	case !info.Mode().IsRegular():
		return out, file, errors.New(".tool-versions is not a regular file")
	}
	text, err := io.ReadAll(io.LimitReader(opened, toolVersionsLimit+1))
	switch {
	case err != nil:
		return out, file, err
	case len(text) > toolVersionsLimit:
		return out, file, errors.New(".tool-versions is larger than 64 KiB")
	case bytes.Count(bytes.TrimSuffix(text, []byte("\n")), []byte("\n")) >= toolVersionsLineLimit:
		return out, file, fmt.Errorf(".tool-versions has more than %d lines", toolVersionsLineLimit)
	case !utf8.Valid(text):
		return out, file, errors.New(".tool-versions is not UTF-8 text")
	}
	for n, line := range strings.Split(string(text), "\n") {
		if strings.ContainsFunc(line, toolVersionsHiddenRune) {
			return out, file, fmt.Errorf(".tool-versions has a control or invisible character on line %d, and Coop commits only plain text", n+1)
		}
	}
	if head := forkspace.GitOut(repo, "rev-parse", "--quiet", "--verify", "HEAD^{commit}"); head != "" {
		entry, err := forkspace.GitOutput(repo, "ls-tree", "-z", head, "--", toolVersionsFile)
		if err != nil {
			return out, file, err
		}
		if entry != "" {
			return out, file, errors.New("the last commit already has .tool-versions")
		}
	}
	file = toolVersionsRead{text: text}
	out.paths, out.digest = []string{toolVersionsFile}, toolVersionsDigest(file)
	return out, file, nil
}

// toolVersionsToCommit is git.tool_versions for a plan that carries the notice, or nil.
func toolVersionsToCommit(repo string) *initToolVersionsJSON {
	setup, file, err := toolVersionsCommit(repo)
	if err != nil {
		return nil
	}
	return &initToolVersionsJSON{Path: toolVersionsFile, Text: string(file.text), Digest: setup.digest}
}

// gitOperationInProgress names the rebase, merge, cherry-pick or revert the repository is in the
// middle of, or "". Git keeps that state in the repository's own git dir.
func gitOperationInProgress(repo string) string {
	for _, state := range [][2]string{
		{"rebase-merge", "rebase"}, {"rebase-apply", "rebase"}, {"MERGE_HEAD", "merge"},
		{"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"},
	} {
		out, err := forkspace.GitRefCommand(context.Background(), repo, "rev-parse", "--path-format=absolute", "--git-path", state[0]).Output()
		if err != nil {
			continue
		}
		if path := strings.TrimSpace(string(out)); path != "" && fileExists(path) {
			return state[1]
		}
	}
	return ""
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
func (a *app) initCommit(repo, digest string, asJSON, toolVersions bool) (int, error) {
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
	if operation := gitOperationInProgress(repo); operation != "" {
		return 1, initFailed(failed, "A "+operation+" is in progress in this repository.",
			"Finish or abort the "+operation+", then run coop init --commit again.", "No files were changed.")
	}
	var setup uncommittedSetup
	var file *toolVersionsRead
	var err error
	if toolVersions {
		var read toolVersionsRead
		if setup, read, err = toolVersionsCommit(repo); err != nil {
			return 1, initFailed(failed, sentence(ui.SafeInline(firstLine(err))), "No files were changed.")
		}
		file = &read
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
			if file != nil {
				out.Uncommitted, out.UncommittedDigest = []string{}, ""
				out.ToolVersions = &initToolVersionsJSON{Path: toolVersionsFile, Text: string(file.text), Digest: setup.digest}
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
			for _, line := range strings.Split(strings.TrimSuffix(string(file.text), "\n"), "\n") {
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
	id, err := commitPaths(repo, setup, message, file)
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
	if asJSON {
		out := initCommitJSON{Version: 1, Committed: true, Commit: id, Paths: setup.paths, Uncommitted: []string{}}
		return 0, printInitJSON(out)
	}
	if digest == "" {
		ui.Note("")
	}
	if toolVersions {
		ui.OK(toolVersionsFile + " committed")
	} else {
		ui.OK("Setup files committed")
	}
	ui.Note("  Commit: %s %s", shortCommitID(id), message)
	ui.Note("  Files:  %d", len(setup.paths))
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

// commitPaths makes the commit of setup's paths with message and returns its ID. Host Git never
// runs code from the repository, and a hook is that: .githooks is in a folder a box can write, and
// setup itself points core.hooksPath at it. So this is not `git commit`. It is Git's plumbing under
// the trusted view, which finds no hook, driver or setting of the repository's:
//
//  1. The tree is built in an index file of Coop's own, from the last commit's tree with the
//     paths added, so what the person has staged is neither read nor changed.
//  2. commit-tree writes the commit, with the identity Git's configuration names and no signature.
//  3. update-ref moves the branch only if it is still where step 1 read it.
//  4. The person's index gets the entries of the paths as committed, so status shows them as
//     committed and still shows everything else that was staged.
//
// file is the project's own .tool-versions, committed alone. Step 1 stores the bytes that were
// read and shown, with no filter of .gitattributes, instead of letting Git read the file again.
// It also refuses before step 2 when the stored blob is not what the digest names, and when the
// person staged another version of the file, which step 4 would otherwise replace.
func commitPaths(repo string, setup uncommittedSetup, message string, file *toolVersionsRead) (string, error) {
	ctx := context.Background()
	toolVersions := file != nil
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
	dir, err := os.MkdirTemp("", "coop-init-commit-")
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
	if toolVersions {
		store, err := forkspace.GitCommand(ctx, repo, "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return "", err
		}
		store.Stdin = bytes.NewReader(file.text)
		blob, err := store.Output()
		if err = forkspace.GitStalled(store, err); err != nil {
			return "", fmt.Errorf("git hash-object: %w", err)
		}
		// Always a plain file: the preview shows no mode, so the commit records none.
		entry := "100644 " + strings.TrimSpace(string(blob)) + "\t" + toolVersionsFile + "\x00"
		if _, err := private(entry, "update-index", "--add", "-z", "--index-info"); err != nil {
			return "", err
		}
	} else if _, err := private(strings.Join(setup.paths, "\x00")+"\x00", "update-index", "--add", "-z", "--stdin"); err != nil {
		// update-index takes each name as a path, never as a pattern.
		return "", err
	}
	tree, err := private("", "write-tree")
	if err != nil {
		return "", err
	}
	// The setup files' entries in that index, to give the person's index afterwards.
	entries, err := private("", "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	if toolVersions {
		if err := toolVersionsStillShown(repo, setup, entries); err != nil {
			return "", err
		}
	}
	args := []string{"-c", "user.useConfigOnly=true", "commit-tree", "-m", message}
	if head != "" {
		args = append(args, "-p", head)
	}
	id, err := forkspace.GitOutErr(repo, append(args, strings.TrimSpace(tree))...)
	if err != nil {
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
	if text, err := move.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git update-ref: %s", lastLine(string(text), err))
	}
	var staged strings.Builder
	if toolVersions {
		// A version the person staged while the commit was made stays staged.
		if err := toolVersionsStagedAs(repo, entries); err != nil {
			return "", initFailed("Committed .tool-versions, and another version of it is staged",
				"The staged version was kept.", "Commit: "+shortCommitID(id)+" "+message)
		}
	}
	for _, entry := range strings.Split(entries, "\x00") {
		// "<mode> <object> <stage>\t<path>", for the listed paths only.
		if _, p, ok := strings.Cut(entry, "\t"); ok && slices.Contains(setup.paths, p) {
			staged.WriteString(entry + "\x00")
		}
	}
	record, err := forkspace.GitCommand(ctx, repo, "update-index", "--add", "-z", "--index-info")
	if err != nil {
		return "", err
	}
	record.Stdin = strings.NewReader(staged.String())
	if text, err := record.CombinedOutput(); err != nil {
		// The commit is made and holds the right files. Only the person's index still has the
		// setup files as they were before it. The advice names those paths: `git reset -- .` would
		// also unstage everything else the person staged.
		return "", initFailed("Committed "+commitWhat(toolVersions)+", and could not update the index", sentence(ui.SafeInline(lastLine(string(text), err))),
			"Commit: "+shortCommitID(id)+" "+message, "Update the index: git reset -- "+ui.SafeInline(shellWords(setup.paths)))
	}
	return id, nil
}

// toolVersionsStillShown refuses the commit of .tool-versions when the blob Coop's own index holds
// is not what the digest names, or the person staged a version of the file other than the one the
// commit holds. entries is Coop's own index with the file added.
func toolVersionsStillShown(repo string, setup uncommittedSetup, entries string) error {
	changed := initFailed(toolVersionsCommitFailed, ".tool-versions changed since it was shown.", "Show it again: coop init --plan --json", "No files were changed.")
	added := toolVersionsEntry(entries)
	meta, _, _ := strings.Cut(added, "\t")
	fields := strings.Fields(meta)
	if len(fields) != 3 || fields[0] != "100644" {
		return changed
	}
	blob, err := forkspace.GitOutput(repo, "cat-file", "blob", fields[1])
	if err != nil {
		return err
	}
	if toolVersionsDigest(toolVersionsRead{text: []byte(blob)}) != setup.digest {
		return changed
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
	staged, err := forkspace.GitOutput(repo, "ls-files", "--stage", "-z", "--", ":(literal)"+toolVersionsFile)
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

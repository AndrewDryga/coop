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
	sum := sha256.New()
	for _, p := range out.paths {
		rel := filepath.FromSlash(p)
		info, err := root.Lstat(rel)
		if err != nil {
			return out, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := root.Readlink(rel)
			if err != nil {
				return out, err
			}
			fmt.Fprintf(sum, "link\x00%s\x00%s\x00", p, target)
			continue
		}
		file, err := root.Open(rel)
		if err != nil {
			return out, err
		}
		content := sha256.New()
		_, err = io.Copy(content, file)
		_ = file.Close()
		if err != nil {
			return out, err
		}
		// Git records whether a file is executable, and nothing else of its mode.
		fmt.Fprintf(sum, "file\x00%s\x00%t\x00%x\x00", p, info.Mode()&0o100 != 0, content.Sum(nil))
	}
	out.digest = hex.EncodeToString(sum.Sum(nil))
	return out, nil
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
	// Stale is true when the setup files changed since the digest was made. Nothing was
	// committed, and Uncommitted and UncommittedDigest are the files as they are now.
	Stale             bool     `json:"stale"`
	Uncommitted       []string `json:"uncommitted"`
	UncommittedDigest string   `json:"uncommitted_digest"`
}

const setupCommitFailed = "Could not commit the setup files"

// initCommit is coop init --commit: one commit of the setup files that are not committed, and of
// nothing else. digest is what the caller was shown; without one a person at a terminal is shown
// the list and asked.
func (a *app) initCommit(repo, digest string, asJSON bool) (int, error) {
	if _, inGit, err := forkspace.RepositoryRoot(repo); err != nil {
		return 1, initFailed(setupCommitFailed, sentence(firstLine(err)), "No files were changed.")
	} else if !inGit {
		return 1, initFailed(setupCommitFailed, "This folder is not a Git repository.", "No files were changed.")
	}
	if !repositoryTop(repo) {
		return 1, initFailed(setupCommitFailed, "This folder is inside a Git repository, and is not its top folder.", "No files were changed.")
	}
	if operation := gitOperationInProgress(repo); operation != "" {
		return 1, initFailed(setupCommitFailed, "A "+operation+" is in progress in this repository.",
			"Finish or abort the "+operation+", then run coop init --commit again.", "No files were changed.")
	}
	setup, err := a.uncommittedSetupFiles(repo)
	if err != nil {
		return 1, initFailed(setupCommitFailed, sentence(ui.SafeInline(firstLine(err))), "No files were changed.")
	}
	if len(setup.paths) == 0 {
		return 1, initFailed("No setup files to commit", "The last commit holds every setup file as it is now.", "No files were changed.")
	}
	switch {
	case digest != "" && digest != setup.digest:
		if asJSON {
			out := initCommitJSON{Version: 1, Paths: []string{}, Stale: true, Uncommitted: setup.paths, UncommittedDigest: setup.digest}
			if err := printInitJSON(out); err != nil {
				return 1, err
			}
			return 1, nil
		}
		return 1, initFailed(setupCommitFailed, "The setup files changed since they were shown.",
			"Show them again: coop init --plan --json", "No files were changed.")
	case digest == "":
		ask, atTerminal := askTerminal()
		if !atTerminal {
			return 2, &ui.UsageError{
				Headline: "Committing the setup files requires a terminal",
				Rows:     [][2]string{{"List them:", "coop init --plan --json"}, {"Commit them:", "coop init --commit <digest>"}, {"Help:", ui.HelpCommand("coop init")}},
			}
		}
		ui.Note("%s", ui.Bold("Setup files to commit"))
		for _, p := range setup.paths {
			// A box can name a member's folder, so a path is shown escaped.
			ui.Note("  %s", ui.SafeInline(p))
		}
		answer, ok := askOneOK(ask, fmt.Sprintf("\nCommit %s as “%s”? [y/N]: ", theseFiles(len(setup.paths)), setupCommitMessage))
		if !ok || !ui.ConfirmationResponse(answer, false) {
			ui.Note("")
			ui.Note("No commit was made.")
			return 0, nil
		}
	}
	id, err := commitSetupFiles(repo, setup)
	if err != nil {
		var refused *ui.UsageError
		if errors.As(err, &refused) {
			return 1, err
		}
		return 1, initFailed(setupCommitFailed, sentence(ui.SafeInline(firstLine(err))), "No commit was made.", "The setup files are as they were.")
	}
	if asJSON {
		out := initCommitJSON{Version: 1, Committed: true, Commit: id, Paths: setup.paths, Uncommitted: []string{}}
		return 0, printInitJSON(out)
	}
	if digest == "" {
		ui.Note("")
	}
	ui.OK("Setup files committed")
	ui.Note("  Commit: %s %s", shortCommitID(id), setupCommitMessage)
	ui.Note("  Files:  %d", len(setup.paths))
	// The project's commit checks are hooks, and this commit ran none.
	ui.Note("  Hooks:  not run")
	return 0, nil
}

// commitSetupFiles makes the commit and returns its ID. Host Git never runs code from the
// repository, and a hook is that: .githooks is in a folder a box can write, and setup itself
// points core.hooksPath at it. So this is not `git commit`. It is Git's plumbing under the trusted
// view, which finds no hook, driver or setting of the repository's:
//
//  1. The tree is built in an index file of Coop's own, from the last commit's tree with the
//     setup files added, so what the person has staged is neither read nor changed.
//  2. commit-tree writes the commit, with the identity Git's configuration names and no signature.
//  3. update-ref moves the branch only if it is still where step 1 read it.
//  4. The person's index gets the entries of the setup files as committed, so status shows them
//     as committed and still shows everything else that was staged.
func commitSetupFiles(repo string, setup uncommittedSetup) (string, error) {
	ctx := context.Background()
	// Asked first, so a missing name or email refuses before anything is written. Git would
	// otherwise make one up from the account and the machine's name.
	if _, err := forkspace.GitOutErr(repo, "-c", "user.useConfigOnly=true", "var", "GIT_COMMITTER_IDENT"); err != nil {
		return "", initFailed(setupCommitFailed, "Git has no user.name and user.email for the commit.", "No files were changed.")
	}
	// Empty in a repository with no commit, where this commit is the first.
	head := forkspace.GitOut(repo, "rev-parse", "--quiet", "--verify", "HEAD^{commit}")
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
	// update-index takes each name as a path, never as a pattern.
	if _, err := private(strings.Join(setup.paths, "\x00")+"\x00", "update-index", "--add", "-z", "--stdin"); err != nil {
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
	args := []string{"-c", "user.useConfigOnly=true", "commit-tree", "-m", setupCommitMessage}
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
	move := forkspace.GitRefCommand(ctx, repo, "update-ref", "-m", "commit: "+setupCommitMessage, "HEAD", id, old)
	if text, err := move.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git update-ref: %s", lastLine(string(text), err))
	}
	var staged strings.Builder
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
		return "", initFailed("Committed the setup files, and could not update the index", sentence(ui.SafeInline(lastLine(string(text), err))),
			"Commit: "+shortCommitID(id)+" "+setupCommitMessage, "Update the index: git reset -- "+ui.SafeInline(shellWords(setup.paths)))
	}
	return id, nil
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

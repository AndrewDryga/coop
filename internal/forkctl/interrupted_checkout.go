package forkctl

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

// interruptedCheckoutRefusal is the refusal of a project whose changed files come from a merge that was
// killed while Git moved the checkout, or nil when they are the person's own. Committing or stashing
// them, as an ordinary change needs, would put half of the fork's work in the wrong commit. The fork's
// commit passed its checks before the move began, so finishing the move is the way on. Once the fork no
// longer has that commit, finishing would put replaced work on the branch, so the files go back instead.
func interruptedCheckoutRefusal(repo string) *ui.UsageError {
	names, err := forkspace.Names(repo)
	if err != nil {
		return nil
	}
	for _, name := range names {
		move, ok, err := forkspace.ReadMergeCheckout(repo, name)
		if err != nil || !ok || forkspace.GitOut(repo, "rev-parse", "HEAD") != move.From {
			continue
		}
		files, err := interruptedCheckoutFiles(repo, move)
		// Git may have written only files the fork adds, which it does not track yet.
		written := files.merged
		if len(written) == 0 {
			written = files.added
		}
		found := len(written)+len(files.missing) > 0
		if err == nil && !found {
			if refusal := interruptedPointersRefusal(repo, name, move); refusal != nil {
				return refusal
			}
		}
		if err != nil || !found {
			continue
		}
		start := "co:op was interrupted while it merged fork " + name + "."
		cause := start
		if len(written) > 0 {
			cause += " These files already hold the fork's version: " + fileList(written) +
				". Committing or stashing them would split the fork's work."
		}
		var untracked []string // files to remove
		finishing, replaced := "finishing the merge", slices.Concat(files.other, files.untracked)
		steps := [][2]string{{"Finish updating the files:", "git reset --hard " + move.To}}
		if forkspace.GitRun(forkspace.Workspace(repo, name), "merge-base", "--is-ancestor", move.To, "refs/heads/"+name) != nil {
			cause = start
			if len(files.merged) > 0 {
				cause += " These files hold a version the fork has since replaced: " + fileList(files.merged) + "."
			} else {
				cause += " The fork has since replaced what it merged."
			}
			finishing, replaced = "putting your branch's files back", files.other
			steps = nil
			if len(files.merged)+len(files.missing)+len(files.other) > 0 {
				steps = [][2]string{{"Put your branch's files back:", "git reset --hard HEAD"}}
			}
			untracked = files.added
			if len(untracked) > 0 {
				// First, while .gitattributes is as it was when these files were compared.
				steps = slices.Insert(steps, 0, removeUntrackedRow(repo, move, untracked))
			}
		}
		if len(files.missing) > 0 {
			cause += "\nThese are missing, and " + finishing + " writes them: " + fileList(files.missing) + "."
		}
		var rows [][2]string
		if len(replaced) > 0 {
			cause += "\nThese hold something else, and " + finishing + " replaces them: " + fileList(replaced) + "."
		}
		if len(untracked) > 0 {
			cause += "\nGit does not track these, and they hold the replaced version. The merge added them, unless you did: " + fileList(untracked) + "."
		}
		if len(replaced)+len(untracked) > 0 {
			rows = append(rows, [2]string{"", "Copy what you need from them first."})
		}
		if metadata, err := forkspace.GitMetadataDirectories(repo); err == nil {
			lock := filepath.Join(metadata[0], "index.lock")
			if _, err := os.Lstat(lock); err == nil {
				rows = append(rows, [2]string{"Check that no Git command runs:", "pgrep -lx git"},
					[2]string{"If none does, remove the lock Git left:", ui.ShellLine([]string{"rm", lock})})
			}
		}
		// The working files tell us nothing about a draft held only
		// in the index. Never advise discarding it on an uncertain read.
		if forkspace.GitRun(repo, "diff", "--cached", "--quiet", "--no-ext-diff", move.From, "--") != nil {
			cause += "\nThe index may hold staged work that appears in none of these files. Keep a copy of that work before continuing."
			steps = [][2]string{{"Check the staged changes:", "git diff --cached"}}
		} else {
			steps = append(steps, [2]string{"Then finish the merge:", "coop fork merge " + name})
		}
		refusal := ui.CommandFailed("An interrupted merge left files in your project", cause, append(rows, steps...)...)
		refusal.ExitCode = ExitCheckoutChanged
		return refusal
	}
	return nil
}

// interruptedPointersRefusal is the refusal of a merge killed before Git moved anything: with Git LFS set
// up only in the project's config, co:op first puts the pointers of the files that Git will replace in
// their place (fastForward). Git calls those files unchanged, so nothing else would name them.
func interruptedPointersRefusal(repo, name string, move forkspace.MergeCheckout) *ui.UsageError {
	if !forkspace.UsesLFS(repo) {
		return nil
	}
	names, err := forkspace.ChangedFiles(context.Background(), repo, move.From, move.To)
	if err != nil {
		return nil
	}
	var pointers []string
	if withPayloads(func(ctx context.Context) (err error) {
		pointers, err = forkspace.UnhydratedLFSFiles(ctx, repo, move.From, names)
		return err
	}) != nil || len(pointers) == 0 {
		return nil
	}
	refusal := ui.CommandFailed("An interrupted merge left files in your project",
		"co:op was interrupted while it merged fork "+name+". These files hold Git LFS pointers instead of their contents: "+fileList(pointers)+".",
		lfsCheckoutRow(pointers),
		[2]string{"Then finish the merge:", "coop fork merge " + name})
	refusal.ExitCode = ExitCheckoutChanged
	return refusal
}

// removeUntrackedRow is the command that removes files, which are paths in repo, from any folder. It takes
// back the patch that adds them, because a box can change what is there before the person runs it. Git
// then removes nothing unless each one is still a regular file with the merge's contents and no link is
// on the way to it. rm would follow that link out of the project, and git clean deletes a whole folder and
// skips an ignored file. The patch ends in a tree, since the fork no longer has the commit. For too many
// files to name it lists what the merge adds, which can include files that hold something else by now.
func removeUntrackedRow(repo string, move forkspace.MergeCheckout, files []string) [2]string {
	root, ok := ui.ShellWord(repo)
	list := [2]string{"Remove the untracked ones of these files in " + ui.SafeInline(repo) + ":",
		"git diff --no-renames --diff-filter=A --name-only " + move.From + " " + move.To}
	tree := forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", move.To+"^{tree}")
	if !ok || tree == "" {
		return list
	}
	row := filesRow("Remove those untracked files:", "git -C "+root+
		" --literal-pathspecs diff-tree -r -p --binary --no-renames --diff-filter=A "+move.From+" "+tree+" --", files, list)
	if row != list {
		row[1] += " | git -C " + root + " apply -R"
	}
	return row
}

// lfsCheckoutRow is the command that fills these files and no other. Without paths Git LFS fills every pointer
// whose payload the project has, also one that a fork named without having it. Git LFS reads each path as
// a pattern that matches in every folder unless it starts with a slash.
func lfsCheckoutRow(files []string) [2]string {
	const label = "Put the contents back, from the project's folder:"
	patterns := make([]string, len(files))
	for i, file := range files {
		patterns[i] = "/" + strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`, "]", `\]`).Replace(file)
	}
	return filesRow(label, "git lfs checkout", patterns, [2]string{"Put the contents back with git lfs checkout and each of these paths:", fileList(patterns)})
}

// interruptedFiles are the files of a project that finishing an interrupted move would write over.
type interruptedFiles struct {
	merged, other    []string // tracked: what the move was writing, and something else
	added, untracked []string // the same, for files Git does not track
	missing          []string // tracked, and gone: Git removes a file before it writes the new version
}

func interruptedCheckoutFiles(repo string, move forkspace.MergeCheckout) (files interruptedFiles, err error) {
	paths := func(args ...string) []string {
		if err != nil {
			return nil
		}
		var out string
		out, err = observed(repo, append([]string{"diff", "--no-renames", "--name-only", "-z"}, args...)...)
		return strings.FieldsFunc(out, func(r rune) bool { return r == 0 })
	}
	changed := paths(move.From, "--")
	moving, unfinished := pathSet(paths(move.From, move.To, "--")), pathSet(paths(move.To, "--"))
	for _, path := range changed {
		if moving[path] && !unfinished[path] {
			files.merged = append(files.merged, path)
		} else if _, gone := os.Lstat(filepath.Join(repo, path)); moving[path] && os.IsNotExist(gone) {
			files.missing = append(files.missing, path)
		} else {
			files.other = append(files.other, path)
		}
	}
	if err != nil {
		return interruptedFiles{}, err
	}
	added := untrackedCollisions(repo, move.To, true)
	if len(added) == 0 {
		return files, nil
	}
	tree, err := forkspace.GitOutput(repo, "ls-tree", "-r", "-z", move.To)
	if err != nil {
		return interruptedFiles{}, err
	}
	blobs := map[string]string{} // what the fork has at each path
	for _, entry := range strings.Split(tree, "\x00") {
		if meta, path, ok := strings.Cut(entry, "\t"); ok {
			blobs[path] = meta[strings.LastIndexByte(meta, ' ')+1:]
		}
	}
	for chunk := range slices.Chunk(added, 500) {
		// One it cannot hash, such as a link to nowhere, leaves the whole chunk listed as unknown.
		out, _ := forkspace.GitOutput(repo, append([]string{"hash-object", "--"}, chunk...)...)
		hashes := strings.Fields(out)
		for i, path := range chunk {
			if len(hashes) != len(chunk) || hashes[i] != blobs[path] {
				files.untracked = append(files.untracked, path)
			} else {
				files.added = append(files.added, path)
			}
		}
	}
	return files, nil
}

func pathSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, path := range paths {
		set[path] = true
	}
	return set
}

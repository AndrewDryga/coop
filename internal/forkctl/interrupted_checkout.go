package forkctl

import (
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
// commit passed its checks before the move began, so finishing the move is the way on.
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
		merged, other, err := interruptedCheckoutFiles(repo, move)
		if err != nil || len(merged) == 0 {
			continue
		}
		cause := "co:op was interrupted while it merged fork " + name + ". These files already hold the fork's version: " + fileList(merged) +
			". Committing or stashing them would split the fork's work."
		var rows [][2]string
		if len(other) > 0 {
			cause += "\nThese hold something else, and finishing the merge replaces them: " + fileList(other) + "."
			rows = append(rows, [2]string{"", "Copy what you need from them first."})
		}
		if metadata, err := forkspace.GitMetadataDirectories(repo); err == nil {
			lock := filepath.Join(metadata[0], "index.lock")
			if _, err := os.Lstat(lock); err == nil {
				rows = append(rows, [2]string{"Check that no Git command runs:", "pgrep -lx git"},
					[2]string{"If none does, remove the lock Git left:", ui.ShellLine([]string{"rm", lock})})
			}
		}
		refusal := ui.CommandFailed("An interrupted merge left files in your project", cause, append(rows,
			[2]string{"Finish updating the files:", "git reset --hard " + move.To},
			[2]string{"Then finish the merge:", "coop fork merge " + name})...)
		refusal.ExitCode = ExitCheckoutChanged
		return refusal
	}
	return nil
}

// interruptedCheckoutFiles splits the files of repo that finishing the move would write over: merged
// are tracked ones that hold what it was writing, and other hold something else, tracked or not.
func interruptedCheckoutFiles(repo string, move forkspace.MergeCheckout) (merged, other []string, err error) {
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
			merged = append(merged, path)
		} else {
			other = append(other, path)
		}
	}
	if err != nil || len(merged) == 0 {
		return nil, nil, err
	}
	added := untrackedCollisions(repo, move.To)
	if len(added) == 0 {
		return merged, other, nil
	}
	tree, err := forkspace.GitOutput(repo, "ls-tree", "-r", "-z", move.To)
	if err != nil {
		return nil, nil, err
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
				other = append(other, path)
			}
		}
	}
	return merged, other, nil
}

func pathSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, path := range paths {
		set[path] = true
	}
	return set
}

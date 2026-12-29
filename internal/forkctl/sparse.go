package forkctl

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A project with a Git sparse checkout keeps some tracked files out of its folder, and a merge leaves
// them out too. The settings are files a box in the project can write, so a merge takes only the
// selection the fork was reviewed with, and names the changed files it leaves out. The fork's own
// settings never count, and reviews, checks and the merge policy read every file.

func (plan *gatePlan) readSparse(repo string) error {
	if plan.sparse != nil {
		return nil
	}
	sparse, err := forkspace.ReadSparseCheckout(context.Background(), repo)
	if err != nil {
		return err
	}
	plan.sparse = &sparse
	return nil
}

// checkSparse refuses a merge when the project's sparse checkout is no longer the one it began with, or
// not the one fork name was reviewed with. A fork nobody reviewed has only the merge's own start. The
// caller holds the fork's lifecycle lock.
func checkSparse(repo, name string, began forkspace.SparseCheckout) error {
	now, err := forkspace.ReadSparseCheckout(context.Background(), repo)
	if err != nil {
		return err
	}
	reviewed, recorded, err := forkspace.ReadReviewedSparse(repo, name)
	if err != nil {
		return err
	}
	if recorded && reviewed.Sparse != now.ID() {
		return sparseChanged(name, "The project's sparse checkout changed after fork "+name+" was reviewed", now)
	}
	if now.ID() != began.ID() {
		return sparseChanged(name, "The project's sparse checkout changed during the merge", now)
	}
	if recorded || !now.Active() {
		return nil
	}
	// An older co:op kept no selection with its reviews.
	identity, exists, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !exists {
		return err
	}
	if _, hasCandidate, err := tasks.ReadForkCandidate(repo, identity); err != nil || !hasCandidate {
		return err
	}
	return sparseChanged(name, "No sparse checkout is recorded for the review of fork "+name, now)
}

func sparseChanged(name, headline string, now forkspace.SparseCheckout) error {
	var rows [][2]string
	if now.Active() {
		rows = append(rows, [2]string{"See what it selects now:", "git sparse-checkout list"})
	}
	return ui.CommandFailed(headline,
		"It decides which merged files Git writes to the project's folder. Nothing was merged.",
		append(rows, [2]string{"Review the fork again:", "coop fork review " + name},
			[2]string{"Then merge it:", "coop fork merge " + name})...)
}

// RecordReviewedSparse notes the project's sparse checkout for a review of fork name at commit head. A
// record for that commit stays: only a review that shows the selection (reviewSparse) replaces it.
func RecordReviewedSparse(repo, name, head string) {
	if record, ok, err := forkspace.ReadReviewedSparse(repo, name); err == nil && ok && record.Head == head {
		return
	}
	sparse, err := forkspace.ReadSparseCheckout(context.Background(), repo)
	if err == nil {
		err = writeReviewedSparse(repo, name, head, sparse)
	}
	warnSparseRecord(name, err)
}

// reviewSparse tells the person reading a review what the project's sparse checkout does to the merge,
// and records that selection as reviewed.
func reviewSparse(repo, name, head string) {
	sparse, err := forkspace.ReadSparseCheckout(context.Background(), repo)
	if err == nil {
		if sparse.Active() {
			ui.Note("  Sparse checkout is on: a merge leaves the files it excludes out of the project's folder")
		}
		err = writeReviewedSparse(repo, name, head, sparse)
	}
	warnSparseRecord(name, err)
}

func writeReviewedSparse(repo, name, head string, sparse forkspace.SparseCheckout) error {
	return forkspace.WriteReviewedSparse(repo, name, forkspace.ReviewedSparse{Head: head, Sparse: sparse.ID()})
}

func warnSparseRecord(name string, err error) {
	if err != nil {
		ui.Warn("Could not record the sparse checkout of this review of fork %s: %v", name, err)
	}
}

// noteLeftOut names the files that a merge from one commit to the other changed and that the project's
// sparse checkout keeps out of its folder. The commits have them either way.
func noteLeftOut(repo, from, head string) {
	out, err := forkspace.GitOutput(repo, "diff", "--no-renames", "--diff-filter=d", "--name-only", "-z", from, head, "--")
	changed := pathSet(strings.Split(out, "\x00"))
	var left []string
	if err == nil {
		err = forkspace.VisitSkipped(context.Background(), repo, func(path string) error {
			if changed[path] {
				left = append(left, path)
			}
			return nil
		})
	}
	if err != nil {
		ui.Warn("could not list the merged files outside the project's sparse checkout: %v", err)
	} else if len(left) > 0 {
		ui.Note("%s outside the project's sparse checkout and not in its folder: %s",
			ui.Count(len(left), "merged file is", "merged files are"), fileList(left))
	}
}

// sparseOverwrites is the files in the project's folder that Git does not track and a fast-forward from
// one commit to the other would replace. Git refuses such a merge itself, but with sparse checkout on it
// only warns and then writes over them (unpack_trees), also when they are ignored, such as your .env.
func sparseOverwrites(ctx context.Context, repo, from, head string, sparse forkspace.SparseCheckout) ([]string, error) {
	if !sparse.Active() {
		return nil, nil
	}
	list := func(filter string) ([]string, error) {
		out, err := forkspace.GitOutput(repo, "diff", "--no-renames", "--diff-filter="+filter, "--name-only", "-z", from, head, "--")
		return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), err
	}
	added, err := list("A")
	if err != nil {
		return nil, err
	}
	deleted, err := list("D")
	if err != nil {
		return nil, err
	}
	out, err := sparse.LeftOut(ctx, added)
	if err != nil {
		return nil, err
	}
	// Git tracks these and removes them first. A name that only changes its case is still that file.
	going, kept := map[string]bool{}, pathSet(out)
	for _, path := range deleted {
		going[strings.ToLower(path)] = true
	}
	var taken []string
	seen := map[string]bool{}
	take := func(path string) {
		if !going[strings.ToLower(path)] && !seen[path] {
			seen[path] = true
			taken = append(taken, path)
		}
	}
	for _, path := range added {
		if kept[path] {
			continue
		}
		// From the top, so a link in the way is found and never followed.
		for end := 0; end < len(path); {
			if next := strings.IndexByte(path[end+1:], '/'); next < 0 {
				end = len(path)
			} else {
				end += 1 + next
			}
			info, err := os.Lstat(filepath.Join(repo, path[:end]))
			if os.IsNotExist(err) {
				break
			}
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				take(path[:end])
				break
			}
			if end < len(path) {
				continue
			}
			// A folder where the file goes: whatever it holds beside the files that leave.
			if err := filepath.WalkDir(filepath.Join(repo, path), func(file string, entry fs.DirEntry, err error) error {
				if err == nil && !entry.IsDir() {
					file, err = filepath.Rel(repo, file)
					take(filepath.ToSlash(file))
				}
				return err
			}); err != nil {
				return nil, err
			}
		}
	}
	return taken, nil
}

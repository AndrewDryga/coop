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
		return sparseChanged(name, sparseChangedSince(name), now)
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

// fullCheckout is the digest of a project without a sparse checkout, whose SparseCheckout.ID is empty.
const fullCheckout = "full"

func sparseDigest(sparse forkspace.SparseCheckout) string {
	if !sparse.Active() {
		return fullCheckout
	}
	return sparse.ID()
}

// acceptSparse records the selection that a person accepted for this merge, by the digest that the
// review showed them (--sparse-checkout), as reviewed. The caller holds the fork's lifecycle lock.
func acceptSparse(repo string, identity forkspace.Identity, name string, now forkspace.SparseCheckout, digest string) error {
	if sparseDigest(now) != digest {
		return sparseChanged(name, "The project's sparse checkout changed after it was shown", now)
	}
	return forkspace.WriteReviewedSparse(repo, name, forkspace.ReviewedSparse{Generation: identity.Generation, Sparse: now.ID()})
}

// RecordReviewedSparse notes the project's sparse checkout for a review that no person reads. One that
// was recorded before stays: only a person accepts another selection (reviewSparse, acceptSparse), and
// until then a merge stops.
func RecordReviewedSparse(repo string, identity forkspace.Identity) {
	name := identity.Name
	sparse, err := forkspace.ReadSparseCheckout(context.Background(), repo)
	if err == nil {
		var reviewed forkspace.ReviewedSparse
		var recorded bool
		if reviewed, recorded, err = forkspace.ReadReviewedSparse(repo, name); recorded {
			if reviewed.Sparse != sparse.ID() {
				ui.Warn("%s", sparseNotAccepted(name))
			}
			return
		}
	}
	if err == nil {
		err = forkspace.WriteReviewedSparse(repo, name, forkspace.ReviewedSparse{Generation: identity.Generation, Sparse: sparse.ID()})
	}
	warnSparseRecord(name, err)
}

// personReadsReview is whether a person can see what a review says, and not only a script; tests replace it.
var personReadsReview = func() bool { return ui.IsTerminal(os.Stdin) && ui.IsTerminal(os.Stderr) }

func sparseNotAccepted(name string) string {
	return sparseChangedSince(name) + ". A merge stops until you accept it in a terminal: coop fork review " + name
}

func sparseChangedSince(name string) string {
	return "The project's sparse checkout changed after fork " + name + " was reviewed"
}

// sparseReview is what a review says of the project's sparse checkout.
type sparseReview struct {
	now     forkspace.SparseCheckout
	changed bool     // another selection was recorded before
	leftOut []string // files of the fork's change that a merge keeps out of the project's folder
}

// readSparseReview reads that for fork name, whose change is ref in reviewRepo.
func readSparseReview(repo, name, reviewRepo, ref string) (review sparseReview, err error) {
	ctx := context.Background()
	if review.now, err = forkspace.ReadSparseCheckout(ctx, repo); err != nil {
		return review, err
	}
	reviewed, recorded, err := forkspace.ReadReviewedSparse(repo, name)
	if err != nil {
		return review, err
	}
	review.changed = recorded && reviewed.Sparse != review.now.ID()
	if !review.now.Active() {
		return review, nil
	}
	out, err := forkspace.GitOutput(reviewRepo, "diff", "--no-renames", "--diff-filter=d", "--name-only", "-z", forkDiffRange(reviewRepo, ref), "--")
	if err != nil {
		return review, err
	}
	review.leftOut, err = review.now.LeftOut(ctx, strings.FieldsFunc(out, func(r rune) bool { return r == 0 }))
	return review, err
}

// reviewSparse tells the person reading a review what the project's sparse checkout does to the merge,
// and records that selection as reviewed. Without a person at a terminal a record of another one stays.
// identity is the fork's from when the review began.
func reviewSparse(repo string, identity forkspace.Identity, name, reviewRepo, ref string) {
	review, err := readSparseReview(repo, name, reviewRepo, ref)
	if err == nil {
		accepted := !review.changed || personReadsReview()
		if !accepted {
			ui.Warn("%s", sparseNotAccepted(name))
		} else if review.changed {
			ui.Warn("%s", sparseChangedSince(name))
		}
		switch {
		case len(review.leftOut) > 0:
			ui.Note("  Sparse checkout is on: a merge keeps %s out of the project's folder: %s",
				ui.Count(len(review.leftOut), "changed file"), fileList(review.leftOut))
		case review.now.Active():
			ui.Note("  Sparse checkout is on: a merge writes every changed file to the project's folder")
		case review.changed:
			ui.Note("  Sparse checkout is off: a merge writes every changed file to the project's folder")
		}
		if accepted {
			err = forkspace.WriteReviewedSparse(repo, name, forkspace.ReviewedSparse{Generation: identity.Generation, Sparse: review.now.ID()})
		}
	}
	warnSparseRecord(name, err)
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

// nameOnDisk is path, which exists in repo, as its folders list it: on a disk that ignores case the
// fork can spell it another way.
func nameOnDisk(repo, path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		// A folder it cannot list leaves the fork's spelling.
		entries, _ := os.ReadDir(filepath.Join(repo, filepath.Join(parts[:i]...)))
		for _, entry := range entries {
			if entry.Name() == part {
				parts[i] = part
				break
			}
			if strings.EqualFold(entry.Name(), part) {
				parts[i] = entry.Name()
			}
		}
	}
	return strings.Join(parts, "/")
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
				take(nameOnDisk(repo, path[:end]))
				break
			}
			if end < len(path) {
				continue
			}
			// A folder where the file goes: whatever it holds beside the files that leave.
			if err := filepath.WalkDir(filepath.Join(repo, nameOnDisk(repo, path)), func(file string, entry fs.DirEntry, err error) error {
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

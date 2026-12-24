package forkctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/gitdiff"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

type isolatedCandidate struct {
	dir        string
	identity   forkspace.Identity
	parent     isolatedParent
	sourceHead string
	sourceTree string
	upstream   string
	head       string
	tree       string
	// conflict is the files a review's private rebase stopped on. Then nothing was rebased: head and
	// tree are empty, and the copy holds the fork's own commits, not applied to the parent.
	conflict []string
}

func isolatedForkIdentity(repo, name string) (forkspace.Identity, bool, error) {
	identity, exists, err := forkspace.ReadGeneration(repo, name)
	if err != nil || !exists {
		return identity, false, err
	}
	isIsolated, err := forkspace.IsolatedGeneration(repo, identity)
	return identity, isIsolated, err
}

func (candidate isolatedCandidate) cleanup() {
	if candidate.dir != "" {
		_ = os.RemoveAll(candidate.dir)
	}
}

// Custom tools need published files without changing the base comparison's
// HEAD...ref contract. Both copies are retained because GUI tools can return early.
func (candidate isolatedCandidate) committedPreview(repo string) (_ string, err error) {
	preview, err := mkdirStateTemp(repo, forkspace.IsolatedRecordPrefix("preview", candidate.identity)+"-")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(preview)
		}
	}()
	if err = candidate.checkout(context.Background(), repo, preview, ""); err != nil {
		return "", err
	}
	return preview, nil
}

// A preview stays detached and a gate gets its own branch. Both start
// from the same commit, independent modules and verified LFS content.
func (candidate isolatedCandidate) checkout(ctx context.Context, repo, dir, branch string) error {
	if err := forkspace.GitClonePinnedContext(ctx, candidate.dir, dir, candidate.head); err != nil {
		return err
	}
	if err := forkspace.CheckoutIndependent(ctx, dir, candidate.head, branch); err != nil {
		return err
	}
	return forkspace.MaterializeIndependentTree(ctx, repo, dir, candidate.parent.Head, candidate.head, candidate.dir)
}

// Lifecycle admission excludes registered model writers. Native outside writers
// remain outside the boundary, so exact source identity is checked again afterward.
func prepareIsolatedCandidate(repo, name string, identity forkspace.Identity, sign bool) (_ isolatedCandidate, err error) {
	return captureIsolatedCandidate(repo, name, identity, sign, false)
}

// captureIsolatedCandidate rebases the fork's unpublished commits onto the parent in a private copy.
// A conflict is isolatedConflictError for a merge. A review gets the copy back instead, with the
// rebase aborted and the conflicting files in conflict, so it can still say what the fork changes.
func captureIsolatedCandidate(repo, name string, identity forkspace.Identity, sign, review bool) (_ isolatedCandidate, err error) {
	ws := forkspace.Workspace(repo, name)
	if err := forkspace.ValidateGenerationWorkspace(repo, identity); err != nil {
		return isolatedCandidate{}, err
	}
	if err := forkspace.ValidateIndependentGit(ws); err != nil {
		return isolatedCandidate{}, err
	}
	var parent isolatedParent
	if review {
		parent, err = captureIsolatedReviewBase(repo)
	} else {
		parent, err = captureIsolatedParent(repo)
	}
	if err != nil {
		if block := parentRefusal(err, false); block != nil {
			return isolatedCandidate{}, block
		}
		return isolatedCandidate{}, err
	}
	sourceHead, err := observed(ws, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return isolatedCandidate{}, err
	}
	sourceTree, err := observed(ws, "rev-parse", "--verify", sourceHead+"^{tree}")
	if err != nil {
		return isolatedCandidate{}, err
	}
	upstream, published, err := isolatedSourceBoundary(repo, identity, parent.Head)
	if err != nil {
		return isolatedCandidate{}, err
	}
	if err := refuseIsolatedShallowCut(ws, name, upstream); err != nil {
		return isolatedCandidate{}, err
	}
	if _, err := observed(ws, "merge-base", "--is-ancestor", upstream, sourceHead); err != nil {
		return isolatedCandidate{}, fmt.Errorf("isolated fork no longer descends from its published source boundary: %w", err)
	}
	dir, err := mkdirStateTemp(repo, forkspace.IsolatedRecordPrefix("candidate", identity)+"-")
	if err != nil {
		return isolatedCandidate{}, err
	}
	candidate := isolatedCandidate{dir: dir, identity: identity, parent: parent,
		sourceHead: sourceHead, sourceTree: sourceTree, upstream: upstream}
	defer func() {
		if err != nil {
			candidate.cleanup()
		}
	}()
	ctx := context.Background()
	if err = forkspace.GitClonePinnedContext(ctx, repo, dir, parent.Head); err != nil {
		return isolatedCandidate{}, err
	}
	if err = forkspace.PropagateGitIdentity(repo, dir); err != nil {
		return isolatedCandidate{}, err
	}
	if err = forkspace.GitFetchPinnedContext(ctx, ws, dir, sourceHead); err != nil {
		return isolatedCandidate{}, err
	}
	if err = validateIsolatedHistory(dir, repo, upstream, sourceHead); err != nil {
		return isolatedCandidate{}, isolatedShallowRefusal(repo, ws, name, err)
	}
	// Rebase skips a source commit the parent already has, such as one a person cherry-picked, only
	// when it compares that commit with the parent's own commits since the last publication, as an
	// ordinary fork's rebase does from its merge base. An isolated source shares no merge base with
	// the parent's copies of it, so two throwaway merges stand in: the upstream joins the published
	// boundary and the parent HEAD, so published source is never replayed, and the rebased branch
	// joins the source and the parent commit that published it, so those copies are never compared
	// and a source commit that redoes a change the parent reverted is kept. Rebase replays no merge.
	// The joins do not stop a skip from changing what the later commits land, so a reviewed round's
	// merge compares the result with the reviewed change (isolatedLandedAsReviewed).
	base, err := isolatedJoin(ctx, dir, parent.Tree, upstream, parent.Head)
	if err != nil {
		return isolatedCandidate{}, err
	}
	branch, err := isolatedJoin(ctx, dir, sourceTree, sourceHead, published)
	if err != nil {
		return isolatedCandidate{}, err
	}
	if err = forkspace.CheckoutIndependent(ctx, dir, branch, "candidate"); err != nil {
		return isolatedCandidate{}, err
	}
	args := []string{"rebase", "--onto", parent.Head, base, "candidate"}
	if sign {
		// -f: a pick whose parent is already HEAD is otherwise kept as it was, unsigned.
		args = append(forkspace.TrustedSignArgs(), "rebase", "-f", "--gpg-sign", "--onto", parent.Head, base, "candidate")
	}
	command, commandErr := forkspace.GitCommandWithEnv(ctx, dir, forkspace.IndependentGitEnv(), args...)
	if commandErr != nil {
		return isolatedCandidate{}, commandErr
	}
	if output, rebaseErr := command.CombinedOutput(); rebaseErr != nil {
		if files := isolatedConflictFiles(ctx, dir); len(files) > 0 {
			if !review {
				return isolatedCandidate{}, &isolatedConflictError{name: name, branch: gitBranch(repo), files: files}
			}
			abort, abortErr := forkspace.GitCommandWithEnv(ctx, dir, forkspace.IndependentGitEnv(), "rebase", "--abort")
			if abortErr == nil {
				abortErr = abort.Run()
			}
			if abortErr != nil {
				return isolatedCandidate{}, fmt.Errorf("isolated private rebase conflicted and its abort failed: %w", abortErr)
			}
			if err = candidate.validateSource(repo); err != nil {
				return isolatedCandidate{}, err
			}
			candidate.conflict = files
			return candidate, nil
		}
		return isolatedCandidate{}, fmt.Errorf("isolated private rebase failed; source and parent remain unchanged: %w\n"+
			"Retained source: %s\nPublished source boundary: %s\n"+
			"Review and rework only unpublished source commits after that boundary; preserve its ancestry. "+
			"Check trusted signing settings if signing failed. Retry `coop fork review %s` before merging.\n"+
			"Diagnostics below are from a discarded private clone; do not apply its recovery instructions to the retained source:\n%s",
			rebaseErr, ws, upstream, name, output)
	}
	candidate.head, err = observed(dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return isolatedCandidate{}, err
	}
	candidate.tree, err = observed(dir, "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		return isolatedCandidate{}, err
	}
	if err = validateIsolatedHistory(dir, repo, parent.Head, candidate.head); err != nil {
		return isolatedCandidate{}, isolatedShallowRefusal(repo, ws, name, err)
	}
	if err = forkspace.MaterializeIndependentTree(ctx, repo, dir, parent.Head, candidate.head, ws); err != nil {
		return isolatedCandidate{}, err
	}
	if err = candidate.validateSource(repo); err != nil {
		return isolatedCandidate{}, err
	}
	return candidate, nil
}

// refuseIsolatedShallowCut refuses an isolated workspace whose .git/shallow names a commit that is
// not the published source boundary or one of its ancestors, that is, one the box could only have
// written to cut the incoming history. Git treats a commit the file names as having no parents.
//
// The cut cannot hide a commit or its content from the merge or its review: the history scan, the
// private rebase and the landed-as-reviewed check run in the host's private clone, which never takes
// the workspace's shallow lines and walks every commit's real parents. Fetching from a shallow workspace leaves the
// parents behind the cut out of that clone (git only warns and exits 0), so the scan fails on a
// missing object; a linear cut fails the ancestry check below first. Both fail closed, but with
// git's bare exit status, so this names the file instead. A cut at or below the boundary hides only
// history the parent already has (an isolated fork of a shallow clone inherits its shallow file), so
// it stays allowed. Only a cut can make --is-ancestor false, never true, so the box's file cannot
// make an in-range commit pass as one below the boundary.
func refuseIsolatedShallowCut(ws, name, upstream string) error {
	commits, err := forkspace.IndependentShallowCommits(ws)
	if err != nil {
		return fmt.Errorf("fork %s: could not read its shallow file: %w", name, err)
	}
	for _, commit := range commits {
		if forkspace.ValidObjectID(commit) {
			if _, err := observed(ws, "merge-base", "--is-ancestor", commit, upstream); err == nil {
				continue
			}
		}
		return ui.CommandFailed("Fork "+name+"'s repository is shallow",
			"Its shallow file names "+ui.SafeInline(commit)+", one of the fork's unmerged commits or one Git cannot place, and Git treats a commit that file names as having no parents. co:op reads every commit it merges from an isolated fork, so it neither merges nor reviews a cut history. Nothing was merged.",
			[2]string{"", "Fetch the full history into your checkout (git fetch --unshallow), then start a new isolated fork from it."},
			[2]string{"Or discard its work:", "coop fork rm " + name + " --force"})
	}
	return nil
}

// isolatedBoundaryDrift is what coop fork ls says of the two checks an isolated fork's merge makes
// before it fetches, in merge's order, with the branch as it is now: a boundary it cannot read
// (driftBoundary), then a shallow file that cuts the fork's unmerged commits or cannot be read
// (driftShallow). ls must not call ready what merge refuses; merge itself is unchanged and says why.
// Both read only local refs and files.
func isolatedBoundaryDrift(repo, name string, identity forkspace.Identity) candidateDrift {
	parent, err := observed(repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return driftBoundary
	}
	upstream, _, err := isolatedSourceBoundary(repo, identity, parent)
	if err != nil {
		return driftBoundary
	}
	if refuseIsolatedShallowCut(forkspace.Workspace(repo, name), name, upstream) != nil {
		return driftShallow
	}
	return driftNone
}

// isolatedJoin is a throwaway merge commit of tree with parents first and second, or first when
// they are one commit: a commit with that parent twice would be an empty commit the rebase keeps.
func isolatedJoin(ctx context.Context, dir, tree, first, second string) (string, error) {
	if first == second {
		return first, nil
	}
	join, err := forkspace.GitCommandWithEnv(ctx, dir, forkspace.IndependentGitEnv(),
		"commit-tree", "-p", first, "-p", second, "-m", "co:op rebase join", tree)
	if err != nil {
		return "", err
	}
	out, err := join.Output()
	commit := strings.TrimSpace(string(out))
	if err != nil || !forkspace.ValidObjectID(commit) {
		return "", errors.Join(errors.New("prepare the isolated private rebase"), err)
	}
	return commit, nil
}

func (candidate isolatedCandidate) validateSource(repo string) error {
	if err := forkspace.ValidateGenerationWorkspace(repo, candidate.identity); err != nil {
		return err
	}
	ws := forkspace.Workspace(repo, candidate.identity.Name)
	if err := forkspace.ValidateIndependentGit(ws); err != nil {
		return err
	}
	head, err := observed(ws, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head != candidate.sourceHead {
		return errors.Join(errors.New("isolated source no longer matches the captured review; preserve any publication journal/custody"), err)
	}
	return nil
}

// isolatedFileLimit is the largest file an isolated publication reads and judges.
const isolatedFileLimit = 5 << 20

const changeInYourCheckout = "Remove it from the fork's commits and make the change in your own checkout."

// isolatedRefusal answers a commit of an isolated fork that Coop will not merge, in the block the
// other merge refusals use: what it refuses and why, that --force cannot change it, and what to do.
// isolatedConflictFiles is the paths a stopped private rebase in dir left unmerged, none when it
// stopped for another reason, such as signing.
func isolatedConflictFiles(ctx context.Context, dir string) []string {
	command, err := forkspace.GitCommandWithEnv(ctx, dir, forkspace.IndependentGitEnv(), "ls-files", "--unmerged", "-z")
	if err != nil {
		return nil
	}
	out, err := command.Output()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var files []string
	for _, entry := range strings.Split(string(out), "\x00") {
		if _, path, ok := strings.Cut(entry, "\t"); ok && !seen[path] {
			seen[path] = true
			files = append(files, path)
		}
	}
	return files
}

// isolatedConflictError is the refusal of an isolated fork whose reviewed commits conflict with the
// parent branch. Nothing of the parent may enter an isolated box, so no agent can rebase them; the
// two ways out are a person's.
type isolatedConflictError struct {
	name, branch string
	files        []string
}

// Unwrap is the refusal itself, so it prints as every other refusal does.
func (e *isolatedConflictError) Unwrap() error { return e.refusal() }

func (e *isolatedConflictError) Error() string { return e.refusal().Error() }

// conflictFilesWords names up to five of the files a private rebase stopped on.
func conflictFilesWords(conflicting []string) string {
	files := slices.Clone(conflicting)
	more := ""
	if len(files) > 5 {
		files, more = files[:5], " and more"
	}
	for i := range files {
		files[i] = ui.SafeInline(files[i])
	}
	return strings.Join(files, ", ") + more
}

func (e *isolatedConflictError) refusal() error {
	branch := parentBranchWords(e.branch)
	return ui.CommandFailed("Fork "+e.name+"'s reviewed commits conflict with "+branch,
		"They conflict in "+conflictFilesWords(e.files)+", so nothing merged. It is an isolated fork: it holds the repository's branches only as they were when it was created, and nothing of "+
			branch+" may enter its box later, so no agent can rebase it.",
		[2]string{"Change " + branch + " until the fork's commits apply, then merge again:", "coop fork merge " + e.name},
		[2]string{"Or discard its work and start a new isolated fork from " + branch + ":", "coop fork rm " + e.name + " --force"})
}

// isolatedLandedAsReviewed is landedAsReviewed for an isolated fork's private rebase, in its private
// clone: the change from the parent's HEAD to the rebased head must make the same line edits as the
// reviewed change, from the published boundary to the source's HEAD, and every Coop-Task binding
// must keep its commits. The rebase skips a source commit whose patch the parent has since the
// boundary was published, so reviewed commits that remove a line and add it back, on a branch that
// also removed it, would land the line. No agent can rebase an isolated fork, so the ways out are a
// person's, as after a conflict.
func isolatedLandedAsReviewed(name, branch string, candidate isolatedCandidate) error {
	dir := candidate.dir
	unverifiable := func(err error) error {
		return isolatedShallowRefusal(dir, dir, name,
			fmt.Errorf("%s: could not check that the merge lands exactly the reviewed change: %w; nothing merged", name, err))
	}
	words := parentBranchWords(branch)
	// When the parent's tree is still the boundary's, the reviewed commits replay onto the very tree
	// they were reviewed on and must make exactly the reviewed tree, as landedAsReviewed requires when
	// the branch has not moved. Line edits alone ignore where in a file a line lands.
	upstreamTree, err := observed(dir, "rev-parse", "--verify", candidate.upstream+"^{tree}")
	if err != nil {
		return unverifiable(err)
	}
	if upstreamTree == candidate.parent.Tree && candidate.tree != candidate.sourceTree {
		return ui.CommandFailed("Fork "+name+"'s reviewed change would land changed on "+words,
			"Applied to "+words+", which has nothing new since the fork's work was last published, its commits would make the tree "+candidate.tree[:12]+
				" instead of the reviewed "+candidate.sourceTree[:12]+", content no review saw. Nothing was merged.",
			[2]string{"Discard its work and start a new isolated fork from " + words + ":", "coop fork rm " + name + " --force"})
	}
	reviewed, err := lineEdits(dir, candidate.upstream, candidate.sourceHead)
	if err != nil {
		return unverifiable(err)
	}
	landed, err := lineEdits(dir, candidate.parent.Head, candidate.head)
	if err != nil {
		return unverifiable(err)
	}
	cause := ""
	dropped, err := rebaseDroppedCommits(dir, candidate.parent.Head, candidate.head, candidate.upstream, candidate.sourceHead)
	if err != nil {
		return unverifiable(err)
	}
	if dropped {
		problems, err := tasks.CopiedBindingProblems(dir, candidate.upstream, candidate.sourceHead, candidate.parent.Head, candidate.head)
		if err != nil {
			return unverifiable(err)
		}
		if len(problems) > 0 {
			// As skippedCommitError says for an ordinary fork: the rebase skips a commit whose change is
			// anywhere in the branch's history, so a person who reverted it must hear that is not enough.
			cause = words + " already has the change of one of the fork's reviewed commits that belongs to a task, so that commit drops out and its task is left without a commit of its own. " + strings.Join(problems, " ") +
				" Reverting the change on " + words + " does not help: the commit must leave " + words + "'s history."
		}
	}
	if cause == "" && reviewed != landed {
		cause = "Applied to " + words + ", its commits would not make exactly the reviewed change, for example because " + words + " already has part of it."
	}
	if cause == "" {
		return nil
	}
	return &isolatedChangedError{ui.CommandFailed("Fork "+name+"'s reviewed change would land changed on "+words,
		cause+" Nothing was merged. It is an isolated fork: nothing of "+words+" may enter its box later, so no agent can rebase it and have it reviewed again.",
		[2]string{"Change " + words + " until the fork's commits apply as reviewed, then merge again:", "coop fork merge " + name},
		[2]string{"Or discard its work and start a new isolated fork from " + words + ":", "coop fork rm " + name + " --force"})}
}

// isolatedChangedError is isolatedLandedAsReviewed's refusal that names the same two ways out as an
// isolated conflict, which the merge records for coop fork ls. The refusal of a replay onto the very
// tree the commits were reviewed on, and a check that could not run, are not one.
type isolatedChangedError struct{ refusal error }

func (e *isolatedChangedError) Error() string { return e.refusal.Error() }

// Unwrap is the refusal itself, so it prints as every other refusal does.
func (e *isolatedChangedError) Unwrap() error { return e.refusal }

func isolatedRefusal(headline, why, action string) *ui.UsageError {
	return ui.CommandFailed(headline, why+"\n--force cannot bypass this check.", [2]string{"", action})
}

func nestedSourcesRefusal(path string) *ui.UsageError {
	return isolatedRefusal(fmt.Sprintf("The fork changes %q, which co:op will not merge", path),
		"co:op does not merge changes to submodules or nested Git repositories, because they decide what git submodule update fetches.", changeInYourCheckout)
}

// Scan every reachable incoming commit, including add-then-remove attacks. A
// terminal diff cannot grant permission to import unsafe intermediate history.
func validateIsolatedHistory(repo, authority, upstream, head string) error {
	shadowed := box.NewShadowDecider(authority)
	surfaces := configuredSurfaces(authority)
	// One rev-list names every incoming commit with its parents, and each commit's tree is listed once
	// with its sizes: a commit whose first parent is the commit before it compares against the tree
	// already listed. File contents come through one cat-file, started at the first file read.
	history, err := observed(repo, "rev-list", "--reverse", "--parents", upstream+".."+head)
	if err != nil {
		return err
	}
	var blobs *forkspace.BlobReader
	defer func() {
		if blobs != nil {
			_ = blobs.Close()
		}
	}()
	// read is the content of a blob of at most isolatedFileLimit bytes, less one final newline: the
	// one-shot read this replaces trimmed it, and the scan judges the same text it did.
	read := func(object string) (string, error) {
		if blobs == nil {
			var err error
			if blobs, err = forkspace.ObserveBlobs(context.Background(), repo); err != nil {
				return "", err
			}
		}
		data, err := blobs.Read(object, isolatedFileLimit)
		return strings.TrimSuffix(string(data), "\n"), err
	}
	var previousCommit string
	var previousTree []isolatedTreeEntry
	for _, line := range strings.Split(history, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		commit := fields[0]
		after, err := isolatedSizedTree(repo, commit)
		if err != nil {
			return err
		}
		if len(fields) < 2 {
			return errors.New("isolated incoming history has no qualified parent")
		}
		before := previousTree
		if fields[1] != previousCommit {
			if before, err = isolatedSizedTree(repo, fields[1]); err != nil {
				return err
			}
		}
		previousCommit, previousTree = commit, after
		old := map[string]isolatedTreeEntry{}
		for _, entry := range before {
			old[entry.path] = entry
		}
		for _, entry := range after {
			previous, present := old[entry.path]
			delete(old, entry.path)
			if present && previous == entry {
				continue
			}
			if entry.mode == "160000" || previous.mode == "160000" || filepath.Base(hostsurface.Key(entry.path)) == ".gitmodules" {
				return nestedSourcesRefusal(entry.path)
			}
			if reason, automatic := surfaces.Classify("M", entry.path); automatic {
				return isolatedRefusal(fmt.Sprintf("The fork changes %q, which co:op will not merge", entry.path), reason, changeInYourCheckout)
			}
			if err := isolatedPolicyPath(authority, entry.path); err != nil {
				return err
			}
			hidden, err := shadowed(hostsurface.Key(entry.path))
			if err != nil {
				return isolatedRefusal(fmt.Sprintf("co:op cannot check the fork's change to %q", entry.path), err.Error(),
					"Remove it if you did not create it, or make it a readable regular file of at most 1 MiB, then merge again.")
			}
			if hidden {
				return isolatedRefusal(fmt.Sprintf("The fork adds %q, a file co:op hides from boxes", entry.path),
					"Its name matches a secret or a .coopignore rule, and co:op will not merge a secret from an isolated fork.",
					"Remove it from the fork's commits.")
			}
			if entry.size < 0 {
				return fmt.Errorf("read the size of %q from the fork", entry.path)
			}
			if entry.size > isolatedFileLimit {
				return isolatedRefusal(fmt.Sprintf("The fork adds %q, a file over 5 MiB", entry.path),
					"co:op reads every file it merges from an isolated fork, and 5 MiB is the most it reads.",
					"Keep it out of the fork's commits and add it in your own checkout.")
			}
			content, err := read(entry.object)
			if err != nil {
				return err
			}
			if filepath.Base(hostsurface.Key(entry.path)) == "package.json" {
				if entry.mode == "120000" || !json.Valid([]byte(content)) {
					return isolatedRefusal(fmt.Sprintf("co:op cannot read the scripts in %q", entry.path),
						"It is a link or is not valid JSON, so co:op cannot tell whether npm would run new commands on install.",
						"Make it a regular, valid package.json, or leave it out of the fork's commits.")
				}
				oldContent := ""
				if present && previous.mode != "120000" {
					if previous.size < 0 || previous.size > isolatedFileLimit {
						return errors.New("previous package lifecycle scripts are uninspectable")
					}
					var err error
					if oldContent, err = read(previous.object); err != nil {
						return err
					}
				}
				if script := changedLifecycleScript(oldContent, content); script != "" {
					return isolatedRefusal(fmt.Sprintf("The fork adds or changes the %s script in %q", script, entry.path),
						"npm runs it by itself when someone runs npm install.", changeInYourCheckout)
				}
			}
			if strings.IndexByte(content, 0) < 0 {
				if adds, err := commitAddsCredential(repo, previous, present, entry, content); err != nil {
					return err
				} else if adds {
					return isolatedRefusal(fmt.Sprintf("The fork adds what looks like a credential to %q", entry.path),
						"co:op will not merge a possible secret from an isolated fork. Deleting it in a later commit does not help, because co:op reads every commit.",
						"Rewrite the fork's commits so none adds it, then merge again.")
				}
			}
		}
		for _, entry := range old {
			if entry.mode == "160000" || filepath.Base(hostsurface.Key(entry.path)) == ".gitmodules" {
				return nestedSourcesRefusal(entry.path)
			}
			if box.IsCoopignoreName(filepath.Base(hostsurface.Key(entry.path))) {
				return coopignoreRefusal(entry.path)
			}
		}
	}
	return nil
}

// isolatedPolicyPath refuses the paths an ordinary merge holds for --force (PolicyScan), which an
// isolated merge never forces: a .coopignore, which decides what every later box is shown, and a
// task in the host's queue, which a later loop would run as ready work.
func isolatedPolicyPath(authority, path string) error {
	if box.IsCoopignoreName(filepath.Base(hostsurface.Key(path))) {
		return coopignoreRefusal(path)
	}
	if queue := forkTaskQueuePath(authority, path); queue != "" {
		return isolatedRefusal(fmt.Sprintf("The fork adds or changes the task %q", path),
			"Tasks come from your "+queue+" queue, never from a fork: a later loop would run this one as ready work.",
			"Remove it from the fork's commits and add the task in your own checkout.")
	}
	return nil
}

func coopignoreRefusal(path string) error {
	return isolatedRefusal(fmt.Sprintf("The fork changes %q, which co:op will not merge", path),
		"A .coopignore decides what every later box is shown.", changeInYourCheckout)
}

// commitAddsCredential reports whether a finding in content, the commit's version of entry, sits on
// a line the commit adds: any line of a file it adds, else a line its diff from previous adds. A
// credential the previous version held is the parent's, or an earlier incoming commit added it and
// was judged for it.
func commitAddsCredential(repo string, previous isolatedTreeEntry, present bool, entry isolatedTreeEntry, content string) (bool, error) {
	findings := box.ScanSecrets(content)
	if len(findings) == 0 {
		return false, nil
	}
	added := gitdiff.LineRanges{{1, math.MaxInt}}
	if present {
		patch, err := observed(repo, "diff", "-U0", "--no-color", previous.object, entry.object)
		if err == nil {
			added, err = gitdiff.AddedLines(patch)
		}
		if err != nil {
			return false, fmt.Errorf("isolated publication cannot read the changes to %q: %w", entry.path, err)
		}
	}
	for _, finding := range findings {
		if added.Contains(finding.Line) {
			return true, nil
		}
	}
	return false, nil
}

// gateIsolatedCandidate runs the project's checks on a private copy of the candidate. The run comes
// back with errIsolatedGateRed too, so a review can report each check.
func (c *Control) gateIsolatedCandidate(repo string, plan gatePlan, candidate isolatedCandidate, review bool) (run checkRun, err error) {
	if plan.image == "" {
		return checkRun{}, nil
	}
	ctx := context.Background()
	gate, err := box.NewGateCheckout(c.cfg, repo, forkspace.Workspace(repo, candidate.identity.Name), candidate.dir, func(dir string) error {
		return candidate.checkout(ctx, repo, dir, "candidate")
	})
	if err != nil {
		return checkRun{}, err
	}
	subject := checkSubject{gate: gate, fork: candidate.identity.Name, commit: candidate.sourceHead, base: candidate.parent.Head, isolated: candidate.identity, tree: candidate.tree}
	defer func() {
		if cleanupErr := gate.Close(); cleanupErr != nil {
			// A red check alone can be a JSON review. A cleanup failure cannot.
			if errors.Is(err, errIsolatedGateRed) {
				err = errors.New(err.Error())
			}
			err = errors.Join(err, cleanupErr)
		}
		if len(run.results) == 0 {
			return
		}
		// The commands alone cannot establish that the checked tree survived.
		run.green = run.green && err == nil
		if recordErr := recordChecks(repo, review, candidate.parent.Head, subject, run); recordErr != nil {
			ui.Warn("Could not record this check run of fork %s: %v", subject.fork, recordErr)
		}
	}()
	dir := gate.Dir()
	base := forkspace.GitRefCommand(ctx, dir, "update-ref", "refs/coop/session-parent", candidate.parent.Head)
	base.Env = forkspace.IndependentGitEnv()
	if err := base.Run(); err != nil {
		return checkRun{}, err
	}
	run, err = c.runChecks(repo, dir, plan, review, repo, subject)
	if err != nil {
		return run, errors.Join(errors.New("isolated candidate gate failed; parent and model source unchanged"), err)
	}
	if !run.green {
		return run, fmt.Errorf("%w%s; parent and model source unchanged", errIsolatedGateRed, run.failedNote())
	}
	if err := gate.Validate(); err != nil {
		return run, err
	}
	inspection := checkoutInspection{remaining: 1024, disposable: true}
	state, err := inspection.capture(dir, false, 0, candidate.head)
	if err != nil || state.Head != candidate.head || state.Tree != candidate.tree {
		return run, errors.Join(errors.New("isolated gate changed the checked candidate; approval refused"), err)
	}
	return run, candidate.validateSource(repo)
}

// errIsolatedGateRed is an isolated candidate whose checks ran and failed, as opposed to checks
// that could not run. gateIsolatedCandidate wraps it with the failed checks' names.
var errIsolatedGateRed = errors.New("isolated candidate gate failed")

// mkdirStateTemp makes a new owner-only folder in the fork records through that folder's own
// handle, never by name, and returns its path.
// The fork's lifecycle lock file, which the caller holds, keeps the records folder non-empty, so no
// release removes it (pruneEmptyStateFolders) before the file is made.
func mkdirStateTemp(repo, prefix string) (string, error) {
	state, err := forkspace.OpenStateRoot(repo, "", true)
	if err != nil {
		return "", err
	}
	defer state.Close()
	name, err := forkspace.MkdirTempIn(state, prefix)
	if err != nil {
		return "", err
	}
	return filepath.Join(forkspace.StateDir(repo), name), nil
}

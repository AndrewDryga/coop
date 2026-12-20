package forkctl

import (
	"errors"
	"fmt"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// RefuseShallowFork refuses a fork whose repository is shallow. A shallow file, which the box can
// write, makes git treat the commit it names as a root: a rebase replays that commit as if it were
// new, and every ancestry answer git gives reads a cut history. The audits refuse one the same way.
//
// A fork of a shallow clone is shallow from the start, and its shallow file stands in for commits
// it does not have: deleting the file, or a line of it, leaves a history git cannot read. Nothing
// fetches the rest into the fork: a person's fetch there runs the remote.<name>.uploadpack,
// core.gitProxy, core.askPass and credential.helper its agent writes, and a fetch through the
// trusted view unlinks the view's shallow file, not the fork's. So the way on is a new fork made
// from a checkout with the full history.
func RefuseShallowFork(ws, name string) error {
	shallow, err := forkspace.GitOutErr(ws, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return fmt.Errorf("fork %s: could not tell whether its repository is shallow: %w", name, err)
	}
	if shallow == "false" {
		return nil
	}
	return ui.CommandFailed("Fork "+name+"'s repository is shallow",
		"It was made from a shallow clone, or something wrote a shallow file into it. Git treats a commit its shallow file names as having no parents, so co:op cannot tell what the fork's commits change, and neither merges nor reviews it.",
		[2]string{"Fetch the full history into your checkout, if it is shallow too:", "git fetch --unshallow"},
		[2]string{"", "Then start a new fork from your checkout, or from a full clone if the fetch leaves it shallow."},
		[2]string{"Its commits stay in fork " + name + ". Copy one to your branch, in your checkout:", "git cherry-pick <commit>"},
		[2]string{"Or discard its work:", "coop fork rm " + name + " --force"})
}

// isolatedShallowRefusal is err, or, when the parent checkout or the fork is shallow, the refusal
// that says so: Coop reads every commit it merges or reviews from an isolated fork, and a shallow
// clone lacks the oldest. It changes only what the refusal says.
func isolatedShallowRefusal(repo, ws, name string, err error) error {
	var refusal *ui.UsageError
	if err == nil || errors.As(err, &refusal) || (!tasks.ShallowCheckout(repo) && !tasks.ShallowCheckout(ws)) {
		return err
	}
	return ui.CommandFailed("co:op cannot read fork "+name+"'s whole history",
		"Your checkout is a shallow clone, or the fork made from one is, and co:op reads every commit it merges or reviews from an isolated fork. Nothing was merged. An isolated fork has no origin to fetch the rest from.",
		[2]string{"Fetch the full history into your checkout:", "git fetch --unshallow"},
		[2]string{"Then discard this fork and start a new isolated fork from it:", "coop fork rm " + name + " --force"})
}

// landRefusal is a land the checks stopped after the rebase: err says why, and again says the
// refusal records a rebase request for cause (a tasks.RebaseCause value): the reviewed change must be
// rebased onto the branch and reviewed in full before it can land, or, for a skipped commit, a person
// decides.
type landRefusal struct {
	err   error
	again bool
	cause string
}

// landedAsReviewed checks that the rebase lands the branch plus exactly the reviewed change. When
// the branch has nothing the reviewed commits lack (decided from raw objects, never git's view of the
// fork), the landed tree must be the reviewed tree. When the branch moved, the landed change, from
// the branch to the rebased head, must make the same line edits as the reviewed change, from where
// the reviewed commits start to the reviewed head. A rebase skips a commit whose patch the branch
// already has, so reviewed commits that remove a line and then add it back, on a branch that also
// removed it, land the line though the reviewed change never touches it.
func landedAsReviewed(ws, name, branch string, intent landIntent) *landRefusal {
	parent, candidate := intent.ParentBefore, intent.Candidate
	unverifiable := func(err error) *landRefusal {
		return &landRefusal{err: fmt.Errorf("%s: could not check that the rebase lands exactly the reviewed change: %w; nothing merged and the reviewed commit is back", name, err)}
	}
	unmoved, err := tasks.InRawHistory(ws, parent, candidate.Head)
	if err != nil {
		return unverifiable(err)
	}
	if unmoved {
		if intent.RebasedTree == candidate.Tree {
			return nil
		}
		return &landRefusal{err: fmt.Errorf("%s: its rebase onto %s changed the reviewed tree %s to %s although %s had nothing new, so it would land content no review saw; nothing merged and the reviewed commit is back. Discard its work and return its tasks to the queue: coop fork rm %s --force",
			name, branch, candidate.Tree[:12], intent.RebasedTree[:12], branch, name)}
	}
	// The reviewed commits start above any copies of the branch's own commits that the fork still
	// holds from before the branch's commits were rewritten. The rebase replayed only the commits
	// above them (rebaseForkOntoParent reads the same base), so no copy is in what it made.
	base, copies, err := tasks.ForkOwnBase(ws, parent, candidate.Head, candidate.TaskIDs())
	if err != nil {
		return unverifiable(err)
	}
	reviewed, err := lineEdits(ws, base, candidate.Head)
	if err != nil {
		return unverifiable(err)
	}
	landed, err := lineEdits(ws, parent, intent.RebasedHead)
	if err != nil {
		return unverifiable(err)
	}
	// A skipped commit bound to a task leaves that task without a commit of its own, even when the
	// line edits still match (the parent has both a change and its undoing). A rebase pass would skip
	// it again, or keep it empty, which review rightly fails, so this stops for a person. A rebase
	// only drops commits, so the bindings need reading only when it dropped some.
	dropped, err := rebaseDroppedCommits(ws, parent, intent.RebasedHead, base, candidate.Head)
	if err != nil {
		return unverifiable(err)
	}
	// With copies set aside the bindings are always compared: a count that happens to match proves
	// nothing about which commits the rebase kept.
	if dropped || copies > 0 {
		problems, err := tasks.CopiedBindingProblems(ws, base, candidate.Head, parent, intent.RebasedHead)
		if err != nil {
			return unverifiable(err)
		}
		if len(problems) > 0 {
			return &landRefusal{again: true, cause: tasks.RebaseCauseSkipped, err: skippedCommitError(ws, name, branch, strings.Join(problems, " "), " Nothing was merged.", "")}
		}
	}
	if reviewed == landed {
		return nil
	}
	return &landRefusal{again: true, cause: tasks.RebaseCauseChanged, err: ui.CommandFailed("Fork "+name+"'s reviewed change would land changed on "+parentBranchWords(branch),
		"Rebased onto "+parentBranchWords(branch)+", its commits would not land exactly the reviewed change, for example because "+
			parentBranchWords(branch)+" already has part of it. Nothing was merged. The fork's loop rebases them onto "+
			parentBranchWords(branch)+" and the result is reviewed again before it can merge.",
		[2]string{"Rebase and review:", "coop fork " + name + " --loop"},
		[2]string{"Then merge it:", "coop fork merge " + name},
		[2]string{"Or discard its work:", "coop fork rm " + name + " --force"})}
}

// rebaseDroppedCommits says the rebase of base..head onto parent, which made rebased, left fewer
// commits than it started with. A count git cannot give is an error, never "none dropped": the
// caller refuses rather than skip the binding check.
func rebaseDroppedCommits(ws, parent, rebased, base, head string) (bool, error) {
	count := func(from, to string) (string, error) {
		out, err := forkspace.GitOutErr(ws, "rev-list", "--count", from+".."+to)
		if err == nil && out == "" {
			err = fmt.Errorf("git rev-list --count %s..%s printed nothing", from, to)
		}
		return out, err
	}
	after, err := count(parent, rebased)
	if err != nil {
		return false, err
	}
	before, err := count(base, head)
	if err != nil {
		return false, err
	}
	return after != before, nil
}

// skippedCommitError is the one refusal of reviewed commits one of which the parent branch already
// has, bound to a task: rebased there, the commit drops out and its task keeps no commit of its own.
// Coop lands only each task's reviewed commits, and a rebase cannot keep that one, so the fork's
// loop does not try; merge, loop and ls all send the person to the same two ways on. detail names
// the commits or bindings, "" when unknown; tail says what did not happen. back is the reviewed
// commit when the fork's branch is no longer on it, "" when it is.
func skippedCommitError(ws, name, branch, detail, tail, back string) error {
	words := parentBranchWords(branch)
	// "History", not the branch: a commit a later one reverted still counts, and git matches changes
	// ignoring whitespace, so the branch's files may differ from the fork's.
	cause := words + "'s history already has the change of one of the fork's reviewed commits that belongs to a task (git ignores whitespace when it matches changes), so a rebase onto " +
		words + " skips that commit and its task is left without a commit of its own."
	if detail != "" {
		cause += " " + detail
	}
	// A revert does not help: git rebase skips a commit whose change is anywhere in the branch's
	// history since the fork started, even one a later commit reverted.
	cause += " co:op merges only each task's own reviewed commits, so no rebase or review can fix this, and reverting the change on " +
		words + " does not either: a rebase still skips the commit." + tail
	// The second way out is a sentence on its own row, and the go-back command too: as a label they
	// would pad every command past 200 columns, and the command already carries a path and a full SHA.
	rows := [][2]string{{"Discard its work and return its tasks to the queue:", "coop fork rm " + name + " --force"}}
	if back == "" {
		rows = append(rows, [2]string{"", "Or remove " + words + "'s commit with that change from its history."})
	} else {
		rows = append(rows,
			[2]string{"", GoBackLabel(ws, "Or remove "+words+"'s commit with that change from its history and go back to the reviewed commit:")},
			[2]string{"", GoBackCommand(ws, "reset", "--hard", back)}, ForkGitDrivers)
	}
	rows = append(rows, [2]string{"Then merge again:", "coop fork merge " + name})
	return ui.CommandFailed("Fork "+name+"'s reviewed commit is already in "+words+"'s history", cause, rows...)
}

// SkippedCommitError is the fork loop's refusal of reviewed commits one of which the parent branch
// rebase.Branch already has, bound to a task: before its rebase pass, when the open request says a
// merge found it (tail: no agent ran), or after the pass, when its rebase skipped such a commit
// (moved: the fork's branch is off the reviewed commit). shas names the skipped task commits; nil
// names them as git's own patch matching tells, for display only.
func SkippedCommitError(ws, name string, candidate tasks.ForkCandidate, rebase tasks.ForkCandidateRebase, shas []string, tail string, moved bool) error {
	back := ""
	if moved {
		back = candidate.Head
	}
	if shas == nil {
		shas = SkippedTaskCommits(ws, rebase.Onto, candidate.Head, candidate.TaskIDs())
	}
	return skippedCommitError(ws, name, rebase.Branch, skippedCommitsDetail(shas), tail, back)
}

// SkippedTaskCommits is SkippedCommits narrowed to the fork's own commits that carry a Coop-Task
// binding, read from raw objects: a skipped commit with no trailer costs no task its commit, and
// neither does the fork's copy of a commit the branch has rewritten (tasks.ForkOwnBase, for a fork
// that lands the tasks own).
func SkippedTaskCommits(ws, onto, head string, own []string) []string {
	from, _, err := tasks.ForkOwnBase(ws, onto, head, own)
	if err != nil {
		from = onto // every commit the branch lacks, as before
	}
	bound, err := tasks.TaskBoundCommits(ws, from, head, SkippedCommits(ws, onto, head))
	if err != nil {
		return nil
	}
	return bound
}

// SkippedCommits is the commits of head whose change onto already has, by git's own patch matching
// (`--cherry-mark`), the one a rebase uses to skip them; none when git cannot tell. It only chooses
// and words a refusal: what Coop refuses is decided from raw objects.
func SkippedCommits(ws, onto, head string) []string {
	out, err := forkspace.GitOutErr(ws, "rev-list", "--cherry-mark", "--right-only", "--no-merges", onto+"..."+head)
	if err != nil {
		return nil
	}
	var shas []string
	for _, line := range strings.Split(out, "\n") {
		if sha, ok := strings.CutPrefix(line, "="); ok && forkspace.ValidObjectID(sha) {
			shas = append(shas, sha)
		}
	}
	return shas
}

func skippedCommitsDetail(shas []string) string {
	short := make([]string, len(shas))
	for i, sha := range shas {
		short[i] = sha[:12]
	}
	switch len(short) {
	case 0:
		return ""
	case 1:
		return "Its commit " + short[0] + " is already there."
	}
	return "Its commits " + strings.Join(short, ", ") + " are already there."
}

// lineEdits is the change from one commit to another as its line edits alone: each file's removed
// and added lines in order, without line numbers or blob names, which a rebase onto a moved branch
// changes for an honest change too. No driver, text conversion or rename detection takes part.
func lineEdits(ws, from, to string) (string, error) {
	diff, err := forkspace.GitOutErr(ws, append(append([]string{"diff"}, tasks.LineEditArgs...), from, to)...)
	if err != nil {
		return "", err
	}
	var kept []string
	for _, line := range strings.Split(diff, "\n") {
		if tasks.LineEditLine(line) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n"), nil
}

// ownCommitsFrom is the commit under a reviewed candidate's own commits, for a rebase onto onto:
// above its copies of commits the branch has rewritten (tasks.ForkOwnBase), which are not its own.
// The branch holds those tasks' commits, and a rebase rightly leaves the copies out. When that
// cannot be told it is onto itself, which counts every commit the branch lacks, as before.
func ownCommitsFrom(ws string, candidate tasks.ForkCandidate, onto string) string {
	from, _, err := tasks.ForkOwnBase(ws, onto, candidate.Head, candidate.TaskIDs())
	if err != nil {
		return onto
	}
	return from
}

// ownBindingProblems is tasks.CopiedBindingProblems for a reviewed candidate rebased onto onto,
// which made after: the bindings of the candidate's own commits against those the rebase left.
func ownBindingProblems(ws string, candidate tasks.ForkCandidate, onto, after string) ([]string, error) {
	return tasks.CopiedBindingProblems(ws, ownCommitsFrom(ws, candidate, onto), candidate.Head, onto, after)
}

// OwnRebaseProblems is what the fork's loop checks after its rebase pass: ownBindingProblems, and
// with them the fork's own skipped commits whose task the rebase left with fewer commits.
func OwnRebaseProblems(ws string, candidate tasks.ForkCandidate, onto, after string) (problems, dropped []string, err error) {
	from := ownCommitsFrom(ws, candidate, onto)
	problems, err = tasks.CopiedBindingProblems(ws, from, candidate.Head, onto, after)
	if err != nil || len(problems) == 0 {
		return problems, nil, err
	}
	dropped, err = tasks.CopiedDroppedTaskCommits(ws, from, candidate.Head, onto, after, SkippedCommits(ws, onto, candidate.Head))
	return problems, dropped, err
}

package tasks

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// ErrUnacceptedAdvance says that the project got a commit no accepted task explains, as when a
// person commits. A history or receipt that cannot be read is not this.
var ErrUnacceptedAdvance = errors.New("no-change completion changed Git history without other-task acceptance")

// NoChangeCompletionAuthority is host evidence for work that landed while a task waited.
// LoopCommits records exact bindings accepted by this controller, never worker-reported IDs.
type NoChangeCompletionAuthority struct {
	QueueRoots  []string
	LoopCommits map[string]string
}

// RecordLoopCommit runs only after the loop's completion audit and receipt succeeded.
func (a NoChangeCompletionAuthority) RecordLoopCommit(repo, head, id string) error {
	bindings, ok := rawTaskBindings(repo, head)
	if !ok || len(bindings[id]) != 1 {
		return fmt.Errorf("record accepted commit for task %s: history has no unique binding", id)
	}
	a.LoopCommits[id] = bindings[id][0]
	return nil
}

// UncommittedCompletionCanRetry admits only a genuine no-change attempt. Advancing the base
// after an unbound code commit would hide its diff from the next attempt's gate/signoff audit.
// A raw walk also prevents a graft, shallow boundary, or replacement from hiding an old binding.
func UncommittedCompletionCanRetry(repo, base, head, id string, baseline *CheckoutSnapshot, authority NoChangeCompletionAuthority) bool {
	return noChangeCompletion(repo, base, head, id, baseline, authority, false) == nil
}

// NoChangeCompletionAllowed proves that a no-change conclusion did not smuggle code or history
// changes into completion. Pre-existing unrelated checkout state is allowed when unchanged — which
// means UNCHANGED IN CONTENT: baseline is a CheckoutSnapshot, not a status listing, because an
// agent that inherits a dirty file can rewrite it without moving a single status label.
//
// A task that already has its one commit may close this way too, when that commit was in history
// before the attempt and is not HEAD: nothing else can close it without a person, since a new
// binding would be a second one and amending an older commit rewrites the branch. The loop records
// such a close for the final review, as it does implemented work, so a commit nobody reviewed is
// not closed unseen. Two cases keep their own way on: a binding at HEAD closes by crash recovery's
// amend, and a task a final review holds closes under that review's authority.
func NoChangeCompletionAllowed(repo, base, head, id string, baseline *CheckoutSnapshot, authority NoChangeCompletionAuthority) error {
	return noChangeCompletion(repo, base, head, id, baseline, authority, true)
}

// noChangeCompletion is NoChangeCompletionAllowed. Without bound it refuses every task that has a
// binding, which is what a retry of a refused ordinary completion needs: that retry moves the
// attempt's base, and a binding means there is work the next attempt must not lose sight of.
func noChangeCompletion(repo, base, head, id string, baseline *CheckoutSnapshot, authority NoChangeCompletionAuthority, bound bool) error {
	if base == "" || baseline == nil || baseline.head != base {
		return errors.New("no-change completion has no matching first-attempt baseline")
	}
	commits, err := rawReachableAuditCommits(repo, head)
	if err != nil {
		return fmt.Errorf("inspect no-change history: %w", err)
	}
	var bindings []string
	for _, commit := range commits {
		if commit.taskBindingInvalid {
			return errors.New("no-change completion found invalid task history")
		}
		for _, value := range commit.taskValues {
			if value == id || strings.HasPrefix(value, id+" ") || strings.HasPrefix(value, id+"\t") {
				bindings = append(bindings, commit.sha)
			}
		}
	}
	if len(bindings) > 0 {
		if err := boundNoChangeAllowed(repo, base, head, id, bindings, authority, bound); err != nil {
			return err
		}
	}
	if err := authority.checkAdvance(repo, base, head, commits, false); err != nil {
		return err
	}
	current, err := captureCheckoutSnapshot(repo, baseline)
	if err != nil {
		return fmt.Errorf("inspect no-change completion: %w", err)
	}
	if current.head != head {
		return errors.New("no-change completion HEAD moved while inspecting the checkout")
	}
	return baseline.unchangedExceptCommitted(repo, current)
}

// boundNoChangeAllowed judges a no-change close of a task whose history already binds it.
func boundNoChangeAllowed(repo, base, head, id string, bindings []string, authority NoChangeCompletionAuthority, bound bool) error {
	const normal = "close it with a normal completion, calling tasks_complete without outcome"
	if !bound || len(bindings) != 1 {
		return errors.New("task already has a commit binding, so outcome is refused: " + normal)
	}
	if bindings[0] == head {
		return errors.New("task's commit is HEAD, so outcome is refused: amend it with a Coop-Recovery trailer as crash recovery says, then " + normal)
	}
	if _, err := forkspace.GitOutErr(repo, "merge-base", "--is-ancestor", bindings[0], base); err != nil {
		// Git exits 1 for "not an ancestor"; anything else is a history it could not read.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return fmt.Errorf("compare task %s's commit with the attempt's start: %w", id, err)
		}
		return errors.New("task's commit was made during this attempt, so outcome is refused: " + normal)
	}
	// Every queue is asked: a review record of the same id in another queue refuses too, which is
	// the safe way to be wrong about two tasks sharing an id.
	for _, root := range authority.QueueRoots {
		if _, pending, err := readPendingReviewRecord(root, id); err != nil {
			return fmt.Errorf("read the review record of task %s: %w", id, err)
		} else if pending {
			return errors.New("a final review holds this task, so outcome is refused: " + normal)
		}
	}
	return nil
}

func (a NoChangeCompletionAuthority) acceptedCommits(repo string, candidates map[string]string) (map[string]string, error) {
	accepted := map[string]string{}
	seen := map[string]bool{}
	for _, root := range a.QueueRoots {
		items, err := ReadOpenTaskTree(root)
		if err != nil {
			return nil, fmt.Errorf("inspect accepted no-change tasks: %w", err)
		}
		for _, task := range items {
			if seen[task.ID] {
				delete(accepted, task.ID)
				continue
			}
			seen[task.ID] = true
			if task.State != StateDone {
				continue
			}
			receipt, valid, _ := inspectTaskCompletionReceipt(root, task)
			if !valid {
				continue
			}
			if commit := a.LoopCommits[task.ID]; commit != "" {
				accepted[task.ID] = commit
			} else if receipt.HostCommit != "" {
				accepted[task.ID] = receipt.HostCommit
			} else if sha := candidates[task.ID]; sha != "" && receipt.LoopDigest != "" && receipt.LoopDigest == acceptedAtHead(repo, sha, task.ID).digest() {
				accepted[task.ID] = sha
			}
		}
	}
	return accepted, nil
}

// CarrySigning is called only after the host successfully signs. Even there, retain the exact
// accepted identity unless the replacement keeps its tree, author and message unchanged.
func (a NoChangeCompletionAuthority) CarrySigning(repo, before, after string) (retErr error) {
	oldBindings, oldOK := rawTaskBindings(repo, before)
	newBindings, newOK := rawTaskBindings(repo, after)
	if !oldOK || !newOK {
		return errors.New("could not carry accepted task commits across host signing")
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, batch.close()) }()
	for id, accepted := range a.LoopCommits {
		old, next := oldBindings[id], newBindings[id]
		if len(old) != 1 || old[0] != accepted || len(next) != 1 || next[0] == accepted {
			continue
		}
		var pair [2]rawAuditCommit
		for i, sha := range []string{accepted, next[0]} {
			raw, err := batch.commit(sha)
			if err != nil {
				return err
			}
			pair[i], err = rawAuditCommitFromObject(sha, raw)
			if err != nil {
				return err
			}
		}
		oldCommit, newCommit := pair[0], pair[1]
		if oldCommit.tree != newCommit.tree || oldCommit.authorName != newCommit.authorName ||
			oldCommit.authorEmail != newCommit.authorEmail || oldCommit.authorDate != newCommit.authorDate ||
			oldCommit.commitMessage != newCommit.commitMessage {
			return fmt.Errorf("host signing changed accepted task %s", id)
		}
		a.LoopCommits[id] = next[0]
	}
	return nil
}

// RestoreRejectedNoChange moves a task whose no-change outcome the host refused back to in progress
// and records why: cause is NoChangeCompletionAllowed's refusal, such as the paths that changed. The
// note RestoreQueuedCompletion writes is for a missing commit, which a no-change outcome never needed.
func RestoreRejectedNoChange(task QueuedTask, outcome string, cause error) error {
	id := task.Item.ID
	if task.Item.State != StateInProgress {
		if err := MoveTaskDir(task.Root, task.Item, StateInProgress); err != nil {
			return fmt.Errorf("restore task %s: %w", id, err)
		}
	}
	dir := filepath.Join(task.Root, StateInProgress, id)
	note := fmt.Sprintf("outcome %s rejected because %s. A no-change outcome needs the uncommitted content and Git history this task's first attempt in the run started from, apart from other tasks' accepted commits; re-run `coop loop` to check the task again", outcome, cause)
	return errors.Join(
		AppendTaskLogStrict(dir, note),
		NormalizeTaskState(id, dir, "in progress — completion rejected", "re-run `coop loop` to check the task again", "the no-change outcome was rejected", "a no-change outcome needs the checkout and Git history its first attempt in the run started from"),
	)
}

// ParkUncommittedCompletion runs under the controller's existing task lease and ref window,
// after a repeated unchanged completion refusal. It never blesses the task's claimed completion.
func ParkUncommittedCompletion(task QueuedTask) error {
	id := task.Item.ID
	if task.Item.State != StateInProgress {
		return fmt.Errorf("park uncommitted task %s from %s: want in progress", id, StateLabel(task.Item.State))
	}
	metadata, err := snapshotTaskMetadata(task.Item.Dir, "decision.md", "log.md", "state.md")
	if err != nil {
		return fmt.Errorf("snapshot uncommitted task %s: %w", id, err)
	}
	if err := MoveTaskDir(task.Root, task.Item, StateBlocked); err != nil {
		return err
	}
	dir := filepath.Join(task.Root, StateBlocked, id)
	rollback := func(cause error) error {
		metadataErr := restoreTaskMetadata(dir, metadata)
		current := task.Item
		current.State, current.Dir = StateBlocked, dir
		return errors.Join(cause, metadataErr, renameTaskDir(task.Root, current, StateInProgress))
	}
	if previous := metadata["decision.md"]; previous.exists {
		if err := AppendTaskLogStrict(dir, "Previous decision before completion repair was exhausted:\n"+string(previous.body)); err != nil {
			return rollback(err)
		}
	}
	if err := WriteDecision(dir, id, Decision{
		Question: "Is this task already satisfied, or does it still need work?",
		Why:      "Two attempts claimed completion without a task-bound commit or an accepted no-change outcome. co:op found no new uncommitted work or unaccepted commits, preserved the task as unfinished and continued the queue.",
		Options: []string{
			"A — confirm an eligible no-change outcome: review the acceptance and required checks, then unblock for completion through tasks_complete with outcome, reason and evidence; create no commit.",
			"B — clarify unfinished implementation or missing acceptance: update the task and unblock it for another attempt.",
		},
		Recommendation: "Inspect the evidence in log.md. Choose A only when required checks passed and the recorded conclusion satisfies the task: already_satisfied for existing implementation, or could_not_reproduce/wont_fix for an investigation. Unfinished work, failed gates and unresolved human choices remain open.",
	}); err != nil {
		return rollback(err)
	}
	if err := AppendTaskLogStrict(dir, "host parked this task after two no-commit completion refusals; no completion was accepted, and no new uncommitted work or unaccepted commits remain since this task's first attempt"); err != nil {
		return rollback(err)
	}
	if err := NormalizeTaskState(id, dir, "blocked — completion needs clarification", "resolve decision.md, then explicitly unblock this task", "completion was refused twice without new uncommitted work or unaccepted commits", "this task is not complete; preserve its acceptance and required gates"); err != nil {
		return rollback(err)
	}
	return nil
}

// CheckAcceptedAdvance requires a unique binding and a verified completion
// receipt for every intervening commit, including any host signing rewrite.
func (authority NoChangeCompletionAuthority) CheckAcceptedAdvance(repo, base, head string) error {
	commits, err := rawReachableAuditCommits(repo, head)
	if err != nil {
		return err
	}
	return authority.checkAdvance(repo, base, head, commits, true)
}

func (authority NoChangeCompletionAuthority) checkAdvance(repo, base, head string, commits []rawReachableAuditCommit, preview bool) error {
	if base != head {
		rangeCommits, err := rawAuditCommitsBetween(repo, base, head)
		if err != nil {
			// The branch was rewritten: base is no longer below head, or Git already removed it.
			if _, missing := forkspace.GitOutErr(repo, "cat-file", "-e", base+"^{commit}"); missing != nil || errors.Is(err, errAuditBoundaryMissing) {
				return fmt.Errorf("%w: inspect no-change completion range: %w", ErrUnacceptedAdvance, err)
			}
			return fmt.Errorf("inspect no-change completion range: %w", err)
		}
		bindings := taskBindingsOf(commits)
		var candidates map[string]string
		if preview {
			candidates = map[string]string{}
			for _, commit := range rangeCommits {
				if len(commit.taskValues) == 1 {
					candidates[commit.taskValues[0]] = commit.sha
				}
			}
		}
		accepted, err := authority.acceptedCommits(repo, candidates)
		if err != nil {
			return err
		}
		for _, commit := range rangeCommits {
			if commit.taskBindingInvalid || len(commit.taskValues) != 1 ||
				len(bindings[commit.taskValues[0]]) != 1 || accepted[commit.taskValues[0]] != commit.sha {
				return fmt.Errorf("%w at %s", ErrUnacceptedAdvance, commit.sha)
			}
		}
	}
	return nil
}

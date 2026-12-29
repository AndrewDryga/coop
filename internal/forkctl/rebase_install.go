package forkctl

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// The record is host-owned and names objects, never a directory supplied
// by the resolver. Recovery needs neither a live box nor its private .git.
type rebaseInstall struct {
	Review                                  *tasks.ForkReviewUpdate `json:",omitempty"`
	Version                                 int
	Fork                                    forkspace.Identity
	Candidate, CandidateHead, CandidateTree string
	Requested                               time.Time
	Branch, Onto, Cause                     string
	Original                                isolatedParent
	Head, Tree                              string
	Phase, Request, Approval                string
}

func (i rebaseInstall) verify(repo string, controller forkspace.ExecutionRecord) error {
	id := i.Fork
	if err := forkspace.ValidateGenerationWorkspace(repo, id); err != nil {
		return err
	}
	if isolated, err := forkspace.IsolatedGeneration(repo, id); err != nil || isolated {
		return errors.Join(errors.New("private rebase requires an ordinary fork"), err)
	}
	if err := forkspace.RequireForkControllerLocked(repo, id, controller); err != nil {
		return err
	}
	if _, err := os.Lstat(landIntentPath(repo, id)); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(errors.New("cannot install a rebase during fork landing"), err)
	}
	if i.Review != nil {
		if i.Candidate != "" || i.Cause != "" || i.Onto != "" || i.Version != 1 {
			return errors.New("conflicting fork publication authority")
		}
		return i.Review.Check(repo, id, i.Head, false)
	}
	candidate, current, err := tasks.ReadForkCandidate(repo, id)
	if err != nil || !current || candidate.ID != i.Candidate || candidate.Head != i.CandidateHead || candidate.Tree != i.CandidateTree {
		return errors.Join(errors.New("fork candidate changed while resolving the rebase"), err)
	}
	request, current, err := tasks.ReadForkCandidateRebase(repo, id)
	if err != nil || !current || !request.RequestedAt().Equal(i.Requested) || request.Branch != i.Branch ||
		request.Onto != i.Onto || request.Cause != i.Cause || (i.Cause != tasks.RebaseCauseChanged && i.Cause != tasks.RebaseCauseConflict) {
		return errors.Join(errors.New("fork rebase request changed"), err)
	}
	return nil
}

func (i rebaseInstall) parentCurrent(repo string) error {
	if i.Review != nil {
		return nil // A fork review has no parent rebase target.
	}
	ref := "HEAD"
	if i.Branch != "HEAD" {
		ref = "refs/heads/" + i.Branch
	}
	if onto, err := observed(repo, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}"); err != nil || onto != i.Onto {
		return errors.Join(errors.New("parent moved during fork rebase"), err)
	}
	return nil
}

func newRebaseInstall(candidate tasks.ForkCandidate, request tasks.ForkCandidateRebase) rebaseInstall {
	return rebaseInstall{
		Version: 1, Fork: candidate.Fork, Candidate: candidate.ID, CandidateHead: candidate.Head, CandidateTree: candidate.Tree,
		Requested: request.RequestedAt(), Branch: request.Branch, Onto: request.Onto, Cause: request.Cause,
	}
}

// ErrRebaseWaiting means the controller has taken custody of the complete
// result. It is safe to retire the temporary working tree.
var ErrRebaseWaiting = errors.New("a private fork update changes files this computer can run")

// Keep an unmerged commit reachable during an arbitrarily long review.
// This ref never controls which commit is installed. Creation and removal
// are both conditional and cannot follow a redirected ref.
func (i rebaseInstall) pin(repo string, create bool) error {
	if nonce, err := hex.DecodeString(i.Request); err != nil || len(nonce) != 16 || !forkspace.ValidObjectID(i.Head) {
		return errors.New("invalid rebase pin")
	}
	ws := forkspace.Workspace(repo, i.Fork.Name)
	ref := i.recoveryRef()
	action := "delete"
	if create {
		action = "create"
	} else if _, err := observed(ws, "rev-parse", "--verify", "--quiet", ref); err != nil {
		// Only a successful installation releases this reference. Losing it
		// cannot affect publication, which used the journal's exact object.
		return nil
	}
	cmd := forkspace.GitRefCommand(context.Background(), ws, "update-ref", "--stdin")
	cmd.Env = forkspace.IndependentGitEnv()
	cmd.Stdin = strings.NewReader("option no-deref\n" + action + " " + ref + " " + i.Head + "\n")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("could not %s pending rebase ref %s: %w", action, ref, err)
	}
	return nil
}

func (i rebaseInstall) recoveryRef() string { return "refs/coop/rebase/" + i.Request }

// Cancelling before publication retires authorization, keeping the
// resolution available as ordinary Git data for recovery.
func (i rebaseInstall) cancel(repo, path string, reason error) error {
	if i.Review != nil && i.Review.Draft != "" {
		if err := i.Review.CancelWork(repo, i.Fork); err != nil && !errors.Is(err, tasks.ErrForkReviewStale) {
			return errors.Join(reason, err)
		}
	}
	if err := removeStateRecord(repo, path); err != nil {
		return errors.Join(reason, err)
	}
	if i.Approval != "" {
		reason = errors.Join(reason, box.ForgetRebaseDecision(repo, i.Approval))
	}
	return fmt.Errorf("%w. The resolution is saved in fork %s at %s (%s)", reason, i.Fork.Name, i.recoveryRef(), i.Head)
}

func (i rebaseInstall) workerTask() string {
	if i.Review != nil && i.Review.Draft != "" {
		return i.Review.Subject
	}
	return ""
}

func (i rebaseInstall) digest() string {
	if i.Review != nil {
		return i.Review.Digest
	}
	return ""
}

// InstallReview installs only an audited descendant of the assigned work.
// Acceptance of a Git update is separate from the review verdict.
func (c *Control) InstallReview(ctx context.Context, repo string, controller forkspace.ExecutionRecord, owner tasks.ForkTaskOwner, expected tasks.ForkReviewUpdate, plan tasks.PendingReviewPlan, before, source, head string) error {
	review, err := tasks.RequireForkReview(repo, owner.Fork, owner.AssignmentID, plan)
	switch expected.Audit {
	case "protected audit", "between audit":
		review.Audit = expected.Audit
	}
	if err != nil || review != expected {
		return errors.Join(errors.New("fork review changed while the reviewer was working"), err)
	}
	commits, err := tasks.ReviewCommits(source, plan.BaseHead, before, head, nil)
	if err != nil || len(commits) == 0 || commits[len(commits)-1] != head {
		return errors.Join(errors.New("invalid fork review history"), err)
	}
	i := rebaseInstall{Version: 1, Fork: owner.Fork, Review: &review}
	return c.installForkUpdate(ctx, repo, controller, i, before, source, head)
}

// InstallRebase is called only after the host has accepted the completed
// attempt and checked the rebase ancestry and task bindings. Transport one
// commit closure. Do not adopt box refs, settings, index or operation files.
func (c *Control) InstallRebase(ctx context.Context, repo string, controller forkspace.ExecutionRecord, candidate tasks.ForkCandidate, request tasks.ForkCandidateRebase, before, source, head string) error {
	return c.installForkUpdate(ctx, repo, controller, newRebaseInstall(candidate, request), before, source, head)
}

func (c *Control) installForkUpdate(ctx context.Context, repo string, controller forkspace.ExecutionRecord, i rebaseInstall, before, source, head string) error {
	id := i.Fork
	ws := forkspace.Workspace(repo, id.Name)
	unlock, err := forkspace.LockState(repo, id.Name)
	if err != nil {
		return err
	}
	defer unlock()
	var pending rebaseInstall
	path := forkspace.RebaseInstallPath(repo, id)
	if exists, err := readIsolatedRecord(path, &pending); err != nil || exists {
		return errors.Join(errors.New("an earlier rebase installation needs recovery"), err)
	}
	i.Head, i.Phase, i.Request = head, "prepared", randid.Hex(16)
	if err := i.verify(repo, controller); err != nil {
		return err
	}
	if err := i.parentCurrent(repo); err != nil {
		return err
	}
	if err := forkspace.RecordForkPointers(ctx, repo, id.Name, i.Onto); err != nil {
		return err
	}
	if err := forkspace.ValidateIndependentGit(source); err != nil {
		return err
	}
	if err := VerifyRebasedTree(source, id.Name, head); err != nil {
		return err
	}
	i.Tree, err = observed(source, "rev-parse", "--verify", head+"^{tree}")
	if err != nil || !forkspace.ValidObjectID(i.Tree) {
		return errors.Join(errors.New("invalid resolved tree"), err)
	}
	release, err := tasks.LockRefAuthority(c.cfg, ws)
	if err != nil {
		return err
	}
	defer release()
	i.Original, err = inspectRebase(ws, before)
	if err != nil || i.Original.Head != before || i.Original.Target != "refs/heads/"+id.Name {
		return errors.Join(errors.New("the fork changed during the rebase, keeping the resolution private"), err)
	}
	if err := forkspace.ImportIsolatedObjects(ctx, source, ws, head); err != nil {
		return err
	}
	if err := forkspace.CopyRebaseTargetLFS(ctx, ws, head, forkspace.OwnLFS(source), forkspace.ProjectLFS(repo)); err != nil {
		return err
	}
	if err := checkRebaseModules(ctx, ws, before, head); err != nil {
		return err
	}
	if err := checkIsolatedIntroductions(ws, source, before, head); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := i.parentCurrent(repo); err != nil {
		return err
	}
	review, err := box.ReviewForkUpdate(ctx, repo, id, before, head, i.Request, i.digest(), i.workerTask())
	if err != nil {
		return err
	}
	if review.Pending() {
		i.Phase = "waiting"
		i.Approval = review.Digest()
	}
	// An unchanged completion still needs a durable checkpoint for draft
	// retirement. It must never run a checkout or write a reflog entry.
	if i.workerTask() != "" && before == head {
		i.Phase = "moving"
	}
	if err := i.pin(repo, true); err != nil {
		return err
	}
	if err := writeIsolatedRecord(repo, path, i); err != nil {
		return errors.Join(err, i.pin(repo, false))
	}
	return i.advance(ctx, repo, controller)
}

// RecoverRebase runs before the loop reads any project input from the
// workspace. It never starts a second resolver on a partly installed tree.
func (c *Control) RecoverRebase(repo string, id forkspace.Identity, controller forkspace.ExecutionRecord) error {
	unlock, err := forkspace.LockState(repo, id.Name)
	if err != nil {
		return err
	}
	defer unlock()
	var i rebaseInstall
	if ok, err := readIsolatedRecord(forkspace.RebaseInstallPath(repo, id), &i); err != nil || !ok {
		return err
	}
	if i.Version != 1 || len(i.Request) != 32 || i.Fork != id || !forkspace.ValidObjectID(i.Head) || !forkspace.ValidObjectID(i.Tree) ||
		!forkspace.ValidObjectID(i.Original.Head) || i.Original.Target != "refs/heads/"+id.Name {
		return errors.New("invalid fork rebase installation record")
	}
	release, err := tasks.LockRefAuthority(c.cfg, forkspace.Workspace(repo, id.Name))
	if err != nil {
		return err
	}
	defer release()
	return i.advance(context.Background(), repo, controller)
}

// A two-tree checkout never recurses into a person's submodule. Refuse a
// changed populated child before touching the index or writing a journal.
func checkRebaseModules(ctx context.Context, ws, before, after string) error {
	return forkspace.VisitTreeDelta(ctx, ws, before, after, func(header, name string) error {
		if !strings.HasPrefix(header, "160000 ") {
			return nil
		}
		dir, err := forkspace.SubmoduleDirectory(ws, name)
		if err != nil {
			return err
		}
		file, err := os.Open(dir)
		if err != nil {
			return err
		}
		_, readErr := file.Readdirnames(1)
		if err := file.Close(); err != nil {
			return err
		}
		if readErr == io.EOF {
			return nil
		}
		return errors.Join(fmt.Errorf("the rebase changes populated submodule %q, kept its checkout in place", name), readErr)
	})
}

func inspectRebase(ws, expected string) (isolatedParent, error) {
	inspection := checkoutInspection{remaining: 1024, preview: true}
	return inspection.capture(ws, false, 0, expected)
}

// An interrupted checkout may have the new index before the ref moves.
// Resume only exact endpoints. After an attempted ref move, an old tip
// can be a deliberate rollback and must never trigger a second ref move.
func (i rebaseInstall) advance(ctx context.Context, repo string, controller forkspace.ExecutionRecord) error {
	if err := i.verify(repo, controller); err != nil {
		if i.Review != nil && i.Phase == "waiting" && errors.Is(err, tasks.ErrForkReviewStale) {
			return i.cancel(repo, forkspace.RebaseInstallPath(repo, i.Fork), err)
		}
		return err
	}
	ws := forkspace.Workspace(repo, i.Fork.Name)
	path := forkspace.RebaseInstallPath(repo, i.Fork)
	if err := forkspace.CheckGitPublication(ws); err != nil {
		return err
	}
	if tree, err := observed(ws, "rev-parse", "--verify", i.Head+"^{tree}"); err != nil || tree != i.Tree {
		return errors.Join(errors.New("rebased commit unavailable, kept the installation record"), err)
	}
	changed := errors.New("the fork changed while installing the rebase, kept the working files and installation record")
	original := i.Original
	matches := func(current isolatedParent) bool {
		return current.Head == original.Head && current.Repo == original.Repo &&
			current.Target == original.Target && slices.Equal(current.Metadata, original.Metadata)
	}
	// No tracked file has been written while waiting. Any change to the
	// fork or destination retires this request. A retry gets a fresh nonce.
	if i.Phase == "waiting" {
		if err := i.parentCurrent(repo); err != nil {
			return i.cancel(repo, path, err)
		}
		current, err := inspectRebase(ws, original.Head)
		if err != nil || !sameIsolatedParent(current, original) {
			return i.cancel(repo, path, errors.Join(errors.New("fork changed before approval, kept its working files"), err))
		}
		answer, err := box.RebaseDecision(ctx, repo, i.Fork, i.Approval)
		if err != nil {
			if errors.Is(err, box.ErrHostFilesChanged) && ctx.Err() == nil {
				return i.cancel(repo, path, err)
			}
			return err
		}
		switch answer {
		case "yes":
			i.Phase = "prepared"
			if err := writeIsolatedRecord(repo, path, i); err != nil {
				return err
			}
			if err := box.ForgetRebaseDecision(repo, i.Approval); err != nil {
				return err
			}
		case "no":
			return i.cancel(repo, path, errors.New("fork update declined, left the fork unchanged"))
		default:
			return fmt.Errorf("fork %s: %w. Run coop approve in the parent project, then resume the fork loop", i.Fork.Name, ErrRebaseWaiting)
		}
	}
	switch i.Phase {
	case "prepared":
		// Preparation can already have exchanged hydrated content for
		// its exact old LFS pointer. Inspect every tracked byte and the
		// index rather than trusting a clean-looking status.
		current, err := inspectRebase(ws, original.Head)
		if err == nil && matches(current) && current.Tree == original.Tree && current.Index == original.Index {
			if sameIsolatedParent(current, original) {
				if err := i.parentCurrent(repo); err != nil {
					return i.cancel(repo, path, err)
				}
			}
			review, err := box.ReviewForkUpdate(ctx, repo, i.Fork, original.Head, i.Head, i.Request, i.digest(), i.workerTask())
			if err != nil {
				return err
			}
			if review.Pending() != (i.Approval != "") || review.Pending() && review.Digest() != i.Approval {
				if sameIsolatedParent(current, original) {
					return i.cancel(repo, path, box.ErrHostFilesChanged)
				}
				return box.ErrHostFilesChanged
			}
			if err := checkRebaseModules(ctx, ws, original.Head, i.Head); err != nil {
				return err
			}
			if err := checkIsolatedIntroductions(ws, ws, original.Head, i.Head); err != nil {
				return err
			}
			if err := forkspace.PrepareIsolatedLFSCheckout(ctx, ws, original.Head, i.Head); err != nil {
				return err
			}
			if err := forkspace.CheckoutIsolatedTree(ctx, ws, original.Head, i.Head); err != nil {
				return err
			}
		}
		// Refuse any third endpoint before hydration. Once checkout has
		// started, finish the pinned fork transaction even if the parent
		// advanced. The next review still compares with that newer parent.
		checked, err := inspectRebase(ws, i.Head)
		if err != nil || !matches(checked) || checked.Tree != i.Tree {
			return errors.Join(changed, err)
		}
		if err := forkspace.PublishIsolatedLFS(ctx, ws, i.Head, forkspace.OwnLFS(ws), forkspace.ProjectLFS(repo)); err != nil {
			return err
		}
		if err := checkIsolatedRemovals(ws, original.Head, i.Head); err != nil {
			return err
		}
		if err := i.verify(repo, controller); err != nil {
			return err
		}
		if err := forkspace.CheckGitPublication(ws); err != nil {
			return err
		}
		checked, err = inspectRebase(ws, i.Head)
		if err != nil || !matches(checked) || checked.Tree != i.Tree {
			return errors.Join(changed, err)
		}
		i.Phase = "moving"
		if err := writeIsolatedRecord(repo, path, i); err != nil {
			return err
		}
		message := "co:op fork rebase"
		if i.Review != nil {
			message = "co:op fork review"
			if i.Review.Draft != "" {
				message = "co:op fork worker"
			}
		}
		cas := forkspace.GitRefCommand(ctx, ws, "update-ref", "-m", message, "--no-deref", original.Target, i.Head, original.Head)
		cas.Env = forkspace.IndependentGitEnv()
		if err := cas.Run(); err != nil {
			return fmt.Errorf("could not advance the fork after rebase: %w", err)
		}
	case "moving":
	default:
		return errors.New("invalid rebase installation phase")
	}
	if err := checkIsolatedRemovals(ws, original.Head, i.Head); err != nil {
		return err
	}
	if err := VerifyRebasedTree(ws, i.Fork.Name, i.Head); err != nil {
		return JoinForkErrors(changed, err)
	}
	return i.finish(repo, path)
}

func (i rebaseInstall) finish(repo, path string) error {
	if i.Review != nil {
		if err := i.finishReview(repo); err != nil {
			return err
		}
	}
	if err := removeStateRecord(repo, path); err != nil {
		return err
	}
	return i.pin(repo, false)
}

// RestoreRebaseBranch handles the detached checkout left by an old interrupted
// attempt. A native operation has an independent owner. Never replay its
// instructions or abort it on that person's behalf.
func (c *Control) RestoreRebaseBranch(repo string, controller forkspace.ExecutionRecord, candidate tasks.ForkCandidate, request tasks.ForkCandidateRebase, retry string) (bool, error) {
	id := candidate.Fork
	ws := forkspace.Workspace(repo, id.Name)
	if pending, err := forkspace.PendingBranchRebase(ws, id.Name); err != nil {
		return false, err
	} else if pending {
		return false, ui.CommandFailed("Fork "+id.Name+" has a rebase in progress",
			"Its files and index are unchanged. Stage only the resolved conflicts, then continue it.",
			[2]string{"Check the fork:", ForkGitCommand(ws, "status")},
			[2]string{"Continue the rebase:", ForkGitCommand(ws, "rebase", "--continue")}, ForkGitDrivers,
			[2]string{"Then run:", retry})
	}
	if leftoverRebaseState(ws) != "" {
		return false, errors.New("a host rebase is unfinished in the fork, resume the merge first")
	}
	if forkspace.GitOut(ws, "symbolic-ref", "--quiet", "HEAD") != "" {
		return false, nil
	}
	unlock, err := forkspace.LockState(repo, id.Name)
	if err != nil {
		return false, err
	}
	defer unlock()
	release, err := tasks.LockRefAuthority(c.cfg, ws)
	if err != nil {
		return false, err
	}
	defer release()
	i := newRebaseInstall(candidate, request)
	if err := i.verify(repo, controller); err != nil {
		return false, err
	}
	if err := i.parentCurrent(repo); err != nil {
		return false, err
	}
	if err := forkspace.RequireNoRebaseInstall(repo, id); err != nil {
		return false, err
	}
	if err := forkspace.CheckGitPublication(ws); err != nil {
		return false, err
	}
	ref := "refs/heads/" + id.Name
	ctx := context.Background()
	if used, err := forkspace.ReviewBranchInUse(ctx, ws, ref); err != nil || used {
		return false, errors.Join(errors.New("fork branch in use"), err)
	}
	inspection := checkoutInspection{remaining: 1024, preview: true}
	before, err := inspection.capture(ws, true, 0, request.Onto)
	if err != nil || before.Target != "" || before.Head != request.Onto || forkspace.GitOut(ws, "rev-parse", "--verify", ref) != candidate.Head {
		return false, errors.Join(errors.New("detached fork no longer matches its rebase request"), err)
	}
	if err := checkIsolatedIntroductions(ws, ws, request.Onto, candidate.Head); err != nil {
		return false, err
	}
	if _, err := forkGitOut(ws, "checkout", "--no-overwrite-ignore", "--no-guess", id.Name, "--"); err != nil {
		return false, err
	}
	if err := movedFiles(repo, ws, request.Onto, request.Onto, candidate.Head).restore(); err != nil {
		return false, err
	}
	return true, VerifyRebasedTree(ws, id.Name, candidate.Head)
}

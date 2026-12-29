package forkctl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	landIntentVersion = 1
	landIntentLimit   = 8 << 20

	landPreparing = "preparing"
	landRebased   = "rebased"
	landRestoring = "restoring"
	landApproved  = "approved"
	landLanded    = "landed"
)

type landIntent struct {
	Version      int                 `json:"version"`
	Candidate    tasks.ForkCandidate `json:"candidate"`
	ParentRef    string              `json:"parent_ref,omitempty"`
	ParentBefore string              `json:"parent_before"`
	RebasedHead  string              `json:"rebased_head,omitempty"`
	RebasedTree  string              `json:"rebased_tree,omitempty"`
	Phase        string              `json:"phase"`
	CreatedAt    time.Time           `json:"created_at"`
}

func landIntentPath(repo string, identity forkspace.Identity) string {
	return forkspace.LandIntentPath(repo, identity)
}

func validateLandIntent(intent landIntent) error {
	if intent.Version != landIntentVersion || !forkspace.ValidObjectID(intent.ParentBefore) || intent.CreatedAt.IsZero() {
		return errors.New("invalid fork land intent")
	}
	if err := tasks.ValidateForkCandidateRecord(intent.Candidate); err != nil {
		return fmt.Errorf("invalid candidate in fork land intent: %w", err)
	}
	switch intent.Phase {
	case landPreparing:
		if intent.RebasedHead != "" || intent.RebasedTree != "" {
			return errors.New("preparing land intent already has rebased identity")
		}
	case landRebased, landRestoring, landApproved, landLanded:
		if !forkspace.ValidObjectID(intent.RebasedHead) || !forkspace.ValidObjectID(intent.RebasedTree) {
			return errors.New("fork land intent is missing rebased identity")
		}
	default:
		return errors.New("invalid fork land intent phase")
	}
	return nil
}

// Stays bounded and no-follow, as every read of a record a box could once write.
func readLandIntent(repo string, identity forkspace.Identity) (landIntent, bool, error) {
	if err := forkspace.RequireNoRebaseInstall(repo, identity); err != nil {
		return landIntent{}, false, err
	}
	path := landIntentPath(repo, identity)
	data, err := forkspace.ReadRecord(path, "fork land intent", landIntentLimit)
	if errors.Is(err, os.ErrNotExist) {
		return landIntent{}, false, nil
	}
	if err != nil {
		return landIntent{}, false, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var intent landIntent
	if err := dec.Decode(&intent); err != nil {
		return landIntent{}, false, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return landIntent{}, false, errors.New("fork land intent contains multiple JSON values")
		}
		return landIntent{}, false, err
	}
	if err := validateLandIntent(intent); err != nil {
		return landIntent{}, false, err
	}
	if intent.Candidate.Fork != identity {
		return landIntent{}, false, errors.New("fork land intent belongs to another generation")
	}
	return intent, true, nil
}

// ForkHasPendingLand lets fresh/rm/session teardown refuse an exact generation whose Git/task
// transaction must be replayed by merge rather than discarded.
func ForkHasPendingLand(repo string, identity forkspace.Identity) (bool, error) {
	isolated, err := forkspace.IsolatedGeneration(repo, identity)
	if err != nil {
		return false, err
	}
	if isolated {
		_, ok, err := readIsolatedIntent(repo, identity)
		return ok, err
	}
	_, ok, err := readLandIntent(repo, identity)
	return ok, err
}

func writeLandIntent(repo string, intent landIntent) error {
	if err := validateLandIntent(intent); err != nil {
		return err
	}
	body, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	// Through the records folder's own handle, never by name.
	state, err := forkspace.OpenStateRoot(repo, "", true)
	if err != nil {
		return err
	}
	defer state.Close()
	tmp, name, err := forkspace.CreateTempIn(state, "."+intent.Candidate.Fork.Name+".land-")
	if err != nil {
		return err
	}
	defer state.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(body, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return state.Rename(name, filepath.Base(landIntentPath(repo, intent.Candidate.Fork)))
}

func removeLandIntent(repo string, intent landIntent) error {
	current, ok, err := readLandIntent(repo, intent.Candidate.Fork)
	if err != nil || !ok {
		return err
	}
	if current.Candidate.ID != intent.Candidate.ID || current.ParentBefore != intent.ParentBefore || current.ParentRef != intent.ParentRef {
		return errors.New("fork land intent changed before removal")
	}
	state, err := forkspace.OpenStateRoot(repo, "", false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer state.Close()
	if err := state.Remove(filepath.Base(landIntentPath(repo, intent.Candidate.Fork))); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// endGoneForkLandLocked ends the land journal of fork name, whose folder is gone, for coop fork rm:
// coop fork merge cannot replay it, as it rebases, fetches and reads the tasks' final files in that
// folder. When the parent holds the rebased commit, the fork's commits landed, and a review branch
// at that commit goes too, as the parent has it; the tasks' final files went with the folder, so
// the tasks are left to rm, which returns them to the queue with --force. Otherwise nothing of the
// fork landed, and a review branch with its commits stays for the owner to inspect. The caller
// holds the fork's lifecycle lock.
func endGoneForkLandLocked(repo, name string, identity forkspace.Identity) error {
	intent, ok, err := readLandIntent(repo, identity)
	if err != nil || !ok {
		return err
	}
	head := intent.RebasedHead
	landed := forkspace.ValidObjectID(head) && forkspace.GitRun(repo, "merge-base", "--is-ancestor", head, "HEAD") == nil
	if err := removeLandIntent(repo, intent); err != nil {
		return err
	}
	if !landed {
		ui.Note("Ended the interrupted merge of fork %s: nothing of it landed", name)
		return nil
	}
	review := "refs/heads/review/" + name
	if forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", review) == head {
		ctx := context.Background()
		busy, err := forkspace.ReviewBranchInUse(ctx, repo, review)
		if err != nil {
			return err
		}
		if !busy {
			err = forkspace.GitRefCommand(ctx, repo, "update-ref", "--no-deref", "-d", review, head).Run()
		}
		if err != nil {
			return fmt.Errorf("delete review/%s, which the project already holds: %w", name, err)
		}
	}
	ui.Note("Ended the interrupted merge of fork %s: its commits are already in the project", name)
	return nil
}

// A later empty commit or message amendment can have exactly the
// reviewed tree. Require the recorded parent and the same authors
// and messages in order. Re-signing may change commit IDs.
func interruptedRebaseMatches(repo, ws, name, head string, intent landIntent) bool {
	parent := intent.ParentBefore
	if head != parent {
		if ok, err := tasks.InRawHistory(ws, parent, head); err != nil || !ok {
			return false
		}
		if later, err := tasks.InRawHistory(ws, intent.Candidate.Head, head); err != nil || later {
			return false
		}
	}
	history := func(from, to string) ([]byte, error) {
		cmd, err := forkspace.GitCommand(context.Background(), ws, "log", "--no-patch", "--no-notes",
			"--no-show-signature", "--encoding=none", "--format=%an%x00%ae%x00%at%x00%B%x00", from+".."+to, "--")
		if err != nil {
			return nil, err
		}
		digest := sha256.New()
		cmd.Stdout = digest
		err = cmd.Run()
		return digest.Sum(nil), err
	}
	from, _, err := tasks.ForkOwnBase(ws, parent, intent.Candidate.Head, intent.Candidate.TaskIDs())
	if err != nil {
		return false
	}
	original, err := history(from, intent.Candidate.Head)
	if err != nil {
		return false
	}
	if after, err := history(parent, head); err != nil || !bytes.Equal(original, after) {
		return false
	}
	intent.RebasedHead = head
	intent.RebasedTree = forkspace.GitOut(ws, "rev-parse", "--verify", "HEAD^{tree}")
	return forkspace.ValidObjectID(intent.RebasedTree) && landedAsReviewed(ws, name, gitBranch(repo), intent) == nil
}

// Staging can already match the destination when a checkout stopped
// before installing all files. Inspect the working column separately.
func forkFilesMatchIndex(ctx context.Context, ws string) error {
	cmd, closeView, err := forkspace.ReviewStatusCommand(ctx, ws, forkspace.IndependentGitEnv(),
		"--no-renames", "--ignore-submodules=all", "--untracked-files=no")
	if err != nil {
		return err
	}
	defer closeView()
	return runTrackedStatus(ctx, ws, cmd, stagedOnly{})
}

// stagedOnly refuses a status entry whose file differs from the index.
type stagedOnly struct{}

func (stagedOnly) Write(row []byte) (int, error) {
	if len(row) < 4 || row[0] != '1' || row[3] != '.' {
		return 0, errors.New("the fork has uncommitted work")
	}
	return len(row), nil
}

// A failed gate can outlive a pause and a resolution in the fork. Only
// move between the two journaled trees. A retry may find either index
// with either tip, including an older Coop's ref-first restoration.
func restoreCandidateWorkspace(repo, ws, name string, intent landIntent) error {
	if err := forkspace.ValidateGenerationWorkspace(repo, intent.Candidate.Fork); err != nil {
		return err
	}
	if err := recoverInterruptedRebase(repo, ws, name); err != nil {
		return err
	}
	ref := "refs/heads/" + name
	head := forkspace.GitOut(ws, "rev-parse", "--verify", "HEAD")
	target := intent.Candidate.Head
	changed := forkStateError(ws, "Fork "+name+" changed during recovery", errors.New("its work was kept"))
	if !forkspace.ValidObjectID(head) || forkspace.GitOut(ws, "symbolic-ref", "--quiet", "HEAD") != ref {
		return changed
	}
	before := intent.RebasedHead
	if intent.Phase == landPreparing {
		// A crash after rebase but before saving its tip leaves no
		// second endpoint. Verify the reviewed delta before accepting it.
		if head == target {
			return requireTrackedClean(ws, name)
		}
		if !interruptedRebaseMatches(repo, ws, name, head, intent) {
			return changed
		}
		before = head
	}
	if head != before && head != target {
		return changed
	}
	ctx := context.Background()
	stagedAt := func(commit string) bool {
		_, err := forkspace.ObserveGit(ctx, ws, "diff-index", "--cached", "--quiet", "--no-ext-diff", "--no-textconv", commit, "--")
		return err == nil
	}
	if err := forkFilesMatchIndex(ctx, ws); err != nil {
		return JoinForkErrors(changed, err)
	}
	if !stagedAt(target) {
		if !stagedAt(before) {
			return changed
		}
		// It runs no filter, so it takes pointers, not the payloads the rebase left.
		if err := withPayloads(func(ctx context.Context) error {
			return forkspace.PrepareIsolatedLFSCheckout(ctx, ws, before, target)
		}); err != nil {
			return fmt.Errorf("%s: restore reviewed candidate after interrupted land: %w", name, err)
		}
		// The two-tree checkout also refuses to overwrite a new save
		// or an untracked file where the reviewed tree needs to write.
		if err := forkspace.CheckoutIsolatedTree(ctx, ws, before, target); err != nil {
			return fmt.Errorf("%s: restore reviewed candidate after interrupted land: %w", name, err)
		}
		if err := forkFilesMatchIndex(ctx, ws); err != nil {
			return JoinForkErrors(changed, err)
		}
	}
	if err := checkForkOperation(ws, name); err != nil {
		return err
	}
	if forkspace.GitOut(ws, "symbolic-ref", "--quiet", "HEAD") != ref || !stagedAt(target) {
		return changed
	}
	if err := forkspace.GitRefCommand(ctx, ws, "update-ref", ref, target, head).Run(); err != nil {
		return fmt.Errorf("%s: restore reviewed candidate after interrupted land: %w", name, err)
	}
	return movedFiles(repo, ws, intent.ParentBefore, before, target).restore()
}

// candidateWorkspaceIntact reports that an aborted rebase left the fork exactly on its reviewed
// candidate: on its own branch, at the candidate's commit and tree, with nothing uncommitted and no
// rebase state left behind.
func candidateWorkspaceIntact(ws, name string, candidate tasks.ForkCandidate) bool {
	return leftoverRebaseState(ws) == "" && untrustedRebaseState(ws) == "" &&
		forkspace.GitOut(ws, "symbolic-ref", "--quiet", "HEAD") == "refs/heads/"+name &&
		forkspace.GitOut(ws, "rev-parse", "HEAD") == candidate.Head &&
		forkspace.GitOut(ws, "rev-parse", "HEAD^{tree}") == candidate.Tree &&
		!gitDirty(ws)
}

func resetLandAfterParentAdvance(repo, ws, name string, intent landIntent, parentHead string) (landIntent, error) {
	if !forkspace.ValidObjectID(parentHead) {
		return intent, errors.New("parent has no exact HEAD for land retry")
	}
	if err := restoreCandidateWorkspace(repo, ws, name, intent); err != nil {
		return intent, err
	}
	intent.ParentBefore = parentHead
	intent.RebasedHead = ""
	intent.RebasedTree = ""
	intent.Phase = landPreparing
	if err := writeLandIntent(repo, intent); err != nil {
		return intent, err
	}
	return intent, nil
}

// finishRejectedTaskLand puts the reviewed candidate back after a gate that did not pass and retires
// the land journal. run is the red run, whose failed checks the refusal names, and gateErr is why a
// check's box never started, when that is what happened; a journal replayed after a crash has
// neither, only the red result it recorded.
func (c *Control) finishRejectedTaskLand(repo, ws, name string, intent landIntent, run checkRun, gateErr error) (landIntent, bool, error) {
	if err := restoreCandidateWorkspace(repo, ws, name, intent); err != nil {
		return intent, false, JoinForkErrors(fmt.Errorf("%s: gate failed on the rebased fork%s — parent untouched", name, run.failedNote()), gateErr, err)
	}
	if c.afterLandCandidateRestore != nil {
		if err := c.afterLandCandidateRestore(); err != nil {
			return intent, false, err
		}
	}
	if err := removeLandIntent(repo, intent); err != nil {
		return intent, false, err
	}
	if gateErr != nil {
		return intent, false, &gateStartError{name: name, cause: gateErr}
	}
	return intent, false, fmt.Errorf("%s: gate failed on the rebased fork%s — parent untouched; candidate restored", name, run.failedNote())
}

// An older journal only identifies a commit. Bind it once to the branch
// selected for this retry. Already landed work needs no new destination.
func (intent *landIntent) bindParent(repo, ref string) error {
	if ref == "" {
		var err error
		ref, err = mergeParentRef(repo)
		if err != nil {
			return err
		}
	}
	if intent.ParentRef != "" {
		return matchMergeParentRef(ref, intent.ParentRef)
	}
	intent.ParentRef = ref
	return writeLandIntent(repo, *intent)
}

func (c *Control) advanceTaskLand(repo, ws, name string, plan gatePlan, intent landIntent) (landIntent, bool, error) {
	if intent.Phase == landRestoring {
		return c.finishRejectedTaskLand(repo, ws, name, intent, checkRun{}, nil)
	}
	if intent.Phase != landLanded {
		if err := intent.bindParent(repo, plan.parentRef); err != nil {
			return intent, false, err
		}
	}
	if intent.Phase == landPreparing || intent.Phase == landRebased {
		if err := checkParentOperation(repo, intent.ParentRef, true); err != nil {
			return intent, false, err
		}
		// The merge gate mounts the real fork. Separate legacy objects
		// before changing its branch, including on a resumed land.
		if plan.image != "" {
			if err := forkspace.EnsurePrivateObjectsLocked(repo, intent.Candidate.Fork); err != nil {
				return intent, false, err
			}
		}
	}
	if intent.Phase == landPreparing {
		parentHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
		if parentHead == "" {
			return intent, false, errors.New("parent has no exact HEAD for task landing")
		}
		// An interrupted rebase belongs to the original parent. Retain
		// that endpoint until the reviewed branch is back in place.
		if head := forkspace.GitOut(ws, "rev-parse", "HEAD"); head != intent.Candidate.Head {
			if err := restoreCandidateWorkspace(repo, ws, name, intent); err != nil {
				return intent, false, err
			}
		}
		if parentHead != intent.ParentBefore {
			intent.ParentBefore = parentHead
			if err := writeLandIntent(repo, intent); err != nil {
				return intent, false, err
			}
		}
		// A box-written shallow file makes git treat a commit as a root: the rebase would replay it as
		// if new, and the checks below would read a cut history.
		if err := RefuseShallowFork(ws, name); err != nil {
			return intent, false, err
		}
		if err := c.rebaseForkOntoParent(repo, ws, name, intent.ParentBefore, &intent.Candidate); err != nil {
			var failed *rebaseFailedError
			if !errors.As(err, &failed) || !candidateWorkspaceIntact(ws, name, intent.Candidate) {
				return intent, false, err
			}
			// Git refused the rebase and it was aborted: nothing landed and the fork is back on its
			// reviewed commit, so the journal has nothing to replay. Retire it, as after a red gate, or a
			// rerun would only replay the same conflict and leave the fork "merging" for good.
			if err := removeLandIntent(repo, intent); err != nil {
				return intent, false, errors.Join(err, failed)
			}
			if len(failed.conflicts) == 0 {
				return intent, false, rebaseRefusedError(name, failed)
			}
			// A conflict is ordinary between parallel forks. The fork's loop rebases the work and
			// reviews the result as a new round; until then this reviewed round stays what may land.
			if err := tasks.RequestForkCandidateRebaseLocked(repo, intent.Candidate, failed.onto, failed.branch, tasks.RebaseCauseConflict); err != nil {
				return intent, false, errors.Join(err, failed)
			}
			conflict := candidateConflictError(name, failed)
			if plan.expected != nil {
				request, ok, err := tasks.ReadForkCandidateRebase(repo, intent.Candidate.Fork)
				if err != nil || !ok || request.Cause != tasks.RebaseCauseConflict || request.Onto != failed.onto || request.Branch != failed.branch {
					return intent, false, errors.Join(conflict, err)
				}
				return intent, false, &autoConflict{conflict, request}
			}
			return intent, false, conflict
		}
		intent.RebasedHead = forkspace.GitOut(ws, "rev-parse", "HEAD")
		intent.RebasedTree = forkspace.GitOut(ws, "rev-parse", "HEAD^{tree}")
		intent.Phase = landRebased
		if !forkspace.ValidObjectID(intent.RebasedHead) || !forkspace.ValidObjectID(intent.RebasedTree) {
			return intent, false, errors.New("rebased fork has no exact HEAD/tree")
		}
		if refusal := landedAsReviewed(ws, name, gitBranch(repo), intent); refusal != nil {
			intent.Phase = landRestoring
			if err := writeLandIntent(repo, intent); err != nil {
				return intent, false, err
			}
			if err := restoreCandidateWorkspace(repo, ws, name, intent); err != nil {
				return intent, false, err
			}
			if err := removeLandIntent(repo, intent); err != nil {
				return intent, false, err
			}
			if refusal.again {
				// What the rebase lands is not the branch plus the reviewed change, so the change itself
				// must be reviewed against the branch: a rebase onto it and a full review, as after a
				// conflict. A skipped task commit's request instead keeps loop and ls saying why not.
				if err := tasks.RequestForkCandidateRebaseLocked(repo, intent.Candidate, intent.ParentBefore, gitBranch(repo), refusal.cause); err != nil {
					return intent, false, errors.Join(err, refusal.err)
				}
			}
			return intent, false, refusal.err
		}
		// The reviewed commits now land exactly as reviewed, so an earlier land's request (a
		// conflict, a changed land, a skipped commit) no longer holds: a red gate from here leaves the
		// reviewed round to fix with new commits, not a stale refusal.
		if err := tasks.CloseForkCandidateRebaseLocked(repo, intent.Candidate); err != nil {
			return intent, false, err
		}
		if err := writeLandIntent(repo, intent); err != nil {
			return intent, false, err
		}
	}
	if intent.Phase == landRebased {
		if err := checkForkOperation(ws, name); err != nil {
			return intent, false, err
		}
		if forkspace.GitOut(ws, "rev-parse", "HEAD") != intent.RebasedHead || forkspace.GitOut(ws, "rev-parse", "HEAD^{tree}") != intent.RebasedTree {
			return intent, false, errors.New("rebased fork changed before its merge gate")
		}
		if plan.image != "" {
			run, gateErr := c.mergeChecks(repo, name, ws, intent.ParentBefore, intent.RebasedHead, plan)
			if errors.Is(gateErr, errMergeTreeChanged) {
				// A failed check still requires restoration. Record that
				// fact without touching an outside edit or paused Git operation.
				if run.rejected {
					intent.Phase = landRestoring
					if err := writeLandIntent(repo, intent); err != nil {
						return intent, false, errors.Join(gateErr, err)
					}
				}
				return intent, false, gateErr
			}
			if gateErr != nil || !run.green {
				intent.Phase = landRestoring
				if err := writeLandIntent(repo, intent); err != nil {
					return intent, false, err
				}
				return c.finishRejectedTaskLand(repo, ws, name, intent, run, gateErr)
			}
		} else {
			// A retry can arrive with checks disabled. That does not
			// settle a prior refusal caused by changes to the fork.
			if err := VerifyRebasedTree(ws, name, intent.RebasedHead); err != nil {
				return intent, false, err
			}
			c.noteUncommittedGate(repo, nil)
		}
		if err := checkForkOperation(ws, name); err != nil {
			return intent, false, err
		}
		intent.Phase = landApproved
		if err := writeLandIntent(repo, intent); err != nil {
			return intent, false, err
		}
	}
	if intent.Phase == landApproved {
		if err := gitFetchInto(repo, ws, name); err != nil {
			return intent, false, err
		}
		release, err := tasks.LockRefAuthority(c.cfg, repo)
		if err != nil {
			return intent, false, err
		}
		if err := checkMergeParentRef(repo, intent.ParentRef); err != nil {
			release()
			return intent, false, err
		}
		parentContains := forkspace.GitRun(repo, "merge-base", "--is-ancestor", intent.RebasedHead, "HEAD") == nil
		if !parentContains {
			parentHead := forkspace.GitOut(repo, "rev-parse", "HEAD")
			if parentHead != intent.ParentBefore {
				release()
				reset, resetErr := resetLandAfterParentAdvance(repo, ws, name, intent, parentHead)
				if resetErr != nil {
					return intent, false, errors.Join(fmt.Errorf("%s: parent advanced after candidate approval", name), resetErr)
				}
				return reset, false, fmt.Errorf("%s: parent advanced after candidate approval — candidate restored; retry the merge", name)
			}
			if forkspace.GitOut(repo, "rev-parse", "--verify", "refs/heads/review/"+name) != intent.RebasedHead {
				release()
				return intent, false, errors.New("fetched fork ref does not match approved rebased HEAD")
			}
			if err := checkForkOperation(ws, name); err != nil {
				release()
				return intent, false, err
			}
			if err := checkParentOperation(repo, intent.ParentRef, true); err != nil {
				release()
				return intent, false, err
			}
			if plan.expected != nil {
				if err := autoClean(repo); err != nil {
					release()
					return intent, false, err
				}
			}
			err := plan.readSparse(repo)
			if err == nil {
				err = fastForward(repo, ws, name, intent.ParentBefore, intent.RebasedHead, *plan.sparse)
			}
			if err != nil {
				release()
				return intent, false, err
			}
			if c.afterLandFastForward != nil {
				if err := c.afterLandFastForward(); err != nil {
					release()
					return intent, true, err
				}
			}
		}
		hydrateLanded(repo, intent.ParentBefore, intent.RebasedHead) // also after a crash right behind the merge
		intent.Phase = landLanded
		writeErr := writeLandIntent(repo, intent)
		release()
		if writeErr != nil {
			return intent, true, writeErr
		}
	}
	if intent.Phase == landLanded {
		if forkspace.GitRun(repo, "merge-base", "--is-ancestor", intent.RebasedHead, "HEAD") != nil {
			if intent.ParentRef != "" {
				if err := checkMergeParentRef(repo, intent.ParentRef); err != nil {
					return intent, false, err
				}
			}
			return intent, false, errors.New("land journal says landed but parent does not contain its exact commit")
		}
		SetForkBase(repo, ws, intent.RebasedHead) // the parent has the fork's work: see mergeOneMode
		for _, assignment := range intent.Candidate.Assignments {
			if err := tasks.FinalizeForkCandidateTask(repo, intent.Candidate, assignment); err != nil {
				return intent, true, fmt.Errorf("finalize canonical task %s after land: %w", assignment.Index.Task.Ref.ID, err)
			}
		}
		warnLandedTaskBulk(intent.Candidate)
		if err := tasks.MarkForkCandidateLandedLocked(repo, intent.Candidate); err != nil {
			return intent, true, err
		}
		if err := removeLandIntent(repo, intent); err != nil {
			return intent, true, err
		}
		return intent, true, nil
	}
	return intent, false, errors.New("unsupported fork land recovery state")
}

// warnLandedTaskBulk warns about a compiled program or more than 25 MB in each task folder a
// landing has just archived, as `coop tasks done` and the loop do for the tasks they complete:
// the fork's agent filled these folders, and the archive keeps everything in them until someone
// deletes it. Each warning names its folder, since a landing prints no line per task and can
// archive several. It runs once all of the landing's tasks are archived, so a landing interrupted
// between two tasks warns about neither until the merge that finishes it. It never stops or
// changes the landing; what to keep is the owner's call.
func warnLandedTaskBulk(candidate tasks.ForkCandidate) {
	for _, assignment := range candidate.Assignments {
		root := assignment.Index.CanonicalRoot
		tasks.WarnTaskBulkWithFolder(root, filepath.Join(root, tasks.StateDone, assignment.Index.Task.Ref.ID))
	}
}

package forkctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

type isolatedLandIntent struct {
	Version            int                  `json:"version"`
	Fork               forkspace.Identity   `json:"fork"`
	SourceHead         string               `json:"source_head"`
	SourceTree         string               `json:"source_tree"`
	Upstream           string               `json:"upstream"`
	Parent             isolatedParent       `json:"parent"`
	PublicationHead    string               `json:"publication_head"`
	PublicationTree    string               `json:"publication_tree"`
	PublicationContent string               `json:"publication_content,omitempty"`
	Custody            string               `json:"custody"`
	Candidate          *tasks.ForkCandidate `json:"candidate,omitempty"`
	Phase              string               `json:"phase"`
	CreatedAt          time.Time            `json:"created_at"`
}

type isolatedSourceRecord struct {
	Version         int                `json:"version"`
	Fork            forkspace.Identity `json:"fork"`
	Head            string             `json:"head"`
	Tree            string             `json:"tree"`
	PublicationHead string             `json:"publication_head"`
	PublicationTree string             `json:"publication_tree"`
}

func isolatedSourcePath(repo string, identity forkspace.Identity) string {
	return filepath.Join(forkspace.StateDir(repo), forkspace.IsolatedRecordPrefix("source", identity)+".json")
}

// isolatedSourceBoundary is the source commit up to which the parent already holds the fork's
// work, and published, the parent commit that holds it: the last publication's source head and
// publication head, or the creation base for both before any publication.
func isolatedSourceBoundary(repo string, identity forkspace.Identity, parentHead string) (boundary, published string, err error) {
	var record isolatedSourceRecord
	ok, err := readIsolatedRecord(isolatedSourcePath(repo, identity), &record)
	if err != nil {
		return "", "", err
	}
	if !ok {
		base, err := forkspace.IsolatedCreationBase(repo, identity)
		if err != nil {
			return "", "", err
		}
		if _, err := observed(repo, "merge-base", "--is-ancestor", base, parentHead); err != nil {
			return "", "", fmt.Errorf("isolated creation base is no longer in the captured parent; preserve the fork and reconcile explicitly: %w", err)
		}
		return base, base, nil
	}
	if err := validateIsolatedSource(record, identity); err != nil {
		return "", "", errors.New("invalid isolated published source boundary")
	}
	tree, err := observed(repo, "rev-parse", "--verify", record.PublicationHead+"^{tree}")
	if err != nil || tree != record.PublicationTree {
		return "", "", errors.Join(errors.New("isolated source cutoff has no matching publication tree; preserve the fork and reconcile explicitly"), err)
	}
	if _, err := observed(repo, "merge-base", "--is-ancestor", record.PublicationHead, parentHead); err != nil {
		return "", "", fmt.Errorf("isolated source cutoff is no longer published in the captured parent; preserve the fork and reconcile explicitly: %w", err)
	}
	tree, err = observed(forkspace.Workspace(repo, identity.Name), "rev-parse", "--verify", record.Head+"^{tree}")
	if err != nil || tree != record.Tree {
		return "", "", errors.Join(errors.New("isolated source cutoff tree changed"), err)
	}
	return record.Head, record.PublicationHead, nil
}

func validateIsolatedSource(record isolatedSourceRecord, identity forkspace.Identity) error {
	if record.Version != 2 || record.Fork != identity ||
		!forkspace.ValidObjectID(record.Head) || !forkspace.ValidObjectID(record.Tree) ||
		!forkspace.ValidObjectID(record.PublicationHead) || !forkspace.ValidObjectID(record.PublicationTree) {
		return errors.New("invalid isolated source publication receipt")
	}
	return nil
}

// Only a completed exact-generation publication retained in the parent's current
// ancestry grants removal authority. A source boundary alone is not that proof.
func isolatedSourcePublished(repo, workspace string, identity forkspace.Identity) bool {
	if err := forkspace.ValidateGenerationWorkspace(repo, identity); err != nil {
		return false
	}
	if _, pending, err := readIsolatedIntent(repo, identity); err != nil || pending {
		return false
	}
	head, err := observed(workspace, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return false
	}
	if _, err := observed(repo, "merge-base", "--is-ancestor", head, "HEAD"); err == nil {
		return true // untouched creation or direct publication needs no rewrite receipt
	}
	var record isolatedSourceRecord
	if ok, err := readIsolatedRecord(isolatedSourcePath(repo, identity), &record); err != nil || !ok ||
		validateIsolatedSource(record, identity) != nil {
		return false
	}
	if head != record.Head {
		return false
	}
	tree, err := observed(workspace, "rev-parse", "--verify", head+"^{tree}")
	if err != nil || tree != record.Tree {
		return false
	}
	tree, err = observed(repo, "rev-parse", "--verify", record.PublicationHead+"^{tree}")
	if err != nil || tree != record.PublicationTree {
		return false
	}
	_, err = observed(repo, "merge-base", "--is-ancestor", record.PublicationHead, "HEAD")
	return err == nil
}

func readIsolatedRecord(path string, target any) (bool, error) {
	data, err := forkspace.ReadRecord(path, "isolated record", landIntentLimit)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return false, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return false, errors.Join(errors.New("isolated record contains trailing data"), err)
	}
	return true, nil
}

// writeIsolatedRecord writes path, one of repo's fork records, through the records folder's own
// handle, never by name.
func writeIsolatedRecord(repo, path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil || len(data) > landIntentLimit {
		return errors.Join(errors.New("isolated record exceeds its bound"), err)
	}
	if filepath.Dir(path) != forkspace.StateDir(repo) {
		return fmt.Errorf("isolated record %s is not in the fork state folder", path)
	}
	state, err := forkspace.OpenStateRoot(repo, "", true)
	if err != nil {
		return err
	}
	defer state.Close()
	file, tmp, err := forkspace.CreateTempIn(state, ".isolated-record-")
	if err != nil {
		return err
	}
	defer state.Remove(tmp)
	if _, err := file.Write(append(data, '\n')); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := state.Rename(tmp, filepath.Base(path)); err != nil {
		return err
	}
	// The next step may change a branch. Persist the phase transition first.
	dir, err := state.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func validateIsolatedIntent(repo string, identity forkspace.Identity, intent isolatedLandIntent) error {
	if intent.Version != 2 || intent.Fork != identity || intent.Parent.Repo != repo || intent.CreatedAt.IsZero() ||
		!forkspace.ValidObjectID(intent.SourceHead) || !forkspace.ValidObjectID(intent.SourceTree) || !forkspace.ValidObjectID(intent.Upstream) ||
		!forkspace.ValidObjectID(intent.Parent.Head) || !forkspace.ValidObjectID(intent.Parent.Tree) || len(intent.Parent.Index) != 64 ||
		len(intent.Parent.Content) != 64 || !forkspace.ValidObjectID(intent.Parent.Content) ||
		intent.PublicationContent != "" && (len(intent.PublicationContent) != 64 || !forkspace.ValidObjectID(intent.PublicationContent)) ||
		intent.Phase != "started" && intent.PublicationContent == "" ||
		!forkspace.ValidObjectID(intent.PublicationHead) || !forkspace.ValidObjectID(intent.PublicationTree) ||
		!strings.HasPrefix(intent.Parent.Target, "refs/heads/") || len(intent.Parent.Metadata) == 0 ||
		filepath.Base(intent.Custody) != intent.Custody || !strings.HasPrefix(intent.Custody, ".isolated-candidate-") ||
		(intent.Phase != "started" && intent.Phase != "checkout_verified" && intent.Phase != "ref_attempted" && intent.Phase != "landed") {
		return errors.New("invalid isolated v2 land intent")
	}
	if intent.Candidate != nil {
		if err := tasks.ValidateForkCandidateRecord(*intent.Candidate); err != nil {
			return err
		}
		if intent.Candidate.Fork != identity || intent.Candidate.Head != intent.SourceHead || intent.Candidate.Tree != intent.SourceTree {
			return errors.New("isolated task authority does not bind the original source")
		}
	}
	return nil
}

func readIsolatedIntent(repo string, identity forkspace.Identity) (isolatedLandIntent, bool, error) {
	var intent isolatedLandIntent
	ok, err := readIsolatedRecord(landIntentPath(repo, identity), &intent)
	if err != nil || !ok {
		return intent, ok, err
	}
	canonical, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return intent, true, err
	}
	return intent, true, validateIsolatedIntent(canonical, identity, intent)
}

func intentCandidate(repo string, intent isolatedLandIntent) isolatedCandidate {
	return isolatedCandidate{dir: filepath.Join(forkspace.StateDir(repo), intent.Custody), identity: intent.Fork,
		parent: intent.Parent, sourceHead: intent.SourceHead, sourceTree: intent.SourceTree,
		upstream: intent.Upstream, head: intent.PublicationHead, tree: intent.PublicationTree}
}

// parentChangedRefusal is the refusal for a parent that is no longer what the review saw. Without a
// journal nothing has started and nothing waits to be reconciled; with one, the parent may be half
// published, and the journal and the kept copy wait for a person to reconcile it.
func parentChangedRefusal(journaled bool, cause error) error {
	if block := parentRefusal(cause, journaled); block != nil {
		return block
	}
	switch {
	case !journaled:
		return errors.Join(errors.New("parent changed after isolated review; publication not started"), cause)
	case cause != nil:
		return fmt.Errorf("isolated publication interrupted or parent changed; custody/journal retained, reconcile without resetting: %w", cause)
	}
	return errors.New("isolated parent is neither unchanged nor coherently landed on the recorded target; preserve journal/custody and reconcile")
}

// The logical index is checked against the publication tree by
// captureIsolatedCheckoutTree, including the bits that could hide files.
func (intent isolatedLandIntent) matchesCheckout(p isolatedParent) bool {
	return p.Repo == intent.Parent.Repo && p.Target == intent.Parent.Target &&
		slices.Equal(p.Metadata, intent.Parent.Metadata) && p.Tree == intent.PublicationTree &&
		intent.PublicationContent != "" && p.Content == intent.PublicationContent
}

// advanceIsolatedLand carries a publication as far as it goes. A fresh one, journaled false, writes
// its journal itself, once every refusal that leaves the parent as it was has passed and the first
// change to the parent is next: a refused merge leaves nothing for the next one to finish. One from
// the journal, journaled true, may have changed the parent already, so a refusal keeps the journal.
func (c *Control) advanceIsolatedLand(repo string, intent isolatedLandIntent, journaled bool) (bool, error) {
	candidate := intentCandidate(repo, intent)
	if err := candidate.validateSource(repo); err != nil {
		return false, err
	}
	if err := forkspace.ValidateIndependentGit(candidate.dir); err != nil {
		return false, fmt.Errorf("preserved isolated custody is invalid: %w", err)
	}
	head, err := observed(candidate.dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || head != intent.PublicationHead {
		return false, errors.Join(errors.New("retained isolated candidate changed"), err)
	}
	tree, err := observed(candidate.dir, "rev-parse", "--verify", head+"^{tree}")
	if err != nil || tree != intent.PublicationTree {
		return false, errors.Join(errors.New("retained isolated candidate tree changed"), err)
	}
	if err := forkspace.VerifyLFS(context.Background(), candidate.dir, intent.PublicationHead, forkspace.ProjectLFS(repo)); err != nil {
		return false, fmt.Errorf("preserved isolated LFS custody is invalid: %w", err)
	}
	unlock, err := tasks.LockRefAuthority(c.cfg, repo)
	if err != nil {
		return false, err
	}
	defer unlock()
	ctx := context.Background()
	landed := false
	if intent.PublicationContent != "" {
		// An older started journal with a checksum might already have moved the
		// branch. A later user rollback can look just like a pre-update crash.
		// Only checkout_verified proves that no ref update was attempted.
		checked, err := captureIsolatedCheckoutTree(repo, false, 0, intent.PublicationHead)
		if err != nil || !intent.matchesCheckout(checked) {
			return false, parentChangedRefusal(journaled, err)
		}
		if intent.Phase == "checkout_verified" && checked.Head != intent.Parent.Head {
			return false, parentChangedRefusal(true, nil)
		}
		landed = checked.Head == intent.PublicationHead
		if !landed {
			if !journaled || intent.Phase != "checkout_verified" || checked.Head != intent.Parent.Head {
				return false, parentChangedRefusal(journaled, nil)
			}
			if err := forkspace.VerifyLFS(ctx, repo, intent.PublicationHead, forkspace.ProjectLFS(repo)); err != nil {
				return false, parentChangedRefusal(true, err)
			}
			if err := checkIsolatedRemovals(repo, intent.Parent.Head, intent.PublicationHead); err != nil {
				return false, parentChangedRefusal(true, err)
			}
		}
	} else {
		parent, err := captureIsolatedParent(repo)
		if err != nil || !sameIsolatedParent(parent, intent.Parent) {
			return false, parentChangedRefusal(journaled, err)
		}
		if err := checkIsolatedIntroductions(repo, candidate.dir, intent.Parent.Head, intent.PublicationHead); err != nil {
			return false, err
		}
		// Before the journal: it can refuse the commits, and changes no file or branch of the project.
		if _, err := forkspace.CopyLandedLFS(ctx, candidate.dir, repo, candidate.dir, intent.Parent.Head, intent.PublicationHead); err != nil {
			return false, fmt.Errorf("could not copy the fork's Git LFS files into %s — nothing landed: %w", repo, err)
		}
		if intent.Candidate != nil {
			if err := tasks.ValidateForkCandidateLocked(repo, *intent.Candidate, intent.SourceHead, intent.SourceTree); err != nil {
				return false, err
			}
		}
		if !journaled {
			if err := writeIsolatedRecord(repo, landIntentPath(repo, intent.Fork), intent); err != nil {
				return false, err
			}
		}
		if err := forkspace.ImportIsolatedObjects(ctx, candidate.dir, repo, intent.PublicationHead); err != nil {
			return false, fmt.Errorf("isolated publication started; journal/custody retained: %w", err)
		}
		if err := forkspace.PrepareIsolatedLFSCheckout(ctx, repo, intent.Parent.Head, intent.PublicationHead); err != nil {
			return false, fmt.Errorf("isolated LFS checkout preparation interrupted; preserve checkout and journal: %w", err)
		}
		if err := forkspace.CheckoutIsolatedTree(ctx, repo, intent.Parent.Head, intent.PublicationHead); err != nil {
			return false, fmt.Errorf("isolated publication interrupted; do not reset or remove locks; journal/custody retained: %w", err)
		}
		if err := forkspace.PublishIsolatedLFS(ctx, repo, intent.PublicationHead, forkspace.OwnLFS(candidate.dir), forkspace.ProjectLFS(repo)); err != nil {
			return false, fmt.Errorf("isolated LFS publication interrupted; preserve checkout and journal: %w", err)
		}
		checked, err := captureIsolatedCheckoutTree(repo, false, 0, intent.PublicationHead)
		intent.PublicationContent = checked.Content
		if err != nil || checked.Head != intent.Parent.Head || !intent.matchesCheckout(checked) {
			return false, errors.Join(errors.New("isolated checkout changed before ref publication; custody/journal retained"), err)
		}
		intent.Phase = "checkout_verified"
		if err := writeIsolatedRecord(repo, landIntentPath(repo, intent.Fork), intent); err != nil {
			return false, err
		}
		if c.afterIsolatedCheckout != nil {
			if err := c.afterIsolatedCheckout(); err != nil {
				return false, err
			}
		}
	}
	if !landed {
		// Ownership and the canonical checklist may have changed while the
		// checkout was being written or while this merge was interrupted.
		if intent.Candidate != nil {
			if err := tasks.ValidateForkCandidateLocked(repo, *intent.Candidate, intent.SourceHead, intent.SourceTree); err != nil {
				return false, err
			}
			if err := tasks.CheckForkCandidateTaskFiles(repo, *intent.Candidate); err != nil {
				return false, err
			}
		}
		// A merge may pause on a clean index, or the user may switch
		// branches at the same commit after checkout verification. Keep
		// the verified journal resumable until we actually attempt the ref.
		target, err := observed(repo, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || target != intent.Parent.Target {
			return false, parentChangedRefusal(true, err)
		}
		if err := forkspace.CheckGitPublication(repo); err != nil {
			return false, parentChangedRefusal(true, err)
		}
		intent.Phase = "ref_attempted"
		if err := writeIsolatedRecord(repo, landIntentPath(repo, intent.Fork), intent); err != nil {
			return false, err
		}
		cas := forkspace.GitRefCommand(ctx, repo, "update-ref", "-m", "co:op isolated publication", intent.Parent.Target, intent.PublicationHead, intent.Parent.Head)
		cas.Env = forkspace.IndependentGitEnv()
		if err := cas.Run(); err != nil {
			return false, fmt.Errorf("isolated ref publication interrupted; preserve checkout and journal: %w", err)
		}
		if c.afterLandFastForward != nil {
			if err := c.afterLandFastForward(); err != nil {
				return true, err
			}
		}
		confirmed, err := captureIsolatedParent(repo)
		if err != nil || confirmed.Head != intent.PublicationHead || !intent.matchesCheckout(confirmed) {
			return true, errors.Join(errors.New("isolated publication cannot be coherently confirmed; preserve journal/custody and reconcile"), err)
		}
		landed = true
	}
	if err := forkspace.VerifyLFS(context.Background(), repo, intent.PublicationHead, forkspace.ProjectLFS(repo)); err != nil {
		return landed, fmt.Errorf("isolated published payload is incomplete or changed; preserve journal/custody and reconcile: %w", err)
	}
	intent.Phase = "landed"
	if err := writeIsolatedRecord(repo, landIntentPath(repo, intent.Fork), intent); err != nil {
		return landed, err
	}
	if intent.Candidate != nil {
		for _, assignment := range intent.Candidate.Assignments {
			if err := tasks.FinalizeForkCandidateTask(repo, *intent.Candidate, assignment); err != nil {
				return true, fmt.Errorf("isolated Git landed; task finalization remains journaled: %w", err)
			}
		}
		warnLandedTaskBulk(*intent.Candidate)
		if err := tasks.MarkForkCandidateLandedLocked(repo, *intent.Candidate); err != nil {
			return true, err
		}
	}
	record := isolatedSourceRecord{Version: 2, Fork: intent.Fork, Head: intent.SourceHead, Tree: intent.SourceTree,
		PublicationHead: intent.PublicationHead, PublicationTree: intent.PublicationTree}
	if err := writeIsolatedRecord(repo, isolatedSourcePath(repo, intent.Fork), record); err != nil {
		return true, err
	}
	if err := removeStateRecord(repo, landIntentPath(repo, intent.Fork)); err != nil {
		return true, err
	}
	candidate.cleanup()
	return true, nil
}

// The lifecycle lock is already held by mergeOneMode. Exact custody replaces
// ordinary parent fetch/live-workspace rebase for every isolated generation.
func (c *Control) mergeIsolatedLocked(repo string, plan gatePlan, name string, identity forkspace.Identity, force, skipEmpty bool, confirm func(isolatedCandidate) bool) (outcome mergeOutcome, retErr error) {
	pin, info, err := forkspace.Pin(forkspace.Workspace(repo, name))
	if err != nil {
		return mergeOutcome{}, err
	}
	defer func() {
		if outcome.approval == nil {
			_ = pin.Close()
		}
	}()
	finish := func(landed bool, source, publication string, err error) (mergeOutcome, error) {
		result := mergeOutcome{landed: landed}
		if !landed || err != nil {
			return result, err
		}
		approval := &landedFork{pin: pin, info: info, identity: identity, hasGeneration: true, head: source, publishedHead: publication}
		if err := approval.validateLand(repo, name); err != nil {
			return result, err
		}
		result.approval = approval
		return result, nil
	}
	if intent, pending, err := readIsolatedIntent(repo, identity); err != nil {
		return mergeOutcome{}, err
	} else if pending {
		ui.Note("Finishing the interrupted publication of fork %s into %s.", name, strings.TrimPrefix(intent.Parent.Target, "refs/heads/"))
		landed, err := c.advanceIsolatedLand(repo, intent, true)
		return finish(landed, intent.SourceHead, intent.PublicationHead, err)
	}
	if force {
		return mergeOutcome{}, isolatedForceRefusal()
	}
	candidate, err := prepareIsolatedCandidate(repo, name, identity, forkspace.WantsSigning())
	var conflict *isolatedConflictError
	if errors.As(err, &conflict) {
		// Recorded only so ls says it conflicts; the loop and the fence act on nothing of it.
		if reviewed, ok, readErr := tasks.ReadForkCandidate(repo, identity); readErr != nil {
			return mergeOutcome{}, errors.Join(readErr, conflict.refusal())
		} else if ok {
			if err := tasks.RequestForkCandidateRebaseLocked(repo, reviewed, forkspace.GitOut(repo, "rev-parse", "HEAD"), conflict.branch, tasks.RebaseCauseIsolatedConflict); err != nil {
				return mergeOutcome{}, errors.Join(err, conflict.refusal())
			}
		}
		return mergeOutcome{}, conflict.refusal()
	}
	if err != nil {
		return mergeOutcome{}, err
	}
	// The commits apply now, so an earlier merge's conflict record no longer holds; a changed land is
	// recorded again below if it still would not land as reviewed.
	if reviewed, ok, err := tasks.ReadForkCandidate(repo, identity); err != nil {
		return mergeOutcome{}, err
	} else if ok {
		if err := tasks.CloseForkCandidateRebaseLocked(repo, reviewed); err != nil {
			return mergeOutcome{}, err
		}
	}
	defer func() {
		// The kept copy is the journal's custody: it lives exactly as long as a journal does. A
		// journal that cannot be read is kept with it, since it may still be needed.
		if _, journaled, err := readIsolatedIntent(repo, identity); !journaled && err == nil {
			candidate.cleanup()
		}
	}()
	if plan.parentRef != "" {
		if err := matchMergeParentRef(candidate.parent.Target, plan.parentRef); err != nil {
			return mergeOutcome{}, err
		}
	}
	if skipEmpty && candidate.sourceHead == candidate.upstream {
		summary, err := tasks.ReadForkTaskStateSummary(repo, identity)
		if err != nil {
			return mergeOutcome{}, err
		}
		if !summary.Active() {
			return mergeOutcome{skipped: true}, nil
		}
	}
	// What the parent alone decides is decided before anyone is asked and before the checks run.
	// The publication checks it again once it holds the lock, since the parent can change meanwhile.
	if err := checkIsolatedIntroductions(repo, candidate.dir, candidate.parent.Head, candidate.head); err != nil {
		return mergeOutcome{}, err
	}
	taskCandidate, hasCandidate, err := tasks.ReadForkCandidate(repo, identity)
	if err != nil {
		return mergeOutcome{}, err
	}
	indexes, problems := tasks.IndexedForkAssignments(repo, identity)
	if len(problems) != 0 {
		return mergeOutcome{}, errors.Join(problems...)
	}
	if len(indexes) > 0 && !hasCandidate {
		return mergeOutcome{}, noReviewedWorkError(repo, name, identity)
	}
	var original *tasks.ForkCandidate
	if hasCandidate {
		if err := tasks.ValidateForkCandidateLocked(repo, taskCandidate, candidate.sourceHead, candidate.sourceTree); err != nil {
			return mergeOutcome{}, err
		}
		if err := tasks.CheckForkCandidateTaskFiles(repo, taskCandidate); err != nil {
			return mergeOutcome{}, fmt.Errorf("%s: %w", name, err)
		}
		// A round reviewed before Coop refused merge commits at review. An isolated source shares no
		// history with the parent, so no rebase pass can straighten it.
		merges, err := tasks.MergeCommitsOutside(forkspace.Workspace(repo, name), candidate.upstream, candidate.sourceHead)
		if err != nil {
			return mergeOutcome{}, isolatedShallowRefusal(repo, forkspace.Workspace(repo, name), name, fmt.Errorf("%s: check its reviewed commits for merge commits: %w", name, err))
		}
		if len(merges) > 0 {
			return mergeOutcome{}, ui.CommandFailed("Fork "+name+"'s reviewed commits include a merge commit",
				mergeCommitsCause(merges)+" Nothing was merged. It is an isolated fork, so nothing of your branch may enter its box to straighten them.",
				[2]string{"Discard its work, return its tasks to the queue and start a new isolated fork from your branch:", "coop fork rm " + name + " --force"})
		}
		if err := isolatedLandedAsReviewed(name, gitBranch(repo), candidate); err != nil {
			// Recorded only so ls says it would land changed; the loop and the fence act on nothing of it.
			var changed *isolatedChangedError
			if errors.As(err, &changed) {
				if recordErr := tasks.RequestForkCandidateRebaseLocked(repo, taskCandidate, candidate.parent.Head, gitBranch(repo), tasks.RebaseCauseIsolatedChanged); recordErr != nil {
					return mergeOutcome{}, errors.Join(recordErr, changed.refusal)
				}
				return mergeOutcome{}, changed.refusal
			}
			return mergeOutcome{}, err
		}
		original = &taskCandidate
	} else if err := refuseLostIsolatedMergeWork(name, candidate); err != nil {
		return mergeOutcome{}, err
	}
	// Asked only now: the reviewed-round checks above read and refuse, and change nothing a person's
	// answer protects, so a merge they will refuse never asks first. The gate runs after the answer.
	if confirm != nil && !confirm(candidate) {
		return mergeOutcome{skipped: true}, nil
	}
	if _, err := c.gateIsolatedCandidate(repo, plan, candidate, false); err != nil {
		return mergeOutcome{}, err
	}
	intent := isolatedLandIntent{Version: 2, Fork: identity, SourceHead: candidate.sourceHead,
		SourceTree: candidate.sourceTree, Upstream: candidate.upstream, Parent: candidate.parent,
		PublicationHead: candidate.head, PublicationTree: candidate.tree, Custody: filepath.Base(candidate.dir),
		Candidate: original, Phase: "started", CreatedAt: time.Now().UTC()}
	if candidate.head == candidate.parent.Head && candidate.tree == candidate.parent.Tree &&
		forkspace.VerifyLFS(context.Background(), repo, candidate.head, forkspace.ProjectLFS(repo)) == nil {
		intent.PublicationContent = candidate.parent.Content // exact no-effect publication
	}
	if err := validateIsolatedIntent(candidate.parent.Repo, identity, intent); err != nil {
		return mergeOutcome{}, err
	}
	// Refuse stale approval before creating any parent publication effect.
	parent, err := captureIsolatedParent(repo)
	if err != nil || !sameIsolatedParent(parent, candidate.parent) {
		return mergeOutcome{}, parentChangedRefusal(false, err)
	}
	if err := candidate.validateSource(repo); err != nil {
		return mergeOutcome{}, err
	}
	landed, err := c.advanceIsolatedLand(repo, intent, false)
	return finish(landed, candidate.sourceHead, candidate.head, err)
}

// removeStateRecord removes path, one of repo's fork records, through the records folder's own
// handle.
func removeStateRecord(repo, path string) error {
	state, err := forkspace.OpenStateRoot(repo, "", false)
	if err != nil {
		return err
	}
	defer state.Close()
	return state.Remove(filepath.Base(path))
}

func isolatedForceRefusal() error {
	return ui.CommandFailed("--force cannot bypass an isolated fork's checks",
		"co:op reads every commit of an isolated fork before it merges, and no option skips that.",
		[2]string{"", "Run the merge without --force."})
}

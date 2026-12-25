package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

const (
	forkCandidateRebaseVersion = 1
	forkCandidateBranchLimit   = 255
	// forkRebaseVerificationLimit bounds the rebase pass's reported checks a request carries.
	forkRebaseVerificationLimit = 4096
)

// Why a land asked for a rebase. A conflict stores no cause, so its request reads as it did before
// causes existed.
const (
	// RebaseCauseConflict: the reviewed commits conflict with the parent commit.
	RebaseCauseConflict = ""
	// RebaseCauseChanged: they rebase cleanly but would not land exactly the reviewed change, for
	// example because the parent has part of it; the loop rebases them and the result is reviewed.
	RebaseCauseChanged = "changed"
	// RebaseCauseSkipped: the parent already has the change of a commit bound to a task, so a rebase
	// skips that commit and its task loses its commit. No rebase keeps it, so the loop refuses before
	// any agent runs and a person decides.
	RebaseCauseSkipped = "skipped"
	// RebaseCauseMerges: the reviewed round, reviewed before Coop refused merge commits at review,
	// holds one. The loop runs no agent for it: a person straightens the commits onto the parent
	// commit with git rebase, and the loop checks and reviews the result.
	RebaseCauseMerges = "merges"
	// RebaseCauseIsolatedConflict: an isolated fork's reviewed commits conflict with the parent. It
	// only records the refusal for ls: nothing of the parent may enter an isolated box, so the loop
	// runs no rebase for it and the fence admits nothing new.
	RebaseCauseIsolatedConflict = "isolated-conflict"
	// RebaseCauseIsolatedChanged: an isolated fork's reviewed commits apply to the parent but would
	// not land exactly the reviewed change. Like an isolated conflict it only records the refusal for
	// ls: the loop runs no rebase for it and the fence admits nothing new.
	RebaseCauseIsolatedChanged = "isolated-changed"
	// RebaseCauseReviewConflict: coop fork review --gate rebased a temporary copy of the reviewed
	// commits onto the parent commit and they conflicted. No merge refused them, so the request holds
	// only for what that copy held: the fork on its reviewed commit and the parent on Onto. Once
	// either moves it reads as none (reviewConflictHolds). The loop that starts the rebase from
	// exactly those commits makes it a conflict request (ConfirmForkReviewConflict).
	RebaseCauseReviewConflict = "review-conflict"
)

// IsolatedRebaseCause reports whether cause is an isolated fork's merge refusal, which only records
// what the last merge refused: no agent may rebase an isolated fork, so the loop runs nothing for it
// and the ancestry fence admits nothing by it.
func IsolatedRebaseCause(cause string) bool {
	return cause == RebaseCauseIsolatedConflict || cause == RebaseCauseIsolatedChanged
}

// forkCandidateRebase records that a reviewed round's merge conflicted with the parent branch, so the
// fork's loop rebases that round onto the parent's exact commit and reviews the result as the next
// round. It is open only while the round it names is the manifest's current one in a live phase:
// publishing the next round, a land or a discard closes it without touching the file. It lives
// beside the manifest rather than in it, so a build that predates it reads the manifest unchanged.
// Only the host writes it: the merge that conflicted or would have landed a different change, a
// gated review whose temporary rebase conflicted (RebaseCauseReviewConflict), and the fork's loop, whose rebase pass moves Onto to where Branch is when the pass starts, and which
// keeps what its rebase or check pass reported checking.
type forkCandidateRebase struct {
	Version     int                `json:"version"`
	Fork        forkspace.Identity `json:"fork"`
	CandidateID string             `json:"candidate_id"`
	Onto        string             `json:"onto"`
	Branch      string             `json:"branch"`
	// Cause is why the land asked for the rebase: one of the RebaseCause values.
	Cause string `json:"cause,omitempty"`
	// Verification is the checks the rebase pass's agent reported running on the rebased tree
	// VerifiedTree, recorded by the host from the pass's final reply; empty until a pass reports.
	Verification string    `json:"verification,omitempty"`
	VerifiedTree string    `json:"verified_tree,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// ForkCandidateRebase is an open rebase request: the parent commit the reviewed round is to be
// rebased onto, and the parent branch that commit was the head of when the host recorded it.
// Cause is why the land asked for it. Verification is what a pass of the fork's loop reported
// checking on the tree VerifiedTree, if one did.
type ForkCandidateRebase struct {
	Onto         string
	Branch       string
	Cause        string
	Verification string
	VerifiedTree string
	// Distinguish a later request even if it names the same parent commit.
	createdAt time.Time
}

// RequestedAt distinguishes successive requests on the same candidate and
// parent. A saved installation must never carry over into a later request.
func (r ForkCandidateRebase) RequestedAt() time.Time { return r.createdAt }

func (r forkCandidateRebase) request() ForkCandidateRebase {
	return ForkCandidateRebase{Onto: r.Onto, Branch: r.Branch, Cause: r.Cause,
		Verification: r.Verification, VerifiedTree: r.VerifiedTree, createdAt: r.CreatedAt.UTC()}
}

func forkCandidateRebasePath(repo string, identity forkspace.Identity) string {
	return filepath.Join(forkspace.StateDir(repo), identity.Name+"."+string(identity.Generation)+".candidate-rebase.json")
}

func validRebaseRequest(rebase forkCandidateRebase, identity forkspace.Identity) bool {
	return rebase.Version == forkCandidateRebaseVersion && rebase.Fork == identity && validAssignmentID(rebase.CandidateID) &&
		rebase.Onto != "" && validCommitID(rebase.Onto) &&
		rebase.Branch != "" && ValidTaskText(rebase.Branch, false, forkCandidateBranchLimit) && !rebase.CreatedAt.IsZero() &&
		(rebase.Cause == RebaseCauseConflict || rebase.Cause == RebaseCauseChanged || rebase.Cause == RebaseCauseSkipped || rebase.Cause == RebaseCauseMerges || rebase.Cause == RebaseCauseReviewConflict || IsolatedRebaseCause(rebase.Cause)) &&
		(rebase.Verification == "") == (rebase.VerifiedTree == "") && validCommitID(rebase.VerifiedTree) &&
		(rebase.Verification == "" || ValidTaskText(rebase.Verification, true, forkRebaseVerificationLimit))
}

// openForkCandidateRebase returns the request for the manifest's current round, or nil when there is
// none open. A malformed request refuses rather than reading as none.
func openForkCandidateRebase(repo string, manifest forkCandidateManifest) (*forkCandidateRebase, error) {
	if manifest.Current == nil || manifest.Phase == forkCandidateLanded || manifest.Phase == forkCandidateDiscarded {
		return nil, nil
	}
	rebase, err := readForkCandidateRebaseFile(repo, manifest.Fork)
	if err != nil || rebase == nil || rebase.CandidateID != manifest.Current.ID {
		return nil, err
	}
	if rebase.Cause == RebaseCauseReviewConflict && !reviewConflictHolds(repo, manifest, *rebase) {
		return nil, nil
	}
	return rebase, nil
}

// readForkCandidateRebaseFile returns the fork's last rebase request, open or closed, or nil when it
// has none. A malformed request refuses rather than reading as none.
func readForkCandidateRebaseFile(repo string, identity forkspace.Identity) (*forkCandidateRebase, error) {
	data, exists, err := readForkControlFile(forkspace.ByPath{}, forkCandidateRebasePath(repo, identity), "fork candidate rebase request", forkCandidateLimit)
	if err != nil || !exists {
		return nil, err
	}
	var rebase forkCandidateRebase
	if err := decodeStrictTaskJSON(bytes.NewReader(data), &rebase, "fork candidate rebase request"); err != nil {
		return nil, err
	}
	if !validRebaseRequest(rebase, identity) {
		return nil, errors.New("invalid fork candidate rebase request")
	}
	return &rebase, nil
}

// publishingRoundRecord is the round record a publishing manifest's reviewed pending candidate is
// published as. It keeps the rebase request the superseded round was under, if any, since a later
// request replaces the file. Every request writer needs an active manifest, so a replay of a
// publication reads the same request and writes the same record.
func publishingRoundRecord(repo string, manifest forkCandidateManifest) (forkCandidateRoundRecord, error) {
	candidate := *manifest.Pending
	record := forkCandidateRoundRecord{
		Version: forkCandidateRoundVersion, Round: pendingRound(manifest), Candidate: candidate, CreatedAt: candidate.CreatedAt,
	}
	if manifest.Current == nil {
		return record, nil
	}
	record.Supersedes = manifest.Current.ID
	request, err := readForkCandidateRebaseFile(repo, manifest.Fork)
	if err != nil || request == nil || request.CandidateID != record.Supersedes || IsolatedRebaseCause(request.Cause) {
		return record, err
	}
	record.Rebase = &forkCandidateRoundRebase{Onto: request.Onto, Branch: request.Branch}
	if request.VerifiedTree == candidate.Tree {
		record.Rebase.ReportedChecks = request.Verification // checks of any other tree are not this round's
	}
	return record, nil
}

// ForkReviewedRound is the round of a fork that last passed its review, as Coop's records name it.
type ForkReviewedRound struct {
	Round uint64
	Head  string
	// Rebase is the latest rebase among this round and the rounds before it that the records hold: the
	// rebase that made this round, or one an earlier round came from.
	Rebase *ForkRoundRebase
}

// ForkRoundRebase is what the records hold of a rebase that made a reviewed round.
type ForkRoundRebase struct {
	Round        uint64 // the round the rebase made
	Head         string // that round's commit
	FromRound    uint64 // the round that was rebased
	Onto, Branch string // the parent commit it was rebased onto, and the parent's branch
	// Checks is what the loop's rebase or check pass reported checking on exactly the tree of Round,
	// "" when no pass reported for it. The agent claims them; Coop did not run them.
	Checks string
	// WrittenFor holds, for each task whose record in the fork, its log.md included, is byte for byte
	// what a round before Round reviewed, the earliest round it has been that since: nothing in it was
	// written during or after the rebase. A task whose record changed at Round or later is absent.
	WrittenFor map[string]uint64
}

// ReadForkReviewedRound returns the fork's current reviewed round, and the latest rebase among it and
// the rounds before it when the records show one: a round kept the rebase request it was published
// under, its commits build on the request's parent commit and no longer on the superseded round's,
// and the current round's commits build on its. It follows the predecessor each round record names,
// back to the round the rebase made and on to the earliest round a task's record is unchanged since.
// It reads the rounds only, never the request file, which a later request replaces; a round
// published before rounds kept their request has no rebase. A landed or discarded fork has no round.
func ReadForkReviewedRound(repo string, identity forkspace.Identity) (ForkReviewedRound, bool, error) {
	state, exists, err := readForkCandidateState(repo, identity)
	if err != nil || !exists || state.manifest.Current == nil || !forkCandidateManifestActive(*state.manifest) {
		return ForkReviewedRound{}, false, err
	}
	record, err := readForkCandidateRound(repo, identity, *state.manifest.Current)
	if err != nil {
		return ForkReviewedRound{}, false, err
	}
	round := ForkReviewedRound{Round: record.Round, Head: record.Candidate.Head}
	workspace := forkspace.Workspace(repo, identity.Name)
	// since is the earliest round each of the current round's task records is unchanged from; a task
	// stays in unchanged while every round walked so far reviewed exactly that record.
	digest, taskID := map[string]string{}, map[string]string{}
	since, unchanged := map[string]uint64{}, map[string]bool{}
	for _, assignment := range record.Candidate.Assignments {
		id := assignment.Index.AssignmentID
		digest[id], taskID[id], since[id], unchanged[id] = assignment.ProjectionDigest, assignment.Index.Task.Ref.ID, record.Round, true
	}
	var made, before *forkCandidateRoundRecord
	for at := record; at.Round >= 2 && (made == nil || len(unchanged) > 0); {
		previous, err := readForkCandidateRound(repo, identity, forkCandidateRef{Round: at.Round - 1, ID: at.Supersedes})
		if err != nil {
			return ForkReviewedRound{}, false, err
		}
		if made == nil && at.Rebase != nil && rebasedRound(workspace, at, previous, round.Head) {
			rebased, superseded := at, previous // at moves on with the walk
			made, before = &rebased, &superseded
		}
		still := map[string]bool{}
		for _, assignment := range previous.Candidate.Assignments {
			if id := assignment.Index.AssignmentID; unchanged[id] && assignment.ProjectionDigest == digest[id] {
				since[id], still[id] = previous.Round, true
			}
		}
		unchanged, at = still, previous
	}
	if made == nil {
		return round, true, nil
	}
	rebase := ForkRoundRebase{
		Round: made.Round, Head: made.Candidate.Head, FromRound: before.Round, Onto: made.Rebase.Onto, Branch: made.Rebase.Branch,
		Checks: made.Rebase.ReportedChecks, WrittenFor: map[string]uint64{},
	}
	for id, first := range since {
		if first < made.Round {
			rebase.WrittenFor[taskID[id]] = first
		}
	}
	round.Rebase = &rebase
	return round, true, nil
}

// rebasedRound reports whether made, a round published under a rebase request, is a rebase of the
// round it superseded that the current round's commit head still builds on. A round published while
// a request was open may instead have added commits on top of the superseded one.
func rebasedRound(workspace string, made, superseded forkCandidateRoundRecord, head string) bool {
	if _, err := forkspace.GitOutErr(workspace, "merge-base", "--is-ancestor", made.Rebase.Onto, made.Candidate.Head); err != nil {
		return false
	}
	if _, err := forkspace.GitOutErr(workspace, "merge-base", "--is-ancestor", superseded.Candidate.Head, made.Candidate.Head); err == nil {
		return false // new commits on top of the reviewed ones, not a rebase of them
	}
	_, err := forkspace.GitOutErr(workspace, "merge-base", "--is-ancestor", made.Candidate.Head, head)
	return err == nil
}

// reviewConflictHolds reports whether a review's conflict is still about the commits it was found
// for: the fork is on the reviewed commit the request names, and the parent, both its checked-out
// commit (what a merge meets) and the branch the request names (what the loop rebases onto), is on
// Onto. The fork's identity and candidate are checked by the caller. Anything unreadable does not
// hold: a conflict nobody can tie to the current commits starts no rebase.
func reviewConflictHolds(repo string, manifest forkCandidateManifest, rebase forkCandidateRebase) bool {
	candidate, err := candidateFromManifest(repo, manifest)
	if err != nil || forkspace.GitOut(forkspace.Workspace(repo, manifest.Fork.Name), "rev-parse", "HEAD") != candidate.Head {
		return false
	}
	if forkspace.GitOut(repo, "rev-parse", "HEAD") != rebase.Onto {
		return false
	}
	return rebase.Branch == "HEAD" ||
		forkspace.GitOut(repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+rebase.Branch+"^{commit}") == rebase.Onto
}

// buildsOnReviewedRound is the ancestry fence for the next review round: HEAD descends from the
// reviewed round, or, while that round's open rebase request names a parent commit, from that commit
// with commits of its own. Either way only a full review of the exact new HEAD makes it landable.
func buildsOnReviewedRound(repo string, manifest forkCandidateManifest, reviewedHead, head string) (bool, error) {
	workspace := forkspace.Workspace(repo, manifest.Fork.Name)
	if _, err := forkspace.GitOutErr(workspace, "merge-base", "--is-ancestor", reviewedHead, head); err == nil {
		// New commits on top are reviewed as their diff; a merge among them would be flattened at
		// merge, so it starts no round.
		return straightLine(workspace, reviewedHead, head)
	}
	rebase, err := openForkCandidateRebase(repo, manifest)
	// A skipped commit's request waits for a person, not a rebase, so nothing may build on its onto.
	// Nor on a review conflict's, until the loop confirms it for the commits it rebases.
	if err != nil || rebase == nil || rebase.Cause == RebaseCauseSkipped || rebase.Cause == RebaseCauseReviewConflict ||
		IsolatedRebaseCause(rebase.Cause) || head == rebase.Onto {
		return false, err
	}
	if _, err := forkspace.GitOutErr(workspace, "merge-base", "--is-ancestor", rebase.Onto, head); err != nil {
		return false, nil
	}
	// A rebase leaves a straight line on the parent; one that kept a merge is not finished.
	return straightLine(workspace, rebase.Onto, head)
}

// ErrForkMergeCommits is the fence's refusal of a round whose new commits include a merge commit:
// it builds on what it must, so "no longer descends" would be false.
var ErrForkMergeCommits = errors.New("the fork's new commits include a merge commit, and co:op reviews and merges only a straight line of commits; rebase them into one (git rebase), then run the fork's loop again")

func straightLine(workspace, base, head string) (bool, error) {
	merges, err := MergeCommitsOutside(workspace, base, head)
	if err != nil {
		return false, err
	}
	if len(merges) > 0 {
		return false, ErrForkMergeCommits
	}
	return true, nil
}

// activeRebaseManifest is the manifest a rebase request may be written against: candidate is the
// active, current round.
func activeRebaseManifest(repo string, candidate ForkCandidate) (forkCandidateManifest, error) {
	state, exists, err := readForkCandidateState(repo, candidate.Fork)
	if err != nil || !exists {
		return forkCandidateManifest{}, errors.Join(err, errors.New("fork candidate disappeared before its rebase request"))
	}
	manifest := *state.manifest
	if manifest.Phase != forkCandidateActive || manifest.Current == nil || manifest.Current.ID != candidate.ID {
		return forkCandidateManifest{}, errors.New("fork candidate changed before its rebase request")
	}
	return manifest, nil
}

func newForkCandidateRebase(identity forkspace.Identity, candidateID, onto, branch, cause string) forkCandidateRebase {
	return forkCandidateRebase{
		Version: forkCandidateRebaseVersion, Fork: identity, CandidateID: candidateID, Onto: onto, Branch: branch, Cause: cause,
		CreatedAt: time.Now().UTC(),
	}
}

func writeForkCandidateRebase(repo string, rebase forkCandidateRebase) error {
	if !validRebaseRequest(rebase, rebase.Fork) {
		return errors.New("fork candidate rebase request needs an exact parent commit and branch, and a bounded verification")
	}
	body, err := json.Marshal(rebase)
	if err != nil {
		return err
	}
	// The fork's lifecycle lock file keeps the records folder non-empty, so no release removes it.
	root, err := forkspace.OpenStateRoot(repo, "", true)
	if err != nil {
		return err
	}
	defer root.Close()
	tmp, name, err := forkspace.CreateTempIn(root, "."+rebase.Fork.Name+".candidate-rebase-")
	if err != nil {
		return err
	}
	defer root.Remove(name)
	_, writeErr := tmp.Write(append(body, '\n'))
	if writeErr == nil {
		writeErr = tmp.Sync()
	}
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return root.Rename(name, filepath.Base(forkCandidateRebasePath(repo, rebase.Fork)))
}

// RequestForkCandidateRebaseLocked records that the active reviewed candidate's commits cannot land
// on the parent commit onto, the head of branch, for cause (a RebaseCause value), so the fork's loop
// rebases them there and reviews the result as a new round; a skipped commit's request stops the
// loop for a person instead. It replaces any earlier request. The caller holds the fork lifecycle
// lock and has retired its land journal. What may land does not change: the reviewed candidate stays
// active until the next round is published.
func RequestForkCandidateRebaseLocked(repo string, candidate ForkCandidate, onto, branch, cause string) error {
	if _, err := activeRebaseManifest(repo, candidate); err != nil {
		return err
	}
	return writeForkCandidateRebase(repo, newForkCandidateRebase(candidate.Fork, candidate.ID, onto, branch, cause))
}

// RecordForkReviewConflict records that a review's temporary rebase of the fork's commit forkHead
// onto the parent commit onto, the head of branch, conflicted, so coop fork ls and the fork's loop
// know it without a refused merge. It records only for the active reviewed candidate at exactly
// forkHead, and never over an open request, whose merge or loop knows more. It reports whether it
// recorded one. Nothing in the fork or the parent checkout changes, and what may land does not.
func RecordForkReviewConflict(repo string, identity forkspace.Identity, forkHead, onto, branch string) (bool, error) {
	unlock, err := forkspace.LockState(repo, identity.Name)
	if err != nil {
		return false, err
	}
	defer unlock()
	state, exists, err := readForkCandidateState(repo, identity)
	if err != nil || !exists {
		return false, err
	}
	manifest := *state.manifest
	if manifest.Phase != forkCandidateActive || manifest.Current == nil {
		return false, nil
	}
	candidate, err := candidateFromManifest(repo, manifest)
	if err != nil || candidate.Head != forkHead {
		return false, err
	}
	if open, err := openForkCandidateRebase(repo, manifest); err != nil || open != nil {
		return false, err
	}
	if err := writeForkCandidateRebase(repo, newForkCandidateRebase(identity, candidate.ID, onto, branch, RebaseCauseReviewConflict)); err != nil {
		return false, err
	}
	return true, nil
}

// ConfirmForkReviewConflict makes the active candidate's open review conflict a conflict request,
// which the loop's rebase pass may then move the fork's branch under. It reports false, and changes
// nothing, when no review conflict is open: the fork or the parent moved since the loop read it, so
// the conflict is no longer known and no rebase starts for it.
func ConfirmForkReviewConflict(repo string, candidate ForkCandidate, expected ForkCandidateRebase) (bool, error) {
	unlock, err := forkspace.LockState(repo, candidate.Fork.Name)
	if err != nil {
		return false, err
	}
	defer unlock()
	manifest, err := activeRebaseManifest(repo, candidate)
	if err != nil {
		return false, err
	}
	open, err := openForkCandidateRebase(repo, manifest)
	if err != nil || open == nil || open.Cause != RebaseCauseReviewConflict || open.request() != expected {
		return false, err
	}
	next := *open
	next.Cause = RebaseCauseConflict
	return true, writeForkCandidateRebase(repo, next)
}

// CloseForkCandidateRebaseLocked removes the active candidate's open rebase request, if it has one:
// a later land of exactly the reviewed commits got past the land checks, so whatever the request
// said (a conflict, a changed land, a skipped commit) is no longer true. Only fewer HEADs pass the
// ancestry fence once it is gone. The caller holds the fork lifecycle lock.
func CloseForkCandidateRebaseLocked(repo string, candidate ForkCandidate) error {
	manifest, err := activeRebaseManifest(repo, candidate)
	if err != nil {
		return err
	}
	if open, err := openForkCandidateRebase(repo, manifest); err != nil || open == nil {
		return err
	}
	// The fork's lifecycle lock file keeps the records folder non-empty, so no release removes it.
	root, err := forkspace.OpenStateRoot(repo, "", true)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(filepath.Base(forkCandidateRebasePath(repo, candidate.Fork)))
}

// CloseForkCandidateConflictAfterReview removes the active candidate's open conflict request after a
// review rebased a temporary copy of the fork's commit forkHead onto the parent commit onto with no
// conflict: the conflict an earlier merge met was with another parent commit, or is gone. It closes
// only what that copy checked, read again under the fork's lifecycle lock: forkHead is the reviewed
// commit and the fork is on it, and the parent's HEAD is onto. A request of any other cause stays:
// a clean rebase does not show that a changed land, a skipped commit or a merge commit is gone, and
// a review's own conflict already lapses with its commits. A request also stays while a box of the
// fork is registered: its loop may be about to rebase by it. It reports whether it closed one.
func CloseForkCandidateConflictAfterReview(repo string, identity forkspace.Identity, forkHead, onto string) (bool, error) {
	unlock, err := forkspace.LockState(repo, identity.Name)
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := forkspace.RequireNoRebaseInstall(repo, identity); err != nil {
		return false, err
	}
	state, exists, err := readForkCandidateState(repo, identity)
	if err != nil || !exists {
		return false, err
	}
	manifest := *state.manifest
	if manifest.Phase != forkCandidateActive || manifest.Current == nil {
		return false, nil
	}
	candidate, err := candidateFromManifest(repo, manifest)
	if err != nil || candidate.Head != forkHead {
		return false, err
	}
	if open, err := openForkCandidateRebase(repo, manifest); err != nil || open == nil || open.Cause != RebaseCauseConflict {
		return false, err
	}
	if forkspace.GitOut(forkspace.Workspace(repo, identity.Name), "rev-parse", "HEAD") != forkHead || forkspace.GitOut(repo, "rev-parse", "HEAD") != onto {
		return false, nil
	}
	if forkspace.RequireNoForkExecutionsLocked(repo, identity) != nil {
		return false, nil
	}
	return true, CloseForkCandidateRebaseLocked(repo, candidate)
}

// MarkForkCandidateRebaseSkipped records that the open request's rebase skipped a task's commit,
// because the parent already has its change: no rebase keeps that commit, so from now on the loop
// refuses before any agent runs, and merge and ls say the same.
func MarkForkCandidateRebaseSkipped(repo string, candidate ForkCandidate, expected ForkCandidateRebase) error {
	_, err := updateOpenForkCandidateRebase(repo, candidate, expected, func(next *forkCandidateRebase) {
		next.Cause = RebaseCauseSkipped
	})
	return err
}

// RefreshForkCandidateRebase advances an open request to its branch's new
// tip. Return the exact replacement so the pass can report on it even if
// another merge asks for a rebase immediately after the lock is released.
func RefreshForkCandidateRebase(repo string, candidate ForkCandidate, expected ForkCandidateRebase, onto string) (ForkCandidateRebase, error) {
	return updateOpenForkCandidateRebase(repo, candidate, expected, func(next *forkCandidateRebase) {
		*next = newForkCandidateRebase(candidate.Fork, candidate.ID, onto, next.Branch, next.Cause)
	})
}

// RecordForkCandidateRebaseVerification keeps the checks reported by the
// rebase or check-only pass for this request and this tree.
func RecordForkCandidateRebaseVerification(repo string, candidate ForkCandidate, expected ForkCandidateRebase, tree, verification string) error {
	_, err := updateOpenForkCandidateRebase(repo, candidate, expected, func(next *forkCandidateRebase) {
		next.Verification, next.VerifiedTree = verification, tree
	})
	return err
}

func updateOpenForkCandidateRebase(repo string, candidate ForkCandidate, expected ForkCandidateRebase, change func(*forkCandidateRebase)) (ForkCandidateRebase, error) {
	unlock, err := forkspace.LockState(repo, candidate.Fork.Name)
	if err != nil {
		return ForkCandidateRebase{}, err
	}
	defer unlock()
	manifest, err := activeRebaseManifest(repo, candidate)
	if err != nil {
		return ForkCandidateRebase{}, err
	}
	open, err := openForkCandidateRebase(repo, manifest)
	if err != nil || open == nil {
		return ForkCandidateRebase{}, errors.Join(err, errors.New("fork candidate has no open rebase request"))
	}
	if open.request() != expected {
		return ForkCandidateRebase{}, errors.New("the rebase request changed while this pass was running. Run the loop again to check the current request")
	}
	change(open)
	if err := writeForkCandidateRebase(repo, *open); err != nil {
		return ForkCandidateRebase{}, err
	}
	return open.request(), nil
}

// CopiedBindingProblems compares the Coop-Task bindings of a fork's own commits before they were
// copied onto another base (from..before, the commits a rebase replays) with those after it
// (onto..after), and says what changed, one sentence per binding: a rebase keeps every commit
// message, so each task keeps exactly the bound commits it had, none dropped or doubled, and no
// commit binds a task it did not bind before. Commits without a trailer, such as a fix the rebase
// needed, are not compared. The two bases differ when the parent's commits were rewritten, and for
// an isolated fork, whose private rebase copies its unpublished commits from the published boundary
// onto the parent's HEAD, which shares no history with them.
//
// Both sides are read from raw objects with the audits' own trailer parser, so a shallow file, graft
// or replacement the box writes cannot change what either counts.
func CopiedBindingProblems(workspace, from, before, onto, after string) ([]string, error) {
	was, is, err := bindingCounts(workspace, from, before, onto, after)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(was)+len(is))
	for key := range was {
		keys = append(keys, key)
	}
	for key := range is {
		if _, ok := was[key]; !ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var problems []string
	for _, key := range keys {
		if was[key] != is[key] {
			problems = append(problems, fmt.Sprintf("Coop-Task: %s is on %d commit(s) after the rebase and was on %d before it.", markHidden(key), is[key], was[key]))
		}
	}
	return problems, nil
}

// bindingKey is the binding a raw commit's Coop-Task trailers make, "" for none.
func bindingKey(commit rawReachableAuditCommit) string {
	if len(commit.taskValues) == 0 && !commit.taskBindingInvalid {
		return ""
	}
	key := strings.Join(commit.taskValues, ", ")
	if commit.taskBindingInvalid {
		key = "a malformed trailer (" + key + ")"
	}
	return key
}

// bindingCounts counts the commits of each binding over from..before and onto..after.
func bindingCounts(workspace, from, before, onto, after string) (map[string]int, map[string]int, error) {
	count := func(below, head string) (map[string]int, error) {
		commits, err := rawCommitsOutside(workspace, below, head)
		if err != nil {
			return nil, err
		}
		counts := map[string]int{}
		for _, commit := range commits {
			if key := bindingKey(commit); key != "" {
				counts[key]++
			}
		}
		return counts, nil
	}
	was, err := count(from, before)
	if err != nil {
		return nil, nil, err
	}
	is, err := count(onto, after)
	if err != nil {
		return nil, nil, err
	}
	return was, is, nil
}

// CopiedDroppedTaskCommits is those of the commits shas, from the fork's own commits before they
// were copied (from..before), that bind a task the copy onto..after left with fewer commits: a
// rebase that skipped them lost their task's binding. A commit without a trailer, or one whose task
// kept its commits, is not one. Read from raw objects, like CopiedBindingProblems.
func CopiedDroppedTaskCommits(workspace, from, before, onto, after string, shas []string) ([]string, error) {
	was, is, err := bindingCounts(workspace, from, before, onto, after)
	if err != nil {
		return nil, err
	}
	return boundCommitsAmong(workspace, from, before, shas, func(key string) bool { return is[key] < was[key] })
}

// TaskBoundCommits is those of the commits shas, among onto..head, that carry a Coop-Task binding.
func TaskBoundCommits(workspace, onto, head string, shas []string) ([]string, error) {
	return boundCommitsAmong(workspace, onto, head, shas, func(string) bool { return true })
}

func boundCommitsAmong(workspace, onto, head string, shas []string, keep func(key string) bool) ([]string, error) {
	commits, err := rawCommitsOutside(workspace, onto, head)
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]bool, len(shas))
	for _, sha := range shas {
		wanted[sha] = true
	}
	var bound []string
	for _, commit := range commits {
		if key := bindingKey(commit); wanted[commit.sha] && key != "" && keep(key) {
			bound = append(bound, commit.sha)
		}
	}
	sort.Strings(bound)
	return bound, nil
}

// rawCommitsOutside is every commit in head's history that is not in below's, from raw objects; below
// need not be an ancestor of head. The whole of below's history is read: bounding the walk by commit
// dates, or by Git's own reachability, would trust what a box can write.
func rawCommitsOutside(repo, below, head string) ([]rawReachableAuditCommit, error) {
	older, err := rawReachableAuditCommits(repo, below)
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool, len(older))
	for _, commit := range older {
		known[commit.sha] = true
	}
	commits, err := rawReachableAuditCommitsLimit(repo, head, auditReachableHistoryLimit, auditReachableEdgeLimit, auditReachableByteLimit,
		func(parent string) bool { return known[parent] })
	if err != nil {
		return nil, err
	}
	outside := make([]rawReachableAuditCommit, 0, len(commits))
	for _, commit := range commits {
		if !known[commit.sha] {
			outside = append(outside, commit)
		}
	}
	return outside, nil
}

// ReadForkCandidateRebase returns the fork's open rebase request: from the conflicting merge until
// the rebased round is published, or a land or discard closes it.
func ReadForkCandidateRebase(repo string, identity forkspace.Identity) (ForkCandidateRebase, bool, error) {
	state, exists, err := readForkCandidateState(repo, identity)
	if err != nil || !exists {
		return ForkCandidateRebase{}, false, err
	}
	rebase, err := openForkCandidateRebase(repo, *state.manifest)
	if err != nil || rebase == nil {
		return ForkCandidateRebase{}, false, err
	}
	return rebase.request(), true, nil
}

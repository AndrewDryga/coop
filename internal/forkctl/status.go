package forkctl

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// forkStatus is the at-a-glance state of one fork, joined from its host-owned lifecycle,
// assignment, sandbox-activity, and Git records without relying on an agent-writable queue copy.
type forkStatus struct {
	Name, Agent, Branch, Updated string
	UpdatedAt                    time.Time // when the fork last did something; zero when nothing recorded it
	Running                      bool
	Elsewhere                    string // the system that started the background loop, when another OS did
	Cleanup                      bool
	Active                       int
	Parked                       int
	CleanupSandboxes             int
	UnverifiedSandboxes          int
	Reserved                     bool
	Ready                        bool
	TaskGeneration               forkspace.Generation
	Drift                        candidateDrift // how the branch moved off its reviewed candidate, when Ready
	RebaseBranch                 string         // the parent branch an open rebase request names
	RebaseCause                  string         // why that request was made, a tasks.RebaseCause value
	EmptyDropped                 bool           // an empty rebase lost reviewed work, rather than the branch having it
	Landing                      bool
	Ins, Del                     int
	Dirty                        bool
	PartlyRemoved                bool // its folder is gone while its generation record stays (forkspace.PartlyRemoved)
	Isolated                     bool // made with --isolated: its own Git storage, its commits checked before they merge
	Counts                       tasks.TaskCounts
	// Phases are the fork's assignments as their OWN phase records them. Counts folds reviewing
	// and ready into Done, so it cannot prove a review passed; these can.
	Doing, Reviewing, ReadyTasks, Blocked int
	Problems                              []string
	Cost                                  float64 // total loop spend across the fork's runs, 0 if it never ran
	StartError                            string  // why the fork's first start stopped before its agent ran (see NoteForkStart)
	LoopError                             string  // the current generation's last terminal loop failure
	LoopEnd                               string  // why the current generation's last loop took no task (NoteForkLoopEnd)
	// LaunchWaiting is a box of the fork waiting for a service launch lock now; LaunchWait names what it
	// waits for, in the words the wait itself prints (box.ServiceLaunchBusy).
	LaunchWaiting bool
	LaunchWait    []string
	// Request is a person's latest request for changes (coop fork rework) in this generation.
	Request *forkspace.ChangeRequest
}

// forkReaders bounds how many forks a listing reads at once.
const forkReaders = 8

// readSideBySide calls read with each index below n, forkReaders at a time, and waits for them all.
func readSideBySide(n int, read func(i int)) {
	slots := make(chan struct{}, forkReaders)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			read(i)
		})
	}
	wg.Wait()
}

// gatherForkStatuses is gatherForkStatus for each of names, in their order. One fork's read is a
// handful of Git calls and record files of its own, about a tenth of a second, so forks are read
// side by side.
func (c *Control) gatherForkStatuses(repo string, names []string, projectSnapshot tasks.ProjectSnapshot) []forkStatus {
	statuses := make([]forkStatus, len(names))
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	readSideBySide(len(names), func(i int) {
		statuses[i] = c.gatherForkStatusOver(repo, head, names[i], projectSnapshot)
	})
	return statuses
}

// gatherForkStatus reads one fork's state. Git runs through the hardened fork helpers
// because the tree is agent-controlled (see forkWorkTree for why). projectSnapshot is
// the caller's one read of the project: it walks every task in the queue, so a listing reads it
// once for all its forks.
func (c *Control) gatherForkStatus(repo, name string, projectSnapshot tasks.ProjectSnapshot) forkStatus {
	return c.gatherForkStatusOver(repo, forkspace.GitOut(repo, "rev-parse", "HEAD"), name, projectSnapshot)
}

// gatherForkStatusOver is gatherForkStatus with the project's HEAD, which a listing reads once.
func (c *Control) gatherForkStatusOver(repo, head, name string, projectSnapshot tasks.ProjectSnapshot) forkStatus {
	ws := forkspace.Workspace(repo, name)
	gone := forkspace.WorkspaceGone(repo, name)
	// The saved target, so the listing names the account and model the fork runs, not only its provider.
	agent := forkTargetText(ws)
	if agent == "" {
		agent = "?" // a fork made before agents were remembered
	}
	ins, del := forkspace.WorkspaceChanges(ws)
	var counts tasks.TaskCounts
	var doing, reviewing, readyTasks, blockedTasks int
	var problems []string
	if forkspace.CreationUnfinished(repo, name) {
		// While the creation still runs it holds the lock, and the listing has nothing to report.
		if unlock, free := forkspace.TryLockState(repo, name); free {
			unlock()
			problems = append(problems, "its creation was interrupted; delete it and create it again: coop fork rm "+name)
		}
	}
	identity, hasIdentity, generationErr := forkspace.ReadGeneration(repo, name)
	isolated := false
	if generationErr != nil {
		problems = append(problems, "generation: "+generationErr.Error())
	} else if hasIdentity {
		var err error
		if isolated, err = forkspace.IsolatedGeneration(repo, identity); err != nil {
			problems = append(problems, "generation: "+err.Error())
		}
		if assignments, err := projectSnapshot.ForkAssignments(identity); err == nil {
			for _, assignment := range assignments {
				switch assignment.Record.Fork.Phase {
				case tasks.ForkAssignmentBlocked:
					counts.Blocked++
					blockedTasks++
				case tasks.ForkAssignmentReviewing:
					counts.Done++
					reviewing++
				case tasks.ForkAssignmentReady:
					counts.Done++
					readyTasks++
				default:
					counts.Doing++
					doing++
				}
			}
		} else {
			problems = append(problems, "assignments: "+err.Error())
		}
	}
	running := forkspace.RunningPid(repo, name) != 0
	// A record another operating system wrote names a pid this kernel cannot check, so it is neither
	// running nor left for cleanup: coop fork stop refuses it and says where to stop the loop.
	elsewhere := forkspace.WorkerElsewhere(repo, name)
	cleanup := !running && elsewhere == "" && pathExists(forkspace.PidPath(repo, name))
	active, parked, cleanupSandboxes, unverifiedSandboxes := 0, 0, 0, 0
	reserved, ready, landing := false, false, false
	var taskGeneration forkspace.Generation
	for _, observed := range projectSnapshot.Forks {
		if observed.Name != name || observed.Identity != nil && hasIdentity && *observed.Identity != identity {
			continue
		}
		// A folder that is gone matches no generation, and its state says so instead.
		if observed.Identity != nil && hasIdentity && *observed.Identity == identity && !observed.WorkspaceValid && !gone {
			problems = append(problems, "workspace: generation binding is missing, replaced, or unreadable")
		}
		executionActive, executionParked, executionCleanup, executionUnverified, executionProblems := summarizeForkExecutions(observed.Executions)
		active += executionActive
		parked += executionParked
		cleanupSandboxes += executionCleanup
		unverifiedSandboxes += executionUnverified
		problems = append(problems, executionProblems...)
		reserved = reserved || observed.Reservation != nil
		ready = ready || observed.Candidate
		// Even an unpublished review freezes assignments for this generation.
		if hasIdentity && observed.Identity != nil && *observed.Identity == identity && observed.WorkspaceValid && !gone &&
			observed.CandidatePhase == "" && !observed.Candidate && !observed.CandidateUnknown {
			taskGeneration = identity.Generation
		}
		landing = landing || observed.PendingLand
		cleanup = cleanup || observed.CleanupPending || executionCleanup > 0
	}
	drift, rebaseBranch, rebaseCause, emptyDropped := driftNone, "", "", false
	if ready && hasIdentity && !landing {
		if candidate, ok, err := tasks.ReadForkCandidate(repo, identity); err == nil && ok {
			var open *tasks.ForkCandidateRebase
			// A display: an unreadable request only reads as none.
			rebase, requested, err := tasks.ReadForkCandidateRebase(repo, identity)
			// An isolated fork's merge refusal held for the branch commit that merge met: once the branch
			// moves, only the next merge can tell, so it reads as none until then.
			if requested && tasks.IsolatedRebaseCause(rebase.Cause) && forkspace.GitOut(repo, "rev-parse", "HEAD") != rebase.Onto {
				requested = false
			}
			if err == nil && requested {
				open, rebaseBranch, rebaseCause = &rebase, rebase.Branch, rebase.Cause
				// Count the fork's branch from where it meets the branch, as merge does: not from the
				// fork's old base, which counts the branch's own changes once rebased, nor the work
				// tree, which mid-rebase holds conflict markers merge never sees.
				branchRef := "refs/heads/" + name
				if base := forkspace.GitOut(ws, "merge-base", rebase.Onto, branchRef); base != "" {
					ins, del = forkspace.ParseShortstat(forkspace.GitOut(ws, "diff", "--shortstat", base, branchRef))
				}
			}
			drift = forkCandidateDrift(ws, name, candidate, forkspace.GitOut(ws, "rev-parse", "HEAD"), open)
			// Merge and the loop refuse a shallow fork before anything else, so ls says it first. An
			// isolated fork's merge first reads where its published work ends, then refuses only a
			// shallow file that cuts its unpublished commits, keeping one a shallow clone gave it, so
			// ls asks the same in that order.
			if isolated {
				if refusal := isolatedBoundaryDrift(repo, name, identity); refusal != driftNone {
					drift = refusal
				}
			} else if RefuseShallowFork(ws, name) != nil {
				drift = driftShallow
			}
			if drift == driftEmpty {
				emptyDropped = len(droppedReviewedWork(ws, candidate, open.Onto)) > 0
			}
		}
	}
	var request *forkspace.ChangeRequest
	if hasIdentity {
		if r, ok, err := forkspace.ReadChangeRequest(repo, identity); err != nil {
			problems = append(problems, "request: "+err.Error())
		} else if ok {
			request = &r
		}
	}
	cost, _, err := c.host.forkCost(ws)
	if err != nil {
		problems = append(problems, "cost: "+err.Error())
	}
	updatedAt := forkUpdatedAt(repo, head, ws)
	branch, dirty := forkWorkTree(ws)
	launchWait, launchWaiting := forkspace.LaunchWaits(repo, name)
	return forkStatus{
		Name:                name,
		Agent:               agent,
		Branch:              branch,
		Updated:             forkUpdated(updatedAt),
		UpdatedAt:           updatedAt,
		Running:             running,
		Elsewhere:           elsewhere,
		Cleanup:             cleanup,
		Active:              active,
		Parked:              parked,
		CleanupSandboxes:    cleanupSandboxes,
		UnverifiedSandboxes: unverifiedSandboxes,
		Reserved:            reserved,
		Ready:               ready,
		TaskGeneration:      taskGeneration,
		Drift:               drift,
		RebaseBranch:        rebaseBranch,
		RebaseCause:         rebaseCause,
		EmptyDropped:        emptyDropped,
		Landing:             landing,
		Ins:                 ins,
		Del:                 del,
		Dirty:               dirty,
		PartlyRemoved:       gone && generationErr == nil && hasIdentity, // forkspace.PartlyRemoved, from the reads above
		Isolated:            isolated,
		Counts:              counts,
		Doing:               doing,
		Reviewing:           reviewing,
		ReadyTasks:          readyTasks,
		Blocked:             blockedTasks,
		Problems:            problems,
		LaunchWaiting:       launchWaiting,
		LaunchWait:          launchWait,
		Cost:                cost,
		StartError:          ReadForkStartError(ws),
		LoopError:           readForkLoopError(ws, identity.Generation),
		LoopEnd:             readForkLoopEnd(ws, identity.Generation),
		Request:             request,
	}
}

// neverStarted is a fork whose first start stopped before its agent ran and that has done nothing
// since: the listing says so instead of "idle". Any other state outranks the note.
func (s forkStatus) neverStarted() bool { return s.StartError != "" && s.stateCell() == "idle" }

func summarizeForkExecutions(observations []forkspace.ExecutionObservation) (active, parked, cleanup, unverified int, problems []string) {
	for _, observation := range observations {
		switch {
		case observation.Stale:
			cleanup++
		case !observation.Running && observation.Foreign:
			// Another operating system wrote the record, as a coop in a Linux container sharing this
			// folder does: only a coop there can check it, so the warning says where.
			unverified++
			problems = append(problems, fmt.Sprintf("sandbox %s was started on %s; check it there", observation.Record.ID, forkspace.ProcTokenSystem(observation.Record.Token)))
		case !observation.Running:
			unverified++
			problems = append(problems, fmt.Sprintf("sandbox %s liveness is unverifiable", observation.Record.ID))
		case observation.Active:
			active++
		default:
			parked++
		}
	}
	return active, parked, cleanup, unverified, problems
}

func (s forkStatus) stateCell() string {
	// Only the system that started this loop can check or stop it. Its own sandbox record reads as
	// unverifiable here, and coop fork stop cleans nothing up while its record stands, so name that
	// system rather than "unknown" or "cleanup"; the problems still print below.
	if s.Elsewhere != "" {
		return "elsewhere"
	}
	if s.UnverifiedSandboxes > 0 {
		return "unknown"
	}
	// A stale worker/runtime has one safe, explicit next action even when its workspace or another
	// authority record is damaged. Keep rendering the problem separately, but do not hide cleanup
	// behind "unknown" or operators lose the command that can remove the exact stale authority.
	if s.Cleanup {
		return "cleanup"
	}
	if len(s.Problems) > 0 {
		return "unknown"
	}
	// A box waiting to start its services is the fork's news while it lasts: its loop runs, and does
	// nothing until the boxes holding the lock stop.
	if s.LaunchWaiting {
		return "launch-wait"
	}
	if s.Running {
		return "running"
	}
	if s.Active > 0 {
		return "active"
	}
	if s.Reserved {
		return "session"
	}
	if s.Parked > 0 {
		return "parked"
	}
	if s.Landing {
		return "landing"
	}
	// Its folder is gone and its generation record is not, as a removal that stopped partway leaves
	// them: coop fork rm removes the rest. It comes after the states of a fork that still runs, has a
	// box, or is being merged, which rm refuses or must stop first.
	if s.PartlyRemoved {
		return "partly-removed"
	}
	// Only a textual conflict reads as one; a change that would land changed, or a commit the
	// branch already has, is a change to review or decide.
	if s.Ready && (s.Drift == driftConflicts || s.Drift == driftRebasing && s.RebaseCause == tasks.RebaseCauseConflict) {
		return "conflict"
	}
	if s.Ready && s.Drift != driftNone {
		return "changed"
	}
	if s.Ready {
		return "ready"
	}
	if s.LoopError != "" {
		return "failed"
	}
	return "idle"
}

// stateWords translates one machine state into what it MEANS. The machine value is the JSON
// projection's contract and never changes; this is the sentence a person reads instead of
// decoding a one-word enum. system is where an "elsewhere" loop was started.
func stateWords(state, system string) string {
	switch state {
	case "running":
		return "background loop running"
	case "launch-wait":
		return "waiting to start services"
	case "elsewhere":
		return "background loop started on " + system
	case "active":
		return "agent running"
	case "session":
		return "reserved for a session"
	case "parked":
		return "waiting"
	case "landing":
		return "merging"
	case "ready":
		return "ready to merge"
	case "changed":
		return "changed after review"
	case "conflict":
		return "conflicts with your branch"
	case "failed":
		return "stopped"
	case "partly-removed":
		return "partly removed"
	case "cleanup":
		return "cleanup needed"
	case "unknown":
		return "status unavailable"
	}
	return state
}

// tasksLine is the fork's assignments in their OWN phases. Counts folds reviewing and ready into
// Done, so rendering that number would claim a review passed; each phase speaks for itself here.
// Empty when the fork tracks no task — a dash is a ledger, not information.
func (s forkStatus) tasksLine() string {
	var parts []string
	if s.Doing > 0 {
		parts = append(parts, fmt.Sprintf("%d in progress", s.Doing))
	}
	if s.Reviewing > 0 {
		parts = append(parts, fmt.Sprintf("%d being reviewed", s.Reviewing))
	}
	if s.ReadyTasks > 0 && s.Drift != driftNone {
		parts = append(parts, fmt.Sprintf("%d reviewed", s.ReadyTasks))
	} else if s.ReadyTasks > 0 {
		parts = append(parts, fmt.Sprintf("%d ready to merge", s.ReadyTasks))
	}
	if s.Blocked > 0 {
		parts = append(parts, fmt.Sprintf("%d blocked", s.Blocked))
	}
	return strings.Join(parts, " · ")
}

// driftLine says what moved a reviewed fork off its candidate and where to go next; coop fork merge
// gives the exact commands.
func (s forkStatus) driftLine() string {
	switch s.Drift {
	case driftAhead:
		return "Changed: new commits since its review; review them: coop fork " + s.Name + " --loop"
	case driftRebased:
		return "Changed: rebased onto " + parentBranchWords(s.RebaseBranch) + " since its review; review it: coop fork " + s.Name + " --loop"
	case driftConflicts:
		if s.RebaseCause == tasks.RebaseCauseIsolatedConflict {
			return "Conflicts with " + parentBranchWords(s.RebaseBranch) + "; change it until the fork applies, or discard it (coop fork rm " + s.Name + " --force) and start a new isolated fork"
		}
		return "Conflicts with " + parentBranchWords(s.RebaseBranch) + "; rebase and review: coop fork " + s.Name + " --loop"
	case driftChanged:
		if s.RebaseCause == tasks.RebaseCauseIsolatedChanged {
			return "Changed: its reviewed change would land changed on " + parentBranchWords(s.RebaseBranch) + "; change it until the fork applies as reviewed, or discard it (coop fork rm " + s.Name + " --force) and start a new isolated fork"
		}
		return "Changed: its reviewed change would land changed on " + parentBranchWords(s.RebaseBranch) + "; rebase and review: coop fork " + s.Name + " --loop"
	case driftSkipped:
		return "Changed: " + parentBranchWords(s.RebaseBranch) + "'s history already has one of its task commits, which a rebase skips; coop fork merge " + s.Name + " says how to go on"
	case driftShallow:
		return "Changed: its repository is shallow; coop fork merge " + s.Name + " says how to go on"
	case driftBoundary:
		return "Not mergeable: co:op cannot tell which of its commits your branch already has; coop fork merge " + s.Name + " says why"
	case driftRebasing:
		return "Rebase onto " + parentBranchWords(s.RebaseBranch) + " not finished; rebase and review: coop fork " + s.Name + " --loop"
	case driftMerges:
		return "Changed: its commits include a merge commit; coop fork merge " + s.Name + " names the git rebase that straightens them"
	case driftEmpty:
		if s.EmptyDropped {
			return "Rebase dropped its reviewed work; go back to the reviewed commit (coop fork merge " + s.Name + " names it), then rebase again: coop fork " + s.Name + " --loop"
		}
		return "Rebase left no commits: " + parentBranchWords(s.RebaseBranch) + " already has this work; discard it: coop fork rm " + s.Name + " --force"
	}
	return "Changed: its branch no longer builds on the reviewed commit; coop fork merge " + s.Name + " says how to go on"
}

// changesLine is the diff against the parent branch, saying an uncommitted tree in words rather
// than as an unexplained glyph.
func (s forkStatus) changesLine() string {
	cell := fmt.Sprintf("+%d −%d", s.Ins, s.Del)
	if s.Dirty {
		cell += " · uncommitted changes"
	}
	return cell
}

// launchWaitLine is what a fork's waiting box waits for, as that wait says it in the fork's own log:
// the same title and the boxes running now.
func (s forkStatus) launchWaitLine() string {
	title, details := (&box.ServiceLaunchBusy{Boxes: s.LaunchWait}).Say()
	if len(s.LaunchWait) == 0 {
		return title + "."
	}
	return title + ". " + details[0]
}

// costLine is the fork's reported loop spend, or "" when nothing was reported — never $0.00,
// which would read as a free fork.
func (s forkStatus) costLine() string {
	if s.Cost == 0 {
		return ""
	}
	return fmt.Sprintf("$%.2f", s.Cost)
}

// ForkState is fork name's state as coop fork ls reads it: the machine value (stateCell) and the
// words the listing prints for it.
func (c *Control) ForkState(repo, name string) (state, words string) {
	s := c.gatherForkStatus(repo, name, tasks.ReadProjectSnapshot(repo, nil))
	state = s.stateCell()
	return state, stateWords(state, s.Elsewhere)
}

// requestState is where a person's request for changes stands: "working" while the fork's loop runs
// on it, "answered" once the fork published a reviewed round after it, "waiting" while a task of the
// fork waits for a decision, else "not_answered". Empty without a request.
func (s forkStatus) requestState() string {
	switch {
	case s.Request == nil:
		return ""
	case s.Request.AnsweredAt != nil:
		return "answered"
	case s.Running:
		return "working"
	case s.Blocked > 0:
		return "waiting"
	}
	return "not_answered"
}

// requestLine is the listing's "Requested changes:" row, or "" while the state words already say it.
func (s forkStatus) requestLine() string {
	switch s.requestState() {
	case "answered":
		return "answered " + ui.Ago(*s.Request.AnsweredAt)
	case "waiting":
		return "waiting for your decision"
	case "not_answered":
		return "not answered"
	}
	return ""
}

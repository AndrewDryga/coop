package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// watchInterrupt gives SIGINT its two-stage stop. A termination signal is always hard, including
// when it arrives first, because TERM/HUP callers cannot be expected to signal twice.
func watchInterrupt(sig <-chan os.Signal, onSoft, onHard func()) {
	first, ok := <-sig
	if !ok {
		return
	}
	if first != os.Interrupt {
		onHard()
		return
	}
	onSoft()
	if _, ok := <-sig; !ok {
		return
	}
	onHard()
}

// loopInterruptInfo prints a stop notice. On the plain line-oriented path it starts on a fresh
// line, because an interactive terminal may echo Ctrl-C as literal ^C at the current cursor
// without advancing it — without the leading newline, coop's notice is glued to that echo (or to
// a partial agent line). While the loop's live bar is up, the region positions lines itself (and
// wipes the echo on its next repaint), and a raw newline would desync the region's cursor
// bookkeeping — so there the notice goes through ui alone.
func loopInterruptInfo(lines ...string) {
	if !ui.LiveActive() {
		fmt.Fprintln(os.Stderr)
	}
	for _, line := range lines {
		ui.Note("%s", line)
	}
}

type loopTaskLimit struct {
	max int
	// chosen is the tasks a --task run still has to work, in the order given. only is set for such
	// a run: it takes no task outside the list, and it ends when the list is empty.
	chosen []string
	only   bool
	// refused counts the chosen tasks in a row that could not start; a settled task resets it.
	// unstarted is the chosen tasks the run gave up on, for the closing report. handedOff is the
	// chosen tasks a worker handed to a host session: they started, and now wait for the host.
	refused      int
	unstarted    []string
	handedOff    []taskLine
	settled      int
	currentID    string
	currentRoot  string
	currentTitle string
	lastTitle    string
	lastState    string
}

func (l *loopTaskLimit) enabled() bool { return l.max > 0 }

func (l *loopTaskLimit) scope() string {
	if !l.enabled() {
		return ""
	}
	return l.currentID
}

func (l *loopTaskLimit) assign(root, id, title string) {
	if l.enabled() && l.currentID == "" {
		l.currentRoot, l.currentID, l.currentTitle = root, id, title
	}
}

func (l *loopTaskLimit) clearSelection() {
	l.currentRoot, l.currentID, l.currentTitle = "", "", ""
}

// chooseTasks limits the run to these tasks: it works each once, then pauses like --max-tasks.
func chooseTasks(ids []string) loopTaskLimit {
	return loopTaskLimit{max: len(ids), chosen: append([]string(nil), ids...), only: true}
}

// nextChosen is the chosen task to assign when none is selected, or "".
func (l *loopTaskLimit) nextChosen() string {
	if len(l.chosen) == 0 {
		return ""
	}
	return l.chosen[0]
}

// dropChosen takes a task off the list: it settled, or it cannot be worked now.
func (l *loopTaskLimit) dropChosen(id string) {
	for i, chosen := range l.chosen {
		if chosen == id {
			l.chosen = append(l.chosen[:i:i], l.chosen[i+1:]...)
			return
		}
	}
}

// deferChosen moves a chosen task that cannot start now to the end of the list: a task ahead of
// it may be what it waits on. Once every remaining task was refused in a row, none can start in
// this run, and they all leave the list.
func (l *loopTaskLimit) deferChosen(id string) {
	l.dropChosen(id)
	l.chosen = append(l.chosen, id)
	l.refused++
	if l.refused >= len(l.chosen) {
		l.unstarted, l.chosen = append(l.unstarted, l.chosen...), nil
	}
}

// handOff ends the selected task's turn after its worker handed it to a host session. A --task run
// worked it once and drops it from the list: until a person resumes it, no box can take it again.
func (l *loopTaskLimit) handOff(task taskLine) {
	if l.only && task.id == l.currentID {
		l.handedOff = append(l.handedOff, task)
		l.dropChosen(task.id)
	}
	l.clearSelection()
}

// exhausted reports a --task run with no chosen task left to work or to wait on.
func (l *loopTaskLimit) exhausted() bool {
	return l.only && l.currentID == "" && len(l.chosen) == 0
}

// observe counts the selected task only after its post-iteration audit has left it done or blocked.
// A reopened task stays selected; reaching the limit retains the last task for the closing banner.
func (l *loopTaskLimit) observe(snapshot map[string]string) (bool, error) {
	if l.scope() == "" {
		return false, nil
	}
	state, ok := snapshot[l.currentID]
	if !ok {
		return false, fmt.Errorf("task-limited run lost task %s from the queue — inspect `coop tasks` before retrying", l.currentID)
	}
	if state == tasks.StateTodo {
		// Its worker handed it back to wait for another task (tasks_wait). It did not settle, so it
		// does not count, but the run may take other work meanwhile. A chosen task goes to the end
		// of the list, behind the chosen tasks that are ready.
		if l.only {
			id := l.currentID
			l.dropChosen(id)
			l.chosen = append(l.chosen, id)
		}
		l.clearSelection()
		return false, nil
	}
	if state != tasks.StateDone && state != tasks.StateBlocked {
		return false, nil
	}
	l.settled++
	l.refused = 0
	l.lastTitle, l.lastState = l.currentTitle, state
	l.dropChosen(l.currentID)
	if l.settled >= l.max {
		return true, nil
	}
	l.clearSelection()
	return false, nil
}

// Run works spec's task queues unattended until nothing actionable remains (todo/ and
// in_progress/ both empty), then (unless a custom work.command is set) runs a signoff pass over the
// results; if the review reopens anything, the loop drains and reviews again until a review reopens
// nothing (accepted) or the round cap (signoffRoundCap) is hit, which blocks the stuck task
// for a human. A model rate/usage limit is not a failure: the loop waits for the
// reset — parsed from the agent's own output when possible — and retries, so a long run
// survives the limit. A task left in in_progress/ by an interrupted iteration is continued (the
// work prompt points the next agent at its uncommitted partial work), not stranded; a
// run that completes no task for maxStalls iterations stops rather than spinning.
// spec.ForkName is non-empty only for a detached fork loop — it labels each iteration's box so
// `coop fork stop` can tear the container down by label (see box.RunSpec.ForkName); the local
// `coop loop` leaves it "".
// spec.Peers opts every iteration into the second-opinion directive: the box mounts the authed
// peers' credentials and the coop-consult wrapper, so an unattended lead can ask registered peers
// on hard calls — the orchestrator pattern running headless. Off by default: it widens the
// credential scope, so mounting peers into every loop box stays a deliberate choice.
func (c *Control) Run(spec RunSpec) (exit int, result error) {
	var activeWorker *forkWorkerAttempt
	defer func() {
		if err := activeWorker.park(); err != nil {
			exit, result = 1, errors.Join(result, err)
		}
	}()
	c.preset, c.forkOwner, c.forkGeneration = spec.Preset, spec.ForkOwner, spec.ForkGeneration
	c.publishReview = spec.PublishReview
	c.activityRepo, c.activityKind, c.activityTask, c.forkWorker = spec.ActivityRepo, spec.ActivityKind, spec.ActivityTask, spec.ForkWorker
	c.proposalOutbox, c.logMarks = spec.ProposalOutbox, spec.MarkLog
	c.markLog("") // a fork loop runs passes one after another, and their output is no task's
	repo, img, agent, forkName := spec.Repo, spec.Image, spec.Agent, spec.ForkName
	if c.activityRepo == "" {
		c.activityRepo = repo
	}
	if c.activityKind == "" {
		if forkName == "" {
			c.activityKind = forkspace.ExecutionLocalLoop
		} else {
			c.activityKind = forkspace.ExecutionForkLoop
		}
	}
	rot, queues, sink, peers := spec.Rotation, spec.Queues, spec.Sink, spec.Peers
	// Pre-flight makes more work ready, and a review-only run takes none of it.
	debugOnFail, preflight, maxTasks := spec.DebugOnFail, spec.Preflight && !spec.ReviewOnly, spec.MaxTasks
	hosts := make([]string, len(queues)) // the queues' absolute host paths
	scopes := make(map[string]string, len(queues))
	for i, q := range queues {
		hosts[i] = filepath.Join(repo, q)
		scopes[hosts[i]] = queueScope(q) // the subproject each task's id is shown beside
	}
	// The one command that continues this exact run, quoted wherever a report tells the reader
	// how to carry on. Supplied by the launch, so a fork loop names its own form.
	continueCmd := spec.Continue
	if continueCmd == "" {
		continueCmd = "coop loop"
	}
	// The command that gives a pending final review the prompts in .agent/loop.yaml when the ones it
	// stored cannot fit a box (RereadReviewPrompts). A fork resumes its loop and has no such option.
	rereadCmd := ""
	if forkName == "" {
		rereadCmd = continueCmd + " --reread-prompts"
	}
	// Stable per-run task numbering: a retry keeps the ordinal a reader already saw, and the
	// signoff's iteration counter never renumbers the work.
	ordinals := newTaskOrdinals()
	var completedLines []taskLine
	if c.proposalOutbox != "" {
		proposalRoot := c.proposalOutboxPath(repo)
		rel, relErr := filepath.Rel(repo, proposalRoot)
		info, statErr := os.Lstat(proposalRoot)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) ||
			statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return 1, errors.Join(relErr, statErr, errors.New("fork task proposal outbox is outside the checkout or not a real directory"))
		}
	}
	queueExists := false
	for _, host := range hosts {
		// The box's task tools refuse a queue reached through a link, such as a subproject folder
		// that is one or a link an earlier box left, so the loop refuses it here rather than run an
		// iteration whose every task call fails. A missing queue reads as empty and is skipped.
		if _, readErr := tasks.ReadTaskTreeBelow(repo, host); readErr != nil {
			return 1, readErr
		}
		if _, statErr := os.Lstat(host); errors.Is(statErr, os.ErrNotExist) {
			continue
		} else if statErr != nil {
			return 1, statErr
		}
		queueExists = true
	}
	if !queueExists {
		return -1, fmt.Errorf("no task queue found (%s) — run 'coop init' or pass --tasks", strings.Join(queues, ", "))
	}
	// One loop per checkout, claimed before ANY queue state is touched — the reconcilers just
	// below already mutate it. Per-worktree, so parallel forks stay independent (see lockLoopCheckout).
	releaseCheckout, markCheckoutStopping, err := lockLoopCheckout(c.cfg, repo)
	if err != nil {
		return 1, err
	}
	defer releaseCheckout()
	// The final review takes every task closed during the run as a subject, so a close that accepts
	// several commits carrying one task's trailer must see that a loop runs, between iterations too.
	releaseRun, err := tasks.HoldLoopRun(repo)
	if err != nil {
		return 1, err
	}
	defer func() { _ = releaseRun() }()
	startupProject, err := project.Load(repo)
	if err != nil {
		return 1, err
	}
	// A task may edit project.yaml, but it cannot narrow its own protected review. Legitimate
	// gate_sources changes take effect on the next loop start, like loop.yaml changes do.
	gateSources := slices.Clone(startupProject.GateSources)
	// The range audit reads commits, and a work box can leave a gate file changed with none. This
	// finds those files, and the protected audit below reads them with the committed ones.
	workGuard := &hostFileGuard{}
	if _, fork, bindErr := forkspace.ResolveProjectBinding(repo); bindErr == nil && fork != nil {
		workGuard.inFork = true
	}
	c.workGuard = workGuard
	gateRepo := repo
	uncommittedGate := tasks.NewUncommittedGate(repo, gateSources, workGuard.boxCannotWrite)
	// .agent/loop.yaml is the committed loop config (prompts, per-step models, settings). A bad file
	// fails the run here, before any box work. Absent → an empty config (all built-in defaults).
	// The snapshot pins this ONE read for the whole run — announced here so every log names the
	// exact config the run derives from, and checked for drift before each later box launch: a
	// mid-run edit warns "restart to apply" instead of silently never applying (or, worse,
	// hot-reloading half of a coherent ladders+prompts+caps+writes derivation).
	lc, cfgSnap, err := loopcfg.LoadSnapshot(repo)
	if err != nil {
		return 1, err
	}
	if err := c.checkReviewLadders(repo, lc); err != nil {
		return 1, err
	}
	currentSignoff, currentVerify := lc.Signoff, lc.Verify
	currentSignoff.Agent = slices.Clone(currentSignoff.Agent)
	currentVerify.Agent = slices.Clone(currentVerify.Agent)
	// rereadPrompt gives a review stage whose prompt does not fit a box (err) the prompt in
	// .agent/loop.yaml, current, in place of its stored one (see rereadsPrompt), in memory only: the
	// pending review keeps the stored one. It reports whether the prompt changed.
	rereadPrompt := func(err error, stored *string, current, stage, setting string) bool {
		if !rereadsPrompt(spec.RereadReviewPrompts, *stored, current, err) {
			return false
		}
		*stored = current
		ui.Note("The %s uses %s from .agent/loop.yaml in place of the stored one.", stage, setting)
		return true
	}
	currentMCPFile := c.cfg.MCPFile
	currentMCPDisabled := lc.MCPDisabled() || currentMCPFile == ""
	ui.Note("%s", loopConfigLine(cfgSnap.Configured()))
	// loop.yaml `mcp: false` runs EVERY stage's box without the shared MCP config — the schemas
	// ride at the front of each model request, so a drain that doesn't need those tools shouldn't
	// pay for them each iteration. Sitting here (not cmdLoop) it covers fork loops too. Blanking
	// MCPFile is the one switch the box snapshot boundary keys off; the loop owns this process, so
	// nothing else reads the config after it. Caveat: a verify: pass whose e2e
	// depends on MCP tooling needs mcp left on — repo-local e2e via bash is unaffected.
	var recoveredReviewCompletions []string
	// A fork's candidate review and its rebase pass hold no task, so they settle no queue state.
	candidatePass := spec.CandidateReview != nil || spec.Rebase != nil
	if !candidatePass {
		if err := tasks.RecoverInterruptedCompletions(hosts, recoverLocalCompletion(repo)); err != nil {
			return 1, fmt.Errorf("recover interrupted completion: %w", err)
		}
		recoveredReviewCompletions, err = tasks.ReconcileCompletionWindowsWithActivity(hosts)
		if err != nil {
			return 1, fmt.Errorf("recover interrupted completion window: %w", err)
		}
	}
	// A subject that left the archive without host review authority can never resume its review:
	// the loop start drops that review and returns the task to the queue instead of refusing here.
	// A fork's candidate review only reads, so it keeps the strict load.
	loadCohort := tasks.RecoverPendingReviews
	if candidatePass {
		loadCohort = tasks.LoadPendingReviews
	}
	pendingReview, err := loadCohort(repo, hosts)
	if err != nil {
		return 1, fmt.Errorf("recover pending final review: %w", err)
	}
	noteDroppedFinalReviews(pendingReview.Dropped)
	recoveredReviewCompletions = withoutReviewIDs(recoveredReviewCompletions, otherReviewIDs(pendingReview))
	deferredReviews := hasOtherPendingReviews(pendingReview)
	duplicates, err := tasks.NonArchivedDuplicateTaskIDs(hosts)
	if err != nil {
		return 1, err
	}
	if len(duplicates) > 0 {
		return 1, fmt.Errorf("aggregated loop cannot safely distinguish non-archived task id(s) present in multiple queues: %s — rename the duplicates or select one queue with --tasks", strings.Join(duplicates, ", "))
	}
	for _, r := range pendingReview.Subjects {
		if u := r.ForkUpdate; u != nil && u.Custom {
			// Installation finished before the controller could accept the
			// projection. Resume even if work.command has since changed.
			if err := c.resumeForkCommand(spec, hosts, pendingReview); err != nil {
				return 1, err
			}
			return 0, nil
		}
	}
	resumingCohort := len(pendingReview.Subjects) > 0
	var restored restoredReviewers
	if resumingCohort {
		restored = applyStoredReviewPlan(lc, pendingReview.Plan)
	}
	activeMCPDisabled := currentMCPDisabled
	if resumingCohort {
		activeMCPDisabled = pendingReview.Plan.MCPDisabled
	}
	if activeMCPDisabled {
		c.cfg.MCPFile = ""
	} else {
		c.cfg.MCPFile = currentMCPFile
	}
	currentCustom := slices.Clone(lc.Work.Command)
	var custom []string
	if !resumingCohort {
		custom = slices.Clone(currentCustom)
	}
	if spec.CandidateReview != nil {
		if len(spec.ReviewTasks) > 0 || resumingCohort {
			return 1, errors.New("fork candidate review cannot share generic pending-review state")
		}
		if len(currentCustom) > 0 {
			return 1, errors.New("fork candidate review requires the built-in loop reviewer; remove work.command")
		}
		ids := spec.CandidateReview.TaskIDs
		if spec.CandidateReview.CandidateID == "" || spec.CandidateReview.Head == "" ||
			spec.CandidateReview.Tree == "" || spec.CandidateReview.Round == 0 || len(ids) == 0 ||
			!slices.IsSorted(ids) || slices.Contains(ids, "") {
			return 1, errors.New("invalid fork candidate review specification")
		}
		for i := 1; i < len(ids); i++ {
			if ids[i] == ids[i-1] {
				return 1, errors.New("fork candidate review has duplicate task subjects")
			}
		}
	}
	if spec.Rebase != nil {
		if spec.CandidateReview != nil || len(spec.ReviewTasks) > 0 || resumingCohort {
			return 1, errors.New("a fork's rebase pass cannot share review state")
		}
		if len(currentCustom) > 0 {
			return 1, errors.New("a fork's rebase pass requires the built-in loop agent; remove work.command")
		}
		if spec.Rebase.Branch == "" || spec.Rebase.ParentBranch == "" || !forkspace.ValidObjectID(spec.Rebase.Onto) {
			return 1, errors.New("invalid fork rebase specification")
		}
	}
	if len(spec.ReviewTasks) > 0 && len(currentCustom) > 0 {
		return 1, errors.New("--review-task requires the built-in loop review; remove work.command or omit the import")
	}
	// An offline run reaches no provider, so a built-in agent there fails every attempt, and the
	// failure reads like a lost sign-in. This run's own --egress offline is refused as input before
	// any box starts; an offline mode from COOP_EGRESS or the project runs as before.
	if mode := spec.Network.InvocationMode; mode != nil && mode.Word() == "offline" && len(custom) == 0 {
		return 2, offlineLoopRefusal(agent)
	}
	limit := loopTaskLimit{max: maxTasks}
	if len(spec.OnlyTasks) > 0 {
		limit = chooseTasks(spec.OnlyTasks)
	}
	// A run with no actionable work and no review to settle is a pure host-side no-op: it does not
	// need an image, must not launch a configured preflight agent, and has no review verdict to
	// claim. Its built-in preflight may first unblock answered decisions, since that is host-only
	// and can make work actionable. A todo task that cannot start before its not_before time is no
	// work for this run either.
	preflightBuiltinRan := false
	var builtinResult preflightResult
	if preflight && len(custom) == 0 && !resumingCohort {
		builtinResult, err = builtinPreflight(repo, hosts)
		if err != nil {
			return 1, err
		}
		preflightBuiltinRan = true
	}
	{
		cf, err := tasks.QueueProgress(hosts)
		if err != nil {
			return 1, err
		}
		early, err := readNotYetDue(hosts)
		if err != nil {
			return 1, err
		}
		noReview := len(spec.ReviewTasks) == 0 && len(pendingReview.Subjects) == 0 && len(recoveredReviewCompletions) == 0
		// A review-only run with no review to settle is done, whatever the queue holds.
		if spec.ReviewOnly && noReview {
			return c.closeReviewOnly(hosts, scopes, pendingReview, nil, false, false, continueCmd)
		}
		if early.unfinished(cf) == 0 && noReview && !candidatePass {
			if preflightBuiltinRan {
				printPreflight(hosts, builtinResult)
			}
			c.closeWith(func() { printNoActionableTasks(cf, early) })
			return loopExitCode(cf, early), nil
		}
		if noReview && !candidatePass && early.unfinished(cf) > 0 {
			actionable, blocked, reportErr := queueTaskLines(hosts, scopes, early, c.forkOwner != "")
			if reportErr != nil {
				return 1, reportErr
			}
			if hostOnly(actionable) && len(actionable) == early.unfinished(cf) {
				c.closeWith(func() { printFinalVerdict(cf, actionable, blocked, early, continueCmd, false) })
				return 1, nil
			}
		}
	}
	// Every built-in provider streams JSON that coop decodes into the same live lines — on a
	// TTY and on redirected runs alike, since the stream also feeds the provider watchdog. Only
	// a custom work.command keeps plain text output.
	// signoff.prompt APPENDS to the built-in senior review (it never replaces it).
	health := newLoopHealth() // per-task risk signals (reopens and gate edits) accumulated across the run
	audits := newAuditEvidenceStore()
	// The signoff pass (end-of-loop) and between-tasks audits both run only under the signoff-aware
	// agent form, not a custom work.command. Ordinary between review is opt-in; a completed task that
	// changed a protected gate path gets the narrow built-in audit even when it is off.
	currentBetweenEnabled := len(currentCustom) == 0 && lc.Between.Enabled
	betweenEnabled := currentBetweenEnabled && !resumingCohort
	// Per-stage signoff/between rotations from .agent/loop.yaml — each runs on its OWN configured
	// provider/model/effort/account and rotates its own fallback ladder on a limit (NOT a model name
	// pasted onto the work provider). An unset stage falls back: between → signoff → the work loop.
	// A stage with no account to run fails like the work rotation in cmdLoop: -1 lets the error set
	// the exit code, 1 here, since neither a missing login nor an unreadable folder is rejected input.
	activeRotations, err := c.resolveReviewRotations(repo, lc, agent, rot, restored)
	if err != nil {
		return -1, err
	}
	verifyEnabled := len(custom) == 0 && lc.Verify.Enabled
	currentRotations := activeRotations
	if resumingCohort {
		currentConfig := *lc
		currentConfig.Signoff, currentConfig.Verify = currentSignoff, currentVerify
		currentRotations, err = c.resolveReviewRotations(repo, &currentConfig, agent, rot, restoredReviewers{})
		if err != nil {
			return -1, fmt.Errorf("current %w", err)
		}
	}
	currentVerifyEnabled := len(currentCustom) == 0 && currentVerify.Enabled
	// A preset's roles ride every box this run starts, work and review alike, so every lead those
	// boxes may run under must host its native roles as written — refused now, not demoted later. A
	// stage that cannot start a box (verify switched off; no review under a custom work.command)
	// is not asked; box.Run still refuses any box that slips past. Like box.Run's, the refusal fails
	// the job (exit 1), since nothing typed is wrong: a bare `coop loop` meets it through
	// .agent/loop.yaml, and the fix is an edit to the preset or that file.
	if c.preset != nil {
		for _, stage := range []struct {
			name string
			rot  *ladder.Rotation
			runs bool
		}{{"work", rot, true},
			{"signoff", activeRotations.signoff, len(custom) == 0 || spec.CandidateReview != nil}, {"between", activeRotations.between, len(custom) == 0},
			{"verify", activeRotations.verify, verifyEnabled}, {"current signoff", currentRotations.signoff, len(currentCustom) == 0},
			{"current between", currentRotations.between, len(currentCustom) == 0}, {"current verify", currentRotations.verify, currentVerifyEnabled}} {
			if stage.rot == nil || !stage.runs {
				continue
			}
			var leads []string
			for _, target := range stage.rot.Targets() {
				if err := c.preset.CheckAccount(target); err != nil {
					return -1, fmt.Errorf("%s agent: %w", stage.name, err)
				}
				leads = append(leads, target.Provider)
			}
			if err := c.preset.CheckLeads(leads...); err != nil {
				return -1, fmt.Errorf("%s agent: %w", stage.name, err)
			}
		}
	}
	// Restricted networking is admitted ONCE, here, for the whole run: the
	// operator's --egress choice, the project's approved requests, and the core
	// endpoints of every rung this run may rotate onto are frozen into one policy,
	// and every box below launches under it (see runBox). Re-admitting per
	// iteration would let an approval or a config edit landing at 3am change what
	// an unattended run may reach — and a rotation would have to re-qualify
	// mid-drain. An open or offline run gets a nil capture.
	c.net = newNetworkLog()
	defer c.net.summary()
	admission := networkAdmissionSpec(c.cfg, repo, img, agent, c.preset, peers, rot, activeRotations.signoff, activeRotations.between, activeRotations.verify,
		currentRotations.signoff, currentRotations.between, currentRotations.verify)
	capture, err := box.AdmitNetwork(c.cfg, c.rt, admission, spec.Network)
	if err != nil {
		return 1, err
	}
	defer capture.Close()
	c.capture = capture
	c.repairCapture, err = admitRepair(capture.GrantsServices, func() (*box.CapturedEgress, error) {
		// None of the person's flags either: a rules file may name a service.
		return box.AdmitHoldingNetwork(c.cfg.Clone(), c.rt, admission, box.NetworkAdmission{})
	})
	if err != nil {
		return 1, err
	}
	defer c.repairCapture.Close()
	var nudges []string
	if capture == nil {
		// Only now is the run's network mode final: an open run builds its missing toolchain image.
		if err := box.EnsureToolchainImage(c.rt, c.cfg, repo, img, "", os.Stderr); err != nil {
			return -1, err
		}
		if !box.ImageExists(c.rt, img) {
			// Same rule as requireLaunchImage: a dead daemon looks exactly like a missing image, and an
			// overnight drain that dies on "run 'coop build'" hides the real cause until morning.
			if err := c.rt.EnsureDaemon(); err != nil {
				return -1, err
			}
			if img == c.cfg.BaseImage {
				return -1, fmt.Errorf("image %q not built — run 'coop build --egress open' in a directory without a project Dockerfile", img)
			}
			return -1, fmt.Errorf("image %q not built — run 'coop build --egress open'", img)
		}
		// Staleness is computed before setup narration but printed only after the stop handler exists.
		// A missing image remains the hard failure above, never a prettier stale-image warning.
		nudges = box.StalenessNudges(c.cfg, repo, img)
	}
	// A per-run id keys this run's telemetry file (.agent/runs/<runid>.jsonl) — one JSON-Lines
	// record per stage, so the harness's own behavior (which target ran, reopen/retry counts) is
	// measurable. Best-effort throughout; a telemetry hiccup never touches the work.
	runid := randid.Hex(8)
	c.runID = runid
	c.usage = nil
	c.loopNote = nil
	if !candidatePass { // a candidate pass holds no task, so it leaves the last run's note
		c.loopNote = tasks.NoteLoopRun(hosts, runid)
	}
	preparedServices := ""
	servicesSeen := loopServiceFingerprint(repo, c.activityRepo) != ""
	servicesCleaned := false
	cleanupServices := func() {
		if servicesCleaned {
			return
		}
		servicesCleaned = true
		if !servicesSeen && preparedServices == "" && loopServiceFingerprint(repo, c.activityRepo) == "" {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if cleanupErr := box.StopServicesForOwner(cleanupCtx, c.rt, repo, c.activityRepo, runid, true); cleanupErr != nil {
			ui.Warn("could not clean up this loop's private services: %v", cleanupErr)
		}
	}
	defer cleanupServices()
	c.peerLedger = false
	if len(peers) > 0 || c.preset != nil {
		peer, peerErr := openPeerLedger(repo, runid)
		if peerErr != nil {
			ui.Warn("telemetry: could not prepare peer usage for this run: %v", peerErr)
		} else {
			c.peerLedger, c.peerFile = true, peer
			defer func() {
				c.peerLedger, c.peerFile = false, nil
				if info, err := os.Lstat(peer.Name()); err == nil {
					if held, err := peer.Stat(); err == nil && os.SameFile(info, held) {
						removeEmptyPeerRecordFile(peer.Name())
					}
				}
				peer.Close()
			}()
		}
	}
	c.streamSeq, c.streamOff = 0, false
	// iterCmd builds one iteration's command: a raw work.command override if set,
	// otherwise the chosen agent's headless form carrying the work/signoff prompt. It runs
	// exactly once per box launch — work, pre-flight, and every review attempt — so it is also
	// the stage-launch boundary where loop.yaml drift is announced (once per new digest); the
	// run itself stays on its startup snapshot.
	iterCmd := func(iterAgent, prompt string) ([]string, bool, bool) {
		if cause, drifted := cfgSnap.Drift(); drifted {
			ui.Alert("Loop settings changed", cause)
		}
		var cmd []string
		if len(custom) == 0 {
			cmd = c.agentLoopCmd(iterAgent, prompt)
		}
		command, streaming := IterationCommand(iterAgent, cmd, custom)
		return command, streaming, len(custom) == 0
	}
	reviewCmd := func(iterAgent, prompt, sessionID string, resume bool) ([]string, bool, bool) {
		if cause, drifted := cfgSnap.Drift(); drifted {
			ui.Alert("Loop settings changed", cause)
		}
		ag, ok := agents.Get(iterAgent)
		if !ok || len(custom) != 0 {
			return nil, false, false
		}
		cmd, ok := ag.HeadlessSession(c.cfg, prompt, sessionID, resume)
		if !ok {
			return nil, false, false
		}
		command, streaming := IterationCommand(iterAgent, cmd, nil)
		return command, streaming, true
	}
	// Two-stage stop for every loop — a plain `coop loop`, a foreground `coop fork <name> --loop`,
	// or one a supervisor runs without a terminal: the first SIGINT (Ctrl-C) finishes the current
	// iteration and its review, then stops before the next; a second stops now (tears the box
	// down). TERM and HUP are always hard, so `docker stop` and `coop fork stop` (SIGTERM to a
	// detached worker) still tear down at once. Every built-in attempt runs the box in its own
	// cancelable process group for the provider watchdog, so a delivered signal does not take the
	// box down with coop: a hard stop cancels the box context, and the run tears down cleanly
	// instead of exiting and orphaning it.
	var softStop atomic.Bool
	wake := make(chan struct{}) // closed on the first stop signal so any in-progress wait returns at once
	var wakeOnce sync.Once
	requestStop := func() {
		softStop.Store(true)
		if spec.StopRequested != nil {
			spec.StopRequested.Store(true)
		}
		wakeOnce.Do(func() { close(wake) })
		c.loopNote.Stopped() // only a signal asks for a stop: Ctrl-C, or coop fork stop
	}
	interactive := ui.IsTerminal(os.Stdin)
	finishing, finishes := softStopWords(spec)
	var iterCtx context.Context
	{
		ctx, cancel := context.WithCancel(context.Background())
		iterCtx = ctx
		defer cancel()
		// Without a terminal there is no Ctrl-C to press again, so the notices name the signals.
		again, now := "Press Ctrl-C again to stop immediately.", "Stopping immediately."
		if !interactive {
			again, now = "Send SIGINT again or SIGTERM to stop immediately.", "Stop requested. Removing this attempt's box, then exiting."
		}
		sig := make(chan os.Signal, 2)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		go watchInterrupt(sig,
			func() {
				requestStop()
				loopInterruptInfo(finishing, again)
			},
			func() {
				markCheckoutStopping() // a loop started during the teardown waits for it (lockLoopCheckout)
				loopInterruptInfo(now)
				requestStop()
				cancel()
			})
		defer func() { signal.Stop(sig); close(sig) }()
	}
	if interactive && !limit.enabled() {
		ui.Note("")
		ui.Note("%s Press again to stop immediately.", finishes)
	}
	// A previous run of THIS checkout may have been killed with its box still up. The host returns
	// only verified cleanup counts so the loop can narrate them as one preparation section.
	preparation := c.host.sweepOrphanBoxes(repo)
	stopAwake, awake := armKeepAwake(c.cfg)
	defer stopAwake()
	printLoopPreparation(preparation, nudges, awake)
	if spec.CandidateReview != nil {
		review := *spec.CandidateReview
		// A candidate whose tasks do not fit one prompt is reviewed in parts, one reviewer after
		// another, each with its own receipt for its own tasks. The review has one outcome, decided
		// after the last part: the fork controller gets every part's findings together, and approves
		// only a review whose every part passed. A part that does not finish ends the review with
		// nothing recorded, as a review in one part does, so the next run reviews every part again.
		stage, err := newCandidateStage(repo, queues, review, lc.Signoff.Prompt)
		if err != nil {
			return 1, fmt.Errorf("read candidate review queues: %w", err)
		}
		parts, promptErr := stage.split()
		if promptErr != nil {
			ui.Failure("The candidate review prompt is too long", reviewPromptFailure(promptErr)+"\nNo reviewer started, and the candidate is not approved.",
				[2]string{"Continue:", continueCmd})
			return 1, ui.Reported(fmt.Errorf("build candidate review prompt: %w", promptErr))
		}
		findings := &CandidateReviewFindings{}
		for i, subjects := range parts {
			at := reviewPart{index: i + 1, count: len(parts), total: len(review.TaskIDs)}
			heading, count := candidateReviewHeading(review), ui.Count(len(subjects), "task")
			if at.count > 1 {
				heading += fmt.Sprintf(" Part %d of %d.", at.index, at.count)
				count = fmt.Sprintf("%d of %d tasks", len(subjects), at.total)
			}
			ui.Note("")
			ui.Note("%s", heading)
			ui.Note("Reviewer · %s · %s", cleanDiagnosticLine(agents.DisplayTarget(activeRotations.signoff.Active().String())), count)
			prompt := stage.build(subjects, at)
			observe := func(run reviewRunResult, start time.Time, headBefore string) {
				c.recordStage(repo, runid, "candidate-review", run.outcome, run.target, start, run.exit, run.retries, len(run.reopened), headBefore, hosts, nil, nil, run.usage)
			}
			run, reviewErr := c.runCandidateReviewVerdict(iterCtx, repo, img, activeRotations.signoff, forkName, prompt,
				reviewActivity(at.activity("candidate review"), subjects), reviewCmd, hosts, subjects, sink, peers, wake, observe)
			if errors.Is(reviewErr, errReviewInterrupted) {
				ui.Failure("Candidate review interrupted", "No approval from the review was recorded.", [2]string{"Continue:", continueCmd})
				return LoopInterruptedExitCode, ui.Reported(reviewErr)
			}
			if errors.As(reviewErr, new(box.UnreadableCoopignore)) {
				return 1, reviewErr // drawn by the CLI, the folder names a box chose escaped
			}
			var partFindings *CandidateReviewFindings
			if errors.As(reviewErr, &partFindings) {
				findings.Tasks = append(findings.Tasks, partFindings.Tasks...)
				continue
			}
			if reviewErr != nil {
				ui.Failure(candidateReviewFailure(reviewErr), reviewErr.Error(), [2]string{"Continue:", continueCmd})
				return 1, ui.Reported(reviewErr)
			}
			if len(run.reopened) != 0 {
				return 1, errors.New("candidate review returned unresolved findings without an error")
			}
		}
		if len(findings.Tasks) > 0 {
			return 1, findings // the fork controller owns the durable rework transition
		}
		ui.OK("Candidate review round %d passed", review.Round)
		return 0, nil
	}
	if spec.Rebase != nil {
		return c.runRebasePass(iterCtx, *spec.Rebase, rebasePass{
			repo: repo, img: img, forkName: forkName, runid: runid, continueCmd: continueCmd,
			rot: rot, hosts: hosts, sink: sink, peers: peers, iterCmd: iterCmd, wake: wake, stopped: softStop.Load,
		})
	}

	// Pre-flight: one best-effort housekeeping pass before working the queue. The built-in job —
	// return every blocked task whose decision.md now has a filled-in Resolution to todo — is
	// mechanical, so the HOST does it directly: no box, no model, no tokens, and the same bar as
	// `coop tasks unblock` (decisionResolved), so preflight and the CLI never disagree. It works
	// no task and deletes nothing: done tasks are pruned only by a human (`coop tasks rm
	// --all-done`), never by an agent. Opt-in (preflight.enabled / --preflight); skipped under a
	// custom work.command (not the agent's headless form).
	preflightRan := false
	runPreflight := func() error {
		if preflightRan || !preflight || len(custom) > 0 {
			return nil
		}
		preflightRan = true
		if !preflightBuiltinRan {
			builtinResult, err = builtinPreflight(repo, hosts)
			if err != nil {
				return err
			}
			preflightBuiltinRan = true
		}
		printPreflight(hosts, builtinResult)
		// An agent runs only for a CUSTOM cleanup (loop.yaml preflight.prompt) — extra instructions
		// that need judgment. Best-effort like the signoff pass — a failure never blocks work.
		if s := strings.TrimSpace(lc.Preflight.Prompt); s != "" {
			// The pre-flight box runs the rung the first iteration will take, chosen BEFORE its argv
			// is built: applyTarget points cfg at that rung's account/model/effort and returns its
			// provider, so building the command first would mount one provider's credential while
			// carrying another's command line.
			agent = c.applyTarget(rot)
			pfStart, pfHead := time.Now(), forkspace.GitOut(repo, "rev-parse", "HEAD")
			pfCmd, streaming, agentCommand := iterCmd(agent, loopPreflightPrompt(repo, queues, s))
			pfCode, _, pfRes, pfClassification, windows, runErr := c.runIteration(iterCtx, repo, img, agent, forkName, pfCmd, streaming, agentCommand, hosts, completionWindowReview, nil, nil, false, sink, peers, "preflight", "", nil)
			if stopsTheRun(runErr) {
				// Nothing ran in the box, so its completion window has nothing to audit.
				return errors.Join(runErr, windows.Close())
			}
			if _, err := windows.FinishReview(); err != nil {
				return fmt.Errorf("pre-flight changed task completion ownership: %w", err)
			}
			c.recordStage(repo, runid, "preflight", pfClassification.outcome, rot.Active(), pfStart, pfCode, 0, 0, pfHead, hosts, nil, nil, pfRes)
			prev := rot.Active()
			if wait, until, limited := rememberPreflightLimit(rot, pfClassification, time.Now()); limited {
				cause := c.limitCause(prev, pfClassification.limit)
				if wait > 0 {
					ui.Note("All %d targets are currently rate limited. Waiting for the first reset", rot.Len())
					sleepForLimit(wait, until, wake)
					rot.ClearExpired(time.Now())
				} else {
					printLoopCaution(fmt.Sprintf("%s %s during pre-flight, continuing with %s",
						cleanDiagnosticLine(agents.DisplayTarget(prev.String())), cause,
						cleanDiagnosticLine(agents.DisplayTarget(rot.Active().String()))))
				}
			}
		}
		return nil
	}
	if !resumingCohort {
		if err := runPreflight(); err != nil {
			return 1, err
		}
	}
	c0, err := tasks.QueueProgress(hosts)
	if err != nil {
		return 1, err
	}
	// An in_progress task whose commit is already in history means a previous run died between the
	// commit and the folder move. Say so before working it: the resume recipe only stays safe while
	// that commit is HEAD, and left unnoticed these sat in the queue for days.
	snapshot, err := tasks.QueueSnapshot(hosts)
	if err != nil {
		return 1, err
	}
	for _, t := range tasks.AlreadyCommittedInProgress(repo, snapshot) {
		ui.Alert("This in-progress task already has a commit",
			alreadyCommittedCause(taskTitle(hosts, t.ID), t.Commit),
			[2]string{"Task:", "coop tasks path " + t.ID})
	}
	// Name unapproved extra bindings now, before a review's verdict could be lost to them.
	// An exact tagged repair accepted by host unblock can be reviewed with its original. Archived work counts only when this run's review
	// (pending, or imported below) names it: a closed task bound after a subject is set aside by that
	// subject's reopen, so it is not named at every start.
	for _, e := range tasks.ExtraBindings(repo, snapshot, slices.Concat(pendingReview.IDs(), spec.ReviewTasks), hosts) {
		ui.Alert("This task has more than one commit", extraBindingsCause(e, snapshot[e.TaskID]),
			[2]string{"Task:", "coop tasks path " + e.TaskID})
	}
	fails, waits, retries, handoffs, timeouts, stalls := 0, 0, 0, 0, 0, 0
	idleEnds := 0 // tasks in a row whose agent ended with no commit, no close and no question
	completionRepairs := map[string]int{}
	// Automatic retries must not reclassify an earlier attempt's edits as inherited work.
	// Normal implementation audits still use each attempt's iterHead below. The task's review base
	// is kept the same way, so a retry's checks still see what an earlier attempt committed.
	noChangeBaselines := map[string]struct {
		head, reviewBase       string
		checkout, hostCheckout *tasks.CheckoutSnapshot
		hostHead               string
	}{}
	noChangeAuthority := tasks.NoChangeCompletionAuthority{QueueRoots: hosts, LoopCommits: map[string]string{}}
	// Tasks only a person can move on. The run leaves them in progress and takes other tasks.
	setAside := map[string]bool{}
	var setAsideErr error
	defer func() {
		if len(setAside) > 0 {
			if exit == 0 {
				exit = 1
			}
			result = errors.Join(result, setAsideErr)
		}
	}()
	// How often each task finished after the project had already got another commit.
	lostRaces := map[string]int{}
	// leaveTask sets a task aside; why is what a --task run says about it at its end.
	leaveTask := func(task tasks.QueuedTask, line taskLine, why string, err error) {
		setAside[filepath.Join(task.Root, task.Item.ID)] = true
		if !errors.Is(setAsideErr, err) {
			setAsideErr = errors.Join(setAsideErr, err)
		}
		line.needsHost = why
		limit.handOff(line)
	}
	completedThisRun := map[string]bool{}
	settledBaseline := c0.Done + c0.Blocked // "settled" = tasks out of the actionable set (done OR blocked)
	// A commit between iterations is progress too (see below), and every completion is validated
	// against a commit range — so an unreadable HEAD isn't a head value the loop can carry, it's a
	// repo the loop cannot bookkeep against. Stop before the first box starts.
	prevHead, headErr := forkspace.GitOutErr(repo, "rev-parse", "HEAD")
	if headErr != nil {
		ui.Failure("Could not start the loop", noHeadCause(repo))
		return 1, ui.Reported(fmt.Errorf("read HEAD of %s: %w", repo, headErr))
	}
	if err := RefuseShallowHistory(repo, prevHead, spec.ForkName); err != nil {
		return 1, err
	}
	loopStartHead := prevHead // for the end-of-run signing sweep (catches any straggler cycle)
	var localRuns localRunFiles
	if len(custom) == 0 {
		localRuns = readLocalRunFiles(repo, loopSurfaces(repo))
	}
	var reviewPlan tasks.PendingReviewPlan
	if len(pendingReview.Subjects) > 0 {
		reviewPlan = pendingReview.Plan
		loopStartHead = reviewPlan.BaseHead
	} else {
		if len(spec.ReviewTasks) > 0 {
			loopStartHead, err = tasks.PendingReviewImportBase(repo, hosts, spec.ReviewTasks)
			if err != nil {
				return 1, fmt.Errorf("anchor archived task review context: %w", err)
			}
		}
		reviewPlan, err = pendingReviewPlanForRun(repo, hosts, loopStartHead, cfgSnap.Digest(), continueCmd, lc, activeRotations.signoff, activeRotations.verify, currentMCPDisabled)
		if err != nil {
			return 1, fmt.Errorf("prepare durable final review: %w", err)
		}
	}
	if len(spec.ReviewTasks) > 0 {
		if len(pendingReview.Subjects) > 0 {
			additional := pendingReviewAdditionalImports(pendingReview, spec.ReviewTasks)
			if len(additional) > 0 {
				return 1, fmt.Errorf("pending final review already has fixed change context; resume it without importing %s, then import that archived work in a later loop", strings.Join(additional, ", "))
			}
		}
		if err := tasks.EnrollExistingPendingReviews(repo, hosts, spec.ReviewTasks, reviewPlan); err != nil {
			return 1, fmt.Errorf("import archived task for final review: %w", err)
		}
		pendingReview, err = tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
		if err != nil {
			return 1, fmt.Errorf("reload imported final review: %w", err)
		}
		reviewPlan = pendingReview.Plan
		ui.Note("Imported %s into pending final review.", ui.Count(len(slices.Compact(slices.Sorted(slices.Values(spec.ReviewTasks)))), "archived task"))
	}
	if len(recoveredReviewCompletions) > 0 {
		if err := tasks.EnrollExistingPendingReviews(repo, hosts, recoveredReviewCompletions, reviewPlan); err != nil {
			return 1, fmt.Errorf("preserve recovered final-review subjects: %w", err)
		}
		pendingReview, err = tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
		if err != nil {
			return 1, fmt.Errorf("reload recovered final review: %w", err)
		}
		reviewPlan = pendingReview.Plan
	}
	for _, id := range pendingReviewIDs(pendingReview) {
		completedThisRun[id] = true
	}
	resumingPendingReview := len(pendingReview.Subjects) > 0
	// A pending final review is worked before anything else. A --task run whose review covers a
	// task it does not name would work that task first, so it waits until the review is settled.
	if limit.only {
		if err := refuseReviewOutsideChosen(pendingReviewIDs(pendingReview), spec.OnlyTasks, continueCmd); err != nil {
			return 1, err
		}
	}
	if spec.PublishWorker != nil && resumingPendingReview && forkspace.WantsSigning() {
		if err := c.signResumedWorker(repo, hosts, &pendingReview, &prevHead); err != nil {
			return 1, err
		}
	}
	if record, stage := interruptedAudit(pendingReview); stage != "" {
		if record.LocalAudit != "" && (forkName != "" || !lc.Between.Writes.RepositoryWritable()) {
			return 1, errors.New("restore the writable local audit configuration to resume this review")
		}
		ids := []string{record.Task.Ref.ID}
		actual, err := reviewSubject(hosts, ids[0])
		if err != nil {
			return 1, err
		}
		dirs := []string{ids[0] + " — " + actual.Item.Dir}
		auditHead := record.EndHead
		if record.LocalAudit != "" {
			// An interrupted writer leaves its range open. Resolve what it
			// covers against the same tip the resumed review must see.
			auditHead, err = forkspace.GitOutErr(repo, "rev-parse", "--verify", "HEAD^{commit}")
			if err != nil {
				return 1, err
			}
		}
		changes, err := signoffChanges(repo, loopStartHead, auditHead, gateSources, []tasks.PendingReviewRecord{record})
		if err != nil {
			return 1, err
		}
		protected := stage == "protected audit"
		files := tasks.ProtectedGateFiles(changes.gateFiles(), gateSources)
		setPrompt := lc.Between.Prompt
		if protected && (!currentBetweenEnabled || len(files) == 0) {
			setPrompt = defaultProtectedBetweenPrompt
		}
		prompt, err := seedReviewPrompt(
			loopBetweenPrompt(repo, queues, substituteLoopVars(setPrompt, changes, health, nil), dirs, files, nil),
			reviewContext{text: changes.reviewBlock(health, nil)},
			reviewContext{text: reviewPacket(repo, startupProject, dirs, changes), standIn: reviewPacketStandIn})
		if err != nil {
			return 1, err
		}
		observe := func(run reviewRunResult, start time.Time, headBefore string) {
			c.recordStage(repo, runid, "between", run.outcome, run.target, start, run.exit, run.retries, len(run.reopened), headBefore, hosts, nil, files, run.usage)
		}
		ui.Note("Resuming the %s for %s before signoff.", stage, ids[0])
		run, err := c.runReviewVerdict(iterCtx, repo, img, activeRotations.between, forkName, prompt, reviewActivity(stage, ids), reviewCmd, hosts, ids, auditHead, &reviewPlan, lc.Between.Writes, sink, peers, iterCtx.Done(), observe)
		if err != nil {
			return 1, err
		}
		records := []tasks.PendingReviewRecord{record}
		checkpointReviewRecords(records, run)
		if len(run.reopened) > 0 {
			err = tasks.MarkExpectedPendingReviewsReopened(hosts, records)
		} else if len(run.blocked) == 0 {
			err = tasks.FinishPendingAudit(hosts, records)
			audits.capture(ids, nil, protected, run.output)
		}
		if err != nil {
			return 1, err
		}
		pendingReview, err = tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
		if err != nil {
			return 1, err
		}
	}
	pendingReopened := pendingReviewIDs(pendingReview, tasks.PendingReviewReopened)
	earlierReopened := slices.Clone(pendingReopened) // reopened by an earlier run's review
	announcePendingFinalReview(
		pendingReviewIDs(pendingReview, tasks.PendingReviewSignoff, tasks.PendingReviewVerify),
		continueCmd,
	)
	// The signoff reviews only what THIS RUN completed: anchoring to the pre-run done set keeps
	// 99_done/'s history (pruned only by a human) out of every round's subject list.
	doneBaseline, err := doneTaskDirs(hosts)
	if err != nil {
		return 1, err
	}
	reviewBaseline := reviewBaselineAfterVerdict(doneBaseline, nil, nil, recoveredReviewCompletions)
	for _, id := range pendingReviewIDs(pendingReview, tasks.PendingReviewSignoff) {
		delete(reviewBaseline, id)
	}
	if len(recoveredReviewCompletions) > 0 {
		ui.Note("Another session completed %s during an interrupted review. Reviewing it before finishing.", ui.Count(len(recoveredReviewCompletions), "task"))
	}
	// Loop-until-accepted: drain the work queue, run the signoff pass, and if it reopened
	// anything, drain and sign off AGAIN — repeating until a signoff reopens nothing (accepted) or
	// the round cap is hit (block the stuck task for a human). The cap scales with the batch —
	// clamp(tasks worked/2, 3, signoff.rounds) — so a big overnight batch can't ping-pong one
	// stuck task forever while a tiny batch still gets a few tries (computed per round from the run's
	// completed count; the hard ceiling bounds it). A custom work.command has no signoff pass.
	// Final verify may jump back here when a parallel host completion needs its own signoff.
	signoffRound, finishStartedRound := pendingSignoffStartRound(pendingReview)
	maxReviewRounds := 0
	// An earlier run that stopped between the parts of a round finishes that round before it works
	// what the round's earlier parts reopened. Reworked first, they would be reviewed again in the
	// same round, a round the cap never counts.
	var startedRoundReopened []string
	if finishStartedRound {
		startedRoundReopened = pendingReopenedInRound(pendingReview, signoffRound)
	}
	reviewCapped := false
	verificationFailed := false
	reviewRan := false              // a final review or verification returned a verdict this run
	reviewingReservedQueue := false // finish this batch without adopting another controller's work
	leftWaiting := ""               // says which tasks in that queue wait for another task or the host
	reuseWorkServices := make(map[string]bool)
	// A review part's receipt reopens tasks on the host, so before anything can return: enroll the
	// completions the part observed, mark the tasks it reopened in their pending reviews, and add them
	// to the stage's reopens, which decide the round once the last part ran.
	keepPartReopens := func(stage string, records []tasks.PendingReviewRecord, run reviewRunResult, reopened *[]string) error {
		if len(run.concurrent) > 0 {
			if err := tasks.EnrollExistingPendingReviews(repo, hosts, run.concurrent, reviewPlan); err != nil {
				return fmt.Errorf("preserve concurrent %s subjects: %w", stage, err)
			}
		}
		if len(run.reopened) == 0 {
			return nil
		}
		reopenedRecords, err := pendingReviewRecordsForIDs(tasks.PendingReviewCohort{Subjects: records}, run.reopened)
		if err != nil {
			return err
		}
		if err := tasks.MarkExpectedPendingReviewsReopened(hosts, reopenedRecords); err != nil {
			return fmt.Errorf("record %s reopens: %w", stage, err)
		}
		if resumingPendingReview || reviewingReservedQueue {
			pendingReopened = slices.Compact(slices.Sorted(slices.Values(append(pendingReopened, run.reopened...))))
		}
		*reopened = append(*reopened, run.reopened...)
		return nil
	}
reviewAgain:
	for ; ; signoffRound++ {
		for {
			// Cross-run debt is settled before unrelated queue work. Reopened subjects are the only
			// work eligible here; an already-completed cohort goes straight to its stored reviewer, and
			// so does a round an earlier run started.
			if finishStartedRound || ((resumingPendingReview || reviewingReservedQueue) && len(pendingReopened) == 0) {
				break
			}
			// A first Ctrl-C (soft stop) that arrived between iterations — or that woke a wait
			// below — stops here, before the next task is claimed; a second (hard) Ctrl-C that
			// canceled iterCtx during a between-tasks audit stops here too, before respawning a box.
			if softStop.Load() || iterCtx.Err() != nil {
				break
			}
			snapshot, snapshotErr := tasks.QueueSnapshot(hosts)
			if snapshotErr != nil {
				return 1, snapshotErr
			}
			if !resumingPendingReview && !reviewingReservedQueue {
				if limit.scope() != "" {
					current, ok, currentErr := tasks.CurrentTask(limit.currentRoot, limit.currentID)
					if currentErr != nil {
						return 1, fmt.Errorf("read selected task %s before its next attempt: %w", limit.currentID, currentErr)
					}
					if ok && current.NeedsHost != "" && (current.State == tasks.StateTodo || current.State == tasks.StateInProgress) {
						handoff := taskLine{id: current.ID, title: current.Title, needsHost: current.NeedsHost}
						if c.forkOwner == "" {
							handoff.taskFile = filepath.Join(current.Dir, "task.md")
						}
						limit.handOff(handoff)
					}
				}
				reached, limitErr := limit.observe(snapshot)
				if limitErr != nil {
					return 1, limitErr
				}
				if reached || limit.exhausted() {
					break
				}
			}
			// Point cfg at this iteration's target before leasing: the provider/target in metadata
			// identifies the owning controller, while flock remains the actual authority.
			agent = c.applyTarget(rot)
			target := rot.Active()
			// Select and host-claim one authoritative task before the box starts. The returned task
			// drives both the banner and prompt, so the model cannot guess a different "next" task.
			onlyID := limit.scope()
			if onlyID == "" && !resumingPendingReview && !reviewingReservedQueue {
				onlyID = limit.nextChosen() // a --task run takes its chosen tasks and no other
			}
			if onlyID == "" && (resumingPendingReview || reviewingReservedQueue) && len(pendingReopened) > 0 {
				onlyID = pendingReopened[0]
			}
			owner := tasks.TaskLeaseOwner{
				RunID: c.runID, PID: os.Getpid(), Provider: agent, Target: RecordedTarget(c.cfg, target),
			}
			// A finished task releases the tasks that wait for it, and a wait nothing will meet goes
			// to a person, before the next task is chosen.
			settledWaits, waitErr := tasks.SettleTaskWaits(hosts, owner)
			if waitErr != nil {
				return 1, fmt.Errorf("settle the tasks that wait for other tasks: %w", waitErr)
			}
			printSettledWaits(settledWaits)
			assignment, assignErr := tasks.AssignLoopTaskExcept(hosts, owner, onlyID, setAside)
			if assignErr != nil {
				return 1, assignErr
			}
			if assignment.Outcome == tasks.AssignmentUnavailable {
				if chosen := limit.nextChosen(); chosen != "" && limit.scope() == "" && onlyID == chosen {
					// Another agent holds the chosen task. The run tries the other chosen tasks first.
					limit.deferChosen(chosen)
					continue
				}
				printBusyQueue(assignment.Busy)
				if onlyID != "" || len(custom) > 0 || len(completedThisRun) == 0 ||
					assignment.Busy.Owned+assignment.Busy.Busy+assignment.Busy.Stalled == 0 {
					return 1, nil
				}
				// A wait for a start time passes by itself, so it is not work left over.
				if busy := assignment.Busy; busy.Waiting-busy.NotYet+busy.Host > 0 {
					leftWaiting = waitingTasksLine(time.Now(), busy)
				}
				// The queue is not drained, but this run still owes its completed work a review.
				// From here only review reopens are eligible, even if a foreign reservation ends.
				remaining, _, err := queueTaskLines(hosts, scopes, notYetDue{}, c.forkOwner != "")
				if err != nil {
					return 1, err
				}
				ui.Note("Reviewing completed work. Tasks still in the queue:")
				printTaskList(remaining)
				reviewingReservedQueue = true
				break
			}
			if assignment.Outcome == tasks.AssignmentDrained {
				if limit.scope() != "" {
					continue // the selected task settled between scans; observe and count its final state
				}
				if chosen := limit.nextChosen(); chosen != "" && onlyID == chosen {
					// The chosen task cannot start now: it is blocked, done, not yet due, or it
					// waits on a task. The run goes on to the next chosen task, or ends.
					limit.deferChosen(chosen)
					continue
				}
				if (resumingPendingReview || reviewingReservedQueue) && len(pendingReopened) > 0 && onlyID == pendingReopened[0] {
					// The reopened subject is no longer workable, typically parked in 50_blocked/ for a
					// person; its record keeps the debt. Work the next reopened subject instead.
					pendingReopened = pendingReopened[1:]
					continue
				}
				printNotYetDue(assignment.Busy)
				break
			}
			assigned, lease := assignment.Task, assignment.Lease
			if !resumingPendingReview && !reviewingReservedQueue {
				limit.assign(assigned.Root, assigned.Item.ID, assigned.Item.Title)
			}
			// The active profile is shown on the model line (streamjson) — don't repeat it on the header.
			active := cleanDiagnosticLine(assigned.Item.Title)
			current := taskLine{id: assigned.Item.ID, title: assigned.Item.Title, scope: scopes[assigned.Root]}
			runner := target.String()
			if len(custom) > 0 {
				runner = strings.Join(custom, " ")
			}
			attempt := ordinals.attempt(assigned.Item.ID)
			c.markLog(assigned.Item.ID)
			printTaskHeader(ordinals.of(assigned.Item.ID), attempt, current, runner, len(custom) > 0, assignment.Counts)
			// Informed resume: a lease carrying host audit-reopen authority gets the audit-rework
			// preamble (verify the finding; zero-commit re-close or a real tree change — never a
			// Coop-Recovery receipt); otherwise a landed Coop-Task commit (a crash after commit before
			// the folder-move) gets the crash/reopen disambiguation line. Empty prefix → prompt unchanged.
			workRepo := repo
			var worker *forkWorkerAttempt
			if forkName == "" || spec.PublishWorker != nil {
				var err error
				if forkName == "" {
					worker, err = c.beginLocalWorker(iterCtx, repo, assigned, hosts, lease, reviewPlan, noChangeAuthority)
				} else {
					worker, err = c.beginForkWorker(iterCtx, repo, forkName, assigned.Item.ID, hosts)
				}
				if parked := new(box.ParkedWork); errors.As(err, &parked) {
					stopErr := errors.Join(printParkedWork(assigned, active, repo, parked, continueCmd), lease.Release())
					if lease.Reopen != nil || resumingPendingReview || reviewingReservedQueue {
						return 1, stopErr
					}
					leaveTask(assigned, current, "its private checkout cannot follow the project", stopErr)
					continue
				}
				if err != nil {
					return 1, errors.Join(err, lease.Release())
				}
				activeWorker = worker
				workRepo = worker.source
				if gateRepo != workRepo {
					gateRepo = workRepo
					uncommittedGate = tasks.NewUncommittedGate(workRepo, gateSources, workGuard.boxCannotWrite)
				}
			}
			iterHead := forkspace.GitOut(workRepo, "rev-parse", "HEAD")
			attemptHead := iterHead // what this attempt starts from, also in a private checkout
			var resumed *localCompletion
			if worker.localWorker() {
				// A parked repair may already have rewritten private history.
				// Its audit authority stays anchored to the published range.
				if lease.Reopen != nil {
					if err := lease.CheckPrivateAuditReopen(workRepo, worker.base, iterHead); err != nil {
						return 1, errors.Join(fmt.Errorf("parked audit repair of %s: %w", assigned.Item.ID, err), lease.Release())
					}
				}
				// The host hasn't accepted any private commits yet. Audit
				// the entire unpublished range, including a correction
				// that amends a declined proposal from the previous run.
				iterHead = worker.base
				// An amend or a rebase of the project leaves the run's first commit out of a new
				// checkout, and the check of this attempt's task bindings reads that history too.
				if _, err := forkspace.GitOutErr(workRepo, "cat-file", "-e", loopStartHead+"^{commit}"); err != nil {
					if err := forkspace.GitFetchPinnedContext(iterCtx, repo, workRepo, loopStartHead); err != nil {
						return 1, errors.Join(fmt.Errorf("copy the run's first commit into the task's private checkout: %w", err), lease.Release())
					}
				}
				resumed = worker.local.resume
				if resumed != nil {
					if len(pendingReview.Subjects) == 0 {
						reviewPlan = resumed.Plan
						loopStartHead = reviewPlan.BaseHead
					} else if resumed.Plan.CohortID != reviewPlan.CohortID {
						return 1, errors.Join(errors.New("local task review cohort changed"), lease.Release())
					}
				}
			}
			// Refs, stash entries and unfinished operations as this attempt finds them. A
			// repository Git cannot read gets no list, and the attempt goes on.
			gitBefore, _ := forkspace.CaptureGitFacts(workRepo)
			noteGitChanges := sync.OnceFunc(func() {
				changes := gitBefore.Changes()
				if worker != nil && len(changes) > 0 {
					ui.Note("  These changes and recovery commands apply only to the task’s private checkout.")
				}
				printTaskGitChanges(changes)
			})
			// Keep the first leased attempt's CONTENT fingerprint through every automatic retry.
			// An explicit controller restart is a new operator inspection boundary.
			baselineKey := filepath.Join(assigned.Root, assigned.Item.ID)
			var replayed string // the task's own undone commit, until its changes are published
			markedFiles := func() (marked, special []string) { return nil, nil }
			if worker.localWorker() {
				markedFiles = worker.gate.MarkedFiles()
				if from := worker.gate.RewrittenBase(); from != "" {
					noteRewrittenProject(assigned, from, worker.base)
				}
				var moved bool
				if replayed, moved = worker.gate.ReplayedCommit(); moved {
					// The checkout now starts from another commit, so earlier evidence describes neither side.
					delete(noChangeBaselines, baselineKey)
					noteReplay(assigned, replayed, worker.base)
				}
				if left, _ := markedFiles(); len(left) > 0 {
					ui.Note("  Both the project and this task changed %s in the same place. The agent resolves it.", quotedPaths(left))
				}
			}
			noChangeBase, captured := noChangeBaselines[baselineKey]
			// The first review base and this attempt's resume prompt use the same bindings.
			// Retries refresh the prompt but keep the original review base.
			var bound []string
			var boundErr error
			if !captured || lease.Reopen == nil {
				bound, boundErr = tasks.TaskCommits(workRepo, "", assigned.Item.ID)
			}
			// A nil payload belongs only to a host-accepted completion, never an unfinished
			// retry or wait. A later reopen starts fresh evidence but keeps its review base.
			if !captured || noChangeBase.checkout == nil {
				checkout, captureErr := tasks.CaptureCheckoutSnapshot(workRepo)
				if captureErr != nil {
					return 1, errors.Join(fmt.Errorf("capture task %s checkout state: %w", assigned.Item.ID, captureErr), lease.Release())
				}
				noChangeBase.head, noChangeBase.checkout = iterHead, checkout
				if worker.localWorker() {
					noChangeBase.hostHead = worker.base
					noChangeBase.hostCheckout, captureErr = tasks.CaptureCheckoutSnapshot(repo)
					if captureErr != nil {
						return 1, errors.Join(captureErr, lease.Release())
					}
				}
				if !captured {
					noChangeBase.reviewBase = taskReviewBase(workRepo, iterHead, bound, boundErr)
				}
				noChangeBaselines[baselineKey] = noChangeBase
			}
			checkNoChange := func() error {
				if err := checkNoChangeCompletion(workRepo, noChangeBase.head, assigned.Item.ID, noChangeBase.checkout, noChangeAuthority); err != nil {
					return err
				}
				if worker.localWorker() {
					if worker.base != forkspace.GitOut(workRepo, "rev-parse", "HEAD") {
						return errors.New("the local worker has an unpublished commit, finish its binding before completing the task")
					}
					if replayed != "" {
						return fmt.Errorf("the changes of this task's earlier commit %.12s are not in the project, check and commit them", replayed)
					}
					return checkNoChangeCompletion(repo, noChangeBase.hostHead, assigned.Item.ID, noChangeBase.hostCheckout, noChangeAuthority)
				}
				return nil
			}
			if authorityErr := tasks.ValidateLeasedAuditReopen(workRepo, iterHead, assigned.Item.ID, lease.Reopen); authorityErr != nil {
				baseline := lease.Reopen.BaselineHead
				parkErr := tasks.ParkStaleAuditReopen(assigned, baseline)
				releaseErr := lease.Release()
				if parkErr != nil {
					return 1, errors.Join(
						authorityErr,
						fmt.Errorf("could not park stale audit task %s: %w", assigned.Item.ID, parkErr),
						releaseErr,
					)
				}
				return 1, errors.Join(
					fmt.Errorf("%w; %s", authorityErr, tasks.StaleAuditReopenRecovery(assigned.Item.ID, baseline)),
					releaseErr,
				)
			}
			work := LoopWorkPrompt(repo, assigned.Root, assigned.Item.ID, agent, peers, c.preset, lease.Reopen != nil)
			decision, decisionErr := decisionResumePrompt(assigned.Root, assigned.Item.ID, assigned.Item.Dir)
			if decisionErr != nil {
				return 1, errors.Join(fmt.Errorf("read task %s resolution: %w", assigned.Item.ID, decisionErr), lease.Release())
			}
			if decision != "" {
				work = decision + "\n\n" + work
			}
			feedback, feedbackErr := tasks.FeedbackResumePrompt(assigned.Root, assigned.Item.ID)
			if feedbackErr != nil {
				return 1, errors.Join(fmt.Errorf("read task %s feedback: %w", assigned.Item.ID, feedbackErr), lease.Release())
			}
			if feedback != "" {
				work = feedback + "\n\n" + work
			}
			iterWork := work
			if replayed != "" && forkspace.GitOut(workRepo, "rev-parse", "HEAD") == worker.base {
				iterWork = replayPrompt(replayed, worker.base) + "\n\n" + iterWork
			}
			if left, _ := markedFiles(); len(left) > 0 {
				iterWork = conflictPrompt(left) + "\n\n" + iterWork
			}
			if worker.localWorker() && worker.local.unfinished != nil {
				iterWork = unfinishedPrompt(worker.local.unfinished) + "\n\n" + iterWork
			}
			if err := worker.integrated(iterHead); err != nil {
				iterWork = err.Error() + "\n\n" + iterWork
			}
			if !captured && boundErr != nil && lease.Reopen == nil {
				// A failed base lookup must not suppress the independent resume warning.
				bound = tasks.CommitsForTask(workRepo, "", assigned.Item.ID)
			}
			if pre := tasks.ResumePrefixFor(workRepo, assigned.Item.ID, assigned.Item.State, lease.Reopen, bound); pre != "" {
				iterWork = pre + "\n\n" + iterWork
			}
			// The box's task tools: every queue this loop works, the leased task, and — in a fork —
			// the proposal outbox the host imports at merge. Built here, where the lease lives; the
			// box only carries the server. Even when workRepo is private,
			// queue authority stays rooted at the registered workspace.
			// A successful binding precheck is not completion: a later checklist
			// refusal or failed move must not advance the next attempt's base.
			var completionClaim atomic.Pointer[taskmcp.CompletionClaim]
			// The no-change claim the tool's last judged tasks_complete refused.
			var refusedNoChange atomic.Pointer[noChangeRefusal]
			readHead := func() (string, error) {
				return forkspace.GitOutErr(workRepo, "rev-parse", "--verify", "HEAD^{commit}")
			}
			var outputLease *tasks.TaskLease
			if worker != nil || len(custom) == 0 {
				outputLease = lease
			}
			taskTools, toolsErr := taskmcp.New(taskmcp.Authority{
				OutputLease: outputLease,
				Workspace:   repo, QueueRoots: hosts, Assigned: assigned.Item.ID, AssignedRoot: assigned.Root, ProposalOutbox: c.proposalOutboxPath(repo),
				CheckAssignment: lease.CheckAssignment,
				RequestSecret: func(name, reason string) (string, error) {
					state, err := box.RequestSecret(c.cfg, repo, assigned.Item.ID, name, reason)
					return string(state), err
				},
				Owner: tasks.TaskLeaseOwner{RunID: c.runID, PID: os.Getpid(), Provider: agent, Target: RecordedTarget(c.cfg, target)},
				ValidateAssignedCompletion: func(claim taskmcp.CompletionClaim) error {
					completionClaim.Store(nil)
					refusedNoChange.Store(nil)
					if err := unresolvedFiles(markedFiles()); err != nil {
						return err
					}
					if worker != nil {
						head, err := readHead()
						if err != nil {
							return err
						}
						if err := worker.integrated(head); err != nil && !worker.localWorker() {
							return err
						}
					}
					if claim.NoChange() {
						if lease.Reopen != nil {
							return errAuditReworkOutcome
						}
						if err := checkNoChange(); err != nil {
							refusedNoChange.Store(&noChangeRefusal{claim.Outcome, err})
							return err
						}
						copy := claim
						completionClaim.Store(&copy)
						return nil
					}
					return checkAssignedCompletion(workRepo, iterHead, assigned.Item.ID, lease.Reopen, snapshot)
				},
				WaitBase:  readHead,
				BlockHead: readHead,
			})
			if toolsErr != nil {
				return 1, errors.Join(toolsErr, lease.Release())
			}
			iterStart := time.Now()
			c.net.setStage(fmt.Sprintf("Task attempt %d", attempt))
			cmd, streaming, agentCommand := iterCmd(agent, iterWork)
			serviceFingerprint := loopServiceFingerprint(repo, c.activityRepo)
			servicesSeen = servicesSeen || serviceFingerprint != ""
			c.reuseServices = serviceFingerprint != "" && serviceFingerprint == preparedServices
			recovery := iterationRecovery{worker: worker, reviewBase: noChangeBase.reviewBase, reuseServices: reuseWorkServices[assigned.Item.ID], reviewRework: lease.Reopen != nil}
			delete(reuseWorkServices, assigned.Item.ID)
			if len(custom) == 0 && !worker.localWorker() {
				if err := tasks.CheckpointPendingReviewEnd(reviewPlan, "", lease); err != nil {
					return 1, errors.Join(err, lease.Release())
				}
			}
			// Taken as late as it can be, and read again as soon as the box is gone: every edit
			// another session makes to a gate file between the two is charged to this attempt.
			workGuard.reset()
			if err := uncommittedGate.Begin(); err != nil {
				ui.Note("Check files not compared with their state before this attempt: %s", ui.SafeInline(err.Error()))
			}
			var code int
			var res *iterResult
			var classification iterationClassification
			var windows *tasks.CompletionWindowSet
			var runErr error
			// A commit whose close nobody confirmed is unfinished work, never an accepted task. In a
			// private checkout it cannot reach the owner's branch, so the other tasks go on without it.
			canLeave := func() bool {
				return worker.localWorker() && lease.Reopen == nil && iterCtx.Err() == nil && !resumingPendingReview && !reviewingReservedQueue
			}
			canSetAside := func(head string) bool {
				return canLeave() && head != worker.base && checkAssignedCompletion(workRepo, iterHead, assigned.Item.ID, nil, snapshot) == nil
			}
			leaveUnconfirmed := func(cause string) {
				handoffs, timeouts = 0, 0
				err := printUnconfirmedCompletion(assigned, active, cause, worker.source, forkspace.GitOut(workRepo, "rev-parse", "HEAD"), continueCmd)
				c.recordStage(repo, runid, "work", "completion_unconfirmed", rot.Active(), iterStart, code, retries, 0, iterHead, hosts, nil, nil, res)
				leaveTask(assigned, current, "its completion was not confirmed", err)
			}
			leaveUnfinished := func(cause string, stop error) {
				handoffs, timeouts = 0, 0
				idleEnds++
				err := printUnfinishedAttempt(assigned, active, cause, worker.source, continueCmd, stop)
				c.recordStage(repo, runid, "work", "completion_unconfirmed", rot.Active(), iterStart, code, retries, 0, iterHead, hosts, nil, nil, res)
				leaveTask(assigned, current, "the agent ended without finishing it", err)
			}
			if resumed != nil {
				windows, runErr = resumed.resumeWindow(assigned, lease, workRepo, hosts)
				if runErr != nil {
					taskTools.Retire()
					return 1, errors.Join(runErr, lease.Release())
				}
				classification.outcome = "success"
				ui.Note("Resuming the saved update for %s.", assigned.Item.ID)
			} else {
				code, _, res, classification, windows, runErr = c.runIterationWithMode(iterCtx, repo, img, agent, forkName, cmd, streaming, agentCommand, hosts, completionWindowWork, []string{assigned.Item.ID}, nil, false, sink, peers, active, assigned.Item.ID, taskTools, recovery)
			}
			c.reuseServices = false
			if runErr == nil && serviceFingerprint != "" {
				preparedServices = serviceFingerprint
			}
			if stopsTheRun(runErr) {
				taskTools.Retire()
				// Nothing ran in the box, so its completion window has nothing to audit. The CLI
				// prints the refusal itself, unless the launch already did.
				noteTaskStop(assigned, "loop stopped before the agent started: "+attemptCause(attemptSubject(agent, custom), code, runErr))
				noteGitChanges()
				return 1, errors.Join(runErr, lease.Release(), windows.Close())
			}
			// A normal provider exit with its task still in progress is usually a missed or
			// rejected terminal tool call, not a reason to discard its context and start another
			// worker. Return the precise refusal to that native session, at most twice. The task
			// lease, completion window, source boundary, and already-started services stay in place.
			// A custom work.command has no provider session to return it to.
			var terminalCorrectionErr error
			if resumed == nil && agentCommand && runErr == nil && code == 0 && classification.outcome == "success" && lease.Reopen == nil {
				current, ok, currentErr := tasks.CurrentTask(assigned.Root, assigned.Item.ID)
				if currentErr != nil {
					terminalCorrectionErr = currentErr
				} else if ok && current.State == tasks.StateInProgress && current.NeedsHost == "" {
					sessionID := ""
					if res != nil {
						sessionID = res.SessionID
					}
					for correction := 1; correction <= maxWorkerTerminalCorrections; correction++ {
						if sessionID == "" || rot.Active().String() != target.String() {
							terminalCorrectionErr = errors.New("cannot resume the exact worker session for terminal task correction")
							break
						}
						refusal, _ := taskTools.LatestAssignedTerminalRefusal()
						correctionPrompt := workerTerminalCorrectionPrompt(assigned.Item.ID, correction, refusal)
						correctionCmd, correctionStreaming, correctionAgentCommand := reviewCmd(agent, correctionPrompt, sessionID, true)
						if len(correctionCmd) == 0 {
							terminalCorrectionErr = errors.New("this provider cannot resume the exact worker session for terminal task correction")
							break
						}
						ui.Alert("The task is still in progress",
							fmt.Sprintf("Returning its terminal validation error to the same worker session (correction %d of %d).", correction, maxWorkerTerminalCorrections))
						c.net.setStage(fmt.Sprintf("Task terminal correction %d", correction))
						correctionCode, _, correctionUsage, correctionClass, correctionWindows, correctionRunErr := c.runIterationWithMode(
							iterCtx, repo, img, agent, forkName, correctionCmd, correctionStreaming, correctionAgentCommand,
							hosts, completionWindowWork, []string{assigned.Item.ID}, nil, false, sink, peers,
							active+": terminal correction", assigned.Item.ID, taskTools,
							iterationRecovery{worker: worker, reviewBase: noChangeBase.reviewBase, terminalCorrection: true, reuseServices: true, completionWindows: windows},
						)
						windows = correctionWindows
						if correctionUsage != nil && correctionUsage.SessionID != "" && correctionUsage.SessionID != sessionID {
							terminalCorrectionErr = errors.New("terminal task correction returned a different worker session")
							break
						}
						res = addIterResults(res, correctionUsage)
						if res != nil {
							res.SessionID = sessionID
						}
						code, classification, runErr = correctionCode, correctionClass, correctionRunErr
						if runErr != nil || code != 0 || classification.outcome != "success" {
							if runErr == nil {
								runErr = errors.New("provider did not complete successfully")
							}
							terminalCorrectionErr = fmt.Errorf("terminal task correction failed (%s, exit %d): %w", classification.outcome, code, runErr)
							break
						}
						current, ok, currentErr = tasks.CurrentTask(assigned.Root, assigned.Item.ID)
						if currentErr != nil {
							terminalCorrectionErr = currentErr
							break
						}
						if !ok || current.State != tasks.StateInProgress || current.NeedsHost != "" {
							break
						}
						if correction == maxWorkerTerminalCorrections {
							terminalCorrectionErr = fmt.Errorf("task %s remained in progress after %d terminal corrections", assigned.Item.ID, maxWorkerTerminalCorrections)
						}
					}
				}
			}
			// A correction reuses the same assignment. Drain calls only once
			// the last correction is over, before the host takes its snapshot.
			taskTools.Retire()
			if err := worker.park(); err != nil {
				return 1, errors.Join(err, lease.Release(), windows.Abandon())
			}
			// A resumed worker can still edit gate files during terminal correction.
			leftUncommitted, uncommittedErr := uncommittedGate.End()
			if resumed != nil {
				leftUncommitted = append(leftUncommitted, resumed.Left...)
			}
			if uncommittedErr != nil {
				ui.Note("Check files made during this attempt not listed: %s", ui.SafeInline(uncommittedErr.Error()))
			}
			for _, path := range leftUncommitted {
				ui.Note("Changed during a work attempt, not committed: %s", ui.SafeInline(path))
			}
			// Once every box of the attempt has ended, and before any check that can stop the run,
			// so an attempt that failed or was refused lists them too.
			noteGitChanges()
			// Stop metadata writes but keep the flock while validating and finalizing this exact task.
			lease.Quiesce()
			// Completion integrity is a hard boundary. Fresh work must bind inside this iteration's
			// commit range. Crash recovery restores work for a new range-bound attempt, never trusting
			// provider-writable metadata or reachable history. The flock stays held through validation,
			// recovery notes, and accepted-state cleanup so no second controller sees a half-transition.
			completedTasks, unowned, completionScanErr := windows.AuditDoneCandidates(assigned)
			currentTask, present, checkErr := tasks.CurrentTask(assigned.Root, assigned.Item.ID)
			if checkErr == nil && !present {
				checkErr = fmt.Errorf("assigned task %s disappeared during the attempt", assigned.Item.ID)
			}
			if checkErr == nil {
				checkErr = lease.CheckAssignment(assigned.Root, assigned.Item.ID, currentTask.State)
			}
			if checkErr != nil {
				return 1, errors.Join(checkErr, completionScanErr, lease.Release(), windows.Abandon())
			}
			if completionScanErr != nil {
				return 1, errors.Join(
					fmt.Errorf("scan task completions: %w", completionScanErr),
					restoreUnauditedWait(assigned, completionScanErr),
					lease.Release(), windows.Abandon(),
				)
			}
			var finished []string
			var assignedCompletion *tasks.QueuedTask
			for i := range completedTasks {
				if completedTasks[i].Root == assigned.Root && completedTasks[i].Item.ID == assigned.Item.ID {
					assignedCompletion = &completedTasks[i]
					finished = []string{completedTasks[i].Item.ID}
					break
				}
			}
			// The touched set is host-side knowledge the box cannot influence — everything this
			// attempt's authority consumption could affect: the leased task id, the audit-reopen
			// record's task, every id whose queue state this completion window observed change
			// (except a new arrival with exact host-close proof), and every id
			// already archived when the window's baseline was captured — before the box ever ran, so
			// an already-closed task stays protected even when its folder never moves; an archived
			// task's history is meant to be closed, and a forged extra commit corrupts that closed
			// record without needing to touch its folder at all (a departed task was archived at that
			// baseline, so it is already here). A foreign Coop-Task trailer in range for anything outside this set is tolerated rather
			// than rejecting — see unbindableTasks, tasks.CompletionWindowSet.baselineDoneIDs, and
			// .agent/kb/loop-range-rejects-outside-commits.md. Each id maps to why it counts, the clause
			// a refusal names it with.
			headAfter := forkspace.GitOut(workRepo, "rev-parse", "HEAD")
			if idleEnds > 0 {
				// An agent that commits, asks a person or hands its task back works. An accepted
				// completion counts where it is accepted, below.
				now, ok, err := tasks.CurrentTask(assigned.Root, assigned.Item.ID)
				if headAfter != attemptHead || err == nil && ok && (now.State == tasks.StateBlocked || now.State == tasks.StateTodo) {
					idleEnds = 0
				}
			}
			if len(custom) == 0 && !worker.localWorker() {
				if err := tasks.CheckpointPendingReviewEnd(reviewPlan, headAfter, lease); err != nil {
					return 1, errors.Join(err, lease.Release(), windows.Abandon())
				}
			}
			// A host receipt is evidence against the owner's branch, even
			// when a parked worker has not imported the new objects yet.
			receiptRepo, receiptHead := workRepo, headAfter
			if worker.localWorker() && len(completedTasks) != 0 {
				receiptRepo, receiptHead = repo, forkspace.GitOut(repo, "rev-parse", "HEAD")
			}
			concurrent := windows.ConcurrentHostCompletions(receiptRepo, receiptHead, completedTasks)
			touched := touchedTasks(assigned.Item.ID, lease.Reopen, completedTasks, windows.BaselineDoneIDs(), concurrent)
			concurrent = slices.DeleteFunc(concurrent, func(id string) bool { return touched[id] != "" })
			// Every attempt's commits are checked, not only a completing one's: a box that forged or
			// rewrote a binding in an attempt that then failed would otherwise leave it below every
			// later attempt's base. Audit rework is checked too; the commits a rewrite of its task's
			// commit replays are the semantic replay check's to judge.
			auditBase := loopStartHead
			if worker.localWorker() && worker.local.parent != "" {
				// The accepted replay parent lives only on the host. The
				// private audit still covers every commit since assignment.
				auditBase = worker.base
			}
			tolerated, refused := tasks.AttemptBindingsRefused(workRepo, auditBase, iterHead, headAfter, assigned.Item.ID, lease.Reopen, touched)
			// Check waits before any retry can advance the iteration base over committed work,
			// including failed providers, background handoffs and audit rework. A wait is checked from
			// the commit tasks_wait recorded; one made without the tool, from the attempt's start.
			waiting, waitingErr := tasks.WaitsForAnotherTask(assigned)
			if waitingErr != nil {
				return 1, errors.Join(waitingErr, lease.Release(), windows.Abandon())
			}
			if waiting {
				base := taskTools.AssignedWaitBase()
				if base == "" {
					base = iterHead
				}
				// The binding check's findings come first: a forged binding is named, not only the commit.
				problems := slices.Clone(refused)
				if waitErr := checkTaskWait(workRepo, base, headAfter, assigned.Item.ID, touched); waitErr != nil {
					problems = append(problems, waitErr.Error())
				}
				if len(problems) > 0 {
					reason := strings.Join(problems, "; ") + ". Request a wait before committing; finish this task, or use tasks_block if it must not land yet"
					restoreErr := tasks.RestoreRejectedWait(assigned, reason)
					departed, departureErr := windows.Departures()
					if len(departed) > 0 {
						departureErr = errors.Join(departureErr, fmt.Errorf("work stage reopened unowned archived task(s) %s", strings.Join(departed, ", ")))
					}
					var unownedErr error
					if len(unowned) > 0 {
						unownedErr = tasks.UnownedCompletionError(unowned, nil)
					}
					var windowErr error
					if restoreErr != nil {
						windowErr = windows.Abandon()
					} else {
						windowErr = windows.Close()
					}
					releaseErr := lease.Release()
					waitErr = fmt.Errorf("task %s wait rejected: %s", assigned.Item.ID, reason)
					if restoreErr == nil && departureErr == nil && unownedErr == nil && windowErr == nil && releaseErr == nil {
						ui.Failure("Task wait rejected", capitalize(reason)+".\n"+active+" is still in progress; its work and recovery notes are preserved.",
							[2]string{"Inspect:", "coop tasks path " + assigned.Item.ID},
							[2]string{"Retry this task:", continueCmd})
						return 1, ui.Reported(waitErr)
					}
					return 1, errors.Join(waitErr, restoreErr, departureErr, unownedErr, windowErr, releaseErr)
				}
			}
			if len(refused) > 0 {
				current, ok, restoreErr := tasks.CurrentTask(assigned.Root, assigned.Item.ID)
				if restoreErr == nil && !ok {
					restoreErr = fmt.Errorf("task %s has no folder left to restore", assigned.Item.ID)
				}
				if restoreErr == nil {
					restoreErr = tasks.RestoreQueuedCompletion(tasks.QueuedTask{Root: assigned.Root, Item: current}, lease.Reopen != nil, refused...)
				}
				departed, departureErr := windows.Departures()
				if len(departed) > 0 {
					departureErr = errors.Join(departureErr, fmt.Errorf("work stage reopened unowned archived task(s) %s", strings.Join(departed, ", ")))
				}
				var unownedErr error
				if len(unowned) > 0 {
					unownedErr = tasks.UnownedCompletionError(unowned, nil)
				}
				var windowErr error
				if restoreErr != nil {
					windowErr = windows.Abandon()
				} else {
					windowErr = windows.Close()
				}
				releaseErr := lease.Release()
				bindErr := tasks.UnbindableCompletionError([]string{assigned.Item.ID}, refused, restoreErr)
				if lease.Reopen != nil {
					bindErr = tasks.AuditCompletionError(assigned.Item.ID, refused, restoreErr)
				}
				if restoreErr == nil && departureErr == nil && unownedErr == nil && windowErr == nil && releaseErr == nil {
					failRejectedCompletion(active, assigned.Item.ID, continueCmd, unverifiedBinding, refused)
					return 1, ui.Reported(bindErr)
				}
				return 1, errors.Join(bindErr, departureErr, unownedErr, windowErr, releaseErr)
			}
			// Do not append stray-binding warnings to an accepted host archive: that would change
			// its fingerprint and misdescribe a valid completion. Note it on our own task once.
			tolerated = slices.DeleteFunc(tolerated, func(id string) bool { return slices.Contains(concurrent, id) })
			reportErr := reportConcurrentHostCompletions(assigned, concurrent)
			if reportErr == nil {
				reportErr = tasks.ReportToleratedForeignBindings(repo, hosts, iterHead, headAfter, assigned.Item.ID, tolerated)
			}
			if reportErr != nil {
				var restoreErr error
				if assignedCompletion != nil {
					restoreErr = tasks.RestoreQueuedCompletion(*assignedCompletion, lease.Reopen != nil)
				}
				return 1, errors.Join(reportErr, restoreErr, lease.Release(), windows.Abandon())
			}
			if terminalCorrectionErr != nil {
				refRelease, liveHead, refErr := tasks.EnterRefAuthorityWindow(c.cfg, workRepo, headAfter, nil)
				if refErr != nil {
					reason := refErr.Error()
					if errors.Is(refErr, tasks.ErrRefAuthorityMoved) {
						reason = fmt.Sprintf("HEAD moved from %s to %s before terminal correction cleanup", headAfter, liveHead)
					}
					return 1, errors.Join(terminalCorrectionErr, errors.New(reason), lease.Release(), windows.Abandon())
				}
				var restoreErr error
				if assignedCompletion != nil {
					restoreErr = tasks.RestoreQueuedCompletion(*assignedCompletion, false)
				}
				departed, departureErr := windows.Departures()
				if len(departed) > 0 {
					departureErr = errors.Join(departureErr, fmt.Errorf("work stage reopened unowned archived task(s) %s", strings.Join(departed, ", ")))
				}
				var unownedErr error
				if len(unowned) > 0 {
					unownedErr = tasks.UnownedCompletionError(unowned, nil)
				}
				var windowErr error
				if restoreErr != nil {
					windowErr = windows.Abandon()
				} else {
					windowErr = windows.Close()
				}
				releaseErr := lease.Release()
				refRelease()
				// The worker usually exits after a refused close, so the refusal is the cause a person
				// needs, here and in log.md beside the work.
				refusal, _ := taskTools.LatestAssignedTerminalRefusal()
				stop := terminalCorrectionStop(terminalCorrectionErr, refusal)
				if !stopsTheRun(runErr) && errors.Join(restoreErr, departureErr, unownedErr, windowErr, releaseErr) == nil {
					if canSetAside(headAfter) {
						leaveUnconfirmed(stop)
						continue
					}
					// Without a commit there is nothing to lose either. Several such tasks in a row are
					// more likely the agent's own trouble than the tasks', so the run stops then.
					if canLeave() && headAfter == worker.base && idleEnds+1 < maxIdleEnds {
						leaveUnfinished(stop, terminalCorrectionErr)
						continue
					}
				}
				noteTaskStop(assigned, "loop stopped: "+stop)
				ui.Failure("Task terminal correction stopped",
					wrappedLoopText(stop, 6)+"\n"+fmt.Sprintf("%s is still preserved in progress. co:op did not start a fresh worker.", active),
					[2]string{"Task:", "coop tasks path " + assigned.Item.ID},
					[2]string{"Continue:", continueCmd})
				return 1, ui.Reported(errors.Join(terminalCorrectionErr, restoreErr, departureErr, unownedErr, windowErr, releaseErr))
			}
			// coop-entry returns this only after a successful provider left live agent-owned
			// descendants and it drained or forcibly terminated them. Any completion is premature:
			// restore it before the normal binding/finalization path and launch a fresh provider that
			// can inspect the outcome. A small dedicated cap prevents a quiet respawn loop.
			if isBackgroundHandoff(classification.outcome) {
				if assignedCompletion != nil {
					if restoreErr := tasks.RestoreBackgroundHandoffCompletion(*assignedCompletion); restoreErr != nil {
						return 1, errors.Join(restoreErr, lease.Release(), windows.Abandon())
					}
				}
				if releaseErr := errors.Join(lease.Release(), windows.Close()); releaseErr != nil {
					return 1, fmt.Errorf("release task lease %s after background handoff: %w", assigned.Item.ID, releaseErr)
				}
				handoffs++
				c.recordStage(repo, runid, "work", classification.outcome, rot.Active(), iterStart, code, retries, 0, iterHead, hosts, nil, nil, res)
				if handoffs >= maxBackgroundHandoffs {
					ui.Failure(fmt.Sprintf("Stopped after %d live-background handoffs", handoffs),
						fmt.Sprintf("%s was returned to in progress.\nRun its checks and any peer work in the foreground before retrying.", active))
					// The box's 190 or 191 belongs to the stage record above, not to the loop's exit contract.
					return 1, ui.Reported(fmt.Errorf("provider ended with live background work %d times during recovery for task %s", handoffs, assigned.Item.ID))
				}
				ui.Alert("The agent exited while its background work was still running",
					fmt.Sprintf("The task was returned to in progress.\nBackground handoffs · %d of %d. Starting a fresh attempt.", handoffs, maxBackgroundHandoffs))
				continue
			}
			// The watchdog killed this attempt for proven silence. Any completion it produced is
			// premature: restore it, keep held audit authority truthful (rebase over a valid
			// complete rewrite, park fail-closed otherwise), release the lease, and retry under
			// the dedicated timeout policy — rotate to the next usable rung without cooling,
			// capped at three timeout outcomes during one recovery episode, no ordinary counter
			// consumed. A live-background handoff does not erase this independent timeout budget.
			if isProviderTimeout(classification.outcome) {
				if assignedCompletion != nil {
					if restoreErr := tasks.RestoreProviderTimeoutCompletion(*assignedCompletion, lease.Reopen != nil); restoreErr != nil {
						return 1, errors.Join(restoreErr, lease.Release(), windows.Abandon())
					}
				}
				rebase := lease.RebaseTimedOutAuditReopen
				if worker.localWorker() {
					rebase = lease.CheckPrivateAuditReopen
				}
				if authorityErr := rebase(workRepo, iterHead, forkspace.GitOut(workRepo, "rev-parse", "HEAD")); authorityErr != nil {
					baseline := lease.Reopen.BaselineHead
					parkErr := tasks.ParkStaleAuditReopen(assigned, baseline)
					releaseErr := errors.Join(lease.Release(), windows.Abandon())
					if parkErr != nil {
						return 1, errors.Join(authorityErr, fmt.Errorf("could not park stale audit task %s: %w", assigned.Item.ID, parkErr), releaseErr)
					}
					return 1, errors.Join(
						fmt.Errorf("task %s audit authority no longer matches the tree its timed-out attempt left: %w; %s", assigned.Item.ID, authorityErr, tasks.StaleAuditReopenRecovery(assigned.Item.ID, baseline)),
						releaseErr,
					)
				}
				departed, departureErr := windows.Departures()
				if len(departed) > 0 {
					departureErr = errors.Join(departureErr, fmt.Errorf(
						"work stage reopened unowned archived task(s) %s",
						strings.Join(departed, ", "),
					))
				}
				var unownedErr error
				if len(unowned) > 0 {
					unownedErr = tasks.UnownedCompletionError(unowned, nil)
				}
				if auditErr := errors.Join(unownedErr, departureErr); auditErr != nil {
					return 1, errors.Join(auditErr, lease.Release(), windows.Abandon())
				}
				if releaseErr := errors.Join(lease.Release(), windows.Close()); releaseErr != nil {
					return 1, fmt.Errorf("release task lease %s after provider timeout: %w", assigned.Item.ID, releaseErr)
				}
				timeouts++
				c.recordStage(repo, runid, "work", classification.outcome, rot.Active(), iterStart, code, retries, 0, iterHead, hosts, nil, nil, res)
				if timeouts >= maxProviderTimeouts {
					ui.Failure(fmt.Sprintf("Stopped after %d provider timeouts", timeouts),
						fmt.Sprintf("%s is still in progress.\nThe last attempt recorded %s.", active, silenceDetail(classification)),
						[2]string{"Continue:", continueCmd})
					// The killed attempt's status belongs to the stage record above, not to the loop's exit contract.
					return 1, ui.Reported(fmt.Errorf("provider attempt timed out %d times during recovery for task %s (%s)", timeouts, assigned.Item.ID, classification.outcome))
				}
				prev := rot.Active()
				rot.AdvanceOnTimeout(time.Now())
				next := rot.Active()
				resume := "Starting a fresh attempt"
				if next.String() != prev.String() {
					resume = "Starting a fresh attempt with " + cleanDiagnosticLine(agents.DisplayTarget(next.String()))
				}
				ui.Alert("Stopped an unresponsive task attempt",
					wrappedLoopText(fmt.Sprintf("%s. Provider timeouts · %d of %d. %s.", capitalize(silenceDetail(classification)), timeouts, maxProviderTimeouts, resume), 6))
				continue
			}
			handoffs, timeouts = 0, 0
			if cleanCredentialRetryCanReuseServices(workRepo, iterHead, headAfter, classification.outcome) {
				reuseWorkServices[assigned.Item.ID] = true
			}
			// Ref authority: from here through ConsumeAuditReopen/windows.Close(), this worktree's
			// HEAD is exclusive to this controller. Everything below assumes HEAD == headAfter; an
			// interactive coop run, a host signing rewrite, a fork land, or a human commit could move
			// it during the several filesystem operations between this line and ConsumeAuditReopen,
			// so the window closes that gap instead of trusting the value across it. The first action
			// inside the lock re-reads HEAD and compares — see tasks.EnterRefAuthorityWindow.
			refRelease, liveHead, refErr := tasks.EnterRefAuthorityWindow(c.cfg, workRepo, headAfter, nil)
			if refErr != nil {
				reason := refErr.Error()
				if errors.Is(refErr, tasks.ErrRefAuthorityMoved) {
					reason = fmt.Sprintf("HEAD moved from the validated %s to %s before task authority could be consumed — another process changed this checkout during completion", headAfter, liveHead)
				}
				var restoreErr error
				if assignedCompletion != nil {
					restoreErr = tasks.RestoreRefAuthorityFailure(*assignedCompletion, reason)
				}
				releaseErr := errors.Join(lease.Release(), windows.Abandon())
				return 1, errors.Join(tasks.RefAuthorityFailureError(assigned.Item.ID, reason, restoreErr), releaseErr)
			}
			// departures runs before the binding check so its ids are already known: the touched set
			// below needs them, and this restore/reject sequence stays in the exact order it ran in
			// before (departure churn still wins over a binding rejection).
			departed, departureErr := windows.Departures()
			keepAssignedCompletion := assignedCompletion != nil && classification.outcome == "success" && iterCtx.Err() == nil &&
				!slices.Contains(unowned, assigned.Item.ID)
			if worker.localWorker() && resumed == nil && receiptHead != worker.base && assignedCompletion != nil && worker.local.parent == "" {
				if lease.Reopen == nil && headAfter != worker.base && tasks.ReceivedAdvance(repo, worker.base, receiptHead, concurrent) {
					worker.local.parent = receiptHead
				} else {
					keepAssignedCompletion = false
				}
			}
			if departureErr == nil && keepAssignedCompletion && len(unowned) > 0 {
				departed, departureErr = unrestoredCompletionDepartures(hosts, departed, unowned)
			}
			var restoreErr error
			if departureErr != nil {
				if assignedCompletion != nil {
					restoreErr = tasks.RestoreCompromisedCompletion(*assignedCompletion, lease.Reopen != nil)
				}
				releaseErr := errors.Join(lease.Release(), windows.Abandon())
				refRelease()
				return 1, errors.Join(departureErr, restoreErr, releaseErr)
			}
			if len(departed) > 0 {
				if assignedCompletion != nil {
					restoreErr = tasks.RestoreCompromisedCompletion(*assignedCompletion, lease.Reopen != nil)
				}
				var windowErr error
				if restoreErr != nil {
					windowErr = windows.Abandon()
				} else {
					windowErr = windows.Close()
				}
				releaseErr := errors.Join(lease.Release(), windowErr)
				refRelease()
				departureErr = fmt.Errorf("work stage reopened unowned archived task(s) %s", strings.Join(departed, ", "))
				return 1, errors.Join(departureErr, restoreErr, releaseErr)
			}
			var missing []string
			completionCandidate := assignedCompletion
			// A tool refusal leaves the task in progress. If the worker exits successfully instead
			// of repairing it in-session, give the same bounded recovery as a rejected folder move.
			if completionCandidate == nil && classification.outcome == "success" && lease.Reopen == nil {
				current, ok, scanErr := tasks.CurrentTask(assigned.Root, assigned.Item.ID)
				if scanErr != nil {
					refRelease()
					return 1, errors.Join(scanErr, lease.Release(), windows.Abandon())
				}
				if ok && current.State == tasks.StateInProgress && current.NeedsHost == "" {
					checkErr := checkAssignedCompletion(workRepo, iterHead, assigned.Item.ID, nil, snapshot)
					if claim := completionClaim.Load(); claim != nil && claim.NoChange() {
						checkErr = checkNoChange()
					}
					if !errors.Is(checkErr, errCompletionBinding) {
						// A repaired commit without a successful final tool call is not completion.
						// Do not advance the iteration base and lose its gate/signoff attribution.
						releaseErr := errors.Join(lease.Release(), windows.Close())
						refRelease()
						stopErr := errors.Join(fmt.Errorf("task %s exited before confirming completion; its work is preserved in progress — inspect its task notes before retrying", assigned.Item.ID), checkErr, releaseErr)
						if checkErr == nil && releaseErr == nil {
							if canSetAside(headAfter) {
								cause := "The agent ended without closing the task."
								if checklistErr := tasks.RequireCompletedChecklist(current); checklistErr != nil {
									cause += " " + capitalize(strings.Join(diagnosticLines(checklistErr.Error()), " ")) + "."
								}
								leaveUnconfirmed(cause)
								continue
							}
							message := fmt.Sprintf("%s has a commit, but its completion was not confirmed.\nIts work is preserved in progress; co:op cannot safely advance to another task.", active)
							note := "loop stopped: the task has a commit, but its completion was not confirmed."
							if checklistErr := tasks.RequireCompletedChecklist(current); checklistErr != nil {
								message += "\n" + checklistErr.Error()
								note += " " + capitalize(strings.Join(diagnosticLines(checklistErr.Error()), " ")) + "."
								stopErr = errors.Join(stopErr, checklistErr)
							}
							// Whoever resumes the task finds why the loop stopped beside the work.
							noteTaskStop(assigned, note+" Inspect it with coop tasks path "+assigned.Item.ID+", then run "+continueCmd+".")
							ui.Failure("Task completion was not confirmed",
								message,
								[2]string{"Inspect:", "coop tasks path " + assigned.Item.ID},
								[2]string{"Then continue:", continueCmd})
							return 1, ui.Reported(stopErr)
						}
						return 1, stopErr
					}
					// A custom work.command that neither asked to complete its task nor bound a commit
					// to it simply did not finish it this time. That is no rejected completion to
					// repair: like any attempt without progress, it counts toward the stall limit.
					_, refused := taskTools.LatestAssignedTerminalRefusal()
					if agentCommand || refused || completionClaim.Load() != nil {
						candidate := tasks.QueuedTask{Root: assigned.Root, Item: current}
						completionCandidate = &candidate
						missing = []string{assigned.Item.ID}
					}
				}
			}
			// boundNoChange: the no-change close is over the task's one older commit. It owes the
			// final review like implemented work: nothing else has to have reviewed that commit.
			noChangeAccepted, boundNoChange := false, false
			// The refused no-change claim a rejection reports: the post-exit recheck's, else the tool's.
			latestRefusal, _ := taskTools.LatestAssignedTerminalRefusal()
			noChange := stillRefused(refusedNoChange.Load(), latestRefusal)
			if assignedCompletion != nil {
				missing, _ = tasks.CompletionUnbindableTasks(workRepo, iterHead, headAfter, finished, lease.Reopen, touched)
				if claim := completionClaim.Load(); claim != nil && claim.NoChange() {
					if err := checkNoChange(); err != nil {
						noChange = &noChangeRefusal{claim.Outcome, err}
					} else {
						missing = slices.DeleteFunc(missing, func(id string) bool { return id == assigned.Item.ID })
						noChangeAccepted = true
						boundNoChange = len(tasks.CommitsForTask(workRepo, headAfter, assigned.Item.ID)) > 0
					}
				}
			}
			if len(missing) > 0 {
				var problems []string
				if lease.Reopen == nil {
					problems = tasks.UnbindableTaskProblems(workRepo, iterHead, headAfter, missing, touched)
				}
				if noChange != nil {
					restoreErr = errors.Join(restoreErr, tasks.RestoreRejectedNoChange(*completionCandidate, noChange.outcome, noChange.err))
				} else {
					restoreErr = errors.Join(restoreErr, tasks.RestoreQueuedCompletion(*completionCandidate, lease.Reopen != nil, problems...))
				}
				canRepair := restoreErr == nil && len(unowned) == 0 && lease.Reopen == nil && classification.outcome == "success" && iterCtx.Err() == nil &&
					tasks.UncommittedCompletionCanRetry(workRepo, noChangeBase.head, headAfter, assigned.Item.ID, noChangeBase.checkout, noChangeAuthority)
				if canRepair && worker.localWorker() {
					canRepair = tasks.UncommittedCompletionCanRetry(repo, noChangeBase.hostHead, worker.base, assigned.Item.ID, noChangeBase.hostCheckout, noChangeAuthority)
				}
				parked := canRepair && completionRepairs[assigned.Item.ID] > 0
				if parked {
					restoreErr = tasks.ParkUncommittedCompletion(assigned)
				}
				var windowErr error
				if restoreErr != nil {
					windowErr = windows.Abandon()
				} else {
					windowErr = windows.Close()
				}
				releaseErr := errors.Join(lease.Release(), windowErr)
				refRelease()
				if canRepair && restoreErr == nil && releaseErr == nil {
					outcome := "completion_rejected"
					if parked {
						// A later explicit unblock is a new human decision, not an automatic retry
						// of the old claim. Do not carry its checkout or repair count across it.
						delete(noChangeBaselines, baselineKey)
						delete(completionRepairs, assigned.Item.ID)
						outcome = "completion_blocked"
						ui.Alert("“"+cleanDiagnosticLine(active)+"” still cannot be completed",
							"The repair attempt did not produce an accepted completion.\nThe task is blocked for your decision.\nAnswer it: coop tasks decisions -i")
						ui.Note("")
						ui.Note("Continuing the task queue.")
					} else {
						completionRepairs[assigned.Item.ID]++
						reason := "No task-bound commit was found"
						if noChange != nil {
							reason = fmt.Sprintf("The %s outcome was not accepted: %v", noChange.outcome, noChange.err)
						}
						ui.Alert("Completion was not accepted for “"+cleanDiagnosticLine(active)+"”",
							reason+", starting one repair attempt.")
					}
					c.recordStage(repo, runid, "work", outcome, rot.Active(), iterStart, code, retries, 0, iterHead, hosts, nil, nil, res)
					continue
				}
				var unownedErr error
				if len(unowned) > 0 {
					unownedErr = tasks.UnownedCompletionError(unowned, nil)
				}
				bindErr := tasks.UnbindableCompletionError(missing, problems, restoreErr)
				cause := unverifiedBinding
				if lease.Reopen != nil {
					// With audit authority, missing is exactly the assigned reopened task and the
					// failure was the semantic replay validation, not trailer counting.
					bindErr = tasks.AuditCompletionError(missing[0], nil, restoreErr)
				} else if noChange != nil {
					bindErr = errors.Join(fmt.Errorf("outcome %s rejected for task %s: %w", noChange.outcome, assigned.Item.ID, noChange.err), restoreErr)
					cause, problems = fmt.Sprintf("The %s outcome was not accepted.", noChange.outcome), []string{noChange.err.Error()}
				}
				if lease.Reopen == nil && restoreErr == nil && unownedErr == nil && releaseErr == nil {
					failRejectedCompletion(active, assigned.Item.ID, continueCmd, cause, problems)
					return 1, ui.Reported(bindErr)
				}
				return 1, errors.Join(bindErr, unownedErr, releaseErr)
			}
			if len(unowned) > 0 && !keepAssignedCompletion {
				if assignedCompletion != nil {
					restoreErr = errors.Join(restoreErr, tasks.RestoreCompromisedCompletion(*assignedCompletion, lease.Reopen != nil))
				}
				var windowErr error
				if restoreErr != nil {
					windowErr = windows.Abandon()
				} else {
					windowErr = windows.Close()
				}
				releaseErr := errors.Join(lease.Release(), windowErr)
				refRelease()
				return 1, errors.Join(tasks.UnownedCompletionError(unowned, restoreErr), releaseErr)
			}
			if lease.Reopen != nil && iterHead != headAfter && !worker.localWorker() {
				// Accepted rework replays the commits after its own, which other reopened tasks' audit
				// authority records by commit ID.
				if err := tasks.CarryReopenedReviews(workRepo, hosts, pendingReview.IDs(), iterHead, lease.Reopen); err != nil {
					releaseErr := errors.Join(lease.Release(), windows.Close())
					refRelease()
					return 1, errors.Join(fmt.Errorf("keep final-review authority across the rework of task %s: %w", assigned.Item.ID, err), releaseErr)
				}
			}
			preserve := lease.PreserveBlockedAuditReopen
			if worker.localWorker() {
				preserve = lease.CheckBlockedPrivateAuditReopen
			}
			if err := preserve(workRepo, iterHead, headAfter); err != nil {
				releaseErr := errors.Join(lease.Release(), windows.Close())
				refRelease()
				return 1, errors.Join(fmt.Errorf("preserve task %s blocked audit reopen authority: %w", assigned.Item.ID, err), releaseErr)
			}
			// A person's answer to coop tasks unblock turns this note into authority to close the task
			// without a new commit; nothing the box writes can. Only a commit made before the worker
			// blocked the task counts.
			if err := lease.RecordCommittedBlock(workRepo, iterHead, taskTools.AssignedBlockHead(), headAfter); err != nil {
				releaseErr := errors.Join(lease.Release(), windows.Close())
				refRelease()
				return 1, errors.Join(fmt.Errorf("record that task %s was committed before it blocked: %w", assigned.Item.ID, err), releaseErr)
			}
			// Finalize only the completion whose lease this controller owns. Concurrent controllers
			// close their own crash boundaries. The audit restored unowned moves; their rejection
			// does not undo this task's independently verified completion.
			var workerUpdate *tasks.ForkWork
			if assignedCompletion != nil {
				checkFolder := func() error {
					return lease.CheckAssignment(assigned.Root, assigned.Item.ID, tasks.StateDone)
				}
				restore := func() error {
					if err := checkFolder(); err != nil {
						return err
					}
					return tasks.RestoreUnrecordedCompletion(*assignedCompletion)
				}
				if err := checkFolder(); err != nil {
					releaseErr := errors.Join(lease.Release(), windows.Abandon())
					refRelease()
					return 1, errors.Join(err, releaseErr)
				}
				if len(unowned) > 0 {
					note := fmt.Sprintf("Completion rejected for unleased task(s) %s; restored to in progress. Continuing with %s.", strings.Join(unowned, ", "), assigned.Item.ID)
					if err := tasks.AppendTaskLogStrict(assignedCompletion.Item.Dir, note); err != nil {
						restoreErr := restore()
						releaseErr := errors.Join(lease.Release(), windows.Abandon())
						refRelease()
						return 1, errors.Join(err, restoreErr, releaseErr)
					}
					ui.Warn("%s", note)
				}
				cleanupErr := checkFolder()
				if cleanupErr == nil && worker.localWorker() {
					if noChangeAccepted && worker.base != headAfter {
						err := errors.Join(errors.New("cannot report no change with an unpublished commit"), restore(), lease.Release(), windows.Abandon())
						refRelease()
						return 1, err
					}
					hostRelease, publishErr := worker.publishLocal(iterCtx, c, *assignedCompletion, lease, reviewPlan, headAfter, leftUncommitted, len(custom) > 0)
					privateRelease := refRelease
					refRelease = func() { hostRelease(); privateRelease() }
					if publishErr != nil {
						releaseErr := errors.Join(worker.park(), lease.Release(), windows.Close())
						refRelease()
						moved := errors.Is(publishErr, tasks.ErrRefAuthorityMoved) && resumed == nil
						canContinue := releaseErr == nil && lease.Reopen == nil && !resumingPendingReview && !reviewingReservedQueue
						if moved && canContinue && lostRaces[baselineKey] < maxTaskReplays {
							// The next attempt moves the private commit onto the project's new one, and its
							// agent checks and commits again. Nothing of this attempt is published.
							lostRaces[baselineKey]++
							c.recordStage(repo, runid, "work", "pending", rot.Active(), iterStart, code, retries, 0, iterHead, hosts, nil, nil, res)
							continue
						}
						if moved {
							publishErr = printParkedWork(assigned, active, repo, &box.ParkedWork{Dir: worker.source, Base: worker.base, Err: publishErr}, continueCmd)
						}
						if (moved || publishErr == box.ErrLocalApproval) && canContinue {
							if resumed == nil {
								c.recordStage(repo, runid, "work", "pending", rot.Active(), iterStart, code, retries, 0, iterHead, hosts, nil, nil, res)
							}
							if moved {
								leaveTask(assigned, current, "the project got another commit first", publishErr)
								continue
							}
							leaveTask(assigned, current, box.ErrLocalApproval.Error(), publishErr)
							ui.Note("Waiting for coop approve on %s.", cleanDiagnosticLine(current.title))
							defer func() {
								result = errors.Join(result, worker.refreshApproval(iterCtx, c, owner, noChangeAuthority))
							}()
							continue
						}
						if held := new(box.PersonsEdit); errors.As(publishErr, &held) && canContinue && resumed == nil {
							publishErr = printHeldByEdit(assigned, active, held, worker.source, continueCmd)
							c.recordStage(repo, runid, "work", "pending", rot.Active(), iterStart, code, retries, 0, iterHead, hosts, nil, nil, res)
							leaveTask(assigned, current, "the project has an uncommitted edit of a file it changes", publishErr)
							continue
						}
						return 1, errors.Join(publishErr, releaseErr)
					}
					workRepo = repo
					headAfter = worker.local.published
					if worker.local.parent != "" {
						worker.base, iterHead = worker.local.parent, worker.local.parent
					}
					if lease.Reopen != nil && iterHead != headAfter {
						cleanupErr = tasks.CarryReopenedReviews(repo, hosts, pendingReview.IDs(), iterHead, lease.Reopen)
					}
					if cleanupErr == nil {
						cleanupErr = tasks.CheckpointPendingReviewEnd(reviewPlan, headAfter, lease)
					}
				}
				installed := worker.localWorker() && worker.local.published != "" && iterHead != headAfter
				if installed {
					if cleanupErr == nil {
						cleanupErr = tasks.FinalizeInstalledCompletion(*assignedCompletion)
					}
					if cleanupErr != nil {
						_, parkErr := lease.StageLocalCompletion(*assignedCompletion, false)
						cleanupErr = errors.Join(cleanupErr, parkErr)
					}
				} else if cleanupErr == nil {
					cleanupErr = tasks.FinalizeQueuedCompletion(*assignedCompletion)
				}
				if cleanupErr != nil {
					releaseErr := errors.Join(lease.Release(), windows.Abandon())
					refRelease()
					return 1, errors.Join(fmt.Errorf("%w — completion was not accepted; fix the obstruction and re-run `coop loop`", cleanupErr), releaseErr)
				}
				var receiptErr error
				if installed && c.beforeLocalReceipt != nil {
					receiptErr = c.beforeLocalReceipt()
				}
				if worker != nil && !worker.localWorker() {
					workerUpdate, receiptErr = worker.update(assigned.Item.ID, c.activityTask.Assignment, forkName, headAfter, loopStartHead, gateSources, leftUncommitted, betweenEnabled)
					if workerUpdate != nil && len(custom) > 0 && receiptErr == nil {
						// A custom work command has no per-task reviewer. The fork
						// still owes its separate final candidate review.
						workerUpdate.Custom, workerUpdate.Audit = true, ""
					}
					if workerUpdate != nil && lease.Reopen != nil {
						workerUpdate.Reopen = lease.Reopen.Generation
					}
				}
				if (len(custom) == 0 || workerUpdate != nil && workerUpdate.Custom && !noChangeAccepted) && (!noChangeAccepted || boundNoChange) {
					if receiptErr == nil {
						if workerUpdate == nil {
							receiptErr = lease.MarkCompletedForReview(workRepo, assignedCompletion.Item, reviewPlan, iterHead == headAfter)
						} else {
							receiptErr = lease.MarkForkWorkForReview(workRepo, assignedCompletion.Item, reviewPlan, iterHead == headAfter, *workerUpdate)
						}
					}
				} else if receiptErr == nil {
					// An unbound no-change outcome has no review receipt. Only
					// retire a draft identical to the live, unchanged fork.
					if workerUpdate != nil {
						if workerUpdate.Head != workerUpdate.Before {
							receiptErr = errors.New("cannot report no change with unpublished commits")
						} else {
							receiptErr = box.ArchiveWorker(c.activityRepo, forkspace.Identity{Name: forkName, Generation: forkspace.Generation(c.forkGeneration)}, workerUpdate.Assignment, workerUpdate.Draft)
						}
						workerUpdate = nil
					}
					if receiptErr == nil {
						receiptErr = lease.MarkCompleted(assignedCompletion.Item.Dir)
					}
				}
				if receiptErr != nil {
					var restoreErr error
					if installed {
						_, restoreErr = lease.StageLocalCompletion(*assignedCompletion, false)
					} else {
						restoreErr = restore()
					}
					clearErr := lease.ClearCompleted()
					releaseErr := errors.Join(lease.Release(), windows.Abandon())
					refRelease()
					return 1, errors.Join(fmt.Errorf("record task completion %s: %w", assigned.Item.ID, receiptErr), restoreErr, clearErr, releaseErr)
				}
				if worker.localWorker() {
					archiveErr := worker.gate.ArchiveLocalWorker()
					if err := errors.Join(archiveErr, worker.park()); err != nil {
						refRelease()
						return 1, errors.Join(err, lease.Release(), windows.Close())
					}
				}
				// A private repair consumes its reopen authority only at installation.
				if workerUpdate == nil {
					if consumeErr := lease.ConsumeAuditReopen(); consumeErr != nil {
						releaseErr := errors.Join(lease.Release(), windows.Close())
						refRelease()
						return 1, errors.Join(fmt.Errorf("consume task %s audit reopen authority: %w", assigned.Item.ID, consumeErr), releaseErr)
					}
				}
			}
			refRelease()
			if releaseErr := errors.Join(lease.Release(), windows.Close()); releaseErr != nil {
				return 1, fmt.Errorf("release task lease %s: %w", assigned.Item.ID, releaseErr)
			}
			if worker != nil {
				// A retry can amend its own private commit. Only the original
				// fork base is guaranteed to be in the published history.
				iterHead = worker.base
				if workerUpdate == nil && (!worker.localWorker() || assignedCompletion == nil) {
					headAfter = iterHead
				}
			}
			if workerUpdate != nil {
				if err := spec.PublishWorker(iterCtx, *workerUpdate); err != nil {
					return 1, err
				}
				if got, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "HEAD^{commit}"); err != nil || got != headAfter {
					return 1, errors.Join(errors.New("fork changed after worker publication"), err)
				}
			}
			if assignedCompletion != nil {
				noChangeBase.hostCheckout = nil
				noChangeBase.checkout = nil // release per-path evidence once the host accepted it
				noChangeBaselines[baselineKey] = noChangeBase
				completedThisRun[assignedCompletion.Item.ID] = true
				idleEnds = 0
				if !noChangeAccepted {
					if err := noChangeAuthority.RecordLoopCommit(repo, headAfter, assignedCompletion.Item.ID); err != nil {
						return 1, err
					}
				}
				if noChangeAccepted {
					reviewBaseline[assignedCompletion.Item.ID] = assignedCompletion.Item.Dir
				}
				pendingReopened = slices.DeleteFunc(pendingReopened, func(id string) bool {
					return id == assignedCompletion.Item.ID
				})
				completedLine := taskReportLine(assignedCompletion.Item, scopes[assignedCompletion.Root])
				completedLines = rememberCompletion(completedLines, completedLine)
				printTaskCompleted(completedLine)
				if !noChangeAccepted {
					printTaskRuns(runsOnHost(repo, iterHead, headAfter))
				}
				if tasks.WarnTaskBulk(assignedCompletion.Root, assignedCompletion.Item.Dir) {
					ui.Note("") // what the run prints next is not part of the warning's advice
				}
			}
			gateHits, gateErr := tasks.ProtectedGateChanges(repo, iterHead, headAfter, gateSources)
			health.noteIteration(finished, gateHits)
			// A second Ctrl-C canceled iterCtx and tore the box down mid-iteration — stop only after
			// completion validation and finalization closed the crash boundary above. Record the actual
			// attempt as interrupted rather than silently dropping it from telemetry.
			if iterCtx.Err() != nil {
				c.recordStage(repo, runid, "work", "interrupted", rot.Active(), iterStart, code, retries, 0, iterHead, hosts, finished, gateHits, res)
				break
			}
			action, wait, resetAt := decideIteration(classification, time.Now(), &fails, &waits, &retries)
			// Host signing rewrites commit SHAs. Do it before recording successful work so telemetry and
			// every reviewer name the final commits rather than the unsigned pre-rebase heads.
			if action == actContinue && (worker == nil || workerUpdate != nil || worker.localWorker() && assignedCompletion != nil) && forkspace.WantsSigning() {
				unsignedHead := headAfter
				sign := c.host.signUnpushed
				if workerUpdate != nil {
					sign = func(repo, base string) (int, error) { return c.host.signWorker(repo, base, reviewPlan) }
				}
				if signed, serr := sign(repo, iterHead); serr != nil {
					printSigningFailure(0, serr)
				} else if signed > 0 {
					ui.Note("Signed %s with your host key.", ui.Count(signed, "commit"))
					if err := noChangeAuthority.CarrySigning(repo, unsignedHead, forkspace.GitOut(repo, "rev-parse", "HEAD")); err != nil {
						return 1, err
					}
				}
				headAfter = forkspace.GitOut(repo, "rev-parse", "HEAD")
				if workerUpdate != nil {
					if err := tasks.FinishWorkerSigning(reviewPlan, headAfter); err != nil {
						return 1, err
					}
				} else if len(custom) == 0 {
					if err := tasks.CheckpointPendingReviewEnd(reviewPlan, headAfter, nil); err != nil {
						return 1, err
					}
				}
			}
			if resumed == nil {
				c.recordStage(repo, runid, "work", classification.outcome, rot.Active(), iterStart, code, retries, 0, iterHead, hosts, finished, gateHits, res)
			}
			// Review a just-completed task now when a successful iteration has ordinary between
			// review configured OR its complete run-bound diff touched the gate. Protected completion
			// is checked even when the worker exited nonzero, so a retry cannot hand a changed checker
			// to the next task before the mandatory audit runs.
			if len(custom) == 0 {
				if assignedCompletion != nil && !noChangeAccepted {
					finishedDirs := []string{assignedCompletion.Item.ID + " — " + assignedCompletion.Item.Dir}
					finishedIDs := taskIDsOf(finishedDirs)
					runChanges, changesErr := loopChangesFor(repo, loopStartHead, headAfter, gateSources, finishedIDs)
					// A range Coop cannot read stops the run. A box can break the objects or refs the
					// read needs, so the failure is no evidence the gate is untouched, and a reviewer
					// reading the same repository can hit the same failure. The task keeps its
					// final-review debt, which the continue command settles before it claims a task.
					unlisted := gateErr
					if unlisted == nil {
						unlisted = changesErr // both usually fail on the same object; one names the cause
					}
					if unlisted != nil {
						ui.Failure("Could not list the files this task changed",
							fmt.Sprintf("%v\nco:op cannot tell whether “%s” changed the project checks, so it stopped before starting another task.\nRepair the repository, then continue: that run reviews this task before any other work.",
								unlisted, cleanDiagnosticLine(assignedCompletion.Item.Title)),
							[2]string{"Continue:", continueCmd})
						return 1, ui.Reported(fmt.Errorf("list the files task %s changed: %w", assignedCompletion.Item.ID, unlisted))
					}
					stepChanges := runChanges.forTasks(finishedIDs)
					// A gate file left changed with no commit gets what a committed change gets: the
					// same audit, with the same outcomes. The loop cannot tell this box's edit from
					// another session's to the same file during the attempt, and a commit of that
					// content would be audited whoever made it, so the content decides, not the author.
					auditGateFiles := tasks.ProtectedGateFiles(slices.Concat(stepChanges.gateFiles(), gateHits, leftUncommitted), gateSources)
					setPrompt, auditAvailable := betweenAuditSetPrompt(betweenEnabled, lc.Between.Prompt, auditGateFiles)
					protectedAudit := len(auditGateFiles) > 0
					runAudit := shouldRunBetweenAudit(action == actContinue, auditAvailable, protectedAudit)
					if runAudit {
						betweenCohort, loadErr := tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
						if loadErr != nil {
							return 1, fmt.Errorf("capture between-review subjects: %w", loadErr)
						}
						betweenRecords, selectErr := pendingReviewRecordsForIDs(betweenCohort, finishedIDs)
						if selectErr != nil {
							return 1, selectErr
						}
						pendingReview = betweenCohort
						c.markLog("")
						if protectedAudit {
							printProtectedReview(activeRotations.between.Active().String(), auditGateFiles, leftUncommitted)
						} else {
							reviewHeader("Reviewing task: "+assignedCompletion.Item.Title, activeRotations.between.Active().String())
						}
						prompt, promptErr := seedReviewPrompt(
							loopBetweenPrompt(repo, queues, substituteLoopVars(setPrompt, stepChanges, health, nil), finishedDirs, auditGateFiles, leftUncommitted),
							reviewContext{text: stepChanges.reviewBlock(health, nil)},
							uncommittedGateBlock(gateRepo, leftUncommitted),
							reviewContext{text: reviewPacket(repo, startupProject, finishedDirs, stepChanges), standIn: reviewPacketStandIn},
						)
						// An ordinary configured audit warns and continues. A protected audit is mandatory:
						// failure stops before another task can trust the changed gate.
						stage := "between audit"
						if protectedAudit {
							stage = "protected audit"
						}
						// A first Ctrl-C is a soft stop: the completed task still earns its audit. Only
						// the second cancels iterCtx; its Done channel also wakes a review backoff promptly.
						hardStop := iterCtx.Done()
						observe := func(run reviewRunResult, start time.Time, headBefore string) {
							c.recordStage(repo, runid, "between", run.outcome, run.target, start, run.exit, run.retries, len(run.reopened), headBefore, hosts, nil, auditGateFiles, run.usage)
						}
						// A prompt that does not fit a box starts no reviewer: the review could not run,
						// which an ordinary audit reports and a protected one stops on, as below.
						var btRun reviewRunResult
						rerr := promptErr
						localAudit := forkName == "" && lc.Between.Writes.RepositoryWritable() && promptErr == nil
						if localAudit {
							if err := tasks.BeginLocalAudit(hosts, betweenRecords, stage); err != nil {
								return 1, err
							}
						}
						for reruns := 0; promptErr == nil; {
							btRun, rerr = c.runReviewVerdict(iterCtx, repo, img, activeRotations.between, forkName, prompt, reviewActivity(stage, finishedIDs), reviewCmd, hosts, finishedIDs, "", &reviewPlan, lc.Between.Writes, sink, peers, hardStop, observe)
							checkpointReviewRecords(betweenRecords, btRun)
							if iterCtx.Err() != nil || !rerunChangedReview(rerr, lc.Between.Writes, &reruns) {
								break
							}
							reviewBaseline = reviewBaselineAfterVerdict(reviewBaseline, nil, nil, btRun.concurrent)
						}
						reviewBaseline = reviewBaselineAfterVerdict(reviewBaseline, nil, nil, btRun.concurrent)
						reopenedIDs := btRun.reopened
						health.noteReopen(reopenedIDs)
						if len(reopenedIDs) > 0 {
							reopenedRecords, selectErr := pendingReviewRecordsForIDs(tasks.PendingReviewCohort{Subjects: betweenRecords}, reopenedIDs)
							if selectErr != nil {
								return 1, selectErr
							}
							if err := tasks.MarkExpectedPendingReviewsReopened(hosts, reopenedRecords); err != nil {
								return 1, fmt.Errorf("record between-review reopens: %w", err)
							}
							if resumingPendingReview || reviewingReservedQueue {
								pendingReopened = slices.Compact(slices.Sorted(slices.Values(append(pendingReopened, reopenedIDs...))))
							}
						}
						if len(btRun.concurrent) > 0 || len(btRun.blocked) > 0 {
							pendingReview, err = tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
							if err != nil {
								return 1, fmt.Errorf("reload concurrent between-review subjects: %w", err)
							}
						}
						if errors.Is(rerr, errReviewInterrupted) {
							break
						}
						if stopsTheRun(rerr) || errors.Is(rerr, tasks.ErrCompletionWindowAudit) || errors.Is(rerr, errReviewVerdict) {
							return 1, rerr
						}
						if rerr != nil && !protectedAudit {
							if localAudit {
								if err := tasks.FinishPendingAudit(hosts, betweenRecords); err != nil {
									return 1, err
								}
							}
							ui.Alert("The task review could not run",
								fmt.Sprintf("%v\n%s was left unreviewed.", rerr, assignedCompletion.Item.Title))
						}
						interrupted := iterCtx.Err() != nil
						if verdictErr := protectedAuditVerdict(protectedAudit, rerr); verdictErr != nil {
							ui.Failure("Could not verify changes to project checks",
								fmt.Sprintf("%v\nThe review failed before another task could start.\n%s still needs review.", verdictErr, assignedCompletion.Item.Title),
								[2]string{"Continue:", continueCmd})
							return 1, ui.Reported(fmt.Errorf("protected-change audit for %s: %w", strings.Join(finishedIDs, ", "), verdictErr))
						}
						if rerr == nil && !interrupted {
							// A reopened or blocked task keeps what it owes: its next completion is
							// audited on the same files, as its commits are.
							if len(reopenedIDs) == 0 && len(btRun.blocked) == 0 {
								if localAudit || btRun.forkUpdate != nil || workerUpdate != nil && workerUpdate.Audit != "" {
									if err := tasks.FinishPendingAudit(hosts, betweenRecords); err != nil {
										return 1, err
									}
								}
								uncommittedGate.Passed()
							}
							audits.capture(finishedIDs, append(slices.Clone(reopenedIDs), btRun.blocked...), protectedAudit, btRun.output)
							audits.drop(append(slices.Clone(reopenedIDs), btRun.blocked...))
						}
					}
				}
			}
			// A first Ctrl-C lets completion binding, host signing, and the mandatory between/protected
			// audit finish, then skips retries and the final signoff. The exit remains interrupted (130),
			// because an intentionally incomplete batch is not queue verification.
			if softStop.Load() {
				break
			}
			// --debug-on-fail: on a non-rate-limit failure, open an interactive box shell
			// (same repo/image) to inspect, then retry — instead of the auto-retry/stop. Ctrl-C in
			// the shell reaches only the box, so the retry waits out a short countdown the loop's
			// own Ctrl-C can end; one pressed while the shell's box stops ends the loop at once.
			if (action == actRetry || action == actStop) && debugOnFail && assignedCompletion == nil && currentTask.State == tasks.StateInProgress && ui.IsTerminal(os.Stdin) {
				if err := c.debugRetry(iterCtx, repo, img, agent, spec.ForkName, softStop.Load, wake, worker); err != nil {
					return 1, fmt.Errorf("open private debug shell: %w", err)
				}
				fails = 0 // the developer intervened; don't count this toward the stop cap
				continue
			}
			switch action {
			case actContinue:
				// A clean iteration that neither finishes/blocks a task NOR commits means the agent keeps
				// continuing an in_progress task it can't complete — advanceStall bails after maxStalls
				// rather than loop forever (a commit or a block still counts as progress, and so does a
				// task handed back to wait for another one: the next pick takes other work).
				current, exists, currentErr := tasks.CurrentTask(assigned.Root, assigned.Item.ID)
				if currentErr != nil {
					return 1, fmt.Errorf("read task %s after its host handoff: %w", assigned.Item.ID, currentErr)
				}
				if exists && current.NeedsHost != "" && (current.State == tasks.StateTodo || current.State == tasks.StateInProgress) {
					handoff := taskLine{id: current.ID, title: current.Title, needsHost: current.NeedsHost}
					if c.forkOwner == "" {
						handoff.taskFile = filepath.Join(current.Dir, "task.md")
					}
					printHostHandoff(handoff)
					counts, progressErr := tasks.QueueProgress(hosts)
					if progressErr != nil {
						return 1, &progressReadError{what: "the task queue", err: progressErr}
					}
					head, headErr := forkspace.GitOutErr(repo, "rev-parse", "HEAD")
					if headErr != nil {
						return 1, &progressReadError{what: "HEAD of " + repo, err: headErr}
					}
					prevHead, settledBaseline, stalls = head, counts.Done+counts.Blocked, 0
				} else {
					if waiting {
						stalls = 0
					}
					var stop error
					prevHead, settledBaseline, stalls, stop = c.advanceStall(repo, hosts, prevHead, settledBaseline, stalls, active)
					if stop != nil {
						headline, cause := stallNotice(stop, active)
						ui.Failure(headline, cause, [2]string{"Task:", "coop tasks path " + assigned.Item.ID},
							[2]string{"Continue:", continueCmd})
						// The stalled attempts exited 0, but the run did not finish its work.
						return 1, ui.Reported(stop)
					}
				}
			case actWait:
				// A rate/usage limit is expected on long runs. With more than one target in
				// the ladder, switch to the next provider/model/account rung and retry immediately;
				// otherwise wait for the reset. Either way the same iteration is retried, not burned.
				if rot.Rotates() {
					// Advancing the rotation is the point — the loop head re-derives the agent
					// from rot (applyTarget).
					c.rotateOnLimit(rot, classification.limit, &waits, wake)
				} else {
					c.waitOutLimit(wait, resetAt, classification.limit.Capacity, wake)
				}
			case actRetryNow:
				ui.Note("The model reached its response limit.")
				if wait > 0 {
					ui.Note("  Continuing in %s.", humanWait(wait))
					ladder.SleepOrWake(wait, wake)
				} else {
					ui.Note("  Continuing now.")
				}
			case actRetry:
				ui.Alert("Task attempt failed",
					wrappedLoopText(attemptCause(attemptSubject(agent, custom), code, runErr), 6)+"\n"+
						retryNotice(wait, fails))
				waitToRetry(wait, wake)
			case actLimitStop:
				ui.Failure(fmt.Sprintf("Stopped after %d usage-limit waits", maxLimitWaits),
					"Every configured agent was still rate limited.",
					[2]string{"Continue:", continueCmd})
				return 1, ui.Reported(fmt.Errorf("still rate limited after %d waits", maxLimitWaits))
			case actStop:
				cause := attemptCause(attemptSubject(agent, custom), code, runErr)
				noteTaskStop(assigned, fmt.Sprintf("loop stopped after %d failed attempts; last attempt: %s", fails, cause))
				ui.Failure(fmt.Sprintf("Stopped after %d failed attempts", fails),
					wrappedLoopText("Last attempt: "+cause, 6)+"\n"+fmt.Sprintf("%s did not finish.", active),
					[2]string{"Task:", "coop tasks path " + assigned.Item.ID},
					[2]string{"Continue:", continueCmd})
				// The worker's raw status belongs to attempt telemetry, not the loop's
				// public exit contract (2 is usage; 3 means only blocked work remains).
				return 1, ui.Reported(fmt.Errorf("iteration failed %d times since the last success", fails))
			case actAuthStop:
				// A dead credential is no reason to abandon the queue while another account can still
				// work: mark this rung unusable for the run and switch, exactly as a rate limit does.
				// The mark is sticky, so this rotates at most once per rung and can't spin. Only when
				// EVERY rung has failed authentication is there nothing left to try.
				if rot.Rotates() && rot.OnAuthFailure(time.Now()) {
					ui.Alert(authHeadline(target),
						wrappedLoopText(fmt.Sprintf("Continuing with %s.", cleanDiagnosticLine(agents.DisplayTarget(rot.Active().String()))), 6),
						[2]string{"Sign in again:", loginCommand(target)})
					break
				}
				ui.Failure("No configured agent could sign in",
					"Authentication failed for every available account.",
					[2]string{"Sign in again:", loginCommand(target)})
				return 1, ui.Reported(rotationAuthenticationError(rot, target))
			case actOutputStop:
				// retries counts limit hits: the stop comes on the hit after the last allowed retry.
				ui.Failure(fmt.Sprintf("Stopped after the model reached its response limit %d times", retries),
					fmt.Sprintf("%s did not finish within the model's response limit.", active),
					[2]string{"Task:", "coop tasks path " + assigned.Item.ID})
				return 1, ui.Reported(fmt.Errorf("iteration reached the model output limit %d times", retries))
			}
		}
		// A requested stop (soft: the current iteration finished; hard: it was torn down) skips the
		// signoff pass and the drain summary — the queue isn't done, the user asked to stop.
		if softStop.Load() || iterCtx.Err() != nil {
			cf, err := tasks.QueueProgress(hosts)
			if err != nil {
				return 1, err
			}
			pending, _ := completedReviewSubjects(hosts, completedThisRun)
			c.notePendingFinalReview(pending)
			c.closeWith(func() { printInterrupted(cf, continueCmd, false) })
			return LoopInterruptedExitCode, nil
		}
		if limit.enabled() && !reviewingReservedQueue {
			cf, err := tasks.QueueProgress(hosts)
			if err != nil {
				return 1, err
			}
			resumeDebt := len(pendingReview.Subjects) > 0
			if limit.only && limit.settled == 0 && !resumeDebt {
				if len(limit.handedOff) > 0 {
					c.closeWith(func() { printChosenHandedOff(limit) })
				} else {
					c.closeWith(func() { printChosenUnstarted(limit) })
				}
				return 1, nil
			}
			if limit.settled == 0 && !resumeDebt {
				early, err := readNotYetDue(hosts)
				if err != nil {
					return 1, err
				}
				actionable, blocked, err := queueTaskLines(hosts, scopes, early, c.forkOwner != "")
				if err != nil {
					return 1, err
				}
				c.closeWith(func() {
					if hostOnly(actionable) {
						printFinalVerdict(cf, actionable, blocked, early, continueCmd, false)
					} else {
						printNoActionableTasks(cf, early)
					}
				})
				return loopExitCode(cf, early), nil
			}
			if limit.settled > 0 {
				pending, _ := completedReviewSubjects(hosts, completedThisRun)
				c.notePendingFinalReview(pending)
				c.closeWith(func() { printTaskLimitReached(limit, continueCmd) })
				if len(limit.handedOff) > 0 {
					return 1, nil // a chosen task waits for the host: unfinished, as any host wait
				}
				return 0, nil
			}
		}
		// A custom work.command isn't the signoff-aware agent form, so it gets no signoff pass: drain
		// the queue, then report.
		if len(custom) > 0 {
			break
		}
		// Scale the cap to tasks this controller actually accepted, not successful attempts that
		// happened to leave the same task in progress.
		maxReviewRounds = signoffRoundCap(len(completedThisRun), signoffRounds(lc))
		// The round's subjects: what entered done/ since the last accepted round (for round 1, since
		// the run started) — a folder diff, so it also catches a completion with no commit. Nothing
		// new means nothing to review: skip the pass instead of burning a box on 99_done/'s history.
		doneNow, err := doneTaskDirs(hosts)
		if err != nil {
			return 1, err
		}
		subjects := newlyFinishedForReview(reviewBaseline, doneNow, pendingReview)
		// A round an earlier run stopped between its parts counts what those parts reopened.
		roundReopened, resumedRound := startedRoundReopened, finishStartedRound
		startedRoundReopened, finishStartedRound = nil, false
		if len(subjects) == 0 && len(roundReopened) == 0 {
			break // nothing newly completed: a review with no subject is not a verdict
		}
		subjectIDs := taskIDsOf(subjects)
		// A host completion that landed between loop bookkeeping steps still carries its receipt.
		// Enroll it before launching the reviewer; the folder diff names subjects, never authority.
		if err := tasks.EnrollExistingPendingReviews(repo, hosts, subjectIDs, reviewPlan); err != nil {
			return 1, fmt.Errorf("preserve final-review subjects: %w", err)
		}
		// A review whose window holds a merge commit can never run; its subjects go to a person
		// instead of stopping this and every later loop here.
		handed, err := tasks.HandOverUnreadableReviews(repo, hosts, subjectIDs)
		c.noteHandedOverReviews(handed)
		if err != nil {
			if len(handed) > 0 {
				// Blocked, but a record may be left: the next start retires it, and a close before
				// that would find the review still recorded.
				err = fmt.Errorf("%w; run %s to retire their reviews before you close them", err, reviewPlan.ReviewOnlyCommand())
			}
			return 1, fmt.Errorf("hand final-review round %d subjects to a person: %w", signoffRound, err)
		}
		if len(handed) > 0 {
			subjects = slices.DeleteFunc(subjects, func(s string) bool { return slices.Contains(handed, taskIDsOf([]string{s})[0]) })
			subjectIDs = taskIDsOf(subjects)
			if len(subjects) == 0 && len(roundReopened) == 0 {
				break
			}
		}
		// The round's subjects are fixed above: a completion during the round is reviewed after it.
		// When they do not fit one prompt, the round runs in parts, one reviewer box each, one after
		// another. Each part is a round on fewer subjects, with its own receipt and bookkeeping; the
		// round's outcome waits for the last part. Before each part, every subject not reviewed yet
		// is marked started in this round, so a run that stops between parts resumes this round, and
		// the parts are split again from HEAD, which a writable reviewer may have moved.
		var roundConcurrent, settled []string // settled: accepted and cleared, or blocked
		promptTooLong := func(err error) (int, error) {
			// No remaining part can start. The pending review stays recorded, as when the changes
			// cannot be read.
			printReviewPromptTooLong(err, rereadCmd)
			return 1, ui.Reported(fmt.Errorf("build final-review round %d prompt: %w", signoffRound, err))
		}
		unreviewed := subjects
		plannedParts := 0 // the parts the last split left for what is unreviewed
		reruns := 0
		for part := 1; len(unreviewed) > 0; part++ {
			unreviewedIDs := taskIDsOf(unreviewed)
			roundHead, err := tasks.BeginPendingReviewRound(hosts, unreviewedIDs, signoffRound)
			if err != nil {
				return 1, fmt.Errorf("record final-review round %d: %w", signoffRound, err)
			}
			roundCohort, err := tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
			if err != nil {
				return 1, fmt.Errorf("capture final-review round %d subjects: %w", signoffRound, err)
			}
			roundRecords, err := pendingReviewRecordsForIDs(roundCohort, unreviewedIDs)
			if err != nil {
				return 1, err
			}
			// Hand the signoff the run's change context (per task, bound by the Coop-Task trailer) + health,
			// so a prompt like "e2e the affected features" resolves against a concrete list. Rebuilt for
			// each part because the range (loopStartHead..HEAD) grows as reopened work lands, and as a
			// writable reviewer commits between parts. Changes Coop cannot read stop the round; the
			// pending review stays recorded for the next run.
			cs, err := signoffChanges(repo, loopStartHead, roundHead, gateSources, roundRecords)
			if err != nil {
				ui.Failure("Could not read this run's changes",
					fmt.Sprintf("%v\nThe final review did not run; the completed tasks still need it.", err),
					[2]string{"Continue:", continueCmd})
				return 1, ui.Reported(fmt.Errorf("read final-review round %d changes: %w", signoffRound, err))
			}
			stage := reviewStage{repo: repo, queues: queues, prompt: lc.Signoff.Prompt, cs: cs, health: health, audits: audits}
			// Parts are numbered within this run, so they count on from those already reviewed. A round
			// an earlier run started numbers the parts of what that run left.
			place := func(index, count int) reviewPart {
				if part == 1 && count == 1 {
					return reviewPart{}
				}
				return reviewPart{index: part - 1 + index, count: part - 1 + count, total: len(subjects), resumed: resumedRound}
			}
			c.markLog("")
			parts, promptErr := stage.split(unreviewed, plannedParts, place)
			if rereadPrompt(promptErr, &lc.Signoff.Prompt, currentSignoff.Prompt, "final review", "signoff.prompt") {
				stage.prompt = lc.Signoff.Prompt
				parts, promptErr = stage.split(unreviewed, plannedParts, place)
			}
			if promptErr != nil {
				return promptTooLong(promptErr)
			}
			plannedParts = len(parts) - 1
			partSubjects, at := parts[0], place(1, len(parts))
			partIDs := taskIDsOf(partSubjects)
			printFinalReview(signoffRound, maxReviewRounds, activeRotations.signoff.Active().String(), len(partSubjects), at)
			// The signoff runs on signoff.agent's OWN target — a stronger, usually different-vendor model
			// reviews the work loop's output — and fails CLOSED: if it can't run after retries, stop loudly
			// rather than let "nothing reopened" read as an accepting signoff.
			signoff, promptErr := stage.build(partSubjects, at, startupProject)
			if promptErr != nil {
				return promptTooLong(promptErr)
			}
			partRecords, err := pendingReviewRecordsForIDs(tasks.PendingReviewCohort{Subjects: roundRecords}, partIDs)
			if err != nil {
				return 1, err
			}
			observe := func(run reviewRunResult, start time.Time, headBefore string) {
				c.recordStage(repo, runid, "signoff", run.outcome, run.target, start, run.exit, run.retries, len(run.reopened), headBefore, hosts, nil, nil, run.usage)
			}
			// The receipt is checked against this part's subjects alone: a reviewer reopens only its own.
			soRun, serr := c.runReviewVerdict(iterCtx, repo, img, activeRotations.signoff, forkName, signoff, reviewActivity(at.activity("signoff"), partIDs), reviewCmd, hosts, partIDs, roundHead, &reviewPlan, lc.Signoff.Writes, sink, peers, wake, observe)
			checkpointReviewRecords(partRecords, soRun)
			if err := keepPartReopens("final-review", partRecords, soRun, &roundReopened); err != nil {
				return 1, err
			}
			reopenedIDs := soRun.reopened
			if errors.Is(serr, errReviewInterrupted) {
				cf, err := tasks.QueueProgress(hosts)
				if err != nil {
					return 1, err
				}
				c.notePendingFinalReview(withoutReviewIDs(subjectIDs, settled))
				c.closeWith(func() { printInterrupted(cf, continueCmd, true) })
				return LoopInterruptedExitCode, nil
			}
			if errors.As(serr, new(box.UnreadableCoopignore)) {
				return 1, serr // drawn by the CLI, the folder names a box chose escaped
			}
			if !softStop.Load() && iterCtx.Err() == nil && rerunChangedReview(serr, lc.Signoff.Writes, &reruns) {
				roundConcurrent = append(roundConcurrent, soRun.concurrent...)
				part-- // the same part, on the project as it is now
				continue
			}
			if serr != nil {
				ui.Failure("Could not complete the final review", serr.Error(), [2]string{"Continue:", continueCmd})
				return 1, ui.Reported(serr)
			}
			health.noteReopen(reopenedIDs)
			reviewRan = true
			// The host moved exactly the tasks the receipt names (a missing or malformed receipt failed
			// runReviewVerdict above), so a verdict cannot be lost between the review and the queue.
			acceptedIDs := withoutReviewIDs(withoutReviewIDs(partIDs, reopenedIDs), soRun.blocked)
			acceptedRecords, selectErr := pendingReviewRecordsForIDs(tasks.PendingReviewCohort{Subjects: partRecords}, acceptedIDs)
			if selectErr != nil {
				return 1, selectErr
			}
			if verifyEnabled {
				if err := tasks.MarkExpectedPendingReviewsVerify(hosts, acceptedRecords); err != nil {
					return 1, fmt.Errorf("record final verification subjects: %w", err)
				}
			} else {
				if err := tasks.ClearPendingReviews(hosts, acceptedRecords); err != nil {
					return 1, fmt.Errorf("clear accepted final-review subjects: %w", err)
				}
				settled = append(settled, acceptedIDs...)
			}
			settled = append(settled, soRun.blocked...)
			pendingReview, err = tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
			if err != nil {
				return 1, fmt.Errorf("reload final-review subjects: %w", err)
			}
			// A stop that landed during a successful signoff is honored only after its host-applied
			// receipt and durable phase transition are complete, before the next part starts.
			if softStop.Load() || iterCtx.Err() != nil {
				cf, err := tasks.QueueProgress(hosts)
				if err != nil {
					return 1, err
				}
				c.notePendingFinalReview(withoutReviewIDs(subjectIDs, settled))
				c.closeWith(func() { printInterrupted(cf, continueCmd, false) })
				return LoopInterruptedExitCode, nil
			}
			audits.drop(append(slices.Clone(reopenedIDs), soRun.blocked...))
			// Advance the baseline past this part's accepted subjects WITHOUT rescanning done/. A
			// completion landing during or just after the review window stays outside the baseline and
			// enters the next round's subject diff.
			reviewBaseline = reviewBaselineAfterVerdict(reviewBaseline, partSubjects, append(slices.Clone(reopenedIDs), soRun.blocked...), soRun.concurrent)
			roundConcurrent = append(roundConcurrent, soRun.concurrent...)
			unreviewed = unreviewed[len(partSubjects):]
		}
		slices.Sort(roundReopened)
		requeued := requeueChangedReviews(reviewBaseline, pendingReview)
		// The round's outcome and its count: once, for every task any part of the round reopened.
		switch signoffRoundOutcome(signoffRound, maxReviewRounds, len(roundReopened) > 0) {
		case signoffContinue:
			printReopened("Final review", roundReopened, titlesOf(hosts, roundReopened))
			continue
		case signoffAccepted:
			doneNow, err := doneTaskDirs(hosts)
			if err != nil {
				return 1, err
			}
			if pending := taskIDsOf(newlyFinishedForReview(reviewBaseline, doneNow, pendingReview)); len(pending) > 0 {
				noteConcurrentCompletions(pending, requeued, roundConcurrent)
				signoffRound = nextRoundAfterPending(signoffRound, pending, requeued)
				goto reviewAgain
			}
		case signoffCapReached:
			// The work loop couldn't get these tasks to a state the signoff accepts within the cap —
			// park them for a human rather than spin or claim a false "done" (exit 3 via loopExitCode).
			if err := parkCappedReview(hosts, roundReopened, maxReviewRounds); err != nil {
				return 1, err
			}
			doneNow, err := doneTaskDirs(hosts)
			if err != nil {
				return 1, err
			}
			if pending := taskIDsOf(newlyFinishedForReview(reviewBaseline, doneNow, pendingReview)); len(pending) > 0 {
				noteConcurrentCompletions(pending, requeued, roundConcurrent)
				signoffRound = nextRoundAfterPending(signoffRound, pending, requeued)
				goto reviewAgain
			}
			reviewCapped = true
		}
		// signoffAccepted (nothing reopened or pending) or signoffCapReached (just blocked) → done.
		break
	}
	// Verify: an optional FINAL pass over the whole run's changes — its prompt (verify.prompt) says
	// what, typically "e2e-test the affected features". It runs after the signoff accepted the batch,
	// on its own model, with the run's change context injected; best-effort, and it may reopen a task
	// whose e2e it can't get to pass (surfaced in the closing digest + exit). Skipped on a custom
	// work.command or a requested stop. Ordinary process failures preserve completed work but make
	// the final verdict unverified and nonzero; completion ownership setup/audit failures stop here.
	if verifyEnabled && !reviewCapped && !softStop.Load() && iterCtx.Err() == nil {
		pendingVerify, pendingErr := tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
		if pendingErr != nil {
			return 1, fmt.Errorf("capture final-verification subjects: %w", pendingErr)
		}
		// Loading sent an accepted task whose commits changed back to signoff: review it first.
		if requeued := requeueChangedReviews(reviewBaseline, pendingVerify); requeued != nil {
			signoffRound = nextRoundAfterPending(signoffRound, requeued, requeued)
			goto reviewAgain
		}
		verifyIDs := pendingReviewIDs(pendingVerify, tasks.PendingReviewVerify)
		verifyRecords, selectErr := pendingReviewRecordsForIDs(pendingVerify, verifyIDs)
		if selectErr != nil {
			return 1, selectErr
		}
		// Read again before each part: a writable verifier may have committed, which moved the end
		// checkpointReviewRecords keeps in the records.
		verifyChanges := func() (loopChangeSet, error) {
			cs, err := finalVerificationChanges(repo, loopStartHead, gateSources, verifyRecords...)
			if err != nil {
				return cs, err
			}
			return withReviewCommits(repo, "HEAD", cs, verifyRecords)
		}
		cs, changeErr := verifyChanges()
		if changeErr != nil {
			verificationFailed = true
			ui.Alert("The final checks could not run",
				fmt.Sprintf("The run's changes could not be verified: %v\nThe affected work remains unverified.", changeErr))
		} else if cs.empty() {
			// Nothing changed: a check with nothing to check is omitted, not reported as skipped.
			if err := tasks.ClearPendingReviews(hosts, verifyRecords); err != nil {
				return 1, fmt.Errorf("clear no-op final-verification subjects: %w", err)
			}
			pendingReview, err = tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
			if err != nil {
				return 1, fmt.Errorf("reload no-op final-verification subjects: %w", err)
			}
			if requeued := requeueChangedReviews(reviewBaseline, pendingReview); requeued != nil {
				signoffRound = nextRoundAfterPending(signoffRound, requeued, requeued)
				goto reviewAgain
			}
		} else {
			// Verification runs in parts when its tasks do not fit one prompt, as a final-review round
			// does: before each part the change set is read again and what is still unverified is split
			// again. Each part is a verification on fewer tasks, with its own receipt and bookkeeping. A
			// failed part stops the stage and leaves it and the later parts pending, as a failed
			// verification leaves all of its tasks. What the parts that ran reopened counts as one round,
			// whether or not a part failed.
			var verr error
			var verifyReopened, verifyConcurrent, settled, requeued []string
			unverified := verifyIDs
			plannedParts := 0 // the parts the last split left for what is unverified
			reruns := 0
			for part := 1; part == 1 || len(unverified) > 0; part++ {
				if part > 1 || reruns > 0 {
					if cs, verr = verifyChanges(); verr != nil {
						verificationFailed = true
						ui.Alert("The final checks could not run",
							fmt.Sprintf("The run's changes could not be verified: %v\nThe affected work remains unverified.", verr))
						break
					}
				}
				stage := reviewStage{repo: repo, queues: queues, prompt: lc.Verify.Prompt, verify: true, cs: cs, health: health}
				place := func(index, count int) reviewPart {
					if part == 1 && count == 1 {
						return reviewPart{}
					}
					return reviewPart{index: part - 1 + index, count: part - 1 + count, total: len(verifyIDs)}
				}
				parts, promptErr := stage.split(unverified, plannedParts, place)
				// verify.prompt is required, so a blank one in loop.yaml cannot stand in for the stored one.
				if strings.TrimSpace(currentVerify.Prompt) != "" &&
					rereadPrompt(promptErr, &lc.Verify.Prompt, currentVerify.Prompt, "final verification", "verify.prompt") {
					stage.prompt = lc.Verify.Prompt
					parts, promptErr = stage.split(unverified, plannedParts, place)
				}
				var partIDs []string
				var at reviewPart
				var vPrompt string
				if promptErr == nil {
					plannedParts = len(parts) - 1
					partIDs, at = parts[0], place(1, len(parts))
					vPrompt, promptErr = stage.build(partIDs, at, startupProject)
				}
				if promptErr != nil {
					// No part can start: the work stays unverified.
					verificationFailed, verr = true, promptErr
					printVerifyPromptTooLong(promptErr, rereadCmd)
					break
				}
				c.markLog("")
				printVerification(activeRotations.verify.Active().String(), len(partIDs), at)
				if part == 1 && len(cs.subsystems) > 0 {
					ui.Note("Affected areas: %s", strings.Join(cs.subsystems, ", "))
				}
				verifyActivity := reviewActivity(at.activity("verify"), partIDs)
				if len(partIDs) == 0 {
					verifyActivity = "verify: unbound changes"
				}
				observe := func(run reviewRunResult, start time.Time, headBefore string) {
					c.recordStage(repo, runid, "verify", run.outcome, run.target, start, run.exit, run.retries, len(run.reopened), headBefore, hosts, nil, nil, run.usage)
				}
				var vRun reviewRunResult
				vRun, verr = c.runReviewVerdict(iterCtx, repo, img, activeRotations.verify, forkName, vPrompt, verifyActivity, reviewCmd, hosts, partIDs, "", &reviewPlan, lc.Verify.Writes, sink, peers, wake, observe)
				checkpointReviewRecords(verifyRecords, vRun)
				if err := keepPartReopens("verification", verifyRecords, vRun, &verifyReopened); err != nil {
					return 1, err
				}
				reopenedIDs := vRun.reopened
				verifyConcurrent = append(verifyConcurrent, vRun.concurrent...)
				health.noteReopen(reopenedIDs)
				if errors.Is(verr, errReviewInterrupted) {
					cf, err := tasks.QueueProgress(hosts)
					if err != nil {
						return 1, err
					}
					c.notePendingFinalReview(withoutReviewIDs(verifyIDs, settled))
					c.closeWith(func() { printInterrupted(cf, continueCmd, true) })
					return LoopInterruptedExitCode, nil
				}
				if !softStop.Load() && iterCtx.Err() == nil && rerunChangedReview(verr, lc.Verify.Writes, &reruns) {
					reviewBaseline = reviewBaselineAfterVerdict(reviewBaseline, nil, nil, vRun.concurrent)
					part-- // the same part, on the project as it is now
					continue
				}
				if stopsTheRun(verr) || errors.Is(verr, tasks.ErrCompletionWindowAudit) {
					return 1, verr
				}
				if verr != nil {
					verificationFailed = true
					if errors.Is(verr, errReviewVerdictMalformed) {
						ui.Alert("The final checks could not be read",
							fmt.Sprintf("The review result stayed malformed after one corrected attempt.\n%v\nThe affected work remains unverified.", verr))
					} else {
						ui.Alert("The final checks could not run",
							fmt.Sprintf("%v\nThe affected work remains unverified.", verr))
					}
					// A task the host reopened before the failure is reviewed again once reworked.
					audits.drop(reopenedIDs)
					reviewBaseline = reviewBaselineAfterVerdict(reviewBaseline, nil, reopenedIDs, vRun.concurrent)
					break
				}
				reviewRan = true
				accepted := withoutReviewIDs(withoutReviewIDs(partIDs, reopenedIDs), vRun.blocked)
				expected, selectErr := pendingReviewRecordsForIDs(tasks.PendingReviewCohort{Subjects: verifyRecords}, accepted)
				if selectErr != nil {
					return 1, selectErr
				}
				if err := tasks.ClearPendingReviews(hosts, expected); err != nil {
					return 1, fmt.Errorf("clear accepted final-verification subjects: %w", err)
				}
				settled = append(append(settled, accepted...), vRun.blocked...)
				pendingReview, err = tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
				if err != nil {
					return 1, fmt.Errorf("reload final-verification subjects: %w", err)
				}
				audits.drop(append(slices.Clone(reopenedIDs), vRun.blocked...))
				reviewBaseline = reviewBaselineAfterVerdict(reviewBaseline, nil, append(slices.Clone(reopenedIDs), vRun.blocked...), vRun.concurrent)
				unverified = unverified[len(partIDs):]
				if requeued = requeueChangedReviews(reviewBaseline, pendingReview); len(requeued) > 0 {
					break // the checks below return them to signoff before the later parts run
				}
			}
			// The round's outcome comes first, even after a failed part: what the earlier parts reopened
			// is worked in the next round, and a completion still waiting for its signoff joins that
			// round instead of starting the count again.
			if len(verifyReopened) > 0 {
				slices.Sort(verifyReopened)
				switch signoffRoundOutcome(signoffRound, maxReviewRounds, true) {
				case signoffContinue:
					printReopened("Verification", verifyReopened, titlesOf(hosts, verifyReopened))
					signoffRound++
					goto reviewAgain
				case signoffCapReached:
					if err := parkCappedReview(hosts, verifyReopened, maxReviewRounds); err != nil {
						return 1, err
					}
					reviewCapped = true
				case signoffAccepted:
					return 1, errors.New("internal review decision accepted a non-empty verification reopen")
				}
			}
			doneNow, err := doneTaskDirs(hosts)
			if err != nil {
				return 1, err
			}
			if pending := taskIDsOf(newlyFinishedForReview(reviewBaseline, doneNow, pendingReview)); len(pending) > 0 {
				noteConcurrentCompletions(pending, requeued, verifyConcurrent)
				signoffRound = nextRoundAfterPending(signoffRound, pending, requeued)
				goto reviewAgain
			}
			if verr == nil {
				// Reaching here means every part of this verification returned an accepted verdict,
				// reopened nothing and observed no completion that still needs its own signoff. Only that
				// complete pass can clear an earlier failed attempt from a prior review round.
				verificationFailed = false
			}
		}
	}
	// A resumed review that parked its last unsettled subjects at the round cap is settled too: those
	// tasks wait in 50_blocked/ with their debt and decision, and the unrelated queue goes on. A
	// review-only run stops here instead. It stays a resumed review to its end, which is what keeps
	// the work loop above to the tasks that review reopened.
	if resumingPendingReview && !spec.ReviewOnly && !reviewingReservedQueue && !deferredReviews && !verificationFailed && !softStop.Load() && iterCtx.Err() == nil {
		remaining, pendingErr := tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
		if pendingErr != nil {
			return 1, fmt.Errorf("validate resumed final review: %w", pendingErr)
		}
		if len(remaining.Subjects) == 0 && !hasOtherPendingReviews(remaining) {
			// The older cohort is fully receipt-accepted or parked. Restore this invocation's settings
			// before touching unrelated queue work, and give new completions their own run-anchored cohort.
			resumingPendingReview = false
			reviewCapped = false
			pendingReview = tasks.PendingReviewCohort{Parked: remaining.Parked}
			pendingReopened = nil
			lc.Signoff, lc.Verify = currentSignoff, currentVerify
			lc.Signoff.Agent = slices.Clone(currentSignoff.Agent)
			lc.Verify.Agent = slices.Clone(currentVerify.Agent)
			activeRotations = currentRotations
			betweenEnabled, verifyEnabled = currentBetweenEnabled, currentVerifyEnabled
			custom = slices.Clone(currentCustom)
			if currentMCPDisabled {
				c.cfg.MCPFile = ""
			} else {
				c.cfg.MCPFile = currentMCPFile
			}
			if err := runPreflight(); err != nil {
				return 1, err
			}
			c0, err = tasks.QueueProgress(hosts)
			if err != nil {
				return 1, err
			}
			settledBaseline = c0.Done + c0.Blocked
			completedThisRun = map[string]bool{}
			prevHead, headErr = forkspace.GitOutErr(repo, "rev-parse", "HEAD")
			if headErr != nil {
				return 1, fmt.Errorf("read HEAD after resumed final review: %w", headErr)
			}
			loopStartHead = prevHead
			reviewPlan, err = pendingReviewPlanForRun(repo, hosts, loopStartHead, cfgSnap.Digest(), continueCmd, lc, activeRotations.signoff, activeRotations.verify, currentMCPDisabled)
			if err != nil {
				return 1, fmt.Errorf("prepare final review after recovery: %w", err)
			}
			reviewBaseline, err = doneTaskDirs(hosts)
			if err != nil {
				return 1, err
			}
			signoffRound, maxReviewRounds = 1, 0
			if c0.Todo+c0.Doing > 0 {
				// Tasks that cannot start before their time give the queue nothing to continue with:
				// the work loop finds none of them and says when the next can start.
				early, earlyErr := readNotYetDue(hosts)
				if earlyErr != nil {
					return 1, earlyErr
				}
				if early.unfinished(c0) > 0 {
					if len(remaining.Parked) > 0 {
						ui.Note("The earlier final review is settled; blocked for your decision: %s. Continuing with the current queue.", ui.Count(len(remaining.Parked), "task"))
					} else {
						ui.Note("The earlier final review is settled. Continuing with the current queue.")
					}
				}
				goto reviewAgain
			}
		}
	}
	if softStop.Load() || iterCtx.Err() != nil {
		cf, err := tasks.QueueProgress(hosts)
		if err != nil {
			return 1, err
		}
		pending, _ := completedReviewSubjects(hosts, completedThisRun)
		c.notePendingFinalReview(pending)
		c.closeWith(func() { printStoppedBeforeFinalVerdict(cf) })
		return LoopInterruptedExitCode, nil
	}
	c.markLog("") // the run's closing notes and summary are no task's
	// End-of-run signing sweep: normally a no-op, because per-cycle signing already covered each
	// iteration and signing starts at the first unsigned commit, so the run's signed commits keep
	// their IDs (pushed ones are never rewritten). It catches any straggler — a commit from a
	// previously interrupted run, a preflight commit, or one a failed attempt left — so the whole
	// run's range is signed before you push. Best-effort.
	if forkspace.WantsSigning() {
		if signed, serr := c.host.signUnpushed(repo, loopStartHead); serr != nil {
			printSigningFailure(0, serr)
		} else if signed > 0 {
			ui.Note("Signed %s with your host key.", ui.Count(signed, "commit"))
		}
	}
	cf, err := tasks.QueueProgress(hosts)
	if err != nil {
		return 1, err
	}
	early, err := readNotYetDue(hosts)
	if err != nil {
		return 1, err
	}
	// A human-facing digest above the verdict banner: what shipped (per task + areas), what's blocked,
	// and any task the run flagged — so you see what to review/e2e at a glance.
	if len(custom) == 0 {
		peers := ReadPeerRecords(repo, runid)
		cost := costFromRecords(readStageRecords(repo, runid), peers)
		printRunSummary(completedLines, cost, health)
		printRunsOnHost(runsOnHost(repo, loopStartHead, forkspace.GitOut(repo, "rev-parse", "HEAD")))
		localRuns.report(repo)
		printRoleHealth(c.preset, peers)
		// Done folders accumulate until a human prunes them (agents never delete) — and a big
		// 99_done/ taxes every future run: each iteration's box lists it, and it's the haystack a
		// crash-resume scan walks. Past a threshold, say so once, at close.
		if nudge := pruneNudge(cf.Done); nudge != "" {
			fmt.Fprintln(os.Stderr, nudge)
		}
	}
	if spec.ReviewOnly || reviewingReservedQueue || deferredReviews || (resumingPendingReview && hasOtherPendingReviews(pendingReview)) {
		owed, err := tasks.LoadPendingReviewCohort(repo, hosts, reviewPlan)
		if err != nil {
			return 1, fmt.Errorf("read what the final review still covers: %w", err)
		}
		noteDeferredFinalReviews(owed)
		cleanupServices()
		// Every task this run completed was a review subject or its rework: it took no other work.
		own := func(id string) bool { return completedThisRun[id] || health.wasReopened(id) }
		code, err := c.closeReviewOnly(hosts, scopes, owed, own, verificationFailed, reviewRan, continueCmd)
		if leftWaiting != "" && err == nil {
			ui.Note("  %s", leftWaiting)
			code = 1
		}
		return code, err
	}
	actionable, blocked, err := queueTaskLines(hosts, scopes, early, c.forkOwner != "")
	if err != nil {
		return 1, err
	}
	for i := range actionable {
		actionable[i].reopened = health.wasReopened(actionable[i].id) || slices.Contains(earlierReopened, actionable[i].id)
	}
	cleanupServices()
	c.closeWith(func() {
		if verificationFailed && early.unfinished(cf)+cf.Blocked == 0 {
			printFailedVerificationVerdict(cf, early)
			return
		}
		printFinalVerdict(cf, actionable, blocked, early, continueCmd, reviewRan)
	})
	return loopExitCodeAfterVerification(cf, early, verificationFailed), nil
}

func cleanCredentialRetryCanReuseServices(repo, beforeHead, afterHead, outcome string) bool {
	if (outcome != "authentication" && outcome != "rate_limit") || beforeHead == "" || beforeHead != afterHead {
		return false
	}
	changed, err := forkspace.HasChanges(repo, "--untracked-files=all")
	return err == nil && !changed
}

func loopServiceFingerprint(workspace, policyRepo string) string {
	if policyRepo == "" {
		policyRepo = workspace
	}
	p, err := project.Load(policyRepo)
	if err != nil {
		return ""
	}
	file := box.ComposeFileAt(workspace, p.ComposeRel())
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	approved := byte(0)
	if _, ok := box.ApprovedServiceSecrets(workspace, file, data); ok {
		approved = 1
	}
	sum := sha256.Sum256(append(data, approved))
	return hex.EncodeToString(sum[:])
}

// proposalOutboxPath is the fork proposal outbox as an absolute path, or "" for a plain loop.
func (c *Control) proposalOutboxPath(repo string) string {
	if c.proposalOutbox == "" {
		return ""
	}
	return filepath.Join(repo, c.proposalOutbox)
}

// markLog marks where the next part of the run's output begins in its log (RunSpec.MarkLog): task's
// attempt, or something else when task is "".
func (c *Control) markLog(task string) {
	if c.logMarks != nil {
		c.logMarks(task)
	}
}

// closeWith prints the run's final banner, flushing the networking summary first
// so the banner stays the LAST line however the run ended — drained, capped,
// or interrupted. Every exit that has a banner goes through here.
func (c *Control) closeWith(report func()) {
	c.markLog("")
	c.net.summary()
	report()
}

// closeReviewOnly ends a review-only run with its verdict and exit status. The verdict covers the
// review's tasks alone: the ones the run reviewed or reworked, which own names, and the ones a
// record in owed still names, parked ones included. An untouched todo task is not counted against
// it, where the loop's own verdict would call that task left to finish and exit 1.
func (c *Control) closeReviewOnly(hosts []string, scopes map[string]string, owed tasks.PendingReviewCohort, own func(id string) bool, verificationFailed, reviewed bool, continueCmd string) (int, error) {
	actionable, blocked, err := queueTaskLines(hosts, scopes, notYetDue{}, c.forkOwner != "")
	if err != nil {
		return 1, err
	}
	// Deferred cohorts retain authority, but this verdict says nothing about their work.
	recorded := (tasks.PendingReviewCohort{Subjects: owed.Subjects, Parked: owed.Parked}).IDs()
	if owed.Plan.CohortID != "" {
		recorded = withoutReviewIDs(recorded, otherReviewIDs(owed))
	}
	outside := func(t taskLine) bool { return !slices.Contains(recorded, t.id) && (own == nil || !own(t.id)) }
	unfinished, parked := slices.DeleteFunc(actionable, outside), slices.DeleteFunc(blocked, outside)
	for i := range unfinished {
		unfinished[i].reopened = true // a review sent it back; the report may say so
	}
	code := 0
	c.closeWith(func() {
		code = printReviewOnlyVerdict(unfinished, parked, len(owed.Subjects), verificationFailed, reviewed, continueCmd)
	})
	return code, nil
}

// rememberPreflightLimit carries a failed custom pre-flight's provider limit into the work
// rotation. A successful pre-flight may legitimately discuss limits, and output exhaustion is
// resumable rather than a provider limit, so neither changes target selection.
func rememberPreflightLimit(r *ladder.Rotation, classification iterationClassification, now time.Time) (wait time.Duration, until time.Time, limited bool) {
	if classification.outcome == "success" {
		return 0, time.Time{}, false
	}
	hint := classification.limit
	if !hint.Limited || hint.OutputLimited {
		return 0, time.Time{}, false
	}
	wait, until = r.OnLimit(hint.ResetAt, 1, now)
	return wait, until, true
}

// doneNudgeThreshold is how many done task folders accumulate before the loop's close suggests
// pruning. Agents never delete tasks, so without a nudge the pile only grows.
const doneNudgeThreshold = 10

// pruneNudge is the one-line prune suggestion once done/ has accumulated past the threshold; ""
// below it. The command is named, never run — pruning destroys state, so it stays the human's call.
func pruneNudge(done int) string {
	if done < doneNudgeThreshold {
		return ""
	}
	return fmt.Sprintf("  %s are archived. To delete them: coop tasks rm --all-done",
		ui.Count(done, "completed task folder"))
}

// advanceStall updates the loop's stall bookkeeping after a clean iteration and reports whether to
// stop. Progress is a task SETTLING (done or blocked) OR a new commit — a genuinely stuck loop keeps
// continuing an in_progress task it can't finish AND commits nothing, so after maxStalls such
// iterations it returns a stop error rather than looping forever. It returns the updated
// (prevHead, settledBaseline, stalls); a new commit resets the stall count and rebaselines.
// An unreadable HEAD stops the loop instead of counting as "no new commit": a git failure would
// otherwise masquerade as a stalled iteration, spending the stall budget on a broken repo — and the
// next iteration would work a task it can't bind a commit range to anyway.
func (c *Control) advanceStall(repo string, hosts []string, prevHead string, settledBaseline, stalls int, active string) (string, int, int, error) {
	after, err := tasks.QueueProgress(hosts)
	if err != nil {
		return prevHead, settledBaseline, stalls, &progressReadError{what: "the task queue", err: err}
	}
	settled := after.Done + after.Blocked
	head, err := forkspace.GitOutErr(repo, "rev-parse", "HEAD")
	if err != nil {
		return prevHead, settledBaseline, stalls, &progressReadError{what: "HEAD of " + repo, err: err}
	}
	if head != prevHead {
		return head, settled, 0, nil
	}
	newBase, newStalls, stop := progressStall(settled, settledBaseline, stalls)
	if stop {
		return prevHead, settledBaseline, stalls, fmt.Errorf("no task finished, blocked, or committed in %d iterations — stopping (stuck on %q?)", maxStalls, active)
	}
	return prevHead, newBase, newStalls, nil
}

// progressReadError is advanceStall failing to read what it measures progress by. That is not a
// stall, so the loop says what it could not read instead of "no task finished".
type progressReadError struct {
	what string // "the task queue", or "HEAD of <repo>"
	err  error
}

func (e *progressReadError) Error() string {
	return fmt.Sprintf("read %s after the iteration: %v — the loop cannot tell progress from a stall without it; fix it, then re-run `coop loop` (in-progress work is resumed, nothing is lost)", e.what, e.err)
}

func (e *progressReadError) Unwrap() error { return e.err }

// stallNotice is the failure block for advanceStall's stop: a progress check that could not read the
// queue or HEAD says so; only a real stall says no task moved.
func stallNotice(stop error, active string) (headline, cause string) {
	if unread := (*progressReadError)(nil); errors.As(stop, &unread) {
		return "The loop could not check its progress",
			fmt.Sprintf("co:op could not read %s after the attempt: %s.\nFix that, then run coop loop again; in-progress work resumes.", ui.SafeInline(unread.what), ui.SafeInline(firstLine(unread.err.Error())))
	}
	return "The loop stopped making progress",
		fmt.Sprintf("No task finished, became blocked or produced a commit in %s.\nCurrent task: %s.", ui.Count(maxStalls, "attempt"), active)
}

// builtinPreflight is the host-side pre-loop tidy: no box, no model, no tokens. It returns blocked
// tasks whose decision.md now carries a Resolution to todo, and releases claims whose owning
// process is gone — both make work actionable again, so both run before the loop decides whether
// there is anything to do.
type preflightResult struct {
	unblocked []string
	// fileOnly is the unblocked tasks with an answer only decision.md holds: nobody gave it
	// through coop tasks unblock, so a person or a box wrote it into the file.
	fileOnly map[string]bool
	// unreadable is the unblocked tasks whose host record of answers could not be used.
	unreadable map[string]bool
	released   []string
}

func builtinPreflight(repo string, hosts []string) (preflightResult, error) {
	var result preflightResult
	ids, err := tasks.UnblockResolved(hosts)
	if err != nil {
		return result, err
	}
	result.unblocked = ids
	for _, id := range ids {
		fileOnly, unreadable, err := tasks.AnswersOnlyInFile(hosts, id)
		if err != nil {
			return result, err
		}
		if unreadable {
			if result.unreadable == nil {
				result.unreadable = map[string]bool{}
			}
			result.unreadable[id] = true
		}
		if fileOnly {
			if result.fileOnly == nil {
				result.fileOnly = map[string]bool{}
			}
			result.fileOnly[id] = true
		}
	}
	released, err := tasks.ReleaseGoneOwners(context.Background(), repo, hosts)
	if err != nil {
		return result, err
	}
	result.released = released
	return result, nil
}

func printPreflight(hosts []string, result preflightResult) {
	ui.Section("Running pre-flight checks")
	ui.Note("  Resolving answered blockers")
	for _, id := range result.unblocked {
		ui.Note("  %s Unblocked “%s” - resolution filled in", ui.Green("✓"), cleanDiagnosticLine(taskTitle(hosts, id)))
		if result.unreadable[id] {
			ui.Note("    Answer record unreadable; answers read from decision.md")
		}
		if result.fileOnly[id] {
			ui.Note("    Answer read from decision.md; not given through coop tasks unblock")
		}
	}
	for _, id := range result.released {
		ui.Note("  %s Released “%s” - the claiming process is gone", ui.Green("✓"), cleanDiagnosticLine(taskTitle(hosts, id)))
	}
}

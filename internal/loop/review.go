package loop

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/loopcfg"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// reviewLadder parses a review stage's raw .agent/loop.yaml agent: rungs into targets, PRESERVING
// provider, model, effort, and account (and every fallback rung). A preset rung runs that preset's
// lead targets, in order, as work.agent does; the preset is read from repo, then the global presets
// folder, and a word that names no agent and no preset stops the run. Without the provider, a
// claude-led run's `codex:…` signoff would resolve to `claude --model <a-codex-model>`, an invalid
// combination, and the cross-vendor reviewer the config promises would never run.
func (c *Control) reviewLadder(repo string, rungs []string) ([]agents.Target, error) {
	rs, err := loopcfg.Rungs(rungs)
	if err != nil {
		return nil, err
	}
	var targets []agents.Target
	for _, r := range rs {
		if r.Target != nil {
			targets = append(targets, *r.Target)
			continue
		}
		globalDir := ""
		if c.cfg != nil {
			globalDir = c.cfg.GlobalPresetsDir()
		}
		p, err := preset.Load(repo, globalDir, r.Preset)
		if errors.Is(err, preset.ErrNotFound) {
			return nil, fmt.Errorf("%q is neither an agent (%s) nor a preset listed by coop presets", r.Preset, ui.List(agents.Names(), "or"))
		}
		if err != nil {
			return nil, fmt.Errorf("preset %q: %w", r.Preset, err)
		}
		targets = append(targets, p.LeadTargets...)
	}
	return targets, nil
}

// Check the exact resolved rungs both at preflight and at rotation construction.
// A project can select a global preset even when the person did not name it.
func (c *Control) approvedReviewLadder(repo, stage string, rungs []string) ([]agents.Target, error) {
	targets, err := c.reviewLadder(repo, rungs)
	if err != nil {
		return nil, err
	}
	return box.ApprovedProjectLadder(c.cfg, repo, "loop "+stage, targets)
}

// CheckReviewLadders is checkReviewLadders for `coop loop`, which asks before it prepares an image.
func CheckReviewLadders(cfg *config.Config, repo string, lc *loopcfg.Config) error {
	return (&Control{cfg: cfg}).checkReviewLadders(repo, lc)
}

// checkReviewLadders reads every review stage's agent: ladder at loop start, before any box, so a
// mistyped agent or preset stops the run with its step named even when there is no work to do.
func (c *Control) checkReviewLadders(repo string, lc *loopcfg.Config) error {
	for _, stage := range []struct {
		name  string
		rungs []string
	}{{"signoff", lc.Signoff.Agent}, {"between", lc.Between.Agent}, {"verify", lc.Verify.Agent}} {
		if _, err := c.approvedReviewLadder(repo, stage.name, stage.rungs); err != nil {
			return fmt.Errorf("%s: %s.agent: %w", loopcfg.File, stage.name, err)
		}
	}
	return nil
}

// reviewRotation builds a review stage's own rotation from its ladder, so the stage runs on the
// configured provider/model/effort/account and rotates its OWN fallback rungs on a rate limit —
// exactly like the work loop. An empty ladder falls back to def: between → signoff → the work
// rotation, so an unconfigured stage still reviews on the work target.
func (c *Control) reviewRotation(repo, stage string, rungs []string, workAgent string, def *ladder.Rotation, restored bool) (*ladder.Rotation, error) {
	var targets []agents.Target
	var err error
	if restored {
		// The host saved the concrete members of a rotation, including Auto
		// and accounts named on the command line. None is a new project pin.
		targets, err = c.reviewLadder(repo, rungs)
	} else {
		targets, err = c.approvedReviewLadder(repo, stage, rungs)
	}
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return def, nil
	}
	return c.host.buildRotation(workAgent, targets)
}

// Inherited stages share cooldown and advancement state; keep their rotation
// pointers together when a resumed cohort hands off to the current settings.
type reviewRotations struct {
	signoff, between, verify *ladder.Rotation
}

type restoredReviewers struct {
	signoff, verify bool
}

func (c *Control) resolveReviewRotations(repo string, lc *loopcfg.Config, workAgent string, work *ladder.Rotation, restored restoredReviewers) (reviewRotations, error) {
	signoff, err := c.reviewRotation(repo, "signoff", lc.Signoff.Agent, workAgent, work, restored.signoff)
	if err != nil {
		return reviewRotations{}, fmt.Errorf("signoff agent: %w", err)
	}
	between, err := c.reviewRotation(repo, "between", lc.Between.Agent, workAgent, signoff, false)
	if err != nil {
		return reviewRotations{}, fmt.Errorf("between agent: %w", err)
	}
	verify, err := c.reviewRotation(repo, "verify", lc.Verify.Agent, workAgent, signoff, restored.verify)
	if err != nil {
		return reviewRotations{}, fmt.Errorf("verify agent: %w", err)
	}
	return reviewRotations{signoff: signoff, between: between, verify: verify}, nil
}

type reviewCmdBuilder func(agent, prompt, sessionID string, resume bool) (cmd []string, streaming, agentCommand bool)

var (
	errReviewInterrupted      = errors.New("review interrupted")
	errReviewVerdict          = errors.New("review verdict invalid")
	errReviewVerdictMalformed = errors.New("review verdict malformed")
)

// completionWindowMode starts at one so the zero value names no mode: an iteration never given one
// stops at setup instead of running under another mode's rules.
type completionWindowMode uint8

const (
	completionWindowReview completionWindowMode = iota + 1
	completionWindowWork
)

type reviewRunResult struct {
	output    string
	usage     *iterResult
	outcome   string
	exit      int
	retries   int
	target    agents.Target
	reopened  []string
	blocked   []string
	sessionID string
	// concurrent holds non-subject tasks a parallel host controller completed while a review
	// window was open. They must enter later signoff bookkeeping rather than be absorbed.
	concurrent []string
	// commits are the ones a repository-writable review added, oldest first.
	commits []string
	// reviewEnd is set only after the host checkpoints a writable review that moved HEAD.
	reviewEnd  string
	forkUpdate *tasks.ForkReviewUpdate
}

func interruptedReviewResult(last reviewRunResult, retries int) reviewRunResult {
	last.outcome = "interrupted"
	last.exit = LoopInterruptedExitCode
	last.retries = retries
	return last
}

func iterationAuthenticationError(target agents.Target) error {
	provider := cleanDiagnosticLine(agents.DisplayTarget(target.Provider))
	if account := target.Account(); account != "" {
		message := fmt.Sprintf("%s authentication failed for account %q — run `%s`",
			provider, account, loginCommand(target))
		return errors.New(wrappedLoopText(message, 6))
	}
	return errors.New(wrappedLoopText(fmt.Sprintf("%s authentication failed — run `%s`",
		provider, loginCommand(target)), 6))
}

// loginCommand renders the `coop login` invocation that restores one target's credential.
func loginCommand(t agents.Target) string {
	target := t.Provider
	if account := t.Account(); account != "" {
		target += "@" + account
	}
	return agents.LoginCommand(target)
}

// rotationAuthenticationError reports a run that has no usable credential left. Once a rotation has
// burned through several accounts, naming only the last one tried would send the human to restore
// one login and hit the same wall on the next rung — so list every account that failed.
func rotationAuthenticationError(r *ladder.Rotation, target agents.Target) error {
	failed := r.AuthFailedTargets()
	if len(failed) < 2 {
		return iterationAuthenticationError(target)
	}
	names := make([]string, 0, len(failed))
	for _, t := range failed {
		names = append(names, cleanDiagnosticLine(agents.DisplayTarget(t.String())))
	}
	message := fmt.Sprintf("authentication failed for every target (%s) — restore one with `%s`",
		strings.Join(names, ", "), loginCommand(failed[0]))
	return errors.New(wrappedLoopText(message, 6))
}

func reviewRepoReadOnly(writes loopcfg.ReviewWrites) bool { return !writes.RepositoryWritable() }

func reviewReadOnlyPaths(mode completionWindowMode, repoReadOnly bool, hosts []string) []string {
	if mode != completionWindowReview || repoReadOnly {
		return nil
	}
	return hosts
}

// runReview runs one review stage (signoff or between) on its OWN rotation — the configured
// provider, model, effort, and account — and fails CLOSED. A rate limit rotates the stage's ladder
// (or waits) and retries; a launch error or a nonzero, non-limit exit is retried within a small
// budget, and if the stage still can't run it returns an error so the caller can't mistake "nothing
// reopened" for "reviewed and accepted". A user interrupt is returned distinctly from a review
// failure. The result preserves the terminal attempt and retry count so every caller records the
// same truthful stage telemetry before deciding whether to continue.
// subjects are the exact task ids under review: their completion evidence stays strict inside the
// stage's completion window, while a non-subject task a parallel host session completes during the
// window is reported as concurrent activity instead of killing the run.
// Local counters keep review trouble out of the work loop's stop accounting.
func (c *Control) runReview(ctx context.Context, repo, img string, rev *ladder.Rotation, forkName, prompt, activity string, reviewCmd reviewCmdBuilder, hosts, subjects []string, pendingReview *tasks.PendingReviewPlan, writes loopcfg.ReviewWrites, sink io.Writer, peers []agents.Target, wake <-chan struct{}, observeHandoff reviewAttemptObserver, private *forkReviewAttempt) (reviewRunResult, error) {
	var fails, waits, outputRetries, totalRetries, handoffs, timeouts int
	var concurrent []string
	last := reviewRunResult{target: rev.Active()}
	for {
		if reviewStopRequested(ctx, wake) {
			return interruptedReviewResult(last, totalRetries), errReviewInterrupted
		}
		agent := c.applyTarget(rev)
		target := rev.Active()
		sessionID := newReviewSessionID()
		cmd, streaming, agentCommand := reviewCmd(agent, prompt, sessionID, false) // build after rotation so argv matches this provider
		if len(cmd) == 0 {
			return last, fmt.Errorf("%s cannot start an exact review session", agents.DisplayTarget(target.String()))
		}
		c.net.setStage(fmt.Sprintf("Review attempt %d", totalRetries+1))
		start, headBefore := time.Now(), forkspace.GitOut(repo, "rev-parse", "HEAD")
		repoReadOnly := reviewRepoReadOnly(writes)
		recovery := iterationRecovery{review: private, reuseServices: totalRetries > 0 && repoReadOnly}
		code, out, usage, classification, windows, runErr := c.runIterationWithMode(ctx, repo, img, agent, forkName, cmd, streaming, agentCommand, hosts, completionWindowReview, subjects, pendingReview, repoReadOnly, sink, peers, activity, "", nil, recovery)
		if usage != nil && usage.SessionID != "" {
			sessionID = usage.SessionID
		} else if adapter, ok := agents.Get(agent); !ok || !adapter.PresetSessionID() {
			sessionID = ""
		}
		last = reviewRunResult{output: out, usage: usage, outcome: classification.outcome, exit: code, retries: totalRetries, target: target, concurrent: concurrent, sessionID: sessionID}
		if stopsTheRun(runErr) {
			return last, errors.Join(runErr, windows.Close()) // nothing ran in the box to audit
		}
		if repoReadOnly {
			windows.QueueSealed()
		}
		observed, completionErr := windows.FinishReview()
		noteMovedOutside(windows.MovedOutside())
		if len(observed) > 0 {
			ui.Note("Another session completed %s during this review. Reviewing it before finishing.", ui.Count(len(observed), "task"))
			concurrent = slices.Compact(slices.Sorted(slices.Values(append(concurrent, observed...))))
			last.concurrent = concurrent
		}
		if completionErr != nil {
			return last, fmt.Errorf("%w: task completion changed during the review stage: %v", tasks.ErrCompletionWindowAudit, completionErr)
		}
		if ctx != nil && ctx.Err() != nil {
			return interruptedReviewResult(last, totalRetries), errReviewInterrupted
		}
		// The entrypoint only reports a handoff after the provider ended while work it started was
		// still live. Its review receipt is therefore not an observed verdict: discard it and rerun
		// the review with a fresh provider that can inspect the settled result.
		if isBackgroundHandoff(classification.outcome) {
			handoffs++
			if handoffs >= maxBackgroundHandoffs {
				return last, fmt.Errorf("review provider ended with live background work %d times during recovery — stopped; rerun the review after its gate, consult, and delegate work finish in the foreground", handoffs)
			}
			if observeHandoff != nil {
				observeHandoff(last, start, headBefore)
			}
			totalRetries++
			ui.Alert("The reviewer exited while its background work was still running",
				fmt.Sprintf("Its result was discarded.\nBackground handoffs · %d of %d. Starting a fresh attempt.", handoffs, maxBackgroundHandoffs))
			continue
		}
		// A timed-out review attempt was killed for proven silence, so any receipt it printed
		// is not an observed verdict: discard it, rotate without cooling, and retry under the
		// dedicated timeout cap. Three timeout outcomes during one recovery episode stop the
		// stage even when live-background handoffs occur between them — a review that can't run
		// is never an accept.
		if isProviderTimeout(classification.outcome) {
			last.output = ""
			timeouts++
			if timeouts >= maxProviderTimeouts {
				return last, fmt.Errorf("review provider attempt timed out %d times during recovery (%s)%s — stopping (a review that can't run is never an accept)", timeouts, classification.outcome, classification.timeoutDetail())
			}
			if observeHandoff != nil {
				observeHandoff(last, start, headBefore)
			}
			totalRetries++
			rev.AdvanceOnTimeout(time.Now())
			ui.Alert("Stopped an unresponsive review attempt",
				fmt.Sprintf("%s.\nProvider timeouts · %d of %d. Its partial result was discarded. Starting a fresh attempt.", capitalize(silenceDetail(classification)), timeouts, maxProviderTimeouts))
			continue
		}
		handoffs, timeouts = 0, 0
		if receipt, err := reviewReopenReceipt(out); err == nil && len(receipt.reopened) > 0 && classification.outcome != "success" {
			verdictErr := fmt.Errorf("failed review stage declared reopen for %s; verdict was not applied", strings.Join(receipt.reopened, ", "))
			if classification.outcome == "authentication" {
				return last, fmt.Errorf("%w; %v", iterationAuthenticationError(target), verdictErr)
			}
			return last, verdictErr
		}
		switch action, wait, resetAt := decideIteration(classification, time.Now(), &fails, &waits, &outputRetries); action {
		case actContinue:
			return last, nil
		case actWait:
			totalRetries++
			if rev.Rotates() {
				c.rotateOnLimit(rev, resetAt, &waits, wake)
			} else {
				sleepForLimit(wait, resetAt, wake)
			}
		case actRetryNow:
			totalRetries++
			ui.Note("The model reached its response limit.")
			if wait > 0 {
				ui.Note("  Continuing in %s.", humanWait(wait))
			} else {
				ui.Note("  Continuing now.")
			}
			if !ladder.SleepOrWake(wait, wake) {
				return interruptedReviewResult(last, totalRetries), errReviewInterrupted
			}
		case actRetry:
			totalRetries++
			ui.Alert("Review attempt failed",
				wrappedLoopText(attemptCause(attemptSubject(agent, nil), code, runErr), 6)+"\n"+
					fmt.Sprintf("Retrying in 10 seconds · attempt %d of %d.", fails+1, maxLoopFailures))
			if !ladder.SleepOrWake(10*time.Second, wake) {
				return interruptedReviewResult(last, totalRetries), errReviewInterrupted
			}
		case actStop:
			stop := fmt.Errorf("review stage failed %d times — stopping (a review that can't run is never an accept)\nLast attempt: %s",
				fails, attemptCause(attemptSubject(agent, nil), code, runErr))
			if errors.As(runErr, new(*box.ServicesNotStarted)) {
				return last, &reviewNotStarted{stop: stop, cause: runErr}
			}
			return last, stop
		case actAuthStop:
			// Same rotation as the work stage: without it a between-task audit would hard-stop the
			// run on the very credential the work stage just routed around.
			if rev.Rotates() && rev.OnAuthFailure() {
				totalRetries++
				ui.Alert(authHeadline(target),
					wrappedLoopText(fmt.Sprintf("Continuing the review with %s.", cleanDiagnosticLine(agents.DisplayTarget(rev.Active().String()))), 6),
					[2]string{"Sign in again:", loginCommand(target)})
				break
			}
			return last, rotationAuthenticationError(rev, target)
		case actOutputStop:
			return last, fmt.Errorf("review stage reached the model output limit %d times — stopping", outputRetries)
		case actLimitStop:
			return last, fmt.Errorf("review stage was still rate limited after %d waits — stopping (a review that can't run is never an accept)", maxLimitWaits)
		}
	}
}

// noteMovedOutside names the tasks a review's audit returned to in progress because a process
// outside the loop moved them to done while the review ran. A review box cannot change the task
// queue, so the move does not fail the review; the person who made it closes the task properly.
func noteMovedOutside(ids []string) {
	if len(ids) == 0 {
		return
	}
	headline, cause := "A task was moved to done outside this loop", ids[0]+" was moved to done by a process outside this loop while the review ran, not with `coop tasks done`.\nIt is back in progress with its notes kept."
	if len(ids) > 1 {
		headline = fmt.Sprintf("%s were moved to done outside this loop", ui.Count(len(ids), "task"))
		cause = strings.Join(ids, ", ") + " were moved to done by a process outside this loop while the review ran, not with `coop tasks done`.\nThey are back in progress with their notes kept."
	}
	rows := make([][2]string, len(ids))
	for i, id := range ids {
		rows[i][1] = "coop tasks done " + id
	}
	rows[0][0] = "Close when finished:"
	ui.Alert(headline, cause, rows...)
}

// reviewNotStarted is a review stage that ran out of attempts while its box's services would not
// start, so nothing was reviewed. It is a stop, never an accept, and never a failed verdict.
type reviewNotStarted struct{ stop, cause error }

func (e *reviewNotStarted) Error() string { return e.stop.Error() }
func (e *reviewNotStarted) Unwrap() error { return e.cause }

// candidateReviewFailure is the headline for a candidate review that ended without a pass. One whose
// box never started did not review anything, so it must not read as a review that found issues.
func candidateReviewFailure(err error) string {
	if errors.As(err, new(*reviewNotStarted)) {
		return "Candidate review could not start"
	}
	return "Candidate review did not pass"
}

func newReviewSessionID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
}

func reviewVerdictCorrection(verdictErr error, output string, subjects []string) string {
	return "FORMAT CORRECTION ONLY. Your review is complete; keep its findings. Do not inspect files, invoke tools or services, rerun tests, or repeat analysis. Return only a corrected terminal envelope.\n" +
		"Validation error: " + truncate(cleanDiagnosticLine(verdictErr.Error()), 600) + "\n" +
		"Rejected terminal output:\n" + reviewEnvelopeTail(output) + "\n\n" + auditEvidencePrompt(subjects)
}

func reviewEnvelopeTail(output string) string {
	const maxLines, maxRunes = 16, 512
	lines := strings.Split(withoutRejectedEnvelope(output), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	for i := range lines {
		lines[i] = truncate(cleanDiagnosticLine(lines[i]), maxRunes)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

type reviewAttemptObserver func(reviewRunResult, time.Time, string)

type reviewSubjectSnapshot struct {
	root        string
	dir         string
	id          string
	fingerprint tasks.CompletionFingerprint
}

type reviewSourceSnapshot struct {
	head, branch, trackedState string
}

func snapshotReviewSource(repo string) (reviewSourceSnapshot, error) {
	head, branch, state, err := forkspace.ObserveReviewSource(context.Background(), repo)
	if err != nil {
		return reviewSourceSnapshot{}, fmt.Errorf("could not inspect review source: %w", err)
	}
	return reviewSourceSnapshot{head: head, branch: branch, trackedState: state}, nil
}

func validateReviewSource(repo string, snapshot reviewSourceSnapshot) error {
	_, err := validateReviewSourceAfterConcurrent(repo, snapshot, nil, "", loopcfg.ReviewWritesTasks)
	return err
}

var errReviewSourceChanged = errors.New("review source changed after the reviewer returned")

// maxReviewReruns bounds how often one stage reviews again because the project changed under it.
const maxReviewReruns = 2

// rerunChangedReview reports whether a review that failed with err should run again: a review that
// can only report ended, but someone committed, saved or staged a tracked file while it read the
// project. No verdict was applied, so a new review of the project as it is now is the same one a
// person gets by continuing the loop.
func rerunChangedReview(err error, writes loopcfg.ReviewWrites, reruns *int) bool {
	if !errors.Is(err, errReviewSourceChanged) || !reviewRepoReadOnly(writes) || *reruns >= maxReviewReruns {
		return false
	}
	*reruns++
	ui.Alert("The project changed during the review",
		fmt.Sprintf("A commit or a changed tracked file arrived while the reviewer worked, so its result was not used.\nReviewing again, rerun %d of %d.", *reruns, maxReviewReruns))
	return true
}

// validateReviewSourceAfterConcurrent checks the checkout a review left against its snapshot.
// Uncommitted tracked changes are never accepted. A completion observed by the host-owned review
// window may advance HEAD: the loop enrolls that task into the next review round. Only a
// repository-writable review may move HEAD otherwise, by adding commits that pass
// tasks.ReviewCommits; it returns those commits, the review's own. runBase is the run's recorded base.
func validateReviewSourceAfterConcurrent(repo string, snapshot reviewSourceSnapshot, concurrent []string, runBase string, writes loopcfg.ReviewWrites) ([]string, error) {
	current, err := snapshotReviewSource(repo)
	if err != nil {
		return nil, err
	}
	switch {
	case current.branch != snapshot.branch || current.trackedState != snapshot.trackedState:
		return nil, errReviewSourceChanged
	case current.head == snapshot.head:
		return nil, nil
	case !writes.RepositoryWritable():
		if len(concurrent) > 0 {
			return nil, nil
		}
		return nil, errReviewSourceChanged
	}
	commits, err := tasks.ReviewCommits(repo, runBase, snapshot.head, current.head, concurrent)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errReviewSourceChanged, err)
	}
	return commits, nil
}

func snapshotReviewSubjects(hosts, subjects []string) ([]reviewSubjectSnapshot, error) {
	snapshots := make([]reviewSubjectSnapshot, 0, len(subjects))
	for _, id := range subjects {
		subject, err := reviewSubject(hosts, id)
		if err != nil {
			return nil, err
		}
		fingerprint, err := tasks.CompletionFingerprintFor(subject.Root, subject.Item)
		if err != nil {
			return nil, fmt.Errorf("review subject %s fingerprint: %w", id, err)
		}
		snapshots = append(snapshots, reviewSubjectSnapshot{
			root: subject.Root, dir: subject.Item.Dir, id: id, fingerprint: fingerprint,
		})
	}
	return snapshots, nil
}

func validateReviewSubjects(hosts []string, snapshots []reviewSubjectSnapshot) error {
	for _, snapshot := range snapshots {
		subject, err := reviewSubject(hosts, snapshot.id)
		if err != nil {
			return err
		}
		if subject.Root != snapshot.root || subject.Item.Dir != snapshot.dir {
			return fmt.Errorf("review subject %s changed task queue", snapshot.id)
		}
		fingerprint, err := tasks.CompletionFingerprintFor(subject.Root, subject.Item)
		if err != nil {
			return fmt.Errorf("review subject %s fingerprint: %w", snapshot.id, err)
		}
		if !snapshot.fingerprint.Matches(fingerprint) {
			return fmt.Errorf("review subject %s changed completion generation", snapshot.id)
		}
	}
	return nil
}

func addIterResults(first, second *iterResult) *iterResult {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return &iterResult{
		CostUSD: first.CostUSD + second.CostUSD, Turns: first.Turns + second.Turns,
		DurationMS: first.DurationMS + second.DurationMS, InTok: first.InTok + second.InTok,
		OutTok: first.OutTok + second.OutTok, SessionID: second.SessionID,
		FreshInTok:         sumReportedInt(first.FreshInTok, second.FreshInTok),
		CacheWriteTok:      sumReportedInt(first.CacheWriteTok, second.CacheWriteTok),
		CacheReadTok:       sumReportedInt(first.CacheReadTok, second.CacheReadTok),
		ReportedOutTok:     sumReportedInt(first.ReportedOutTok, second.ReportedOutTok),
		ReportedDurationMS: sumReportedInt(first.ReportedDurationMS, second.ReportedDurationMS),
		ReportedCostUSD:    sumReportedFloat(first.ReportedCostUSD, second.ReportedCostUSD),
		BlindWaitSeconds:   max(first.BlindWaitSeconds, second.BlindWaitSeconds),
	}
}

func sumReportedInt(first, second *int) *int {
	if first == nil || second == nil {
		return nil
	}
	return intPtr(*first + *second)
}

func sumReportedFloat(first, second *float64) *float64 {
	if first == nil || second == nil {
		return nil
	}
	total := *first + *second
	return &total
}

// runReviewCorrection performs one exact-session continuation. It deliberately has no ladder,
// retry, or fresh-prompt path: a correction either returns one valid envelope or fails closed.
func (c *Control) runReviewCorrection(ctx context.Context, repo, img string, rev *ladder.Rotation, forkName, prompt, activity string, reviewCmd reviewCmdBuilder, previous reviewRunResult, hosts, subjects []string, pendingReview *tasks.PendingReviewPlan, writes loopcfg.ReviewWrites, sink io.Writer, peers []agents.Target) (reviewRunResult, error) {
	if previous.sessionID == "" || rev.Active().String() != previous.target.String() {
		return previous, errors.New("review format correction cannot resume the exact reviewer session")
	}
	agent := c.applyTarget(rev)
	cmd, streaming, agentCommand := reviewCmd(agent, prompt, previous.sessionID, true)
	if len(cmd) == 0 {
		return previous, errors.New("review format correction is unsupported for this reviewer session")
	}
	c.net.setStage("Review format correction")
	code, output, usage, classification, windows, runErr := c.runIterationWithMode(ctx, repo, img, agent, forkName, cmd, streaming, agentCommand, hosts, completionWindowReview, subjects, pendingReview, reviewRepoReadOnly(writes), sink, peers, activity+": format correction", "", nil, iterationRecovery{formatCorrection: true})
	result := reviewRunResult{
		output: normalizeReviewVerdictOutput(output), usage: addIterResults(previous.usage, usage),
		outcome: classification.outcome, exit: code, retries: previous.retries + 1,
		target: previous.target, sessionID: previous.sessionID, concurrent: slices.Clone(previous.concurrent),
	}
	if stopsTheRun(runErr) {
		return result, errors.Join(runErr, windows.Close()) // nothing ran in the box to audit
	}
	if reviewRepoReadOnly(writes) {
		windows.QueueSealed()
	}
	observed, completionErr := windows.FinishReview()
	noteMovedOutside(windows.MovedOutside())
	result.concurrent = slices.Compact(slices.Sorted(slices.Values(append(result.concurrent, observed...))))
	if completionErr != nil {
		return result, fmt.Errorf("%w: task completion changed during the review correction: %v", tasks.ErrCompletionWindowAudit, completionErr)
	}
	if ctx != nil && ctx.Err() != nil {
		return interruptedReviewResult(result, result.retries), errReviewInterrupted
	}
	if usage != nil && usage.SessionID != "" && usage.SessionID != previous.sessionID {
		return result, errors.New("review format correction returned a different reviewer session")
	}
	if runErr != nil || code != 0 || classification.outcome != "success" {
		if runErr == nil {
			runErr = errors.New("provider did not complete successfully")
		}
		return result, fmt.Errorf("review format correction failed (%s, exit %d): %w", classification.outcome, code, runErr)
	}
	return result, nil
}

// runReviewVerdict owns the complete review under its configured writes policy and the host-side
// verdict transaction. A successful process with malformed structured output gets one format-only
// continuation in that exact native session; every other failure remains fail closed. A set head is
// the commit a final-review round recorded; the review refuses to start anywhere else.
func (c *Control) runReviewVerdict(ctx context.Context, repo, img string, rev *ladder.Rotation, forkName, prompt, activity string, reviewCmd reviewCmdBuilder, hosts, subjects []string, head string, pendingReview *tasks.PendingReviewPlan, writes loopcfg.ReviewWrites, sink io.Writer, peers []agents.Target, wake <-chan struct{}, observe reviewAttemptObserver) (result reviewRunResult, resultErr error) {
	hosts = slices.Clone(hosts)
	subjects = slices.Clone(subjects)
	subjectSnapshots, err := snapshotReviewSubjects(hosts, subjects)
	if err != nil {
		return reviewRunResult{target: rev.Active()}, fmt.Errorf("%w: snapshot review subjects: %v", tasks.ErrCompletionWindowSetup, err)
	}
	sourceSnapshot, err := snapshotReviewSource(repo)
	if err != nil {
		return reviewRunResult{target: rev.Active()}, fmt.Errorf("%w: snapshot review source: %v", tasks.ErrCompletionWindowSetup, err)
	}
	if head != "" && sourceSnapshot.head != head {
		return reviewRunResult{target: rev.Active()}, fmt.Errorf("%w: HEAD moved from %s to %s after the final-review round recorded what it covers", tasks.ErrCompletionWindowSetup, head, sourceSnapshot.head)
	}
	var private *forkReviewAttempt
	if forkName == "" && c.publishReview == nil && !reviewRepoReadOnly(writes) {
		private, err = c.startLocalReview(ctx, repo, activity, hosts, subjects, subjectSnapshots, pendingReview, sourceSnapshot)
		if err != nil {
			return reviewRunResult{target: rev.Active()}, errors.Join(tasks.ErrCompletionWindowSetup, err)
		}
		defer func() { resultErr = errors.Join(resultErr, private.close()) }()
	} else if c.publishReview != nil && !reviewRepoReadOnly(writes) {
		if c.activityTask == nil || pendingReview == nil {
			return reviewRunResult{target: rev.Active()}, tasks.ErrCompletionWindowSetup
		}
		id := forkspace.Identity{Name: forkName, Generation: forkspace.Generation(c.forkGeneration)}
		update, err := tasks.RequireForkReview(c.activityRepo, id, c.activityTask.Assignment, *pendingReview)
		if err != nil || !slices.Equal(subjects, []string{update.Subject}) {
			return reviewRunResult{target: rev.Active()}, errors.Join(tasks.ErrCompletionWindowSetup, err)
		}
		if stage, _, _ := strings.Cut(activity, ": "); stage == "protected audit" || stage == "between audit" {
			update.Audit = stage
		}
		private = &forkReviewAttempt{original: sourceSnapshot, plan: pendingReview, publish: c.publishReview, update: update}
		defer func() { resultErr = errors.Join(resultErr, private.close()) }()
	}
	if (private == nil || private.local != nil) && pendingReview != nil && !reviewRepoReadOnly(writes) {
		prior, err := tasks.OpenPendingReviewRange(*pendingReview)
		if err != nil {
			return reviewRunResult{target: rev.Active()}, err
		}
		defer func() {
			end, err := forkspace.GitOutErr(repo, "rev-parse", "--verify", "HEAD^{commit}")
			if err == nil {
				if private != nil && private.local != nil && end != sourceSnapshot.head && (!private.installed || private.end != "" && private.end != end) {
					// Leave the range open. A tip we could not attribute to a
					// completed review must remain in the next audit.
					err = errReviewSourceChanged
				} else if end == sourceSnapshot.head && (private == nil || private.end == "") {
					err = tasks.RestorePendingReviewEnds(*pendingReview, prior)
				} else {
					err = tasks.CheckpointPendingReviewEnd(*pendingReview, end, nil)
					if err == nil {
						result.reviewEnd = end
					}
				}
			}
			resultErr = errors.Join(resultErr, err)
		}()
	}
	runBase := ""
	if pendingReview != nil {
		runBase = pendingReview.BaseHead
	}
	start, headBefore := time.Now(), sourceSnapshot.head
	var run reviewRunResult
	var runErr error
	if private != nil && private.local != nil && private.local.saved != nil {
		r := private.local.saved
		run = reviewRunResult{output: r.Output, target: r.Target, sessionID: r.Session, concurrent: r.Concurrent, outcome: "success"}
	} else {
		run, runErr = c.runReview(ctx, repo, img, rev, forkName, prompt, activity, reviewCmd, hosts, subjects, pendingReview, writes, sink, peers, wake, observe, private)
	}
	run.output = normalizeReviewVerdictOutput(run.output)
	// checkSource audits the checkout the review left and records the commits it added as its own.
	checkSource := func() error {
		if private != nil && !private.installed {
			if err := validateReviewSubjects(hosts, subjectSnapshots); err != nil {
				return fmt.Errorf("%w: review subjects changed before publication: %v", tasks.ErrCompletionWindowAudit, err)
			}
			var err error
			if private.local != nil {
				err = private.installLocal(ctx, c, repo, runBase, run)
			} else {
				err = private.install(ctx, repo, runBase)
			}
			if err != nil {
				return fmt.Errorf("%w: %w", tasks.ErrCompletionWindowAudit, err)
			}
		}
		if private != nil && private.local != nil {
			if private.end != "" {
				expected := private.original
				expected.head = private.end
				if err := validateReviewSource(repo, expected); err != nil {
					return errors.Join(tasks.ErrCompletionWindowAudit, err)
				}
			} else if _, err := validateReviewSourceAfterConcurrent(repo, sourceSnapshot, run.concurrent, runBase, loopcfg.ReviewWritesTasks); err != nil {
				return errors.Join(tasks.ErrCompletionWindowAudit, err)
			}
			run.commits = private.commits
			return nil
		}
		if private != nil {
			// Extra untagged commits can be valid Git but cannot have
			// come from the reviewer. Check again after format correction.
			expected := sourceSnapshot
			if private.end != "" {
				expected.head = private.end
			}
			if err := validateReviewSource(repo, expected); err != nil {
				return errors.Join(tasks.ErrCompletionWindowAudit, err)
			}
			run.commits = private.commits
			if private.end != "" {
				run.reviewEnd, run.forkUpdate = private.end, &private.update
			}
			return nil
		}
		commits, err := validateReviewSourceAfterConcurrent(repo, sourceSnapshot, run.concurrent, runBase, writes)
		if err != nil {
			return fmt.Errorf("%w: %w", tasks.ErrCompletionWindowAudit, err)
		}
		run.commits = commits
		return nil
	}
	if runErr == nil {
		if snapshotErr := checkSource(); snapshotErr != nil {
			runErr = snapshotErr
		} else if snapshotErr := validateReviewSubjects(hosts, subjectSnapshots); snapshotErr != nil {
			runErr = fmt.Errorf("%w: review subjects changed before verdict application: %v", tasks.ErrCompletionWindowAudit, snapshotErr)
		} else {
			run.reopened, runErr = applyReviewVerdictInRepo(repo, hosts, subjects, run.output)
			if runErr == nil {
				run.reopened, run.blocked, runErr = partitionReviewReopens(hosts, run.reopened)
				if runErr == nil && len(run.blocked) > 0 {
					ui.Note("Repeated review finding needs your decision: %s. See coop tasks decisions -i.", strings.Join(run.blocked, ", "))
				}
			}
		}
	}
	if runErr == nil || !errors.Is(runErr, errReviewVerdictMalformed) {
		if runErr == nil {
			noteReviewCommits(repo, run.commits)
		}
		if observe != nil {
			observe(run, start, headBefore)
		}
		return run, runErr
	}
	// The malformed attempt ran and spent tokens: a return before the correction still records it.
	stopped := func(run reviewRunResult, err error) (reviewRunResult, error) {
		if observe != nil {
			observe(run, start, headBefore)
		}
		return run, err
	}
	if reviewStopRequested(ctx, wake) {
		return stopped(interruptedReviewResult(run, run.retries), errReviewInterrupted)
	}
	if snapshotErr := validateReviewSubjects(hosts, subjectSnapshots); snapshotErr != nil {
		return stopped(run, fmt.Errorf("%w: review subjects changed before format correction: %v", tasks.ErrCompletionWindowAudit, snapshotErr))
	}
	if snapshotErr := checkSource(); snapshotErr != nil {
		return stopped(run, snapshotErr)
	}
	ui.Alert("The review result could not be read", fmt.Sprintf("%v\nRequesting one format-only correction in the same reviewer session.", runErr))
	correction := reviewVerdictCorrection(runErr, run.output, subjects)
	run, runErr = c.runReviewCorrection(ctx, repo, img, rev, forkName, correction, activity, reviewCmd, run, hosts, subjects, pendingReview, writes, sink, peers)
	if runErr == nil {
		if snapshotErr := checkSource(); snapshotErr != nil {
			runErr = snapshotErr
		} else if snapshotErr := validateReviewSubjects(hosts, subjectSnapshots); snapshotErr != nil {
			runErr = fmt.Errorf("%w: review subjects changed before corrected verdict application: %v", tasks.ErrCompletionWindowAudit, snapshotErr)
		} else {
			run.reopened, runErr = applyReviewVerdictInRepo(repo, hosts, subjects, run.output)
			if runErr == nil {
				run.reopened, run.blocked, runErr = partitionReviewReopens(hosts, run.reopened)
				if runErr == nil && len(run.blocked) > 0 {
					ui.Note("Repeated review finding needs your decision: %s. See coop tasks decisions -i.", strings.Join(run.blocked, ", "))
				}
			}
		}
	}
	if runErr == nil {
		noteReviewCommits(repo, run.commits)
	}
	if observe != nil {
		observe(run, start, headBefore)
	}
	return run, runErr
}

// noteReviewCommits names the commits a repository-writable review added, so the person sees what
// the reviewer changed beside its verdict.
func noteReviewCommits(repo string, commits []string) {
	if len(commits) == 0 {
		return
	}
	const shown = 5 // a box can make any number
	lines := strings.Split(forkspace.GitOut(repo, append([]string{"log", "--no-walk=unsorted", "--format=%h %s"}, commits[:min(shown, len(commits))]...)...), "\n")
	for i := range lines {
		lines[i] = truncate(ui.SafeInline(lines[i]), 72)
	}
	if len(commits) > shown {
		lines = append(lines, fmt.Sprintf("and %d more", len(commits)-shown))
	}
	ui.Note("The reviewer added %s: %s.", ui.Count(len(commits), "commit"), strings.Join(lines, "; "))
}

// runCandidateReviewVerdict runs the same provider/error/receipt boundary as final review without
// importing generic pending-review authority. Validated findings return to the fork controller,
// which journals exact candidate rework before changing any projected task.
func (c *Control) runCandidateReviewVerdict(ctx context.Context, repo, img string, rev *ladder.Rotation, forkName, prompt, activity string, reviewCmd reviewCmdBuilder, hosts, subjects []string, sink io.Writer, peers []agents.Target, wake <-chan struct{}, observe reviewAttemptObserver) (reviewRunResult, error) {
	hosts = slices.Clone(hosts)
	subjects = slices.Clone(subjects)
	subjectSnapshots, err := snapshotReviewSubjects(hosts, subjects)
	if err != nil {
		return reviewRunResult{target: rev.Active()}, fmt.Errorf("%w: snapshot candidate review subjects: %v", tasks.ErrCompletionWindowSetup, err)
	}
	sourceSnapshot, err := snapshotReviewSource(repo)
	if err != nil {
		return reviewRunResult{target: rev.Active()}, fmt.Errorf("%w: snapshot candidate review source: %v", tasks.ErrCompletionWindowSetup, err)
	}
	start, headBefore := time.Now(), sourceSnapshot.head
	run, runErr := c.runReview(ctx, repo, img, rev, forkName, prompt, activity, reviewCmd, hosts, subjects, nil, loopcfg.ReviewWritesTasks, sink, peers, wake, observe, nil)
	run.output = normalizeReviewVerdictOutput(run.output)
	apply := func() error {
		if len(run.concurrent) > 0 {
			return fmt.Errorf("%w: candidate review observed concurrent task completion", tasks.ErrCompletionWindowAudit)
		}
		if snapshotErr := validateReviewSource(repo, sourceSnapshot); snapshotErr != nil {
			return fmt.Errorf("%w: %v", tasks.ErrCompletionWindowAudit, snapshotErr)
		}
		if snapshotErr := validateReviewSubjects(hosts, subjectSnapshots); snapshotErr != nil {
			return fmt.Errorf("%w: candidate review subjects changed before verdict acceptance: %v", tasks.ErrCompletionWindowAudit, snapshotErr)
		}
		var err error
		run.reopened, err = candidateReviewVerdict(subjects, run.output)
		if err == nil && len(run.reopened) > 0 {
			evidence, _ := parseAuditEvidence(run.output) // the complete envelope was validated above
			findings := &CandidateReviewFindings{}
			for _, id := range run.reopened {
				findings.Tasks = append(findings.Tasks, tasks.ForkCandidateFinding{
					TaskID: id, Gate: evidence[id].gate, Finding: evidence[id].findings,
				})
			}
			err = findings
		}
		return err
	}
	if runErr == nil {
		runErr = apply()
	}
	if runErr == nil || !errors.Is(runErr, errReviewVerdictMalformed) {
		if observe != nil {
			observe(run, start, headBefore)
		}
		return run, runErr
	}
	// The malformed attempt ran and spent tokens: a return before the correction still records it.
	stopped := func(run reviewRunResult, err error) (reviewRunResult, error) {
		if observe != nil {
			observe(run, start, headBefore)
		}
		return run, err
	}
	if reviewStopRequested(ctx, wake) {
		return stopped(interruptedReviewResult(run, run.retries), errReviewInterrupted)
	}
	if snapshotErr := validateReviewSubjects(hosts, subjectSnapshots); snapshotErr != nil {
		return stopped(run, fmt.Errorf("%w: candidate review subjects changed before format correction: %v", tasks.ErrCompletionWindowAudit, snapshotErr))
	}
	if snapshotErr := validateReviewSource(repo, sourceSnapshot); snapshotErr != nil {
		return stopped(run, fmt.Errorf("%w: %v", tasks.ErrCompletionWindowAudit, snapshotErr))
	}
	ui.Alert("The candidate review result could not be read", fmt.Sprintf("%v\nRequesting one format-only correction in the same reviewer session.", runErr))
	correction := reviewVerdictCorrection(runErr, run.output, subjects)
	run, runErr = c.runReviewCorrection(ctx, repo, img, rev, forkName, correction, activity, reviewCmd, run, hosts, subjects, nil, loopcfg.ReviewWritesTasks, sink, peers)
	if runErr == nil {
		runErr = apply()
	}
	if observe != nil {
		observe(run, start, headBefore)
	}
	return run, runErr
}

func reviewStopRequested(ctx context.Context, wake <-chan struct{}) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	select {
	case <-wake:
		return true
	default:
		return false
	}
}

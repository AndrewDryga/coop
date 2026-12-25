package loop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// debugShell opens an interactive shell in the box against the same repo/image as the
// loop iteration, so --debug-on-fail can inspect the failed state. The box is disposable
// per iteration, so this is a fresh shell in the same context, not the failed container. It keeps
// the agent's account, so the agent can be run by hand, but the box narrates the shell it runs.
func (c *Control) debugShell(ctx context.Context, repo, img, agent, forkName string, worker *forkWorkerAttempt) error {
	kind := forkspace.ExecutionInteractive
	if forkName != "" {
		kind = forkspace.ExecutionForkInteractive
	}
	// The shell is a filtered box too: print what it could not reach under its own name, now,
	// rather than after the next attempt under the failed attempt's name.
	c.net.setStage("Debug shell")
	defer c.net.finishIteration()
	_, err := c.runAttemptBox(box.RunSpec{Ctx: ctx,
		Image: img, Repo: repo, Cmd: []string{c.cfg.Shell}, Agent: agent,
		Homes: c.cfg.Homes, Network: c.cfg.Network, Cache: c.cfg.Cache,
		ForkName: forkName, ForkOwner: c.forkOwner, ForkGeneration: c.forkGeneration,
		ForkWorker: c.forkWorker, ActivityRepo: c.activityRepo, ActivityKind: kind,
		ActivityTask: c.activityTask, ActivitySource: c.runID,
		Subject: path.Base(c.cfg.Shell), StartingNotice: debugShellNotice,
	}, iterationRecovery{worker: worker})
	return err
}

// debugShellNotice sits right above the shell's prompt. Ctrl-C at that prompt reaches the box's
// shell, not the loop, so stopping is a step taken after leaving it.
const debugShellNotice = "Exit the shell to retry. To stop the loop, press Ctrl-C after you exit."

// debugRetry opens the --debug-on-fail shell on a failed attempt, then counts down to the retry.
// The Ctrl-C the notice promises arrives after the shell exits: while its box is still stopping, or
// in the countdown. One that came during the stop has already asked the loop to stop, so there is
// no retry to announce: it returns at once and the loop's stop banner is the only closing line.
func (c *Control) debugRetry(ctx context.Context, repo, img, agent, forkName string, stopped func() bool, wake <-chan struct{}, worker *forkWorkerAttempt) error {
	ui.Note("Opening a box shell to investigate this failed attempt.")
	if err := c.debugShell(ctx, repo, img, agent, forkName, worker); err != nil {
		return err
	}
	if stopped() {
		return nil
	}
	ui.Note("")
	ui.Note("Retrying in 10 seconds. Press Ctrl-C to stop.")
	ladder.SleepOrWake(10*time.Second, wake)
	return nil
}

const progressPoll = 2 * time.Second // how often the live bar checks the queue while an iteration runs

// IterationCommand adds streaming flags only to coop's known headless forms. Claude's existing
// form appends them after the prompt; the other CLIs require their trailing prompt token (or
// -p/value pair) to remain last.
// IterationCommand always requests the adapter's structured stream for a built-in command —
// on a TTY for the live view, and on redirected runs (fork logs, CI) because the stream is the
// provider watchdog's only trustworthy activity signal. Custom work commands keep their own
// output: Coop does not own their protocol, so they run unstreamed and unwatched.
func IterationCommand(agent string, cmd, custom []string) ([]string, bool) {
	if len(custom) > 0 {
		return custom, false
	}
	adapter, ok := agents.Get(agent)
	if !ok {
		return cmd, false
	}
	stream := adapter.Stream()
	if stream.Format == agents.StreamNone || len(stream.Flags) == 0 {
		return cmd, false
	}
	return spliceBeforeTrailing(cmd, stream.Flags, stream.TrailingArgs), true
}

func spliceBeforeTrailing(cmd, insert []string, trailing int) []string {
	if len(insert) == 0 {
		return cmd
	}
	at := len(cmd) - trailing
	if at < 0 {
		at = 0
	}
	result := make([]string, 0, len(cmd)+len(insert))
	result = append(result, cmd[:at]...)
	result = append(result, insert...)
	return append(result, cmd[at:]...)
}

// runIteration runs one boxed command in batch mode, teeing its output to the terminal while
// capturing a response tail and a separate terminal-diagnostic tail. hosts are the queue files the
// live bar watches task counts while its explicit activity remains fixed. On interactive terminals
// the agent's output is funneled into the scroll history above a sticky progress bar (a
// Docker-build-style live view). Non-terminal output goes straight to the destination unchanged.
func (c *Control) runIteration(ctx context.Context, repo, img, agent, forkName string, cmd []string, streaming, agentCommand bool, hosts []string, windowMode completionWindowMode, reviewSubjects []string, pendingReview *tasks.PendingReviewPlan, repoReadOnly bool, sink io.Writer, peers []agents.Target, activity, assignedTask string, taskTools box.TaskToolServer) (code int, output string, res *iterResult, classification iterationClassification, windows *tasks.CompletionWindowSet, err error) {
	return c.runIterationWithMode(ctx, repo, img, agent, forkName, cmd, streaming, agentCommand, hosts, windowMode, reviewSubjects, pendingReview, repoReadOnly, sink, peers, activity, assignedTask, taskTools, iterationRecovery{})
}

type iterationRecovery struct {
	worker *forkWorkerAttempt
	review *forkReviewAttempt
	rebase *rebaseAttempt
	// reviewBase is the commit the assigned task started from. A work attempt's box gets it as
	// COOP_REVIEW_BASE, so a changed-files check still covers the task once its work is committed.
	reviewBase         string
	formatCorrection   bool
	terminalCorrection bool
	reuseServices      bool
	// reviewRework is an attempt under host audit-reopen authority: its repair commit must carry
	// no Coop-Task trailer, since the task's one binding is already in history, so the box's commit
	// hook stamps none.
	reviewRework      bool
	completionWindows *tasks.CompletionWindowSet
}

// taskReviewBase is the commit a task's work started from: head, unless the task's commit is
// already in history — committed before an interruption, or reopened by a review. Then it is
// that commit's parent. A review reopen's own baseline already holds the commit, so a check that
// gathers evidence without a new commit would find nothing changed against it. Empty when the
// history cannot name that parent: head would hide the task's commit the same way.
func taskReviewBase(repo, id, head string) string {
	bound, err := tasks.TaskCommits(repo, "", id)
	if err != nil {
		return ""
	}
	if len(bound) == 0 {
		return head
	}
	// Newest first: the oldest binding's parent also covers any later one.
	parent, _ := forkspace.GitOutErr(repo, "rev-parse", "--verify", "--quiet", bound[len(bound)-1]+"^")
	return parent
}

// stopsTheRun reports an error no later attempt gets past, so the run stops and returns it: a
// completion window that could not be set up, or a launch refused before the agent started — a
// credential, mount, network or image check, or a .coopignore the secret decider cannot read (a box
// can plant that file mid-run). Every later launch is refused the same way, and retrying would only
// bury the cause under "Task attempt failed".
func stopsTheRun(err error) bool {
	return errors.Is(err, tasks.ErrCompletionWindowSetup) || errors.As(err, new(*box.LaunchRefused))
}

func (c *Control) runIterationWithMode(ctx context.Context, repo, img, agent, forkName string, cmd []string, streaming, agentCommand bool, hosts []string, windowMode completionWindowMode, reviewSubjects []string, pendingReview *tasks.PendingReviewPlan, repoReadOnly bool, sink io.Writer, peers []agents.Target, activity, assignedTask string, taskTools box.TaskToolServer, recovery iterationRecovery) (code int, output string, res *iterResult, classification iterationClassification, windows *tasks.CompletionWindowSet, err error) {
	// Registered FIRST, so it is the LAST deferred step: a filtered box's
	// refusals print after the live bar is torn down and the ui sink is plain
	// stderr again, alongside the loop's other between-iteration lines.
	defer c.net.finishIteration()
	if recovery.completionWindows != nil {
		windows = recovery.completionWindows
	} else if windowMode == completionWindowReview {
		if pendingReview != nil {
			windows, err = tasks.BeginReviewCompletionWindowsWithPending(hosts, reviewSubjects, *pendingReview)
		} else {
			windows, err = tasks.BeginReviewCompletionWindows(hosts, reviewSubjects)
		}
	} else if windowMode == completionWindowWork {
		if len(reviewSubjects) != 1 {
			err = errors.New("work completion window requires one assigned subject")
		} else {
			windows, err = tasks.BeginWorkCompletionWindows(hosts, reviewSubjects[0])
		}
	} else {
		err = fmt.Errorf("unknown completion window mode %d", windowMode)
	}
	if err != nil {
		err = fmt.Errorf("%w: %v", tasks.ErrCompletionWindowSetup, err)
		classification = classifyIteration(agent, 1, err, err.Error(), streamNotUsed, time.Now())
		return 1, "", nil, classification, nil, err
	}
	tail := &tailWriter{max: 64 << 10}
	diagnostic := &tailWriter{max: 64 << 10}
	live := loopBarSupported(os.Getenv("TERM"), ui.IsTerminal(os.Stdout), ui.IsTerminal(os.Stderr))

	termOut, termErr := io.Writer(os.Stdout), io.Writer(os.Stderr)
	var bar *loopBar
	var progress *progressTick
	var funnel *lineWriter
	var liveWidth func() int
	if live {
		liveWidth = func() int { return ui.TermWidth(os.Stderr) }
		region := ui.NewRegion(os.Stderr, liveWidth)
		// One queue read starts both the bar and its progress tick. A failed read starts the bar
		// from zero counts and the tick reads again. Ending the attempt here handed callers no
		// window set, and the loop crashed on it.
		progress = newProgressTick(hosts, time.Now())
		bar = newLoopBar(region, liveWidth, time.Now(), progress.last, activity)
		funnel = &lineWriter{fn: bar.history} // agent/loop lines scroll above the bar
		termOut, termErr = funnel, funnel
		// Route coop's own status lines (ui.Note etc. — from here AND box.Run's startup: "shadowed",
		// "starting sibling services") through the bar too, so they scroll above it instead of
		// overprinting it. Deferred clear restores plain stderr once the iteration's bar is gone.
		ui.SetLiveSink(bar.history)
		defer ui.SetLiveSink(nil)
	}

	outWs := []io.Writer{termOut}
	errWs := []io.Writer{termErr, tail, diagnostic}
	if windowMode == completionWindowReview && streaming {
		if ag, ok := agents.Get(agent); ok && ag.Stream().ReviewStdoutOnly {
			// A native stderr footer can race the structured stdout verdict. Keep
			// diagnostics visible, but accept receipts only from the JSON stream.
			errWs = []io.Writer{termErr, diagnostic}
		}
	}
	var identityCopies []io.Writer
	if sink != nil { // fork loops also capture to the fork's log (forkspace.LogPath)
		outWs = append(outWs, sink)
		errWs = append(errWs, sink)
		identityCopies = append(identityCopies, sink)
	}
	// A built-in loop command emits its provider's streaming JSON. Decode it into human
	// activity lines, keeping narration out of the terminal diagnostics used for recovery policy.
	rawTrace, renderedTrace, closeTrace := c.iterationStreamTrace(repo, agent, streaming)
	defer closeTrace()
	if renderedTrace != nil {
		identityCopies = append(identityCopies, renderedTrace)
	}
	var stdoutW io.Writer
	var dec iterationStreamDecoder
	var plainLimit agents.PlainOutputProbe
	if streaming {
		profile := c.cfg.ActiveProfile(agent)
		selectedModel := c.cfg.ModelFor(agent)
		var identityCapture io.Writer
		if len(identityCopies) > 0 {
			identityCapture = io.MultiWriter(identityCopies...)
		}
		identity := providerIdentityAnnouncer(agent, selectedModel, c.cfg.EffortFor(agent), profile, identityCapture, liveWidth)
		dec = newIterationStreamDecoder(agent, termOut, tail, diagnostic, box.Workdir(c.cfg, repo), selectedModel, identity)
	}
	if dec != nil {
		dec.setDisplayWidth(liveWidth)
		var plainCopy io.Writer
		if len(identityCopies) > 0 {
			plainCopy = io.MultiWriter(identityCopies...)
		}
		dec.setRender(ui.For(os.Stdout), plainCopy)
		stdoutW = dec
		if rawTrace != nil {
			stdoutW = io.MultiWriter(rawTrace, dec)
		}
	} else {
		// Plain stdout mixes assistant prose with provider output. It is useful response context,
		// but only stderr can safely steer retries when no structured decoder separates the two.
		plainWs := append(outWs, tail)
		if rawTrace != nil {
			plainWs = append([]io.Writer{rawTrace}, plainWs...)
		}
		if ag, ok := agents.Get(agent); ok && !streaming {
			plainLimit = ag.PlainOutputProbe()
			if plainLimit != nil {
				plainWs = append(plainWs, plainLimit)
			}
		}
		stdoutW = io.MultiWriter(plainWs...)
	}
	var stderrW io.Writer = io.MultiWriter(errWs...)
	var stderrFilter *stderrLineFilter
	switch dec.(type) {
	case *codexStreamDecoder:
		stderrFilter = newCodexStderrFilter(stderrW)
	}
	if stderrFilter != nil {
		stderrW = stderrFilter
	}

	var wg sync.WaitGroup
	var stop chan struct{}
	if live {
		stop = make(chan struct{})
		wg.Add(1)
		go func() { defer wg.Done(); monitorProgress(progress, stop, bar) }()
		if ui.SpinnerEnabled() {
			wg.Add(1)
			go func() { defer wg.Done(); spinLoop(bar, stop) }()
		}
	}
	// Named --peer peers make each iteration a consult lead: box.Run then mounts exactly
	// those peers' credentials, the coop-consult wrapper, and the second-opinion directive. A
	// preset does the same with ITS roles: the routing contract mounts via ConsultLead.
	lead := ""
	correctionOnly := recovery.formatCorrection || recovery.terminalCorrection
	if !correctionOnly && (len(peers) > 0 || c.preset != nil) {
		lead = agent
	}
	attemptPeers, attemptPreset := peers, c.preset
	if correctionOnly {
		attemptPeers, attemptPreset = nil, nil
	}
	stampedTask := assignedTask
	if recovery.reviewRework {
		stampedTask = ""
	}
	// A structured stream gives the watchdog trustworthy activity, so only then does the
	// attempt get a child context it may cancel on proven silence. The parent ctx stays
	// untouched: a user interrupt keeps winning over any watchdog fire. box.Run arms the
	// watchdog at its runtime-launch boundary, so the host setup it does first — projection,
	// services, network — is never clocked as a silent provider.
	boxCtx := ctx
	var watchdog *providerWatchdog
	var armWatchdog func()
	if dec != nil {
		parent := ctx
		if parent == nil {
			parent = context.Background()
		}
		childCtx, cancelChild := context.WithCancel(parent)
		defer cancelChild()
		watchdog = newProviderWatchdog(watchdogDeadlinesFor(c.cfg), cancelChild)
		dec.setActivity(watchdog)
		armWatchdog = watchdog.armStart
		boxCtx = childCtx
	}
	var extraArgs []string
	if recovery.reviewBase != "" {
		extraArgs = []string{"-e", "COOP_REVIEW_BASE=" + recovery.reviewBase}
	}
	// A box that can consult names the run's ledger, so each consult or delegate call appends
	// its usage to .agent/runs/<run>.peers.jsonl for the closing cost digest.
	if lead != "" && c.peerLedger {
		extraArgs = append(extraArgs, "-e", "COOP_RUN_ID="+c.runID)
	}
	code, err = c.runAttemptBox(box.RunSpec{
		Image: img, Repo: repo, Cmd: cmd, Agent: agent, Batch: true, LoopPresentation: !recovery.reuseServices, Quiet: recovery.reuseServices, ForkName: forkName, ForkOwner: c.forkOwner, ForkGeneration: c.forkGeneration, ConsultLead: lead, Peers: attemptPeers, Preset: attemptPreset, RunID: c.runID, AssignedTask: stampedTask, TaskTools: taskTools, FormatCorrection: recovery.formatCorrection, ReuseServices: recovery.reuseServices,
		// The loop compares across a task's whole work attempt, corrections included, and lists
		// the changes under the task. Every other box of a run prints its own list.
		GitChangesByCaller: windowMode == completionWindowWork,
		ForkWorker:         c.forkWorker, ActivityRepo: c.activityRepo, ActivityKind: c.activityKind,
		ActivityTask: c.iterationActivityTask(assignedTask), ActivitySource: c.runID, ActivityStage: iterationStage(windowMode),
		AgentCommand:         agentCommand,
		SuperviseDescendants: true,
		RepoReadOnly:         repoReadOnly,
		LoopQueues:           hosts,
		RepoReadOnlyPaths:    reviewReadOnlyPaths(windowMode, repoReadOnly, hosts),
		ReviewSubjects:       reviewSubjects,
		ExtraArgs:            extraArgs,
		Homes:                c.cfg.Homes, Network: c.cfg.Network, Cache: c.cfg.Cache,
		Stdout:          stdoutW,
		Stderr:          stderrW,
		Ctx:             boxCtx,
		OnRuntimeLaunch: armWatchdog,
		// A format-correction box mounts no project, so only the box that does the work counts.
		OnFilesystemReport: c.workBoxReport(windowMode, recovery),
	}, recovery)
	if watchdog != nil {
		watchdog.stop() // nothing may fire once the box run returned
	}
	if live {
		close(stop)
		wg.Wait() // no goroutine repaints the region after this, so the teardown below is clean
	}
	streamOutcome := streamNotUsed
	c.finalMessage = ""
	if dec != nil {
		dec.flush()                // before tail.String(): final events must reach the rate-limit tail
		res = dec.lastIterResult() // result cost/turns/tokens (nil if none landed), for telemetry
		c.finalMessage = dec.finalMessage()
		streamOutcome = dec.streamOutcome()
		if claude, ok := dec.(*streamDecoder); ok {
			claude.promoteTerminalLimitDiagnostic(code, streamOutcome)
		}
		if streamErr := validateProviderStream(code, err, streamOutcome); err == nil && streamErr != nil {
			message := streamErr.Error()
			fmt.Fprintln(termErr, message)
			_, _ = io.WriteString(tail, message+"\n")
			_, _ = io.WriteString(diagnostic, message+"\n")
			err = streamErr
		}
	}
	if stderrFilter != nil {
		if flushErr := stderrFilter.flush(); err == nil {
			err = flushErr
		}
	}
	if plainLimit != nil {
		if plainLimit.Limited(code) {
			_, _ = io.WriteString(diagnostic, "rate limit exceeded\n")
		}
	}
	if live {
		funnel.flush()
		bar.stop()
	}
	output = tail.String()
	if windowMode == completionWindowReview {
		output, _ = normalizeAgentReviewOutput(agent, output)
	}
	classification = classifyIteration(agent, code, err, diagnostic.String(), streamOutcome, time.Now())
	// A watchdog kill owns the classification only when the attempt actually died and the
	// parent was not interrupted: parent cancellation wins and remains "interrupted", and a
	// provider that finished before a racing fire keeps its real outcome.
	if watchdog != nil && err != nil && (ctx == nil || ctx.Err() == nil) {
		if timeout := watchdog.timedOut(); timeout != "" {
			classification = iterationClassification{outcome: timeout, detail: watchdog.timeoutDiagnostic()}
		}
	}
	return code, output, res, classification, windows, err
}

func providerIdentityAnnouncer(provider, selectedModel, effort, profile string, capture io.Writer, width func() int) func(string) {
	lastIdentity := ""
	return func(model string) {
		model = cleanDiagnosticLine(model)
		if model == "" {
			model = cleanDiagnosticLine(selectedModel)
		}
		target := agents.Target{Provider: provider, Model: model, Effort: effort}
		if profile != "" {
			target.Accounts = []string{profile}
		}
		name := cleanDiagnosticLine(agents.DisplayTarget(target.String()))
		if name == lastIdentity {
			return
		}
		lastIdentity = name
		lines := ui.PrefixedLines("Starting ", name, loopOutputWidth(width))
		ui.Section(lines[0])
		for _, line := range lines[1:] {
			ui.Note("%s", ui.Bold(line))
		}
		if capture != nil {
			_, _ = fmt.Fprintf(capture, "\n%s\n", strings.Join(lines, "\n"))
		}
	}
}

func loopOutputWidth(width func() int) int {
	w := ui.TermWidth(os.Stderr)
	if width != nil && width() > 0 {
		w = width()
	}
	if w < 2 {
		return 1
	}
	return w - 1
}

func (c *Control) iterationActivityTask(id string) *forkspace.ExecutionTaskRef {
	if id == "" {
		return nil
	}
	if c.activityTask != nil {
		copy := *c.activityTask
		return &copy
	}
	return &forkspace.ExecutionTaskRef{ID: id}
}

// monitorProgress watches the queue while an iteration runs and pushes count changes into the live
// bar. The activity is owned by runIteration and cannot drift to another queue item when a task
// moves; only done/blocked/total counts are monitored.
func monitorProgress(progress *progressTick, stop <-chan struct{}, bar *loopBar) {
	t := time.NewTicker(progressPoll)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			progress.tick(now, bar)
		}
	}
}

// progressRefresh bounds how long the bar may miss a count change the state folders' stamps do not
// show, such as a task.md written into a folder that was already there.
const progressRefresh = 30 * time.Second

// progressTick re-reads the queue for the bar only when a state folder changed or progressRefresh
// passed. The whole-tree read costs a few file calls per archived task, so reading it every tick
// kept an otherwise idle loop busy on a queue of a thousand done tasks.
type progressTick struct {
	hosts  []string
	stamps string
	at     time.Time
	last   tasks.TaskCounts
}

func newProgressTick(hosts []string, now time.Time) *progressTick {
	stamps := tasks.QueueStamps(hosts)
	last, _, err := tasks.QueueProgress(hosts)
	if err != nil {
		stamps = "" // nothing good was read, so the first tick reads again
	}
	return &progressTick{hosts: hosts, stamps: stamps, at: now, last: last}
}

func (p *progressTick) tick(now time.Time, bar *loopBar) {
	stamps := tasks.QueueStamps(p.hosts)
	if stamps == p.stamps && now.Sub(p.at) < progressRefresh {
		return
	}
	var read bool
	p.last, read = updateLoopBarCounts(p.hosts, p.last, bar)
	if !read {
		stamps = "" // a failed or torn read is retried on the next tick, not after the next change
	}
	// the stamps were taken before the read, so a change during it is seen next tick
	p.stamps, p.at = stamps, now
}

// updateLoopBarCounts reads the queue counts into the bar. read is false when no good counts came
// back, so the caller knows to try again.
func updateLoopBarCounts(hosts []string, last tasks.TaskCounts, bar *loopBar) (counts tasks.TaskCounts, read bool) {
	// c.total()==0 while we had a baseline is a torn read (a folder caught mid-move) — a
	// running loop always has tasks; keep the last good counts rather than blink to 0/0.
	c, _, err := tasks.QueueProgress(hosts)
	if err != nil || c.Total() == 0 && last.Total() > 0 {
		return last, false
	}
	if c != last {
		bar.setCounts(c)
	}
	return c, true
}

func reviewActivity(stage string, subjects []string) string {
	if len(subjects) == 0 {
		return stage
	}
	prefix := stage + ": "
	suffix := ""
	if len(subjects) > 1 {
		suffix = fmt.Sprintf(" +%d", len(subjects)-1)
	}
	return prefix + subjects[0] + suffix
}

// agentLoopCmd builds the headless, autonomous command for one loop iteration of the
// given agent, carrying prompt (each agent's non-interactive form lives in its adapter).
func (c *Control) agentLoopCmd(agent, prompt string) []string {
	if ag, ok := agents.Get(agent); ok {
		return ag.Headless(c.cfg, prompt)
	}
	return append([]string{agent}, prompt)
}

// workBoxReport is where a work box's filesystem report goes; any other box sends none.
func (c *Control) workBoxReport(mode completionWindowMode, recovery iterationRecovery) func(box.FilesystemReport) {
	if mode != completionWindowWork || recovery.formatCorrection || c.workGuard == nil {
		return nil
	}
	return c.workGuard.note
}

// iterationStage is what a loop's box does, in the word coop status uses: it makes the change, or
// reviews one.
func iterationStage(mode completionWindowMode) string {
	if mode == completionWindowReview {
		return "review"
	}
	return "work"
}

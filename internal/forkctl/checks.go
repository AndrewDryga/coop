package forkctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// gateCheck is one check of a project's gate: its name, empty for the one-command form, and its
// argv.
type gateCheck struct {
	name    string
	command []string
}

// gateFor resolves the checks a merge or a review runs for repo: an explicit COOP_GATE (env/conf)
// wins, as one check; otherwise the parent checkout's .agent/project.yaml gate:, one command or named
// checks in the file's order. They run IN THE BOX (see runChecks), so a repo-authored command
// executes sandboxed — same trust class as the code it merges.
func (c *Control) gateFor(repo string) ([]gateCheck, error) {
	p, err := project.Load(repo)
	if err != nil {
		return nil, err
	}
	return c.gateFrom(p), nil
}

// gateFrom is gateFor for one parsed project file.
func (c *Control) gateFrom(p *project.Project) []gateCheck {
	if c.cfg.Explicit("COOP_GATE") || len(p.Gate.Checks) == 0 && strings.TrimSpace(p.Gate.Command) == "" {
		if len(c.cfg.Gate) == 0 {
			return nil
		}
		return []gateCheck{{command: slices.Clone(c.cfg.Gate)}}
	}
	if len(p.Gate.Checks) == 0 {
		return []gateCheck{{command: config.ShellSplit(p.Gate.Command)}}
	}
	checks := make([]gateCheck, 0, len(p.Gate.Checks))
	for _, check := range p.Gate.Checks {
		checks = append(checks, gateCheck{name: check.Name, command: config.ShellSplit(check.Command)})
	}
	return checks
}

// noteUncommittedGate prints one line when the commands about to run for repo are not the ones its
// last commit configures: the project file is read from the working tree, so an edit nobody
// committed decides what a merge must pass. It refuses nothing. checks is what gateFor resolved.
// A check that only changed its name runs the same command, so it prints nothing. An explicit
// COOP_GATE replaces the file's checks at the commit as it does in the working tree, so it never
// differs. An isolated fork's merge never calls this: its checks run against a captured parent.
func (c *Control) noteUncommittedGate(repo string, checks []gateCheck) {
	atHead, ok := c.committedGate(repo)
	if !ok || checksLine(atHead) == checksLine(checks) {
		return
	}
	switch {
	case len(checks) == 0:
		ui.Note("No project checks to run. The last commit runs: %s", checksLine(atHead))
	case len(atHead) == 0:
		ui.Note("  Differs from the last commit, which runs no checks")
	default:
		ui.Note("  Differs from the last commit, which runs: %s", checksLine(atHead))
	}
}

// committedGate is gateFor for the project file repo's HEAD holds. ok is false when HEAD does not
// track the file, as in a project that keeps it out of Git: there is no committed copy to differ
// from. It is also false when Git cannot read the copy or it does not parse.
func (c *Control) committedGate(repo string) (checks []gateCheck, ok bool) {
	entry, err := forkspace.GitOutput(repo, "ls-tree", "-z", "HEAD", "--", project.File)
	if err != nil {
		return nil, false
	}
	header, _, tracked := strings.Cut(entry, "\t")
	fields := strings.Fields(header)
	if !tracked || len(fields) != 3 || fields[1] != "blob" {
		return nil, false
	}
	data, err := forkspace.GitOutput(repo, "cat-file", "blob", fields[2])
	if err != nil {
		return nil, false
	}
	p, err := project.Parse([]byte(data))
	if err != nil {
		return nil, false
	}
	return c.gateFrom(p), true
}

// checksLine is the checks as one shell line that runs them in order and stops at the first that
// fails: what the loop's rebase pass tells its agent to run.
func checksLine(checks []gateCheck) string {
	lines := make([]string, 0, len(checks))
	for _, check := range checks {
		lines = append(lines, ui.ShellLine(check.command))
	}
	return strings.Join(lines, " && ")
}

// checkResult is how one check of a run ended. A check after a stop did not run.
type checkResult struct {
	check    gateCheck
	ran      bool
	exitCode int
	duration time.Duration
	output   *gateTail // the end of what it printed, when the run kept it (coop fork review --json)
}

func (r checkResult) state() string {
	switch {
	case !r.ran:
		return "not_run"
	case r.exitCode == 0:
		return "passed"
	}
	return "failed"
}

// line says how the check ended, for a person: "✗ test failed in 1m 20s, exit code 1". The marks
// that lead a passed and a failed check come colored or plain from the caller.
func (r checkResult) line(passed, failed string) string {
	switch r.state() {
	case "passed":
		return fmt.Sprintf("%s %s passed in %s", passed, r.check.name, ui.Duration(r.duration))
	case "failed":
		return fmt.Sprintf("%s %s failed in %s, exit code %d", failed, r.check.name, ui.Duration(r.duration), r.exitCode)
	}
	return "- " + r.check.name + " did not run"
}

// checkRun is one run of a project's checks against one tree: the checks it read from gate:, each
// one's result in the same order, and green when every check passed.
type checkRun struct {
	checks  []gateCheck
	results []checkResult
	green   bool
}

// named is true when the run has named checks to report one by one; the one-command form reports
// only the verdict, as it always has.
func (r checkRun) named() bool { return len(r.results) > 0 && r.results[0].check.name != "" }

// failed names the named checks that failed.
func (r checkRun) failed() []string {
	var names []string
	for _, result := range r.results {
		if result.state() == "failed" && result.check.name != "" {
			names = append(names, result.check.name)
		}
	}
	return names
}

// failedNote is " (test and docs)" for a refusal that names the named checks that failed, and
// empty when there are none to name.
func (r checkRun) failedNote() string {
	names := r.failed()
	if len(names) == 0 {
		return ""
	}
	return " (" + ui.List(names, "and") + ")"
}

// checkSubject is what a run checks, for its record: the fork and the fork's own commit whose
// changes the checked tree holds. An empty commit is the checked tree's HEAD before the first
// check: a merge checks the fork's own rebased clone.
type checkSubject struct {
	gate *box.GateCheckout
	// Ordinary previews validate both source tips and the check tree before
	// recording the result. The base must remain the one used by the rebase.
	preview  *forkReviewCandidate
	isolated forkspace.Identity
	tree     string
	fork     string
	commit   string
}

// stoppedBySignal is the exit status a check gets when Ctrl-C, SIGTERM or a closed terminal
// (SIGHUP) ended it: the run was stopped, so the checks after it do not start.
func stoppedBySignal(code int) bool {
	return code == 128+int(syscall.SIGHUP) || code == 128+int(syscall.SIGINT) || code == 128+int(syscall.SIGTERM)
}

// runChecks runs the project's checks against treeDir, each in a box of its own, in the order gate:
// lists them, and records the run for subject.fork. The checks are resolved from gateRepo (the
// trusted parent), never treeDir — a fork can't weaken its own checker — but they RUN against
// treeDir (the rebased candidate), so a red check never touches the parent. A failed check does not
// stop the ones after it, so every check reports; one that a signal ended does (stoppedBySignal).
// An error means a box never started, so the checks did not all run.
func (c *Control) runChecks(gateRepo, treeDir string, plan gatePlan, review bool, isolatedParent string, subject checkSubject) (checkRun, error) {
	if c.gateOK != nil {
		return checkRun{green: c.gateOK(gateRepo, treeDir, plan.image)}, nil
	}
	checks := plan.checks
	if len(checks) == 0 {
		return checkRun{}, errors.New("no project checks selected for this gate")
	}
	// Live progress: the checks are about to run against a temporary copy rebased onto the parent
	// branch, so say which tree is being checked and with what, before anything can pass or fail.
	if review {
		branch := "the captured parent"
		if subject.preview != nil {
			branch = subject.preview.parentBranch()
		} else if isolatedParent == "" {
			branch = gitBranch(gateRepo)
		}
		ui.Note("Checking the changes after rebasing onto %s", branch)
	} else {
		ui.Note("Running project checks")
	}
	if isolatedParent == "" {
		c.noteUncommittedGate(gateRepo, checks)
	}
	var reviewBase string
	if subject.preview != nil {
		reviewBase = subject.preview.base
	} else {
		reviewBase = strings.TrimSpace(forkspace.GitOut(treeDir, "rev-parse", "--verify", "refs/coop/session-parent^{commit}"))
	}
	if reviewBase == "" {
		if isolatedParent == "" {
			reviewBase = strings.TrimSpace(forkspace.GitOut(gateRepo, "rev-parse", "--verify", "HEAD^{commit}"))
		} else {
			base, readErr := forkspace.ObserveGit(context.Background(), gateRepo, "rev-parse", "--verify", "HEAD^{commit}")
			if readErr != nil {
				return checkRun{}, readErr
			}
			reviewBase = strings.TrimSpace(string(base))
		}
	}
	if reviewBase == "" {
		return checkRun{}, errors.New("resolve trusted review base commit")
	}
	// The record names the commit the checks ran on, read before the first one, so a check that
	// commits or resets in the tree cannot change it.
	if subject.commit == "" {
		subject.commit = strings.TrimSpace(forkspace.GitOut(treeDir, "rev-parse", "--verify", "HEAD^{commit}"))
	}
	run := checkRun{checks: checks, green: true}
	stopped := false
	for _, check := range checks {
		result := checkResult{check: check}
		if stopped {
			run.results = append(run.results, result)
			continue
		}
		if check.name == "" {
			ui.Note("  Running: %s", ui.ShellLine(check.command))
		} else {
			ui.Note("  Running %s: %s", check.name, ui.ShellLine(check.command))
		}
		var output io.Writer
		if c.gateOutput != nil {
			result.output = newGateTail(gateOutputMax, c.gateOutput)
			output = result.output
		}
		started := time.Now()
		code, err := c.runCheck(gateRepo, treeDir, plan.image, review, isolatedParent, reviewBase, subject, check, output)
		if err != nil {
			if subject.gate == nil {
				return checkRun{}, err
			}
			// A completed command can fail final admission. Keep its actual
			// exit status, but supersede any prior green verdict for this tree.
			run.green = false
			result.ran, result.exitCode, result.duration = code >= 0, code, time.Since(started)
			run.results = append(run.results, result)
			for _, pending := range checks[len(run.results):] {
				run.results = append(run.results, checkResult{check: pending})
			}
			return run, err
		}
		result.ran, result.exitCode, result.duration = true, code, time.Since(started)
		run.results = append(run.results, result)
		run.green = run.green && code == 0
		stopped = stoppedBySignal(code)
		if check.name != "" {
			ui.Note("  %s", result.line(ui.Green("✓"), ui.Red("✗")))
		}
	}
	if subject.preview != nil || subject.gate != nil {
		return run, nil
	}
	if err := recordChecks(gateRepo, review, reviewBase, subject, run); err != nil {
		ui.Warn("Could not record this check run of fork %s: %v", subject.fork, err)
	}
	return run, nil
}

// runCheck runs one check in its own box (or the checkExit test seam, when set) and returns its
// exit status. output, when set, receives both streams instead of the terminal.
func (c *Control) runCheck(gateRepo, treeDir, img string, review bool, isolatedParent, reviewBase string, subject checkSubject, check gateCheck, output io.Writer) (int, error) {
	if c.checkExit != nil {
		return c.checkExit(treeDir, check, output)
	}
	activityKind := forkspace.ExecutionGate
	if review {
		activityKind = forkspace.ExecutionReview
	}
	// The check takes a host-wide gate slot first, as a project's own opted-in gate does, so a merge
	// does not add one more full gate to a host already running its limit. A gate inside it, such
	// as coop's own make check, runs in that slot instead of waiting for a second.
	spec := box.RunSpec{
		Image: img, Repo: treeDir, Cmd: append([]string{box.GateSlotPath}, check.command...), Batch: true,
		PolicyRepo: gateRepo, IsolatedParent: isolatedParent,
		IsolatedFork: subject.isolated, IsolatedTree: subject.tree,
		Review:    review,
		ExtraArgs: []string{"-e", "COOP_REVIEW_BASE=" + reviewBase},
		Homes:     c.cfg.Homes, Network: c.cfg.Network, Cache: c.cfg.Cache,
		ActivityRepo: gateRepo, ActivityKind: activityKind,
	}
	if output != nil {
		spec.Stdout, spec.Stderr = output, output
	}
	capture, err := box.AdmitNetwork(c.cfg, c.rt, spec, box.NetworkAdmission{ProjectBuild: box.RebuildApproved})
	if err != nil {
		return -1, err
	}
	defer capture.Close()
	spec.CapturedEgress = capture
	if capture != nil {
		c.host.settleFilteredRuns(c.rt)
	}
	if subject.gate != nil {
		return subject.gate.Run(c.cfg, c.rt, spec)
	}
	return box.Run(c.cfg, c.rt, spec)
}

// checkJSON is one check as coop fork review --json lists it, and as a fork's record of its last
// check run keeps it, without the output.
type checkJSON struct {
	Name            string `json:"name,omitempty"`
	Command         string `json:"command"`
	State           string `json:"state"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	DurationMS      *int64 `json:"duration_ms,omitempty"`
	Output          string `json:"output,omitempty"`
	OutputTruncated bool   `json:"output_truncated,omitempty"`
}

// checksJSON lists the checks in run order: how each ended when they ran (results, which has one
// entry for each check the run read), else each of checks as not run.
func checksJSON(checks []gateCheck, results []checkResult) []checkJSON {
	list := make([]checkJSON, 0, len(checks))
	if len(results) > 0 {
		for _, result := range results {
			list = append(list, result.json())
		}
		return list
	}
	for _, check := range checks {
		list = append(list, checkJSON{Name: check.name, Command: ui.ShellLine(check.command), State: "not_run"})
	}
	return list
}

func (r checkResult) json() checkJSON {
	item := checkJSON{Name: r.check.name, Command: ui.ShellLine(r.check.command), State: r.state()}
	if r.ran {
		code, ms := r.exitCode, r.duration.Milliseconds()
		item.ExitCode, item.DurationMS = &code, &ms
	}
	if r.output != nil && r.ran {
		item.Output, item.OutputTruncated = r.output.text()
	}
	return item
}

// checkRecordVersion changes only when a field of the record changes meaning or goes away.
const checkRecordVersion = 1

// lastChecks is a fork's last check run, as coop fork ls --json shows it (last_checks).
type lastChecks struct {
	At     time.Time   `json:"at"`
	Kind   string      `json:"kind"`   // review or merge
	Commit string      `json:"commit"` // the fork's own commit whose changes were checked
	Base   string      `json:"base"`   // the parent commit they were rebased onto
	State  string      `json:"state"`  // passed, failed, or conflict: the commits did not rebase, so no check ran
	List   []checkJSON `json:"list"`
	// ConflictFiles is the paths the rebase stopped on, for a conflict.
	ConflictFiles []string `json:"conflict_files,omitempty"`
}

// checkRecord is lastChecks as it is kept in the fork's records (forkspace.WriteCheckRun).
type checkRecord struct {
	Version int `json:"version"`
	lastChecks
}

// recordChecks keeps run as subject.fork's last check run, replacing the one before.
func recordChecks(gateRepo string, review bool, base string, subject checkSubject, run checkRun) error {
	if subject.fork == "" {
		return errors.New("no fork named")
	}
	record := checkRecord{Version: checkRecordVersion, lastChecks: lastChecks{
		At: time.Now().UTC(), Kind: "merge", Commit: subject.commit, Base: base, State: "failed", List: []checkJSON{},
	}}
	if review {
		record.Kind = "review"
	}
	if run.green {
		record.State = "passed"
	}
	for _, result := range run.results {
		item := result.json()
		item.Output, item.OutputTruncated = "", false
		record.List = append(record.List, item)
	}
	return writeCheckRecord(gateRepo, subject.fork, record)
}

// recordConflictRun keeps a gated review whose rebase onto base conflicted as subject.fork's last
// check run, with each of checks not run, so a record an earlier run left on another base no longer
// stands for the fork. A later run replaces it. A project with no checks has no run to record.
func recordConflictRun(gateRepo, base string, subject checkSubject, checks []gateCheck, files []string) {
	if len(checks) == 0 {
		return
	}
	record := checkRecord{Version: checkRecordVersion, lastChecks: lastChecks{
		At: time.Now().UTC(), Kind: "review", Commit: subject.commit, Base: base, State: "conflict", List: checksJSON(checks, nil),
		ConflictFiles: files,
	}}
	if err := writeCheckRecord(gateRepo, subject.fork, record); err != nil {
		ui.Warn("Could not record this check run of fork %s: %v", subject.fork, err)
	}
}

func writeCheckRecord(gateRepo, fork string, record checkRecord) error {
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return forkspace.WriteCheckRun(gateRepo, fork, append(body, '\n'))
}

// readLastChecks is fork name's last check run, nil when it has none.
func readLastChecks(repo, name string) (*lastChecks, error) {
	data, err := forkspace.ReadCheckRun(repo, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read its last check run: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var record checkRecord
	if err := dec.Decode(&record); err != nil {
		return nil, fmt.Errorf("read its last check run: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("read its last check run: the record holds more than one JSON value")
	}
	if record.Version != checkRecordVersion {
		return nil, fmt.Errorf("read its last check run: record version %d is not %d", record.Version, checkRecordVersion)
	}
	return &record.lastChecks, nil
}

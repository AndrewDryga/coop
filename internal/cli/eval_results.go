package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/AndrewDryga/coop/internal/eval"
	"github.com/AndrewDryga/coop/internal/ui"
)

func (a *app) evalInspect(args []string) (int, error) {
	for i, arg := range args {
		if i > 0 || strings.HasPrefix(arg, "-") {
			return 2, extraArgErr(arg, "coop eval inspect", "coop eval inspect [<run-id>]", nil)
		}
	}
	root, err := evalStateRoot()
	if err != nil {
		return 1, err
	}
	id := ""
	if len(args) == 1 {
		id = args[0]
	} else {
		ids, err := eval.ListRuns(root)
		if err != nil {
			return 1, err
		}
		if len(ids) == 0 {
			return 1, ui.CommandFailed("No eval runs recorded yet", "",
				[2]string{"Preview one:", "coop eval run core codex --timeout 35m --dry-run"})
		}
		id = ids[0]
	}
	run, err := eval.LoadRun(root, id)
	if errors.Is(err, os.ErrNotExist) {
		return 1, ui.CommandFailed(fmt.Sprintf("No eval run %q", id), "", [2]string{"Recorded runs:", "coop eval runs"})
	}
	if err != nil {
		return 1, fmt.Errorf("read eval run %q: %w", id, err)
	}
	sum, sealed, err := eval.LoadSummary(root, id)
	if err != nil {
		return 1, fmt.Errorf("read summary for eval run %q: %w", id, err)
	}
	trials, err := eval.LoadTrials(root, id)
	if err != nil {
		return 1, fmt.Errorf("read trials for eval run %q: %w", id, err)
	}
	if !sealed {
		// A run can be inspected while it is executing, or after interruption. Missing
		// records remain pending in the full requested matrix; never shrink the denominator.
		sum = &eval.RunSummary{Requested: len(run.Cases) * len(run.Configs) * run.Repeat, Counts: map[eval.TrialStatus]int{}}
		for _, tr := range trials {
			sum.Counts[tr.Status]++
		}
		if missing := sum.Requested - len(trials); missing > 0 {
			sum.Counts[eval.TrialPending] += missing
		}
	}
	pal := ui.For(os.Stdout)
	fmt.Println(pal.Bold("Eval " + evalDisplayText(id)))
	fmt.Println()
	facts := [][]string{{"Suite", evalDisplayText(run.Suite)}, {"Started", run.CreatedAt.Local().Format("2006-01-02 15:04 MST")}}
	for i, c := range run.Configs {
		label := "Configuration"
		if i > 0 {
			label = ""
		}
		facts = append(facts, []string{label, evalDisplayText(c.Description())})
	}
	evalTable("", facts, false, nil)
	renderEvalRuntimes("", run.Runtimes)
	fmt.Println()
	// The counts keep the REQUESTED denominator, so a trial without a verdict stays in it. A status the
	// run does not have gets no row. Change size sits below the counts with its own coverage: it is a
	// review signal, not a score.
	passed, failed := sum.Counts[eval.TrialPassed], sum.Counts[eval.TrialFailed]
	results := newEvalRows(pal)
	var allPassed func(string) string
	if passed == sum.Requested && passed > 0 {
		allPassed = pal.Green
	}
	results.add("Passed", allPassed, evalFraction(passed, sum.Requested))
	results.add("Graded", nil, evalFraction(passed+failed, sum.Requested))
	results.addCounts("Failed", pal.Red, failed)
	results.addCounts("Errors", pal.Yellow, sum.Counts[eval.TrialError])
	results.addCounts("Timed out", pal.Yellow, sum.Counts[eval.TrialTimedOut])
	results.addCounts("Pending", pal.Yellow, sum.Counts[eval.TrialPending])
	results.addCounts("Running", pal.Yellow, sum.Counts[eval.TrialRunning])
	size := evalSizeSummary(trials)
	net, measured := evalSizeCells(size, passed+failed)
	results.add("Net code", nil, net)
	results.add("Size measured", nil, measured)
	results.print("", false)
	if note := evalSizeNote(size.Measured, passed+failed); note != "" {
		fmt.Println("  " + note)
	}
	if !sealed {
		fmt.Println("\n" + pal.Yellow("⚠ No final summary: the run is still running or was interrupted. It cannot be compared yet."))
	}
	printed := false
	for _, tr := range trials {
		if tr.Status == eval.TrialPassed {
			continue
		}
		if !printed {
			fmt.Println("\n" + pal.Bold("Trials needing attention"))
			printed = true
		}
		// A failed trial has a verdict; every other status here is a trial without one. The line is
		// wrapped with the plain mark and colored afterwards, so the color codes never count toward
		// the width it wraps at or the indent of its continuation lines.
		mark, tone := "⚠", pal.Yellow
		if tr.Status == eval.TrialFailed {
			mark, tone = "✗", pal.Red
		}
		fmt.Println()
		title := evalDisplayText(fmt.Sprintf("%s — %s, repeat %d: %s", tr.Case, tr.ConfigLabel, tr.Repetition+1, tr.Status))
		for i, line := range ui.PrefixedLines("  "+mark+" ", title, ui.TermWidth(os.Stdout)) {
			if i == 0 {
				line = strings.Replace(line, mark, tone(mark), 1)
			}
			fmt.Println(line)
		}
		detail := tr.Detail
		if detail == "" {
			detail = "No diagnostic was recorded."
			if tr.Status == eval.TrialPending {
				detail = "This trial did not start."
			} else if tr.Status == eval.TrialRunning {
				detail = "Started, but no final result has been recorded."
			}
		}
		// Provider/verifier output is evidence, never terminal control or a next action.
		fmt.Println("    " + pal.Dim("Recorded detail:"))
		const maxDetail = 2400
		if len(detail) > maxDetail {
			detail = detail[:maxDetail] + "… (truncated; see the trial record)"
		}
		for _, line := range strings.Split(detail, "\n") {
			printEvalText("      ", line)
		}
	}
	// Next steps only where there is a specific one: the command or the setting to check.
	var next []string
	if sum.Counts[eval.TrialError] > 0 {
		next = append(next, "For sign-in or quota errors: coop credentials <agent>")
	}
	if sum.Counts[eval.TrialTimedOut]+sum.Counts[eval.TrialPending] > 0 {
		next = append(next, "For timeouts: check both the case timeout and the run's --timeout.")
	}
	if len(next) > 0 {
		fmt.Println("\n" + strings.Join(next, "\n"))
	}
	fmt.Printf("\nRecords: %s\n", evalDisplayText(filepath.Join(root, id)))
	fmt.Println("  Trial diagnostics: trials/*.json; retained work, when available: work/")
	return 0, nil
}

func renderEvalRuntimes(indent string, runtimes []eval.RunRuntime) {
	for _, r := range runtimes {
		printEvalText(indent+"Runtime: ", fmt.Sprintf("%s — %s, %s, %s, %s; %d CPU / %d GiB / %d PIDs", r.Case, r.Protocol, r.ImageID, r.Platform, r.Workdir, r.CPUs, r.MemoryBytes>>30, r.PIDs))
		printEvalText(indent+"  Coop-adapted: ", fmt.Sprintf("declared storage %d GiB; storage limit unenforced and usage unmeasured", r.DeclaredStorageBytes>>30))
	}
}

func evalSizeSummary(trials []eval.TrialRecord) eval.SizeSummary {
	var size eval.SizeSummary
	for _, trial := range trials {
		if trial.Size == nil || trial.Status != eval.TrialPassed && trial.Status != eval.TrialFailed {
			continue
		}
		size.Measured++
		size.CodeBefore += trial.Size.CodeBefore
		size.CodeAfter += trial.Size.CodeAfter
		size.NetGrowth += trial.Size.NetGrowth()
	}
	return size
}

func evalConfigLabels(run *eval.RunRecord) []string {
	labels := make([]string, 0, len(run.Configs))
	for _, c := range run.Configs {
		labels = append(labels, c.Label)
	}
	return labels
}

func evalResultLine(s eval.RunSummary) string {
	passed, failed := s.Counts[eval.TrialPassed], s.Counts[eval.TrialFailed]
	parts := []string{fmt.Sprintf("%d/%d passed", passed, s.Requested), fmt.Sprintf("%d/%d graded", passed+failed, s.Requested)}
	for _, st := range []struct {
		status eval.TrialStatus
		label  string
	}{{eval.TrialFailed, "failed"}, {eval.TrialError, "errors"}, {eval.TrialTimedOut, "timed out"}, {eval.TrialPending, "pending"}, {eval.TrialRunning, "running"}} {
		if n := s.Counts[st.status]; n > 0 {
			label := st.label
			if st.status == eval.TrialError && n == 1 {
				label = "error"
			}
			parts = append(parts, fmt.Sprintf("%d %s", n, label))
		}
	}
	return strings.Join(parts, "; ")
}

// Quote only nonprinting runes: persisted model output must not send cursor, clipboard,
// bidi or other terminal controls. Visible text remains readable, including Unicode.
func evalDisplayText(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		} else {
			q := strconv.QuoteRuneToGraphic(r)
			b.WriteString(q[1 : len(q)-1])
		}
	}
	return b.String()
}

func printEvalText(prefix, text string) {
	for _, line := range ui.PrefixedLines(prefix, evalDisplayText(text), ui.TermWidth(os.Stdout)) {
		fmt.Println(line)
	}
}

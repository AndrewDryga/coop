package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/eval"
)

func seedEvalResults(t *testing.T, id string, sealed bool, trials ...eval.TrialRecord) string {
	t.Helper()
	root, err := evalStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	store, err := eval.CreateRun(root, eval.RunRecord{
		ID: id, Suite: "coop-core", Runner: eval.RunnerAgent, Workload: "same-workload",
		CreatedAt: time.Date(2026, 9, 21, 5, 50, 49, 0, time.UTC), Repeat: 1,
		Cases:   []string{"fix-the-cause", "keep-the-contract", "no-collateral-damage"},
		Configs: []eval.RunConfig{{Kind: eval.ConfigTarget, Label: "claude", Fingerprint: "abcdef1234567890", Build: "v-test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[eval.TrialStatus]int{}
	for _, trial := range trials {
		trial.ConfigLabel = "claude"
		if err := store.WriteTrial(trial); err != nil {
			t.Fatal(err)
		}
		counts[trial.Status]++
	}
	if sealed {
		if err := store.Seal(eval.RunSummary{Requested: 3, Counts: counts}); err != nil {
			t.Fatal(err)
		}
	}
	return store.Dir()
}

func TestEvalResultsJourney(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := seedEvalResults(t, "20260921-errors", true,
		eval.TrialRecord{Case: "fix-the-cause", Status: eval.TrialError, Detail: "provider refused: sign-in required"},
		eval.TrialRecord{Case: "keep-the-contract", Status: eval.TrialTimedOut, Detail: "trial budget exhausted"},
		eval.TrialRecord{Case: "no-collateral-damage", Status: eval.TrialPending})
	if err := os.Mkdir(filepath.Join(filepath.Dir(dir), "starters"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{}}
	run := func(args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if code, err := a.cmdEval(args); code != 0 || err != nil {
				t.Errorf("eval %v = %d, %v", args, code, err)
			}
		})
	}
	listing := run("runs")
	for _, want := range []string{"20260921-errors", "claude", "0/3 passed", "0/3 graded", "1 error", "1 timed out", "1 pending", "coop eval inspect"} {
		if !strings.Contains(listing, want) {
			t.Errorf("listing missing %q:\n%s", want, listing)
		}
	}
	if strings.Contains(listing, "starters") {
		t.Errorf("cache listed as run:\n%s", listing)
	}
	for _, args := range [][]string{{"inspect"}, {"inspect", "20260921-errors"}} {
		out := run(args...)
		for _, want := range []string{"coop-core", "claude [config abcdef123456, build v-test]", "fix-the-cause", "sign-in required", "trial budget exhausted", "coop credentials <agent>", "check both the case timeout", dir} {
			if !strings.Contains(out, want) {
				t.Errorf("inspection missing %q:\n%s", want, out)
			}
		}
		// The counts are rows of a table, each over the three requested trials.
		for _, row := range []string{`Passed\s+0/3\n`, `Graded\s+0/3\n`, `Errors\s+1\n`, `Timed out\s+1\n`, `Pending\s+1\n`} {
			if !regexp.MustCompile(row).MatchString(out) {
				t.Errorf("inspection lacks the row %q:\n%s", row, out)
			}
		}
		if strings.Contains(out, "Failed") {
			t.Errorf("inspection has a row for a status no trial has:\n%s", out)
		}
		if strings.Contains(out, "cloc") {
			t.Errorf("ungraded run blamed optional measurement tooling:\n%s", out)
		}
	}
	comparison := run("compare", "20260921-errors", "20260921-errors")
	for _, want := range []string{"claude [config abcdef123456, build v-test]", "⚠ Grading is incomplete.", "coop eval inspect 20260921-errors", "1 timed out", "1 pending"} {
		if !strings.Contains(comparison, want) {
			t.Errorf("comparison missing %q:\n%s", want, comparison)
		}
	}
	// A case line reads like the run line above it: "1 timed out", never "timed out 1".
	if strings.Contains(comparison, "timed out 1") || strings.Contains(comparison, "pending 1") {
		t.Errorf("a case line counts in another order than the run line:\n%s", comparison)
	}
}

func TestEvalInspectionUnsealedAndUnsafeDetail(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	seedEvalResults(t, "partial", false,
		eval.TrialRecord{Case: "fix-the-cause", Status: eval.TrialRunning, Detail: "\x1b]52;c;INJECT\a\r\x1b[2Jhostile\u202etext\n" + strings.Repeat("detail ", 1000)})
	out := captureStdout(t, func() {
		if code, err := (&app{}).cmdEval([]string{"inspect", "partial"}); code != 0 || err != nil {
			t.Fatalf("inspect = %d, %v", code, err)
		}
	})
	for _, want := range []string{"the run is still running or was interrupted", "truncated", "Records:"} {
		if !strings.Contains(out, want) {
			t.Errorf("inspection missing %q:\n%s", want, out)
		}
	}
	// One trial is recorded as running; the two that never started stay pending in the denominator.
	for _, row := range []string{`Graded\s+0/3\n`, `Pending\s+2\n`, `Running\s+1\n`} {
		if !regexp.MustCompile(row).MatchString(out) {
			t.Errorf("inspection lacks the row %q:\n%s", row, out)
		}
	}
	if strings.ContainsAny(out, "\x1b\a\r\u202e") || len(out) > 6000 {
		t.Fatalf("unsafe or unbounded inspection: length %d", len(out))
	}
}

func TestEvalInspectionEmptyMissingAndUnreadable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{}
	for _, args := range [][]string{{"inspect"}, {"inspect", "missing"}, {"inspect", "../escape"}} {
		if code, err := a.cmdEval(args); code != 1 || err == nil {
			t.Errorf("eval %v = %d, %v; want actionable read failure", args, code, err)
		}
	}
	// Both refusals use the shared block, with the next command on its own row.
	if _, err := a.cmdEval([]string{"inspect"}); asUsage(err) == nil || !strings.Contains(err.Error(), "No eval runs recorded yet — Dry run: coop eval run core codex") {
		t.Errorf("no runs = %v, want the shared refusal block", err)
	}
	if _, err := a.cmdEval([]string{"inspect", "missing"}); asUsage(err) == nil || err.Error() != `No eval run "missing" — Recorded runs: coop eval runs` {
		t.Errorf("missing run = %v, want the shared refusal block", err)
	}
	if code, err := a.cmdEval([]string{"inspect", "one", "extra"}); code != 2 || err == nil {
		t.Errorf("extra args = %d, %v", code, err)
	}
	dir := seedEvalResults(t, "broken", true)
	if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	listing := captureStdout(t, func() { _, _ = a.cmdEval([]string{"runs"}) })
	if !strings.Contains(listing, "unreadable record") {
		t.Errorf("corrupt record disappeared or looked healthy:\n%s", listing)
	}
	if code, err := a.cmdEval([]string{"inspect", "broken"}); code != 1 || err == nil {
		t.Errorf("unreadable = %d, %v", code, err)
	}
}

// coop eval runs lists the 10 newest and reads only those: the oldest record is unreadable, and the
// listing does not notice it until --all lists every run. Exactly 10 runs print no count.
func TestEvalRunsListsTheTenNewestAndAllListsEvery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := &app{cfg: &config.Config{}}
	runs := func(args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if code, err := a.cmdEval(append([]string{"runs"}, args...)); code != 0 || err != nil {
				t.Errorf("eval runs %v = %d, %v", args, code, err)
			}
		})
	}
	for i := range 10 {
		seedEvalResults(t, fmt.Sprintf("20261214-%02d", 10+i), true)
	}
	if out := runs(); strings.Count(out, "coop-core") != 10 || strings.Contains(out, "Showing") {
		t.Errorf("10 runs:\n%s", out)
	}
	for i := range 110 {
		seedEvalResults(t, fmt.Sprintf("20261213-%03d", i), true)
	}
	oldest := filepath.Join(seedEvalResults(t, "20261212-old", true), "run.json")
	if err := os.WriteFile(oldest, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := runs()
	if strings.Count(out, "coop-core") != 10 || !strings.Contains(out, "20261214-19") || strings.Contains(out, "20261213-109") ||
		strings.Contains(out, "unreadable") || !strings.Contains(out, "\nShowing 10 of 121 · coop eval runs --all\n") {
		t.Errorf("121 runs:\n%s", out)
	}
	if out := runs("--all"); strings.Count(out, "coop-core") != 120 || !strings.Contains(out, "20261212-old — unreadable record") || strings.Contains(out, "Showing") {
		t.Errorf("--all:\n%s", out)
	}
	if code, err := a.cmdEval([]string{"runs", "--al"}); code != 2 || err == nil {
		t.Errorf("eval runs --al = %d, %v", code, err)
	}
}

func TestEvalMeasurementCoverageIsVisibleForPassingRuns(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	seedEvalResults(t, "measured", true,
		eval.TrialRecord{Case: "fix-the-cause", Status: eval.TrialPassed, Size: &eval.TrialSize{CodeBefore: 10, CodeAfter: 14}},
		eval.TrialRecord{Case: "keep-the-contract", Status: eval.TrialPassed},
		eval.TrialRecord{Case: "no-collateral-damage", Status: eval.TrialPassed})
	seedEvalResults(t, "unmeasured", true,
		eval.TrialRecord{Case: "fix-the-cause", Status: eval.TrialPassed},
		eval.TrialRecord{Case: "keep-the-contract", Status: eval.TrialPassed},
		eval.TrialRecord{Case: "no-collateral-damage", Status: eval.TrialPassed})
	a := &app{}
	inspect := captureStdout(t, func() {
		if code, err := a.cmdEval([]string{"inspect", "unmeasured"}); code != 0 || err != nil {
			t.Fatalf("inspect = %d, %v", code, err)
		}
	})
	for _, want := range []string{`Net code\s+not measured\n`, `Size measured\s+0/3 graded trials\n`, "needs the optional cloc tool"} {
		if !regexp.MustCompile(want).MatchString(inspect) {
			t.Errorf("unmeasured passing run hides %q:\n%s", want, inspect)
		}
	}
	comparison := captureStdout(t, func() {
		if code, err := a.cmdEval([]string{"compare", "measured", "unmeasured"}); code != 0 || err != nil {
			t.Fatalf("compare = %d, %v", code, err)
		}
	})
	for _, want := range []string{"-100.0 to +100.0 percentage points\n", "at least three repeats", "needs the optional cloc tool"} {
		if !strings.Contains(comparison, want) {
			t.Errorf("comparison hides measurement coverage %q:\n%s", want, comparison)
		}
	}
	// One run measured one of its three graded trials and the other none: each figure sits in its own
	// run's column, and an unmeasured run says so instead of showing a size.
	for _, row := range []string{`Net code\s+\+4 \(10→14 lines\)\s+not measured`, `Size measured\s+1/3 graded trials\s+0/3 graded trials`} {
		if !regexp.MustCompile(row).MatchString(comparison) {
			t.Errorf("comparison lacks the row %q:\n%s", row, comparison)
		}
	}
}

func TestEvalComparisonReportsOnlyFullyMatchedEffects(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := evalStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	writeRun := func(id string, after, partial, multiple bool) {
		t.Helper()
		configs := []eval.RunConfig{{Label: "codex", Fingerprint: "abcdef", Build: "test"}}
		if multiple {
			configs = append(configs, eval.RunConfig{Label: "claude"})
		}
		store, err := eval.CreateRun(root, eval.RunRecord{
			ID: id, Suite: "comparison", Workload: "frozen", Repeat: 3,
			Cases: []string{"a", "b", "c"}, Configs: configs,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []string{"a", "b", "c"} {
			for rep := range 3 {
				if partial && c == "b" && rep == 2 {
					continue
				}
				status := eval.TrialFailed
				if c == "a" || after && c == "b" {
					status = eval.TrialPassed
				}
				if err := store.WriteTrial(eval.TrialRecord{Case: c, Repetition: rep, Status: status}); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Comparison must rebuild coverage rather than trusting these deliberately empty totals.
		if err := store.Seal(eval.RunSummary{}); err != nil {
			t.Fatal(err)
		}
	}
	writeRun("before", false, false, false)
	for _, tc := range []struct {
		name              string
		partial, multiple bool
		want, absent      []string
	}{
		{"complete", false, false,
			[]string{`Pairs graded\s+9/9 \(3 cases × 3 repeats\)\n`, `Passed\s+3/9\s+6/9\n`, `Graded\s+9/9\s+9/9\n`, `Change\s+\+33\.3 percentage points\n`, `95% range\s+-30\.7 to \+97\.4 percentage points\n`, `b\s+0/3 passed\s+3/3 passed\s+\+100\.0 points\n`}, []string{"at least three repeats"}},
		{"partial", true, false,
			[]string{`Pairs graded\s+8/9 \(3 cases × 3 repeats\)\n`, `Passed\s+3/9\s+5/9\n`, `Pending\s+0\s+1\n`, `Change\s+unavailable until every pair is graded\n`, `b\s+0/3 passed\s+2/3 passed, 1 pending\s+unavailable \(2/3 pairs graded\)\n`}, []string{"95% range", "percentage points"}},
		{"multiple", false, true,
			[]string{"one configuration per run", `Passed\s+3/9\s+6/18\n`, `Graded\s+9/9\s+9/18\n`, `Pending\s+0\s+9\n`, `Case\s+Before\s+After\n`}, []string{"Pass rate, after", "95% range", "Pairs graded", "points"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeRun(tc.name, true, tc.partial, tc.multiple)
			out := captureStdout(t, func() {
				if code, err := (&app{}).cmdEval([]string{"compare", "before", tc.name}); code != 0 || err != nil {
					t.Fatalf("compare = %d, %v", code, err)
				}
			})
			// Each want is a pattern: a table row is matched cell by cell, in its columns' order.
			for _, want := range tc.want {
				if !regexp.MustCompile(want).MatchString(out) {
					t.Errorf("comparison missing %q:\n%s", want, out)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(out, absent) {
					t.Errorf("comparison claims unsupported %q:\n%s", absent, out)
				}
			}
		})
	}
}

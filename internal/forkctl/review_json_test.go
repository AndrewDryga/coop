package forkctl

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
)

type reviewJSONForTest struct {
	Version  int    `json:"version"`
	Fork     string `json:"fork"`
	Into     string `json:"into"`
	Isolated bool   `json:"isolated"`
	Commits  []struct {
		ID      string `json:"id"`
		Subject string `json:"subject"`
	} `json:"commits"`
	Insertions int `json:"insertions"`
	Deletions  int `json:"deletions"`
	Files      []struct {
		Status     string `json:"status"`
		Path       string `json:"path"`
		Group      string `json:"group"`
		Insertions *int   `json:"insertions"`
		Deletions  *int   `json:"deletions"`
	} `json:"files"`
	Uncommitted bool `json:"uncommitted"`
	Checks      struct {
		Configured bool            `json:"configured"`
		State      string          `json:"state"`
		List       []checkJSONTest `json:"list"`
	} `json:"checks"`
	Diff *string `json:"diff"`
}

// checkJSONTest is one check of the review's checks, as a program reads it: a missing field stays
// nil, so a test tells it from a zero.
type checkJSONTest struct {
	Name            *string `json:"name"`
	Command         string  `json:"command"`
	State           string  `json:"state"`
	ExitCode        *int    `json:"exit_code"`
	DurationMS      *int64  `json:"duration_ms"`
	Output          string  `json:"output"`
	OutputTruncated bool    `json:"output_truncated"`
}

// coop fork review --json prints the review as one JSON document and nothing else on stdout: the
// commits, the files with their counts and group, the checks as coop resolves them with what they
// printed, and the diff unless --stat. Its exit code is the text review's.
func TestForkReviewJSON(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	for _, tc := range []struct {
		name     string
		args     []string
		green    bool
		conflict bool
		wantCode int
		state    string
	}{
		{name: "passed with the diff", args: []string{"perf", "--json", "--gate"}, green: true, state: "passed"},
		{name: "failed", args: []string{"perf", "--json", "--gate", "--stat"}, wantCode: 1, state: "failed"},
		{name: "conflict", args: []string{"perf", "--json", "--gate", "--stat"}, conflict: true, wantCode: 1, state: "conflict"},
		{name: "not run", args: []string{"perf", "--json", "--stat"}, state: "not_run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := setupReviewGateFork(t, tc.conflict)
			t.Setenv("TMPDIR", t.TempDir())
			c := &Control{
				cfg: &config.Config{RepoOverride: repo, BaseImage: "gate-image", Gate: []string{"make", "check"}},
				rt:  runtime.Runtime{Name: "true"},
				checkExit: func(_ string, _ gateCheck, output io.Writer) (int, error) {
					// What the check prints reaches the writer the box would be given.
					fmt.Fprintf(output, "go test ./...\n%s\n", map[bool]string{true: "ok  pkg", false: "--- FAIL: TestX"}[tc.green])
					return map[bool]int{true: 0, false: 1}[tc.green], nil
				},
			}
			var code int
			var err error
			stderr := captureStderr(t, func() {
				out := captureStdout(t, func() { code, err = c.ForkReview(tc.args) })
				var got reviewJSONForTest
				if decodeErr := json.Unmarshal([]byte(out), &got); decodeErr != nil {
					t.Fatalf("stdout is not one JSON document: %v\n%s", decodeErr, out)
				}
				if got.Version != 2 || got.Fork != "perf" || got.Into != "main" || got.Isolated {
					t.Errorf("header = %+v", got)
				}
				if got.Checks.State != tc.state || !got.Checks.Configured || len(got.Checks.List) != 1 {
					t.Fatalf("checks = %+v, want state %s and the one resolved check", got.Checks, tc.state)
				}
				// The one-command form is one check with no name.
				check := got.Checks.List[0]
				ran := tc.state == "passed" || tc.state == "failed"
				wantState := map[bool]string{true: tc.state, false: "not_run"}[ran]
				if check.Name != nil || check.Command != "make check" || check.State != wantState {
					t.Errorf("check = %+v, want make check, unnamed, %s", check, wantState)
				}
				if ran != (check.ExitCode != nil && check.DurationMS != nil) || ran != strings.Contains(check.Output, "go test ./...") {
					t.Errorf("check output = %q, exit code %v (ran: %v)", check.Output, check.ExitCode, ran)
				}
				if len(got.Commits) != 1 || got.Commits[0].Subject != "fork work" || len(got.Commits[0].ID) != 40 {
					t.Errorf("commits = %+v, want the fork's own commit", got.Commits)
				}
				if !tc.conflict {
					if len(got.Files) != 1 || got.Files[0].Status != "A" || got.Files[0].Path != "fork.txt" || got.Files[0].Group != "code" ||
						got.Files[0].Insertions == nil || *got.Files[0].Insertions != 1 || *got.Files[0].Deletions != 0 || got.Insertions != 1 {
						t.Errorf("files = %+v", got.Files)
					}
				}
				wantDiff := !strings.Contains(strings.Join(tc.args, " "), "--stat")
				if wantDiff != (got.Diff != nil) || wantDiff && !strings.Contains(*got.Diff, "+fork") {
					t.Errorf("diff = %v, want it present: %v", got.Diff, wantDiff)
				}
			})
			if err != nil || code != tc.wantCode {
				t.Fatalf("ForkReview = (%d, %v), want (%d, nil)", code, err, tc.wantCode)
			}
			if (tc.state == "passed") != strings.Contains(stderr, "ok  pkg") {
				t.Errorf("the checks' output was not copied to stderr as it ran:\n%s", stderr)
			}
		})
	}
}

// --json is for a program; --tool and --open hand the review to a person's tools.
func TestForkReviewJSONRefusesTheInteractiveOptions(t *testing.T) {
	repo, _ := setupReviewGateFork(t, false)
	c := &Control{cfg: &config.Config{RepoOverride: repo}}
	for _, flag := range []string{"--tool", "--open"} {
		out, code, err := reviewCommandOutput(t, c, "perf", "--json", flag)
		if code != 2 || err == nil || !strings.Contains(err.Error(), "--json") || out != "" {
			t.Errorf("review --json %s = (%d, %v, %q), want a usage error and no output", flag, code, err, out)
		}
	}
}

// An isolated fork whose checks fail still prints its review: the checks failing is what the review
// reports, so the program reading it gets a document and exit code 1. The text review keeps its
// refusal.
func TestIsolatedForkReviewJSONReportsFailedChecks(t *testing.T) {
	_, ws, identity, c := isolatedTestFork(t)
	isolatedTestCommit(t, ws, "new.txt", "incoming\n")
	c.cfg.BaseImage, c.cfg.Gate = "gate-image", []string{"make", "check"}
	c.rt = runtime.Runtime{Name: "true"}
	c.checkExit = func(_ string, _ gateCheck, output io.Writer) (int, error) {
		if output != nil { // only --json captures the checks' output
			fmt.Fprintln(output, "--- FAIL: TestIncoming")
		}
		return 1, nil
	}
	var code int
	var err error
	out := captureStdout(t, func() {
		captureStderr(t, func() { code, err = c.ForkReview([]string{identity.Name, "--json", "--gate", "--stat"}) })
	})
	if code != 1 || err != nil {
		t.Fatalf("review --json --gate = (%d, %v), want (1, nil)\n%s", code, err, out)
	}
	var got reviewJSONForTest
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, out)
	}
	if !got.Isolated || got.Checks.State != "failed" || len(got.Checks.List) != 1 || got.Checks.List[0].State != "failed" ||
		!strings.Contains(got.Checks.List[0].Output, "--- FAIL: TestIncoming") || len(got.Files) != 1 || got.Files[0].Path != "new.txt" {
		t.Errorf("isolated review = %+v", got)
	}
	// The run is the fork's last check run, kept outside the fork, with the fork's saved commit.
	last, err := readLastChecks(c.cfg.RepoOverride, identity.Name)
	if err != nil || last == nil || last.Kind != "review" || last.State != "failed" || last.Commit != forkspace.GitOut(ws, "rev-parse", "HEAD") ||
		len(last.List) != 1 || last.List[0].State != "failed" || last.List[0].Output != "" {
		t.Errorf("last check run = %+v, %v", last, err)
	}
	captureStdout(t, func() {
		captureStderr(t, func() { code, err = c.ForkReview([]string{identity.Name, "--gate", "--stat"}) })
	})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "isolated candidate gate failed") {
		t.Errorf("text review with failing checks = (%d, %v), want the existing refusal", code, err)
	}
}

// A person deciding whether to merge or discard a fork needs to see which files its commits
// leave out, not only that some exist.
func TestForkReviewJSONListsUncommittedFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, ws := setupReviewGateFork(t, false)
	t.Setenv("TMPDIR", t.TempDir())
	review := func() (doc struct {
		Uncommitted bool                    `json:"uncommitted"`
		Files       []reviewJSONUncommitted `json:"uncommitted_files"`
		Truncated   bool                    `json:"uncommitted_truncated"`
	}) {
		c := &Control{cfg: &config.Config{RepoOverride: repo, BaseImage: "gate-image"}, rt: runtime.Runtime{Name: "true"}}
		out := captureStdout(t, func() {
			if code, err := c.ForkReview([]string{"perf", "--json", "--stat"}); code != 0 || err != nil {
				t.Fatalf("ForkReview = (%d, %v)", code, err)
			}
		})
		if !strings.Contains(out, `"uncommitted_files": [`) {
			t.Fatalf("uncommitted_files is not a list:\n%s", out)
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	if doc := review(); doc.Uncommitted || len(doc.Files) != 0 {
		t.Errorf("clean fork = %+v", doc)
	}
	for name, text := range map[string]string{"fork.txt": "changed\n", "staged.txt": "new\n", "loose.txt": "new\n"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, ws, "add", "staged.txt")
	doc := review()
	want := []reviewJSONUncommitted{{"M", "fork.txt"}, {"A", "staged.txt"}, {"??", "loose.txt"}}
	if !doc.Uncommitted || doc.Truncated || !reflect.DeepEqual(doc.Files, want) {
		t.Errorf("uncommitted files = %+v, want %+v", doc, want)
	}

	var many strings.Builder
	for i := 0; i < uncommittedFilesMax+5; i++ {
		fmt.Fprintf(&many, "?? f%d\n", i)
	}
	if files, truncated := uncommittedFiles(many.String()); len(files) != uncommittedFilesMax || !truncated {
		t.Errorf("a long list kept %d entries, truncated=%v", len(files), truncated)
	}
}

func TestForkReviewJSONIncludesOnlyCompletedSteps(t *testing.T) {
	item := tasks.Item{ID: "one", Title: "projection", Dir: t.TempDir(),
		Subtasks: []bool{true, false, true}, SubtaskLabels: []string{"Added a shortcut", "Deferred", "Checked the menu"}}
	got := reviewedTask(tasks.ForkReviewedTask{Item: item, Title: "Open Review from the keyboard"})
	if got.Title != "Open Review from the keyboard" || !reflect.DeepEqual(got.Completed, []string{"Added a shortcut", "Checked the menu"}) {
		t.Fatalf("unexpected task summary: %+v", got)
	}
}

// The review JSON's readers parse the diff's text, so a fork's own Git settings must not reshape it.
func TestReviewDiffArgsPinPatchShape(t *testing.T) {
	args := strings.Join(reviewDiffArgs("a..b"), " ")
	for _, want := range []string{"--src-prefix=a/", "--dst-prefix=b/", "-c diff.suppressBlankEmpty=false", "-c log.showSignature=false", "--no-ext-diff"} {
		if !strings.Contains(args, want) {
			t.Errorf("review diff command %q lacks %q", args, want)
		}
	}
	if !strings.HasSuffix(args, " a..b") {
		t.Errorf("review diff command %q does not end with its range", args)
	}
}

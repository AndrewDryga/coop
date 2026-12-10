package forkctl

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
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
		Configured bool   `json:"configured"`
		Command    string `json:"command"`
		State      string `json:"state"`
		Output     string `json:"output"`
	} `json:"checks"`
	Diff *string `json:"diff"`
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
			var c *Control
			c = &Control{
				cfg: &config.Config{RepoOverride: repo, BaseImage: "gate-image", Gate: []string{"make", "check"}},
				rt:  runtime.Runtime{Name: "true"},
				gateOK: func(_, _, _ string) bool {
					// What the checks print reaches the writer the box would be given.
					fmt.Fprintf(c.gateOutput, "go test ./...\n%s\n", map[bool]string{true: "ok  pkg", false: "--- FAIL: TestX"}[tc.green])
					return tc.green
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
				if got.Version != 1 || got.Fork != "perf" || got.Into != "main" || got.Isolated {
					t.Errorf("header = %+v", got)
				}
				if got.Checks.State != tc.state || !got.Checks.Configured || got.Checks.Command != "make check" {
					t.Errorf("checks = %+v, want state %s and the resolved command", got.Checks, tc.state)
				}
				if ran := tc.state == "passed" || tc.state == "failed"; ran != strings.Contains(got.Checks.Output, "go test ./...") {
					t.Errorf("checks output = %q (ran: %v)", got.Checks.Output, ran)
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
	c.gateOK = func(string, string, string) bool {
		if c.gateOutput != nil { // only --json captures the checks' output
			fmt.Fprintln(c.gateOutput, "--- FAIL: TestIncoming")
		}
		return false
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
	if !got.Isolated || got.Checks.State != "failed" || !strings.Contains(got.Checks.Output, "--- FAIL: TestIncoming") || len(got.Files) != 1 || got.Files[0].Path != "new.txt" {
		t.Errorf("isolated review = %+v", got)
	}
	captureStdout(t, func() {
		captureStderr(t, func() { code, err = c.ForkReview([]string{identity.Name, "--gate", "--stat"}) })
	})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "isolated candidate gate failed") {
		t.Errorf("text review with failing checks = (%d, %v), want the existing refusal", code, err)
	}
}

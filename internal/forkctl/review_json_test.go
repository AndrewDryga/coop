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
		fmt.Fprintf(&many, "? f%d\x00", i)
	}
	if changes := localStatus(many.String(), true, localReviewPaths); len(changes.files) != uncommittedFilesMax || !changes.truncated {
		t.Errorf("a long list kept %d entries, truncated=%v", len(changes.files), changes.truncated)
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

// Local commands belong to the folder where a person might run them.
// Ignored inputs should never make a clean fork dirty or change its diff.
func TestForkLocalFilesStaySeparateFromTheMerge(t *testing.T) {
	for _, kind := range []string{"ordinary", "isolated"} {
		t.Run(kind, func(t *testing.T) {
			var ws, name string
			var c *Control
			if kind == "ordinary" {
				repo, dir := setupReviewGateFork(t, false)
				ws, name = dir, "perf"
				c = &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			} else {
				_, dir, id, control := isolatedTestFork(t)
				ws, name, c = dir, id.Name, control
				isolatedTestCommit(t, ws, "new.txt", "incoming\n")
			}
			write := func(path, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(ws, path), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			write(".gitignore", "Makefile\nvendor/\n")
			const base = `{"dependencies":{"p":"1"}}`
			write("package.json", base)
			git(t, ws, "add", ".gitignore", "package.json")
			git(t, ws, "commit", "-qm", "Project setup")
			run := func(flags ...string) string {
				t.Helper()
				out, code, err := reviewCommandOutput(t, c, append([]string{name, "--stat"}, flags...)...)
				if err != nil || code != 0 {
					t.Fatalf("review %s: (%d, %v) %s", kind, code, err, out)
				}
				return out
			}
			review := func() reviewJSON {
				t.Helper()
				var doc reviewJSON
				if err := json.Unmarshal([]byte(run("--json")), &doc); err != nil {
					t.Fatal(err)
				}
				return doc
			}
			clean := review()
			if len(clean.Attention.Local) != 0 || clean.Uncommitted {
				t.Fatalf("clean review = %+v", clean)
			}
			write("Makefile", "test:\n\t@true\n")
			if err := os.Mkdir(filepath.Join(ws, "vendor"), 0755); err != nil {
				t.Fatal(err)
			}
			write("vendor/build.rs", "fn main() {}\n")
			ignored := review()
			if ignored.Uncommitted || len(ignored.UncommittedFiles) != 0 || len(ignored.Attention.Local) != 1 || ignored.Attention.Local[0].Path != "Makefile" {
				t.Fatalf("ignored files = %+v, %v", ignored.Attention, ignored.UncommittedFiles)
			}
			write("package.json", `{"dependencies":{"p":"2"}}`)
			if got := review(); !got.Uncommitted || len(got.Attention.Local) != 1 {
				t.Fatalf("dependency bump = %+v", got.Attention)
			}
			write("package.json", `{"scripts":{"test":"go test ./..."}}`)
			git(t, ws, "add", "package.json")
			write("package.json", base)
			got := review()
			if !got.Uncommitted || len(got.Attention.Local) != 2 || got.Attention.Local[1].Path != "package.json" || got.Attention.Local[1].When == "" ||
				!reflect.DeepEqual(got.Files, clean.Files) || !reflect.DeepEqual(got.Attention.MergeBlocked, clean.Attention.MergeBlocked) ||
				!reflect.DeepEqual(got.Attention.Review, clean.Attention.Review) {
				t.Fatalf("staged file = %+v, files = %+v", got.Attention, got.Files)
			}
			if out := run(); !strings.Contains(out, "excluded from this merge") || !strings.Contains(out, "Makefile") || !strings.Contains(out, "npm scripts") {
				t.Errorf("missing local work from text: %s", out)
			}
			write(".devcontainer.json", "{}")
			withSetup := review()
			if len(withSetup.Attention.Local) != 3 || withSetup.Attention.Local[0].Path != ".devcontainer.json" ||
				withSetup.Attention.Local[0].When != "dev container setup" || !reflect.DeepEqual(withSetup.Files, clean.Files) ||
				!reflect.DeepEqual(withSetup.Attention.MergeBlocked, clean.Attention.MergeBlocked) {
				t.Fatalf("local dev container settings = %+v", withSetup.Attention)
			}
		})
	}
}

func TestLocalFileLimitsDoNotHideDirtyState(t *testing.T) {
	t.Run("display and comparison limits are independent", func(t *testing.T) {
		out := strings.Repeat("? file\x00", uncommittedFilesMax+1) + "! Makefile\x00"
		c := localStatus(out, true, localReviewPaths)
		if !c.truncated || c.incomplete || c.changes[len(c.changes)-1].Path != "Makefile" {
			t.Fatalf("display truncated = %v, incomplete = %v, paths = %d", c.truncated, c.incomplete, len(c.changes))
		}
		out = strings.Repeat("! build.rs\x00", localReviewPaths+1) + "? new.txt\x00"
		c = localStatus(out, true, localReviewPaths)
		if c.truncated || !c.incomplete || len(c.changes) != localReviewPaths || len(c.files) != 1 || c.files[0].Path != "new.txt" {
			t.Fatalf("display truncated = %v, incomplete = %v, paths = %d, files = %v", c.truncated, c.incomplete, len(c.changes), c.files)
		}
	})
	t.Run("manifest reads and advisory rows", func(t *testing.T) {
		repo, ws := setupReviewGateFork(t, false)
		for i := range localReviewRows + 1 {
			dir := filepath.Join(ws, fmt.Sprint(i))
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		r, err := reviewLocalFiles(repo, ws, false)
		if err != nil || !r.incomplete || len(r.runs) != 0 || !r.truncated {
			t.Fatalf("manifest limit gave %d results, partial = %v, truncated = %v, err = %v", len(r.runs), r.incomplete, r.truncated, err)
		}
		for i := range localReviewRows + 1 {
			if err := os.WriteFile(filepath.Join(ws, fmt.Sprint(i), "Makefile"), []byte("all:\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		r, err = reviewLocalFiles(repo, ws, false)
		if err != nil || !r.incomplete || len(r.runs) != localReviewRows {
			t.Fatalf("advisory limit gave %d results, partial = %v, err = %v", len(r.runs), r.incomplete, err)
		}
	})
}

func TestLocalFileReviewKeepsTheForksHookFolderAndRename(t *testing.T) {
	repo, ws := setupReviewGateFork(t, false)
	git(t, ws, "config", "core.hooksPath", "my hooks")
	if err := os.Mkdir(filepath.Join(ws, "my hooks"), 0755); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "mv", "fork.txt", "my hooks/pre-commit")
	r, err := reviewLocalFiles(repo, ws, false)
	if err != nil || len(r.runs) != 1 || r.runs[0].Path != "my hooks/pre-commit" || len(r.files) != 1 || r.files[0].Status != "R" || r.files[0].Path != "fork.txt -> my hooks/pre-commit" {
		t.Fatalf("local review = %+v, %v", r, err)
	}
}

func TestLocalReviewShowsAssumedScript(t *testing.T) {
	repo, ws := setupReviewGateFork(t, false)
	file := filepath.Join(ws, "package.json")
	if err := os.WriteFile(file, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	git(t, ws, "add", "package.json")
	git(t, ws, "commit", "-qm", "base")
	git(t, ws, "update-index", "--assume-unchanged", "package.json")
	if err := os.WriteFile(file, []byte(`{"scripts":{"test":"node test"}}`), 0644); err != nil {
		t.Fatal(err)
	}
	r, err := reviewLocalFiles(repo, ws, false)
	if err != nil || len(r.runs) != 1 || r.runs[0].Path != "package.json" {
		t.Fatalf("script omitted: %+v, %v", r, err)
	}
}

func TestForkReviewBlob(t *testing.T) {
	for _, isolated := range []bool{false, true} {
		t.Run(fmt.Sprintf("isolated=%t", isolated), func(t *testing.T) {
			var repo, ws string
			var c *Control
			name := "perf"
			if isolated {
				var id forkspace.Identity
				repo, ws, id, c = isolatedTestFork(t)
				name = id.Name
			} else {
				repo, ws = setupReviewGateFork(t, false)
				c = &Control{cfg: &config.Config{RepoOverride: repo}}
			}
			const content = "committed\x00bytes\n"
			commit := isolatedTestCommit(t, ws, "preview.png", content)
			object, err := observed(ws, "rev-parse", "HEAD:preview.png")
			if err != nil {
				t.Fatal(err)
			}
			writeTaskFile(t, filepath.Join(ws, "preview.png"), "working files differ")
			jsonBody, code, err := reviewCommandOutput(t, c, name, "--json")
			if err != nil || code != 0 || !strings.Contains(jsonBody, ".."+object) {
				t.Fatalf("missing full ID in review: %d %v %s", code, err, jsonBody)
			}
			out, code, err := reviewCommandOutput(t, c, name, "--blob", object)
			if err != nil || code != 0 || out != content {
				t.Fatalf("blob = %q, %d, %v", out, code, err)
			}
			diff := captureStdout(t, func() { code, err = c.ReadForkObject(name, "commit", commit) })
			if code != 0 || err != nil || !strings.Contains(diff, ".."+object) {
				t.Fatalf("commit = %q, %d, %v", diff, code, err)
			}
			base, err := observed(repo, "rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{name, "--blob", base}, {name, "--blob", "HEAD:preview.png"}, {name, "--blob", object, "--json"}, {name, "--blob"}} {
				if got, code, err := reviewCommandOutput(t, c, args...); code == 0 || err == nil || got != "" {
					t.Fatalf("unexpected output for %v: %q %v", args, got, err)
				}
			}
		})
	}
}

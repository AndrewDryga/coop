package forkctl

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
)

// A merge reads its checks from the parent's working tree. It refuses a checkout with uncommitted
// changes, but an index flag (skip-worktree, assume-unchanged) hides an edit to .agent/project.yaml
// from that check, and the edit then decides what the merge must pass. The merge still runs, and
// says in one line that its checks are not the last commit's. Checks that run the committed
// commands add no line.
func TestForkMergeSaysWhenItsChecksAreNotTheCommittedOnes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed string // the project file in the parent's last commit; "" for none
		edited    string // the same file in the working tree; "" leaves it as committed
		removed   bool   // the working tree has no project file
		want      string // the progress the merge prints for its checks
		ran       []string
	}{
		{name: "weakened", committed: "gate: make check\n", edited: "gate: \"true\"\n", ran: []string{"true"},
			want: "Running project checks\n  Differs from the last commit, which runs: make check\n  Running: true\n"},
		{name: "one named check dropped", committed: "gate:\n  test: go test ./...\n  lint: make lint\n", edited: "gate:\n  lint: make lint\n", ran: []string{"make lint"},
			want: "Running project checks\n  Differs from the last commit, which runs: go test ./... && make lint\n  Running lint: make lint\n"},
		// A project that keeps its project file out of Git has no committed copy to differ from.
		{name: "project file not in the last commit", edited: "gate: make check\n", ran: []string{"make check"},
			want: "Running project checks\n  Running: make check\n"},
		{name: "added to a committed file with none", committed: "serve: {}\n", edited: "gate: make check\n", ran: []string{"make check"},
			want: "Running project checks\n  Differs from the last commit, which runs no checks\n  Running: make check\n"},
		{name: "only a check's name changed", committed: "gate:\n  test: go test ./...\n", edited: "gate:\n  unit: go test ./...\n", ran: []string{"go test ./..."},
			want: "Running project checks\n  Running unit: go test ./...\n"},
		{name: "one command given a name", committed: "gate: make check\n", edited: "gate:\n  all: make check\n", ran: []string{"make check"},
			want: "Running project checks\n  Running all: make check\n"},
		{name: "removed", committed: "gate: make check\n", removed: true,
			want: "No project checks to run. The last commit runs: make check\n"},
		{name: "emptied", committed: "gate: make check\n", edited: "serve: {}\n",
			want: "No project checks to run. The last commit runs: make check\n"},
		{name: "as committed", committed: "gate: make check\n", ran: []string{"make check"},
			want: "Running project checks\n  Running: make check\n"},
		{name: "another setting edited", committed: "gate: make check\n", edited: "gate: make check\nbox:\n  memory: 4g\n", ran: []string{"make check"},
			want: "Running project checks\n  Running: make check\n"},
		{name: "no checks at all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo := initRepo(t)
			file := filepath.Join(repo, project.File)
			if tc.committed != "" {
				writeTaskFile(t, file, tc.committed)
				git(t, repo, "add", project.File)
				git(t, repo, "commit", "-qm", "configure the checks")
			}
			setupMergeFork(t, repo, "perf")
			if tc.committed != "" && (tc.edited != "" || tc.removed) {
				git(t, repo, "update-index", "--skip-worktree", project.File)
			}
			if tc.edited != "" {
				writeTaskFile(t, file, tc.edited)
			}
			if tc.removed {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
			boxes := &checkBoxes{}
			c := namedChecksControl(repo, boxes)
			var code int
			var err error
			stderr := captureStderr(t, func() { code, err = c.ForkMerge([]string{"perf", "--yes"}) })
			if code != 0 || err != nil {
				t.Fatalf("merge = (%d, %v), want it merged\n%s", code, err, stderr)
			}
			if _, statErr := os.Stat(filepath.Join(repo, "perf.txt")); statErr != nil {
				t.Errorf("the merge did not land: %v", statErr)
			}
			if strings.Join(boxes.ran, "\n") != strings.Join(tc.ran, "\n") {
				t.Errorf("checks ran %q, want %q", boxes.ran, tc.ran)
			}
			if tc.want == "" {
				if strings.Contains(stderr, "last commit") || strings.Contains(stderr, "project checks") {
					t.Errorf("a merge with no checks anywhere printed a checks line:\n%s", stderr)
				}
				return
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("progress lacks %q:\n%s", tc.want, stderr)
			}
			if !strings.Contains(tc.want, "last commit") && strings.Contains(stderr, "last commit") {
				t.Errorf("checks that run the committed commands were called different:\n%s", stderr)
			}
		})
	}
}

// An explicit COOP_GATE is the person's own setting and replaces the file's checks, in the last
// commit as in the working tree, so the file's uncommitted edit prints nothing.
func TestExplicitGateIsNotComparedWithTheCommittedFile(t *testing.T) {
	repo := initRepo(t)
	writeTaskFile(t, filepath.Join(repo, project.File), "gate: make check\n")
	git(t, repo, "add", project.File)
	git(t, repo, "commit", "-qm", "configure the checks")
	writeTaskFile(t, filepath.Join(repo, project.File), "gate: \"true\"\n")
	conf := filepath.Join(t.TempDir(), "coop.conf")
	if err := os.WriteFile(conf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_CONF", conf)
	t.Setenv("COOP_GATE", "make mine")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	c := &Control{cfg: cfg}
	checks, err := c.gateFor(repo)
	if err != nil || len(checks) != 1 || strings.Join(checks[0].command, " ") != "make mine" {
		t.Fatalf("gate = %v, %v", checks, err)
	}
	if out := captureStderr(t, func() { c.noteUncommittedGate(repo, checks) }); out != "" {
		t.Errorf("an explicit gate printed %q", out)
	}
}

// An isolated fork's merge refuses a checkout that differs from its last commit, files hidden by an
// index flag included, so its checks are always the committed ones and it never compares them.
// Its resumed merge passes no image though the project still has checks (isolated_commands.go),
// which must not read as "No project checks to run".
func TestIsolatedMergeNeverComparesItsChecksWithTheLastCommit(t *testing.T) {
	for _, img := range []string{"", "gate-image"} {
		t.Run("image "+strconv.Quote(img), func(t *testing.T) {
			repo := initRepo(t)
			writeTaskFile(t, filepath.Join(repo, project.File), "gate: make check\n")
			git(t, repo, "add", "-A")
			git(t, repo, "commit", "-qm", "configure the checks")
			repo, ws, _, c := isolatedTestForkFromRepo(t, repo)
			isolatedTestCommit(t, ws, "new.txt", "candidate\n")
			boxes := &checkBoxes{}
			c.checkExit = boxes.exit
			var err error
			stderr := captureStderr(t, func() { _, err = c.mergeOne(repo, fixtureGate(t, c, repo, img), "isolated", false) })
			if err != nil || (img != "") != (len(boxes.ran) == 1) {
				t.Fatalf("isolated merge = %v, checks ran %q\n%s", err, boxes.ran, stderr)
			}
			if strings.Contains(stderr, "last commit") || strings.Contains(stderr, "No project checks") {
				t.Errorf("an isolated merge compared its checks with the last commit:\n%s", stderr)
			}
		})
	}
}

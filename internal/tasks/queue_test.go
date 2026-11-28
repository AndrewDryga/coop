package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestAggregateReleasePreservesSandboxOwner(t *testing.T) {
	t.Setenv(TestLeaseAuthorityRootEnv, t.TempDir())
	repo := t.TempDir()
	rels := []string{"a/.agent/tasks", "b/.agent/tasks"}
	root := filepath.Join(repo, rels[1])
	taskForLease(t, root, StateTodo, "assigned")
	workspace, identity := testAssignmentFork(t, repo, "release-test")
	assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
		BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
	})
	if err != nil || assignment.Outcome != ForkAssignmentSelected {
		t.Fatalf("assign fixture: %+v, %v", assignment, err)
	}
	if err := assignment.Lease.Release(); err != nil {
		t.Fatal(err)
	}
	before := removalSnapshot(t, repo)
	authority := os.Getenv(TestLeaseAuthorityRootEnv)
	authorityBefore := removalSnapshot(t, authority)
	code, err := CmdTasks(Host{}, &config.Config{RepoOverride: repo, TasksFiles: rels}, []string{"release", "assigned"})
	if code != 1 || !errors.Is(err, ErrTaskSandboxOwned) {
		t.Errorf("aggregate release=%d, %v; want sandbox ownership refusal", code, err)
	}
	assertRemovalSnapshot(t, repo, before)
	assertRemovalSnapshot(t, authority, authorityBefore)
}

// TestTaskQueuesMonorepo: with no --tasks/COOP_TASKS, TaskQueues derives the queue set from
// .agent/project.yaml — a monorepo's subproject queues — while an explicit override still wins.
func TestTaskQueuesMonorepo(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("subprojects:\n  - runner\n  - packs\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := TaskQueues(&config.Config{}, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join("runner", ".agent", "tasks"), filepath.Join("packs", ".agent", "tasks")}
	if !slices.Equal(got, want) {
		t.Errorf("monorepo queues = %v, want %v", got, want)
	}

	// An explicit COOP_TASKS (cfg.TasksFiles) overrides project.yaml.
	got, _ = TaskQueues(&config.Config{TasksFiles: []string{".agent/tasks"}}, repo, nil)
	if !slices.Equal(got, []string{".agent/tasks"}) {
		t.Errorf("COOP_TASKS override = %v, want [.agent/tasks]", got)
	}

	// A single repo (no project.yaml) still defaults to .agent/tasks.
	got, _ = TaskQueues(&config.Config{}, t.TempDir(), nil)
	if !slices.Equal(got, []string{filepath.Join(".agent", "tasks")}) {
		t.Errorf("single-repo default = %v, want [.agent/tasks]", got)
	}
}

func TestExtractTasksFlags(t *testing.T) {
	flags, rest, err := ExtractTasksFlags("coop tasks", []string{"--tasks", "a", "list", "--tasks=b", "--debug"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(flags, []string{"a", "b"}) {
		t.Errorf("flags = %v, want [a b]", flags)
	}
	if !slices.Equal(rest, []string{"list", "--debug"}) {
		t.Errorf("rest = %v, want [list --debug]", rest)
	}

	// A leased command's own --tasks stays with that command.
	flags, rest, err = ExtractTasksFlags("coop tasks", []string{"lease", "x", "--tasks", "a", "--", "coop", "tasks", "--tasks", "b", "ls"})
	if err != nil || !slices.Equal(flags, []string{"a"}) || !slices.Equal(rest, []string{"lease", "x", "--", "coop", "tasks", "--tasks", "b", "ls"}) {
		t.Errorf("after -- = %v, %v, %v; want [a] and the command untouched", flags, rest, err)
	}

	// A value-bearing flag with no value is an error, not a silently-dropped flag.
	for _, bad := range [][]string{{"--tasks"}, {"list", "--tasks"}, {"--tasks="}, {"--tasks", "--debug"}} {
		_, _, err := ExtractTasksFlags("coop loop", bad)
		if want := `Missing value for "--tasks" in "coop loop"`; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ExtractTasksFlags(%v) = %v, want %q", bad, err, want)
		}
	}
}

// TestFlagValue covers the shared value-bearing-flag parser: both forms, and the missing-value
// cases (trailing flag, flag-as-value, empty =).
func TestFlagValue(t *testing.T) {
	ok := func(args []string, wantVal string, wantN int) {
		t.Helper()
		v, n, found, err := flagValue(args, 0, "--f")
		if !found || err != nil || v != wantVal || n != wantN {
			t.Errorf("flagValue(%v) = (%q,%d,%v,%v), want (%q,%d,true,nil)", args, v, n, found, err, wantVal, wantN)
		}
	}
	ok([]string{"--f", "x"}, "x", 2)
	ok([]string{"--f=x"}, "x", 1)
	for _, bad := range [][]string{{"--f"}, {"--f", "-g"}, {"--f="}} {
		if _, _, found, err := flagValue(bad, 0, "--f"); !found || err == nil {
			t.Errorf("flagValue(%v) should be found with an error", bad)
		}
	}
	if _, _, found, _ := flagValue([]string{"other"}, 0, "--f"); found {
		t.Error("flagValue should not match an unrelated token")
	}
}

func TestTaskQueues(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{TasksFiles: []string{".agent/tasks"}}

	// No flags → the configured default (.agent/tasks).
	if got, err := TaskQueues(cfg, repo, nil); err != nil || !slices.Equal(got, []string{".agent/tasks"}) {
		t.Fatalf("default = %v err %v", got, err)
	}
	// Relative flags → repo-relative, untouched (a monorepo's per-component trees).
	got, err := TaskQueues(cfg, repo, []string{"portal/.agent/tasks", "runner/.agent/tasks"})
	if err != nil || !slices.Equal(got, []string{"portal/.agent/tasks", "runner/.agent/tasks"}) {
		t.Fatalf("relative = %v err %v", got, err)
	}
	// An absolute path inside the repo is relativized.
	abs := filepath.Join(repo, "mcp", ".agent", "tasks")
	if got, err := TaskQueues(cfg, repo, []string{abs}); err != nil || !slices.Equal(got, []string{filepath.Join("mcp", ".agent", "tasks")}) {
		t.Fatalf("absolute = %v err %v", got, err)
	}
	// A path escaping the repo is rejected.
	if _, err := TaskQueues(cfg, repo, []string{"../outside/tasks"}); err == nil {
		t.Error("a path escaping the repo should error")
	}
	if _, err := TaskQueues(cfg, repo, []string{filepath.Join(t.TempDir(), ".agent", "tasks")}); err == nil {
		t.Error("an absolute path outside the repo should error")
	}

	// A COOP_REPO naming a link resolves to the folder it points to, and an absolute COOP_TASKS
	// written through that link, its queue not made yet, still names a queue inside that folder.
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	if got, err := TaskQueues(cfg, real, []string{filepath.Join(link, ".agent", "tasks")}); err != nil || !slices.Equal(got, []string{filepath.Join(".agent", "tasks")}) {
		t.Fatalf("absolute through a link = %v err %v", got, err)
	}
}

func TestTasksQueuesRejectsArguments(t *testing.T) {
	cfg := &config.Config{RepoOverride: t.TempDir(), TasksFiles: []string{".agent/tasks"}}
	for _, args := range [][]string{{"queues", "extra"}, {"queues", "--bogus"}, {"queues", "--held", "extra"}, {"queues", "--held", "--held"},
		{"queues", "--waiting", "extra"}, {"queues", "--held", "--waiting"}, {"queues", "--waiting", "--held"}} {
		code, err := CmdTasks(Host{}, cfg, args)
		var usage *ui.UsageError
		if code != 2 || !errors.As(err, &usage) {
			t.Errorf("CmdTasks(%v) = %d, %v; want usage error", args, code, err)
		}
	}
	// The two listings are one or the other. The refusal shows the usage, not the option typed.
	_, err := CmdTasks(Host{}, cfg, []string{"queues", "--held", "--waiting"})
	if got, want := refusal(t, err).Render(ui.Palette{}), "\n✗ Unexpected argument \"--waiting\" for \"coop tasks queues\"\n\n"+
		"  Usage: coop tasks queues [--held | --waiting]\n  Help:  coop help tasks queues\n"; got != want {
		t.Errorf("both listings:\n%s\nwant\n%s", got, want)
	}
	root := filepath.Join(cfg.RepoOverride, ".agent", "tasks")
	writeTaskFile(t, filepath.Join(root, StateInProgress, "free", "task.md"), "# Free\n")
	leased := taskForLease(t, root, StateInProgress, "leased")
	lease, _, err := TryTaskLease(root, leased, testLeaseOwner())
	if err != nil || lease == nil {
		t.Fatalf("lease = %v", err)
	}
	defer lease.Release()
	var code int
	out := captureStdout(t, func() { code, err = CmdTasks(Host{}, cfg, []string{"queues", "--held"}) })
	// The same spelling `coop tasks queues` gives the queue, which is the one the guard compares.
	want, err := filepath.EvalSymlinks(leased.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 || out != want+"\n" {
		t.Fatalf("queues --held = %d, %q; want only %s", code, out, want)
	}
}

// A nested member's full path is a mouthful (terraform/environments/va1); the last segment is
// what anyone reaches for. It resolves only when unambiguous — silently picking one of two
// same-named members would file work in the wrong queue.
func TestFindTaskProjectChoiceShorthand(t *testing.T) {
	choices := []taskProjectChoice{
		{Name: "root", Rel: ".agent/tasks"},
		{Name: "terraform/environments/va1", Rel: "terraform/environments/va1/.agent/tasks"},
		{Name: "portal", Rel: "portal/.agent/tasks"},
	}
	for _, tc := range []struct{ in, want string }{
		{"terraform/environments/va1", "terraform/environments/va1"}, // full path
		{"va1", "terraform/environments/va1"},                        // shorthand
		{"portal", "portal"},                                         // depth-1 is its own basename
		{"root", "root"},
	} {
		got, ok := findTaskProjectChoice(choices, tc.in)
		if !ok || got.Name != tc.want {
			t.Errorf("findTaskProjectChoice(%q) = (%q, %v), want %q", tc.in, got.Name, ok, tc.want)
		}
	}

	// Two members ending in the same segment: ambiguous, so it must NOT resolve — and the error
	// has to name both, or you cannot tell why your unambiguous-looking name was rejected.
	ambiguous := []taskProjectChoice{
		{Name: "root", Rel: ".agent/tasks"},
		{Name: "apps/web", Rel: "apps/web/.agent/tasks"},
		{Name: "site/web", Rel: "site/web/.agent/tasks"},
	}
	if got, ok := findTaskProjectChoice(ambiguous, "web"); ok {
		t.Errorf("ambiguous shorthand resolved to %q, want a refusal", got.Name)
	}
	err := taskProjectAddError("web", ambiguous)
	var refusal *ui.UsageError
	if !errors.As(err, &refusal) || refusal.Headline != `Project "web" matches 2 projects in "coop tasks add"` ||
		refusal.Cause != "It could be apps/web or site/web. Use the full path." {
		t.Errorf("ambiguity refusal = %#v, want the shared block naming both projects", err)
	}
}

package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ui"
)

// coop tasks ls filters by label, by text in the title or id, and by project, in every queue of an
// umbrella project and together with the state flags and --all. A filter shows every match, the
// archived tasks included, and a filter that matches nothing says what it looked for.
func TestTasksListFilters(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("subprojects:\n  - apps/web\n  - api\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	web, api := filepath.Join(repo, "apps", "web", TasksRoot), filepath.Join(repo, "api", TasksRoot)
	writeTaskFile(t, filepath.Join(web, StateTodo, "2026-01-01-login-retries", "task.md"), "---\nlabels: [cli, auth]\n---\n# Fix login retries\n")
	writeTaskFile(t, filepath.Join(web, StateTodo, "2026-01-02-dark-mode", "task.md"), "---\nlabels: [ui]\n---\n# Add dark mode\n")
	writeTaskFile(t, filepath.Join(api, StateBlocked, "2026-01-03-token-auth", "task.md"), "---\nlabels: [CLI]\n---\n# Rotate tokens\n")
	for i := range 30 { // an archive past the done cap: a filter still finds its oldest task
		writeTaskFile(t, filepath.Join(api, StateDone, fmt.Sprintf("2025-01-%02d-old", i+1), "task.md"), fmt.Sprintf("# Archived %d\n", i+1))
	}
	writeTaskFile(t, filepath.Join(api, StateDone, "2025-01-01-old", "task.md"), "---\nlabels: [auth]\n---\n# Old login work\n")
	cfg := &config.Config{RepoOverride: repo}
	ls := func(args ...string) (string, int, error) {
		var code int
		var err error
		out := captureStdout(t, func() { code, err = CmdTasks(Host{}, cfg, append([]string{"ls"}, args...)) })
		return out, code, err
	}
	for _, tc := range []struct {
		args       []string
		want, skip []string
	}{
		{[]string{"--label", "cli"}, []string{"Fix login retries", "Rotate tokens"}, []string{"Add dark mode", "Old login work"}},
		{[]string{"LOGIN"}, []string{"Fix login retries", "Old login work"}, []string{"Rotate tokens", "Archived 2"}},
		{[]string{"token-auth"}, []string{"Rotate tokens"}, []string{"Fix login retries"}}, // a part of the id
		{[]string{"login", "--label=auth", "--done"}, []string{"Old login work"}, []string{"Fix login retries"}},
		{[]string{"--project", "web", "login"}, []string{"Fix login retries"}, []string{"Old login work", "api/.agent/tasks"}},
		{[]string{"--project=api", "--all"}, []string{"Rotate tokens", "Archived 2"}, []string{"Fix login retries"}},
	} {
		out, code, err := ls(tc.args...)
		if code != 0 || err != nil {
			t.Errorf("ls %q = %d, %v", tc.args, code, err)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("ls %q lacks %q:\n%s", tc.args, w, out)
			}
		}
		for _, s := range tc.skip {
			if strings.Contains(out, s) {
				t.Errorf("ls %q shows %q:\n%s", tc.args, s, out)
			}
		}
	}
	// The command that shows the rest keeps the option that chose the queue.
	for _, tc := range []struct{ args []string }{{[]string{"--project", "api"}}, {[]string{"--tasks", "api/.agent/tasks"}}} {
		want := "See all: coop tasks ls " + strings.Join(tc.args, " ") + " --done --all"
		if out, _, _ := ls(tc.args...); !strings.Contains(out, want) {
			t.Errorf("ls %q lacks %q:\n%s", tc.args, want, out)
		}
	}
	if out, _, _ := ls("--blocked", "--label", "ui", "dark"); !strings.Contains(out, `No blocked tasks labeled ui matching "dark".`) {
		t.Errorf("a filter matching nothing should say what it looked for:\n%s", out)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--label"}, `"--label"`},
		{[]string{"--label", "a", "--label", "b"}, `"--label"`},
		{[]string{"one", "two"}, `"two"`},
		{[]string{"--project", "nope"}, `Unknown project "nope" for "coop tasks ls"`},
		{[]string{"--project", "web", "--tasks", "api/.agent/tasks"}, `"--project"`},
	} {
		if out, code, err := ls(tc.args...); code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
			t.Errorf("ls %q = %d, %v, printed %q; want a refusal naming %s", tc.args, code, err, out, tc.want)
		}
	}
	// A project with no subprojects has no --project to choose.
	single := t.TempDir()
	writeTaskFile(t, filepath.Join(single, TasksRoot, StateTodo, "2026-01-01-x", "task.md"), "# X\n")
	if _, err := CmdTasks(Host{}, &config.Config{RepoOverride: single}, []string{"ls", "--project", "web"}); err == nil || !strings.Contains(err.Error(), `No subprojects for "--project" in "coop tasks ls"`) {
		t.Errorf("--project without subprojects = %v", err)
	}
}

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
		v, n, found, err := ui.FlagValue(args, 0, "--f")
		if !found || err != nil || v != wantVal || n != wantN {
			t.Errorf("ui.FlagValue(%v) = (%q,%d,%v,%v), want (%q,%d,true,nil)", args, v, n, found, err, wantVal, wantN)
		}
	}
	ok([]string{"--f", "x"}, "x", 2)
	ok([]string{"--f=x"}, "x", 1)
	for _, bad := range [][]string{{"--f"}, {"--f", "-g"}, {"--f="}} {
		if _, _, found, err := ui.FlagValue(bad, 0, "--f"); !found || err == nil {
			t.Errorf("ui.FlagValue(%v) should be found with an error", bad)
		}
	}
	if _, _, found, _ := ui.FlagValue([]string{"other"}, 0, "--f"); found {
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

	// The project is named by its real path, and an absolute COOP_TASKS written through a link to
	// it, its queue not made yet, still names a queue inside that folder.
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
	err := taskProjectError("coop tasks add", "web", ambiguous)
	var refusal *ui.UsageError
	if !errors.As(err, &refusal) || refusal.Headline != `Project "web" matches 2 projects in "coop tasks add"` ||
		refusal.Cause != "It could be apps/web or site/web. Use the full path." {
		t.Errorf("ambiguity refusal = %#v, want the shared block naming both projects", err)
	}
}

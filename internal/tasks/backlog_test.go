package tasks

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

// The backlog drawer (xx_backlog) must be INVISIBLE to the lifecycle machinery: `coop backlog add`
// creates it, but ReadTaskTree (which the loop, counters, `coop tasks`, and the Stop hook all walk)
// must never surface it — that's the whole point of keeping Backlog out of taskstate.All.
func TestBacklogAddIsolatedFromQueue(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"a shiny idea"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("backlog add: code=%d err=%v", code, err)
	}
	// It's really in xx_backlog, with a task.md.
	bl := mustReadBacklog(t, root)
	if len(bl) != 1 || bl[0].State != StateBacklog {
		t.Fatalf("readBacklog = %+v, want one xx_backlog item", bl)
	}
	if !strings.HasSuffix(bl[0].ID, "-a-shiny-idea") {
		t.Errorf("backlog id slug = %q", bl[0].ID)
	}
	if !fileExists(filepath.Join(bl[0].Dir, "task.md")) {
		t.Errorf("backlog item has no task.md at %s", bl[0].Dir)
	}
	// The lifecycle tree, and therefore every counter/lister/loop check, ignores it entirely.
	if items := mustReadTaskTree(t, root); len(items) != 0 {
		t.Fatalf("readTaskTree sees %d items, want 0 — backlog must be invisible to the queue", len(items))
	}
	if c, _ := TaskTreeCounts(mustReadTaskTree(t, root)); c.Todo+c.Doing+c.Blocked+c.Done != 0 {
		t.Errorf("counts should be all-zero with only a backlog item, got %+v", c)
	}
}

// promote is the reason the drawer exists: an idea becomes live work by a folder move to 00_todo/
// (id and files intact), after which it's a normal, claimable task. And a bad id fails loudly.
func TestBacklogPromote(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"promote me"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("backlog add: code=%d err=%v", code, err)
	}
	id := mustReadBacklog(t, root)[0].ID

	if code, err := backlogFolderPromote(root, []string{"promote"}); code != 0 || err != nil { // substring match
		t.Fatalf("promote: code=%d err=%v", code, err)
	}
	if len(mustReadBacklog(t, root)) != 0 {
		t.Error("after promote, backlog should be empty")
	}
	items := mustReadTaskTree(t, root)
	if len(items) != 1 || items[0].State != StateTodo || items[0].ID != id {
		t.Fatalf("after promote: %+v, want the same id in todo", items)
	}
	// The promoted task is now a normal task — claimable.
	if code, err := tasksFolderMove(root, []string{id}, StateInProgress, "claim"); code != 0 || err != nil {
		t.Fatalf("claim after promote: code=%d err=%v", code, err)
	}

	// Failure paths: no id → usage (2); absent id → not-found (1).
	if code, _ := backlogFolderPromote(root, nil); code != 2 {
		t.Errorf("promote with no id = %d, want 2 (usage)", code)
	}
	if code, err := backlogFolderPromote(root, []string{"nope"}); code == 0 || err == nil {
		t.Errorf("promote of an absent id = (%d, %v), want an error", code, err)
	}
}

// The drawer is walled off from the active id-commands: a backlog id is invisible to FindTask/claim
// (so an un-promoted idea can't be accidentally worked), yet resolvable via findBacklogTask.
func TestBacklogIsolatedFromActiveCommands(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"parked"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("backlog add: code=%d err=%v", code, err)
	}
	id := mustReadBacklog(t, root)[0].ID

	if _, err := FindTask(root, id); err == nil {
		t.Error("findTask must NOT resolve a backlog id (the active tree excludes xx_backlog)")
	}
	if code, err := tasksFolderMove(root, []string{id}, StateInProgress, "claim"); code == 0 && err == nil {
		t.Error("claim must refuse a backlog id — it isn't live work until promoted")
	}
	if _, err := findBacklogTask(root, id); err != nil {
		t.Errorf("findBacklogTask should resolve the backlog id: %v", err)
	}
}

// rm drops an idea; ui.DestroyGate refuses without --yes on a non-TTY (this test), and a bad id fails.
func TestBacklogRemove(t *testing.T) {
	root := t.TempDir()
	if code, err := tasksFolderAdd(root, []string{"drop me"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("backlog add: code=%d err=%v", code, err)
	}
	id := mustReadBacklog(t, root)[0].ID

	// No --yes and no TTY → refused, item survives.
	if code, err := backlogFolderRemove(root, []string{id}); code != 2 || err == nil {
		t.Errorf("rm without --yes = (%d, %v), want a refusal (2)", code, err)
	}
	if len(mustReadBacklog(t, root)) != 1 {
		t.Fatal("a refused rm must not delete the item")
	}
	// With --yes → gone.
	if code, err := backlogFolderRemove(root, []string{id, "--yes"}); code != 0 || err != nil {
		t.Fatalf("rm --yes: code=%d err=%v", code, err)
	}
	if len(mustReadBacklog(t, root)) != 0 {
		t.Error("after rm --yes, backlog should be empty")
	}
	// No id → usage.
	if code, _ := backlogFolderRemove(root, []string{"--yes"}); code != 2 {
		t.Errorf("rm with no id = %d, want 2 (usage)", code)
	}
}

// An id is globally unique across the whole tree: adding to the backlog an id that already lives in a
// lifecycle state (or vice-versa) is refused, so a later promote can't collide and no lookup shadows.
func TestBacklogAddIDCollision(t *testing.T) {
	root := t.TempDir()
	// Pre-place a todo task, then try to backlog the same id (same day + slug ⇒ same id).
	if code, err := tasksFolderAdd(root, []string{"same title"}, StateTodo, "tasks add"); code != 0 || err != nil {
		t.Fatalf("todo add: code=%d err=%v", code, err)
	}
	if code, err := tasksFolderAdd(root, []string{"same title"}, StateBacklog, "backlog add"); code == 0 || err == nil {
		t.Errorf("backlog add of an id already in todo should collide, got (%d, %v)", code, err)
	}
	// And the reverse: an id already in the backlog can't be re-added to todo.
	root2 := t.TempDir()
	if code, err := tasksFolderAdd(root2, []string{"idea"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("backlog add: code=%d err=%v", code, err)
	}
	if code, err := tasksFolderAdd(root2, []string{"idea"}, StateTodo, "tasks add"); code == 0 || err == nil {
		t.Errorf("todo add of an id already in the backlog should collide, got (%d, %v)", code, err)
	}
}

// In a monorepo, `coop backlog rm|promote <id>` finds the item in whichever queue's drawer holds it —
// and a duplicate id across queues is an error, not a silent pick.
func TestQueueOfBacklogTask(t *testing.T) {
	repo := t.TempDir()
	a := filepath.Join(repo, "svc-a", ".agent", "tasks")
	b := filepath.Join(repo, "svc-b", ".agent", "tasks")
	writeTaskFile(t, filepath.Join(a, StateBacklog, "2026-01-01-only-a", "task.md"), "# a\n")
	writeTaskFile(t, filepath.Join(b, StateBacklog, "2026-01-01-only-b", "task.md"), "# b\n")
	writeTaskFile(t, filepath.Join(a, StateBacklog, "2026-01-01-dup", "task.md"), "# dupa\n")
	writeTaskFile(t, filepath.Join(b, StateBacklog, "2026-01-01-dup", "task.md"), "# dupb\n")
	rels := []string{"svc-a/.agent/tasks", "svc-b/.agent/tasks"}

	if rel, err := queueOfBacklogTask(repo, rels, "only-b"); err != nil || rel != "svc-b/.agent/tasks" {
		t.Errorf("queueOfBacklogTask(only-b) = (%q, %v), want svc-b", rel, err)
	}
	if _, err := queueOfBacklogTask(repo, rels, "2026-01-01-dup"); err == nil {
		t.Error("a duplicate backlog id across queues should error, not pick one")
	}
	if _, err := queueOfBacklogTask(repo, rels, "missing"); err == nil {
		t.Error("an absent backlog id should error")
	}
}

// coop backlog through the app dispatcher (CmdBacklog), single queue: the default queue
// derives from the repo (no COOP_TASKS needed), add→ls→promote round-trips, and the
// failure paths exit 2 with a usage/unknown error — the CLI surface, not just the helpers.
func TestCmdBacklogDispatch(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{RepoOverride: repo}

	if code, err := CmdBacklog(cfg, []string{"add", "a shiny idea"}); code != 0 || err != nil {
		t.Fatalf("cmdBacklog add: code=%d err=%v", code, err)
	}
	root := filepath.Join(repo, ".agent", "tasks")
	items := mustReadBacklog(t, root)
	if len(items) != 1 {
		t.Fatalf("after add, backlog = %+v, want 1 item", items)
	}
	id := items[0].ID

	out := captureStdout(t, func() {
		if code, err := CmdBacklog(cfg, nil); code != 0 || err != nil {
			t.Errorf("bare cmdBacklog: code=%d err=%v", code, err)
		}
	})
	if !strings.Contains(out, "a shiny idea") || !strings.Contains(out, id) {
		t.Errorf("bare backlog should list the idea, got:\n%s", out)
	}

	if code, err := CmdBacklog(cfg, []string{"promote", id}); code != 0 || err != nil {
		t.Fatalf("cmdBacklog promote: code=%d err=%v", code, err)
	}
	if tree := mustReadTaskTree(t, root); len(tree) != 1 || tree[0].State != StateTodo {
		t.Fatalf("after promote, tree = %+v, want the id in todo", tree)
	}

	// Failure paths through the dispatcher: unknown verb; rm refused without --yes (no TTY).
	if code, err := CmdBacklog(cfg, []string{"bogus"}); code != 2 || err == nil {
		t.Errorf("unknown verb = (%d, %v), want (2, error)", code, err)
	}
	if code, err := CmdBacklog(cfg, []string{"add", "drop me"}); code != 0 || err != nil {
		t.Fatalf("second add: code=%d err=%v", code, err)
	}
	dropID := mustReadBacklog(t, root)[0].ID
	if code, err := CmdBacklog(cfg, []string{"rm", dropID}); code != 2 || err == nil {
		t.Errorf("rm without --yes piped = (%d, %v), want a refusal (2)", code, err)
	}
	if code, err := CmdBacklog(cfg, []string{"rm", dropID, "--yes"}); code != 0 || err != nil {
		t.Fatalf("rm --yes: code=%d err=%v", code, err)
	}
	if len(mustReadBacklog(t, root)) != 0 {
		t.Error("after rm --yes, the drawer should be empty")
	}
}

// coop backlog in a monorepo (project.yaml subprojects): bare ls rolls up every queue
// under its banner (empty drawers say so), the id commands route to whichever queue
// holds the id, and add refuses to guess a target queue.
func TestCmdBacklogMonorepo(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("subprojects:\n  - svc-a\n  - svc-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{RepoOverride: repo}
	rootA := filepath.Join(repo, "svc-a", ".agent", "tasks")
	if code, err := tasksFolderAdd(rootA, []string{"an a-side idea"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("seed svc-a: code=%d err=%v", code, err)
	}
	id := mustReadBacklog(t, rootA)[0].ID

	out := captureStdout(t, func() {
		if code, err := CmdBacklog(cfg, nil); code != 0 || err != nil {
			t.Errorf("rollup: code=%d err=%v", code, err)
		}
	})
	for _, want := range []string{"svc-a/.agent/tasks", "svc-b/.agent/tasks", "an a-side idea", "No saved ideas yet."} {
		if !strings.Contains(out, want) {
			t.Errorf("rollup missing %q:\n%s", want, out)
		}
	}

	// add must not guess which queue in a monorepo.
	if code, err := CmdBacklog(cfg, []string{"add", "which queue?"}); code != 2 || err == nil || !strings.Contains(err.Error(), "Choose a queue for this idea") {
		t.Errorf("monorepo add = (%d, %v), want the one-queue refusal", code, err)
	}
	// promote routes to the queue that holds the id.
	if code, err := CmdBacklog(cfg, []string{"promote", id}); code != 0 || err != nil {
		t.Fatalf("monorepo promote: code=%d err=%v", code, err)
	}
	if tree := mustReadTaskTree(t, rootA); len(tree) != 1 || tree[0].State != StateTodo {
		t.Fatalf("promote should land in svc-a's todo, tree = %+v", tree)
	}
	// an id no queue holds is refused as rejected input.
	if code, err := CmdBacklog(cfg, []string{"promote", "no-such-id"}); code != 2 || err == nil {
		t.Errorf("promote of an absent id = (%d, %v), want (2, error)", code, err)
	}
}

// coop backlog takes the text filter and --project of coop tasks ls, in one queue and across an
// umbrella project's queues, and reads each drawer once.
func TestBacklogListFilters(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("subprojects:\n  - svc-a\n  - svc-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, title := range map[string]string{"svc-a": "Redesign account permissions", "svc-b": "Cache warmup"} {
		if code, err := tasksFolderAdd(filepath.Join(repo, rel, TasksRoot), []string{title}, StateBacklog, "backlog add"); code != 0 || err != nil {
			t.Fatalf("seed %s: %d, %v", rel, code, err)
		}
	}
	cfg := &config.Config{RepoOverride: repo}
	list := func(args ...string) (string, error) {
		var err error
		out := captureStdout(t, func() { _, err = CmdBacklog(cfg, args) })
		return out, err
	}
	if out, err := list("ls", "ACCOUNT"); err != nil || !strings.Contains(out, "Redesign account permissions") || strings.Contains(out, "Cache warmup") ||
		!strings.Contains(out, `No saved ideas matching "ACCOUNT".`) || !strings.Contains(out, `1 idea matching "ACCOUNT"`) {
		t.Errorf("backlog ls ACCOUNT = %v:\n%s", err, out)
	}
	if out, err := list("--project", "svc-b"); err != nil || !strings.Contains(out, "Cache warmup") || strings.Contains(out, "svc-a") || strings.Contains(out, "Redesign") {
		t.Errorf("backlog --project svc-b = %v:\n%s", err, out)
	}
	for _, args := range [][]string{{"ls", "a", "b"}, {"ls", "--project", "nope"}, {"ls", "--label", "x"}} {
		if out, err := list(args...); err == nil || out != "" {
			t.Errorf("backlog %q = %v, printed %q; want a refusal", args, err, out)
		}
	}
}

// A bare leading flag on `coop backlog` must route to the default listing with that flag — `coop
// backlog -x` means `coop backlog ls -x`, not an unknown subcommand. Both one queue and an umbrella
// must reach ls's own validator: routing a flag to a listing does not make that flag supported.
func TestBacklogBareLeadingFlagRoutesToLs(t *testing.T) {
	repo := t.TempDir()
	if code, err := tasksFolderAdd(filepath.Join(repo, TasksRoot), []string{"an idea"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("seed add: code=%d err=%v", code, err)
	}

	_, err := CmdBacklog(&config.Config{RepoOverride: repo, TasksFiles: []string{TasksRoot}}, []string{"-x"})
	if err == nil || !strings.Contains(err.Error(), `Unknown option "-x" for "coop backlog ls"`) {
		t.Fatalf("coop backlog -x = %v, want ls's own unknown-flag error (routed to ls, not the unknown-subcommand path)", err)
	}

	// Umbrella (several queues): reject the same unsupported flag before printing any listing.
	if code, err := tasksFolderAdd(filepath.Join(repo, "sub", TasksRoot), []string{"a sub idea"}, StateBacklog, "backlog add"); code != 0 || err != nil {
		t.Fatalf("seed sub add: code=%d err=%v", code, err)
	}
	multiCfg := &config.Config{RepoOverride: repo, TasksFiles: []string{TasksRoot, filepath.Join("sub", TasksRoot)}}
	out := captureStdout(t, func() {
		if code, err := CmdBacklog(multiCfg, []string{"-x"}); code != 2 || err == nil || !strings.Contains(err.Error(), `Unknown option "-x" for "coop backlog ls"`) {
			t.Errorf("umbrella coop backlog -x: got (%d, %v), want ls's own unknown-flag error", code, err)
		}
	})
	if out != "" {
		t.Errorf("umbrella coop backlog -x printed a listing despite invalid arguments:\n%s", out)
	}
}

func TestBacklogExactRemoval(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{RepoOverride: repo}
	const a, b, id = "a/.agent/tasks", "b/.agent/tasks", "2026-12-26-rotations"
	folder := func(q, state, key string) string { return filepath.Join(repo, q, state, key) }
	idea := folder(a, StateBacklog, id)
	other := folder(b, StateBacklog, id)
	longer := folder(a, StateBacklog, id+"-followup")
	for _, dir := range []string{idea, other, longer} {
		writeTaskFile(t, filepath.Join(dir, "task.md"), "# Rotate keys\n")
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("# Rotate keys\n")))
	remove := func(ok bool, flags ...string) {
		t.Helper()
		code, err := CmdBacklog(cfg, append([]string{"rm", id, "--if-unchanged", digest, "--yes"}, flags...))
		if ok != (err == nil && code == 0) {
			t.Fatalf("remove %v: code %d, error %v", flags, code, err)
		}
	}
	remove(false)
	remove(false, "--tasks", a, "--tasks", b)
	remove(true, "--tasks", a)
	if _, err := os.Stat(idea); !os.IsNotExist(err) {
		t.Fatalf("expected idea to be deleted, got %v", err)
	}
	remove(false, "--tasks", a)
	writeTaskFile(t, filepath.Join(idea, "task.md"), "# New idea\n")
	remove(false, "--tasks", a)
	if code, err := CmdBacklog(cfg, []string{"promote", id, "--tasks", a}); code != 0 || err != nil {
		t.Fatalf("promote: %d %v", code, err)
	}
	remove(false, "--tasks", a)
	for _, dir := range []string{folder(a, StateTodo, id), other, longer} {
		if _, err := os.Stat(filepath.Join(dir, "task.md")); err != nil {
			t.Error(err)
		}
	}
	// The interactive CLI still takes a fragment.
	if code, err := CmdBacklog(cfg, []string{"rm", "followup", "--tasks", a, "--yes"}); code != 0 || err != nil {
		t.Fatalf("ordinary removal: %d %v", code, err)
	}
}

package box

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestIgnoredHiddenSubtreeExceptions(t *testing.T) {
	rules := []ignoreRule{
		{expr: `.*`},
		{expr: `(?:.*/)?\.git(?:/.*)?`, exception: true},
		{expr: `\.agent(?:/tasks(?:/.*)?)?`, exception: true},
		{expr: `\.config/shared`, exception: true},
		{expr: `\.cache(?:/.*\.keep)?`, exception: true},
	}
	m, err := compileIgnore(rules)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".git", ".git/config", ".git/line\nbreak/.hidden", ".agent/tasks/task.md", ".config/shared", ".cache", ".cache/test.keep"} {
		if m.private(rel, false, fsfilter.Profile{}) {
			t.Errorf("lost exception %q", rel)
		}
	}
	for _, rel := range []string{".gitignore", ".agent/other", ".agent/tasks-old/one", ".config/shared/.hidden", ".config/shared2", ".cache/test", ".cache/test.keep/nested"} {
		if !m.private(rel, false, fsfilter.Profile{}) {
			t.Errorf("extended exception to %q", rel)
		}
	}
	// No other rule can affect a path below this boundary, even a
	// rule that starts matching again at each separator.
	state := uint32(1)
	for _, c := range []byte(".git/") {
		next := m.edges[[2]uint32{state, uint32(c)}]
		if next == 0 {
			next = m.edges[[2]uint32{state, 0}]
		}
		state = next & fsfilter.IgnoreState
	}
	for _, step := range m.steps {
		if step.From == state && (step.To&fsfilter.IgnoreState != state || step.To&fsfilter.IgnoreException == 0) {
			t.Fatal("subtree exception still tracks unrelated rules")
		}
	}
	if _, err := compileIgnore(append(rules, ignoreRule{expr: strings.Repeat("a", 8193)})); err == nil {
		t.Fatal("oversized rule accepted")
	}
}

func TestIgnoredHiddenCheckout(t *testing.T) {
	pinHome(t)
	repo, git := gitrepo.New(t)
	for name, data := range map[string]string{
		".gitignore":            ".vscode/*.json\n!.vscode/open.json\n.private/\n*.local\n.agent/tasks/*\n.agent/tasks-old/\n",
		".agent/tasks/run/.env": "secret", ".agent/tasks-old/log": "local",
		".agent/tasks/run/.coopignore": "private.log\n", ".agent/tasks/run/private.log": "private",
		".vscode/settings.json": "versioned", ".vscode/tasks.json": "personal", ".vscode/open.json": "reviewable",
		"src/.gitignore":     ".zed/*.json\n!.zed/keep.json\n",
		"src/.zed/user.json": "local", "src/.zed/keep.json": "editor", ".private/file": "personal", ".test.local": "hidden", "out.local": "build", ".agent/tasks/README.md": "queue",
	} {
		file := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-f", ".vscode/settings.json", ".gitignore", "src/.gitignore")
	git("commit", "-qm", "mixed settings")
	if err := os.Link(filepath.Join(repo, ".vscode/tasks.json"), filepath.Join(repo, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(repo, ".agent/tasks/run/.env"), filepath.Join(repo, "task-alias")); err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	hidden := snapshot.secretPaths()
	for _, name := range []string{".vscode/tasks.json", "alias", "src/.zed/user.json", ".private", ".test.local", ".agent/tasks/run/.env", "task-alias", ".agent/tasks/run/private.log", ".agent/tasks-old/log"} {
		if !hidden[name] {
			t.Errorf("host file %s is visible", name)
		}
	}
	for _, name := range []string{".vscode", ".vscode/settings.json", ".vscode/open.json", "src/.zed/keep.json", "out.local", ".agent/tasks/README.md", ".git/index"} {
		if hidden[name] {
			t.Errorf("unexpectedly private %s", name)
		}
	}
	mounts, err := computeMounts(repo, "/work", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := mountHiddenPaths(mounts, "/work"); !covers(got, ".vscode/tasks.json") || covers(got, ".vscode/settings.json") {
		t.Errorf("mounts hid %q", got)
	}
}

func TestIgnoredHiddenGitlink(t *testing.T) {
	pinHome(t)
	repo, git := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".modules/\n")
	git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",.modules")
	writeRepoFile(t, filepath.Join(repo, ".modules/.gitignore"), ".local\n")
	m, err := ignoredHidden(repo, nil, fsfilter.Profile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.private(".modules", true, fsfilter.Profile{}) || m.private(".modules/src", false, fsfilter.Profile{}) ||
		!m.private(".modules/.local", false, fsfilter.Profile{}) {
		t.Fatal("a tracked submodule must keep its own files and ignore rules")
	}
}

func TestIgnoredHiddenMatchesGit(t *testing.T) {
	pinHome(t)
	repo, git := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), `.vscode/*.json
!.vscode/open.json
.private/
!.private/child
*.local
/.root
.dot-??
.one-?
.test-[!0-9]
.test-a[!a]b
*.log
**/.zed/**/cache*
.dot\ name
node_modules/
`)
	writeRepoFile(t, filepath.Join(repo, "src/.gitignore"), ".vscode/*.json\n!.vscode/open.json\n!.vscode/keep.json\n")
	writeRepoFile(t, filepath.Join(repo, ".git/info/exclude"), ".local-exclude\n")
	writeRepoFile(t, filepath.Join(repo, ".vscode/settings.json"), "versioned")
	git("add", "-f", ".vscode/settings.json")
	machine, err := ignoredHidden(repo, nil, fsfilter.Profile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".vscode/settings.json", ".vscode/open.json", ".vscode/new.json", "src/.vscode/new.json", "src/.vscode/keep.json", "src/.vscode/open.json", "src/.vscode/other.txt", ".private/child", ".private/deeper/x", "visible/.test.local", "a/.zed/cache", "src/.zed/deep/cache.a", ".zed/a/new.log", ".one-é", ".dot-é", ".test-3", ".test-f", ".test-a/b", ".dot name", ".root", "src/.root", ".local-exclude"} {
		cmd := exec.Command("git", "check-ignore", "-q", "--", name)
		cmd.Env = append(gitrepo.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		cmd.Dir = repo
		if err := cmd.Run(); err != nil && cmd.ProcessState.ExitCode() != 1 {
			t.Fatal(err)
		}
		if got, want := machine.private(name, false, fsfilter.Profile{}), cmd.ProcessState.Success(); got != want {
			t.Errorf("private(%q) = %v, git check-ignore = %v", name, got, want)
		}
	}
	if machine.private("node_modules/.bin/install", false, fsfilter.Profile{}) {
		t.Fatal("ordinary dependency tree was hidden")
	}
}

func TestIgnoredHiddenExactShares(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	parent, git := gitrepo.New(t)
	fork, _ := gitrepo.New(t)
	for _, repo := range []string{parent, fork} {
		writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".vscode/\n.cache*\n.sensitive\n.env\n.claude/*\n.codex/*\n")
		for _, name := range []string{".vscode/config", ".vscode/other", ".sensitive", ".env", ".cache1", ".claude/settings.json", ".codex/config.toml"} {
			writeRepoFile(t, filepath.Join(repo, name), "{}")
		}
		writeRepoFile(t, filepath.Join(repo, ".coopignore"), ".sensitive\n")
	}
	writeRepoFile(t, filepath.Join(parent, ".vscode/tracked"), "tracked")
	git("add", "-f", ".vscode/tracked")
	if err := os.Symlink(".cache1", filepath.Join(parent, ".cache2")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{".vscode", ".vscode/*", "../.vscode/config", ".git/config", ".env", ".sensitive", ".claude/settings.json", ".codex/config.toml", ".coopignore", ".cache2", ".vscode/tracked"} {
		if err := ReviewIgnoredFileShare(t.Context(), parent, bad, true, func() bool { return true }); err == nil {
			t.Errorf("shared %q", bad)
		}
	}
	check := func(repo string, shared bool) {
		t.Helper()
		snapshot, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if hidden := snapshot.secretPaths(); hidden[".vscode/config"] == shared || !hidden[".vscode/other"] || !hidden[".sensitive"] || !hidden[".env"] {
			t.Errorf("shared %v, hidden %v", shared, hidden)
		}
		mounts, err := computeMounts(repo, "/work", false)
		if err != nil {
			t.Fatal(err)
		}
		if hidden := mountHiddenPaths(mounts, "/work"); covers(hidden, ".vscode/config") == shared || !covers(hidden, ".vscode/other") {
			t.Errorf("shared %v, mount covers %v", shared, hidden)
		}
	}
	check(parent, false)
	if err := ReviewIgnoredFileShare(t.Context(), parent, ".vscode/config", true, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	check(parent, true)
	if err := SnapshotForkApprovals(t.Context(), nil, parent, fork); err != nil {
		t.Fatal(err)
	}
	check(fork, true)
	if err := ReviewIgnoredFileShare(t.Context(), parent, ".vscode/config", false, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	check(parent, false)
	check(fork, true)
	if err := RetireForkApprovals(t.Context(), parent, fork); err != nil {
		t.Fatal(err)
	}
	check(fork, false)
}

func TestIgnoredHiddenPrivateToolLink(t *testing.T) {
	t.Run("ignored", func(t *testing.T) { testIgnoredToolLink(t, false) })
	t.Run("private volume", func(t *testing.T) { testIgnoredToolLink(t, true) })
}

func testIgnoredToolLink(t *testing.T, volume bool) {
	pinHome(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repo, _ := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".venv/\n")
	writeRepoFile(t, filepath.Join(repo, ".venv/bin/activate"), "host")
	writeRepoFile(t, filepath.Join(repo, "tool"), "visible")
	host := t.TempDir()
	writeRepoFile(t, filepath.Join(host, "tool"), "private")
	alias := filepath.Join(t.TempDir(), "tools")
	if err := os.Symlink(host, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(alias, "tool"), filepath.Join(repo, ".venv/bin/python")); err != nil {
		t.Fatal(err)
	}
	if volume {
		review, err := ReviewPrivateFolders(repo, []string{".venv"})
		if err != nil {
			t.Fatal(err)
		}
		if err := review.save(t.Context(), review.effective()); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := captureRememberedFilesystemSnapshot(t.Context(), repo, ignoredProfile(repo), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshot.revalidate(); err != nil {
		t.Fatal(err)
	}
	if !snapshot.secretPaths()[".venv/bin/python"] {
		t.Fatal("the host interpreter link was visible")
	}
	writeRepoFile(t, filepath.Join(repo, ".coopignore"), ".venv/bin/python\n")
	if _, err := captureFilesystemSnapshot(repo, ignoredProfile(repo), nil, nil); err == nil || !strings.Contains(err.Error(), ".venv/bin/python") {
		t.Fatalf("an explicit secret link must still stop the launch: %v", err)
	}
	if err := os.Remove(filepath.Join(repo, ".coopignore")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	if err := snapshot.revalidate(); err == nil || !strings.Contains(err.Error(), ".venv/bin/python") {
		t.Fatalf("a link back into the checkout must stop the launch: %v", err)
	}
}

func TestIgnoredHiddenPolicyRevalidation(t *testing.T) {
	pinHome(t)
	repo, git := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".vscode/*.json\n")
	git("add", ".gitignore")
	snap, err := captureFilesystemSnapshot(repo, fsfilter.Profile{Fold: true, Normalize: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.remember(); err != nil {
		t.Fatal(err)
	}
	if err := snap.revalidate(); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".vscode/*.toml\n")
	if err := snap.revalidate(); err == nil {
		t.Fatal("changed future paths admitted")
	}
	if err := snap.revalidateFull(); err == nil {
		t.Fatal("full walk ignored a policy change")
	}
}

func TestIgnoredHiddenForkProjection(t *testing.T) {
	pinHome(t)
	repo, _ := gitrepo.New(t)
	const assignment = ".coop/task-executions/generation/assigned/"
	const queue = assignment + "tasks/"
	const proposal = assignment + "proposals/"
	const active = queue + "10_in_progress/mine/"
	visible := []string{active + "task.md", active + "artifacts/log", proposal + strings.Repeat("1", 32) + ".json"}
	private := []string{".coop/local", ".coop/task-executions/other/tasks/log", assignment + "local",
		assignment + "tasks-backup/log", active + ".env", active + "custom"}
	writeRepoFile(t, filepath.Join(repo, ".git/info/exclude"), ".coop/\n")
	writeRepoFile(t, filepath.Join(repo, ".coopignore"), active+"custom\n")
	for _, rel := range append(visible, private...) {
		writeRepoFile(t, filepath.Join(repo, rel), "example")
	}
	server := &workerQueueStub{root: filepath.Join(repo, queue), outbox: filepath.Join(repo, proposal)}
	queues := []string{server.root, server.outbox}
	for _, spec := range []RunSpec{{TaskTools: server}, {}, {TaskTools: server, RepoReadOnly: true},
		{LoopQueues: queues, RepoReadOnly: true}, {LoopQueues: queues}} {
		views := assignedTaskViews(spec)
		snap, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil, views...)
		if err != nil {
			t.Fatal(err)
		}
		if err := snap.revalidate(); err != nil {
			t.Fatal(err)
		}
		if err := snap.revalidateFull(); err != nil {
			t.Fatal(err)
		}
		mounts, err := walkMounts(repo, "/work", false, nil, views...)
		if err != nil {
			t.Fatal(err)
		}
		hidden, decoys := snap.secretPaths(), mountHiddenPaths(mounts, "/work")
		check := func(name string, want bool) {
			t.Helper()
			if hidden[name] != want || covers(decoys, name) != want {
				t.Errorf("%v %s hidden by snapshot=%v, mounts=%v, want %v", views, name, hidden[name], decoys, want)
			}
		}
		for _, name := range visible {
			worker := spec.TaskTools != nil && !spec.RepoReadOnly
			check(name, !worker && (len(spec.LoopQueues) == 0 || strings.HasPrefix(name, proposal)))
		}
		for _, name := range private {
			check(name, true)
		}
	}
}

func TestIgnoredHiddenKeepsBuildOutputsAndQueue(t *testing.T) {
	pinHome(t)
	repo, _ := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), "**/.agent/*\n!**/.agent/tasks/\n**/.agent/tasks/*\n!**/.agent/tasks/README.md\nnode_modules/\n*.local\n")
	for _, name := range []string{"node_modules/.bin/go", ".agent/tasks/00_todo/a/task.md", ".agent/tmp/attachments/a", ".agent/tmp/app/brief", ".other/foo.local", "foo.local"} {
		writeRepoFile(t, filepath.Join(repo, name), "example")
	}
	writeRepoFile(t, filepath.Join(repo, "node_modules/tool/.gitignore"), "\x00")
	snap, err := captureFilesystemSnapshot(repo, fsfilter.Profile{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name := range snap.secretPaths() {
		if name != ".other/foo.local" {
			t.Errorf("unrelated path was hidden %q", name)
		}
	}
	if !snap.secretPaths()[".other/foo.local"] {
		t.Error("ignored hidden file left readable")
	}
}

func TestIgnoredHiddenServiceVisibility(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo, _ := gitrepo.New(t)
	file := filepath.Join(repo, "compose.yml")
	data := []byte("services:\n  dev:\n    volumes:\n      - .:/work:ro\n      - ./.zed/user.json:/config:ro\n")
	writeRepoFile(t, file, string(data))
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".zed/user.json\n")
	writeRepoFile(t, filepath.Join(repo, ".zed/user.json"), "personal")
	check := func(want int) {
		t.Helper()
		decoys, hidden, _, err := serviceShadowPlan(repo, file, data)
		if err != nil {
			t.Fatal(err)
		}
		kept, _ := keepDecoysOutside(decoys, ServiceApproval{Paths: []string{".zed/user.json"}})
		seen := 0
		for _, d := range kept["dev"] {
			if d.target == "/work/.zed/user.json" || d.target == "/config" {
				seen++
			}
		}
		if len(hidden) > 0 || seen != want {
			t.Errorf("got %d covers and approval list %v", seen, hidden)
		}
	}
	check(2)
	if err := ReviewIgnoredFileShare(t.Context(), repo, ".zed/user.json", true, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestIgnoredHiddenShareRechecksEligibility(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo, _ := gitrepo.New(t)
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".settings\n")
	writeRepoFile(t, filepath.Join(repo, ".settings"), "settings")
	err := ReviewIgnoredFileShare(t.Context(), repo, ".settings", true, func() bool {
		writeRepoFile(t, filepath.Join(repo, ".coopignore"), ".settings\n")
		return true
	})
	if err == nil || len(SharedHiddenFiles(repo)) != 0 {
		t.Fatalf("stale exception saved: %v", err)
	}
}

func TestIgnoredHiddenServiceGeneratedLinks(t *testing.T) {
	pinHome(t)
	repo, _ := gitrepo.New(t)
	host := t.TempDir()
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".terraform/\n.expert/\n.responder/\n")
	writeRepoFile(t, filepath.Join(repo, "apps/web/priv/asset"), "public")
	writeRepoFile(t, filepath.Join(host, "file"), "private")
	link := func(rel, to string) {
		t.Helper()
		name := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, name); err != nil {
			t.Fatal(err)
		}
	}
	link(".terraform/providers/pkg", host)
	link(".expert/build/priv", "../../apps/web/priv")
	link(".responder/tmp/apply_patch", filepath.Join(host, "missing", "codex"))
	capture := func() (*filesystemSnapshot, error) {
		return snapshotScope{service: true}.capture(repo, ignoredProfile(repo), nil, nil)
	}
	s, err := capture()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.revalidateFull(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"apps", "apps/web", "apps/web/priv"} {
		if !slices.Contains(s.policy.Entries, fsfilter.Entry{Path: name, Flags: fsfilter.Folder}) {
			t.Errorf("unprotected directory %s", name)
		}
	}
	for _, rel := range []string{".terraform/providers/pkg", ".expert/build/priv", ".responder/tmp/apply_patch"} {
		if !s.secretPaths()[rel] {
			t.Errorf("%s not hidden", rel)
		}
	}
	if err := os.Rename(filepath.Join(repo, "apps/web/priv"), filepath.Join(repo, "apps/web/old")); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, filepath.Join(repo, "apps/web/priv"), "visible")
	if err := s.revalidateFull(); err == nil {
		t.Fatal("target changed to file")
	}
	link(".terraform/providers/file", filepath.Join(host, "file"))
	link(".expert/build/other", "../../apps/web/old/asset")
	link(".expert/build/unclean", "../../apps/web/../web/old")
	link(".expert/build/missing", "../../apps/web/absent")
	link(".responder/.env", host)
	_, err = capture()
	for _, rel := range []string{".expert/build/priv", ".terraform/providers/file", ".expert/build/other", ".expert/build/unclean", ".expert/build/missing", ".responder/.env"} {
		if err == nil || !strings.Contains(err.Error(), rel) {
			t.Errorf("missing refusal for %s: %v", rel, err)
		}
	}
}

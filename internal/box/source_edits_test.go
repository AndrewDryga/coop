package box

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func sourcePair(t *testing.T) (string, string, string, func(...string)) {
	t.Helper()
	pinHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	host, git := gitrepo.New(t)
	host = hostFilesProject(host)
	for name, body := range map[string]string{
		"source": "start", "src/draft": "unchanged", "src/gone": "present",
		".gitignore":       ".vscode/*.json\n!.vscode/open.json\n.private/\n*.local\n",
		".vscode/mcp.json": "editor", ".vscode/settings.json": "tracked", ".vscode/tasks.json": "personal", ".vscode/open.json": "visible",
		"src/.gitignore":        ".zed/*.json\n!.zed/keep.json\n",
		".claude/settings.json": `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"bash src/check.sh"}]}]}}`,
		"src/check.sh":          "old helper", "hooks/pre-commit": "old hook",
	} {
		putHostFile(t, host, name, body, 0644)
	}
	git("add", "-A")
	git("add", "-f", ".vscode/settings.json", ".vscode/mcp.json")
	git("commit", "-qm", "source fixture")
	git("config", "core.hooksPath", "hooks")
	putHostFile(t, host, "src/draft", "staged", 0644)
	git("add", "src/draft")
	putHostFile(t, host, "src/draft", "unstaged", 0644)
	return host, hostFilesProject(t.TempDir()), hostFilesProject(t.TempDir()), git
}

func seedSourcePair(t *testing.T, host, work, stage string) *sourceEdits {
	t.Helper()
	ctx := t.Context()
	head, err := forkspace.ObserveGit(ctx, host, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	var omitted []string
	if err := copyPrivateCheckout(ctx, host, work, strings.TrimSpace(string(head)), nil, nil, &omitted, &checkShares{}, workingModules); err != nil {
		t.Fatal(err)
	}
	e, err := openSourceEdits(ctx, host, work, stage, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.close)
	return e
}

func assertSource(t *testing.T, dir, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if want == "" && errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil || want == "" || string(data) != want {
		t.Fatalf("%s: got %q, %v, want %q", name, string(data), err, want)
	}
}

func TestSourceChecksMatchBufferedFiles(t *testing.T) {
	root := t.TempDir()
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	e := sourceEdits{}
	for _, n := range []int{0, 1, 8192, maxHostFileBytes} {
		data := strings.Repeat("a", n)
		putHostFile(t, root, "file", data, 0644)
		file, ok := e.readEdit(dir, "file")
		check, valid := e.checkEdit(dir, "file")
		if !ok || !valid || !file.exists || string(file.data) != data || check.data != nil ||
			!check.matches(file.sha256, file.mode) || file.stamp != check.stamp {
			t.Fatalf("inconsistent buffered and streamed reads for %d bytes", n)
		}
	}
}

func TestSourceEditsStreamLargeFile(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	const name = "output.bin"
	for _, pair := range [][2]string{{work, host}, {host, work}} {
		data := pair[0] + strings.Repeat("\x00", maxHostFileBytes)
		putHostFile(t, pair[0], name, data, 0644)
		result, err := e.reconcile(t.Context(), []string{name})
		if err != nil || len(result.Sent)+len(result.Received) != 1 {
			t.Fatalf("%+v %v", result, err)
		}
		got, err := os.ReadFile(filepath.Join(pair[1], name))
		if err != nil || string(got) != data {
			t.Fatalf("streamed %d bytes: %v", len(got), err)
		}
	}
	for _, root := range e.roots {
		state, ok := readWorkingSource(root, name, false)
		if !ok || state.data != nil || state.sha256 == "" {
			t.Fatal("lost streamed source digest")
		}
		if _, ok := readWorkingSource(root, name, true); ok {
			t.Fatal("review accepted an oversized file")
		}
	}
	if err := os.Truncate(filepath.Join(work, name), sourceFileBudget+1); err != nil {
		t.Fatal(err)
	}
	if _, ok := readWorkingSource(e.roots[1], name, false); ok {
		t.Fatal("unbounded sparse file")
	}
	if _, ok := e.checkEdit(e.roots[1], name); ok {
		t.Fatal("unbounded sparse verification")
	}
}

func TestSourceEditsMixedDirectory(t *testing.T) {
	ctx := t.Context()
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	assertSource(t, work, ".vscode/tasks.json", "")
	stageBefore, err := forkspace.ObserveStaged(ctx, host, true)
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, "src/draft", "outside edit", 0644)
	if err := os.Remove(filepath.Join(work, "src/gone")); err != nil {
		t.Fatal(err)
	}
	private := []string{".vscode/launch.json", ".vscode/tasks.json", "src/.zed/tasks.json", "src/check.sh", "hooks/pre-commit", ".private/new", "other/.claude/settings.json", "other/.codex/config.toml", ".codex/skills/x/.claude/settings.json", "other/.codex/rules/allow.rules", ".agent/skills/x/.codex/hooks.json", ".test.local", ".mcp.json"}
	live := []string{"source", ".vscode/mcp.json", ".cursor/mcp.json", ".github/copilot/settings.json", ".agents/hooks.json", ".vscode/settings.json", ".vscode/open.json", "src/.zed/keep.json", "src/new/item", ".agent/skills/a/SKILL.md", ".claude/skills/a/SKILL.md", "other/.codex/skills/a/SKILL.md", "other/.codex/agents/test.toml"}
	names := append(slices.Concat(private, live), "src/draft", "src/gone")
	for _, name := range slices.Concat(private, live) {
		putHostFile(t, work, name, "draft", 0644)
	}
	// A candidate cannot decide what becomes visible in the host checkout.
	putHostFile(t, work, ".gitignore", "", 0644)
	start := time.Now()
	got, err := e.reconcile(ctx, names)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("one batch %v: %+v", time.Since(start), got)
	for _, name := range live {
		assertSource(t, host, name, "draft")
	}
	for _, name := range private {
		if !slices.Contains(got.Private, name) {
			t.Errorf("not private: %s", name)
		}
	}
	assertSource(t, host, ".vscode/launch.json", "")
	assertSource(t, host, ".vscode/tasks.json", "personal")
	assertSource(t, host, "src/gone", "")
	assertSource(t, host, "hooks/pre-commit", "old hook")
	assertSource(t, host, "src/check.sh", "old helper")
	assertSource(t, work, "src/draft", "outside edit")
	after, err := forkspace.ObserveStaged(ctx, host, true)
	if err != nil || after != stageBefore {
		t.Fatal("host staging changed", err)
	}
	e.close()
	again, err := openSourceEdits(ctx, host, work, stage, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer again.close()
	putHostFile(t, host, "source", "host", 0644)
	putHostFile(t, work, "source", "work", 0644)
	putHostFile(t, work, "src/new/item", "second", 0644)
	got, err = again.reconcile(ctx, []string{"source", "src/new/item"})
	if err != nil || !slices.Equal(got.Conflicts, []string{"source"}) {
		t.Fatalf("%v: %v", got, err)
	}
	assertSource(t, host, "source", "host")
	assertSource(t, work, "source", "work")
	assertSource(t, host, "src/new/item", "second")
}

func TestSourceEditsInterveningSave(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	putHostFile(t, work, "source", "private", 0644)
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step == "exchanging" && name == "source" {
			putHostFile(t, host, "source", "editor", 0644)
		}
		return nil
	}
	defer func() { hostFilePublishStep = nil }()
	result, err := e.reconcile(t.Context(), []string{"source"})
	if err != nil || !slices.Equal(result.Conflicts, []string{"source"}) {
		t.Fatalf("%+v %v", result, err)
	}
	assertSource(t, host, "source", "editor")
	assertSource(t, work, "source", "private")
}

func TestSourceEditsAliasAndWithdrawal(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	ctx := t.Context()
	const task = ".vscode/tasks.json"
	share := func(on bool) {
		if err := ReviewIgnoredFileShare(ctx, host, task, on, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	share(true)
	e := seedSourcePair(t, host, work, stage)
	assertSource(t, work, task, "personal")
	putHostFile(t, work, task, "shared", 0644)
	if _, err := e.reconcile(ctx, []string{task}); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, task, "shared")
	share(false)
	putHostFile(t, work, task, "private", 0644)
	if err := os.Link(filepath.Join(host, task), filepath.Join(host, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(host, ".vscode"), filepath.Join(work, "redirect")); err != nil {
		t.Fatal(err)
	}
	got, err := e.reconcile(ctx, []string{task, "alias", "redirect/tasks.json", "../escape", "nested/.git/config", "src/.codex/config.toml"})
	if err != nil || len(got.Private) != 6 {
		t.Fatalf("%+v %v", got, err)
	}
	assertSource(t, host, task, "shared")
	assertSource(t, work, "alias", "")
}

func TestSourceEditsResumeJournal(t *testing.T) {
	for name, format := range map[string]sourceDigestFormat{"brief": withBriefFiles, "hidden": withHiddenChildren, "git upkeep": withGitUpkeep} {
		t.Run(name, func(t *testing.T) { testSourceEditsResumeJournal(t, format) })
	}
}

func testSourceEditsResumeJournal(t *testing.T, format sourceDigestFormat) {
	ctx := t.Context()
	host, work, stage, _ := sourcePair(t)
	putHostFile(t, host, desktopBrief+"/status.md", "ready", 0644)
	putHostFile(t, host, ".private/run/log", "local", 0644)
	putHostFile(t, host, ".git/info/refs", "", 0644)
	e := seedSourcePair(t, host, work, stage)
	snap, err := captureRememberedFilesystemSnapshot(ctx, host, ignoredProfile(host), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.Policy = sourceDigest(snap, e.authority, format)
	if e.Policy == e.openPolicy {
		t.Fatal("fixture has no legacy paths")
	}
	if err := e.save(); err != nil {
		t.Fatal(err)
	}
	journal := localPublication{Policy: e.Policy, Request: strings.Repeat("a", 32)}
	if err := journal.save(e); err != nil {
		t.Fatal(err)
	}
	e.close()
	resumed, err := openSourceEdits(ctx, host, work, stage, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.close()
	pending, err := resumed.readPublication()
	if err != nil || pending.Policy != resumed.Policy || resumed.openPolicy != e.openPolicy {
		t.Fatalf("lost the old approval identity on resume: %v", err)
	}
}

func TestSourceEditsResumeAndGitTransition(t *testing.T) {
	ctx := t.Context()
	host, work, stage, git := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.close()
	putHostFile(t, host, "source", "while parked", 0644)
	if err := os.Remove(filepath.Join(work, "src/gone")); err != nil {
		t.Fatal(err)
	}
	resumed, err := openSourceEdits(ctx, host, work, stage, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.close()
	stop, err := resumed.watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertSource(t, work, "source", "while parked")
	assertSource(t, host, "src/gone", "")
	git("switch", "-qc", "outside")
	putHostFile(t, work, "source", "keep private", 0644)
	stop, err = resumed.watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "source", "while parked")
	if !resumed.pending["source"] {
		t.Fatal("lost held change")
	}
	git("switch", "-q", "main")
	putHostFile(t, host, "source", "editor", 0644)
	stop, err = resumed.watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if !resumed.conflicts["source"] {
		t.Fatal("conflict silently dropped")
	}
	assertSource(t, work, "source", "keep private")
	assertSource(t, host, "source", "editor")
}

func TestSourceEditsIndependentStaging(t *testing.T) {
	ctx := t.Context()
	host, work, stage, git := sourcePair(t)
	putHostFile(t, host, "owner", "original", 0644)
	git("add", "owner")
	e := seedSourcePair(t, host, work, stage)
	captured := e.Index
	e.Index = [2]forkspace.SourceIndex{}
	if ready, _ := e.independentSaves(ctx, []string{"source"}); !slices.Equal(ready, []string{"source"}) {
		t.Fatal("an oversized staging list froze ordinary saves")
	}
	e.Index = captured
	git("restore", "--staged", "--", "owner")
	putHostFile(t, host, "owner", "saved", 0644)
	git("rm", "--", "src/gone")
	putHostFile(t, work, "source", "staged", 0644)
	git("-C", work, "add", "source")
	putHostFile(t, work, "source", "unstaged", 0644)
	putHostFile(t, work, "intent", "private", 0644)
	git("-C", work, "add", "-N", "intent")
	putHostFile(t, work, "from-worker", "created", 0644)
	putHostFile(t, host, "src/new", "editor", 0644)
	stop, err := e.watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "from-worker", "created")
	assertSource(t, work, "src/new", "editor")
	assertSource(t, host, "source", "start")
	assertSource(t, work, "src/draft", "unstaged")
	assertSource(t, work, "owner", "original")
	assertSource(t, work, "src/gone", "present")
	assertSource(t, host, "intent", "")
	for _, name := range []string{"source", "owner", "src/gone", "intent"} {
		if !e.pending[name] {
			t.Fatalf("lost pending %s", name)
		}
	}
	if got := forkspace.GitOut(work, "show", ":source"); got != "staged" {
		t.Fatalf("lost staging %q", got)
	}
	// An index change between scan and transfer cancels the write.
	putHostFile(t, work, "from-worker", "resaved", 0644)
	ready, observed := e.independentSaves(ctx, []string{"from-worker"})
	if len(ready) != 1 {
		t.Fatal("unrelated staging blocked save")
	}
	git("-C", work, "add", "from-worker")
	if _, err := e.reconcileAt(ctx, ready, observed); !errors.Is(err, errSourceTransition) {
		t.Fatalf("racing staging: %v", err)
	}
	assertSource(t, host, "from-worker", "created")
	git("commit", "-qm", "different tip")
	if ready, _ := e.independentSaves(ctx, []string{"unrelated"}); len(ready) > 0 {
		t.Fatal("crossed a new host commit")
	}
}

func TestSourceHiddenFolderAuthority(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	const log = ".private/run/check.log"
	putHostFile(t, host, log, "local", 0644)
	e := seedSourcePair(t, host, work, stage)
	e.close()
	// A new name outside the hidden folder changes who can read the file.
	if err := os.Link(filepath.Join(host, log), filepath.Join(host, "public")); err != nil {
		t.Fatal(err)
	}
	if resumed, err := openSourceEdits(t.Context(), host, work, stage, nil, nil, true); err == nil {
		resumed.close()
		t.Fatal("ignored a new alias outside a hidden folder")
	} else if !strings.Contains(err.Error(), "sharing rules changed") {
		t.Fatal(err)
	}
}

func TestSourceSettingsAuthority(t *testing.T) {
	host, _, _, _ := sourcePair(t)
	profile := ignoredProfile(host)
	profile.Fold = true
	digest := func() string {
		snap, err := captureRememberedFilesystemSnapshot(t.Context(), host, profile, nil)
		if err != nil {
			t.Fatal(err)
		}
		p, err := sourceRules(snap, nil)
		if err != nil {
			t.Fatal(err)
		}
		return sourceAuthority(snap, p)
	}
	before := digest()
	for _, name := range []string{"status.md", "conversations/first.md", "conversations/second.md", "loop.log"} {
		putHostFile(t, host, desktopBrief+"/"+name, "desktop", 0644)
		if digest() != before {
			t.Fatalf("desktop brief %s invalidated this session", name)
		}
	}
	putHostFile(t, host, ".codex/config.toml", "# reserved at the root", 0644)
	if digest() != before {
		t.Fatal("filling an existing root reservation invalidated an independent review")
	}
	putHostFile(t, host, "new/.Codex/skills/demo/SKILL.md", "skill", 0644)
	if digest() != before {
		t.Fatal("creating a skill invalidated this session")
	}
	putHostFile(t, host, "new/.Codex/Config.TOML", "# example", 0644)
	configured := digest()
	if configured == before {
		t.Fatal("a real setting was confused with a missing reservation")
	}
	putHostFile(t, host, "new/.Codex/Config.TOML", "[mcp_servers.local]\ncommand = \"./bin/program\"\n", 0644)
	if digest() == configured {
		t.Fatal("newly named helper did not change admission")
	}
}

func TestSourceCensusSkipsOnlyPrivateHostTrees(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.authority.private["gui/target"] = true
	putHostFile(t, host, "gui/target/cache", "host", 0644)
	putHostFile(t, host, "gui/target-src/input", "shared", 0644)
	putHostFile(t, work, "gui/target/local", "draft", 0644)
	putHostFile(t, work, "gui/target/repo/.git", "nested", 0644)
	files, err := e.census(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, seen := files["gui/target/cache"]; seen {
		t.Fatal("scanned private host output")
	}
	if files["gui/target-src/input"][0].size == 0 || files["gui/target/local"][1].size == 0 || !e.nested.Load() {
		t.Fatal("lost a sibling, draft entry or nested store")
	}
}

func TestSourceFirstCensus(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	ctx := t.Context()
	if _, ok := e.first["source"]; !ok {
		t.Fatal("missing verified source stamps")
	}
	putHostFile(t, host, "source", "saved", 0644)
	putHostFile(t, work, "src/draft", "same-size", 0644)
	if err := os.Remove(filepath.Join(work, "src/gone")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, work, "new", "before start", 0644)
	stop, err := e.watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertSource(t, work, "source", "saved")
	assertSource(t, host, "src/draft", "same-size")
	assertSource(t, host, "src/gone", "")
	assertSource(t, host, "new", "before start")
	if e.first != nil {
		t.Fatal("reused the baseline across a second start")
	}
	putHostFile(t, host, "source", "saved again", 0644)
	stop, err = e.watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertSource(t, work, "source", "saved again")
}

func openSourceEdits(ctx context.Context, host, work, stage string, views, private []string, resume bool) (*sourceEdits, error) {
	return openSourceBaseline(ctx, host, work, stage, views, private, resume, nil, false, nil, nil)
}

func (e *sourceEdits) reconcile(ctx context.Context, names []string) (sourceChanges, error) {
	return e.reconcileAt(ctx, names, e.Git)
}

// A new file needs the spelling index of every shared name.
func BenchmarkExchangeNewFile(b *testing.B) {
	for _, files := range []int{20000, 200000} {
		b.Run(fmt.Sprint(files), func(b *testing.B) {
			e := &sourceEdits{authority: sourcePolicy{profile: fsfilter.Profile{Fold: true, Normalize: true}}}
			var err error
			if e.stage, err = safefile.OpenRoot(b.TempDir()); err != nil {
				b.Fatal(err)
			}
			defer e.stage.Close()
			e.Common = make(map[string]sourceVersion, files)
			for i := range files {
				e.Common[fmt.Sprintf("packages/Component%d/src/Index.tsx", i)] = sourceVersion{"sum", 0644}
			}
			e.Original = maps.Clone(e.Common)
			var names, saves time.Duration
			for i := 0; b.Loop(); i++ {
				name := fmt.Sprintf("new%d", i)
				start := time.Now()
				e.sharedName(name) // reconcileAt
				names += time.Since(start)
				next := maps.Clone(e.Common)
				next[name] = sourceVersion{"new", 0644}
				start = time.Now()
				if err := e.saveVersions(next, nil, nil, []string{name}); err != nil {
					b.Fatal(err)
				}
				saves += time.Since(start)
				start = time.Now()
				e.sharedName("Other" + name) // the exchange that recorded it
				names += time.Since(start)
			}
			b.ReportMetric(float64(names.Milliseconds())/float64(b.N), "names-ms/op")
			b.ReportMetric(float64(saves.Milliseconds())/float64(b.N), "save-ms/op")
		})
	}
}

// Many settled files next to many held ones, as after switching a branch.
func BenchmarkRetryHeld(b *testing.B) {
	const files = 5000
	e := &sourceEdits{conflicts: map[string]bool{}}
	var names []string
	for i := range files {
		e.conflicts[fmt.Sprintf("packages/held%d/src/index.ts", i)] = true
		names = append(names, fmt.Sprintf("packages/saved%d/src/index.ts", i))
	}
	names = append(names, "packages/held7")
	conflicts := slices.Clone(names[:files/2])
	for b.Loop() {
		w := sourceWatch{edits: e, pending: map[string]bool{}}
		if w.retryHeld(names, conflicts); len(w.pending) != 1 {
			b.Fatal(w.pending)
		}
	}
}

func TestHeldLinksByFolder(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.editor, e.conflicts = true, map[string]bool{}
	link := func(dir, name, target string) {
		t.Helper()
		putHostFile(t, dir, filepath.Dir(name)+"/file", "same", 0644)
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"a/one", "a/two", "a.b/one", "a/c/one"} {
		link(host, name, "file")
		link(work, name, map[bool]string{true: "other", false: "file"}[name == "a/two" || name == "a/c/one"])
	}
	link(host, "only/host", "file")
	link(work, "work/only", "file")
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	if err := w.exchange(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a/two": heldLink, "a/c/one": heldLink, "only/host": heldLink, "work/only": heldLink}
	if !maps.Equal(e.held.files, want) {
		t.Fatalf("held %v, want %v", e.held.files, want)
	}
}

// The first scan of a session reads every link, as pnpm makes them.
func BenchmarkHoldLinks(b *testing.B) {
	e := &sourceEdits{authority: sourcePolicy{excludes: func(string) (bool, error) { return false, nil }}}
	var links linkCensus
	for side := range e.roots {
		dir := b.TempDir()
		links[side] = map[string]sourceStamp{}
		for i := range 5000 {
			name := fmt.Sprintf("node_modules/.pnpm/p%d/node_modules/dep%d", i/50, i%50)
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0755); err != nil {
				b.Fatal(err)
			}
			if err := os.Symlink("../../target", filepath.Join(dir, name)); err != nil {
				b.Fatal(err)
			}
			links[side][name] = sourceStamp{size: 1}
		}
		var err error
		if e.roots[side], err = safefile.OpenRoot(dir); err != nil {
			b.Fatal(err)
		}
		defer e.roots[side].Close()
	}
	for b.Loop() {
		if e.holdLinks(linkCensus{}, links); len(e.held.files) != 0 {
			b.Fatal(e.held.files)
		}
	}
}

func TestEditorLiveSaveCadence(t *testing.T) {
	// Each side can answer the other as soon as a write lands. A slow
	// policy check in one direction must not delay the next reply.
	w := sourceWatch{edits: &sourceEdits{editor: true}, transferred: true, walk: 35 * time.Millisecond}
	for range 4 {
		if got := w.nextScan(800 * time.Millisecond); got != w.walk {
			t.Fatalf("delay after editor save: %v, want %v", got, w.walk)
		}
	}
	w.transferred = false
	if got := w.nextScan(800 * time.Millisecond); got != 800*time.Millisecond {
		t.Fatalf("lost idle backoff: %v", got)
	}
}

func TestSourceWatchFollowUp(t *testing.T) {
	w := sourceWatch{edits: &sourceEdits{}, transferred: true, walk: time.Millisecond}
	if got := w.nextScan(300 * time.Millisecond); got != 25*time.Millisecond {
		t.Fatalf("delayed formatter reply: %v", got)
	}
	if got := w.nextScan(300 * time.Millisecond); got != 300*time.Millisecond {
		t.Fatalf("sustained writes lost backoff: %v", got)
	}
	for range 2 {
		if got := w.nextScan(10 * time.Millisecond); got != 25*time.Millisecond {
			t.Fatalf("delayed quick save: %v", got)
		}
	}
	w.walk = time.Second
	if got := w.nextScan(2 * time.Second); got != time.Second {
		t.Fatalf("slow walk lost backoff: %v", got)
	}
	w.transferred = false
	if got := w.nextScan(2 * time.Second); got != 2*time.Second {
		t.Fatalf("idle scan lost backoff: %v", got)
	}
}

func TestSourceWatchRenameAtSameCount(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	last, err := e.census(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w := sourceWatch{edits: e, last: last, pending: map[string]bool{}}
	e.conflicts = map[string]bool{}
	for _, root := range []string{host, work} {
		if err := os.Rename(filepath.Join(root, "source"), filepath.Join(root, "renamed")); err != nil {
			t.Fatal(err)
		}
	}
	// A new name and a vanished one must both reach reconciliation.
	if err := w.exchange(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(last) != len(w.last) {
		t.Fatal("rename changed the census size")
	}
	if e.Common["source"] != (sourceVersion{}) {
		t.Fatal("old name survived rename")
	}
	if e.Common["renamed"] == (sourceVersion{}) {
		t.Fatal("new name was missed")
	}
}

func TestSourceWatchSkipsOwnWritesOnly(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	e.conflicts = make(map[string]bool)
	for i, pair := range [][2]string{{host, work}, {work, host}, {host, work}} {
		value := []string{"saved", "other", ""}[i]
		if value == "" {
			if err := os.Remove(filepath.Join(pair[0], "source")); err != nil {
				t.Fatal(err)
			}
		} else {
			putHostFile(t, pair[0], "source", value, 0644)
		}
		if err := w.exchange(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertSource(t, pair[1], "source", value)
		if got := w.nextScan(time.Second); got != max(25*time.Millisecond, w.walk) {
			t.Fatal("fast follow-up must preserve slow scan backoff")
		}
		now, err := e.census(t.Context())
		if err != nil || w.last["source"] != now["source"] {
			t.Fatalf("own transfer scheduled as a new edit at step %d (%v)", i, err)
		}
		if _, kept := w.last["source"]; value == "" && kept {
			t.Fatal("kept deleted file in census")
		}
		if err := w.scan(t.Context()); err != nil || w.nextScan(time.Millisecond) != 150*time.Millisecond {
			t.Fatalf("idle scan did not restore backoff: %v", err)
		}
	}
}

func TestSourceWatchImmediateReply(t *testing.T) {
	for _, tc := range []string{"editor", "formatter", "alias", "symlink", "symlink in work", "renamed"} {
		t.Run(tc, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			e := seedSourcePair(t, host, work, stage)
			e.conflicts = make(map[string]bool)
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			from, to := work, host
			if tc == "formatter" || tc == "symlink in work" {
				from, to = host, work
			}
			outside := t.TempDir()
			putHostFile(t, outside, "other", "original", 0644)
			putHostFile(t, from, "source", "saved06", 0644)
			replaced := false
			hostFilePublishStep = func(step string, _ *os.File, name string) error {
				if replaced || step != "displaced" || name != "source" {
					return nil
				}
				replaced = true
				assertSource(t, to, name, "saved06")
				target, next := filepath.Join(to, name), filepath.Join(to, "next")
				switch tc {
				case "alias":
					return os.Link(target, next)
				case "renamed":
					if err := os.Rename(target, target+".bak"); err != nil {
						return err
					}
					fallthrough
				case "editor", "formatter":
					putHostFile(t, to, "next", "reply07", 0644)
				case "symlink", "symlink in work":
					if err := os.Symlink(filepath.Join(outside, "other"), next); err != nil {
						return err
					}
				}
				return os.Rename(next, target)
			}
			defer func() { hostFilePublishStep = nil }()
			err := w.exchange(t.Context())
			if !replaced {
				t.Fatal("missed the post-exchange save")
			}
			if tc != "editor" && tc != "formatter" {
				if err == nil || len(e.conflicts) != 0 {
					t.Fatalf("unsafe replacement accepted: %v", err)
				}
				assertSource(t, from, "source", "saved06")
				assertSource(t, outside, "other", "original")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertSource(t, to, "source", "reply07")
			if !w.pending["source"] {
				t.Fatal("lost the immediate reply")
			}
			if err := w.exchange(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertSource(t, from, "source", "reply07")
			assertSource(t, to, "source", "reply07")
		})
	}
}

func TestSourceWatchInterruptedReply(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	putHostFile(t, work, "source", "saved06", 0644)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step != "displaced" || name != "source" {
			return nil
		}
		putHostFile(t, host, "next", "reply07", 0644)
		cancel()
		return os.Rename(filepath.Join(host, "next"), filepath.Join(host, name))
	}
	defer func() { hostFilePublishStep = nil }()
	_, err := e.reconcile(ctx, []string{"source", "src/draft"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("second transfer was not interrupted: %v", err)
	}
	hostFilePublishStep = nil
	e.close()
	resumed, err := openSourceEdits(t.Context(), host, work, stage, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.close()
	stop, err := resumed.watch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertSource(t, work, "source", "reply07")
	assertSource(t, host, "source", "reply07")
}

// A build can replace a folder while the tree is being read. One failed
// scan must neither end the sync for the session nor hold back its close.
func TestSourceWatchSurvivesFailedScan(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.editor = true
	stop, err := e.watch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(host, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(locked)
	time.Sleep(700 * time.Millisecond)
	if err := os.Remove(locked); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, "source", "later", 0644)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(filepath.Join(work, "source")); err == nil && string(data) == "later" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync ended after one failed scan:", stop())
		}
	}
	putHostFile(t, work, "source", "reply", 0644)
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	reopen := time.AfterFunc(150*time.Millisecond, func() { _ = os.Remove(locked) })
	defer reopen.Stop()
	if err := stop(); err != nil {
		t.Fatal("the closing scan gave up at once:", err)
	}
	assertSource(t, host, "source", "reply")
}

func TestSourceWatchKeepsFinishedPartOfBatch(t *testing.T) {
	host, work, stage, git := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.editor, e.conflicts = true, map[string]bool{}
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	putHostFile(t, work, "source", "first", 0644)
	putHostFile(t, work, "src/draft", "other", 0644)
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step == "displaced" && name == "source" {
			putHostFile(t, host, "staged", "outside", 0644)
			git("add", "staged")
		}
		return nil
	}
	defer func() { hostFilePublishStep = nil }()
	if err := w.scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	hostFilePublishStep = nil
	assertSource(t, host, "source", "first")
	assertSource(t, host, "src/draft", "unstaged") // staging stopped the batch here
	putHostFile(t, work, "source", "second", 0644)
	if err := w.scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(e.conflicts) != 0 {
		t.Fatalf("one-sided save held as a conflict: %v", e.conflicts)
	}
	assertSource(t, host, "source", "second")
	assertSource(t, host, "src/draft", "other")
}

// A session that ends in the middle of a batch keeps what it moved, too.
func TestSourceBatchKeepsFinishedPartWhenCancelled(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.editor, e.conflicts = true, map[string]bool{}
	putHostFile(t, work, "source", "first", 0644)
	putHostFile(t, work, "src/draft", "other", 0644)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hostFilePublishStep = func(step string, _ *os.File, name string) error {
		if step == "displaced" && name == "source" {
			cancel()
		}
		return nil
	}
	defer func() { hostFilePublishStep = nil }()
	if _, err := e.reconcile(ctx, []string{"source", "src/draft"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("the batch went on: %v", err)
	}
	hostFilePublishStep = nil
	assertSource(t, host, "source", "first")
	assertSource(t, host, "src/draft", "unstaged")
	putHostFile(t, work, "source", "second", 0644)
	result, err := e.reconcile(t.Context(), []string{"source", "src/draft"})
	if err != nil || len(result.Conflicts) != 0 {
		t.Fatalf("one-sided save held as a conflict: %v %v", result.Conflicts, err)
	}
	assertSource(t, host, "source", "second")
}

// The empty folders a file takes the place of go together or not at all.
func TestSourceFolderIsReplacedWholeOrNotAtAll(t *testing.T) {
	folders := []string{"plain", "plain/shut", "plain/shut/below", "plain/shut/below/deep"}
	for _, stop := range []string{"removal", "installation"} {
		t.Run(stop, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			e := seedSourcePair(t, host, work, stage)
			for _, dir := range folders {
				if err := os.Mkdir(filepath.Join(host, dir), 0750); err != nil {
					t.Fatal(err)
				}
			}
			shut := filepath.Join(host, "plain/shut")
			t.Cleanup(func() { _ = os.Chmod(shut, 0700) })
			modes := map[string]os.FileMode{}
			if stop == "removal" {
				modes["plain/shut"] = 0550 // its child cannot be removed
			} else {
				hostFilePublishStep = func(step string, _ *os.File, name string) error {
					if step == "installing" && name == "plain" {
						return ErrHostFilesChanged
					}
					return nil
				}
				t.Cleanup(func() { hostFilePublishStep = nil })
			}
			if modes["plain/shut"] != 0 {
				if err := os.Chmod(shut, modes["plain/shut"]); err != nil {
					t.Fatal(err)
				}
			}
			putHostFile(t, work, "plain", "one file", 0644)
			result, err := e.reconcile(t.Context(), []string{"plain"})
			if err != nil || !slices.Equal(result.Conflicts, []string{"plain"}) {
				t.Fatalf("not held: %v %v", result, err)
			}
			for _, dir := range folders {
				want := cmp.Or(modes[dir], 0750)
				info, err := os.Lstat(filepath.Join(host, dir))
				if err != nil || info.Mode() != os.ModeDir|want {
					t.Fatalf("%s: %v %v", dir, info, err)
				}
			}
		})
	}
}

func TestSourceEditsStagingKeepsOtherSideSkipped(t *testing.T) {
	host, work, stage, git := sourcePair(t)
	git("update-index", "--skip-worktree", "source")
	e := seedSourcePair(t, host, work, stage)
	putHostFile(t, work, "other", "staged", 0644)
	git("-C", work, "add", "other")
	ready, _ := e.independentSaves(t.Context(), []string{"source", "other", "fresh"})
	if !slices.Equal(ready, []string{"fresh"}) {
		t.Fatalf("ready %q", ready)
	}
}

// Every file whose two versions stay different is on the list the thread
// hears about, with its reason, and leaves it once it syncs again.
func TestSourceWatchListsHeldFiles(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	if err := os.Symlink("draft", filepath.Join(host, "src/tool")); err != nil {
		t.Fatal(err)
	}
	e := seedSourcePair(t, host, work, stage)
	e.editor, e.conflicts = true, map[string]bool{}
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	scan := func(want map[string]string) {
		t.Helper()
		if err := w.scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := e.held.files; !maps.Equal(got, want) {
			t.Fatalf("held %v, want %v", got, want)
		}
	}
	scan(nil)
	outside := filepath.Join(t.TempDir(), "outside")
	putHostFile(t, filepath.Dir(outside), "outside", "x", 0644)
	putHostFile(t, host, "source", "mine", 0644)
	putHostFile(t, work, "source", "agent's", 0644)
	putHostFile(t, work, "big.bin", "", 0644)
	if err := os.Truncate(filepath.Join(work, "big.bin"), sourceFileBudget+1); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(host, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("source", filepath.Join(work, "alias")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, `back\slash`, "x", 0644)
	putHostFile(t, work, ".private/new", "hidden", 0644) // private by a rule, not by accident
	putHostFile(t, work, ".mcp.json", "{}", 0644)
	putHostFile(t, work, `.private/a\b`, "hidden", 0644)
	held := map[string]string{"source": heldConflict, "big.bin": heldLarge, "linked": heldHardLink, "alias": heldLink, `back\slash`: heldName}
	scan(held)
	scan(held) // an idle scan neither drops nor adds one
	putHostFile(t, host, "source", "agent's", 0644)
	if err := os.Truncate(filepath.Join(work, "big.bin"), 3); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(outside); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, "linked", "y", 0644)
	if err := os.Symlink("source", filepath.Join(host, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, `back\slash`)); err != nil {
		t.Fatal(err)
	}
	scan(nil)
	e.held.scanned(errors.New("denied"))
	e.held.scanned(errors.New("denied"))
	e.held.since = time.Now().Add(-time.Minute)
	if e.held.stopped() != nil {
		t.Fatal("two failed scans are ordinary during a build")
	}
	e.held.scanned(errors.New("denied"))
	if e.held.stopped() == nil {
		t.Fatal("sync that never succeeds again is not reported")
	}
	e.held.scanned(nil)
	if e.held.stopped() != nil {
		t.Fatal("a scan succeeded")
	}
}

func TestSourceWatchNeverReadsAnOversizedFile(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	e.editor, e.conflicts = true, map[string]bool{}
	w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
	put := func(root, last string, at int64) {
		t.Helper()
		name := filepath.Join(root, "app.db")
		file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE, 0644)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteAt([]byte(last), sourceFileBudget); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, time.Unix(at, 0), time.Unix(at, 0)); err != nil {
			t.Fatal(err)
		}
	}
	put(host, "a", 1000)
	put(work, "a", 1000)
	for _, step := range []struct {
		last string
		at   int64
		want string
	}{{"a", 1000, ""}, {"b", 1000, ""}, {"c", 2000, heldLarge}} {
		put(work, step.last, step.at)
		if err := w.scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Only reading the file could tell that "b" differs.
		if got := e.held.files["app.db"]; got != step.want {
			t.Fatalf("after %+v it is held as %q", step, got)
		}
	}
}

// Saves wait while a held file is compared, and it can be a database that
// changes all day, so past the budget only its size and time count.
func TestHeldFilesAreReadWithinABudget(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	e := seedSourcePair(t, host, work, stage)
	put := func(name, last string, size int64) {
		t.Helper()
		for i, root := range []string{host, work} {
			file, err := os.Create(filepath.Join(root, name))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteAt([]byte{last[i]}, size-1); err != nil {
				t.Fatal(err)
			}
			file.Close()
		}
	}
	stamp := func(name, root string, at int64) {
		t.Helper()
		if err := os.Chtimes(filepath.Join(root, name), time.Unix(at, 0), time.Unix(at, 0)); err != nil {
			t.Fatal(err)
		}
	}
	put("big", "ab", sourceFileBudget+1)
	put("small", "ab", 9)
	put("half", "aa", 6)
	for _, name := range []string{"big", "small", "half"} {
		stamp(name, host, 1000)
		stamp(name, work, 1000)
	}
	same := func(ctx context.Context, name string, budget int64) bool {
		return e.sameUnsupported(ctx, name, false, &budget)
	}
	// Only their contents tell these pairs apart.
	if same(t.Context(), "small", 9) || !same(t.Context(), "small", 8) {
		t.Fatal("a file is read exactly when the budget holds it")
	}
	if !same(t.Context(), "big", sourceFileBudget) {
		t.Fatal("read a file over the limit")
	}
	stamp("big", work, 2000)
	if same(t.Context(), "big", sourceFileBudget) {
		t.Fatal("a changed file over the limit counts as equal")
	}
	stamp("half", work, 2000)
	budget := int64(9)
	if !e.sameUnsupported(t.Context(), "half", false, &budget) || budget != 3 || e.sameUnsupported(t.Context(), "half", false, &budget) {
		t.Fatal("the files of one exchange do not share its budget")
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if same(stopped, "half", 9) {
		t.Fatal("read on after the session ended")
	}
}

// A module that grows into a package keeps its name: source becomes source/a.
func TestSourceWatchFileBecomesFolder(t *testing.T) {
	for _, direction := range []string{"to host", "to work"} {
		t.Run(direction, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			e := seedSourcePair(t, host, work, stage)
			e.editor, e.conflicts = true, map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			from, to := work, host
			if direction == "to work" {
				from, to = host, work
			}
			become := func(name string) {
				t.Helper()
				if err := os.Remove(filepath.Join(from, name)); err != nil {
					t.Fatal(err)
				}
				putHostFile(t, from, name+"/a", "part a", 0644)
				putHostFile(t, from, name+"/deep/b", "part b", 0644)
			}
			become("source")
			if err := w.scan(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertSource(t, to, "source/a", "part a")
			assertSource(t, to, "source/deep/b", "part b")
			if len(e.conflicts) != 0 || e.Common["source"].Sum != "" {
				t.Fatal("kept the replaced file", e.conflicts)
			}
			// An edit on the other side keeps its file, and says so.
			putHostFile(t, to, "src/gone", "edited", 0644)
			become("src/gone")
			if err := w.scan(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertSource(t, to, "src/gone", "edited")
			for _, name := range []string{"src/gone", "src/gone/a", "src/gone/deep/b"} {
				if !e.conflicts[name] {
					t.Fatalf("%s is not held: %v", name, e.conflicts)
				}
			}
			if err := os.Remove(filepath.Join(to, "src/gone")); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := w.scan(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			assertSource(t, to, "src/gone/a", "part a")
			assertSource(t, to, "src/gone/deep/b", "part b")
			if len(e.conflicts) != 0 {
				t.Fatalf("a settled folder stayed held: %v", e.conflicts)
			}
			// A link at the name is still never followed or replaced.
			other := t.TempDir()
			if err := os.Remove(filepath.Join(to, "src/draft")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, filepath.Join(to, "src/draft")); err != nil {
				t.Fatal(err)
			}
			become("src/draft")
			if err := w.scan(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertSource(t, other, "a", "")
			if _, err := os.Readlink(filepath.Join(to, "src/draft")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSourceWatchFolderBecomesFile(t *testing.T) {
	for _, direction := range []string{"to host", "to work"} {
		t.Run(direction, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			for _, dir := range []string{"plain", "edited", "kept", "nested/deep"} {
				putHostFile(t, host, dir+"/a", "part a", 0644)
				putHostFile(t, host, dir+"/sub/b", "part b", 0644)
			}
			e := seedSourcePair(t, host, work, stage)
			e.editor, e.conflicts = true, map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			from, to := work, host
			if direction == "to work" {
				from, to = host, work
			}
			become := func(name string) {
				t.Helper()
				if err := os.RemoveAll(filepath.Join(from, name)); err != nil {
					t.Fatal(err)
				}
				putHostFile(t, from, name, "one file", 0644)
			}
			scan := func(times int) {
				t.Helper()
				for range times {
					if err := w.scan(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			}
			// An empty folder left beside the files goes with them.
			if err := os.MkdirAll(filepath.Join(to, "plain/empty/below"), 0755); err != nil {
				t.Fatal(err)
			}
			become("plain")
			become("nested/deep")
			scan(1)
			assertSource(t, to, "plain", "one file")
			assertSource(t, to, "nested/deep", "one file")
			if len(e.conflicts) != 0 || e.Common["plain/a"].Sum != "" || e.Common["plain"].Sum == "" {
				t.Fatal("kept the replaced folder", e.conflicts)
			}
			// An edit in the other folder keeps it, and says so.
			putHostFile(t, to, "edited/a", "edited", 0644)
			become("edited")
			scan(2)
			assertSource(t, to, "edited/a", "edited")
			if !e.conflicts["edited"] || !e.conflicts["edited/a"] || len(e.conflicts) != 2 {
				t.Fatalf("held: %v", e.conflicts)
			}
			if err := os.Remove(filepath.Join(to, "edited/a")); err != nil {
				t.Fatal(err)
			}
			scan(2)
			assertSource(t, to, "edited", "one file")
			if len(e.conflicts) != 0 {
				t.Fatalf("a settled folder stayed held: %v", e.conflicts)
			}
			// A file the box may not see keeps its folder until it is gone.
			putHostFile(t, to, "kept/.env", "secret", 0600)
			become("kept")
			scan(2)
			assertSource(t, to, "kept/.env", "secret")
			if !e.conflicts["kept"] || len(e.conflicts) != 1 {
				t.Fatalf("held: %v", e.conflicts)
			}
			if err := os.Remove(filepath.Join(to, "kept/.env")); err != nil {
				t.Fatal(err)
			}
			scan(2)
			assertSource(t, to, "kept", "one file")
			if len(e.conflicts) != 0 {
				t.Fatalf("an emptied folder stayed held: %v", e.conflicts)
			}
			// A link in the folder is neither followed nor removed.
			other := t.TempDir()
			putHostFile(t, other, "a", "outside", 0644)
			if err := os.Symlink(other, filepath.Join(to, "src/link")); err != nil {
				t.Fatal(err)
			}
			become("src")
			scan(1)
			assertSource(t, other, "a", "outside")
			if _, err := os.Readlink(filepath.Join(to, "src/link")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// One redirected path must not become a write to its target or stop
// ordinary saves beside it, whichever checkout is receiving an edit.
func TestSourceWatchKeepsLinksPrivate(t *testing.T) {
	for _, direction := range []string{"to host", "to work"} {
		t.Run(direction, func(t *testing.T) {
			host, work, stage, _ := sourcePair(t)
			if err := os.Symlink("draft", filepath.Join(host, "src", "tool")); err != nil {
				t.Fatal(err)
			}
			e := seedSourcePair(t, host, work, stage)
			e.conflicts = make(map[string]bool)
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			from, to := work, host
			if direction == "to work" {
				from, to = host, work
			}
			other := t.TempDir()
			putHostFile(t, other, "file", "untouched", 0644)
			for name, target := range map[string]string{"src/leaf": filepath.Join(other, "file"), "src/dir": other} {
				if err := os.Symlink(target, filepath.Join(to, name)); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"src/leaf", "src/dir/file", "src/neighbor"} {
				putHostFile(t, from, name, "save", 0644)
			}
			if err := w.exchange(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertSource(t, other, "file", "untouched")
			assertSource(t, to, "src/neighbor", "save")
			for _, dir := range []string{host, work} {
				if link, err := os.Readlink(filepath.Join(dir, "src/tool")); err != nil || link != "draft" {
					t.Fatalf("lost relative link: %q %v", link, err)
				}
				assertSource(t, dir, "src/tool", "unstaged")
			}
			for _, name := range []string{"src/leaf", "src/dir"} {
				if _, err := os.Readlink(filepath.Join(to, name)); err != nil {
					t.Fatal(err)
				}
			}
			assertSource(t, from, "src/leaf", "save")
			assertSource(t, from, "src/dir/file", "save")
		})
	}
}

func TestIgnoredHiddenSourceLinks(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	link := func(rel, target string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(host, rel)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(host, rel)); err != nil {
			t.Fatal(err)
		}
	}
	link(".private/build", "../src")
	link(".private/cache", filepath.Join(t.TempDir(), "missing", "provider"))
	link(".private/output", "../src/output")
	link(".private/draft", "build/draft")
	if _, err := captureSourceSnapshot(t.Context(), host, ignoredProfile(host)); err == nil || !strings.Contains(err.Error(), ".private/draft") {
		t.Fatalf("accepted an alias to a readable file: %v", err)
	}
	if err := os.Remove(filepath.Join(host, ".private/draft")); err != nil {
		t.Fatal(err)
	}
	if _, err := captureFilesystemSnapshot(host, ignoredProfile(host), nil, nil); err == nil || !strings.Contains(err.Error(), ".private/build") {
		t.Fatalf("mounted source accepted directory alias: %v", err)
	}
	e := seedSourcePair(t, host, work, stage)
	if _, err := os.Lstat(filepath.Join(work, ".private")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copied hidden tree: %v", err)
	}
	putHostFile(t, work, "src/output", "private", 0644)
	putHostFile(t, work, "src/ordinary", "visible", 0644)
	if _, err := e.reconcile(t.Context(), []string{"src/output", "src/ordinary"}); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "src/output", "")
	assertSource(t, host, "src/ordinary", "visible")
	before, err := captureSourceSnapshot(t.Context(), host, ignoredProfile(host))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, ".private/output")); err != nil {
		t.Fatal(err)
	}
	link(".private/output", "../src/moved")
	if err := before.revalidateFull(); err != admissionChange("") {
		t.Fatalf("expected changed source policy, got %v", err)
	}
	if _, err := (snapshotScope{sourceOnly: true}).rememberChecked(t.Context(), host, ignoredProfile(host), nil, before); err != admissionChange("") {
		t.Fatalf("merged baseline accepted a changed policy: %v", err)
	}
	s, err := captureSourceSnapshot(t.Context(), host, ignoredProfile(host))
	if err != nil {
		t.Fatal(err)
	}
	now, err := sourceRules(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sourceAuthority(s, now) == e.Policy || now.eligible("src/moved", true) || now.allows("src/moved") {
		t.Fatal("retargeting an omitted link did not change source protection")
	}
	putHostFile(t, host, "src/moved", "host only", 0644)
	if err := s.revalidate(); err == nil || !strings.Contains(err.Error(), ".private/output") {
		t.Fatalf("allowed new readable destination: %v", err)
	}
}

func TestIgnoredHiddenSourceKeepsExplicitProtections(t *testing.T) {
	host, _, _, _ := sourcePair(t)
	putHostFile(t, host, ".coopignore", ".private/config\n", 0644)
	putHostFile(t, host, ".private/hidden", "private", 0644)
	for _, name := range []string{".private/config", ".private/.env"} {
		if err := os.Symlink("../src", filepath.Join(host, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := captureSourceSnapshot(t.Context(), host, ignoredProfile(host)); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("did not reject %s: %v", name, err)
		}
	}
}

func TestSourceBaselineRechecksWithdrawnPolicy(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	putHostFile(t, host, ".coopignore", "src/ordinary\n", 0644)
	putHostFile(t, host, "src/ordinary", "content", 0644)
	scope := snapshotScope{sourceOnly: true, listings: &directoryListings{}}
	profile := ignoredProfile(host)
	before, err := scope.capture(host, profile, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, ".coopignore"), []byte("# changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, err = openSourceBaseline(t.Context(), host, work, stage, nil, nil, false, nil, false, nil, before)
	var changed admissionChange
	if !errors.As(err, &changed) {
		t.Fatalf("expected a retry on policy change, got %v", err)
	}
}

func TestSourceBaselineRechecksReplacedAlias(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	putHostFile(t, host, "src/.env", "private", 0600)
	scope := snapshotScope{sourceOnly: true, listings: &directoryListings{}}
	before, err := scope.capture(host, ignoredProfile(host), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(host, "src/draft")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(host, "src/.env"), target); err != nil {
		t.Fatal(err)
	}
	_, err = openSourceBaseline(t.Context(), host, work, stage, nil, nil, false, nil, false, nil, before)
	var changed admissionChange
	if !errors.As(err, &changed) {
		t.Fatalf("expected a retry on replacement with a hidden alias, got %v", err)
	}
}

// Sync never carries a link, and a folder's permissions are no save. Either
// can be all that keeps a file from the place of a folder.
func TestSourceWatchRetriesBlockedFolder(t *testing.T) {
	change := func(name string, args ...string) error {
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %v: %w\n%s", name, args, err, out)
		}
		return nil
	}
	// How to keep the folder in place, and how to let go of it.
	blocks := map[string][2]func(top string) error{
		"link": {
			func(top string) error { return os.Symlink("nowhere", filepath.Join(top, "kept/below/link")) },
			func(top string) error { return os.Remove(filepath.Join(top, "kept/below/link")) },
		},
		"read-only parent": {
			func(top string) error { return os.Chmod(top, 0500) },
			func(top string) error { return os.Chmod(top, 0755) },
		},
	}
	if runtime.GOOS == "darwin" {
		for name, at := range map[string]string{"immutable parent": "", "immutable folder": "kept"} {
			blocks[name] = [2]func(string) error{
				func(top string) error { return change("chflags", "uchg", filepath.Join(top, at)) },
				func(top string) error { return change("chflags", "nouchg", filepath.Join(top, at)) },
			}
		}
		blocks["access list"] = [2]func(string) error{
			func(top string) error {
				return errors.Join(change("chmod", "+a", "everyone deny delete", filepath.Join(top, "kept")), change("chmod", "+a", "everyone deny delete_child", top))
			},
			func(top string) error { return change("chmod", "-RN", top) },
		}
	}
	for scenario, block := range blocks {
		t.Run(scenario, func(t *testing.T) {
			if scenario != "link" && os.Geteuid() == 0 {
				t.Skip("root can remove from a read-only folder")
			}
			host, work, stage, _ := sourcePair(t)
			putHostFile(t, host, "top/kept/below/a", "start", 0644)
			e := seedSourcePair(t, host, work, stage)
			e.editor, e.conflicts = true, map[string]bool{}
			w := sourceWatch{edits: e, last: e.first, pending: map[string]bool{}}
			scan := func(times int) {
				t.Helper()
				for range times {
					if err := w.scan(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			}
			scan(1)
			top := filepath.Join(host, "top")
			t.Cleanup(func() { _ = block[1](top) })
			if err := block[0](top); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(work, "top/kept")); err != nil {
				t.Fatal(err)
			}
			putHostFile(t, work, "top/kept", "one file", 0644)
			scan(3)
			if !holdsFolder(e.roots[0], "top/kept") || !e.conflicts["top/kept"] {
				t.Fatalf("held: %v", e.conflicts)
			}
			scan(1)
			if len(w.pending) != 0 {
				t.Fatalf("compares again while nothing changed: %v", w.pending)
			}
			if err := block[1](top); err != nil {
				t.Fatal(err)
			}
			scan(2)
			assertSource(t, host, "top/kept", "one file")
			if len(e.conflicts) != 0 || len(w.blocked) != 0 {
				t.Fatalf("still held: %v %v", e.conflicts, w.blocked)
			}
		})
	}
}

package box

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestIsolatedProviderHomesFollowTheForkGeneration(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "provider fixture")
	first, id := isolatedMountFixture(t, repo)
	second, _ := namedIsolatedMountFixture(t, repo, "sibling")
	ordinary, _ := newForkWorkspace(t, repo, "ordinary")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(first, alias); err != nil {
		t.Fatal(err)
	}
	home := func(project, account string, acp bool) string {
		t.Helper()
		dir, err := PrepareNativeHome(t.Context(), cfg, "codex", account, project, acp)
		if err != nil {
			t.Fatal(err)
		}
		if selected, err := NativeHomePath(cfg, "codex", account, project, acp); err != nil || selected != dir {
			t.Fatalf("lookup = %q, %v, launch = %q", selected, err, dir)
		}
		return dir
	}
	threads := func(project string) string {
		t.Helper()
		dir, err := ACPThreadBindingsDir(cfg, project)
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	firstBindings := threads(first)
	if firstBindings != threads(alias) || firstBindings == threads(repo) || firstBindings == threads(second) || threads(ordinary) != threads(repo) {
		t.Fatal("editor bindings did not follow the fork")
	}
	var retired, kept []string
	for _, acp := range []bool{false, true} {
		a, b, parent := home(first, "work", acp), home(second, "work", acp), home(repo, "work", acp)
		if a == b || a == parent || b == parent || home(ordinary, "work", acp) != parent {
			t.Fatalf("unexpected fork homes (acp=%v) %q, %q, %q", acp, a, b, parent)
		}
		if err := os.WriteFile(filepath.Join(a, "note"), []byte("draft"), 0o600); err != nil {
			t.Fatal(err)
		}
		if a != home(alias, "work", acp) || a != home(first, "work", acp) || (a == home(first, "personal", acp)) != acp {
			t.Fatalf("unexpected account or reopen behavior (acp=%v)", acp)
		}
		for _, dir := range []string{b, parent} {
			if _, err := os.Stat(filepath.Join(dir, "note")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("sibling or parent sees the fork's draft: %v", err)
			}
		}
		retired = append(retired, a)
		kept = append(kept, b, parent)
	}
	retired = append(retired, home(first, "personal", false))
	if stores, err := HistoryStores(cfg, "codex", "work"); err != nil || len(stores) != 3 {
		t.Fatalf("native history = %v, %v", stores, err)
	}
	if stores, err := ACPHistoryStores(cfg, "codex"); err != nil || len(stores) != 3 {
		t.Fatalf("editor history = %v, %v", stores, err)
	}
	unlock, err := forkspace.LockState(repo, id.Name)
	if err != nil {
		t.Fatal(err)
	}
	err = forkspace.RemoveGenerationIfMatchesLocked(repo, id)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(first); err != nil {
		t.Fatal(err)
	}
	next, _ := isolatedMountFixture(t, repo)
	replacement := home(next, "work", false)
	if next != first || replacement == retired[0] || threads(next) == firstBindings {
		t.Fatal("a reused fork name inherited its former history")
	}
	kept = append(kept, replacement, threads(next))
	now := time.Now()
	sweep := func(at time.Time, mounts fakeMounts, want int) {
		t.Helper()
		if got, err := SweepGoneProjectHomes(t.Context(), mounts, cfg, at); err != nil || got != want {
			t.Fatalf("sweep = %d, %v, want %d", got, err, want)
		}
	}
	sweep(now, fakeMounts{}, 0)
	later := now.Add(GoneProjectHomeKept + time.Hour)
	sweep(later, fakeMounts{sources: map[string]runtime.MountHolder{retired[1]: {Container: "busy"}}}, 2)
	if _, err := os.Stat(firstBindings); err != nil {
		t.Fatalf("removed active bindings: %v", err)
	}
	sweep(later, fakeMounts{}, 1)
	for _, dir := range append(retired, firstBindings) {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired path %s: %v", dir, err)
		}
	}
	for _, dir := range kept {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("removed current path %s: %v", dir, err)
		}
	}
}

// Simulate the private anchor and workspace marker left by a v4 creation interrupted
// before publishing the record. Recovery and later launches must both find the old home.
func TestOlderIsolatedForkKeepsResumeAndEditorBindings(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "older fork")
	const name = "existing"
	ws, base := isolatedCloneFixture(t, repo, name)
	generation := forkspace.NewGeneration()
	unlock, err := forkspace.LockState(repo, name)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	anchor := filepath.Join(forkspace.StateDir(repo), "generation-"+string(generation)+"-isolated-"+base+".anchor")
	body := "coop-fork-generation-v4-isolated\n" + name + "\n" + string(generation) + "\n" + base + "\n"
	if err := os.WriteFile(anchor, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(anchor, filepath.Join(ws, forkspace.GenerationMarkerName)); err != nil {
		t.Fatal(err)
	}
	parent, err := PrepareNativeHome(t.Context(), cfg, "claude", "work", repo, false)
	if err != nil {
		t.Fatal(err)
	}
	const id = "0254884b-ad94-4a6e-a596-3791780c4813"
	dir := filepath.Join(parent, "projects", agents.ClaudeProjectKey(ws))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript, _ := json.Marshal(map[string]string{"cwd": ws, "sessionId": id})
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), transcript, 0o600); err != nil {
		t.Fatal(err)
	}
	if identity, err := forkspace.EnsureIsolatedGenerationLocked(repo, name); err != nil || identity.Generation != generation {
		t.Fatalf("restore v4: %v %v", identity, err)
	}
	bindings, err := ACPThreadBindingsDir(cfg, repo)
	if err != nil {
		t.Fatal(err)
	}
	// Preserve a failed first attempt. Neither a half-copy nor an editor
	// binding from that attempt may become the published version.
	unpublished, err := NativeHomePath(cfg, "claude", "work", ws, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unpublished, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unpublished, "partial"), []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	claude, _ := agents.Get("claude")
	for range 2 {
		identity, err := forkspace.EnsureIsolatedGenerationLocked(repo, name)
		if err != nil || identity.Generation != generation {
			t.Fatalf("reopen = %v, %v", identity, err)
		}
		home, err := PrepareNativeHome(t.Context(), cfg, "claude", "work", ws, false)
		if err != nil || home == parent {
			t.Fatalf("reopened home = %q, %v", home, err)
		}
		if _, ok := claude.Resume(cfg, home, ws, id); !ok {
			t.Fatal("lost the existing conversation")
		}
		if dir, err := ACPThreadBindingsDir(cfg, ws); err != nil || dir == bindings {
			t.Fatalf("reopened bindings = %q, %v", dir, err)
		}
	}
	if remnants, _ := filepath.Glob(filepath.Join(filepath.Dir(unpublished), ".home-abandoned-*", "partial")); len(remnants) != 1 {
		t.Fatalf("lost partial home %v", remnants)
	}
	if _, err := os.Stat(filepath.Join(unpublished, "partial")); !os.IsNotExist(err) {
		t.Fatal("published partial home")
	}
	if data, err := os.ReadFile(filepath.Join(dir, id+".jsonl")); err != nil || string(data) != string(transcript) {
		t.Fatal("source transcript changed")
	}
	acp, err := PrepareNativeHome(t.Context(), cfg, "claude", "work", repo, true)
	if err != nil {
		t.Fatal(err)
	}
	bucket := filepath.Join(acp, "projects", agents.ClaudeProjectKey(ws))
	if err := os.MkdirAll(bucket, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bucket, id+".jsonl"), transcript, 0600); err != nil {
		t.Fatal(err)
	}
	dst, err := ACPThreadBindingsDir(cfg, ws)
	if err != nil {
		t.Fatal(err)
	}
	source, ids, err := LegacyACPThreads(t.Context(), cfg, ws, dst, func(string) bool { return false })
	if err != nil || source != bindings || !ids["claude"][id] {
		t.Fatalf("editor import: %s %v, %v", source, ids, err)
	}
	editor, err := PrepareNativeHome(t.Context(), cfg, "claude", "other", ws, true)
	if err != nil || editor == acp {
		t.Fatalf("account switch: %s %v", editor, err)
	}
	if _, ok := claude.Resume(cfg, editor, ws, id); !ok {
		t.Fatal("lost editor conversation during account switch")
	}
	if _, ids, err := LegacyACPThreads(t.Context(), cfg, ws, dst, func(string) bool { return true }); err != nil || len(ids) != 0 {
		t.Fatalf("repeated migration: %v %v", ids, err)
	}
}

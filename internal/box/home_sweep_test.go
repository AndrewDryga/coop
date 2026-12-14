package box

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// makeAgentHome lays out a home as prepareNativeHome publishes it, for project, last used at used.
// An empty owner writes no owner.json; "garbage" writes one that does not decode.
func makeAgentHome(t *testing.T, cfg *config.Config, provider, account, project string, acp bool, owner string, used time.Time) string {
	t.Helper()
	dir := filepath.Join(cfg.ConfigDir, provider, "native-homes", account, historyKeyOf(project))
	if acp {
		dir = filepath.Join(cfg.ConfigDir, provider, "acp-homes", historyKeyOf(project))
		account = ""
	}
	if err := os.MkdirAll(filepath.Join(dir, "home", ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "home", ".codex", "session.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	switch owner {
	case "valid":
		data, _ := json.Marshal(nativeHomeOwner{Version: 1, Provider: provider, Account: account, Project: project, ACP: acp})
		if err := os.WriteFile(filepath.Join(dir, "owner.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	case "garbage":
		if err := os.WriteFile(filepath.Join(dir, "owner.json"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(dir, "home"), filepath.Join(dir, "owner.json"), dir} {
		if err := os.Chtimes(path, used, used); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSweepGoneProjectHomes(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old, recent := now.Add(-GoneProjectHomeKept-time.Hour), now.Add(-time.Hour)
	gone := filepath.Join(scratch, "gone")
	present := filepath.Join(scratch, "present")
	if err := os.Mkdir(present, 0o700); err != nil {
		t.Fatal(err)
	}

	goneNative := makeAgentHome(t, cfg, "codex", "personal", gone, false, "valid", old)
	goneACP := makeAgentHome(t, cfg, "claude", "", gone, true, "valid", old)
	bindings := filepath.Join(cfg.ConfigDir, "acp-threads", historyKeyOf(gone))
	if err := os.MkdirAll(filepath.Join(bindings, "bindings"), 0o700); err != nil {
		t.Fatal(err)
	}
	keep := map[string]string{
		"its project exists":             makeAgentHome(t, cfg, "codex", "personal", present, false, "valid", old),
		"used within 30 days":            makeAgentHome(t, cfg, "codex", "personal", filepath.Join(scratch, "recent"), false, "valid", recent),
		"a box mounts it":                makeAgentHome(t, cfg, "codex", "work", filepath.Join(scratch, "mounted"), false, "valid", old),
		"owner.json is missing":          makeAgentHome(t, cfg, "codex", "personal", filepath.Join(scratch, "no-owner"), false, "", old),
		"owner.json is unreadable":       makeAgentHome(t, cfg, "claude", "", filepath.Join(scratch, "garbage"), true, "garbage", old),
		"owner.json names other project": makeAgentHome(t, cfg, "claude", "", filepath.Join(scratch, "other"), true, "valid", old),
	}
	// A record moved under another project's key names a project that is not this folder's.
	moved := filepath.Join(filepath.Dir(keep["owner.json names other project"]), historyKeyOf(filepath.Join(scratch, "elsewhere")))
	if err := os.Rename(keep["owner.json names other project"], moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(moved, old, old); err != nil {
		t.Fatal(err)
	}
	keep["owner.json names other project"] = moved
	credentials := filepath.Join(cfg.ConfigDir, "codex", "credentials", "personal", "authority.json")
	if err := os.MkdirAll(filepath.Dir(credentials), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentials, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	keep["the account's credentials"] = credentials
	mounts := fakeMounts{sources: map[string]runtime.MountHolder{
		filepath.Join(keep["a box mounts it"], "home"): {Container: "coop-box"},
	}}

	// A runtime that cannot say what is mounted removes nothing.
	if n, err := SweepGoneProjectHomes(context.Background(), fakeMounts{err: errors.New("daemon down")}, cfg, now); n != 0 || !errors.Is(err, ErrMountsUnknown) {
		t.Fatalf("sweep without a mount listing = %d, %v", n, err)
	}
	if _, err := os.Stat(goneNative); err != nil {
		t.Fatalf("a sweep without a mount listing removed a home: %v", err)
	}

	removed, err := SweepGoneProjectHomes(context.Background(), mounts, cfg, now)
	if err != nil || removed != 2 {
		t.Fatalf("sweep = %d, %v; want 2 removed", removed, err)
	}
	for _, dir := range []string{goneNative, goneACP, bindings} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s survived its project being gone for 30 days: %v", dir, err)
		}
	}
	for why, path := range keep {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("a home kept because %s was removed: %v", why, err)
		}
	}
}

// Every launch of a published home stamps its owner record, so a home is judged from its last use.
func TestNativeHomeLaunchStampsItsUse(t *testing.T) {
	cfg, repo := &config.Config{ConfigDir: t.TempDir()}, t.TempDir()
	home, err := prepareNativeHome(context.Background(), cfg, "codex", "personal", repo, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	owner := filepath.Join(filepath.Dir(home), "owner.json")
	old := time.Now().Add(-2 * GoneProjectHomeKept)
	if err := os.Chtimes(owner, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareNativeHome(context.Background(), cfg, "codex", "personal", repo, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(owner); err != nil || time.Since(info.ModTime()) > time.Hour {
		t.Fatalf("a launch did not stamp the home's use: %v, %v", info, err)
	}
}

func TestGoneProjectOnDetachedVolumeIsKept(t *testing.T) {
	for _, root := range volumeRoots {
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		project := filepath.Join(root, "coop-test-disk-not-attached", "repo")
		if !onDetachedVolume(project) {
			t.Fatalf("%s reads as on an attached disk", project)
		}
		if onDetachedVolume("/private/tmp/coop-gone/repo") || onDetachedVolume(filepath.Join(t.TempDir(), "gone")) {
			t.Fatal("a scratch folder reads as on a detached disk")
		}
		cfg := &config.Config{ConfigDir: t.TempDir()}
		dir := makeAgentHome(t, cfg, "codex", "personal", project, false, "valid", time.Now().Add(-2*GoneProjectHomeKept))
		if n, err := SweepGoneProjectHomes(context.Background(), fakeMounts{}, cfg, time.Now()); n != 0 || err != nil {
			t.Fatalf("sweep = %d, %v", n, err)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("the home of a project on a detached disk was removed: %v", err)
		}
		return
	}
	t.Skip("no volume root on this host")
}

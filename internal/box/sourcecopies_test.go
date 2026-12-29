package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
)

func TestRepositoryCopiesContainSources(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	for _, artifact := range []struct {
		name string
		path string
		dir  bool
	}{
		{"skills", ".agent/skills", true},
		{"settings", ".agent/claude/settings.json", false},
		{"hooks", ".agent/claude/hooks", true},
	} {
		for _, kind := range []string{"regular", "outside", "relative inside", "absolute inside"} {
			t.Run(artifact.name+"/"+kind, func(t *testing.T) {
				repo := t.TempDir()
				source := filepath.Join(repo, artifact.path)
				if kind == "regular" {
					content := source
					if artifact.dir {
						content = filepath.Join(source, "SKILL.md")
					}
					writeCopyFixture(t, content, "synthetic-source-canary")
				} else {
					target := filepath.Join(repo, "source")
					if kind == "outside" {
						target = filepath.Join(t.TempDir(), "source")
					}
					content := target
					if artifact.dir {
						content = filepath.Join(target, "SKILL.md")
					}
					if err := os.MkdirAll(filepath.Dir(content), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(content, []byte("synthetic-source-canary"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
						t.Fatal(err)
					}
					link := target
					if kind == "relative inside" {
						var err error
						link, err = filepath.Rel(filepath.Dir(source), target)
						if err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Symlink(link, source); err != nil {
						t.Fatal(err)
					}
				}
				var mounts []extraMount
				var dirs []string
				var err error
				if artifact.name == "skills" {
					mounts, dirs, err = synthSkillsMounts(repo, "/home/node", copies, []string{"codex"})
				} else {
					mounts, dirs, err = synthHomeFallbackMounts(repo, "/home/node", copies, []string{"claude"})
				}
				for _, dir := range dirs {
					t.Cleanup(func() { _ = os.RemoveAll(dir) })
				}
				if kind == "outside" {
					if err == nil || len(mounts) != 0 || len(dirs) != 0 {
						t.Fatalf("outside source exposed: mounts=%v dirs=%v err=%v", mounts, dirs, err)
					}
					return
				}
				if err != nil || len(mounts) != 1 {
					t.Fatalf("safe source: mounts=%v err=%v", mounts, err)
				}
				copied := mounts[0].host
				if artifact.dir {
					copied = filepath.Join(copied, "SKILL.md")
				}
				if data, err := os.ReadFile(copied); err != nil || string(data) != "synthetic-source-canary" {
					t.Fatalf("copy = %q, %v", data, err)
				}
			})
		}
	}
}

func writeCopyFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryCopiesRejectAncestorEscape(t *testing.T) {
	copies := copyParent(t)
	repo, outside := t.TempDir(), t.TempDir()
	writeCopyFixture(t, filepath.Join(outside, "skills", "SKILL.md"), "outside-canary")
	writeCopyFixture(t, filepath.Join(outside, "claude", "settings.json"), "outside-canary")
	if err := os.Symlink(outside, filepath.Join(repo, ".agent")); err != nil {
		t.Fatal(err)
	}
	if mounts, _, err := synthSkillsMounts(repo, "/home/node", copies, []string{"codex"}); err == nil || len(mounts) != 0 {
		t.Fatalf("ancestor skills escape: %v, %v", mounts, err)
	}
	if mounts, _, err := synthHomeFallbackMounts(repo, "/home/node", copies, []string{"claude"}); err == nil || len(mounts) != 0 {
		t.Fatalf("ancestor fallback escape: %v, %v", mounts, err)
	}
	if mounts, _, err := synthHomeFallbackMounts(repo, "/home/node", copies, []string{"codex"}); err != nil || len(mounts) != 0 {
		t.Fatalf("inactive provider became a prerequisite: %v, %v", mounts, err)
	}
}

func TestRepositoryCopiesValidateRelocatedLinks(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	for _, kind := range []string{"relative", "absolute", "outside", "dangling", "cyclic"} {
		t.Run(kind, func(t *testing.T) {
			repo := t.TempDir()
			source := filepath.Join(repo, ".agent", "skills")
			writeCopyFixture(t, filepath.Join(source, "SKILL.md"), "inside")
			target := "SKILL.md"
			switch kind {
			case "absolute":
				var err error
				target, err = filepath.EvalSymlinks(filepath.Join(source, "SKILL.md"))
				if err != nil {
					t.Fatal(err)
				}
			case "outside":
				target = filepath.Join(t.TempDir(), "canary")
				writeCopyFixture(t, target, "outside")
			case "dangling":
				target = "missing"
			case "cyclic":
				target = "alias"
			}
			if err := os.Symlink(target, filepath.Join(source, "alias")); err != nil {
				t.Fatal(err)
			}
			mounts, dirs, err := synthSkillsMounts(repo, "/home/node", copies, []string{"codex", "antigravity"})
			for _, dir := range dirs {
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
			}
			if kind != "relative" && kind != "absolute" {
				if err == nil || len(mounts) != 0 || len(dirs) != 0 {
					t.Fatalf("invalid copied link exposed: %v %v %v", mounts, dirs, err)
				}
				return
			}
			if err != nil || len(mounts) != 2 {
				t.Fatalf("safe copied link refused: %v %v", mounts, err)
			}
			for _, mount := range mounts {
				link := filepath.Join(mount.host, "alias")
				if data, err := os.ReadFile(link); err != nil || string(data) != "inside" {
					t.Fatalf("relocated link = %q, %v", data, err)
				}
				if _, err := os.Readlink(link); err != nil {
					t.Fatalf("safe link was not preserved: %v", err)
				}
			}
		})
	}
}

func TestRepositoryCopiesKeepProtectedDescendantsOutOfEverySyntheticHome(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	repo := t.TempDir()
	skills := filepath.Join(repo, ".agent", "skills")
	writeCopyFixture(t, filepath.Join(skills, "SKILL.md"), "public skill")
	writeCopyFixture(t, filepath.Join(skills, ".env"), "TOP_SECRET=1")
	writeCopyFixture(t, filepath.Join(skills, "private", ".coopignore"), "token.txt\n")
	writeCopyFixture(t, filepath.Join(skills, "private", "token.txt"), "private token")

	mounts, dirs, err := synthSkillsMounts(repo, "/home/node", copies, []string{"codex", "antigravity"})
	for _, dir := range dirs {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	if err != nil || len(mounts) != 2 {
		t.Fatalf("synthetic skill mounts = %v, %v", mounts, err)
	}
	for _, mount := range mounts {
		if data, err := os.ReadFile(filepath.Join(mount.host, "SKILL.md")); err != nil || string(data) != "public skill" {
			t.Fatalf("public skill in %s = %q, %v", mount.host, data, err)
		}
		for _, hidden := range []string{".env", filepath.Join("private", "token.txt")} {
			if _, err := os.Lstat(filepath.Join(mount.host, hidden)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("protected %s appeared in %s: %v", hidden, mount.host, err)
			}
		}
	}
}

func TestRepositoryCopiesApplyAliasAndTargetSecretRules(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	for _, policy := range []struct {
		name, location, rule string
	}{
		{"alias rule", ".coopignore", ".agent/skills/private.txt\n.agent/skills/nested/private.txt\n"},
		{"target rule", "source/.coopignore", "private.txt\nnested/private.txt\n"},
	} {
		t.Run(policy.name, func(t *testing.T) {
			repo := t.TempDir()
			writeCopyFixture(t, filepath.Join(repo, policy.location), policy.rule)
			writeCopyFixture(t, filepath.Join(repo, "source", "SKILL.md"), "public")
			writeCopyFixture(t, filepath.Join(repo, "source", "private.txt"), "secret")
			writeCopyFixture(t, filepath.Join(repo, "source", "nested", "private.txt"), "nested secret")
			writeCopyFixture(t, filepath.Join(repo, "source", "nested", "public.txt"), "nested public")
			if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../source", filepath.Join(repo, ".agent", "skills")); err != nil {
				t.Fatal(err)
			}
			mounts, dirs, err := synthSkillsMounts(repo, "/home/node", copies, []string{"codex"})
			for _, dir := range dirs {
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
			}
			if err != nil || len(mounts) != 1 {
				t.Fatalf("safe linked source = %v, %v", mounts, err)
			}
			if got, err := os.ReadFile(filepath.Join(mounts[0].host, "SKILL.md")); err != nil || string(got) != "public" {
				t.Fatalf("public skill = %q, %v", got, err)
			}
			if raw, err := os.ReadFile(filepath.Join(mounts[0].host, "nested", "public.txt")); err != nil || string(raw) != "nested public" {
				t.Fatalf("nested public: %q %v", raw, err)
			}
			if _, err := os.Stat(filepath.Join(mounts[0].host, "nested", "private.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("nested secret exported: %v", err)
			}
			if _, err := os.Stat(filepath.Join(mounts[0].host, "private.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("protected target re-exported: %v", err)
			}
		})
	}
}

func TestRepositoryCopiesBoundAggregatePolicyInput(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	repo := t.TempDir()
	skills := filepath.Join(repo, ".agent", "skills")
	writeCopyFixture(t, filepath.Join(skills, "SKILL.md"), "public")
	for i := range 17 {
		policy := filepath.Join(skills, fmt.Sprintf("dir-%02d", i), ".coopignore")
		writeCopyFixture(t, policy, strings.Repeat("#", 1<<20-1))
	}
	if mounts, dirs, err := synthSkillsMounts(repo, "/home/node", copies, []string{"codex"}); err == nil ||
		!strings.Contains(err.Error(), "policy exceeds") || len(mounts) != 0 || len(dirs) != 0 {
		t.Fatalf("oversized policy tree = %v, %v, %v", mounts, dirs, err)
	}
}

func TestRepositoryCopiesKeepPinnedPolicyAuthorityAfterRepositoryReplacement(t *testing.T) {
	pinHome(t)
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	writeCopyFixture(t, filepath.Join(repo, ".coopignore"), "source/private.txt\n")
	writeCopyFixture(t, filepath.Join(repo, "source", "public.txt"), "public")
	writeCopyFixture(t, filepath.Join(repo, "source", "private.txt"), "old private")
	sources, err := openRepositorySources(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer sources.Close()
	tree, policy, err := sources.openTree("source")
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()

	if err := os.Rename(repo, repo+"-held"); err != nil {
		t.Fatal(err)
	}
	writeCopyFixture(t, filepath.Join(repo, "source", "private.txt"), "replacement private")
	dst := filepath.Join(t.TempDir(), "copy")
	if err := copySourceTree(dst, tree, policy, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "public.txt")); err != nil || string(data) != "public" {
		t.Fatalf("pinned public file = %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "private.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old protected file escaped frozen policy: %v", err)
	}
}

func TestRepositoryCopiesKeepPinnedSourceAuthority(t *testing.T) {
	pinHome(t)
	repo, outside := t.TempDir(), t.TempDir()
	writeCopyFixture(t, filepath.Join(repo, "source", "SKILL.md"), "inside")
	writeCopyFixture(t, filepath.Join(outside, "SKILL.md"), "outside-canary")
	sources, err := openRepositorySources(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer sources.Close()
	tree, policy, err := sources.openTree("source")
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	if err := os.Rename(filepath.Join(repo, "source"), filepath.Join(repo, "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "source")); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := copySourceTree(dst, tree, policy, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "SKILL.md")); err != nil || string(data) != "inside" {
		t.Fatalf("pinned copy = %q, %v", data, err)
	}
	if data, err := sources.readFile("source/SKILL.md"); err == nil || len(data) != 0 {
		t.Fatalf("replacement source read = %q, %v", data, err)
	}
}

func TestRepositoryCopiesRejectSpecialAndOversizedFiles(t *testing.T) {
	pinHome(t)
	repo := t.TempDir()
	writeCopyFixture(t, filepath.Join(repo, "settings"), "{}")
	sources, err := openRepositorySources(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer sources.Close()
	if present, err := sources.exists("settings", false); err != nil || !present {
		t.Fatalf("initial regular file = %v, %v", present, err)
	}
	if err := os.Rename(filepath.Join(repo, "settings"), filepath.Join(repo, "original")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(repo, "settings"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := sources.readFile("settings"); err == nil {
		t.Fatal("opened a replacement FIFO as settings")
	}
	if f, _, err := sources.openTree("settings"); err == nil {
		_ = f.Close()
		t.Fatal("opened a replacement FIFO as tree content")
	}
	writeCopyFixture(t, filepath.Join(repo, "large"), strings.Repeat("x", maxFallbackFileBytes+1))
	if _, err := sources.readFile("large"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized settings = %v", err)
	}
	if present, err := sources.exists("missing", false); err != nil || present {
		t.Fatalf("optional missing file = %v, %v", present, err)
	}
	if err := os.Symlink("missing", filepath.Join(repo, "dangling")); err != nil {
		t.Fatal(err)
	}
	if _, err := sources.exists("dangling", false); err == nil {
		t.Fatalf("dangling artifact = %v", err)
	}
}

func TestRepositoryCopiesRequirePrivateDestinations(t *testing.T) {
	repo := t.TempDir()
	writeCopyFixture(t, filepath.Join(repo, ".agent", "skills", "SKILL.md"), "inside")
	writeCopyFixture(t, filepath.Join(repo, ".agent", "claude", "settings.json"), "{}")
	for _, refused := range []struct{ parent, reason string }{
		{"", "artifact directory is unavailable"}, // never TMPDIR, where no sweep removes a copy
		{repo, "outside agent-exposed"},           // the box could rewrite the copy through its mount
	} {
		// A regression would make a copy somewhere; remove it, so the test that guards against the
		// leak does not leak it.
		mounts, dirs, err := synthSkillsMounts(repo, "/home/node", refused.parent, []string{"codex"})
		removeCopies(t, dirs)
		if err == nil || !strings.Contains(err.Error(), refused.reason) || len(mounts) != 0 {
			t.Fatalf("skills copy under %q = %v, %v", refused.parent, mounts, err)
		}
		mounts, dirs, err = synthHomeFallbackMounts(repo, "/home/node", refused.parent, []string{"claude"})
		removeCopies(t, dirs)
		if err == nil || !strings.Contains(err.Error(), refused.reason) || len(mounts) != 0 {
			t.Fatalf("settings copy under %q = %v, %v", refused.parent, mounts, err)
		}
	}
}

func TestRepositoryCopiesCleanEarlierFallbackOnLaterFailure(t *testing.T) {
	repo, copies, outside := t.TempDir(), t.TempDir(), t.TempDir()
	writeCopyFixture(t, filepath.Join(repo, ".agent", "claude", "settings.json"), "{}")
	if err := os.Symlink(outside, filepath.Join(repo, ".agent", "claude", "hooks")); err != nil {
		t.Fatal(err)
	}
	if mounts, dirs, err := synthHomeFallbackMounts(repo, "/home/node", copies, []string{"claude"}); err == nil || len(mounts) != 0 || len(dirs) != 0 {
		t.Fatalf("failed fallback exposed copies: %v %v %v", mounts, dirs, err)
	}
	entries, err := os.ReadDir(copies)
	if err != nil || len(entries) != 0 {
		t.Fatalf("earlier fallback leaked after later failure: %v, %v", entries, err)
	}
}

// A fallback whose own copy fails part-way takes its private folder with it, a file's copy and a
// folder's alike: a source the copy cannot read leaves nothing in the copy parent.
func TestRepositoryCopiesRemoveAFallbackCopyThatFailed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without read permission")
	}
	for _, unreadable := range []string{".agent/claude/settings.json", ".agent/claude/hooks/pre-tool.sh"} {
		t.Run(filepath.Base(unreadable), func(t *testing.T) {
			copies, repo := copyParent(t), t.TempDir()
			path := filepath.Join(repo, filepath.FromSlash(unreadable))
			writeCopyFixture(t, path, "#!/bin/sh\n")
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			mounts, dirs, err := synthHomeFallbackMounts(repo, "/home/node", copies, []string{"claude"})
			if err == nil || len(mounts) != 0 || len(dirs) != 0 {
				t.Fatalf("a fallback that could not be read = %v, %v, %v; want a refusal and nothing to mount", mounts, dirs, err)
			}
			if entries, err := os.ReadDir(copies); err != nil || len(entries) != 0 {
				t.Fatalf("the failed copy kept its folder: %v, %v", entries, err)
			}
		})
	}
}

func TestRepositoryCopiesHandleCaseAliases(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	repo := filepath.Join(t.TempDir(), "repository")
	writeCopyFixture(t, filepath.Join(repo, "source", "SKILL.md"), "inside")
	alias := filepath.Join(filepath.Dir(repo), "REPOSITORY")
	actual, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	alternate, err := os.Stat(alias)
	if err != nil || !os.SameFile(actual, alternate) {
		t.Skip("filesystem is case-sensitive")
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(alias, "source"), filepath.Join(repo, ".agent", "skills")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(alias, "source", "SKILL.md"), filepath.Join(repo, "source", "alias")); err != nil {
		t.Fatal(err)
	}
	mounts, dirs, err := synthSkillsMounts(repo, "/home/node", copies, []string{"codex"})
	for _, dir := range dirs {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	if err != nil || len(mounts) != 1 {
		t.Errorf("safe case aliases refused: %v %v", mounts, err)
	} else if data, err := os.ReadFile(filepath.Join(mounts[0].host, "alias")); err != nil || string(data) != "inside" {
		t.Errorf("relocated alias = %q, %v", data, err)
	}
	t.Setenv("TMPDIR", alias)
	if dir, err := privateWorkspaceTempDir(repo, "coop-case-test-"); err == nil {
		_ = os.RemoveAll(dir)
		t.Fatal("case alias placed private output in writable workspace")
	}
}

func TestPrivateCopiesAndComposeRejectExposedRoots(t *testing.T) {
	repo, source := writeCompose(t, "services:\n  db:\n    image: postgres:18\n")
	writeCopyFixture(t, filepath.Join(repo, ".agent", "skills", "SKILL.md"), "inside")
	writeCopyFixture(t, filepath.Join(repo, ".agent", "claude", "settings.json"), "{}")
	exposed := t.TempDir()
	t.Setenv("TMPDIR", exposed)
	assertDenied := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "outside agent-exposed") {
			t.Fatalf("private allocation = %v", err)
		}
	}
	// An artifact parent that is itself exposed, or sits inside the workspace, must not receive a copy
	// the box would also reach through its own mount.
	_, _, err := synthSkillsMounts(repo, "/home/node", exposed, []string{"codex"}, exposed)
	assertDenied(err)
	_, _, err = synthHomeFallbackMounts(repo, "/home/node", exposed, []string{"claude"}, exposed)
	assertDenied(err)
	_, _, err = synthHomeFallbackMounts(repo, "/home/node", filepath.Join(repo, ".agent"), []string{"claude"})
	assertDenied(err)
	_, _, _, err = snapshotComposeArgs(repo, source, false, exposed)
	assertDenied(err)
	_, _, err = writeServiceOverride([]ServicePort{{Service: "db", ContainerPort: 5432, HostPort: 25432}}, repo, exposed)
	assertDenied(err)
	rt := recorderRuntime(t, filepath.Join(t.TempDir(), "runtime.log"))
	_, err = startAutomaticTestServices(rt, repo, source, io.Discard, io.Discard, exposed)
	assertDenied(err)
	assertDenied(DownServicesFile(rt, repo, source, false, io.Discard, io.Discard, exposed))
	entries, err := os.ReadDir(exposed)
	if err != nil || len(entries) != 0 {
		t.Fatalf("private artifacts published before refusal: %v %v", entries, err)
	}
}

func TestRepositorySourcesAcceptRelativeRepository(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	writeCopyFixture(t, filepath.Join(repo, ".agent", "skills", "SKILL.md"), "inside")
	t.Chdir(parent)
	mounts, dirs, err := synthSkillsMounts("repo", "/home/node", copies, []string{"codex"})
	for _, dir := range dirs {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	if err != nil || len(mounts) != 1 {
		t.Fatalf("relative repository = %v, %v", mounts, err)
	}
}

func TestRepositoryPolicySnapshotRefusesSwappedLeafWithoutFollowingOrBlocking(t *testing.T) {
	repo := t.TempDir()
	policy := filepath.Join(repo, CoopIgnoreFile)
	if err := os.WriteFile(policy, []byte("*.secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sources, err := openRepositorySources(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer sources.Close()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("HOST SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(policy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, policy); err != nil {
		t.Fatal(err)
	}
	if data, err := sources.readRegularFileNoFollow(CoopIgnoreFile, coopIgnoreSnapshotLimit); err == nil || len(data) != 0 {
		t.Fatalf("outward policy symlink = %q, %v; want refusal without content", data, err)
	}
	if err := os.Remove(policy); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(policy, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := sources.readRegularFileNoFollow(CoopIgnoreFile, coopIgnoreSnapshotLimit)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("repository policy FIFO was accepted")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("repository policy snapshot blocked on a swapped FIFO")
	}
}

func TestPrivateCopiesResolveRelativeTempDirectory(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(repo, "subdir"))
	t.Setenv("TMPDIR", ".")
	if dir, err := privateWorkspaceTempDir(repo, "coop-relative-"); err == nil {
		_ = os.RemoveAll(dir)
		t.Error("relative TMPDIR exposed private copy inside repository")
	}
	t.Setenv("TMPDIR", "../..")
	dir, err := privateWorkspaceTempDir(repo, "coop-relative-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if !filepath.IsAbs(dir) {
		t.Fatalf("private path retained mutable cwd authority: %q", dir)
	}
}

func TestPrivateCopiesIgnoreNonDirectoryInactiveACPRoot(t *testing.T) {
	repo, temporary := t.TempDir(), t.TempDir()
	cfg := &config.Config{ConfigDir: t.TempDir()}
	writeCopyFixture(t, filepath.Join(cfg.ConfigDir, "claude", "acp-sessions"), "unused provider artifact")
	t.Setenv("TMPDIR", temporary)
	dir, err := privateWorkspaceTempDir(repo, "coop-inactive-", ConfigExposureRoots(cfg)...)
	if err != nil {
		t.Fatalf("unused non-directory ACP root became a prerequisite: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
}

// removeCopies removes the folders a copy helper made, once the test ends.
func removeCopies(t *testing.T, dirs []string) {
	t.Helper()
	t.Cleanup(func() {
		for _, dir := range dirs {
			_ = os.RemoveAll(dir)
		}
	})
}

func TestCanceledArchiveReleasesPartialSnapshot(t *testing.T) {
	pinHome(t)
	repo, parent := t.TempDir(), t.TempDir()
	queue := filepath.Join(repo, ".agent", "tasks")
	writeCopyFixture(t, filepath.Join(queue, "99_done", "one", "task.md"), "finished")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mounts, paths, err := snapshotRepositoryPaths(ctx, repo, "/workspace", []string{queue}, parent, func(_, rel string) bool {
		if rel == "99_done" {
			cancel()
		}
		return false
	})
	if !errors.Is(err, context.Canceled) || len(mounts) != 0 || len(paths) != 0 {
		t.Fatalf("partial copy returned %v, %v, %v", mounts, paths, err)
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("abandoned copy %v, %v", entries, err)
	}
}

func TestArchivedTaskNotesKeepTheLiveCopyBudget(t *testing.T) {
	b := sourceCopyBudget{archive: true}
	for i := range 4000 {
		id := fmt.Sprint(i)
		if err := b.chargeEntry("99_done", id, os.ModeDir, 1); err != nil {
			t.Fatal(err)
		}
		for name := range reviewTaskNotes {
			if err := b.chargeEntry("99_done/"+id, name, 0, 2); err != nil {
				t.Fatal(err)
			}
		}
	}
	if b.entries.Load() != 0 || b.bytes.Load() != 0 {
		t.Fatal("history consumed the live entry or content allowance")
	}
	b.entries.Store(maxSourceCopyEntries)
	for _, entry := range []struct {
		parent, name string
		mode         os.FileMode
		depth        int
	}{
		{"10_in_progress/task", "task.md", 0, 2},
		{"99_done/task", "task.md", os.ModeSymlink, 2},
		{"99_done/task", "log.md", os.ModeDir, 2},
		{"99_done/task/artifacts", "task.md", 0, 3},
	} {
		if err := b.chargeEntry(entry.parent, entry.name, entry.mode, entry.depth); !errors.Is(err, errSourceCopyEntries) {
			t.Fatalf("ordinary entry %+v: %v", entry, err)
		}
	}
	b.archiveEntries.Store(maxArchiveEntries)
	if err := b.chargeEntry("99_done/task", "log.md", 0, 2); err == nil || !strings.Contains(err.Error(), "task archive") {
		t.Fatalf("unbounded history: %v", err)
	}
	b.archive = false
	if err := b.chargeEntry("99_done/task", "log.md", 0, 2); !errors.Is(err, errSourceCopyEntries) {
		t.Fatalf("unrelated repository copy: %v", err)
	}
}

func TestParallelArchiveChecksEveryTask(t *testing.T) {
	pinHome(t)
	repo, parent := t.TempDir(), t.TempDir()
	queue := filepath.Join(repo, "queue")
	archive := filepath.Join(queue, "99_done")
	for i := range 40 {
		task := filepath.Join(archive, fmt.Sprint(i))
		writeCopyFixture(t, filepath.Join(task, "task.md"), fmt.Sprint(i))
		writeCopyFixture(t, filepath.Join(task, "tmp", "log"), "private")
		if err := os.Symlink("task.md", filepath.Join(task, "log.md")); err != nil {
			t.Fatal(err)
		}
	}
	copyArchive := func() ([]Mount, []string, error) {
		return snapshotRepositoryPaths(t.Context(), repo, "/workspace", []string{queue}, parent, func(_, rel string) bool { return skipReviewTaskBulk(rel, nil) })
	}
	mounts, _, err := copyArchive()
	if err != nil || len(mounts) != 1 {
		t.Fatalf("archive copy %v, %v", mounts, err)
	}
	for i := range 40 {
		dir := filepath.Join(mounts[0].Source, "99_done", fmt.Sprint(i))
		if data, err := os.ReadFile(filepath.Join(dir, "log.md")); err != nil || string(data) != fmt.Sprint(i) {
			t.Fatalf("note %d = %q, %v", i, data, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "tmp")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("tmp appeared in %d", i)
		}
	}
	if err := os.Symlink("missing", filepath.Join(archive, "38", "spec.md")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := copyArchive(); err == nil {
		t.Fatal("published dangling link")
	}
}

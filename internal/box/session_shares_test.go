package box

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestSessionSharesFromParkedGuard(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	for _, backend := range []string{"mounts", "kernel"} {
		t.Run(backend, func(t *testing.T) {
			repo, _ := gitrepo.New(t)
			other, _ := gitrepo.New(t)
			const name = ".vscode/local.json"
			file := filepath.Join(repo, name)
			writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".vscode/\n")
			writeRepoFile(t, file, "{}")
			var shares *sessionShares
			var expected string
			var mounts []Mount
			capture := func() {
				t.Helper()
				expected = SessionSharing(repo, true)
				if expected == "" {
					t.Fatal("missing supervisor identity")
				}
				shares = newSessionShares(repo)
				if backend == "mounts" {
					if _, _, err := launchMountsWithShares(&config.Config{}, repo, "/workspace", shares); err != nil {
						t.Fatal(err)
					}
				} else {
					snapshot, err := captureFilesystemSnapshot(repo, ignoredProfile(repo), nil, nil)
					if err != nil {
						t.Fatal(err)
					}
					shares.record(snapshot.root, snapshot.shared)
				}
				shares.record(other, nil)
			}
			handoff := func() {
				t.Helper()
				if err := shares.checkMounts(expected, mounts, "/workspace"); err != nil {
					t.Fatal(err)
				}
			}
			check := func(want bool) {
				t.Helper()
				if got := SessionSharing(repo, true) == expected; got != want {
					t.Fatalf("current = %v, want %v", got, want)
				}
			}
			share := func(yes bool) {
				t.Helper()
				if err := ReviewIgnoredFileShare(t.Context(), repo, name, yes, func() bool { return true }); err != nil {
					t.Fatal(err)
				}
			}
			check(false)
			capture()
			handoff()
			check(true)
			if SessionSharing(other, true) == expected {
				t.Fatal("accepted a foreign checkout")
			}
			share(true)
			check(false)
			captured := expected
			capture()
			if err := shares.checkMounts(captured, nil, "/workspace"); err == nil {
				t.Fatal("a new grant widened a pending start")
			}
			capture()
			handoff()
			check(true)
			writeRepoFile(t, filepath.Join(repo, "main.go"), "package main\n")
			writeRepoFile(t, file+".new", "{\"ok\":true}")
			if err := os.Rename(file+".new", file); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			check(true)
			t.Logf("rechecked parked child after save in %s", time.Since(start))
			if err := os.Rename(file, file+".away"); err != nil {
				t.Fatal(err)
			}
			check(false)
			if err := os.Rename(file+".away", file); err != nil {
				t.Fatal(err)
			}
			capture()
			share(false) // the host changes its mind before startup finishes
			handoff()
			check(false)
			capture()
			handoff()
			check(true)
			uncached := SessionSharing(repo, false)
			writeRepoFile(t, filepath.Join(repo, ".agent/project.yaml"), "box:\n  private: [node_modules]\n")
			check(false)
			var err error
			mounts, err = privateFolderMounts(RunSpec{Repo: repo, Cache: true}, []string{"node_modules"}, "/workspace")
			if err != nil {
				t.Fatal(err)
			}
			capture()
			if err := shares.checkMounts(expected, nil, "/workspace"); err == nil {
				t.Fatal("accepted missing private mount")
			}
			handoff()
			check(true)
			writeRepoFile(t, filepath.Join(repo, ".agent/project.yaml"), "{}\n")
			check(true) // the cover remains until approved
			if uncached == "" || SessionSharing(repo, false) != uncached {
				t.Fatal("private volumes changed a cache-disabled switch")
			}
			review, err := ReviewPrivateFolders(repo, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := review.Approve(t.Context()); err != nil {
				t.Fatal(err)
			}
			check(false)
		})
	}
}

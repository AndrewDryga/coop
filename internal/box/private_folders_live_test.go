//go:build boxruntimee2e

package box

import (
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// TestPrivateFoldersLiveInARealBox is box.private in real boxes, under each secret protection this
// Docker offers: the box writes into its private folders, never sees or changes the host's files
// there (a secret among them), and finds its files again in the next box.
// `make private-folders-e2e` runs it; it needs Docker and the coop-box image, and fails without
// them rather than pass having run nothing.
func TestPrivateFoldersLiveInARealBox(t *testing.T) {
	// The Docker binding makes its client folder in Coop's runfiles; a config root of the test's own
	// keeps it out of the developer's.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatalf("no runtime: %v", err)
	}
	if rt.IsDocker() {
		PrepareTaskFilesystemState(t)
	}
	for _, kernel := range []bool{true, false} {
		name := "mounts"
		if kernel {
			name = "kernel-if-available"
		}
		t.Run(name, func(t *testing.T) { privateFoldersLive(t, rt, kernel) })
	}
}

func privateFoldersLive(t *testing.T, rt runtime.Runtime, kernel bool) {
	// Without no-new-privileges a box takes mount protection; with it, kernel protection where this
	// Docker supports it (selectFilesystemAdmission).
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", Cache: true,
		NoNewPrivileges: kernel, BaseImage: ManagedBaseRepository}
	PrepareRuntimeState(t, rt, cfg)
	ResolveBaseImage(cfg)
	if !ImageExists(rt, cfg.BaseImage) {
		t.Fatalf("the box image %s is not built (run make build, then ./coop build --egress open)", cfg.BaseImage)
	}
	checkout, _ := gitrepo.New(t)
	CleanupMountedTempDir(t, rt, checkout)
	repo, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		t.Fatal(err)
	}
	// A secret inside a private folder would get a cover or a stand-in under either protection; the
	// volume replaces the whole folder, so that mount has to go rather than land inside the volume.
	const settings = `subprojects: [web]
box:
  private: [node_modules, .next, build/out, .cache/webpack, .venv]
  env:
    DEV_BUILD: first
review:
  env:
    CHECK_BUILD: review
`
	files := map[string]string{
		".gitignore":                 ".next/\nnode_modules/\n.cache/\n.venv/\n.local-env/\n",
		".cache/other/host":          "private\n",
		".cache/webpack/host":        "private\n",
		".local-env/bin/activate":    "host\n",
		".venv/bin/activate":         "host\n",
		project.File:                 settings,
		"web/" + project.File:        "box:\n  env:\n    DEV_BUILD: member\nreview:\n  env:\n    CHECK_BUILD: member\n",
		"node_modules/host-only.txt": "macOS build\n",
		"node_modules/pkg/.env":      "TOKEN=host-secret\n",
		".next/host-build.txt":       "host build\n",
	}
	for rel, body := range files {
		path := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, env := range []string{".venv", ".local-env"} {
		if err := os.Symlink("/usr/bin/true", filepath.Join(repo, env, "bin/python")); err != nil {
			t.Fatal(err)
		}
	}
	spec := RunSpec{Image: cfg.BaseImage, Repo: repo, Cache: true, Batch: true, Quiet: true}
	cacheVolume, _, err := projectCacheVolume(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if n, err := RemovePrivateVolumes(ctx, rt, repo); err != nil || n != 5 {
			t.Errorf("removed %d private volumes: %v", n, err)
		}
		if !rt.IsApple() {
			_ = rt.RemoveVolume(ctx, cacheVolume)
		}
	})

	// Only the test owns this tag. Remove it after image admission on
	// the first run, before private volumes have been initialized.
	firstRun := true
	run := func(s RunSpec, script string) string {
		t.Helper()
		var out, errOut strings.Builder
		s.Cmd, s.Stdout, s.Stderr = []string{"sh", "-c", script}, &out, &errOut
		backend := ""
		var alias string
		if firstRun && rt.IsDocker() && kernel {
			alias = "coop-private-test:" + rand.Text()
			if out, err := exec.CommandContext(t.Context(), rt.Name, "image", "tag", s.Image, alias).CombinedOutput(); err != nil {
				t.Fatalf("tag fixture: %v: %s", err, out)
			}
			s.Image = alias
			defer func() {
				if alias != "" {
					if err := rt.RemoveImage(t.Context(), alias); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		firstRun = false
		s.OnFilesystemReport = func(r FilesystemReport) {
			backend = r.Backend
			if backend == "bpf" && alias != "" {
				if err := rt.RemoveImage(t.Context(), alias); err != nil {
					t.Error(err)
					return
				}
				alias = ""
				t.Log("removed the temporary workload tag before volume setup")
			}
		}
		code, err := Run(cfg, rt, s)
		t.Logf("%s protection; exit=%d err=%v\nstdout:\n%s\nstderr:\n%s", backend, code, err, out.String(), errOut.String())
		if code != 0 || err != nil {
			t.Fatalf("box failed: exit %d, %v", code, err)
		}
		if rt.AppleReady() && backend != "bpf" {
			t.Fatalf("Apple protection %q, want bpf", backend)
		}
		if !rt.IsApple() && !kernel && backend != "mounts" {
			t.Fatalf("protection %q, want mounts", backend)
		}
		return out.String()
	}
	first := run(spec, `set -eu
[ "$DEV_BUILD" = first ]
[ -z "${CHECK_BUILD+x}" ]
for f in node_modules/host-only.txt node_modules/pkg .next/host-build.txt .cache/other/host .cache/webpack/host .venv/bin .local-env/bin; do
  if [ -e "$f" ]; then echo "HOST FILE VISIBLE: $f"; exit 1; fi
done
[ -w node_modules ] && [ -w .next ] && [ -w build/out ]
echo cached > .cache/webpack/box
echo built > .venv/box
echo linux > node_modules/box.txt
mkdir -p .next/cache && echo built > .next/cache/out.txt
echo out > build/out/app.js
echo FIRST-OK`)
	if !strings.Contains(first, "FIRST-OK") {
		t.Fatalf("first box: %s", first)
	}
	// A root launch uses the root's settings even with a member present. An ordinary edit
	// takes effect on the next run. Only a review sees the additional review environment.
	updated := strings.Replace(settings, "DEV_BUILD: first", "DEV_BUILD: second", 1)
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	review := spec
	review.Review = true
	run(review, `set -eu
[ "$DEV_BUILD" = second ]
[ "$CHECK_BUILD" = review ]
[ "$COOP_REVIEW" = 1 ]
[ ! -e node_modules/host-only.txt ]`)
	second := run(spec, `set -eu
[ "$DEV_BUILD" = second ]
[ -z "${CHECK_BUILD+x}" ]
[ "$(cat .cache/webpack/box)" = cached ]
[ "$(cat .venv/box)" = built ]
cat node_modules/box.txt .next/cache/out.txt build/out/app.js
echo SECOND-OK`)
	if want := "linux\nbuilt\nout\nSECOND-OK"; !strings.Contains(second, want) {
		t.Fatalf("second box did not find the first box's files:\n%s", second)
	}
	// Installing a nested private folder must preserve the checkout's read-only mode.
	readonly := spec
	readonly.RepoReadOnly = true
	run(readonly, `set -eu
test "$(cat .next/cache/out.txt)" = built
test "$(cat .cache/webpack/box)" = cached
if (echo changed > .next/cache/out.txt) 2>/dev/null; then exit 1; fi
if (echo changed > .cache/webpack/box) 2>/dev/null; then exit 1; fi
test "$(cat .next/cache/out.txt)" = built
test "$(cat .cache/webpack/box)" = cached`)
	// Narrowing the list must leave the volume in place across launches until
	// the host reviews sharing this folder. Re-adding it recovers the same data.
	writeSettings := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, project.File), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeSettings(strings.Replace(updated, ".next, ", "", 1))
	run(spec, `set -eu
[ ! -e .next/host-build.txt ]
[ "$(cat .next/cache/out.txt)" = built ]`)
	change, err := ReviewPrivateFolders(repo, []string{"node_modules", "build/out", ".cache/webpack", ".venv"})
	if err != nil || !slices.Equal(change.Shared, []string{".next"}) {
		t.Fatalf("review: %+v, %v", change, err)
	}
	if err := change.Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Removing box.private does not also approve ignored local files.
	run(spec, `set -eu
[ ! -f .next/host-build.txt ]
[ ! -f .next/cache/out.txt ]`)
	if err := ReviewIgnoredFileShare(t.Context(), repo, ".next/host-build.txt", true, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	run(spec, `set -eu
[ "$(cat .next/host-build.txt)" = "host build" ]
[ ! -e .next/cache/out.txt ]
[ ! -e node_modules/host-only.txt ]`)
	writeSettings(updated)
	run(spec, `set -eu
[ ! -e .next/host-build.txt ]
[ "$(cat .next/cache/out.txt)" = built ]`)
	// Selecting the member directly gives it its own defaults and review settings.
	member := spec
	member.Repo, member.Cache = filepath.Join(repo, "web"), false
	run(member, `set -eu
[ "$DEV_BUILD" = member ]
[ -z "${CHECK_BUILD+x}" ]`)
	member.Review = true
	run(member, `set -eu
[ "$DEV_BUILD" = member ]
[ "$CHECK_BUILD" = member ]
[ "$COOP_REVIEW" = 1 ]`)
	for dir, want := range map[string][]string{
		"node_modules":   {"host-only.txt", "pkg"},
		".next":          {"host-build.txt"},
		"build/out":      nil,
		".venv":          {"bin"},
		".cache/webpack": {"host"},
	} {
		entries, err := os.ReadDir(filepath.Join(repo, filepath.FromSlash(dir)))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, entry := range entries {
			got = append(got, entry.Name())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("the host's %s holds %q, want %q", dir, got, want)
		}
	}
}

//go:build boxruntimee2e

package box

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Use an actual offline installation to distinguish a warm hit from an
// accidental re-download. Each box starts with an empty working directory.
func TestIsolatedCacheLiveInARealBox(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "system"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "global"))
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatal(err)
	}
	if rt.IsDocker() {
		PrepareTaskFilesystemState(t)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", Cache: true, NoNewPrivileges: true, BaseImage: ManagedBaseRepository}
	PrepareRuntimeState(t, rt, cfg)
	ResolveBaseImage(cfg)
	if !ImageExists(rt, cfg.BaseImage) {
		t.Fatalf("build the box image %s first", cfg.BaseImage)
	}
	parent, _ := gitrepo.NewCommitted(t)
	CleanupMountedTempDir(t, rt, parent)
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatal(err)
	}
	first, id := isolatedMountFixture(t, parent)
	second, _ := namedIsolatedMountFixture(t, parent, "sibling")
	ordinary, err := forkspace.Setup(parent, "ordinary")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(parent, "ordinary")
	if err != nil {
		t.Fatal(err)
	}
	_, err = forkspace.EnsureGenerationLocked(parent, "ordinary")
	unlock()
	if err != nil {
		t.Fatal(err)
	}

	box := func(repo string) RunSpec {
		return RunSpec{Image: cfg.BaseImage, Repo: repo, Cache: true, Batch: true, Quiet: true}
	}
	check := func(tree string) RunSpec {
		scratch, _ := gitrepo.NewCommitted(t)
		s := box(scratch)
		s.IsolatedParent, s.PolicyRepo, s.IsolatedFork, s.IsolatedTree = parent, parent, id, strings.Repeat(tree, 40)
		return s
	}
	caches := make(map[string]bool)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, repo := range []string{first, second} {
			if _, err := RemovePrivateVolumes(ctx, rt, repo); err != nil {
				t.Error(err)
			}
		}
		// Also clean up if a test fails before a volume gets its labels.
		for cache := range caches {
			if rt.Silent("volume", "inspect", cache) {
				if err := rt.RemoveVolume(ctx, cache); err != nil {
					t.Error(err)
				}
			}
		}
	})
	run := func(s RunSpec, mode string) {
		t.Helper()
		if !rt.IsApple() {
			name, _, err := projectCacheVolume(s)
			if err != nil {
				t.Fatal(err)
			}
			if !caches[name] && rt.Silent("volume", "inspect", name) {
				t.Fatalf("test volume %s already exists", name)
			}
			caches[name] = true
		}
		var out, stderr strings.Builder
		s.Cmd, s.Stdout, s.Stderr = []string{"sh", "-c", offlineInstall, "install", mode}, &out, &stderr
		code, err := Run(cfg, rt, s)
		if err != nil || code != 0 || !strings.Contains(out.String(), "cache "+mode+" ok") {
			t.Fatalf("%s: exit %d, %v\n%s", mode, code, err, out.String()+stderr.String())
		}
		t.Logf("%s %s %s", filepath.Base(s.Repo), s.IsolatedTree, mode)
	}
	run(box(parent), "seed")
	run(box(ordinary), "warm")
	run(box(first), "seed")
	run(box(first), "warm")
	policy := box(first)
	policy.PolicyRepo = parent
	run(policy, "warm")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(first), alias); err != nil {
		t.Fatal(err)
	}
	run(box(filepath.Join(alias, filepath.Base(first))), "warm")
	run(box(second), "seed")
	run(check("a"), "seed")
	run(check("a"), "warm")
	run(check("b"), "cold")
	run(box(first), "corrupt")
	run(box(first), "seed")
	replaceCacheFixture(t, parent, first, id)
	run(box(first), "seed")
	if n, err := RemovePrivateVolumes(t.Context(), rt, first); err != nil || (!rt.IsApple() && n != 4) {
		t.Fatalf("removed %d volumes for first checkout: %v", n, err)
	}
	run(box(first), "cold")
	run(box(second), "warm")
	run(box(parent), "warm")
}

// The tarball has identical bytes in every run. Only a seed run puts it
// into npm's cache. Delete it before installing from the lockfile.
const offlineInstall = `set -eu
cd "$(mktemp -d)"
export npm_config_cache="$HOME/.cache/offline-test" npm_config_offline=true
export npm_config_ignore_scripts=true npm_config_audit=false npm_config_fund=false
mkdir package
echo '{"name":"local-only","version":"1.0.0"}' > package/package.json
echo warm > package/proof
tar --mtime=@0 --owner=0 --group=0 --mode=0644 -czf pkg.tgz package/package.json package/proof
integrity=$(node -p '"sha512-"+require("crypto").createHash("sha512").update(require("fs").readFileSync("pkg.tgz")).digest("base64")')
echo '{"dependencies":{"local-only":"1.0.0"}}' > package.json
echo '{"lockfileVersion":3,"packages":{"":{"dependencies":{"local-only":"1.0.0"}},"node_modules/local-only":{"version":"1.0.0","resolved":"https://registry.npmjs.org/local-only/-/local-only-1.0.0.tgz","integrity":"'$integrity'"}}}' > package-lock.json
if [ "$1" = corrupt ]; then
    hex=$(node -p 'Buffer.from(process.argv[1].slice(7),"base64").toString("hex")' "$integrity")
    content="$npm_config_cache/_cacache/content-v2/sha512/$(echo "$hex" | cut -c1-2)/$(echo "$hex" | cut -c3-4)/$(echo "$hex" | cut -c5-)"
    test -s "$content"
    chmod u+w "$content"
    echo changed > "$content"
    rm -r package pkg.tgz
    if npm ci >log 2>&1 || ! grep -Eq 'EINTEGRITY|ENOTCACHED' log; then cat log; exit 1; fi
    test ! -e node_modules/local-only/proof
    echo "cache $1 ok"
    exit 0
fi
if [ "$1" != warm ]; then
    if npm ci >log 2>&1 || ! grep -q ENOTCACHED log; then cat log; exit 1; fi
    if [ "$1" = seed ]; then npm cache add ./pkg.tgz; fi
fi
rm -r package pkg.tgz
if [ "$1" != cold ]; then
    npm ci
    test "$(cat node_modules/local-only/proof)" = warm
fi
echo "cache $1 ok"`

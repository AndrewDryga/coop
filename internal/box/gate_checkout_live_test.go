//go:build filesystemruntimee2e

package box

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// Each project check gets a fresh box. Git has to refresh the module's
// worktree on the second launch, even when its location didn't change.
func TestFilesystemGateCheckoutRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, preview := range []bool{false, true} {
		role := "isolated"
		if preview {
			role = "preview"
		}
		for _, backend := range []string{"bpf", "mounts"} {
			if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
				continue
			}
			t.Run(role+"/"+backend, func(t *testing.T) {
				host, git := gitrepo.New(t)
				host, err := filepath.EvalSymlinks(host)
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"src", "docs"} {
					if err := os.Mkdir(filepath.Join(host, name), 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(host, name, "file"), []byte(name), 0644); err != nil {
						t.Fatal(err)
					}
				}
				git("add", ".")
				git("commit", "-qm", "base")
				cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
				g := testProjectGate(t, cfg, host, preview)
				read := func(rel string) []byte {
					b, err := os.ReadFile(filepath.Join(host, rel))
					if err != nil {
						t.Fatal(err)
					}
					return b
				}
				before := map[string][]byte{}
				for _, rel := range []string{".git/config", ".git/index", ".git/HEAD", "docs/file"} {
					before[rel] = read(rel)
				}
				launch := func(script string) {
					t.Helper()
					var output bytes.Buffer
					var actual string
					spec := RunSpec{Ctx: t.Context(), Image: image, Repo: g.Dir(), PolicyRepo: host, IsolatedParent: host, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"sh", "-ec", script}}
					if preview {
						spec.IsolatedParent = ""
						spec.Review = true
						spec.ActivityRepo, spec.ActivityKind = host, forkspace.ExecutionReview
					}
					spec.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
					code, err := g.Run(cfg, fixtureRuntime(t, cfg), spec)
					if err != nil || code != 0 || actual != backend {
						t.Fatalf("protection %q, exit %d: %v\n%s", actual, code, err, output.String())
					}
					for rel, want := range before {
						if !bytes.Equal(read(rel), want) {
							t.Fatalf("host %s changed", rel)
						}
					}
					for _, name := range []string{".git/modules", ".git/config.worktree", ".gitmodules", "child", "vendor"} {
						if _, err := os.Lstat(filepath.Join(host, name)); !os.IsNotExist(err) {
							t.Fatalf("host %s appeared: %v", name, err)
						}
					}
				}
				launch(`export GIT_AUTHOR_NAME=Test GIT_COMMITTER_NAME=Test GIT_AUTHOR_EMAIL=t@example.test GIT_COMMITTER_EMAIL=t@example.test
git init -q -b main child
echo original > child/source
git -C child add source
git -C child commit -qm nested
git -c protocol.file.allow=always submodule add -q file:///workspace/child vendor/child
git commit -qm module
echo changed > vendor/child/source
git -C vendor/child commit -qam changed`)
				launch(`test "$(cat vendor/child/source)" = changed
git -c protocol.file.allow=always submodule update --init vendor/child
test "$(cat vendor/child/source)" = original
git sparse-checkout set --cone src
test "$(cat src/file)" = src
test ! -e docs/file
git sparse-checkout disable
test "$(cat docs/file)" = docs`)
			})
		}
	}
}

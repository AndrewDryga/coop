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

// A host sparse checkout remains usable across sessions. An independent
// checkout inside a box can try a different selection without affecting it.
func TestFilesystemExistingSparseCheckoutRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, kernel := range []bool{true, false} {
		name := "mounts"
		if kernel {
			name = "bpf"
		} else if os.Getenv("COOP_RUNTIME") == "container" {
			continue // the managed Apple VM requires kernel protection
		}
		t.Run(name, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			CleanupMountedTempDir(t, repo)
			repo, err := filepath.EvalSymlinks(repo)
			if err != nil {
				t.Fatal(err)
			}
			for _, folder := range []string{"src", "docs", "assets"} {
				if err := os.Mkdir(filepath.Join(repo, folder), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, folder, "file"), []byte(folder+"\n"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			git("add", ".")
			git("commit", "-qm", "initial")
			git("sparse-checkout", "set", "--cone", "src")
			before := map[string][]byte{}
			for _, name := range []string{"config", "config.worktree", "info/sparse-checkout"} {
				data, err := os.ReadFile(filepath.Join(repo, ".git", name))
				if err != nil {
					t.Fatal(err)
				}
				before[name] = data
			}
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: kernel, Memory: "512m", Pids: "128", CPUs: "1"}
			launch := func(script string) {
				t.Helper()
				var output bytes.Buffer
				var backend string
				spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"sh", "-ec", script}}
				spec.OnFilesystemReport = func(r FilesystemReport) { backend = r.Backend }
				code, err := Run(cfg, fixtureRuntime(t, cfg), spec)
				t.Logf("protection %s, exit %d\n%s", backend, code, output.String())
				if code != 0 || err != nil {
					t.Fatalf("sparse checkout: exit %d: %v", code, err)
				}
				if backend != name {
					t.Fatalf("wanted %s protection, got %s", name, backend)
				}
				for name, prior := range before {
					after, err := os.ReadFile(filepath.Join(repo, ".git", name))
					if err != nil || !bytes.Equal(after, prior) {
						t.Fatalf("host %s changed: %v", name, err)
					}
				}
				if _, err := os.Stat(filepath.Join(repo, "docs", "file")); !os.IsNotExist(err) {
					t.Fatal("outside selection became visible")
				}
				git("diff", "--cached", "--check")
				index, err := forkspace.ObserveGit(t.Context(), repo, "show", "--no-textconv", ":src/file")
				if err != nil || string(index) != "staged\n" {
					t.Fatalf("host staging = %q, %v", index, err)
				}
				edit, err := os.ReadFile(filepath.Join(repo, "src", "file"))
				if err != nil || string(edit) != "draft\n" {
					t.Fatalf("host working file = %q, %v", edit, err)
				}
			}
			const selection = `
test "$(git sparse-checkout list)" = src
test ! -e docs/file
test ! -e assets/file
`
			launch(selection + `
test -z "$(git status --porcelain)"
echo staged >src/file
git add src/file
echo draft >src/file
copy=$(mktemp -d)
git clone -q --no-local --no-checkout . "$copy"
git -C "$copy" sparse-checkout set --cone assets
git -C "$copy" checkout -q
test -f "$copy/assets/file"
test ! -e "$copy/docs/file"
git -C "$copy" sparse-checkout add docs
git -C "$copy" sparse-checkout reapply
test -f "$copy/docs/file"
test ! -e "$copy/src/file"
git -C "$copy" sparse-checkout disable
test -f "$copy/src/file"
` + selection)
			launch(selection + `
test "$(git show :src/file)" = staged
test "$(cat src/file)" = draft
test "$(git status --porcelain)" = "MM src/file"
`)
		})
	}
}

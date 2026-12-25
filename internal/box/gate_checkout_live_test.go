//go:build filesystemruntimee2e

package box

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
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
				if err := os.WriteFile(filepath.Join(host, "docs", "edited"), []byte("keep"), 0644); err != nil {
					t.Fatal(err)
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
				for _, rel := range []string{".git/config", ".git/index", ".git/HEAD", "docs/file", "docs/edited"} {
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
git -C vendor/child commit -qam changed
printf edit >docs/edited`)
				launch(`test "$(cat vendor/child/source)" = changed
git -c protocol.file.allow=always submodule update --init vendor/child
test "$(cat vendor/child/source)" = original
git submodule deinit -f -- vendor/child
test ! -e vendor/child/source
git -c protocol.file.allow=always submodule update --init vendor/child
test "$(cat vendor/child/source)" = original
git sparse-checkout set --cone src
test "$(cat src/file)" = src
test ! -e docs/file
test "$(cat docs/edited)" = edit
git sparse-checkout disable
test "$(cat docs/edited)" = edit
test "$(cat docs/file)" = docs`)
			})
		}
	}
}

func TestFilesystemRebaseGateRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			spec, head := rebaseFixture(t)
			g, attempt, err := NewRebaseGateCheckout(cfg, spec, head)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}()
			var output bytes.Buffer
			var actual string
			attempt.Image, attempt.Stdout, attempt.Stderr = image, &output, &output
			attempt.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
			attempt.Cmd = []string{"sh", "-ec", `test "$PWD" = "$1"
test "$(git branch --show-current)" = beta
test ! -s .env.tracked && test ! -s invisible
test "$(cat .shared)" = approved
test -x tool
test "$(cat tool)" = dependency
test "$(cat .agent/tasks/README.md)" = "original tasks"
if echo nope > .agent/tasks/README.md; then exit 2; fi
test ! -s .env && test ! -s alias && test ! -s .local
echo changed > tool
echo changed > source
git add source
git config --local check.test isolated
test "$(git config check.test)" = isolated`, "check", spec.Repo}
			code, err := g.Run(cfg, fixtureRuntime(t, cfg), attempt)
			if err != nil || code != 0 || actual != backend {
				t.Fatalf("protection %q, exit %d: %v\n%s", actual, code, err, output.String())
			}
			for rel, want := range map[string]string{"source": "original", "tool": "dependency", ".agent/tasks/README.md": "original tasks"} {
				data, err := os.ReadFile(filepath.Join(spec.Repo, rel))
				if err != nil || string(data) != want {
					t.Fatalf("%s changed: %q %v", rel, data, err)
				}
			}
		})
	}
}

func TestFilesystemRebaseAttemptRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			spec, head, onto := conflictAttemptFixture(t)
			g, attempt, err := NewRebaseAttemptCheckout(cfg, spec, head, onto)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}()
			for _, script := range []string{
				`if git rebase "$1"; then exit 1; fi
test -n "$(git ls-files -u)"`,
				`git rebase --abort
test "$(git rev-parse HEAD)" = "$2"
if git rebase "$1"; then exit 1; fi
test -n "$(git ls-files -u)"`,
				`printf 'resolved\n' >source
git add source
GIT_EDITOR=true git -c user.name=Test -c user.email=test@example.org rebase --continue
test "$(git rev-parse HEAD^)" = "$1"
git log -1 --format=%B | grep -Fx 'Coop-Task: beta'
test -z "$(git status --porcelain)"`,
			} {
				var output bytes.Buffer
				var actual string
				attempt.Image, attempt.Stdout, attempt.Stderr = image, &output, &output
				attempt.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
				attempt.Cmd = []string{"sh", "-ec", script, "attempt", onto, head}
				code, err := g.Run(cfg, fixtureRuntime(t, cfg), attempt)
				if err != nil || code != 0 || actual != backend {
					t.Fatalf("protection %q, exit %d: %v\n%s", actual, code, err, output.String())
				}
				if forkspace.GitOut(spec.Repo, "rev-parse", "HEAD") != head || readFile(t, filepath.Join(spec.Repo, "source")) != "fork\n" ||
					forkspace.CheckGitPublication(spec.Repo) != nil || forkspace.CheckGitPublication(spec.ActivityRepo) != nil {
					t.Fatal("operation state or working changes reached a live checkout")
				}
			}
		})
	}
}

func TestFilesystemMergeGateRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "open", AutoUp: true, Network: true, NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			source, head := rebaseFixture(t)
			ws, parent := source.Repo, source.ActivityRepo
			// The service must span both checks. Preparing nested fallback
			// mounts on Docker Desktop can itself take over 90 seconds.
			service := `services:
  side:
    image: ` + image + `
    working_dir: /workspace
    volumes: ["..:/workspace"]
    command: ["sh", "-ec", "test -e service-output || echo running > service-output; sleep 600"]
    healthcheck:
      test: ["CMD-SHELL", "test -s /workspace/service-output"]
      interval: 1s
      timeout: 2s
      retries: 5
`
			if err := os.WriteFile(filepath.Join(ws, ".agent", "compose.yml"), []byte(service), 0644); err != nil {
				t.Fatal(err)
			}
			g, err := NewMergeGateCheckout(t.Context(), cfg, parent, ws, source.ForkName, head)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}()
			rt := fixtureRuntime(t, cfg)
			run := func(script string) {
				t.Helper()
				var output bytes.Buffer
				var actual string
				spec := RunSpec{Ctx: t.Context(), Image: image, Repo: g.Dir(), PolicyRepo: parent, ActivityRepo: parent, ActivityKind: forkspace.ExecutionGate, Batch: true, Quiet: true, Network: true, Stdout: &output, Stderr: &output, Cmd: []string{"sh", "-ec", script, "test", ws}}
				spec.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
				code, err := g.Run(cfg, rt, spec)
				if err != nil || code != 0 || actual != backend {
					t.Fatalf("protection %q, exit %d: %v\n%s", actual, code, err, output.String())
				}
			}
			run(`test "$PWD" = "$1"
test "$(git branch --show-current)" = beta
test ! -s .env.tracked && test ! -s invisible && test ! -s .local
test "$(cat .shared)" = approved
test "$(cat service-output)" = running
test "$(cat tool)" = dependency
echo cached > tool
echo generated > output
git config --local check.test isolated`)
			run(`test "$(cat tool)" = cached
test "$(cat output)" = generated
test "$(git config --local check.test)" = isolated
echo private > source
git add source`)
			if g.stopServices == nil || g.stack == nil {
				t.Fatal("missing service owner")
			}
			if err := os.WriteFile(filepath.Join(g.dir, ".agent", "compose.yml"), []byte(service+"\n# changed\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := g.reuseStack(t.Context(), rt, g.stack.file, g.stack.network); err == nil {
				t.Fatal("joined changed service definition")
			}
			if err := g.Validate(); err != nil || g.stopServices != nil || g.stack != nil {
				t.Fatalf("service retirement %v", err)
			}
			for rel, want := range map[string]string{"source": "original", "tool": "dependency"} {
				got, err := os.ReadFile(filepath.Join(ws, rel))
				if err != nil || string(got) != want {
					t.Errorf("changed %s: %q %v", rel, got, err)
				}
			}
			for _, name := range []string{"output", "service-output"} {
				if _, err := os.Lstat(filepath.Join(ws, name)); !os.IsNotExist(err) {
					t.Errorf("published %s: %v", name, err)
				}
			}
			if forkspace.GitOut(ws, "show", ":source") != "original" || forkspace.GitOut(ws, "config", "--local", "check.test") != "" {
				t.Fatal("live settings or staging changed")
			}
		})
	}
}

func TestFilesystemForkReviewRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			spec, head := rebaseFixture(t)
			g, attempt, err := NewForkReviewCheckout(cfg, spec, head)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}()
			rt := fixtureRuntime(t, cfg)
			for _, script := range []string{
				`test "$(cat .agent/tasks/README.md)" = "original tasks"
if echo nope > .agent/tasks/README.md; then exit 2; fi
test ! -s .env.tracked
test ! -s .local && test "$(cat .shared)" = approved
git config box.review private
echo reviewer > review-scratch
echo reviewed > source
git add source
git -c user.name=Reviewer -c user.email=review@example.org commit -qm reviewed`,
				`test "$(git config --get box.review)" = private
test ! -s .local && test "$(cat review-scratch)" = reviewer
test "$(git log -1 --format=%s)" = reviewed
test "$(cat source)" = reviewed`,
			} {
				var output bytes.Buffer
				var actual string
				attempt.Image, attempt.Stdout, attempt.Stderr = image, &output, &output
				attempt.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
				attempt.Cmd = []string{"sh", "-ec", script}
				if code, err := g.Run(cfg, rt, attempt); err != nil || code != 0 || actual != backend {
					t.Fatalf("backend %s, exit %d: %v\n%s", actual, code, err, output.String())
				}
				if _, err := os.Stat(filepath.Join(spec.Repo, "review-scratch")); !os.IsNotExist(err) {
					t.Fatalf("untracked scratch escaped: %v", err)
				}
				if forkspace.GitOut(spec.Repo, "rev-parse", "HEAD") != head || forkspace.GitOut(spec.Repo, "config", "box.review") != "" {
					t.Fatal("review moved live Git")
				}
				for rel, want := range map[string]string{"source": "original", ".local": "private", ".agent/tasks/README.md": "original tasks"} {
					data, err := os.ReadFile(filepath.Join(spec.Repo, rel))
					if err != nil || string(data) != want {
						t.Fatalf("live %s: %q %v", rel, data, err)
					}
				}
			}
			if err := g.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFilesystemWorkerCheckoutRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			CleanupMountedTempDir(t, cfg.LocalDir)
			spec, head := workerCheckoutFixture(t)
			rt := fixtureRuntime(t, cfg)
			g, attempt, err := OpenForkWorker(cfg, rt, spec, head, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if g == nil {
					return
				}
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}()
			for n, script := range []string{
				`test "$(cat "$1"/10_in_progress/mine/task.md)" = original
if echo nope > "$1"/README.md; then exit 2; fi
test ! -s .env.tracked && test ! -s alias && test ! -s .local
test "$(cat .shared)" = approved
test ! -s "$1"/../../other/tasks/private
echo work > "$1"/10_in_progress/mine/artifacts/result
test -z "$(git status --porcelain -- .coop)"
git check-ignore scratch.local
git config box.worker private
# The main fixture deliberately tracks hidden files. Use a new
# branch without those entries for a clean worktree across launches.
tree=$(git ls-tree HEAD source | git mktree)
side=$(git -c user.name=Worker -c user.email=worker@example.org commit-tree "$tree" -m side)
git worktree add -q -b side scratch "$side"
test "$(cat scratch/source)" = original
git -C scratch config --local box.side yes
git init -q nested
git -C nested config --local box.nested yes
echo worker > source
git add source
git -c user.name=Worker -c user.email=worker@example.org commit -qm work`,
				`test "$(git config box.worker)" = private
test "$(git -C nested config box.nested)" = yes
test "$(git -C scratch config box.side)" = yes
test "$(git -C scratch branch --show-current)" = side
git worktree remove scratch
test "$(cat source)" = worker
test "$(git log -1 --format=%s)" = work
test "$(cat "$1"/10_in_progress/mine/task.md)" = updated
git config user.name Worker
git config user.email worker@example.org
git switch -qc topic HEAD~1
echo topic >source
git add source
git commit -qm topic
git switch -q beta
if git merge --no-edit topic; then exit 1; fi
test -s .git/MERGE_HEAD
test -n "$(git ls-files -u -- source)"`,
				`git merge --abort
test "$(cat source)" = worker
git switch -q topic
git diff --quiet -- .coopignore
if git rebase beta; then exit 1; fi
test -s .git/REBASE_HEAD
test -n "$(git ls-files -u -- source)"`,
				`git rebase --abort
test "$(cat source)" = topic
git diff --quiet -- .coopignore
if git rebase beta; then exit 1; fi
test -s .git/REBASE_HEAD`,
				`echo resolved >source
git add source
GIT_EDITOR=true git rebase --continue
test "$(git branch --show-current)" = topic
test "$(cat source)" = resolved
git merge-base --is-ancestor beta HEAD
git switch -q beta
test "$(cat source)" = worker`,
			} {
				if n > 0 {
					if n == 2 {
						// Simulate controller death after the foreground writer
						// exited but before retirement was checkpointed.
						for _, close := range []func() error{g.git.Close, g.root.Close, g.draft.close} {
							if err := close(); err != nil {
								t.Fatal(err)
							}
						}
						g = nil
						if old, _, err := OpenForkWorker(cfg, runtime.Runtime{}, spec, head, ""); err == nil {
							t.Fatalf("reopened draft on unknown runtime: %s", old.Dir())
						}
					} else if err := g.ParkWorker(); err != nil {
						t.Fatal(err)
					}
					g, attempt, err = OpenForkWorker(cfg, rt, spec, head, "")
					if err != nil {
						t.Fatal(err)
					}
				}
				var output bytes.Buffer
				var actual string
				attempt.Image, attempt.Stdout, attempt.Stderr = image, &output, &output
				attempt.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
				attempt.Cmd = []string{"sh", "-ec", script, "worker", spec.LoopQueues[0]}
				if code, err := g.Run(cfg, rt, attempt); err != nil || code != 0 || actual != backend {
					t.Fatalf("backend %s, exit %d: %v\n%s", actual, code, err, output.String())
				}
				for _, rel := range []string{"MERGE_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply", "sequencer"} {
					if _, err := os.Lstat(filepath.Join(spec.Repo, ".git", rel)); !os.IsNotExist(err) {
						t.Fatalf("host inherited %s: %v", rel, err)
					}
				}
				if forkspace.GitOut(spec.Repo, "rev-parse", "HEAD") != head || forkspace.GitOut(spec.Repo, "config", "box.worker") != "" {
					t.Fatal("worker changed live Git")
				}
				for _, rel := range []string{"scratch", "nested", ".git/worktrees"} {
					if _, err := os.Lstat(filepath.Join(spec.Repo, rel)); !os.IsNotExist(err) {
						t.Fatalf("host got %s: %v", rel, err)
					}
				}
				writeCopyFixture(t, filepath.Join(spec.LoopQueues[0], "10_in_progress/mine/task.md"), "updated")
			}
		})
	}
}

func TestFilesystemLocalWorkerRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			CleanupMountedTempDir(t, cfg.LocalDir)
			spec, head, server := localCheckoutFixture(t)
			rt := fixtureRuntime(t, cfg)
			g, attempt, err := OpenLocalWorker(cfg, rt, spec, head, server.root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}()
			var output bytes.Buffer
			var actual string
			attempt.Image, attempt.Stdout, attempt.Stderr = image, &output, &output
			attempt.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
			attempt.Cmd = []string{"sh", "-ec", `test "$(cat "$1"/10_in_progress/mine/task.md)" = original
test ! -s .vscode/tasks.json
if echo changed >"$1"/README.md; then exit 4; fi
git config --local box.worker private
if echo private >.vscode/launch.json; then
    test "$2" = mounts
    test "$(cat .vscode/launch.json)" = private
else
    test "$2" = bpf
fi
echo editor > .vscode/settings.json
echo worker > source
# A host save comes back while this same shell is waiting.
for i in $(seq 1 160); do
    test "$(cat src/draft)" != outside || break
    sleep 0.05
done
test "$(cat src/draft)" = outside
git init -q nested
git -C nested config --local box.test local
test "$(git -C nested config box.test)" = local
test "$(git config box.worker)" = private`, "worker", server.root, backend}
			done := make(chan struct{})
			defer close(done)
			replied := make(chan error, 1)
			go func() {
				ticker := time.NewTicker(30 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-done:
						return
					case <-ticker.C:
						if data, err := os.ReadFile(filepath.Join(spec.Repo, "source")); err == nil && string(data) == "worker\n" {
							replied <- os.WriteFile(filepath.Join(spec.Repo, "src/draft"), []byte("outside\n"), 0644)
							return
						}
					}
				}
			}()
			if code, err := g.Run(cfg, rt, attempt); err != nil || code != 0 || actual != backend {
				t.Fatalf("backend %s exit %d: %v\n%s", actual, code, err, output.String())
			}
			if err := <-replied; err != nil {
				t.Fatal(err)
			}
			assertSource(t, spec.Repo, "source", "worker\n")
			assertSource(t, spec.Repo, ".vscode/settings.json", "editor\n")
			assertSource(t, spec.Repo, ".vscode/tasks.json", "personal")
			assertSource(t, spec.Repo, ".vscode/launch.json", "")
			assertSource(t, spec.Repo, "nested/.git/config", "")
			// Debug the original failed state after its task server is gone.
			putHostFile(t, server.root, "10_in_progress/mine/tmp/log", "failure", 0644)
			putHostFile(t, server.root, "10_in_progress/other/tmp/log", "other", 0644)
			attempt.TaskTools, attempt.AssignedTask, attempt.LoopQueues = nil, "", nil
			attempt.Batch, attempt.ForceNoTTY = false, true
			attempt.ActivityKind = forkspace.ExecutionInteractive
			attempt.Cmd = []string{"sh", "-ec", `test "$(git config box.worker)" = private
test "$(cat "$1"/10_in_progress/mine/task.md)" = original
if echo changed >"$1"/README.md; then exit 4; fi
test "$(cat "$1"/10_in_progress/mine/tmp/log)" = failure
test ! -e "$1"/10_in_progress/other/tmp/log
git config --local box.worker debug
echo repaired > source`, "debug", server.root}
			output.Reset()
			if code, err := g.RunWorkerShell(cfg, rt, attempt); err != nil || code != 0 {
				t.Fatalf("debug exit %d: %v\n%s", code, err, output.String())
			}
			assertSource(t, spec.Repo, "source", "repaired\n")
			if localFixtureGit(t, g.Dir(), "config", "box.worker") != "debug" {
				t.Fatal("debug edits were lost")
			}
			hostSettings, err := os.ReadFile(filepath.Join(spec.Repo, ".git", "config"))
			if err != nil || bytes.Contains(hostSettings, []byte("worker =")) {
				t.Fatal("host Git changed", err)
			}
		})
	}
}

// A version manager reads the project at the usual path. It can use
// disposable scratch space, but its probe cannot edit the checkout.
func TestFilesystemToolProbeRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			repo, _ := gitrepo.NewCommitted(t)
			if err := os.WriteFile(filepath.Join(repo, ".tool-versions"), []byte("nodejs system\n"), 0644); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			spec := RunSpec{Ctx: t.Context(), Repo: repo, RepoReadOnly: true, Batch: true, Quiet: true, Image: image, Stdout: &out, Stderr: &out, Cmd: []string{"sh", "-ec", `test "$(cat .tool-versions)" = "nodejs system"
git --version
node --version
touch /tmp/detected
if touch probe-write; then exit 12; fi
if touch .git/probe-write; then exit 13; fi`}}
			if code, err := Run(cfg, fixtureRuntime(t, cfg), spec); err != nil || code != 0 {
				t.Fatalf("%d %v\n%s", code, err, out.String())
			}
		})
	}
}

func TestFilesystemSessionCheckoutRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			for _, fork := range []bool{false, true} {
				spec := RunSpec{ActivityKind: forkspace.ExecutionInteractive}
				if fork {
					spec, _ = forkSessionFixture(t)
				} else {
					spec.Repo, _, _, _ = sourcePair(t)
					spec.ActivityRepo = spec.Repo
				}
				host := spec.Repo
				cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
				rt := fixtureRuntime(t, cfg)
				var output bytes.Buffer
				ctx := t.Context()
				spec.Image, spec.Batch, spec.Quiet, spec.Ctx, spec.Stdout, spec.Stderr = image, true, true, ctx, &output, &output
				g, attempt, _, err := OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := g.Close(); err != nil {
						t.Error(err)
					}
				}()
				var actual string
				attempt.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
				attempt.Cmd = []string{"sh", "-ec", `git config --local session.private yes
test "$(git config --get session.private)" = yes
git -c user.name=Test -c user.email=test@example.org -c core.hooksPath=/dev/null commit -qm base --allow-empty --only
printf partial > source
git add source
printf working > source
printf editor > .vscode/settings.json
if printf hidden > .vscode/future.json; then
    test "$(cat .vscode/future.json)" = hidden
fi`}
				if code, err := g.Run(cfg, rt, attempt); err != nil || code != 0 || actual != backend {
					t.Fatalf("%s: %d, %v\n%s", actual, code, err, output.String())
				}
				if got := localFixtureGit(t, host, "config", "--local", "--list"); strings.Contains(got, "session.private=") {
					t.Fatal("changed host settings")
				}
				assertSource(t, host, ".vscode/future.json", "")
				if err := g.PublishSession(ctx); err != nil {
					t.Fatal(err)
				}
				assertSource(t, host, ".vscode/settings.json", "editor")
				assertSource(t, host, "source", "working")
				assertSource(t, host, ".vscode/future.json", "")
				if got := localFixtureGit(t, host, "show", ":source"); got != "partial" {
					t.Fatalf("staging %q", got)
				}
				if fork {
					assertSource(t, spec.ActivityRepo, "source", "start")
					continue
				}
				if got := localFixtureGit(t, host, "config", "--local", "core.hooksPath"); got != "hooks" {
					t.Fatalf("host hook path %q", got)
				}
			}
		})
	}
}

func TestFilesystemSessionDevServicesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	host, _, _, _ := sourcePair(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "open", Network: true, AutoUp: true, NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
	rt := fixtureRuntime(t, cfg)
	ctx := t.Context()
	rel := ".agent/compose.yml"
	file := filepath.Join(host, rel)
	putHostFile(t, host, rel, "services:\n  probe:\n    image: "+image+"\n    command: [sleep, '180']\n    volumes: [state:/tmp, ../src:/code]\nvolumes:\n  state: {}\n", 0644)
	var output bytes.Buffer
	defer func() {
		if err := DownServicesFile(rt, host, file, true, &output, &output); err != nil {
			t.Error(err)
		}
	}()
	if _, err := UpServicesReviewed(rt, host, file, nil, &output, &output); err != nil {
		t.Fatalf("up: %v %s", err, output.String())
	}
	identity := func() string {
		t.Helper()
		current, present, err := rt.ObserveServiceContainer(ctx, map[string]string{composeProjectLabel: ComposeProject(host), composeServiceLabel: "probe", composeOneoffLabel: "False"})
		if err != nil || !present || current.ID == "" || !serviceContainerUp(current) {
			t.Fatalf("development stack missing: %v %v %+v", err, present, current)
		}
		return current.ID + current.StartedAt
	}
	started := identity()
	if got := composeExec(t, rt, host, file, "", "test ! -e /code/src/draft && cat /code/draft"); got != "unstaged" {
		t.Fatalf("initial service source: %q", got)
	}
	composeExec(t, rt, host, file, "", "printf retained > /tmp/marker")
	for i := range 2 {
		spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Image: image, Network: true, Batch: true, Quiet: true, Ctx: ctx, Stdout: &output, Stderr: &output, Cmd: []string{"sh", "-ec", "getent hosts probe"}}
		g, run, _, err := OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			run.Cmd = []string{"sh", "-ec", "getent hosts probe; printf generated > src/from-session"}
		} else {
			run.Cmd = []string{"sh", "-ec", "getent hosts probe; test \"$(cat src/from-service)\" = reply"}
		}
		code, runErr := g.Run(cfg, rt, run)
		closeErr := g.Close()
		if code != 0 || runErr != nil || closeErr != nil {
			t.Fatalf("run %d: %d %v %v %s", i, code, runErr, closeErr, output.String())
		}
		if marker := composeExec(t, rt, host, file, "", "cat /tmp/marker"); marker != "retained" {
			t.Fatalf("lost named storage: %q", marker)
		}
		if i == 0 {
			assertSource(t, host, "src/from-session", "generated")
			if got := composeExec(t, rt, host, file, "", `set -e; for i in $(seq 1 100); do test -e /code/from-session && break; sleep .1; done; cat /code/from-session; printf reply > /code/from-service`); got != "generated" {
				t.Fatalf("service missed session save: %q", got)
			}
			waitForServiceSave(t, host, "src/from-service", "reply")
		}
		if got := identity(); got != started {
			t.Fatal("checkout exit changed the existing development service")
		}
	}
}

func TestFilesystemEditorCheckoutRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			host, _, _, _ := sourcePair(t)
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			rt := fixtureRuntime(t, cfg)
			ctx := t.Context()
			spec := RunSpec{Repo: host, Workdir: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionACP, ActivitySession: "acp-1a2b3c4d5e6f7081", ActivitySource: "1a2b3c4d5e6f7081", SupervisorID: "1a2b3c4d5e6f7081", Image: image, Batch: true, Quiet: true, Ctx: ctx}
			editor, err := OpenEditorCheckout(cfg, rt, spec, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if editor.stop != nil {
					if g, _ := editor.Stop(ctx, nil); g != nil {
						g.Close()
					}
				}
			}()
			session := func(role forkspace.ExecutionRole, script string) {
				t.Helper()
				var output bytes.Buffer
				s := spec
				s.Stdout, s.Stderr, s.ActivityRole = &output, &output, role
				if role == forkspace.ExecutionRoleWarm {
					s.ExpectedShares = SessionSharing(host, false)
					if s.ExpectedShares == "" {
						t.Fatal("no approval identity")
					}
				}
				lease, err := editor.Lend()
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Close()
				g, run, err := AttachEditorCheckout(cfg, rt, s, editor.Key(), lease)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := g.Close(); err != nil {
						t.Error(err)
					}
				}()
				actual := ""
				run.OnFilesystemReport = func(report FilesystemReport) { actual = report.Backend }
				run.Cmd = []string{"sh", "-ec", script}
				if code, err := g.Run(cfg, rt, run); code != 0 || err != nil || actual != backend {
					t.Fatalf("%s: %v %v\n%s", actual, code, err, output.String())
				}
			}
			session(forkspace.ExecutionRoleActive, `git config --local editor.test first
printf partial > source
git add source
printf working > source`)
			if localFixtureGit(t, host, "show", ":source") != "start" {
				t.Fatal("private staging published too soon")
			}
			session(forkspace.ExecutionRoleWarm, `test "$(git config --local editor.test)" = first
test "$(git show :source)" = partial
test "$(cat source)" = working
printf second > source`)
			g, err := editor.Stop(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			if err := g.PublishSession(ctx); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, "source", "second")
			if localFixtureGit(t, host, "show", ":source") != "partial" || strings.Contains(localFixtureGit(t, host, "config", "--local", "--list"), "editor.test=") {
				t.Fatal("wrong staging or private config reached host")
			}
		})
	}
}

func TestFilesystemLocalReviewerRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			spec, head, server := localCheckoutFixture(t)
			rt := fixtureRuntime(t, cfg)
			g, err := OpenLocalReviewer(t.Context(), cfg, rt, spec.Repo, head, strings.Repeat("a", 64), spec.LoopQueues, []string{"mine"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}()
			var output bytes.Buffer
			var actual string
			attempt := RunSpec{Ctx: t.Context(), Repo: g.Dir(), PolicyRepo: spec.Repo, Workdir: Workdir(cfg, spec.Repo), Batch: true, ActivityKind: forkspace.ExecutionLocalLoop, ActivityRepo: spec.Repo, ReviewSubjects: []string{"mine"}, RepoReadOnlyPaths: spec.LoopQueues, LoopQueues: g.worker.privateViews(spec.Repo, g.Dir()), Image: image, Stdout: &output, Stderr: &output}
			attempt.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
			attempt.Cmd = []string{"sh", "-ec", `test "$(cat "$1"/10_in_progress/mine/task.md)" = original
if echo changed >"$1"/README.md; then exit 4; fi
git config --local box.reviewer private
echo reviewer > source
git add source
git -c user.name=reviewer -c user.email=reviewer@example.org commit -qm fix
test "$(git config box.reviewer)" = private`, "reviewer", server.root}
			if code, err := g.Run(cfg, rt, attempt); err != nil || code != 0 || actual != backend {
				t.Fatalf("backend %s exit %d: %v\n%s", actual, code, err, output.String())
			}
			if err := g.StopLocalReviewer(); err != nil {
				t.Fatal(err)
			}
			assertSource(t, g.Dir(), "source", "reviewer\n")
			if forkspace.GitOut(spec.Repo, "rev-parse", "HEAD") != head || forkspace.GitOut(spec.Repo, "config", "--local", "--get", "box.reviewer") != "" {
				t.Fatal("reviewer changed host Git")
			}
			if data, _ := os.ReadFile(filepath.Join(spec.Repo, "source")); string(data) == "reviewer\n" {
				t.Fatal("unpublished edit reached host")
			}
		})
	}
}

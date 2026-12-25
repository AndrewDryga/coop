//go:build filesystemruntimee2e

package box

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestFilesystemSessionBoundariesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		for _, scenario := range []string{"links", "added"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				var host string
				if scenario == "links" {
					host = linkedGitSettingsProject(t)
				} else {
					host, _ = gitSettingsProject(t)
				}
				liveServiceState(t)
				cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
				rt := fixtureRuntime(t, cfg)
				git := func(args ...string) string { return localFixtureGit(t, host, args...) }
				if scenario == "links" {
					for _, name := range []string{"hooks", "info"} {
						original := filepath.Join(host, ".git", name)
						if err := os.Rename(original, filepath.Join(host, "settings", name)); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink("../settings/"+name, original); err != nil {
							t.Fatal(err)
						}
					}
					putHostFile(t, host, "settings/hooks/notice", "owner", 0644)
					putHostFile(t, host, "settings/info/exclude", "*.local\n", 0644)
				}
				var out bytes.Buffer
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Image: image, Batch: true, Quiet: true, Ctx: ctx, Stdout: &out, Stderr: &out}
				g, run, key, err := OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
				if err != nil {
					t.Fatal(err)
				}
				var actual string
				run.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
				var script string
				if scenario == "links" {
					script = `test "$(git config --get project.value)" = included
`
				}
				script += `git config --local session.private yes
printf ready > ready
for i in $(seq 1 300); do test -e proceed && break; sleep .1; done
test -e proceed
test "$(git config --local session.private)" = yes
`
				if scenario == "links" {
					script += `printf private > settings/hooks/notice
printf '*.box\n' > settings/info/exclude
printf '[project]\n\tvalue = private\n' > shared.gitconfig
printf '[project]\n\tvalue = session\n' > settings/project
`
				} else {
					script += `test ! -e extra/.git
test ! -e module/.git
git init -q nested
git -C nested config --local session.private nested
git worktree add -q -b local-side side HEAD
git -C side config --local session.side local
`
				}
				run.Cmd = []string{"sh", "-ec", script}
				done := make(chan error, 1)
				go func() {
					code, err := g.Run(cfg, rt, run)
					if code != 0 || err != nil {
						err = fmt.Errorf("code %d: %v", code, err)
					}
					done <- err
				}()
				running := true
				defer func() {
					if running {
						cancel()
						<-done
						_ = g.Close()
					}
				}()
				deadline := time.Now().Add(45 * time.Second)
				for {
					if body, _ := os.ReadFile(filepath.Join(host, "ready")); string(body) == "ready" {
						break
					}
					select {
					case err := <-done:
						running = false
						_ = g.Close()
						t.Fatalf("ended early: %v\n%s", err, out.String())
					case <-time.After(50 * time.Millisecond):
						if time.Now().After(deadline) {
							t.Fatal("missing session greeting")
						}
					}
				}
				head := git("rev-parse", "HEAD")
				if strings.Contains(git("config", "--local", "--list"), "session.private") {
					t.Fatal("host settings changed during launch")
				}
				var pointer, extra string
				if scenario == "links" {
					if git("config", "--get", "project.value") != "included" {
						t.Fatal("host include not effective")
					}
					putHostFile(t, host, "replacement", "[project]\n\tvalue = updated\n", 0644)
					if err := os.Rename(filepath.Join(host, "replacement"), filepath.Join(host, "shared.gitconfig")); err != nil {
						t.Fatal(err)
					}
					putHostFile(t, host, "settings/new-project", readFile(t, filepath.Join(host, "settings/project"))+"\n[owner]\n\tvalue = current\n", 0644)
					if err := os.Symlink("../settings/new-project", filepath.Join(host, ".git/config-new")); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(filepath.Join(host, ".git/config-new"), filepath.Join(host, ".git/config")); err != nil {
						t.Fatal(err)
					}
				} else {
					lib, child := gitrepo.New(t)
					putHostFile(t, lib, "source", "owner", 0644)
					child("add", "source")
					child("commit", "-qm", "module")
					git("worktree", "add", "-q", "-b", "host-side", "extra", "HEAD")
					git("-c", "protocol.file.allow=always", "submodule", "add", "-q", lib, "module")
					pointer = readFile(t, filepath.Join(host, "module/.git"))
					extra = readFile(t, filepath.Join(host, "extra/.git"))
				}
				// Signal through a private, ordinary fixture file. Host staging
				// changes can legitimately defer a live transfer during a scan.
				putHostFile(t, run.Repo, "proceed", "go", 0644)
				err = <-done
				running = false
				if closeErr := g.Close(); err != nil || closeErr != nil || actual != backend {
					t.Fatalf("%s: %v %v\n%s", actual, err, closeErr, out.String())
				}
				verify := func() {
					t.Helper()
					if git("rev-parse", "HEAD") != head || strings.Contains(git("config", "--local", "--list"), "session.") {
						t.Fatal("host history or settings changed")
					}
					git("status", "--porcelain")
					if scenario == "links" {
						assertSource(t, host, "settings/hooks/notice", "owner")
						assertSource(t, host, "settings/info/exclude", "*.local\n")
						if git("config", "--get", "project.value") != "updated" || git("config", "--get", "owner.value") != "current" {
							t.Fatal("lost a host settings update")
						}
					} else {
						assertSource(t, host, "module/.git", pointer)
						assertSource(t, host, "extra/.git", extra)
						git("submodule", "status")
						git("-C", "extra", "status", "--porcelain")
						for _, name := range []string{"nested/.git", "side/.git", ".git/worktrees/side"} {
							if _, err := os.Lstat(filepath.Join(host, name)); !os.IsNotExist(err) {
								t.Fatalf("host acquired %s", name)
							}
						}
					}
				}
				verify()
				saved, err := SavedSessionCheckpoint(host, key.Key)
				if err != nil {
					t.Fatal(err)
				}
				again, resumed, _, err := OpenSessionCheckout(cfg, rt, spec, saved)
				if err != nil {
					// A new host policy requires a fresh admission.
					if !strings.Contains(err.Error(), "sharing rules changed") {
						t.Fatalf("unexpected resume error: %v", err)
					}
					t.Logf("changed policy required a new session: %v", err)
					again, resumed, _, err = OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
					if err != nil {
						t.Fatal(err)
					}
				}
				defer again.Close()
				script = "git status --porcelain >/dev/null; git config --local session.second yes"
				if scenario == "added" {
					script += "; git submodule update --init module; test \"$(cat module/source)\" = owner; git -C module checkout -q --detach HEAD"
				}
				resumed.Cmd = []string{"sh", "-ec", script}
				if code, err := again.Run(cfg, rt, resumed); err != nil || code != 0 {
					t.Fatalf("restart %d: %v\n%s", code, err, out.String())
				}
				verify()
			})
		}
	}
}

func TestFilesystemSessionWorkspaceRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		if backend == "mounts" && os.Getenv("COOP_RUNTIME") == "container" {
			continue
		}
		t.Run(backend, func(t *testing.T) {
			root, git := gitrepo.New(t)
			host := realPath(t, root)
			const setting = ".vscode/settings.json"
			const task = ".vscode/tasks.json"
			for name, body := range map[string]string{
				".gitignore":     ".vscode/*.json\n!.vscode/open.json\n.private/\n",
				"src/.gitignore": ".zed/*.json\n!.zed/open.json\n",
				"src/app":        "app", "docs/readme": "readme", setting: "first", task: "owner",
				".vscode/other.json": "secret", "src/.zed/local.json": "local",
			} {
				putHostFile(t, host, name, body, 0644)
			}
			git("add", "-A")
			git("add", "-f", setting)
			git("commit", "-qm", "first")
			git("switch", "-qc", "second")
			putHostFile(t, host, setting, "second", 0644)
			git("commit", "-qam", "second")
			git("switch", "-q", "main")
			before := readFile(t, filepath.Join(host, ".git/config"))
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			rt := fixtureRuntime(t, cfg)
			ctx := t.Context()
			launch := func(script string) {
				t.Helper()
				var out bytes.Buffer
				var actual string
				spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Image: image, Batch: true, Quiet: true, Ctx: ctx, Stdout: &out, Stderr: &out}
				g, run, _, err := OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
				if err != nil {
					t.Fatal(err)
				}
				defer g.Close()
				run.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
				run.Cmd = []string{"sh", "-ec", script}
				if code, err := g.Run(cfg, rt, run); code != 0 || err != nil || actual != backend {
					t.Fatalf("%s: %d %v\n%s", actual, code, err, out.String())
				}
				if err := g.PublishSession(ctx); err != nil {
					t.Fatal(err)
				}
			}
			launch(`git config --local test.scope private
git switch -q second
test "$(cat .vscode/settings.json)" = second
test -z "$(git status --porcelain)"
git switch -q main
test "$(cat .vscode/settings.json)" = first
test -z "$(git status --porcelain)"
git sparse-checkout set --cone src .vscode
test ! -e docs/readme
git sparse-checkout disable
test "$(cat docs/readme)" = readme
git init --bare -q /tmp/upstream
git remote add local /tmp/upstream
git -c protocol.file.allow=always push -qu local main
test "$(git config branch.main.remote)" = local
test "$(git rev-parse '@{upstream}')" = "$(git rev-parse HEAD)"
test "$(git config test.scope)" = private
test ! -s .vscode/tasks.json
test ! -s src/.zed/local.json
mkdir -p src/.zed
for f in .vscode/new.json .vscode/tasks.json src/.zed/local.json src/.zed/future.json; do
  if printf private > "$f"; then test "$(cat "$f")" = private; fi
done
if mkdir .private; then printf own > .private/new; fi
printf public > .vscode/open.json
printf nested > src/.zed/open.json
printf edit > .vscode/settings.json`)
			assertSource(t, host, setting, "edit")
			assertSource(t, host, task, "owner")
			assertSource(t, host, "src/.zed/local.json", "local")
			assertSource(t, host, "src/.zed/open.json", "nested")
			assertSource(t, host, ".vscode/open.json", "public")
			assertSource(t, host, ".git/config", before)
			for _, name := range []string{".vscode/new.json", "src/.zed/future.json", ".private"} {
				if _, err := os.Lstat(filepath.Join(host, name)); !os.IsNotExist(err) {
					t.Fatalf("private path reached host: %s %v", name, err)
				}
			}
			if err := ReviewIgnoredFileShare(ctx, host, task, true, func() bool { return true }); err != nil {
				t.Fatal(err)
			}
			launch(`test "$(cat .vscode/tasks.json)" = owner
test ! -s .vscode/other.json
printf shared > .vscode/tasks.json
printf private > .vscode/missing.json || :`)
			assertSource(t, host, task, "shared")
			assertSource(t, host, ".vscode/other.json", "secret")
			assertSource(t, host, ".vscode/missing.json", "")
			if err := ReviewIgnoredFileShare(ctx, host, task, false, func() bool { return true }); err != nil {
				t.Fatal(err)
			}
			launch(`test ! -s .vscode/tasks.json; test ! -s .vscode/other.json
git status --porcelain >/dev/null
git sparse-checkout set --cone src .vscode
test ! -e docs/readme
printf sparse > src/app`)
			assertSource(t, host, "docs/readme", "readme")
			assertSource(t, host, "src/app", "sparse")
			assertSource(t, host, task, "shared")
		})
	}
}

func TestFilesystemSessionNestedRuntime(t *testing.T) {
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
			host, git := gitrepo.New(t)
			host = realPath(t, host)
			const setting = "pkg/.claude/settings.json"
			const helper = "pkg/tools/check.sh"
			const old = `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"bash tools/check.sh"}]}]}}`
			putHostFile(t, host, setting, old, 0644)
			putHostFile(t, host, helper, "owner", 0644)
			putHostFile(t, host, "pkg/.codex/hooks.json", "{}", 0644)
			putHostFile(t, host, "gates/pre-commit", "gate", 0644)
			git("config", "core.hooksPath", "gates")
			git("add", ".")
			git("commit", "-qm", "owner")
			git("switch", "-qc", "other")
			git("rm", "-q", setting)
			git("commit", "-qm", "removed")
			git("switch", "-q", "main")
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			rt := fixtureRuntime(t, cfg)
			var out bytes.Buffer
			ctx := t.Context()
			spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Image: image, Batch: true, Quiet: true, Ctx: ctx, Stdout: &out, Stderr: &out}
			g, run, _, err := OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			var actual string
			run.OnFilesystemReport = func(r FilesystemReport) { actual = r.Backend }
			run.Cmd = []string{"sh", "-ec", `git switch -q other
test ! -e pkg/.claude/settings.json
test -z "$(git status --porcelain)"
git switch -q main
grep -q 'tools/check.sh' pkg/.claude/settings.json
test -z "$(git status --porcelain)"
mkdir -p build/.claude nested/.codex/rules pkg/.codex/agents pkg/.claude/skills/example
printf '{}' > build/.claude/settings.json
rm -rf build
printf '{}' > replacement
mv replacement pkg/.claude/settings.json
rm pkg/.codex/hooks.json
printf changed > pkg/tools/check.sh
printf check > gates/pre-commit
printf 'model = "demo"\n' >nested/.codex/config.toml
printf rule >nested/.codex/rules/local.rules
mkdir -p .claude/skills/first .codex/agents
printf first >.claude/skills/first/SKILL.md
printf agent >.codex/agents/new.toml
printf role >pkg/.codex/agents/example.toml
printf skill >pkg/.claude/skills/example/SKILL.md
test "$(cat pkg/tools/check.sh)" = changed
test "$(cat pkg/.claude/settings.json)" = '{}'
test ! -e pkg/.codex/hooks.json`}
			if code, err := g.Run(cfg, rt, run); code != 0 || err != nil || actual != backend {
				t.Fatalf("%s %d: %v\n%s", actual, code, err, out.String())
			}
			assertSource(t, host, ".claude/skills/first/SKILL.md", "first")
			assertSource(t, host, ".codex/agents/new.toml", "agent")
			assertSource(t, host, "pkg/.claude/skills/example/SKILL.md", "skill")
			assertSource(t, host, "pkg/.codex/agents/example.toml", "role")
			if err := g.PublishSession(ctx); !errors.Is(err, ErrSessionApproval) {
				t.Fatalf("approval: %v", err)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, setting, old)
			assertSource(t, host, helper, "owner")
			assertSource(t, host, "gates/pre-commit", "gate")
			assertSource(t, host, "pkg/.codex/hooks.json", "{}")
			assertSource(t, host, "nested/.codex/config.toml", "")
			groups, err := ReviewApprovalGroups(cfg, host)
			if err != nil || len(groups) != 1 || len(groups[0].Changes) != 6 {
				t.Fatalf("missing approval group: %d %v", len(groups), err)
			}
			putHostFile(t, host, "unrelated", "mine", 0644)
			if _, err := groups[0].Publish(ctx); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, setting, "{}")
			assertSource(t, host, helper, "changed")
			assertSource(t, host, "pkg/.codex/hooks.json", "")
			assertSource(t, host, "gates/pre-commit", "check")
			assertSource(t, host, "nested/.codex/config.toml", "model = \"demo\"\n")
			assertSource(t, host, "nested/.codex/rules/local.rules", "rule")
			assertSource(t, host, "unrelated", "mine")
		})
	}
}

func TestFilesystemSessionLinkedModuleRuntime(t *testing.T) {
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
			repo, _, original := linkedModuleRepo(t)
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
			rt := fixtureRuntime(t, cfg)
			var output bytes.Buffer
			ctx := t.Context()
			spec := RunSpec{Ctx: ctx, Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output}
			run := func(saved SessionCheckpoint, script string) SessionCheckpoint {
				t.Helper()
				g, r, next, err := OpenSessionCheckout(cfg, rt, spec, saved)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := g.Close(); err != nil {
						t.Error(err)
					}
				}()
				if err := g.ContinueSession(ctx); err != nil {
					t.Fatal(err)
				}
				var actual string
				r.OnFilesystemReport = func(report FilesystemReport) { actual = report.Backend }
				r.Cmd = []string{"sh", "-ec", script}
				if code, err := g.Run(cfg, rt, r); code != 0 || err != nil || actual != backend {
					t.Fatalf("%s %d %v\n%s", actual, code, err, output.String())
				}
				if saved.Key == "" {
					if err := g.PublishSession(ctx); !errors.Is(err, ErrSessionApproval) {
						t.Fatalf("approval: %v", err)
					}
				}
				return next
			}
			const setting = "settings/module"
			before := readFile(t, filepath.Join(repo, setting))
			saved := run(SessionCheckpoint{}, `test "$(git -C group/lib config --get project.label)" = original
test "$(git -C group/lib config --get project.fromCommon)" = included
test "$(git -C group/lib config --get project.fromInclude)" = host
printf local >group/lib/lib.go
if git submodule update --init --no-fetch group/lib; then exit 6; fi
test "$(cat group/lib/lib.go)" = local
git -C group/lib restore -- lib.go
git submodule update --recursive --init --no-fetch group/lib
test "$(cat group/lib/nested/version)" = second
printf staged >group/lib/lib.go
git -C group/lib add lib.go
printf '\n[project]\n\tlabel = reviewed\n' >>settings/module`)
			assertSource(t, repo, setting, before)
			groups, err := ReviewApprovalGroups(cfg, repo)
			if err != nil || len(groups) != 1 || len(groups[0].Changes) != 1 {
				t.Fatalf("reviews: %d %v", len(groups), err)
			}
			if _, err := groups[0].Publish(ctx); err != nil {
				t.Fatal(err)
			}
			run(saved, `test "$(git -C group/lib config --get project.label)" = reviewed
test "$(git -C group/lib diff --cached --name-only)" = lib.go
test "$(cat group/lib/nested/version)" = second`)
			assertSource(t, repo, "settings/lib-config", original)
			assertSource(t, repo, "group/lib/nested/version", "first\n")
			assertSource(t, repo, "group/lib/lib.go", "package lib\n")
		})
	}
}

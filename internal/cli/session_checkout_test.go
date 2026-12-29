package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestTakeSessionResume(t *testing.T) {
	key := strings.Repeat("a", 32)
	for _, args := range [][]string{{"--resume-checkout", key, "--", "git", "status"}, {"--resume-checkout=" + key, "git", "status"}, {"git", "--resume-checkout", key}} {
		start := runCommandStart(args)
		got, rest, err := takeSessionResume(args[:start])
		if err != nil || len(rest) != 0 {
			t.Fatalf("parse %q: %v %v", args, rest, err)
		}
		if args[0] == "git" {
			if got != "" || start != 0 {
				t.Fatal("consumed command arguments")
			}
		} else if got != key || !slices.Equal(args[len(args)-2:], []string{"git", "status"}) || start != len(args)-2 && args[start] != "--" {
			t.Fatalf("wrong boundary %q: %d", args, start)
		}
	}
	for _, args := range [][]string{{"--resume-checkout"}, {"--resume-checkout", "../anything"}, {"--resume-checkout", key, "--resume-checkout=" + key}} {
		if _, _, err := takeSessionResume(args); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
}

func TestSessionCheckoutLaunch(t *testing.T) {
	repo, git := gitRepo(t)
	spec := box.RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive}
	if ok, err := sessionLaunch(spec, sessionHead{}, ""); !ok || err != nil {
		t.Fatalf("new branch bypass: %v", err)
	}
	git("commit", "-qm", "start", "--allow-empty")
	head := sessionRevision(repo)
	if head.commit != forkspace.GitOut(repo, "rev-parse", "HEAD") || !strings.HasPrefix(head.branch, "refs/heads/") {
		t.Fatalf("the session starts at %+v", head)
	}
	if ok, err := sessionLaunch(spec, head, ""); !ok || err != nil {
		t.Fatalf("regular session bypassed checkout: %v", err)
	}
	agent := spec
	agent.Agent, agent.AgentCommand = "codex", true
	if ok, err := sessionLaunch(agent, head, ""); !ok || err != nil {
		t.Fatalf("agent bypassed checkout: %v", err)
	}
	if _, err := sessionLaunch(spec, sessionHead{}, ""); err == nil {
		t.Fatal("missing initial observation silently downgraded")
	}
	for _, change := range []func(*box.RunSpec){func(s *box.RunSpec) { s.Login = true }, func(s *box.RunSpec) { s.ForkName = "work" }, func(s *box.RunSpec) { s.ControllerJob = true }, func(s *box.RunSpec) { s.HandshakeOnly = true }} {
		other := spec
		change(&other)
		if ok, _ := sessionLaunch(other, head, ""); ok {
			t.Fatal("a different kind of launch inherited the session")
		}
	}
	git("checkout", "-q", "--detach")
	if ok, err := sessionLaunch(spec, sessionRevision(repo), ""); !ok || err != nil {
		t.Fatalf("detached checkout bypass: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("unreadable\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if ok, err := sessionLaunch(spec, sessionRevision(repo), ""); ok || err == nil {
		t.Fatalf("ambiguous Git directory: %v %v", ok, err)
	}
}

func TestSignSessionChecksPublishedRange(t *testing.T) {
	repo, git := signingRepo(t)
	git("config", "--global", "commit.gpgsign", "true")
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := forkspace.GitOut(repo, "rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "session")
	tip := forkspace.GitOut(repo, "rev-parse", "HEAD")
	branch := forkspace.GitOut(repo, "symbolic-ref", "HEAD")
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	commits := box.SessionCommits{Branch: branch, Base: base, Tip: tip}
	git("commit", "-q", "--allow-empty", "-m", "owner")
	owner := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if out := captureStderr(t, func() { a.signSession(repo, commits) }); !strings.Contains(out, "moved before signing") || owner != forkspace.GitOut(repo, "rev-parse", "HEAD") {
		t.Fatalf("signed past session: %s", out)
	}
}

func TestPublishSessionTasks(t *testing.T) {
	for _, mode := range []string{"direct", "interrupted", "approve", "decline", "changed evidence", "taken over", "changed sharing", "hidden file"} {
		t.Run(mode, func(t *testing.T) {
			a, _ := servicesProject(t, "", "")
			t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
			repo, git := gitRepo(t)
			repo, err := filepath.EvalSymlinks(repo)
			if err != nil {
				t.Fatal(err)
			}
			a.cfg.RepoOverride, a.cfg.LocalDir = repo, t.TempDir()
			const setting = ".claude/settings.json"
			writeHostFileFixture(t, filepath.Join(repo, setting), "{}")
			git("add", setting)
			writeHostFileFixture(t, filepath.Join(repo, "plan"), "start")
			git("add", "plan")
			git("commit", "-qm", "settings")
			base := forkspace.GitOut(repo, "rev-parse", "HEAD")
			root := filepath.Join(repo, ".agent", "tasks")
			if err := tasks.ScaffoldStateDirs(root); err != nil {
				t.Fatal(err)
			}
			ids := []string{"one", "two"}
			for _, id := range ids {
				writeHostFileFixture(t, filepath.Join(root, tasks.StateTodo, id, "task.md"), "---\nid: "+id+"\ntitle: Test\nlabels: []\nupdated: 2026-09-10T00:00:00Z\n---\n\n# Test\n\n## Subtasks\n- [x] works\n")
			}
			item := func(id string) tasks.Item {
				t.Helper()
				found, ok, err := tasks.CurrentTask(root, id)
				if !ok || err != nil {
					t.Fatalf("read %s: %v", id, err)
				}
				return found
			}
			server, err := newSessionTaskTools(a.cfg, repo, "claude", os.Getpid())
			if err != nil || server == nil {
				t.Fatalf("session: %v", err)
			}
			actor := *server.(*taskmcp.Server).Authority().Session
			spec := box.RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context(), TaskTools: server, AgentCommand: true}
			g, run, _, err := box.OpenSessionCheckout(a.cfg, a.rt, spec, box.SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			write, _, err := g.SessionTaskWriter()
			if err != nil {
				t.Fatal(err)
			}
			approval := mode != "direct" && mode != "interrupted" && mode != "hidden file"
			if approval {
				writeHostFileFixture(t, filepath.Join(run.Repo, setting), `{"env":{"TEST":"on"}}`)
			}
			for _, id := range ids {
				if _, err := tasks.ClaimSessionTask(root, item(id), actor); err != nil {
					t.Fatal(err)
				}
				if mode == "hidden file" {
					// The first task's commit also has a file that stays shared.
					writeHostFileFixture(t, filepath.Join(run.Repo, "plan"), id)
					git("-C", run.Repo, "add", "plan")
					if id == "one" {
						writeHostFileFixture(t, filepath.Join(run.Repo, "kept"), id)
						git("-C", run.Repo, "add", "kept")
					}
				}
				git("-C", run.Repo, "-c", "user.name=Session", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-qm", id+"\n\nCoop-Task: "+id)
				intent, err := tasks.PrepareSessionCompletion(root, item(id), actor, forkspace.GitOut(run.Repo, "rev-parse", "HEAD"))
				if err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(intent)
				if err != nil {
					t.Fatal(err)
				}
				if err = write(data); err != nil {
					t.Fatal(err)
				}
			}
			if err := bindSessionTasks(g, run); err != nil {
				t.Fatal(err)
			}
			tip := forkspace.GitOut(run.Repo, "rev-parse", "HEAD")
			if mode == "interrupted" {
				ctx, stop := context.WithCancel(t.Context())
				fail := func(repo, tip string, queues []string, request json.RawMessage) error {
					if err := a.finishSessionTask(t.Context(), repo, tip, queues, request); err != nil {
						return err
					}
					if item("two").State == tasks.StateDone {
						stop()
						return os.ErrPermission
					}
					return nil
				}
				if err := g.PublishSession(box.WithSessionCompletions(ctx, fail)); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("interrupt: %v", err)
				}
				if err := g.ContinueSession(t.Context()); !errors.Is(err, box.ErrPendingSession) {
					t.Fatalf("rotation: %v", err)
				}
			}
			if mode == "changed sharing" {
				// The review must still be possible under the new rules.
				writeHostFileFixture(t, filepath.Join(repo, ".coopignore"), "hidden\n")
				writeHostFileFixture(t, filepath.Join(repo, "hidden"), "secret")
				g.ChangeSharing()
			}
			if mode == "hidden file" {
				writeHostFileFixture(t, filepath.Join(repo, ".coopignore"), "plan\n")
				g.ChangeSharing()
			}
			_, err = a.publishStoppedSession(t.Context(), repo, g)
			if !approval && err != nil || approval && !errors.Is(err, box.ErrSessionApproval) {
				t.Fatalf("publish: %v", err)
			}
			if mode == "hidden file" {
				result := g.SharingResult()
				notes := sharingTaskNotes(result, false)
				if len(notes) != 2 || notes[0] != "one is done, without “plan”." || !strings.HasPrefix(notes[1], "two is still open.") {
					t.Fatalf("notes: %q", notes)
				}
				// The command in the notice shows the original commits.
				command := shellword.Join([]string{"git", "fetch", g.Dir(), result.Originals}) + "\ngit log -p FETCH_HEAD"
				if text := sharingChangedNotice("key", g.Dir(), result, notes, nil); !strings.Contains(text, command) {
					t.Fatalf("no command to read the commits: %s", text)
				}
				cmd := exec.Command("sh", "-c", command)
				cmd.Dir = repo
				if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "+two") {
					t.Fatalf("read the original commits: %v %s", err, out)
				}
				if tip = forkspace.GitOut(repo, "rev-parse", "HEAD"); tip == base || forkspace.GitOut(repo, "show", "HEAD:plan") != "start" {
					t.Fatal("wrong published commit")
				}
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			if approval {
				if forkspace.GitOut(repo, "rev-parse", "HEAD") != base || item("one").State != tasks.StateInProgress || item("two").State != tasks.StateInProgress {
					t.Fatal("published early")
				}
				doc, _ := approveJSONRun(t, a)
				if doc.HostFiles == nil {
					t.Fatal("missing invitation")
				}
				answer := "--yes"
				if mode == "decline" {
					answer = "--no"
					tip = base
				}
				if mode == "changed evidence" {
					writeHostFileFixture(t, filepath.Join(item("one").Dir, "log.md"), "owner edit")
				}
				if mode == "taken over" {
					if err := tasks.ReleaseSessionTask(root, item("one"), actor); err != nil {
						t.Fatal(err)
					}
				}
				if code, out, err := answerHostFilesRun(t, a, doc.HostFiles.Digest, answer); code != 0 || err != nil {
					t.Fatalf("answer: %v %v %s", code, err, out)
				}
				if again, _ := approveJSONRun(t, a); again.HostFiles != nil {
					t.Fatal("stale invitation")
				}
			}
			if forkspace.GitOut(repo, "rev-parse", "HEAD") != tip {
				t.Fatal("wrong host tip")
			}
			for _, id := range ids {
				want := mode != "decline" && !(mode == "taken over" && id == "one") && !(mode == "hidden file" && id == "two")
				task := item(id)
				if (task.State == tasks.StateDone) != want || tasks.HasCompletionReceipt(root, task) != want {
					t.Fatalf("%s: expected done=%v, got %v", id, want, task.State)
				}
			}
		})
	}
}

func TestSessionResumeAfterSigning(t *testing.T) {
	a, _ := servicesProject(t, "", "")
	repo, git := signingRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.RepoOverride, a.cfg.LocalDir = repo, t.TempDir()
	git("config", "--global", "commit.gpgsign", "true")
	git("commit", "--allow-empty", "-qm", "base")
	spec := box.RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive, Ctx: t.Context(), AgentCommand: true}
	g, run, key, err := box.OpenSessionCheckout(a.cfg, a.rt, spec, box.SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	git("-C", run.Repo, "-c", "commit.gpgsign=false", "commit", "-qm", "unsigned", "--allow-empty")
	git("-C", run.Repo, "branch", "saved")
	git("-C", run.Repo, "tag", "unpublished")
	commits, err := a.publishStoppedSession(t.Context(), repo, g)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	a.signSession(repo, commits)
	signed := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if signed == commits.Tip || !hasSignature(repo, signed) {
		t.Fatal("expected automatic signing")
	}
	g, run, _, err = box.OpenSessionCheckout(a.cfg, a.rt, spec, key)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err := g.ContinueSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"HEAD": signed, "saved": commits.Tip, "unpublished": commits.Tip} {
		if got := forkspace.GitOut(run.Repo, "rev-parse", name); got != want {
			t.Fatalf("%s: %s, want %s", name, got, want)
		}
	}
	if _, err := a.publishStoppedSession(t.Context(), repo, g); err != nil {
		t.Fatal(err)
	}
}

func TestSessionCheckoutLaunchLinked(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-qm", "base", "--allow-empty")
	original := filepath.Join(repo, ".git/config")
	if err := os.Rename(original, filepath.Join(repo, "project.conf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../project.conf", original); err != nil {
		t.Fatal(err)
	}
	spec := box.RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive}
	if ok, err := sessionLaunch(spec, sessionRevision(repo), ""); err != nil || !ok {
		t.Fatalf("linked session: %t %v", ok, err)
	}
	if _, err := forkspace.GitOutErr(repo, "rev-parse", "HEAD"); err == nil {
		t.Fatal("operational path accepted linked config")
	}
}

func TestDiscardCheckoutRequiresConfirmation(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-qm", "start", "--allow-empty")
	a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), LocalDir: t.TempDir()}}
	spec := box.RunSpec{Ctx: t.Context(), Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive}
	g, run, saved, err := box.OpenSessionCheckout(a.cfg, runtime.Runtime{}, spec, box.SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	args := []string{"shell", "--discard-checkout", saved.Key}
	for _, invalid := range [][]string{args[:2], append(args, "--force")} {
		var usage *ui.UsageError
		if code, err := a.dispatch(invalid); code != 2 || !errors.As(err, &usage) {
			t.Fatalf("bad discard arguments: %d %v", code, err)
		}
	}
	defer ui.AnswerConfirmationsFrom(strings.NewReader("\n"))()
	if code, err := a.dispatch(args); code != 1 || err == nil {
		t.Fatalf("bare enter: %d %v", code, err)
	}
	if _, err := os.Stat(run.Repo); err != nil {
		t.Fatal(err)
	}
	if code, err := a.dispatch(append(args, "--yes")); code != 0 || err != nil {
		t.Fatalf("discard: %d %v", code, err)
	}
	if _, err := os.Stat(run.Repo); !os.IsNotExist(err) {
		t.Fatal("checkout still exists")
	}
}

func TestListCheckoutsWithoutRuntime(t *testing.T) {
	repo, _ := gitRepo(t)
	writeBrokenProjectFile(t, repo)
	t.Setenv("PATH", t.TempDir())
	a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), LocalDir: t.TempDir()}}
	if code, err := a.dispatch([]string{"shell", "--list-checkouts"}); code != 0 || err != nil {
		t.Fatalf("local recovery: %d, %v", code, err)
	}
	if code, err := a.dispatch([]string{"shell", "--discard-checkout", "../"}); code != 1 || err == nil || !strings.Contains(err.Error(), "invalid session checkout key") {
		t.Fatalf("local discard: %d, %v", code, err)
	}
}

// One git call gives a launch its starting commit and its branch, and one runtime listing serves
// the sweeps for dead boxes and for dead services.
func TestALaunchReadsItsRevisionAndContainersOnce(t *testing.T) {
	repo, git := gitRepo(t)
	git("commit", "-qm", "start", "--allow-empty")
	dir := t.TempDir()
	log := filepath.Join(dir, "runs.log")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"git": fmt.Sprintf("exec %q \"$@\"", real), "docker": "exit 0"} {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%s %%s\\n' \"$*\" >> %q\n%s\n", name, log, body)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if ok, err := projectCheckout(repo, sessionRevision(repo), ""); !ok || err != nil {
		t.Fatal(ok, err)
	}
	a := &app{cfg: &config.Config{}, rt: runtime.Runtime{Name: filepath.Join(dir, "docker")}, rtSet: true}
	a.reapRepoOrphans(repo)
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if runs := string(data); strings.Count(runs, " rev-parse ") != 1 || strings.Count(runs, "docker ps ") != 1 {
		t.Fatalf("want one revision read and one container listing:\n%s", runs)
	}
}

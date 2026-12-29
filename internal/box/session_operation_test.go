package box

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestSessionOperationResume(t *testing.T) {
	for _, op := range []string{"merge", "rebase"} {
		for _, action := range []string{"--abort", "--continue"} {
			t.Run(op+action, func(t *testing.T) {
				host, _, _, _ := sourcePair(t)
				// The shared fixture starts with a partially staged file. Git
				// needs a clean index to start either operation. Stage the owner's
				// independent edit only after the private operation has paused.
				localFixtureGit(t, host, "commit", "-qam", "baseline")
				ctx := t.Context()
				cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
				spec := RunSpec{Ctx: ctx, Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Workdir: "/work/project"}
				g, run, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
				if err != nil {
					t.Fatal(err)
				}
				if run.Workdir != spec.Workdir {
					t.Fatal("lost editor workdir")
				}
				work := run.Repo
				git := func(args ...string) string { return localFixtureGit(t, work, args...) }
				base := git("branch", "--show-current")
				commit := func(text string) {
					putHostFile(t, work, "source", text, 0644)
					git("commit", "-qm", text, "--only", "--", "source")
				}
				git("switch", "-qc", "topic")
				commit("topic")
				git("switch", "-q", base)
				commit("ours")
				cmd := exec.Command("git", "-C", work, "-c", "user.name=Test", "-c", "user.email=test@example.org", "-c", "core.hooksPath=/dev/null", op, "topic")
				cmd.Env = gitrepo.Environ()
				if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "CONFLICT") {
					t.Fatalf("expected a conflict: %s %v", out, err)
				}
				putHostFile(t, host, "outside", "owner", 0644)
				localFixtureGit(t, host, "add", "outside")
				var paused *forkspace.GitOperationError
				if err := g.PublishSession(ctx); !errors.As(err, &paused) {
					t.Fatalf("missing pending operation: %v", err)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"../", "", strings.Repeat("a", 32)} {
					if _, err := SavedSessionCheckpoint(host, key); err == nil {
						t.Fatal("accepted unrelated session")
					}
				}
				saved, err := SavedSessionCheckpoint(host, record.Key)
				if err != nil || saved != record {
					t.Fatalf("wrong checkpoint %v %v", saved, err)
				}
				again, resumed, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, saved)
				if err != nil {
					t.Fatal(err)
				}
				defer again.Close()
				if resumed.Repo != work {
					t.Fatal("replaced the stopped worktree")
				}
				if err := forkspace.CheckGitPublication(work); !errors.As(err, &paused) {
					t.Fatal("lost operation state")
				}
				if action == "--continue" {
					putHostFile(t, work, "source", "resolved", 0644)
					git("add", "source")
				}
				git("-c", "core.editor=true", op, action)
				if err := forkspace.CheckGitPublication(work); err != nil {
					t.Fatal(err)
				}
				if err := forkspace.CheckGitPublication(host); err != nil {
					t.Fatal(err)
				}
				if localFixtureGit(t, host, "rev-parse", "HEAD") != record.Base || localFixtureGit(t, host, "show", ":outside") != "owner" {
					t.Fatal("host Git changed")
				}
				assertSource(t, host, "source", "start")
				if err := again.PublishSession(ctx); err != nil {
					t.Fatal(err)
				}
				want := "ours"
				if action == "--continue" {
					want = "resolved"
				}
				assertSource(t, host, "source", want)
				if localFixtureGit(t, host, "show", ":outside") != "owner" {
					t.Fatal("overwrote host staging")
				}
			})
		}
	}
}

func TestSessionContinuation(t *testing.T) {
	for _, scenario := range []string{"stash", "decline", "pending", "saved settings", "host settings", "host operation", "another branch", "no commits"} {
		t.Run(scenario, func(t *testing.T) {
			host, _, _, _ := sourcePair(t)
			localFixtureGit(t, host, "commit", "-qam", "baseline")
			ctx := t.Context()
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: ctx}
			open := func(checkpoint SessionCheckpoint) (*GateCheckout, string, SessionCheckpoint) {
				g, run, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, checkpoint)
				if err != nil {
					t.Fatal(err)
				}
				return g, run.Repo, record
			}
			g, work, record := open(SessionCheckpoint{})
			before, err := forkspace.CaptureGitFacts(work)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "stash":
				putHostFile(t, work, "source", "saved in stash", 0644)
				localFixtureGit(t, work, "stash", "push")
				if !before.HasPrivateRefs() {
					t.Fatal("did not notice new stash")
				}
			case "decline", "pending":
				putHostFile(t, work, ".claude/settings.json", "{}", 0644)
			case "another branch", "no commits":
				putHostFile(t, work, "source", "private", 0644)
				localFixtureGit(t, work, "commit", "-qm", "private", "--only", "source")
			case "host operation":
				putHostFile(t, host, ".git/MERGE_HEAD", record.Base+"\n", 0644)
			default:
				localFixtureGit(t, work, "config", "--local", "user.name", "Saved Name")
				localFixtureGit(t, work, "config", "--local", "alias.example", "status")
				if scenario == "host settings" {
					localFixtureGit(t, host, "config", "--local", "user.name", "Owner")
				}
			}
			err = g.PublishSession(ctx)
			if closeErr := g.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			switch scenario {
			case "decline", "pending":
				if !errors.Is(err, ErrSessionApproval) {
					t.Fatal(err)
				}
				if scenario == "decline" {
					groups, err := ReviewApprovalGroups(cfg, host)
					if err != nil || len(groups) != 1 {
						t.Fatalf("missing session approval %v", err)
					}
					if _, err := groups[0].Dismiss(ctx); err != nil {
						t.Fatal(err)
					}
				}
			case "host operation":
				if err == nil || errors.Is(err, ErrPrivateOperation) || CheckoutBlockOf(err) != CheckoutBlockGitOperation {
					t.Fatalf("wrong owner for operation: %v", err)
				}
				assertSource(t, host, ".git/MERGE_HEAD", record.Base+"\n")
				return
			case "saved settings", "host settings":
				if err != nil {
					t.Fatal(err)
				}
				other, dir, _ := open(SessionCheckpoint{})
				defer other.Close()
				want := "Saved Name"
				if scenario == "host settings" {
					want = "Owner"
				}
				if got := localFixtureGit(t, dir, "config", "--local", "--get", "user.name"); got != want {
					t.Fatalf("user.name=%q want %q", got, want)
				}
				if strings.Contains(localFixtureGit(t, dir, "config", "--local", "--list"), "alias.example=") {
					t.Fatal("an executable key persisted")
				}
				return
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "another branch" {
				localFixtureGit(t, host, "checkout", "-qb", "elsewhere")
			}
			if scenario == "no commits" {
				localFixtureGit(t, host, "update-ref", "-d", "HEAD")
			}
			next, dir, _ := open(record)
			err = next.ContinueSession(ctx)
			if scenario == "another branch" {
				defer next.Close()
				if !errors.Is(err, ErrHostFilesChanged) || CheckoutBlockOf(err) != CheckoutBlockBranch {
					t.Fatalf("the project left its branch: %v", err)
				}
				return
			}
			if scenario == "no commits" {
				defer next.Close()
				if !errors.Is(err, ErrHostFilesChanged) || CheckoutBlockOf(err) != CheckoutBlockFiles {
					t.Fatalf("the project's branch lost its commits: %v", err)
				}
				return
			}
			if scenario == "pending" {
				defer next.Close()
				if !errors.Is(err, ErrPendingSession) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "stash" {
				localFixtureGit(t, dir, "stash", "pop")
				if err := next.PublishSession(ctx); err != nil {
					t.Fatal(err)
				}
				assertSource(t, host, "source", "saved in stash")
				if got := localFixtureGit(t, host, "stash", "list"); got != "" {
					t.Fatalf("host stash changed: %q", got)
				}
			} else {
				assertSource(t, dir, ".claude/settings.json", "{}")
				if err := next.PublishSession(ctx); !errors.Is(err, ErrDeclinedSession) {
					t.Fatalf("reopened unchanged decline: %v", err)
				}
				if groups, err := ReviewApprovalGroups(cfg, host); err != nil || len(groups) != 0 {
					t.Fatalf("repeated invitation: %v %v", groups, err)
				}
				if err := next.Close(); err != nil {
					t.Fatal(err)
				}
				next, dir, _ = open(record)
				if err := next.ContinueSession(ctx); err != nil {
					t.Fatal(err)
				}
				putHostFile(t, dir, ".claude/settings.json", "{\n}\n", 0644)
				if err := next.PublishSession(ctx); !errors.Is(err, ErrSessionApproval) {
					t.Fatal(err)
				}
			}
			if err := next.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSessionSparseExit(t *testing.T) {
	host, git := gitrepo.New(t)
	host = hostFilesProject(host)
	for _, name := range []string{"docs/guide", "src/code", "src/old"} {
		putHostFile(t, host, name, "original", 0644)
	}
	git("add", ".")
	git("commit", "-qm", "base")
	ctx := t.Context()
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: ctx}
	g, run, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if status := localFixtureGit(t, run.Repo, "status", "--porcelain"); status != "" {
		t.Fatal(status)
	}
	localFixtureGit(t, run.Repo, "sparse-checkout", "set", "--cone", "src")
	if got := localFixtureGit(t, run.Repo, "ls-files", "-v", "docs/guide"); got != "S docs/guide" {
		t.Fatalf("fixture did not omit docs/guide (%q): %s", got, localFixtureGit(t, run.Repo, "sparse-checkout", "list"))
	}
	localFixtureGit(t, run.Repo, "rm", "src/old")
	putHostFile(t, run.Repo, "src/code", "edited", 0644)
	putHostFile(t, host, "src/host", "live", 0644)
	first := g.draft.edits
	active := sourceWatch{edits: first, pending: map[string]bool{}}
	if err := active.scan(ctx); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "docs/guide", "original")
	assertSource(t, host, "src/code", "edited")
	assertSource(t, run.Repo, "src/host", "live")
	if err := g.PublishSession(ctx); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "docs/guide", "original")
	assertSource(t, host, "src/code", "edited")
	if got := localFixtureGit(t, host, "diff", "--cached", "--name-status"); got != "D\tsrc/old" {
		t.Fatalf("unexpected staged changes %q", got)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	next, work, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, record)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := next.ContinueSession(ctx); err != nil {
		t.Fatal(err)
	}
	e := next.draft.edits
	watch := sourceWatch{edits: e, pending: map[string]bool{}}
	if err := watch.scan(ctx); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "docs/guide", "original")
	localFixtureGit(t, work.Repo, "sparse-checkout", "disable")
	assertSource(t, work.Repo, "docs/guide", "original")
	if err := next.PublishSession(ctx); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "docs/guide", "original")
}

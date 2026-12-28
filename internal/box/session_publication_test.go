package box

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestSessionPublication(t *testing.T) {
	for _, scenario := range []string{"partial", "commits", "index recovery", "outside", "staging", "protected history", "new branch", "dirty tracked", "dirty untracked", "lfs commit", "lfs staging", "lfs missing"} {
		t.Run(scenario, func(t *testing.T) {
			host, work, stage, git := sourcePair(t)
			payload := "binary session content"
			oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
			object := ".git/lfs/objects/" + oid[:2] + "/" + oid[2:4] + "/" + oid
			switch scenario {
			case "dirty tracked":
				putHostFile(t, host, "source", "owner work", 0644)
			case "dirty untracked":
				putHostFile(t, host, "owner.txt", "owner work", 0644)
			case "lfs commit", "lfs staging", "lfs missing":
				putHostFile(t, host, ".gitattributes", "*.bin filter=lfs\n", 0644)
				git("add", ".gitattributes")
				git("commit", "--only", "-qm", "attributes", "--", ".gitattributes")
			}
			e := seedSourcePair(t, host, work, stage)
			ctx := t.Context()
			initial, err := forkspace.PrivateIndexTree(ctx, work)
			if err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) string { return localFixtureGit(t, work, args...) }
			base := run("rev-parse", "HEAD")
			switch scenario {
			case "dirty untracked":
				run("add", "owner.txt")
			case "lfs commit", "lfs staging", "lfs missing":
				putHostFile(t, work, "asset.bin", fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(payload)), 0644)
				run("add", "asset.bin")
				if scenario != "lfs missing" {
					putHostFile(t, work, object, payload, 0600)
				}
				if scenario == "lfs commit" {
					run("commit", "--only", "-qm", "payload", "--", "asset.bin")
					run("rm", "asset.bin")
					run("commit", "--only", "-qm", "delete", "--", "asset.bin")
				}
			case "commits", "index recovery":
				for _, body := range []string{"first", "second"} {
					putHostFile(t, work, "source", body, 0644)
					run("commit", "-qm", body, "--only", "--", "source")
				}
			case "protected history":
				putHostFile(t, work, ".claude/settings.json", "{}", 0644)
				run("commit", "-qm", "settings", "--only", "--", ".claude/settings.json")
				run("restore", "--source=HEAD^", "--", ".claude/settings.json")
				run("commit", "-qm", "restore", "--only", "--", ".claude/settings.json")
			case "outside":
				putHostFile(t, host, "source", "outside", 0644)
			case "staging":
				putHostFile(t, host, "source", "staged outside", 0644)
				git("add", "source")
				putHostFile(t, host, "source", "start", 0644)
			case "new branch":
				run("switch", "-qc", "session")
			}
			putHostFile(t, work, "source", "partial", 0644)
			run("add", "source")
			putHostFile(t, work, "source", "partial plus edits", 0644)
			putHostFile(t, host, "different", "staged outside", 0644)
			git("add", "different")
			putHostFile(t, host, "different", "different outside", 0644)
			p, err := e.prepareSession(ctx, initial, "")
			if strings.HasPrefix(scenario, "dirty") || scenario == "lfs missing" || scenario == "outside" || scenario == "staging" || scenario == "new branch" || scenario == "protected history" {
				if err == nil || forkspace.GitOut(host, "rev-parse", "HEAD") != base {
					t.Fatal("unexpected publication")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "index recovery" {
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == "local-index" {
						return io.ErrClosedPipe
					}
					return nil
				}
				err = p.finish(ctx, e)
				hostFilePublishStep = nil
				if !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("interruption %v", err)
				}
				p, err = e.readPublication()
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := p.finish(ctx, e); err != nil {
				t.Fatal(err)
			}
			p, err = e.readPublication()
			if err != nil || p.Phase != "installed" || p.Staging == nil {
				t.Fatalf("missing recovery evidence: %s %v", p.Phase, err)
			}
			if err := p.finish(ctx, e); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(scenario, "lfs") {
				assertSource(t, host, object, payload)
			}
			assertSource(t, host, "source", "partial plus edits")
			assertSource(t, host, "different", "different outside")
			assertSource(t, host, "src/draft", "unstaged")
			for name, want := range map[string]string{"source": "partial", "different": "staged outside", "src/draft": "staged"} {
				if got := forkspace.GitOut(host, "show", ":"+name); got != want {
					t.Fatalf("stage %s: %q", name, got)
				}
			}
			if got := forkspace.GitOut(host, "rev-parse", "HEAD"); got != run("rev-parse", "HEAD") {
				t.Fatal("missing session commits")
			}
		})
	}
}

func TestStoppedSessionCheckout(t *testing.T) {
	for _, kind := range []forkspace.ExecutionKind{forkspace.ExecutionInteractive, forkspace.ExecutionACP} {
		t.Run(string(kind), func(t *testing.T) {
			host, _, _, _ := sourcePair(t)
			ctx := t.Context()
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Ctx: ctx, Repo: host, ActivityRepo: host, ActivityKind: kind, ActivitySession: "first"}
			open := func(s RunSpec, checkpoint SessionCheckpoint) (*GateCheckout, RunSpec, SessionCheckpoint, error) {
				return OpenSessionCheckout(cfg, runtime.Runtime{}, s, checkpoint)
			}
			g, attempt, record, err := open(spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			attempt.gateCheckout = g
			if !g.accepts(attempt) || attempt.PolicyRepo != host || attempt.Repo == host || attempt.executionWorkspace() != host {
				t.Fatal("session lost its project identity")
			}
			if _, _, _, err := open(spec, record); err == nil {
				t.Fatal("session writer was lent twice")
			}
			putHostFile(t, attempt.Repo, "source", "new", 0644)
			localFixtureGit(t, attempt.Repo, "add", "source")
			putHostFile(t, attempt.Repo, "source", "uncommitted", 0644)
			putHostFile(t, attempt.Repo, "new-file", "ordinary", 0644)
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, "source", "start")
			other := spec
			other.ActivitySession = "second"
			if _, _, _, err := open(other, record); err == nil {
				t.Fatal("different session inherited the draft")
			}
			g, _, _, err = open(spec, record)
			if err != nil {
				t.Fatal(err)
			}
			if err := g.PublishSession(ctx); err != nil {
				t.Fatal(err)
			}
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			g, _, _, err = open(spec, record)
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			if err := g.PublishSession(ctx); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, "source", "uncommitted")
			assertSource(t, host, "new-file", "ordinary")
			if got := forkspace.GitOut(host, "show", ":source"); got != "new" {
				t.Fatal("lost staged hunk")
			}
		})
	}
}

type sessionQueueStub struct {
	assignedTestWorker
	roots    []string
	assigned bool
}

func (s *sessionQueueStub) WorkerQueues() ([]string, string, string, string) {
	if s.assigned {
		return s.roots, s.roots[0], "mine", ""
	}
	return nil, "", "", ""
}
func (s *sessionQueueStub) SessionQueues() ([]string, error) { return s.roots, nil }
func (s *sessionQueueStub) StartSessionOutputs(func(string, string) (string, func(string) error, error), func(map[string]string, []string) error) (func() error, error) {
	return nil, errors.New("unexpected task start")
}

func TestSessionQueueBinding(t *testing.T) {
	fixture, _, worker := localCheckoutFixture(t)
	host := fixture.Repo
	tools := &sessionQueueStub{roots: worker.roots}
	spec := RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, TaskTools: tools}
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	g, run, checkpoint, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if !g.accepts(run) {
		t.Fatal("valid task authority refused")
	}
	tools.assigned = true
	if g.accepts(run) {
		t.Fatal("accepted assigned task tools")
	}
	tools.assigned = false
	tools.roots = tools.roots[:1]
	if g.accepts(run) {
		t.Fatal("accepted different queue scope")
	}
	run.TaskTools = nil
	if g.accepts(run) {
		t.Fatal("removed task server")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	spec.TaskTools = nil
	spec.AgentCommand = true
	if bad, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, checkpoint); err == nil {
		bad.Close()
		t.Fatal("resumed agent without its queue authority")
	}
	spec.AgentCommand = false
	shell, raw, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	if !shell.accepts(raw) || raw.TaskTools != nil || len(shell.draft.edits.views) != len(worker.roots) {
		t.Fatal("shell recovery lost the original exclusions")
	}
	raw.AgentCommand = true
	if shell.accepts(raw) {
		t.Fatal("recovery became an agent")
	}
}

// Cargo hard-links each binary it builds. No sync carries such a file, so the session stays private,
// and the refusal says how to keep build output out of the checkout.
func TestSessionHardLinkedBuildOutput(t *testing.T) {
	host, _, _, _ := sourcePair(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
	g, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, g.Dir(), "out/app", "binary", 0755)
	if err := os.Link(g.Dir()+"/out/app", g.Dir()+"/out/app-1a2b"); err != nil {
		t.Fatal(err)
	}
	err = g.PublishSession(t.Context())
	if closeErr := g.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err == nil || !strings.Contains(err.Error(), "hard link") || !strings.Contains(err.Error(), "box.private") {
		t.Fatalf("PublishSession = %v, want a refusal that names box.private", err)
	}
	assertSource(t, host, "out/app", "")
}

func TestSessionLargeWorkingFile(t *testing.T) {
	for _, scenario := range []string{"save", "stage", "commit", "conflict", "delete", "oversized"} {
		t.Run(scenario, func(t *testing.T) {
			host, _, _, git := sourcePair(t)
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
			const name = "asset.bin"
			body := strings.Repeat("a\x00", 4<<20)
			putHostFile(t, host, name, body, 0644)
			git("add", name)
			git("commit", "-qm", "large file", "--only", "--", name)
			g, _, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			changed := "b" + body[1:]
			putHostFile(t, g.Dir(), name, changed, 0644)
			switch scenario {
			case "stage", "commit":
				localFixtureGit(t, g.Dir(), "add", name)
				if scenario == "commit" {
					localFixtureGit(t, g.Dir(), "commit", "-qm", "session edit", "--only", "--", name)
				}
			case "oversized":
				if err := os.Truncate(g.Dir()+"/"+name, sourceFileBudget+1); err != nil {
					t.Fatal(err)
				}
			case "conflict":
				putHostFile(t, host, name, "other save", 0644)
			case "delete":
				if err := os.Remove(g.Dir() + "/" + name); err != nil {
					t.Fatal(err)
				}
			}
			err = g.PublishSession(t.Context())
			if closeErr := g.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if scenario == "oversized" {
				if err == nil {
					t.Fatal("accepted an oversized sparse change")
				}
				data, err := os.ReadFile(host + "/" + name)
				if err != nil || string(data) != body {
					t.Fatalf("lost original: %d bytes, %v", len(data), err)
				}
				return
			}
			if scenario == "conflict" {
				if err == nil {
					t.Fatal("overwrote a concurrent save")
				}
				assertSource(t, host, name, "other save")
				recovered, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, record)
				if err != nil {
					t.Fatal(err)
				}
				defer recovered.Close()
				host = recovered.Dir()
			} else if err != nil {
				t.Fatal(err)
			}
			if scenario == "delete" {
				assertSource(t, host, name, "")
				return
			}
			data, err := os.ReadFile(host + "/" + name)
			if err != nil || string(data) != changed {
				t.Fatalf("working file: %d bytes, %v", len(data), err)
			}
			if scenario == "stage" || scenario == "commit" {
				rev := ":" + name
				if scenario == "commit" {
					rev = "HEAD:" + name
				}
				if localFixtureGit(t, host, "rev-parse", rev) != localFixtureGit(t, host, "hash-object", name) {
					t.Fatal("Git did not receive the edited version")
				}
			}
		})
	}
}

func TestSessionRetainsUnverifiedFile(t *testing.T) {
	host, _, _, _ := sourcePair(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
	body := strings.Repeat("a", maxHostFileBytes+1)
	putHostFile(t, host, "src/check.sh", body, 0644)
	g, _, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	if !g.draft.edits.sameLargeSource("src/check.sh") {
		t.Fatal("unchanged large file not recognized")
	}
	putHostFile(t, g.Dir(), "src/check.sh", body+"b", 0644)
	if err := g.PublishSession(t.Context()); err == nil {
		t.Fatal("accepted an oversized startup helper")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g, _, _, err = OpenSessionCheckout(cfg, runtime.Runtime{}, spec, record)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	assertSource(t, g.Dir(), "src/check.sh", body+"b")
	assertSource(t, host, "src/check.sh", body)
}

func TestSessionApproval(t *testing.T) {
	for _, scenario := range []string{"accept", "decline", "interrupted", "cross device", "stale", "altered", "different index", "lock", "helper", "working only", "new helper", "oversized helper", "helper versions", "decline after policy", "display", "resumed helper", "installed", "resume with writer"} {
		t.Run(scenario, func(t *testing.T) {
			host, _, _, _ := sourcePair(t)
			if scenario == "cross device" {
				first, ok := rootDevice(host)
				if second, exists := rootDevice("/dev/shm"); !ok || !exists || first == second {
					t.Skip("needs a second filesystem")
				}
				dir, err := os.MkdirTemp("/dev/shm", "coop-approval-")
				if err != nil {
					t.Fatal(err)
				}
				defer os.RemoveAll(dir)
				t.Setenv(forkspace.PrivateStateRootEnv, dir)
			}
			ctx := t.Context()
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Ctx: ctx, Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
			g, run, checkpoint, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			work := run.Repo
			old := localFixtureGit(t, host, "rev-parse", "HEAD")
			const setting = ".claude/settings.json"
			updated := `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"bash src/check.sh"}]}]},"env":{"COOP_TEST":"on"}}`
			if scenario == "new helper" || scenario == "oversized helper" || scenario == "helper versions" {
				updated = strings.Replace(updated, "src/check.sh", "source", 1)
			}
			putHostFile(t, work, setting, updated, 0644)
			putHostFile(t, work, "source", "also changed", 0644)
			if scenario == "oversized helper" {
				putHostFile(t, work, "source", strings.Repeat("a", maxHostFileBytes+1), 0644)
			}
			if scenario != "working only" {
				localFixtureGit(t, work, "commit", "-qm", "update", "--only", "--", "source", setting)
			}
			if scenario == "helper versions" {
				putHostFile(t, work, "source", "private", 0644)
				localFixtureGit(t, work, "add", "source")
				putHostFile(t, work, "source", "also changed", 0644)
			}
			if scenario == "different index" {
				putHostFile(t, work, setting, "{}", 0644)
				localFixtureGit(t, work, "add", setting)
			}
			tip := localFixtureGit(t, work, "rev-parse", "HEAD")
			proposalErr := g.PublishSession(ctx)
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			if scenario == "different index" || scenario == "helper versions" || scenario == "oversized helper" {
				if proposalErr == nil || errors.Is(proposalErr, ErrSessionApproval) {
					t.Fatalf("reviewed ambiguous versions: %v", proposalErr)
				}
				return
			}
			if !errors.Is(proposalErr, ErrSessionApproval) {
				t.Fatalf("proposal: %v", proposalErr)
			}
			review := func() HostFilesReview {
				groups, err := ReviewApprovalGroups(cfg, host)
				if err != nil || len(groups) != 1 || !groups[0].SessionUpdate() {
					t.Fatalf("review: %d %v", len(groups), err)
				}
				return groups[0]
			}
			r := review()
			if len(r.Changes) != 2 || r.Digest() != review().Digest() || localFixtureGit(t, host, "rev-parse", "HEAD") != old {
				t.Fatal("unstable preview or early publication")
			}
			assertSource(t, host, "source", "start")
			switch scenario {
			case "new helper":
				var shown bool
				for _, c := range r.Changes {
					if c.Path == "source" {
						for _, row := range c.Diff {
							shown = shown || strings.Contains(row.Text, "also changed")
						}
					}
				}
				if !shown {
					t.Fatal("missing command diff")
				}
			case "display":
				r.Changes[0].Diff = nil
				if _, err := r.Publish(ctx); err == nil {
					t.Fatal("accepted different review")
				}
				return
			case "decline", "decline after policy":
				if scenario == "decline after policy" {
					putHostFile(t, host, ".gitignore", "*.js", 0644)
				}
				if _, err := r.Dismiss(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Publish(ctx); err == nil {
					t.Fatal("replayed decline")
				}
				assertSource(t, work, setting, updated)
				assertSource(t, host, "source", "start")
				return
			case "lock":
				release, _, err := cfg.TryLock("ref", host)
				if err != nil {
					t.Fatal(err)
				}
				_, err = r.Publish(ctx)
				release()
				if err == nil {
					t.Fatal("crossed ref lock")
				}
			case "interrupted", "resumed helper", "resume with writer", "cross device":
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == "local-index" {
						return io.ErrClosedPipe
					}
					return nil
				}
				_, err = r.Publish(ctx)
				hostFilePublishStep = nil
				if !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("expected interruption: %v", err)
				}
				r = review()
				if scenario == "resume with writer" {
					again, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, checkpoint)
					if err != nil {
						t.Fatal(err)
					}
					defer again.Close()
					writer, err := registerMountWriter(ctx, host)
					if err != nil {
						t.Fatal(err)
					}
					blocked := again.PublishSession(ctx)
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
					if blocked == nil {
						t.Fatal("continued while another writer was active")
					}
					if err := again.PublishSession(ctx); err != nil {
						t.Fatal(err)
					}
					if groups, err := ReviewApprovalGroups(cfg, host); err != nil || len(groups) != 0 {
						t.Fatalf("stale invitation: %v %d", err, len(groups))
					}
					return
				}
				if scenario == "resumed helper" {
					putHostFile(t, host, "src/check.sh", "later", 0644)
					if _, err = r.Publish(ctx); err == nil {
						t.Fatal("accepted changed helper after interruption")
					}
					return
				}
			case "stale", "altered", "helper":
				switch scenario {
				case "stale":
					putHostFile(t, host, "source", "owner", 0644)
				case "altered":
					putHostFile(t, work, setting, "{}", 0644)
				case "helper":
					putHostFile(t, host, "src/check.sh", "changed helper", 0644)
				}
				if _, err := r.Publish(ctx); err == nil {
					t.Fatal("accepted stale proposal")
				}
				if localFixtureGit(t, host, "rev-parse", "HEAD") != old {
					t.Fatal("moved host branch")
				}
				return
			}
			if _, err := r.Publish(ctx); err != nil {
				t.Fatal(err)
			}
			if localFixtureGit(t, host, "rev-parse", "HEAD") != tip {
				t.Fatal("wrong branch tip")
			}
			assertSource(t, host, "source", "also changed")
			assertSource(t, host, setting, updated)
			if scenario == "installed" {
				again, _, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, checkpoint)
				if err != nil {
					t.Fatal(err)
				}
				defer again.Close()
				if err := again.PublishSession(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.Publish(ctx); err == nil {
				t.Fatal("reused approval")
			}
		})
	}
}

func TestSessionDetached(t *testing.T) {
	for _, reattach := range []bool{false, true} {
		t.Run(fmt.Sprintf("reattach=%t", reattach), func(t *testing.T) {
			host, _, _, git := sourcePair(t)
			git("checkout", "--detach", "-q")
			ctx := t.Context()
			original := localFixtureGit(t, host, "rev-parse", "HEAD")
			spec := RunSpec{Ctx: ctx, Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
			g, run, _, err := OpenSessionCheckout(&config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			work := run.Repo
			if got := localFixtureGit(t, work, "rev-parse", "--symbolic-full-name", "HEAD"); got != "HEAD" {
				t.Fatal(got)
			}
			putHostFile(t, work, "source", "commit", 0644)
			localFixtureGit(t, work, "commit", "-qm", "detached", "--only", "source")
			tip := localFixtureGit(t, work, "rev-parse", "HEAD")
			putHostFile(t, work, "source", "staged", 0644)
			localFixtureGit(t, work, "add", "source")
			putHostFile(t, work, "source", "working", 0644)
			if reattach {
				git("checkout", "-q", "main")
			}
			err = g.PublishSession(ctx)
			if original != localFixtureGit(t, host, "rev-parse", "refs/heads/main") {
				t.Fatal("moved a branch")
			}
			if reattach {
				if err == nil {
					t.Fatal("published after same-tip reattach")
				}
				assertSource(t, host, "source", "start")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if localFixtureGit(t, host, "rev-parse", "HEAD") != tip || localFixtureGit(t, host, "show", ":source") != "staged" {
				t.Fatal("lost detached commit or index")
			}
			assertSource(t, host, "source", "working")
			if err := g.ContinueSession(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSessionNewBranch(t *testing.T) {
	for _, scenario := range []string{"empty", "stage", "first commit", "host commit", "host rename", "resume"} {
		t.Run(scenario, func(t *testing.T) {
			pinHome(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			dir, git := gitrepo.New(t)
			host := hostFilesProject(dir)
			ctx := t.Context()
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Ctx: ctx, Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
			g, run, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			work := run.Repo
			if _, _, err := forkspace.UnbornBranch(ctx, work); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(work + "/.git/logs/HEAD"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("synthetic history")
			}
			if scenario != "empty" {
				putHostFile(t, work, "source", "first", 0644)
				localFixtureGit(t, work, "add", "source")
			}
			if scenario != "empty" && scenario != "stage" {
				localFixtureGit(t, work, "commit", "-qm", "first")
			}
			switch scenario {
			case "host commit":
				git("commit", "--allow-empty", "-qm", "owner")
			case "host rename":
				git("symbolic-ref", "HEAD", "refs/heads/other")
			case "resume":
				defer func(prev func(string, *os.File, string) error) { hostFilePublishStep = prev }(hostFilePublishStep)
				hostFilePublishStep = func(step string, _ *os.File, _ string) error {
					if step == "local-index" {
						return io.ErrClosedPipe
					}
					return nil
				}
				if err := g.PublishSession(ctx); !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("interruption: %v", err)
				}
				hostFilePublishStep = nil
			}
			err = g.PublishSession(ctx)
			switch scenario {
			case "host commit", "host rename":
				if err == nil {
					t.Fatal("overwrote owner branch")
				}
				if scenario == "host commit" && localFixtureGit(t, host, "log", "-1", "--format=%s") != "owner" {
					t.Fatal("changed host commit")
				}
				if scenario == "host rename" && localFixtureGit(t, host, "symbolic-ref", "HEAD") != "refs/heads/other" {
					t.Fatal("changed host branch")
				}
				return
			case "empty", "stage":
				if _, _, check := forkspace.UnbornBranch(ctx, host); check != nil {
					t.Fatal("created history")
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "empty" && localFixtureGit(t, host, "show", ":source") != "first" {
				t.Fatal("lost staging")
			}
			if scenario == "first commit" || scenario == "resume" {
				if localFixtureGit(t, host, "rev-list", "--count", "HEAD") != "1" {
					t.Fatal("unexpected ancestry")
				}
			}
			if err := g.ContinueSession(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSessionNested(t *testing.T) {
	for _, scenario := range []string{"only helper", "owner edit", "after preview", "new settings", "decline"} {
		t.Run(scenario, func(t *testing.T) {
			host, git := gitrepo.New(t)
			host = hostFilesProject(host)
			const setting = "app/.codex/config.toml"
			const helper = "app/.codex/skills/start/program"
			const data = "[mcp_servers.local]\ncommand = \"./.codex/skills/start/program\"\n"
			if scenario != "new settings" {
				putHostFile(t, host, setting, data, 0644)
			}
			putHostFile(t, host, helper, "trusted", 0755)
			git("add", ".")
			git("commit", "-qm", "app")
			ctx := t.Context()
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Ctx: ctx, Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
			g, run, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			putHostFile(t, run.Repo, helper, "changed", 0755)
			if scenario == "new settings" {
				putHostFile(t, run.Repo, setting, data, 0644)
			}
			if _, err := g.draft.edits.reconcile(ctx, []string{setting, helper}); err != nil {
				t.Fatal(err)
			}
			if scenario != "new settings" {
				assertSource(t, host, helper, "trusted")
			} else {
				assertSource(t, host, setting, "")
			}
			if err := g.PublishSession(ctx); !errors.Is(err, ErrSessionApproval) {
				t.Fatalf("expected startup review: %v", err)
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			groups, err := ReviewApprovalGroups(cfg, host)
			if err != nil || len(groups) != 1 || len(groups[0].Changes) == 0 {
				t.Fatalf("review: %d, %v", len(groups), err)
			}
			r := groups[0]
			shown := false
			for _, change := range r.Changes {
				for _, row := range change.Diff {
					shown = shown || strings.Contains(row.Text, "changed")
				}
			}
			if !shown {
				t.Fatal("missing program contents")
			}
			switch scenario {
			case "owner edit":
				putHostFile(t, host, setting, "# owner\n", 0644)
				if _, err := r.Publish(ctx); err == nil {
					t.Fatal("stale settings acquired a changed helper")
				}
				assertSource(t, host, helper, "trusted")
			case "after preview":
				putHostFile(t, run.Repo, helper, "different", 0755)
				if _, err := r.Publish(ctx); err == nil {
					t.Fatal("approved a different helper")
				}
				assertSource(t, host, helper, "trusted")
			case "decline":
				if _, err := r.Dismiss(ctx); err != nil {
					t.Fatal(err)
				}
				assertSource(t, host, helper, "trusted")
			default:
				if _, err := r.Publish(ctx); err != nil {
					t.Fatal(err)
				}
				assertSource(t, host, helper, "changed")
				assertSource(t, host, setting, data)
			}
		})
	}
}

func TestSessionKeepsChangedLinksInTheDraft(t *testing.T) {
	for _, state := range []string{"staged", "committed"} {
		t.Run(state, func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			ctx := t.Context()
			host := spec.Repo
			before := localFixtureGit(t, host, "rev-parse", "HEAD")
			staged, err := forkspace.ObserveStaged(ctx, host, true)
			if err != nil {
				t.Fatal(err)
			}
			g, _, record, err := OpenSessionCheckout(cfg, rt, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			work := g.Dir()
			other := t.TempDir()
			putHostFile(t, other, "file", "untouched", 0644)
			target := filepath.Join(other, "file")
			if err := os.Remove(filepath.Join(work, "source")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(work, "source")); err != nil {
				t.Fatal(err)
			}
			localFixtureGit(t, work, "add", "source")
			if state == "committed" {
				localFixtureGit(t, work, "commit", "--only", "-qm", "link", "--", "source")
			}
			tip := localFixtureGit(t, work, "rev-parse", "HEAD")
			index, err := forkspace.ObserveStaged(ctx, work, true)
			if err != nil {
				t.Fatal(err)
			}
			refusal := g.PublishSession(ctx)
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			if refusal == nil || !strings.Contains(refusal.Error(), "type change") {
				t.Fatalf("published a link or failed for another reason: %v", refusal)
			}
			again, _, _, err := OpenSessionCheckout(cfg, rt, spec, record)
			if err != nil {
				t.Fatal(err)
			}
			defer again.Close()
			if link, err := os.Readlink(filepath.Join(again.Dir(), "source")); err != nil || link != target {
				t.Fatalf("lost private change: %q %v", link, err)
			}
			reopened, err := forkspace.ObserveStaged(ctx, again.Dir(), true)
			if err != nil || tip != localFixtureGit(t, again.Dir(), "rev-parse", "HEAD") || index != reopened {
				t.Fatalf("lost private Git state: %v", err)
			}
			after, err := forkspace.ObserveStaged(ctx, host, true)
			if err != nil || before != localFixtureGit(t, host, "rev-parse", "HEAD") || staged != after {
				t.Fatalf("changed host Git state: %v", err)
			}
			assertSource(t, host, "source", "start")
			assertSource(t, other, "file", "untouched")
		})
	}
}

package box

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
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
			p, err := e.prepareSession(ctx, initial)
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
	g, run, _, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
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
}

func TestSessionRetainsUnverifiedFile(t *testing.T) {
	host, _, _, _ := sourcePair(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
	spec := RunSpec{Ctx: t.Context(), Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive}
	body := strings.Repeat("a", maxHostFileBytes+1)
	putHostFile(t, host, "large", body, 0644)
	g, _, record, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
	if err != nil {
		t.Fatal(err)
	}
	if !g.draft.edits.sameLargeSource("large") {
		t.Fatal("unchanged large file not recognized")
	}
	putHostFile(t, g.Dir(), "large", body+"b", 0644)
	if err := g.PublishSession(t.Context()); err == nil {
		t.Fatal("silently skipped a large edit")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g, _, _, err = OpenSessionCheckout(cfg, runtime.Runtime{}, spec, record)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	assertSource(t, g.Dir(), "large", body+"b")
	assertSource(t, host, "large", body)
}

package box

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func localFixtureGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=Worker", "-c", "user.email=worker@example.org", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Env = gitrepo.Environ()
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s %v", args, data, err)
	}
	return strings.TrimSpace(string(data))
}

func TestLocalWorkerPublication(t *testing.T) {
	for _, scenario := range []string{"commit", "staged", "owner", "helper", "approve", "decline", "stale", "hook", "settings", "changed", "resume", "settings-resume", "parent", "input", "switch", "local-file", "busy", "local-index", "local-installed", "local-branch", "moved", "already-live", "private-mode", "new-stage"} {
		t.Run(scenario, func(t *testing.T) {
			spec, head, server := localCheckoutFixture(t)
			host := spec.Repo
			if scenario == "private-mode" {
				if err := os.Chmod(filepath.Join(host, "source"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &config.Config{ConfigDir: t.TempDir()}
			open := func() *GateCheckout {
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, head, server.root)
				if err != nil {
					t.Fatal(err)
				}
				return g
			}
			g := open()
			defer func() {
				if g != nil {
					if err := g.Close(); err != nil {
						t.Error(err)
					}
				}
			}()
			ctx := t.Context()
			name := "source"
			switch scenario {
			case "staged":
				name = "src/draft"
			case "helper", "approve", "decline", "stale", "changed", "resume", "parent", "input":
				name = "src/check.sh"
			case "hook":
				name = "hooks/pre-commit"
			case "settings", "settings-resume":
				name = ".claude/settings.json"
			}
			candidate := "candidate\n"
			if scenario == "settings" || scenario == "settings-resume" {
				candidate = `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"bash src/gone"}]}]}}`
			}
			putHostFile(t, g.dir, name, candidate, 0644)
			if scenario == "already-live" {
				if _, err := g.draft.edits.reconcile(ctx, []string{name}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "local-file" {
				putHostFile(t, g.dir, "z-extra", "extra", 0644)
				localFixtureGit(t, g.dir, "add", "z-extra")
			}
			localFixtureGit(t, g.dir, "add", "--", name)
			paths := []string{name}
			if scenario == "local-file" {
				paths = append(paths, "z-extra")
			}
			localFixtureGit(t, g.dir, append([]string{"commit", "--only", "-qm", "change\n\nCoop-Task: mine", "--"}, paths...)...)
			tip := localFixtureGit(t, g.dir, "rev-parse", "HEAD")
			switch scenario {
			case "owner":
				putHostFile(t, host, name, "editor", 0644)
			case "moved":
				localFixtureGit(t, host, "switch", "-qc", "another")
			}
			stop := errors.New("interrupted")
			hostFilePublishStep = func(step string, _ *os.File, _ string) error {
				if step == "local-branch" && scenario == "new-stage" {
					localFixtureGit(t, host, "add", "source")
				}
				if step == "local-branch" && scenario == "switch" {
					localFixtureGit(t, host, "switch", "-qc", "after-preview")
				}
				if step == scenario || step == "local-installed" && scenario == "busy" {
					return stop
				}
				return nil
			}
			defer func() { hostFilePublishStep = nil }()
			err := g.PublishLocalWorker(ctx, tip)
			hostFilePublishStep = nil
			switch scenario {
			case "approve", "decline", "stale", "changed", "hook", "settings", "resume", "settings-resume", "parent", "input":
				if !errors.Is(err, ErrLocalApproval) {
					t.Fatalf("expected approval: %v", err)
				}
				if err := g.ParkWorker(); err != nil {
					t.Fatal(err)
				}
				g = nil
				groups, errReview := ReviewApprovalGroups(cfg, host)
				if errReview != nil || len(groups) != 1 || !groups[0].LocalWorker() || groups[0].WorkerTask() != "mine" {
					t.Fatalf("review %d %v", len(groups), errReview)
				}
				paths, errPaths := PendingApprovalFilePaths(cfg, host)
				if errPaths != nil || len(paths) != 1 || paths[0] != name {
					t.Fatalf("%q %v", paths, errPaths)
				}
				review := groups[0]
				if scenario == "stale" {
					putHostFile(t, host, ".claude/settings.json", "{}", 0644)
					if _, err := review.Publish(ctx); err == nil {
						t.Fatal("stale approval")
					}
					return
				}
				if scenario == "decline" {
					_, err = review.Dismiss(ctx)
				} else {
					_, err = review.Publish(ctx)
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := review.Publish(ctx); err == nil {
					t.Fatal("answered twice")
				}
				if localFixtureGit(t, host, "rev-parse", "HEAD") != head {
					t.Fatal("approval wrote the commit")
				}
				if groups, err := ReviewApprovalGroups(cfg, host); err != nil || len(groups) > 0 {
					t.Fatalf("answered: %v %d", err, len(groups))
				}
				g = open()
				if scenario == "changed" {
					putHostFile(t, host, ".claude/settings.json", "{}", 0644)
				}
				if scenario == "resume" || scenario == "settings-resume" || scenario == "parent" || scenario == "input" {
					hostFilePublishStep = func(step string, _ *os.File, _ string) error {
						if step == "local-file" {
							return stop
						}
						return nil
					}
				}
				err = g.PublishLocalWorker(ctx, tip)
				if scenario == "resume" || scenario == "settings-resume" || scenario == "parent" || scenario == "input" {
					hostFilePublishStep = nil
					if !errors.Is(err, stop) {
						t.Fatal(err)
					}
					if err = g.ParkWorker(); err != nil {
						t.Fatal(err)
					}
					g = open()
					if scenario == "parent" {
						if err := os.Rename(filepath.Join(host, "src"), filepath.Join(host, "old-src")); err != nil {
							t.Fatal(err)
						}
						putHostFile(t, host, name, candidate, 0644)
					}
					if scenario == "input" {
						putHostFile(t, host, ".claude/settings.json", "{}", 0644)
					}
					err = g.PublishLocalWorker(ctx, tip)
					if scenario == "parent" || scenario == "input" {
						if err == nil || localFixtureGit(t, host, "rev-parse", "HEAD") != head {
							t.Fatalf("accepted changed input: %v", err)
						}
						return
					}
				}
				if scenario == "changed" || scenario == "decline" {
					if err == nil || scenario == "decline" && !errors.Is(err, ErrLocalDeclined) {
						t.Fatalf("wrong answer %v", err)
					}
					assertSource(t, host, name, "old helper")
					if scenario == "decline" {
						putHostFile(t, g.dir, name, "revised", 0644)
						localFixtureGit(t, g.dir, "commit", "--amend", "-qm", "revised", "--", name)
						fresh := localFixtureGit(t, g.dir, "rev-parse", "HEAD")
						if err = g.PublishLocalWorker(ctx, fresh); !errors.Is(err, ErrLocalApproval) {
							t.Fatalf("revised: %v", err)
						}
						groups, err := ReviewApprovalGroups(cfg, host)
						if err != nil || len(groups) != 1 || groups[0].Digest() == review.Digest() {
							t.Fatalf("reused decision: %v", err)
						}
					}
					return
				}
			}
			switch scenario {
			case "busy":
				if !errors.Is(err, stop) {
					t.Fatal(err)
				}
				putHostFile(t, host, ".git/MERGE_HEAD", head+"\n", 0644)
				if err := g.PublishLocalWorker(ctx, tip); err == nil {
					t.Fatal("accepted another operation")
				}
				return
			case "local-file":
				if !errors.Is(err, stop) {
					t.Fatal(err)
				}
				putHostFile(t, host, "source", "start", 0644)
				if err := g.PublishLocalWorker(ctx, tip); err == nil {
					t.Fatal("overwrote editor restore")
				}
				assertSource(t, host, "source", "start")
				assertSource(t, host, "z-extra", "")
				return
			case "owner", "staged", "helper", "moved", "switch", "new-stage":
				if scenario == "switch" && localFixtureGit(t, host, "rev-parse", "main") != head {
					t.Fatal("moved a branch the user left")
				}
				if err == nil || localFixtureGit(t, host, "rev-parse", "HEAD") != head {
					t.Fatal("unexpected publication")
				}
				if scenario == "owner" {
					assertSource(t, host, name, "editor")
				}
				if scenario == "helper" {
					assertSource(t, host, name, "old helper")
				}
			default:
				if strings.HasPrefix(scenario, "local-") {
					if !errors.Is(err, stop) {
						t.Fatal(err)
					}
					if err := g.ParkWorker(); err != nil {
						t.Fatal(err)
					}
					g = open()
					err = g.PublishLocalWorker(ctx, tip)
				}
				if scenario == "local-branch" {
					if err == nil || localFixtureGit(t, host, "rev-parse", "HEAD") != head {
						t.Fatal("ambiguous move replayed")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := localFixtureGit(t, host, "rev-parse", "HEAD"); got != tip {
					t.Fatalf("tip %q want %q", got, tip)
				}
				assertSource(t, host, name, candidate)
				if err := g.PublishLocalWorker(ctx, tip); err != nil {
					t.Fatal(err)
				}
				if scenario == "private-mode" {
					if info, err := os.Stat(filepath.Join(host, "source")); err != nil || info.Mode().Perm() != 0600 {
						t.Fatal("permissions changed")
					}
				}
				if got := localFixtureGit(t, host, "diff", "--cached", "--name-only"); got != "src/draft" {
					t.Fatalf("staging %q", got)
				}
			}
			if got := localFixtureGit(t, host, "show", ":src/draft"); got != "staged" {
				t.Fatalf("lost stage %q", got)
			}
			assertSource(t, host, "src/draft", "unstaged")
			if _, err := os.Lstat(filepath.Join(host, ".git/index.lock")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("left index locked")
			}
			if err := forkspace.CheckGitPublication(host); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestParkedLocalWorker(t *testing.T) {
	for _, kind := range []string{"resume", "overlap", "staged", "interrupted", "rollback", "paused", "committed", "committed overlap", "committed then changed", "committed another branch", "committed other history", "unfinished merge", "host merge"} {
		t.Run(kind, func(t *testing.T) {
			spec, head, server := localCheckoutFixture(t)
			host := spec.Repo
			cfg := &config.Config{ConfigDir: t.TempDir()}
			open := func(base string) (*GateCheckout, error) {
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, base, server.root)
				return g, err
			}
			g, err := open(head)
			if err != nil {
				t.Fatal(err)
			}
			work := g.Dir()
			putHostFile(t, work, "unsaved", "private", 0644)
			if kind == "paused" {
				localFixtureGit(t, work, "add", "unsaved")
			}
			if kind == "overlap" || kind == "staged" {
				putHostFile(t, work, "dependency", "unfinished", 0644)
			}
			if kind == "staged" {
				localFixtureGit(t, work, "add", "dependency")
				if err := os.Remove(filepath.Join(work, "dependency")); err != nil {
					t.Fatal(err)
				}
			}
			putHostFile(t, host, "dependency", "ready", 0644)
			localFixtureGit(t, host, "add", "dependency")
			localFixtureGit(t, host, "commit", "-qm", "dependency", "--only", "dependency")
			tip := localFixtureGit(t, host, "rev-parse", "HEAD")
			if kind == "interrupted" || kind == "rollback" {
				localFixtureGit(t, work, "fetch", "--no-write-fetch-head", host, tip)
				e := g.draft.edits
				p, err := e.incomingPaths(t.Context(), tip)
				if err != nil {
					t.Fatal(err)
				}
				e.Incoming = &p
				if err := e.save(); err != nil {
					t.Fatal(err)
				}
				putHostFile(t, work, "dependency", "ready", 0644)
				if kind == "rollback" {
					localFixtureGit(t, host, "update-ref", "HEAD", head, tip)
					tip = head
				} else {
					localFixtureGit(t, work, "update-ref", "HEAD", tip, head)
				}
			}
			own := ""
			if strings.HasPrefix(kind, "committed") {
				name := "unsaved"
				if kind == "committed overlap" {
					name = "dependency"
					putHostFile(t, work, name, "unfinished", 0644)
				}
				if kind == "committed another branch" {
					localFixtureGit(t, work, "checkout", "-qb", "side")
				}
				localFixtureGit(t, work, "add", name)
				localFixtureGit(t, work, "commit", "-qm", "private", "--only", name)
				if kind == "committed other history" {
					localFixtureGit(t, work, "update-ref", "HEAD", localFixtureGit(t, work, "commit-tree", "HEAD^{tree}", "-m", "orphan"))
				}
				own = localFixtureGit(t, work, "rev-parse", "HEAD")
				if kind == "committed then changed" {
					putHostFile(t, work, name, "later", 0644)
				}
			}
			if kind == "unfinished merge" {
				putHostFile(t, work, ".git/MERGE_HEAD", head+"\n", 0644)
			}
			if kind == "host merge" {
				putHostFile(t, host, ".git/MERGE_HEAD", head+"\n", 0644)
			}
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			g, err = open(tip)
			parked := new(ParkedWork)
			switch kind {
			case "committed", "committed then changed": // its changes follow, and the caller learns that nobody checked them there
				if err != nil {
					t.Fatal(err)
				}
				if got, moved := g.ReplayedCommit(); got != own || !moved || localFixtureGit(t, work, "diff", "--cached", "--name-only", "--", "unsaved") != "unsaved" {
					t.Fatalf("undone commit = (%s, %v), want %s staged by this open", got, moved, own)
				}
				if err := g.ParkWorker(); err != nil { // a stopped run must not lose the marker
					t.Fatal(err)
				}
				if g, err = open(tip); err != nil {
					t.Fatal(err)
				}
				if got, moved := g.ReplayedCommit(); got != own || moved {
					t.Fatalf("after a reopen the undone commit = (%s, %v), want %s from an earlier open", got, moved, own)
				}
			case "overlap", "committed overlap": // both sides added the file: its agent gets both texts
				if err != nil {
					t.Fatal(err)
				}
				body, err := os.ReadFile(filepath.Join(work, "dependency"))
				if err != nil || string(body) != mergeMarker+"\nready\n=======\nunfinished\n>>>>>>> this task\n" || !slices.Equal(marked(g), []string{"dependency"}) {
					t.Fatalf("the conflict is not shown: %q %v", body, err)
				}
				for text, open := range map[string]bool{
					"ready\n=======\nunfinished\n>>>>>>> this task\n": true, // only the first marker deleted
					">>>>>>> this task\n":                             true,
					"ready >>>>>>> this task\n":                       false,
				} {
					putHostFile(t, work, "dependency", text, 0644)
					if left := marked(g); (len(left) == 1) != open {
						t.Errorf("%q leaves %v, want it unresolved: %v", text, left, open)
					}
				}
				path := filepath.Join(work, "dependency")
				if err := errors.Join(os.Remove(path), os.Symlink("source", path)); err != nil {
					t.Fatal(err)
				}
				if left, special := g.MarkedFiles()(); len(left) != 0 || !slices.Equal(special, []string{"dependency"}) {
					t.Errorf("a link in place of the file = marked %v, special %v", left, special)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if left, special := g.MarkedFiles()(); len(left)+len(special) != 0 {
					t.Errorf("a deleted file = marked %v, special %v", left, special)
				}
				putHostFile(t, work, "dependency", "ready", 0644)
				if left := marked(g); len(left) != 0 {
					t.Fatalf("resolved files still count as unresolved: %v", left)
				}
			case "committed another branch", "committed other history": // moving it would lose work
				if !errors.As(err, &parked) || parked.Dir != work || parked.Base != head || parked.Uncommit() == "" ||
					errors.Is(err, ErrOwnCommits) != (kind == "committed other history") {
					t.Fatalf("%s = %v (%+v), want ParkedWork", kind, err, parked)
				}
				if localFixtureGit(t, work, "rev-parse", "HEAD") != own {
					t.Fatal("moved the private branch without following the project")
				}
				return
			case "unfinished merge": // the draft's own state sets its task aside
				if !errors.As(err, &parked) || !errors.Is(err, ErrUnfinishedDraft) || errors.Is(err, ErrHostFilesChanged) || parked.Base != head {
					t.Fatalf("a draft in an unfinished merge = %v (%+v), want ParkedWork", err, parked)
				}
				if g, err = open(parked.Base); err != nil { // where its agent can end the merge
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(work, ".git/MERGE_HEAD")); err != nil {
					t.Fatal(err)
				}
				if err := g.ParkWorker(); err != nil {
					t.Fatal(err)
				}
				if g, err = open(tip); err != nil {
					t.Fatal(err)
				}
			case "host merge": // the project's own unfinished operation still ends the run
				if !errors.Is(err, ErrHostFilesChanged) || errors.As(err, &parked) {
					t.Fatalf("a project in an unfinished merge = %v, want ErrHostFilesChanged and no ParkedWork", err)
				}
				return
			}
			if kind == "rollback" {
				// The project's branch went back and its files stayed: they are the person's now.
				if err != nil {
					t.Fatal(err)
				}
				defer g.Close()
				if localFixtureGit(t, work, "rev-parse", "HEAD") != head || g.draft.edits.Incoming != nil {
					t.Fatal("the draft is not on the project's commit")
				}
				assertSource(t, work, "unsaved", "private")
				assertSource(t, host, "dependency", "ready")
				localFixtureGit(t, work, "add", "dependency", "unsaved")
				localFixtureGit(t, work, "commit", "-qm", "followup", "--only", "dependency", "unsaved")
				held := new(PersonsEdit)
				if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD")); !errors.As(err, &held) || held.Path != "dependency" {
					t.Fatalf("the task claimed the person's file: %v", err)
				}
				return
			}
			if kind == "staged" {
				if err == nil || localFixtureGit(t, work, "rev-parse", "HEAD") != head {
					t.Fatal("advanced over private work")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			if kind == "paused" {
				watch := sourceWatch{edits: g.draft.edits, pending: map[string]bool{}}
				if err := watch.scan(t.Context()); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(host, "unsaved")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("dependency resumed private staged writes", err)
				}
			}
			if work != g.Dir() || localFixtureGit(t, work, "show", ":dependency") != "ready" || localFixtureGit(t, work, "rev-parse", "HEAD") != tip {
				t.Fatal("missed the dependency")
			}
			for _, dir := range []string{host, work} {
				body, err := os.ReadFile(filepath.Join(dir, "src/draft"))
				if err != nil || string(body) != "unstaged" || localFixtureGit(t, dir, "show", ":src/draft") != "staged" {
					t.Fatal("unrelated edits lost", err)
				}
			}
			unsaved := "private"
			if kind == "committed then changed" {
				unsaved = "later"
			}
			if got, err := os.ReadFile(filepath.Join(work, "unsaved")); err != nil || string(got) != unsaved {
				t.Fatal("private work lost", err)
			}
			putHostFile(t, work, "dependency", "extended", 0644)
			localFixtureGit(t, work, "commit", "-qm", "followup", "--only", "dependency")
			if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD")); err != nil {
				t.Fatal(err)
			}
			if localFixtureGit(t, host, "show", "HEAD:dependency") != "extended" {
				t.Fatal("followup missing")
			}
			if kind == "committed" && localFixtureGit(t, host, "ls-tree", "HEAD", "unsaved") != "" {
				t.Fatal("published the undone commit")
			}
		})
	}
}

func marked(g *GateCheckout) []string {
	names, _ := g.MarkedFiles()()
	return names
}

// The person commits a file that the parked task changed too. Both changes stay, whether the task's
// one is committed, staged or neither, and also when live saves had already shared part of it.
func TestParkedWorkerJoinsAFileBothChanged(t *testing.T) {
	const base = "top\na\nb\nc\nd\nbottom\n"
	const mine, theirs = "TASK\na\nb\nc\nd\nbottom\n", "top\na\nb\nc\nd\nPERSON\n"
	const both = "TASK\na\nb\nc\nd\nPERSON\n"
	const name = "src/bö th"
	fixture := "<<<<<<< " + strings.Repeat("a1", 20) + "\nours\n>>>>>>> " + strings.Repeat("b2", 20) + "\n"
	for _, tc := range []struct {
		kind                 string
		draft, later, person string // later is the task's file after its commit or git add
		index, file          string // after the project's commit was followed
		held, marked         bool
	}{
		{kind: "committed", draft: mine, person: theirs, index: both, file: both},
		{kind: "staged", draft: mine, person: theirs, index: both, file: both},
		{kind: "edited", draft: mine, person: theirs, index: theirs, file: both},
		{kind: "staged", draft: mine, later: "TASK\na\nb2\nc\nd\nbottom\n", person: theirs, index: both, file: "TASK\na\nb2\nc\nd\nPERSON\n"},
		{kind: "edited", draft: base, person: theirs, index: theirs, file: theirs},
		// A live save carried the person's edit over before they committed it.
		{kind: "edited", draft: theirs, person: theirs, index: theirs, file: theirs},
		{kind: "saved", draft: mine, person: "TASK, reworded\na\nb\nc\nd\nPERSON\n", index: "TASK, reworded\na\nb\nc\nd\nPERSON\n", file: "TASK, reworded\na\nb\nc\nd\nPERSON\n"},
		{kind: "committed", draft: mine, person: "TOP\na\nb\nc\nd\nbottom\n", index: "TOP\na\nb\nc\nd\nbottom\n",
			file: mergeMarker + "\nTOP\n=======\nTASK\n>>>>>>> this task\na\nb\nc\nd\nbottom\n", marked: true},
		// The file holds the markers of another merge as text, like a test fixture. They stay as they are.
		{kind: "committed", draft: fixture + "TASK\n", person: fixture + "PERSON\n", index: fixture + "PERSON\n",
			file: fixture + mergeMarker + "\nPERSON\n=======\nTASK\n>>>>>>> this task\n", marked: true},
		{kind: "committed", draft: "TASK\x00", person: "PERSON\x00", held: true},
		{kind: "deleted", person: theirs, held: true},
	} {
		t.Run(tc.kind+" "+strconv.Quote(tc.person), func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir()}
			putHostFile(t, host, name, base, 0600)
			localFixtureGit(t, host, "add", name)
			localFixtureGit(t, host, "commit", "-qm", "base", "--only", name)
			head := localFixtureGit(t, host, "rev-parse", "HEAD")
			open := func(base string) (*GateCheckout, error) {
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, base, server.root)
				return g, err
			}
			g, err := open(head)
			if err != nil {
				t.Fatal(err)
			}
			work := g.Dir()
			putHostFile(t, work, name, tc.draft, 0600)
			switch tc.kind {
			case "committed":
				localFixtureGit(t, work, "commit", "-qm", "private", "--only", name)
			case "staged":
				localFixtureGit(t, work, "add", name)
			case "saved":
				if result, err := g.draft.edits.reconcile(t.Context(), []string{name}); err != nil || !slices.Equal(result.Sent, []string{name}) {
					t.Fatal(result, err)
				}
			case "deleted":
				if err := os.Remove(filepath.Join(work, name)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.later != "" {
				putHostFile(t, work, name, tc.later, 0600)
			}
			putHostFile(t, host, name, tc.person, 0600)
			if tc.draft == tc.person {
				if _, err := g.draft.edits.reconcile(t.Context(), []string{name}); err != nil || !g.draft.edits.Outside[name] {
					t.Fatal("the live save is not marked as the person's", err)
				}
			}
			localFixtureGit(t, host, "commit", "-qm", "person", "--only", name)
			tip := localFixtureGit(t, host, "rev-parse", "HEAD")
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			before := localFixtureGit(t, work, "rev-parse", "HEAD")
			g, err = open(tip)
			if tc.held {
				if parked := new(ParkedWork); !errors.As(err, &parked) || localFixtureGit(t, work, "rev-parse", "HEAD") != before {
					t.Fatalf("moved a file that cannot be joined: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			body, err := os.ReadFile(filepath.Join(work, name))
			if err != nil || string(body) != tc.file {
				t.Errorf("file = %q (%v), want %q", body, err, tc.file)
			}
			if got := localFixtureGit(t, work, "show", ":"+name) + "\n"; got != tc.index {
				t.Errorf("staged = %q, want %q", got, tc.index)
			}
			if info, err := os.Stat(filepath.Join(work, name)); err != nil || info.Mode().Perm() != 0600 {
				t.Error("permissions changed", err)
			}
			if localFixtureGit(t, work, "rev-parse", "HEAD") != tip || len(marked(g)) == 0 == tc.marked {
				t.Fatal("the draft is not on the project's commit, or its conflicts are not known")
			}
			// The task's next commit is published on top of the person's.
			putHostFile(t, work, name, both+"done\n", 0600)
			localFixtureGit(t, work, "commit", "-qm", "task", "--only", name)
			if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD")); err != nil {
				t.Fatal(err)
			}
			if got := localFixtureGit(t, host, "show", "HEAD:"+name) + "\n"; got != both+"done\n" || localFixtureGit(t, host, "rev-parse", "HEAD^") != tip {
				t.Fatalf("published %q", got)
			}
			assertSource(t, host, name, both+"done\n")
		})
	}
}

// A run that stops while a parked draft follows one commit must not hold the task for good when the
// project moves again before the next run: that update is finished first, then the new one follows.
func TestAnAdvanceStoppedMidwayFollowsTheNextCommit(t *testing.T) {
	const both, name = "a\nb\nc\nd\ne\n", "both"
	for _, stopped := range []string{"recorded", "one file written", "branch moved", "draft record left behind"} {
		t.Run(stopped, func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir()}
			commit := func(message string, files map[string]string) string {
				args := []string{"commit", "-qm", message, "--only"}
				for file, body := range files {
					if body == "" {
						localFixtureGit(t, host, "rm", "-q", file)
					} else {
						putHostFile(t, host, file, body, 0644)
						localFixtureGit(t, host, "add", file)
					}
					args = append(args, file)
				}
				localFixtureGit(t, host, args...)
				return localFixtureGit(t, host, "rev-parse", "HEAD")
			}
			head := commit("base", map[string]string{name: both, "gone": "old"})
			open := func(base string) *GateCheckout {
				t.Helper()
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, base, server.root)
				if err != nil {
					t.Fatal(err)
				}
				return g
			}
			g := open(head)
			work := g.Dir()
			putHostFile(t, work, "unsaved", "private", 0644)
			putHostFile(t, work, name, "TASK\n"+both, 0644)
			localFixtureGit(t, work, "add", name)
			first := commit("first", map[string]string{name: both + "FIRST\n", "added": "one", "gone": ""})
			localFixtureGit(t, work, "fetch", "--no-write-fetch-head", host, first)
			e := g.draft.edits
			update, err := e.incomingPaths(t.Context(), first)
			if err != nil {
				t.Fatal(err)
			}
			switch stopped {
			case "recorded", "one file written":
				e.Incoming = &update
				if err := e.save(); err != nil {
					t.Fatal(err)
				}
				if stopped != "recorded" {
					putHostFile(t, work, "added", "one", 0644)
				}
			case "branch moved":
				if err := e.advanceLocal(t.Context(), first); err != nil {
					t.Fatal(err)
				}
				e.Host.Head, e.Incoming = head, &update
				if err := e.save(); err != nil {
					t.Fatal(err)
				}
			case "draft record left behind":
				if err := e.advanceLocal(t.Context(), first); err != nil {
					t.Fatal(err)
				}
			}
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			second := commit("second", map[string]string{name: both + "SECOND\n", "added": "two", "later": "new"})
			g = open(second)
			defer g.Close()
			if localFixtureGit(t, work, "rev-parse", "HEAD") != second || g.draft.record.Base != second || g.draft.edits.Incoming != nil {
				t.Fatal("the draft is not on the project's commit")
			}
			for file, want := range map[string]string{name: "TASK\n" + both + "SECOND\n", "added": "two", "later": "new", "unsaved": "private"} {
				assertSource(t, work, file, want)
			}
			if got := localFixtureGit(t, work, "diff", "--cached", "--name-only"); got != name+"\nsrc/draft" {
				t.Errorf("staged paths = %q", got)
			}
			if _, err := os.Stat(filepath.Join(work, "gone")); !errors.Is(err, os.ErrNotExist) {
				t.Error("a file the project deleted is back", err)
			}
			localFixtureGit(t, work, "commit", "-qm", "task", "--only", name)
			if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD")); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, name, "TASK\n"+both+"SECOND\n")
		})
	}
}

// The project went back to the commit the task started from while a run was moving the task to a newer
// one. The task finishes that move and goes back too, with its own work and without the newer files.
func TestAnAdvanceStoppedMidwayFollowsTheProjectBack(t *testing.T) {
	for _, stopped := range []string{"recorded", "one file written", "branch moved", "draft record left behind"} {
		t.Run(stopped, func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir()}
			localFixtureGit(t, host, "commit", "-qm", "clean", "-a")
			putHostFile(t, host, "both", "a\nb\nc\nd\n", 0644)
			putHostFile(t, host, "gone", "old", 0644)
			localFixtureGit(t, host, "add", "both", "gone")
			localFixtureGit(t, host, "commit", "-qm", "base")
			head := localFixtureGit(t, host, "rev-parse", "HEAD")
			g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, head, server.root)
			if err != nil {
				t.Fatal(err)
			}
			work, e := g.Dir(), g.draft.edits
			putHostFile(t, work, "unsaved", "private", 0644)
			putHostFile(t, work, "both", "TASK\na\nb\nc\nd\n", 0644)
			localFixtureGit(t, work, "add", "both")
			putHostFile(t, host, "both", "a\nb\nc\nd\nNEWER\n", 0644)
			putHostFile(t, host, "added", "one", 0644)
			localFixtureGit(t, host, "rm", "-q", "gone")
			localFixtureGit(t, host, "add", "both", "added")
			localFixtureGit(t, host, "commit", "-qm", "newer")
			newer := localFixtureGit(t, host, "rev-parse", "HEAD")
			localFixtureGit(t, work, "fetch", "--no-write-fetch-head", host, newer)
			update, err := e.incomingPaths(t.Context(), newer)
			if err != nil {
				t.Fatal(err)
			}
			switch stopped {
			case "recorded", "one file written":
				e.Incoming = &update
				if stopped != "recorded" {
					putHostFile(t, work, "added", "one", 0644)
				}
			default:
				if err := e.advanceLocal(t.Context(), newer); err != nil {
					t.Fatal(err)
				}
				if stopped == "branch moved" {
					e.Host.Head, e.Incoming = head, &update
				}
			}
			if err := errors.Join(e.save(), g.ParkWorker()); err != nil {
				t.Fatal(err)
			}
			localFixtureGit(t, host, "reset", "-q", "--hard", head)
			g, _, err = OpenLocalWorker(cfg, runtime.Runtime{}, spec, head, server.root)
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			if localFixtureGit(t, work, "rev-parse", "HEAD") != head || g.draft.record.Base != head || g.draft.edits.Host.Head != head || g.draft.edits.Incoming != nil {
				t.Fatal("the draft is not on the project's commit")
			}
			for file, want := range map[string]string{"both": "TASK\na\nb\nc\nd\n", "gone": "old", "added": "", "unsaved": "private"} {
				assertSource(t, work, file, want)
			}
			if got := localFixtureGit(t, work, "diff", "--cached", "--name-only"); got != "both" {
				t.Errorf("staged paths = %q", got)
			}
			localFixtureGit(t, work, "commit", "-qm", "task", "--only", "both")
			if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD")); err != nil {
				t.Fatal(err)
			}
			assertSource(t, host, "both", "TASK\na\nb\nc\nd\n")
			assertSource(t, host, "gone", "old")
		})
	}
}

// Git's own upkeep in the project, and a worktree the person adds or deletes, change nothing about
// what a box may see. A parked task resumes and publishes. A hook still refuses it.
func TestParkedWorkerResumesAfterGitUpkeep(t *testing.T) {
	spec, head, server := localCheckoutFixture(t)
	host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir()}
	open := func() (*GateCheckout, error) {
		g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, head, server.root)
		return g, err
	}
	g, err := open()
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	for _, step := range []struct {
		name string
		run  func()
	}{
		{"gc", func() {
			localFixtureGit(t, host, "gc", "-q")
			localFixtureGit(t, host, "update-server-info")
			if _, err := os.Stat(filepath.Join(host, ".git/info/refs")); err != nil {
				t.Fatal("this Git writes no info/refs", err)
			}
		}},
		{"worktree added", func() { localFixtureGit(t, host, "worktree", "add", "-q", "--detach", other) }},
		{"worktree gone", func() {
			if err := os.RemoveAll(other); err != nil {
				t.Fatal(err)
			}
			localFixtureGit(t, host, "worktree", "prune", "--expire=now")
		}},
	} {
		if err := g.ParkWorker(); err != nil {
			t.Fatal(err)
		}
		step.run()
		if g, err = open(); err != nil {
			t.Fatalf("after %s: %v", step.name, err)
		}
	}
	putHostFile(t, g.Dir(), "source", "task", 0644)
	localFixtureGit(t, g.Dir(), "commit", "-qm", "task", "--only", "source")
	if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, g.Dir(), "rev-parse", "HEAD")); err != nil {
		t.Fatal(err)
	}
	assertSource(t, host, "source", "task")
	if err := g.ParkWorker(); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, host, ".git/hooks/post-commit", "#!/bin/sh\n", 0755)
	if g, err := open(); !errors.Is(err, errSharingChanged) {
		if err == nil {
			_ = g.Close()
		}
		t.Fatalf("a new hook = %v, want the changed-rules refusal", err)
	}
}

// An amend, a rebase, a re-sign or an undo replaces the commit a parked task started from. The task
// follows, also when a run stopped in the middle of following the commit that is now gone.
func TestParkedWorkerFollowsARewrittenProject(t *testing.T) {
	const name = "dir/file"
	for _, tc := range []struct{ kind, stopped string }{
		{kind: "amended"}, {kind: "amended and collected"}, {kind: "signed again"}, {kind: "rebased"}, {kind: "undone"},
		{kind: "amended", stopped: "recorded"}, {kind: "amended", stopped: "one file written"},
		{kind: "amended", stopped: "draft record left behind"}, {kind: "undone", stopped: "recorded"},
	} {
		t.Run(tc.kind+" "+tc.stopped, func(t *testing.T) {
			spec, first, server := localCheckoutFixture(t)
			host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir()}
			git := func(args ...string) string { return localFixtureGit(t, host, args...) }
			commit := func(file, body string, args ...string) string {
				putHostFile(t, host, file, body, 0644)
				git("add", file)
				git(append([]string{"commit", "-qm", "person", "--only", file}, args...)...)
				return git("rev-parse", "HEAD")
			}
			below := commit("below", "one")
			head := commit(name, "base\nmiddle\nend\n")
			open := func(base string) *GateCheckout {
				t.Helper()
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, base, server.root)
				if err != nil {
					t.Fatal(err)
				}
				return g
			}
			g := open(head)
			work := g.Dir()
			putHostFile(t, work, "mine", "task", 0644)
			localFixtureGit(t, work, "add", "mine")
			localFixtureGit(t, work, "commit", "-qm", "private", "--only", "mine")
			own := localFixtureGit(t, work, "rev-parse", "HEAD")
			putHostFile(t, work, "unsaved", "private", 0644)
			if tc.stopped != "" {
				next := commit("next/added", "next")
				localFixtureGit(t, work, "fetch", "--no-write-fetch-head", host, next)
				e := g.draft.edits
				if tc.stopped == "draft record left behind" {
					if err := e.advanceLocal(t.Context(), next); err != nil {
						t.Fatal(err)
					}
				} else {
					p, err := e.incomingPaths(t.Context(), next)
					if err != nil {
						t.Fatal(err)
					}
					localFixtureGit(t, work, "update-ref", "HEAD", head, own)
					e.Incoming, e.Replayed = &p, own
					if err := e.save(); err != nil {
						t.Fatal(err)
					}
					if tc.stopped != "recorded" {
						putHostFile(t, work, "next/added", "next", 0644)
					}
				}
			}
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			want := "amended\nmiddle\nend\n"
			switch tc.kind {
			case "amended", "amended and collected":
				commit(name, want, "--amend")
			case "signed again":
				want = "base\nmiddle\nend\n"
				git("update-ref", "HEAD", git("commit-tree", "HEAD^{tree}", "-p", below, "-m", "signed"))
			case "rebased":
				want = "base\nmiddle\nend\n"
				onto := git("commit-tree", first+"^{tree}", "-p", first, "-m", "other")
				git("update-ref", "HEAD", git("commit-tree", "HEAD^{tree}", "-p", onto, "-m", "rebased"))
			case "undone":
				want = ""
				git("update-ref", "HEAD", below)
				git("reset", "-q", below, "--", name)
				if err := os.RemoveAll(filepath.Join(host, "dir")); err != nil {
					t.Fatal(err)
				}
				if tc.stopped != "" {
					git("reset", "-q", below, "--", "next/added")
					if err := os.RemoveAll(filepath.Join(host, "next")); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.kind == "amended and collected" {
				git("reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all")
				git("prune", "--expire=now")
				if _, err := forkspace.GitOutErr(host, "cat-file", "-e", head); err == nil {
					t.Fatal("the old commit is still in the project")
				}
			}
			tip := git("rev-parse", "HEAD")
			g = open(tip)
			defer g.Close()
			if localFixtureGit(t, work, "rev-parse", "HEAD") != tip || g.draft.record.Base != tip || g.draft.edits.Incoming != nil {
				t.Fatal("the draft is not on the project's commit")
			}
			if got, _ := g.ReplayedCommit(); got != own {
				t.Fatalf("undone commit = %q, want %s", got, own)
			}
			if got := localFixtureGit(t, work, "diff", "--cached", "--name-only"); got != "mine\nsrc/draft" {
				t.Errorf("staged paths = %q", got)
			}
			added := ""
			if tc.stopped != "" && tc.kind != "undone" {
				added = "next"
			}
			for file, want := range map[string]string{name: want, "next/added": added, "mine": "task", "unsaved": "private"} {
				if body, err := os.ReadFile(filepath.Join(work, file)); string(body) != want || (err != nil) != (want == "") {
					t.Errorf("%s = %q (%v), want %q", file, body, err, want)
				}
			}
			localFixtureGit(t, work, "commit", "-qm", "task", "--only", "mine")
			if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD")); err != nil {
				t.Fatal(err)
			}
			if git("rev-parse", "HEAD^") != tip {
				t.Fatal("published on another commit")
			}
			assertSource(t, host, "mine", "task")
		})
	}
}

// The person commits a file and keeps editing it. A parked task takes what they committed. Live
// saves bring the rest, which the task can never commit as its own.
func TestParkedWorkerLeavesAFurtherEditToThePerson(t *testing.T) {
	const name = "src/open"
	const base, committed, further = "a\nb\nc\nd\ne\n", "A\nb\nc\nd\ne\n", "A\nb\nc\nd\nE\n"
	for _, tc := range []struct {
		kind           string
		draft          string // the task's own version of the file
		shared, staged bool   // whether live saves carried it over, whether the person staged the further edit
		stopped        bool   // a run stopped after it recorded the move, and the edit came later
		elsewhere      bool   // then a commit to another file moved the project on
		early          bool   // the person's edit is older than the task
		file, saved    string // the draft's file after the move, and after the next live save
		committable    bool   // the task may commit the file
	}{
		{kind: "untouched by the task", draft: base, file: committed, saved: further},
		{kind: "staged by the person", draft: base, staged: true, file: committed, saved: further},
		{kind: "changed by the task", draft: "a\nb\nC\nd\ne\n", file: "A\nb\nC\nd\ne\n", saved: "A\nb\nC\nd\ne\n"},
		{kind: "partly committed for the task", draft: further, shared: true, file: further, saved: further, committable: true},
		{kind: "older than the task", draft: further, early: true, file: further, saved: further},
		{kind: "after a stopped move", draft: base, stopped: true, file: committed, saved: further},
		{kind: "after a stopped move and another commit", draft: base, stopped: true, elsewhere: true, file: committed, saved: further},
		{kind: "after a stopped move the task had changed", draft: "a\nb\nC\nd\ne\n", stopped: true, elsewhere: true, file: "A\nb\nC\nd\ne\n", saved: "A\nb\nC\nd\ne\n"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir()}
			git := func(args ...string) string { return localFixtureGit(t, host, args...) }
			putHostFile(t, host, name, base, 0600)
			git("add", name)
			git("commit", "-qm", "base", "--only", name)
			head := git("rev-parse", "HEAD")
			if tc.early {
				putHostFile(t, host, name, further, 0600)
			}
			open := func(base string) *GateCheckout {
				t.Helper()
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, base, server.root)
				if err != nil {
					t.Fatal(err)
				}
				return g
			}
			g := open(head)
			work := g.Dir()
			putHostFile(t, work, name, tc.draft, 0600)
			if tc.shared {
				if result, err := g.draft.edits.reconcile(t.Context(), []string{name}); err != nil || !slices.Equal(result.Sent, []string{name}) {
					t.Fatal(result, err)
				}
			}
			putHostFile(t, host, name, committed, 0600)
			git("commit", "-qm", "person", "--only", name)
			tip := git("rev-parse", "HEAD")
			if tc.stopped {
				localFixtureGit(t, work, "fetch", "--no-write-fetch-head", host, tip)
				e := g.draft.edits
				p, err := e.incomingPaths(t.Context(), tip)
				if err != nil {
					t.Fatal(err)
				}
				e.Incoming = &p
				if err := e.save(); err != nil {
					t.Fatal(err)
				}
			}
			putHostFile(t, host, name, further, 0600)
			if tc.staged {
				git("add", name)
			}
			if tc.elsewhere {
				putHostFile(t, host, "elsewhere", "new", 0644)
				git("add", "elsewhere")
				git("commit", "-qm", "elsewhere", "--only", "elsewhere")
				tip = git("rev-parse", "HEAD")
			}
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			g = open(tip)
			defer g.Close()
			if localFixtureGit(t, work, "rev-parse", "HEAD") != tip {
				t.Fatal("the draft is not on the project's commit")
			}
			if got := localFixtureGit(t, work, "show", ":"+name) + "\n"; got != committed {
				t.Errorf("staged = %q, want the committed version", got)
			}
			assertSource(t, work, name, tc.file)
			if _, err := g.draft.edits.reconcile(t.Context(), []string{name}); err != nil {
				t.Fatal(err)
			}
			assertSource(t, work, name, tc.saved)
			assertSource(t, host, name, further)

			// Another file of the task is published in any case, and this one only without the person's edit.
			putHostFile(t, work, "mine", "task", 0644)
			localFixtureGit(t, work, "add", "mine")
			localFixtureGit(t, work, "commit", "-qm", "task", "--only", "mine", name)
			tried := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD"))
			if (tried == nil) != tc.committable {
				t.Fatalf("committing the file = %v, want allowed %v", tried, tc.committable)
			}
			if tried != nil {
				localFixtureGit(t, work, "reset", "-q", "--soft", tip)
				localFixtureGit(t, work, "commit", "-qm", "task", "--only", "mine")
				if err := g.PublishLocalWorker(t.Context(), localFixtureGit(t, work, "rev-parse", "HEAD")); err != nil {
					t.Fatal(err)
				}
			}
			assertSource(t, host, name, further)
			assertSource(t, host, "mine", "task")
			if got := git("diff", "--cached", "--name-only", "--", name); (got != "") != tc.staged {
				t.Errorf("the person's staging of the file = %q", got)
			}
		})
	}
}

// What a task staged stays staged when its file already is the project's new version.
func TestParkedWorkerKeepsAStagedOnlyChange(t *testing.T) {
	const name = "src/open"
	const base = "a\nb\nc\nd\ne\n"
	for _, tc := range []struct{ staged, person, want string }{
		{"a\nb\nc\nd\nTASK\n", "PERSON\nb\nc\nd\ne\n", "PERSON\nb\nc\nd\nTASK\n"},
		{"a\nb\nc\nd\nTASK\n", "a\nb\nc\nd\nTASK, reworded\n", "a\nb\nc\nd\nTASK, reworded\n"},
	} {
		t.Run(tc.person, func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host, cfg := spec.Repo, &config.Config{ConfigDir: t.TempDir()}
			putHostFile(t, host, name, base, 0644)
			localFixtureGit(t, host, "add", name)
			localFixtureGit(t, host, "commit", "-qm", "base", "--only", name)
			g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, localFixtureGit(t, host, "rev-parse", "HEAD"), server.root)
			if err != nil {
				t.Fatal(err)
			}
			work := g.Dir()
			putHostFile(t, work, name, tc.staged, 0644)
			localFixtureGit(t, work, "add", name)
			putHostFile(t, work, name, tc.person, 0644)
			putHostFile(t, host, name, tc.person, 0644)
			localFixtureGit(t, host, "commit", "-qm", "person", "--only", name)
			tip := localFixtureGit(t, host, "rev-parse", "HEAD")
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			if g, _, err = OpenLocalWorker(cfg, runtime.Runtime{}, spec, tip, server.root); err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			if got := localFixtureGit(t, work, "show", ":"+name) + "\n"; got != tc.want || localFixtureGit(t, work, "rev-parse", "HEAD") != tip {
				t.Errorf("staged = %q, want %q", got, tc.want)
			}
			assertSource(t, work, name, tc.person)
		})
	}
}

func TestLocalReplay(t *testing.T) {
	for _, kind := range []string{"overlap", "decline", "publish", "retry", "retry-overlap", "retry-input"} {
		t.Run(kind, func(t *testing.T) {
			spec, base, server := localCheckoutFixture(t)
			host, ctx := spec.Repo, t.Context()
			cfg := &config.Config{ConfigDir: t.TempDir()}
			g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, base, server.root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if g != nil {
					g.Close()
				}
			}()
			work := g.Dir()
			if strings.HasPrefix(kind, "retry") {
				path := "draft"
				if kind == "retry-overlap" {
					path = "external"
				}
				if kind == "retry-input" {
					path = ".claude/settings.json"
				}
				putHostFile(t, work, path, "first", 0644)
				localFixtureGit(t, work, "add", path)
				localFixtureGit(t, work, "commit", "-qm", "first", "--only", path)
				if kind == "retry-input" {
					localFixtureGit(t, work, "rm", "-q", path)
					localFixtureGit(t, work, "commit", "-qm", "undo", "--only", path)
				}
			}
			name := "source"
			if kind == "decline" {
				name = "src/check.sh"
			}
			putHostFile(t, work, name, "worker", 0644)
			localFixtureGit(t, work, "commit", "-qm", "worker", "--only", name)
			original := localFixtureGit(t, work, "rev-parse", "HEAD")
			outside := "external"
			if kind == "overlap" {
				outside = name
			}
			putHostFile(t, host, outside, "host", 0644)
			localFixtureGit(t, host, "add", outside)
			localFixtureGit(t, host, "commit", "-qm", "outside", "--only", outside)
			parent := localFixtureGit(t, host, "rev-parse", "HEAD")
			replay := g.ReplayLocalWorker
			if strings.HasPrefix(kind, "retry") {
				replay = g.ReplayLocalCommand
			}
			candidate, err := replay(ctx, parent, original)
			if kind == "overlap" || kind == "retry-overlap" || kind == "retry-input" {
				if err == nil || localFixtureGit(t, host, "rev-parse", "HEAD") != parent {
					t.Fatal("replayed over owner changes")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := g.SaveLocalCompletion([]byte("{}"), parent); err != nil {
				t.Fatal(err)
			}
			err = g.PublishLocalReplay(ctx, candidate)
			if kind == "decline" {
				if !errors.Is(err, ErrLocalApproval) {
					t.Fatal(err)
				}
				groups, err := ReviewApprovalGroups(cfg, host)
				if err != nil || len(groups) != 1 {
					t.Fatalf("review: %d %v", len(groups), err)
				}
				if _, err := groups[0].Dismiss(ctx); err != nil {
					t.Fatal(err)
				}
				if err := g.PublishLocalReplay(ctx, candidate); !errors.Is(err, ErrLocalDeclined) {
					t.Fatal(err)
				}
				if err := g.ForgetLocalCompletion(ctx, false); err != nil {
					t.Fatal(err)
				}
				if err := g.ParkWorker(); err != nil {
					t.Fatal(err)
				}
				g, _, err = OpenLocalWorker(cfg, runtime.Runtime{}, spec, parent, server.root)
				if err != nil {
					t.Fatal(err)
				}
				data, old, received, err := g.LocalCompletion()
				if err != nil || g.Dir() != work || len(data) != 0 || old != base || received != parent || localFixtureGit(t, host, "rev-parse", "HEAD") != parent {
					t.Fatal("lost the declined correction", err)
				}
				// Another commit before the correction is ready: the draft follows it.
				if err := g.ParkWorker(); err != nil {
					t.Fatal(err)
				}
				putHostFile(t, host, "external", "again", 0644)
				localFixtureGit(t, host, "commit", "-qm", "outside", "--only", "external")
				tip := localFixtureGit(t, host, "rev-parse", "HEAD")
				if g, _, err = OpenLocalWorker(cfg, runtime.Runtime{}, spec, tip, server.root); err != nil {
					t.Fatal(err)
				}
				_, old, received, err = g.LocalCompletion()
				if undone, _ := g.ReplayedCommit(); err != nil || old != tip || received != "" || undone != original || localFixtureGit(t, work, "rev-parse", "HEAD") != tip {
					t.Fatalf("the correction did not follow: base %s, parent %q, undone %s, %v", old, received, undone, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "retry" {
				if localFixtureGit(t, host, "show", "HEAD^:draft") != "first" {
					t.Fatal("lost initial private commit")
				}
				parent = localFixtureGit(t, host, "rev-parse", "HEAD^")
				if localFixtureGit(t, host, "show", "HEAD^^:external") != "host" {
					t.Fatal("lost concurrent commit")
				}
			}
			if localFixtureGit(t, host, "rev-parse", "HEAD^") != parent || localFixtureGit(t, host, "show", "HEAD:source") != "worker" ||
				localFixtureGit(t, host, "show", ":src/draft") != "staged" || localFixtureGit(t, work, "rev-parse", "HEAD") != original {
				t.Fatal("replay changed unrelated history or the draft")
			}
		})
	}
}

// A parked task takes a project commit that replaced a folder with a file. A
// file of its own in that folder sets it aside before anything moves.
func TestParkedWorkerFollowsAFolderThatBecameAFile(t *testing.T) {
	for _, kind := range []string{"plain", "staged", "stopped", "own file"} {
		t.Run(kind, func(t *testing.T) {
			spec, _, server := localCheckoutFixture(t)
			host := spec.Repo
			putHostFile(t, host, "parts/a", "a", 0644)
			putHostFile(t, host, "parts/deep/b", "b", 0644)
			putHostFile(t, host, "both", "one\ntwo\nthree\n", 0644)
			localFixtureGit(t, host, "add", "parts", "both")
			localFixtureGit(t, host, "commit", "-qm", "parts", "--only", "parts", "both")
			head := localFixtureGit(t, host, "rev-parse", "HEAD")
			cfg := &config.Config{ConfigDir: t.TempDir()}
			open := func(base string) (*GateCheckout, error) {
				g, _, err := OpenLocalWorker(cfg, runtime.Runtime{}, spec, base, server.root)
				return g, err
			}
			g, err := open(head)
			if err != nil {
				t.Fatal(err)
			}
			work := g.Dir()
			if kind == "staged" {
				putHostFile(t, work, "both", "one\ntwo\nTHREE\n", 0644)
				localFixtureGit(t, work, "add", "both")
			}
			if kind == "own file" {
				putHostFile(t, work, "parts/deep/mine", "mine", 0644)
			}
			if err := os.RemoveAll(filepath.Join(host, "parts")); err != nil {
				t.Fatal(err)
			}
			putHostFile(t, host, "parts", "joined", 0644)
			putHostFile(t, host, "both", "ONE\ntwo\nthree\n", 0644)
			localFixtureGit(t, host, "add", "-A", "parts", "both")
			localFixtureGit(t, host, "commit", "-qm", "join parts", "--only", "parts", "both")
			tip := localFixtureGit(t, host, "rev-parse", "HEAD")
			if kind == "stopped" { // the project moves again after a run stopped
				localFixtureGit(t, work, "fetch", "--no-write-fetch-head", host, tip)
				e := g.draft.edits
				p, err := e.incomingPaths(t.Context(), tip)
				if err != nil {
					t.Fatal(err)
				}
				e.Incoming = &p
				if err := e.save(); err != nil {
					t.Fatal(err)
				}
				putHostFile(t, host, "parts", "joined again", 0644)
				localFixtureGit(t, host, "commit", "-qm", "again", "--only", "parts")
				tip = localFixtureGit(t, host, "rev-parse", "HEAD")
			}
			if err := g.ParkWorker(); err != nil {
				t.Fatal(err)
			}
			g, err = open(tip)
			if kind == "own file" {
				parked := new(ParkedWork)
				if !errors.As(err, &parked) || localFixtureGit(t, work, "rev-parse", "HEAD") != head {
					t.Fatalf("advanced over the task's own file: %v", err)
				}
				assertSource(t, work, "parts/a", "a")
				assertSource(t, work, "parts/deep/mine", "mine")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			want, both := "joined", "ONE\ntwo\nthree\n"
			switch kind {
			case "staged":
				both = "ONE\ntwo\nTHREE\n"
			case "stopped":
				want = "joined again"
			}
			assertSource(t, work, "parts", want)
			assertSource(t, work, "both", both)
			if got := localFixtureGit(t, work, "diff", "HEAD", "--name-only", "--", "parts", "both"); (got == "both") != (kind == "staged") || kind != "staged" && got != "" {
				t.Fatalf("the draft differs from the project at %q", got)
			}
		})
	}
}

// Ctrl-C while a parked draft follows the project fails whatever Git call was running. That says
// nothing about the draft, so it is not reported as parked work.
func TestAStoppedAdvanceIsNotParkedWork(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cause := errors.New("host history diverged")
	if parked := new(ParkedWork); !errors.As(parkedWork(ctx, "/work", "base", cause), &parked) || !errors.Is(parked, cause) {
		t.Fatal("a running advance lost its cause")
	}
	cancel()
	if parked := new(ParkedWork); errors.As(parkedWork(ctx, "/work", "base", cause), &parked) {
		t.Fatal("a stopped advance was reported as parked work")
	}
}

func TestParkedWorkUncommitNeedsACommitIDAndAPlainPath(t *testing.T) {
	id := strings.Repeat("a1", 20)
	for _, tc := range []struct{ dir, base, want string }{
		{"/work/it's", id, `git -C '/work/it'\''s' ` + strings.Join(forkspace.PersonGitArgs("")[3:], " ") + ` reset --soft ` + id},
		{"/work", "main; touch /tmp/x", ""},
		{"/work", "--hard", ""},
		{"/work", "", ""},
		{"/wo\nrk", id, ""},
	} {
		if got := (&ParkedWork{Dir: tc.dir, Base: tc.base}).Uncommit(); got != tc.want {
			t.Errorf("Uncommit(%q, %q) = %q, want %q", tc.dir, tc.base, got, tc.want)
		}
	}
}

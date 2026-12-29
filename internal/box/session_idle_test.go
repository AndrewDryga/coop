package box

import (
	"context"
	"errors"
	"fmt"

	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"golang.org/x/sys/unix"
)

func TestSessionIdleCommand(t *testing.T) {
	for _, scenario := range []string{"unchanged", "editor", "editor save", "plain folder", "replace refs", "ignored", "unreachable", "same size", "displaced", "late write", "unconfirmed", "agent", "resume", "offered"} {
		t.Run(scenario, func(t *testing.T) {
			host, _, _, _ := sourcePair(t)
			if scenario == "replace refs" {
				localFixtureGit(t, host, "commit", "-qam", "baseline")
			}
			if scenario == "plain folder" {
				host = hostFilesProject(t.TempDir())
				putHostFile(t, host, "readme", "plain folder", 0644)
			}
			ctx := t.Context()
			cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir()}
			spec := RunSpec{Repo: host, ActivityRepo: host, ActivityKind: forkspace.ExecutionInteractive, Ctx: ctx}
			spec.AgentCommand = scenario == "agent"
			if scenario == "editor" || scenario == "editor save" {
				spec.ActivityKind = forkspace.ExecutionACP
				spec.Cache = true
				putHostFile(t, host, ".agent/project.yaml", "box:\n  private: [gui/target]\n", 0600)
			}
			g, run, checkpoint, err := OpenSessionCheckout(cfg, runtime.Runtime{}, spec, SessionCheckpoint{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			if spec.Cache {
				if _, err := privateFolderMounts(run, []string{"gui/target"}, "/workspace"); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "replace refs":
				localFixtureGit(t, run.Repo, "replace", "HEAD", "HEAD^")
			case "ignored", "editor save":
				putHostFile(t, run.Repo, ".private/keep", "kept", 0600)
			case "unreachable":
				localFixtureGit(t, run.Repo, "hash-object", "-w", ".git/config")
			case "same size":
				p := filepath.Join(run.Repo, ".git/config")
				fi, err := os.Stat(p)
				if err != nil {
					t.Fatal(err)
				}
				body, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, append([]byte("#"), body[1:]...), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
					t.Fatal(err)
				}
			case "displaced":
				putHostFile(t, g.draft.edits.stage.Name(), "displaced", "editor save", 0600)
			case "offered":
				g.draft.record.Offers = []SharedCommits{{Base: checkpoint.Base, Tip: checkpoint.Base}}
			case "resume":
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				g, run, _, err = OpenSessionCheckout(cfg, runtime.Runtime{}, spec, checkpoint)
				if err != nil {
					t.Fatal(err)
				}
				defer g.Close()
			}
			if err := g.PublishSession(ctx); err != nil {
				t.Fatal(err)
			}
			if scenario == "late write" {
				putHostFile(t, run.Repo, ".git/info/late", "late private save", 0600)
			}
			if scenario != "unconfirmed" {
				if err := g.CloseIdleCommand(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			_, err = os.Lstat(run.Repo)
			rows, listErr := SavedCheckouts(host)
			if scenario == "replace refs" {
				if localFixtureGit(t, host, "replace", "-l") != "" || localFixtureGit(t, run.Repo, "replace", "-l") != checkpoint.Base {
					t.Fatal("lost private replacement or copied it to the host")
				}
			}
			if scenario == "unchanged" || scenario == "editor" || scenario == "plain folder" {
				if _, keyErr := os.Lstat(filepath.Dir(run.Repo)); !os.IsNotExist(keyErr) {
					t.Fatalf("expected empty key directory to be removed, got %v", keyErr)
				}
				if !os.IsNotExist(err) || len(rows) != 0 || listErr != nil {
					t.Fatalf("unused command retained: %v %v %v", err, rows, listErr)
				}
			} else if err != nil || len(rows) != 1 || listErr != nil {
				t.Fatalf("lost work: %v %v %v", err, rows, listErr)
			}
		})
	}
}

// Any other checkout goes when it closes, and its record with it.
func TestOnlyASessionOffersCommits(t *testing.T) {
	g := &GateCheckout{worker: &workerAssignment{}, draft: &workerDraft{edits: &sourceEdits{}}, sharing: &sharingChange{}}
	g.draft.edits.Host.Folder = true
	if err := g.OfferCommits(t.Context()); !errors.Is(err, errNoSavedSession) {
		t.Fatalf("offered commits of a task worker: %v", err)
	}
}

func TestSessionIdleObjectRefresh(t *testing.T) {
	work := t.TempDir()
	name := ".git/objects/pack/pack-0123456789012345678901234567890123456789.pack"
	putHostFile(t, work, name, "before", 0600)
	root, err := os.Open(work)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	git, err := os.Open(filepath.Join(work, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	defer git.Close()
	before := inventoryCommand(t.Context(), root)
	if before == nil || !before.objectTimes(git, false) {
		t.Fatal("missing pack")
	}
	if err := os.WriteFile(filepath.Join(work, name), []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	if before.objectTimes(git, true) && maps.Equal(before, inventoryCommand(t.Context(), root)) {
		t.Fatal("treated different bytes as a timestamp refresh")
	}
}

func TestSessionIdleInventory(t *testing.T) {
	root := t.TempDir()
	for i := range 24 {
		putHostFile(t, root, fmt.Sprintf("pkg%d/src/main", i), "edit", 0644)
	}
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	ctx := t.Context()
	before := inventoryCommand(ctx, dir)
	if len(before) != 1+24*3 || !maps.Equal(before, inventoryCommand(ctx, dir)) {
		t.Fatal("incomplete or unstable inventory")
	}
	putHostFile(t, root, "pkg3/src/main", "save", 0644)
	after := inventoryCommand(ctx, dir)
	if len(before) != len(after) || before["pkg3/src/main"].content == after["pkg3/src/main"].content {
		t.Fatal("missed same-size save")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if inventoryCommand(canceled, dir) != nil {
		t.Fatal("accepted canceled inventory")
	}

	// Spend the last byte (or entry) across separate readers.
	for _, limit := range []string{"count", "bytes"} {
		f, err := os.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var st unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &st); err != nil {
			t.Fatal(err)
		}
		w := &commandWalk{free: make(chan *commandReader, 1)}
		w.free <- &commandReader{files: commandTree{}}
		w.left.Store(24 * 4)
		if limit == "bytes" {
			w.left.Add(-1)
		} else {
			w.count.Store(100000 - 24*3)
		}
		r := commandReader{files: commandTree{}}
		if r.walk(ctx, f, ".", st, 0, w) || len(w.free) != 1 {
			t.Fatalf("%s limit returned successful or left a reader running", limit)
		}
	}
}

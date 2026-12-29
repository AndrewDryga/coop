package box

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/lfsrepo"
)

// gitCalls puts a git on PATH that records its arguments, and returns those of the host's Git processes since the
// last call.
func gitCalls(t *testing.T) func() []string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	script := "#!/bin/sh\necho \" $*\" | tr '\\n' ' ' >>'" + calls + "'\necho >>'" + calls + "'\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []string {
		data, _ := os.ReadFile(calls)
		_ = os.Remove(calls)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// A publication starts no Git process for Git LFS sizes and records when no commit has a pointer. The attributes do
// not matter: a pointer counts without them.
func TestPublicationWithoutPointersReadsNoLFSHistory(t *testing.T) {
	for _, named := range []bool{false, true} {
		host, work, stage, _ := sourcePair(t)
		e := seedSourcePair(t, host, work, stage)
		initial, err := forkspace.PrivateIndexTree(t.Context(), work)
		if err != nil {
			t.Fatal(err)
		}
		pointer, object := lfsrepo.Pointer("another picture")
		bodies := []string{"first", "second", "third"}
		if named {
			bodies[1] = pointer
		}
		for _, body := range bodies {
			putHostFile(t, work, "source", body, 0o644)
			localFixtureGit(t, work, "commit", "-qm", "change", "--only", "--", "source")
		}
		calls := gitCalls(t)
		p, err := e.prepareSession(t.Context(), initial, "")
		if err != nil {
			t.Fatal(err)
		}
		all := calls()
		t.Logf("a pointer %t: 3 commits start %d Git processes", named, len(all))
		history, storage := 0, 0
		for _, call := range all {
			if strings.Contains(call, " log ") {
				history++
			}
			if strings.Contains(call, " lfs.storage") {
				storage++
			}
		}
		if (history > 0) != named || (storage > 0) != named {
			t.Errorf("a pointer %t: %d of history, %d of lfs.storage:\n%s", named, history, storage, strings.Join(all, "\n"))
		}
		if err := p.finish(t.Context(), e); err != nil {
			t.Fatal(err)
		}
		withheld, err := forkspace.OpenWithheldLFS(t.Context(), host)
		if err != nil {
			t.Fatal(err)
		}
		if on, err := withheld.Withholds(t.Context(), filepath.Base(object)); err != nil || on != named {
			t.Errorf("a pointer %t: on record %t, %v", named, on, err)
		}
	}
}

// The project can get a payload between the plan and its approval. A pointer to it with a wrong size must not land:
// git checkout would delete the payload.
func TestSavedPublicationChecksLFSSizesAgain(t *testing.T) {
	for _, staged := range []bool{false, true} {
		host, work, stage, _ := sourcePair(t)
		e := seedSourcePair(t, host, work, stage)
		initial, err := forkspace.PrivateIndexTree(t.Context(), work)
		if err != nil {
			t.Fatal(err)
		}
		const picture = "a picture on the server"
		pointer, object := lfsrepo.Pointer(picture)
		wrong := pointer[:strings.LastIndex(pointer, "size ")] + "size 7\n"
		putHostFile(t, work, "wrong.bin", wrong, 0o644)
		localFixtureGit(t, work, "add", "wrong.bin")
		if !staged {
			localFixtureGit(t, work, "commit", "-qm", "wrong", "--only", "--", "wrong.bin")
		}
		// The write of the file itself has its own check, so the file differs from what Git has.
		putHostFile(t, work, "wrong.bin", "another edit", 0o644)
		head := localFixtureGit(t, host, "rev-parse", "HEAD")
		if _, err := e.prepareSession(t.Context(), initial, ""); err != nil {
			t.Fatal(err)
		}
		putHostFile(t, host, object, picture, 0o600)
		p, err := e.readPublication()
		if err != nil {
			t.Fatal(err)
		}
		var size *forkspace.LFSSizeError
		if err := p.finish(t.Context(), e); !errors.As(err, &size) || size.Path != "wrong.bin" {
			t.Errorf("staged only %t: finish = %v", staged, err)
		}
		if now := localFixtureGit(t, host, "rev-parse", "HEAD"); now != head {
			t.Errorf("staged only %t: the branch moved", staged)
		}
		if _, err := os.Lstat(filepath.Join(host, "wrong.bin")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("staged only %t: the file is in the project: %v", staged, err)
		}
	}
}

// A fork whose Git hangs keeps no session of the project from opening or from exchanging files.
func TestSessionOpensAndSyncsBesideAHangingFork(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	lfsrepo.CommitWithheld(t, host)
	fork, err := forkspace.Setup(host, "slow")
	if err != nil {
		t.Fatal(err)
	}
	localFixtureGit(t, fork, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "base")
	putHostFile(t, fork, "file", "new", 0o644)
	localFixtureGit(t, fork, "add", "file")
	localFixtureGit(t, fork, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "work")
	tree := localFixtureGit(t, fork, "rev-parse", "HEAD^{tree}")
	object := filepath.Join(fork, ".git", "objects", tree[:2], tree[2:])
	if err := errors.Join(os.Remove(object), syscall.Mkfifo(object, 0o600)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	e := seedSourcePair(t, host, work, stage)
	putHostFile(t, work, "source", "the agent's edit", 0o644)
	result, err := e.reconcile(t.Context(), []string{"source"})
	if err != nil || strings.Join(result.Sent, " ") != "source" {
		t.Fatalf("%+v %v", result, err)
	}
	assertSource(t, host, "source", "the agent's edit")
	if took := time.Since(start); took > 25*time.Second {
		t.Errorf("the session waited %s for the fork", took)
	}
	if reason := e.withheld.Waiting(t.Context()); reason == nil || !strings.Contains(reason.Error(), "fork slow names") || !strings.Contains(reason.Error(), "coop lfs") {
		t.Errorf("Waiting = %v", reason)
	}
	assertSource(t, work, "kept.bin", localFixtureGit(t, host, "show", "HEAD:kept.bin")+"\n")
}

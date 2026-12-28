package forkspace

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGitObservationAndPinnedTransportNeverReconcileSource(t *testing.T) {
	for _, operation := range []string{"observe", "clone", "fetch"} {
		t.Run(operation, func(t *testing.T) {
			repo, _ := viewTestRepo(t)
			original := readOut(t, repo, "rev-parse", "HEAD")
			if _, err := viewRun(t, repo, "status", "--porcelain"); err != nil {
				t.Fatal(err)
			}
			view := gitViews[filepath.Join(repo, ".git")]
			// A newer cached HEAD would be copied back by the ordinary view.
			cached := filepath.Join(view.dir, "HEAD")
			if err := os.WriteFile(cached, original, 0o600); err != nil {
				t.Fatal(err)
			}
			future := time.Now().Add(time.Hour)
			if err := os.Chtimes(cached, future, future); err != nil {
				t.Fatal(err)
			}
			headPath, indexPath := filepath.Join(repo, ".git", "HEAD"), filepath.Join(repo, ".git", "index")
			head, _ := os.ReadFile(headPath)
			index, _ := os.ReadFile(indexPath)
			commit := strings.TrimSpace(string(original))
			switch operation {
			case "observe":
				out, err := ObserveGit(context.Background(), repo, "status", "--porcelain")
				if err != nil || len(out) != 0 {
					t.Fatalf("observation: %q, %v", out, err)
				}
			case "clone":
				if err := GitClonePinnedContext(context.Background(), repo, filepath.Join(t.TempDir(), "copy"), commit); err != nil {
					t.Fatal(err)
				}
			case "fetch":
				dst, _ := viewTestRepo(t)
				if err := GitFetchPinnedContext(context.Background(), repo, dst, commit); err != nil {
					t.Fatal(err)
				}
			}
			gotHead, _ := os.ReadFile(headPath)
			gotIndex, _ := os.ReadFile(indexPath)
			if !bytes.Equal(head, gotHead) || !bytes.Equal(index, gotIndex) {
				t.Fatal("observation/transport changed source HEAD or index")
			}
		})
	}
}

func TestObservedCheckoutConvertsNativeEOLWithoutExecutingDrivers(t *testing.T) {
	repo, run := viewTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("tracked.txt text eol=crlf filter=audit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".gitattributes")
	run("commit", "-qm", "trusted conversion")
	object := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD:tracked.txt")))
	marker := filepath.Join(t.TempDir(), "executed")
	script := filepath.Join(repo, "driver.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf invoked > '"+marker+"'\ncat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run("config", "filter.audit.smudge", script)
	run("config", "filter.audit.required", "true")
	before := readOut(t, repo, "ls-files", "--stage")
	var converted bytes.Buffer
	if err := ObserveCheckoutBlob(t.Context(), repo, object, "tracked.txt", &converted); err != nil || converted.String() != "before\r\n" {
		t.Fatalf("native conversion: %q %v", converted.String(), err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("observation executed an external driver: %v", err)
	}
	if after := readOut(t, repo, "ls-files", "--stage"); !bytes.Equal(before, after) {
		t.Fatal("checkout observation mutated index")
	}
	// Exact same command against the native config proves the planted driver works.
	run("cat-file", "--filters", "--path=tracked.txt", object)
	if data, err := os.ReadFile(marker); err != nil || string(data) != "invoked" {
		t.Fatalf("driver positive control failed: %q %v", data, err)
	}
}

func TestObservedCheckoutProjectsOnlySafeTrustedIncludedSettings(t *testing.T) {
	repo, run := viewTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("tracked.txt text filter=audit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".gitattributes")
	run("commit", "-qm", "native text")
	object := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD:tracked.txt")))
	marker := filepath.Join(t.TempDir(), "executed")
	script := filepath.Join(repo, "driver.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf invoked > '"+marker+"'\ncat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	included := filepath.Join(t.TempDir(), "trusted-include")
	run("config", "--file", included, "core.autocrlf", "true")
	run("config", "--file", included, "filter.audit.smudge", script)
	run("config", "--file", included, "filter.audit.required", "true")
	run("config", "--file", os.Getenv("GIT_CONFIG_GLOBAL"), "include.path", included)
	before := readOut(t, repo, "ls-files", "--stage")
	var converted bytes.Buffer
	if err := ObserveCheckoutBlob(t.Context(), repo, object, "tracked.txt", &converted); err != nil || converted.String() != "before\r\n" {
		t.Fatalf("safe included data conversion: %q %v", converted.String(), err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("included trusted executable config entered sterile observation: %v", err)
	}
	if after := readOut(t, repo, "ls-files", "--stage"); !bytes.Equal(before, after) {
		t.Fatal("trusted-setting projection mutated parent index")
	}
	run("-c", "include.path="+included, "cat-file", "--filters", "--path=tracked.txt", object)
	if data, err := os.ReadFile(marker); err != nil || string(data) != "invoked" {
		t.Fatalf("trusted included driver positive control: %q %v", data, err)
	}
}

func TestObservedCheckoutHandlesTrustedSettingFailuresAndPrecedence(t *testing.T) {
	for _, kind := range []string{"system", "global-override", "repository-include", "no-system", "invalid-value", "malformed", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			repo, run := viewTestRepo(t)
			run("config", "--file", os.Getenv("GIT_CONFIG_SYSTEM"), "core.autocrlf", "true")
			object := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD:tracked.txt")))
			ctx := t.Context()
			want, failure := "before\r\n", false
			switch kind {
			case "global-override":
				run("config", "--file", os.Getenv("GIT_CONFIG_GLOBAL"), "core.autocrlf", "false")
				want = "before\n"
			case "repository-include":
				// An include condition on the git dir matches the real repository, not the snapshot.
				included := filepath.Join(t.TempDir(), "repository-include")
				run("config", "--file", included, "core.autocrlf", "false")
				run("config", "--file", os.Getenv("GIT_CONFIG_GLOBAL"), "includeIf.gitdir:"+repo+"/.path", included)
				want = "before\n"
			case "no-system":
				t.Setenv("GIT_CONFIG_NOSYSTEM", "true")
				want = "before\n"
			case "invalid-value":
				run("config", "--file", os.Getenv("GIT_CONFIG_GLOBAL"), "core.eol", "invalid")
				failure = true
			case "malformed":
				if err := os.WriteFile(os.Getenv("GIT_CONFIG_GLOBAL"), []byte("[malformed\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				failure = true
			case "cancelled":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx, failure = cancelled, true
			}
			var converted bytes.Buffer
			err := ObserveCheckoutBlob(ctx, repo, object, "tracked.txt", &converted)
			if failure {
				if err == nil {
					t.Fatal("uncertain trusted config silently ignored")
				}
				if kind == "cancelled" && !errors.Is(err, context.Canceled) {
					t.Fatal("cancellation lost", err)
				}
			} else if err != nil || converted.String() != want {
				t.Fatalf("safe native precedence: %q want %q %v", converted.String(), want, err)
			}
		})
	}
}

// The checkout settings are read for the git dir Coop resolved, never one git finds by searching:
// when git refuses the repository's own HEAD, a search climbs into the folder around it, which a
// box can make a repository with a FIFO at HEAD.
func TestObservedCheckoutNeverSearchesAboveItsRepository(t *testing.T) {
	repo, _ := viewTestRepo(t)
	object := strings.TrimSpace(string(readOut(t, repo, "rev-parse", "HEAD:tracked.txt")))
	nested := filepath.Join(fifoHeadRepo(t), "nested")
	if err := os.Rename(repo, nested); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, ".git", "HEAD"), []byte("not a ref\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Git refuses the snapshot's copy of that HEAD too, so the observation fails; it must fail fast.
	_ = returnsWithin(t, "a checkout observation of a repository inside a box repository", func() error {
		return ObserveCheckoutBlob(t.Context(), nested, object, "tracked.txt", io.Discard)
	})
}

func TestReviewBaseTracksSparseSettingsInLinkedCheckout(t *testing.T) {
	_, run := viewTestRepo(t)
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(temp, "linked")
	run("worktree", "add", "--detach", work, "HEAD")
	read := func() string {
		t.Helper()
		got, err := ObserveReviewBase(t.Context(), work, []string{"tracked.txt"}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	base := read()
	run("config", "user.name", "New Name")
	if base != read() {
		t.Fatal("identity invalidated review")
	}
	for _, key := range []string{"extensions.worktreeConfig", "core.sparseCheckout", "core.sparseCheckoutCone", "index.sparse"} {
		run("config", key, "true")
		next := read()
		if base == next {
			t.Fatal(key)
		}
		base = next
	}
	run("-C", work, "config", "--worktree", "core.sparseCheckoutCone", "false")
	if base == read() {
		t.Fatal("missed per-worktree change")
	}
}

func TestReviewBaseTracksLinkedConfig(t *testing.T) {
	repo, _ := viewTestRepo(t)
	read := func(value string) string {
		t.Helper()
		got, err := ObserveReviewBase(t.Context(), repo, []string{"tracked.txt"}, []byte("[core]\n\tsparseCheckout"+value+"\n"), false)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if read("") == read(" =") {
		t.Fatal("bare boolean matched explicitly empty value")
	}
}

func TestGitPublicationUsesOnlyTheCurrentWorktree(t *testing.T) {
	repo, run := viewTestRepo(t)
	work := filepath.Join(t.TempDir(), "linked")
	run("worktree", "add", "--detach", work, "HEAD")
	dir, _, err := gitDirsOf(work)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer", "BISECT_START", "index.lock"} {
		t.Run(name, func(t *testing.T) {
			marker := filepath.Join(dir, name)
			if err := os.Symlink("missing", marker); err != nil {
				t.Fatal(err)
			}
			if err := CheckGitPublication(work); err == nil {
				t.Fatalf("ignored %s", name)
			}
			if err := CheckGitPublication(repo); err != nil {
				t.Fatalf("blocked sibling: %v", err)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if err := CheckGitPublication(work); err != nil {
				t.Fatalf("did not resume: %v", err)
			}
		})
	}
}

func TestReviewBaseTracksIntentBeforeFirstCommit(t *testing.T) {
	repo, git := viewTestRepo(t)
	git("switch", "--orphan", "new")
	for _, p := range []string{"one", "two"} {
		if err := os.WriteFile(filepath.Join(repo, p), nil, 0600); err != nil {
			t.Fatal(err)
		}
		git("add", "-N", "--", p)
	}
	read := func() string {
		t.Helper()
		got, err := ObserveReviewBase(t.Context(), repo, []string{"one"}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	initial := read()
	git("add", "two")
	if read() != initial {
		t.Fatal("staging an unrelated file invalidated the review")
	}
	git("add", "one")
	if read() == initial {
		t.Fatal("missed the change from intent to a staged empty file")
	}
}

func TestReviewBaseFollowsOperationInOneWorktree(t *testing.T) {
	repo, run := viewTestRepo(t)
	work := filepath.Join(t.TempDir(), "work")
	run("worktree", "add", "--detach", work, "HEAD")
	dir, _, err := gitDirsOf(work)
	if err != nil {
		t.Fatal(err)
	}
	read := func(repo string) string {
		t.Helper()
		got, err := ObserveReviewBase(t.Context(), repo, []string{"tracked.txt"}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	main, base := read(repo), read(work)
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge/git-rebase-todo", "rebase-apply/next", "sequencer/todo", "BISECT_START",
		"rebase-merge/author-script", "rebase-merge/strategy_opts", "rebase-merge/update-refs", "rebase-merge/autostash",
		"rebase-apply/abort-safety", "rebase-apply/author-script", "rebase-apply/autostash"} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(filepath.Join(dir, strings.Split(name, "/")[0]))
			last := base
			for _, data := range []string{"one", "two"} {
				if err := os.WriteFile(file, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				got := read(work)
				if got == last || got != read(work) || main != read(repo) {
					t.Fatal("approval did not follow just the active worktree")
				}
				last = got
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("missing", file); err != nil {
				t.Fatal(err)
			}
			if _, err := ObserveReviewBase(t.Context(), work, []string{"tracked.txt"}, nil, false); err == nil {
				t.Fatal("accepted linked operation state")
			}
		})
	}
	if read(work) != base {
		t.Fatal("ending the operation changed the base")
	}
}

func TestReviewOperationBindsOnlyActiveCompanions(t *testing.T) {
	for marker, companions := range map[string][]string{
		"rebase-merge/head-name": {"MERGE_MSG", "REBASE_HEAD"},
		"rebase-apply/next":      {"MERGE_MSG", "REBASE_HEAD"},
		"MERGE_HEAD":             {"MERGE_MSG", "MERGE_AUTOSTASH", "MERGE_MODE"},
		"CHERRY_PICK_HEAD":       {"MERGE_MSG"},
		"REVERT_HEAD":            {"MERGE_MSG"},
	} {
		t.Run(marker, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			read := func() string {
				t.Helper()
				digest, err := reviewOperation(dir)
				if err != nil {
					t.Fatal(err)
				}
				return string(digest)
			}
			for _, name := range companions {
				write(name, "initial")
			}
			if read() != "" {
				t.Fatal("a leftover message started an operation")
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, marker)), 0700); err != nil {
				t.Fatal(err)
			}
			write(marker, "commit")
			for _, name := range companions {
				last := read()
				write(name, strings.Repeat("x", gitRebaseTodoLimit+1))
				if got := read(); got == last || got != read() {
					t.Fatalf("%s did not update the active decision", name)
				}
				file := filepath.Join(dir, name)
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("missing", file); err != nil {
					t.Fatal(err)
				}
				if _, err := reviewOperation(dir); err == nil {
					t.Fatalf("accepted a link at %s", name)
				}
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestReviewStatusSeesEditsBehindIndexHints(t *testing.T) {
	for _, split := range []bool{false, true} {
		repo, git := viewTestRepo(t)
		names := []string{"tracked.txt", "skip\nname", "-both", "sparse", "staged"}
		put := func(name, body string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range names {
			put(name, "original")
		}
		git("add", "-A")
		git("commit", "-qm", "base for flags")
		put("staged", "staged version")
		git("add", "staged")
		git("update-index", "--skip-worktree", "--", names[1], names[2], "sparse")
		git("update-index", "--assume-unchanged", "--", names[0], names[2], "staged")
		if split {
			git("update-index", "--split-index")
		}
		if err := os.Remove(filepath.Join(repo, "sparse")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{names[0], names[1], names[2], "staged"} {
			put(name, "local version")
		}
		ctx := t.Context()
		before, err := IndexGeneration(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		cmd, cleanup, err := StatusSnapshotCommand(ctx, repo, IndependentGitEnv())
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.Output()
		cleanup()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if bytes.Contains(out, []byte(" "+name+"\x00")) != (name != "sparse") {
				t.Errorf("split %v, incorrect status for %q in %q", split, name, out)
			}
		}
		if !bytes.Contains(out, []byte("1 MM ")) {
			t.Errorf("lost staged/working distinction: %q", out)
		}
		if after, err := IndexGeneration(ctx, repo); err != nil || before != after {
			t.Fatalf("changed real index, split %v: %v", split, err)
		}
	}
}

func TestReviewStatusPreservesConeSparseIndex(t *testing.T) {
	repo, git := viewTestRepo(t)
	for _, dir := range []string{"visible", "hidden", "replaced"} {
		if err := os.Mkdir(filepath.Join(repo, dir), 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Makefile", "index"} {
			if err := os.WriteFile(filepath.Join(repo, dir, name), []byte("base"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	git("add", "-A")
	git("commit", "-qm", "cone")
	git("sparse-checkout", "set", "--cone", "--sparse-index", "visible")
	if got := readOut(t, repo, "ls-files", "--sparse"); !bytes.Contains(got, []byte("hidden/\n")) {
		t.Fatalf("fixture was not sparse: %q", got)
	}
	git("update-index", "--assume-unchanged", "visible/Makefile")
	if err := os.Mkdir(filepath.Join(repo, "hidden"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"replaced", "hidden/Makefile", "visible/Makefile"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("edit for review"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before, err := IndexGeneration(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	cmd, cleanup, err := StatusSnapshotCommand(t.Context(), repo, IndependentGitEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	out, err := cmd.Output()
	if err != nil || !bytes.Contains(out, []byte(" visible/Makefile\x00")) || !bytes.Contains(out, []byte(" hidden/Makefile\x00")) ||
		bytes.Contains(out, []byte("/index\x00")) || bytes.Contains(out, []byte("replaced/Makefile")) {
		t.Fatalf("reviewed sparse paths = %q, %v", out, err)
	}
	if after, err := IndexGeneration(t.Context(), repo); err != nil || before != after {
		t.Fatalf("changed sparse index: %v", err)
	}
}

func TestReviewStatusKeepsOriginalIndexTime(t *testing.T) {
	repo, git := viewTestRepo(t)
	git("update-index", "--assume-unchanged", "tracked.txt")
	// A delayed private copy must not turn an entry that Git would
	// double-check into a cache hit on a seconds-resolution filesystem.
	original := time.Now().Add(-time.Minute).Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(repo, ".git/index"), original, original); err != nil {
		t.Fatal(err)
	}
	cmd, cleanup, err := StatusSnapshotCommand(t.Context(), repo, IndependentGitEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var path string
	for _, item := range cmd.Env {
		if value, ok := strings.CutPrefix(item, "GIT_INDEX_FILE="); ok {
			path = value
		}
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.ModTime().After(original) {
		t.Fatal("the private copy advanced Git's cutoff for same-size edits")
	}
}

func TestPendingBranchRebase(t *testing.T) {
	for _, backend := range []string{"rebase-apply", "rebase-merge"} {
		t.Run(backend, func(t *testing.T) {
			repo, _ := viewTestRepo(t)
			check := func(pending, refuse bool) {
				t.Helper()
				got, err := PendingBranchRebase(repo, "main")
				if got != pending || (err != nil) != refuse {
					t.Fatalf("pending = %v, error = %v", got, err)
				}
			}
			check(false, false)
			dir := filepath.Join(repo, ".git", backend)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(path, data string) {
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			check(false, true)
			head := filepath.Join(dir, "head-name")
			write(head, "refs/heads/topic\n")
			check(false, true)
			write(head, "refs/heads/main\n")
			check(true, false)
			lock := filepath.Join(repo, ".git", "index.lock")
			write(lock, "")
			check(false, true)
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if backend == "rebase-apply" {
				write(filepath.Join(dir, "applying"), "")
				check(false, true)
			}
			if err := os.Remove(head); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../HEAD", head); err != nil {
				t.Fatal(err)
			}
			check(false, true)
		})
	}
}

func TestSourceIndexChangeBeforeFirstCommit(t *testing.T) {
	repo, git := viewTestRepo(t)
	git("switch", "--orphan", "new")
	if err := os.WriteFile(filepath.Join(repo, "empty"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "-N", "empty")
	ctx := t.Context()
	before, initial, err := ObserveSourceIndex(ctx, repo)
	if err != nil || initial.Checkout == "" || len(initial.Staged) != 1 {
		t.Fatalf("intent: %+v, %v", initial, err)
	}
	if now, index, err := ObserveSourceIndexChange(ctx, repo, before, ""); err != nil || now != before || index.Checkout != "" {
		t.Fatalf("unchanged: %q %+v, %v", now, index, err)
	}
	git("add", "empty")
	after, changed, err := ObserveSourceIndexChange(ctx, repo, before, "")
	if err != nil || after == before || changed.Checkout != initial.Checkout || len(changed.Staged) != 1 || changed.Staged[0] != "empty" {
		t.Fatalf("staged: %q %+v, %v", after, changed, err)
	}
	if got, err := ObserveSourceBase(ctx, repo); err != nil || got != after {
		t.Fatalf("transfer fingerprint: %q, %v", got, err)
	}
}

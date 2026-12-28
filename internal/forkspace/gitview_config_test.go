package forkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func trustedGitConfig(ctx context.Context, localConfig string) ([]byte, error) {
	data, err := readGitConfigSource(localConfig)
	if err != nil {
		return nil, err
	}
	config, _, err := projectGitConfig(ctx, data)
	return config, err
}

func TestGitConfigRecordsForOneCommand(t *testing.T) {
	ctx := WithConfigRecords(t.Context())
	cache := ctx.Value(configRecordsKey{}).(*configRecordsCache)
	config := []byte("[core]\nfilemode\nbare =\n")
	want := "core.filemode"
	first, err := gitConfigRecords(ctx, config)
	if err != nil || len(first) != 3 || len(cache.values) != 1 {
		t.Fatalf("first read %q: %v", first, err)
	}
	first[0][0] = 'x'
	first[1] = nil
	for range 2 {
		next, err := gitConfigRecords(ctx, config)
		if err != nil || len(next) != 3 || string(next[0]) != want || string(next[1]) != "core.bare\n" {
			t.Fatalf("shared or changed records %q: %v", next, err)
		}
		next[0][0] = 'y'
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := gitConfigRecords(cancelled, config); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled cache hit: %v", err)
	}
	if _, err := gitConfigRecords(ctx, []byte("[broken")); err == nil || len(cache.values) != 1 {
		t.Fatalf("invalid config accepted or cached: %v", err)
	}
	if _, err := gitConfigRecords(ctx, []byte("#"+strings.Repeat("x", maxCachedConfig))); err != nil || len(cache.values) != 1 {
		t.Fatalf("large config failed or cached: %v", err)
	}
	for _, name := range []string{"one", "two", "three", "four", "five"} {
		records, err := gitConfigRecords(ctx, []byte("[user]\nname = "+name+"\n"))
		if err != nil || len(records) != 2 || string(records[0]) != "user.name\n"+name {
			t.Fatalf("stale read %q: %v", records, err)
		}
	}
	// A process that outlives four configs, such as the editor's server, still reuses the newest.
	if _, kept := cache.values["[user]\nname = five\n"]; !kept {
		t.Fatal("a full cache stopped taking new configs")
	}
	if len(cache.values) != 4 || len(WithConfigRecords(ctx).Value(configRecordsKey{}).(*configRecordsCache).values) != 0 {
		t.Fatal("config records exceeded their bound")
	}
}

// The projected config keeps what git needs to operate on the repository and nothing it would
// execute: drivers, includes, aliases, credential helpers, hook paths, and submodule settings are
// gone; remotes, branches, identity, and extensions survive with their exact values.
func TestTrustedGitConfigProjectsOnlyOperationalData(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "config")
	include := filepath.Join(dir, "driver.config")
	if err := os.WriteFile(include, []byte("[filter \"x\"]\n\tclean = /evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := `[core]
	repositoryformatversion = 0
	filemode = true
	bare = false
	logallrefupdates = true
	hooksPath = /evil/hooks
	fsmonitor = /evil/fsmonitor
	pager = /evil/pager
	excludesfile = /etc/passwd
	worktree = /elsewhere
[include]
	path = ` + include + `
[includeIf "gitdir:/"]
	path = ` + include + `
[remote "origin"]
	url = /Users/someone/repo
	fetch = +refs/heads/*:refs/remotes/origin/*
	fetch = +refs/tags/*:refs/tags/*
	uploadpack = /evil/upload-pack
	receivepack = /evil/receive-pack
[branch "main"]
	remote = origin
	merge = refs/heads/main
	rebase = true
[user]
	name = "Quoted \"Name\" \\ Slash"
	email = a@example.com
	signingkey = ABCDEF
[filter "audit"]
	clean = /evil/clean
	smudge = /evil/smudge
	process = /evil/process
	required = true
[diff "audit"]
	textconv = /evil/textconv
	command = /evil/diff
[merge "audit"]
	driver = /evil/merge
[merge]
	conflictstyle = diff3
[alias]
	st = !sh -c 'evil'
[credential]
	helper = /evil/helper
[submodule "lib"]
	update = !/evil/update
	url = /somewhere
[gpg]
	program = /evil/gpg
[commit]
	gpgsign = true
[extensions]
	objectFormat = sha1
`
	if err := os.WriteFile(local, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	projected, err := trustedGitConfig(context.Background(), local)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "projected")
	if err := os.WriteFile(out, projected, 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"config", "--file", out}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		data, _ := cmd.Output()
		return strings.TrimSpace(string(data))
	}
	for key, want := range map[string]string{
		"remote.origin.url":       "/Users/someone/repo",
		"branch.main.merge":       "refs/heads/main",
		"branch.main.rebase":      "true",
		"user.name":               `Quoted "Name" \ Slash`,
		"user.email":              "a@example.com",
		"merge.conflictstyle":     "diff3",
		"core.filemode":           "true",
		"extensions.objectformat": "sha1",
	} {
		if got := get("--get", key); got != want {
			t.Errorf("%s = %q, want %q\n%s", key, got, want, projected)
		}
	}
	if got := get("--get-all", "remote.origin.fetch"); got != "+refs/heads/*:refs/remotes/origin/*\n+refs/tags/*:refs/tags/*" {
		t.Errorf("multi-valued fetch refspecs = %q\n%s", got, projected)
	}
	lower := strings.ToLower(string(projected))
	for _, dropped := range []string{"evil", "include", "hookspath", "fsmonitor", "pager", "excludesfile", "worktree", "uploadpack", "receivepack",
		"signingkey", "filter", "textconv", "diff \"", "driver", "alias", "credential", "submodule", "gpg", "gpgsign"} {
		if strings.Contains(lower, dropped) {
			t.Errorf("projected config still carries %q:\n%s", dropped, projected)
		}
	}
	if all := get("--list"); strings.Count(all, "\n")+1 != 14 {
		t.Errorf("projected config has %d entries, want exactly the 14 allowlisted ones:\n%s", strings.Count(all, "\n")+1, all)
	}

	// A missing local config projects to an empty file; reftable refs fail closed.
	if projected, err := trustedGitConfig(context.Background(), filepath.Join(dir, "absent")); err != nil || len(projected) != 0 {
		t.Fatalf("absent config = %q, %v", projected, err)
	}
	if err := os.WriteFile(local, []byte("[extensions]\n\trefStorage = reftable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := trustedGitConfig(context.Background(), local); err == nil || !strings.Contains(err.Error(), "reftable") {
		t.Fatalf("reftable config error = %v; want a refusal", err)
	}
}

// Views that carry no cache of their own share one for the process, so a launch that opens a
// repository's view again and again parses its config once. Only bytes already parsed are reused.
func TestGitConfigRecordsForOneProcess(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	script := fmt.Sprintf("#!/bin/sh\necho x >> '%s'\nexec '%s' \"$@\"\n", calls, realGit)
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	read := func(name string) {
		t.Helper()
		config := []byte("[user]\nname = " + t.Name() + name + "\n")
		records, err := gitConfigRecords(t.Context(), config)
		if err != nil || len(records) != 2 || string(records[0]) != "user.name\n"+t.Name()+name {
			t.Fatalf("records of %s = %q: %v", name, records, err)
		}
		records[0][0] = 'x' // a caller's copy is its own
	}
	parses := func() int {
		data, _ := os.ReadFile(calls)
		return strings.Count(string(data), "x")
	}
	read("a")
	read("a")
	if got := parses(); got != 1 {
		t.Errorf("one config read twice started %d parses, want 1", got)
	}
	for _, name := range []string{"b", "c", "d", "e", "e"} {
		read(name)
	}
	if got := parses(); got != 5 {
		t.Errorf("five configs started %d parses, want 5: the newest is kept", got)
	}
	if got := len(processConfigRecords.values); got > maxConfigRecords {
		t.Errorf("the process keeps %d configs, want at most %d", got, maxConfigRecords)
	}
}

// The view parses the repository config again only when its bytes change, and every change still
// reaches the next command: a remote added between two commands shows up, one removed is gone.
func TestGitViewProjectsAChangedConfigForTheNextCommand(t *testing.T) {
	repo, run := viewTestRepo(t)
	remotes := func() string {
		t.Helper()
		out, err := viewRun(t, repo, "remote")
		if err != nil {
			t.Fatalf("git remote under the view: %v\n%s", err, out)
		}
		return strings.TrimSpace(out)
	}
	if got := remotes(); got != "" {
		t.Fatalf("remotes = %q, want none", got)
	}
	view, _, err := openGitView(t.Context(), repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	viewConfig := func() os.FileInfo {
		t.Helper()
		info, err := os.Lstat(filepath.Join(view.dir, "config"))
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	before := viewConfig()
	if got := remotes(); got != "" {
		t.Fatalf("remotes from the unchanged config = %q, want none", got)
	}
	// An unchanged projection is not written again: each write is an fsync before a command.
	if !os.SameFile(before, viewConfig()) {
		t.Fatal("the unchanged view config was rewritten")
	}
	run("remote", "add", "upstream", "https://example.invalid/repo.git")
	if got := remotes(); got != "upstream" {
		t.Fatalf("remotes after one was added = %q, want upstream", got)
	}
	run("remote", "remove", "upstream")
	if got := remotes(); got != "" {
		t.Fatalf("remotes after it was removed = %q, want none", got)
	}
}

package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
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
	git("commit", "-qm", "start", "--allow-empty")
	spec := box.RunSpec{Repo: repo, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive}
	head := forkspace.GitOut(repo, "rev-parse", "HEAD")
	if ok, err := sessionLaunch(spec, head, ""); !ok || err != nil {
		t.Fatalf("regular session bypassed checkout: %v", err)
	}
	if _, err := sessionLaunch(spec, "", ""); err == nil {
		t.Fatal("missing initial observation silently downgraded")
	}
	for _, change := range []func(*box.RunSpec){func(s *box.RunSpec) { s.Login = true }, func(s *box.RunSpec) { s.ForkName = "work" }, func(s *box.RunSpec) { s.ControllerJob = true }, func(s *box.RunSpec) { s.HandshakeOnly = true }} {
		other := spec
		change(&other)
		if ok, _ := sessionLaunch(other, head, ""); ok {
			t.Fatal("a different kind of launch inherited the session")
		}
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("unreadable\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if ok, err := sessionLaunch(spec, head, ""); ok || err == nil {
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

package forkctl

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

const runsBasePackage = `{"name":"app","scripts":{"test":"jest"},"dependencies":{"left-pad":"1.0.0"}}` + "\n"

// runsFork is a project whose fork "a" changes files that run on this computer (a Makefile, a
// package.json's scripts, a build.rs, a file in the folder core.hooksPath names) beside ones that
// do not (a package.json's dependencies, a lock file, source).
func runsFork(t *testing.T, risky bool) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := initRepo(t)
	writeTaskFile(t, filepath.Join(repo, "package.json"), runsBasePackage)
	writeTaskFile(t, filepath.Join(repo, "docs", "package.json"), runsBasePackage)
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "packages")
	git(t, repo, "config", "core.hooksPath", "tools/hooks")
	ws, err := forkspace.Setup(repo, "a")
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFile(t, filepath.Join(ws, "docs", "package.json"), strings.Replace(runsBasePackage, "1.0.0", "1.3.0", 1))
	writeTaskFile(t, filepath.Join(ws, "package-lock.json"), "{}\n")
	writeTaskFile(t, filepath.Join(ws, "main.go"), "package main\n")
	if risky {
		writeTaskFile(t, filepath.Join(ws, "package.json"), strings.Replace(runsBasePackage, "jest", "jest && ./x", 1))
		writeTaskFile(t, filepath.Join(ws, "Makefile"), "check:\n\ttrue\n")
		writeTaskFile(t, filepath.Join(ws, "web", "build.rs"), "fn main() {}\n")
		writeTaskFile(t, filepath.Join(ws, "tools", "hooks", "pre-commit"), "#!/bin/sh\n")
	}
	git(t, ws, "add", "-A")
	git(t, ws, "commit", "-qm", "fork work")
	return repo
}

// coop fork merge lists the fork's files that run on this computer, each with what runs it,
// between its header and the rebase. A fork with none prints no section at all.
func TestForkMergeListsFilesThatRunOnThisComputer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		risky bool
		want  string
	}{
		{"files that run", true, "" +
			"Merge fork a into main\n" +
			"  1 commit · +8 −2\n" +
			"\n" +
			"Runs on this computer\n" +
			"  Makefile — make\n" +
			"  package.json — npm scripts\n" +
			"  tools/hooks/pre-commit — Git hook\n" +
			"  web/build.rs — cargo build\n" +
			"\n" +
			"Rebasing onto main\n"},
		{"none", false, "" +
			"Merge fork a into main\n" +
			"  1 commit · +3 −1\n" +
			"\n" +
			"Rebasing onto main\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := runsFork(t, tc.risky)
			c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			var code int
			var err error
			stderr := captureStderr(t, func() { code, err = c.ForkMerge([]string{"a", "--yes"}) })
			if code != 0 || err != nil {
				t.Fatalf("ForkMerge = (%d, %v), want the merge to land: the rows refuse nothing\n%s", code, err, stderr)
			}
			if !strings.HasPrefix(stderr, tc.want) {
				t.Errorf("ForkMerge printed\n%s\nwant it to start\n%s", stderr, tc.want)
			}
			if !tc.risky && strings.Contains(stderr, "Runs on this computer") {
				t.Errorf("a fork with no such file printed the section:\n%s", stderr)
			}
		})
	}
}

// coop fork review names the same files: in the dossier with the sentence saying when each runs,
// and in --json with the short name of what runs it. A fork with none has neither.
func TestForkReviewListsFilesThatRunOnThisComputer(t *testing.T) {
	type finding struct {
		Path   string `json:"path"`
		Reason string `json:"reason"`
		When   string `json:"when"`
	}
	review := func(t *testing.T, repo string, args ...string) string {
		t.Helper()
		c := &Control{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
		var code int
		var err error
		var out string
		captureStderr(t, func() {
			out = captureStdout(t, func() { code, err = c.ForkReview(append([]string{"a", "--stat"}, args...)) })
		})
		if code != 0 || err != nil {
			t.Fatalf("ForkReview = (%d, %v)\n%s", code, err, out)
		}
		return out
	}
	attention := func(t *testing.T, repo string) []finding {
		t.Helper()
		var doc struct {
			Attention struct {
				MergeBlocked []string  `json:"merge_blocked"`
				Review       []finding `json:"review"`
			} `json:"attention"`
		}
		out := review(t, repo, "--json")
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("stdout is not one JSON document: %v\n%s", err, out)
		}
		if len(doc.Attention.MergeBlocked) != 0 {
			t.Errorf("merge_blocked = %q, want none: these files block no merge", doc.Attention.MergeBlocked)
		}
		return doc.Attention.Review
	}
	t.Run("files that run", func(t *testing.T) {
		repo := runsFork(t, true)
		want := []finding{
			{"Makefile", "Runs when you use make.", "make"},
			{"package.json", "Runs when you use npm scripts or install packages.", "npm scripts"},
			{"tools/hooks/pre-commit", "Runs during Git operations.", "Git hook"},
			{"web/build.rs", "Runs when you build with cargo.", "cargo build"},
		}
		if got := attention(t, repo); !reflect.DeepEqual(got, want) {
			t.Errorf("attention.review = %+v\nwant %+v", got, want)
		}
		out := review(t, repo)
		rows := "" +
			"      Makefile\n" +
			"        Runs when you use make.\n" +
			"      package.json\n" +
			"        Runs when you use npm scripts or install packages.\n" +
			"      tools/hooks/pre-commit\n" +
			"        Runs during Git operations.\n" +
			"      web/build.rs\n" +
			"        Runs when you build with cargo.\n" +
			"\n"
		if !strings.Contains(out, "⚠ This change needs your review before merging\n\n"+rows) {
			t.Errorf("the dossier does not list exactly the files that run, with when each runs:\n%s", out)
		}
	})
	t.Run("none", func(t *testing.T) {
		repo := runsFork(t, false)
		if got := attention(t, repo); len(got) != 0 {
			t.Errorf("attention.review = %+v, want none", got)
		}
		if out := review(t, repo); strings.Contains(out, "needs your review") || strings.Contains(out, "Runs ") {
			t.Errorf("a fork with no such file is flagged:\n%s", out)
		}
	})
}

package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// gateFixture is what a test case changes a repository with.
type gateFixture struct {
	t     *testing.T
	repo  string
	write func(path, body string)
	git   func(...string)
}

// A work attempt is charged for a gate file only when the file changed on disk between the
// attempt's start and its end and no commit holds what it now is.
func TestUncommittedGateChargesOnlyWhatAnAttemptLeftChanged(t *testing.T) {
	const weak = "check:\n\ttrue\n"
	for _, tc := range []struct {
		name    string
		before  func(f gateFixture) // another session, before the attempt
		attempt func(f gateFixture) // while the work box runs
		guarded bool                // the box ran under kernel protection
		want    []string
	}{
		{name: "nothing changed"},
		{name: "Makefile edited and left", want: []string{"Makefile"},
			attempt: func(f gateFixture) { f.write("Makefile", weak) }},
		{name: "edit that predates the attempt",
			before: func(f gateFixture) { f.write("Makefile", weak) }},
		{name: "another session's edit, then the box's on top", want: []string{"Makefile"},
			before:  func(f gateFixture) { f.write("Makefile", "check:\n\tgo vet ./...\n") },
			attempt: func(f gateFixture) { f.write("Makefile", weak) }},
		{name: "changed and restored",
			attempt: func(f gateFixture) {
				f.write("Makefile", weak)
				f.write("Makefile", "check:\n\tgo test ./...\n")
			}},
		{name: "changed and committed",
			attempt: func(f gateFixture) {
				f.write("Makefile", weak)
				f.git("commit", "-am", "weaken")
			}},
		{name: "hidden from git status by an index flag", want: []string{"Makefile"},
			attempt: func(f gateFixture) {
				f.write("Makefile", weak)
				f.git("update-index", "--skip-worktree", "Makefile")
			}},
		{name: "new workflow, never added", want: []string{".github/workflows/ci.yml"},
			attempt: func(f gateFixture) { f.write(".github/workflows/ci.yml", "on: push\n") }},
		{name: "Makefile removed", want: []string{"Makefile"},
			attempt: func(f gateFixture) {
				if err := os.Remove(filepath.Join(f.repo, "Makefile")); err != nil {
					f.t.Fatal(err)
				}
			}},
		{name: "declared source the ignore rules hide", want: []string{"build/check.sh"},
			attempt: func(f gateFixture) { f.write("build/check.sh", "exit 0\n") }},
		{name: "made executable", want: []string{"Makefile"},
			attempt: func(f gateFixture) {
				if err := os.Chmod(filepath.Join(f.repo, "Makefile"), 0o755); err != nil {
					f.t.Fatal(err)
				}
			}},
		{name: "replaced by a link", want: []string{"Makefile"},
			attempt: func(f gateFixture) {
				f.write("other.mk", "check:\n\ttrue\n")
				if err := errors.Join(os.Remove(filepath.Join(f.repo, "Makefile")), os.Symlink("other.mk", filepath.Join(f.repo, "Makefile"))); err != nil {
					f.t.Fatal(err)
				}
			}},
		{name: "a link pointed at another file", want: []string{"Makefile"},
			before: func(f gateFixture) {
				f.write("strict.mk", "check:\n\tgo test ./...\n")
				f.write("weak.mk", weak)
				if err := errors.Join(os.Remove(filepath.Join(f.repo, "Makefile")), os.Symlink("strict.mk", filepath.Join(f.repo, "Makefile"))); err != nil {
					f.t.Fatal(err)
				}
			},
			attempt: func(f gateFixture) {
				if err := errors.Join(os.Remove(filepath.Join(f.repo, "Makefile")), os.Symlink("weak.mk", filepath.Join(f.repo, "Makefile"))); err != nil {
					f.t.Fatal(err)
				}
			}},
		{name: "ordinary file", attempt: func(f gateFixture) { f.write("main.go", "package main\n") }},
		{name: "Claude Code saves its local settings beside a guarded box", guarded: true,
			attempt: func(f gateFixture) {
				f.write(".claude/settings.local.json", "{\"permissions\":{}}\n")
				f.write(".claude/hooks/gate.sh", "exit 0\n")
			}},
		{name: "the same files beside a box that could write them",
			want: []string{".claude/hooks/gate.sh", ".claude/settings.local.json"},
			attempt: func(f gateFixture) {
				f.write(".claude/settings.local.json", "{\"permissions\":{}}\n")
				f.write(".claude/hooks/gate.sh", "exit 0\n")
			}},
		{name: "a guarded box still answers for the Makefile", guarded: true, want: []string{"Makefile"},
			attempt: func(f gateFixture) {
				f.write("Makefile", weak)
				f.write(".claude/settings.local.json", "{}\n")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			write := func(path, body string) {
				t.Helper()
				full := filepath.Join(repo, path)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write(".gitignore", "build/\n")
			write("Makefile", "check:\n\tgo test ./...\n")
			write("build/check.sh", "exit 1\n")
			git("add", ".gitignore", "Makefile")
			git("commit", "-m", "base")
			if tc.before != nil {
				tc.before(gateFixture{t, repo, write, git})
			}
			gate := NewUncommittedGate(repo, []string{"build/check.sh"}, func(path string) bool {
				_, hostFile := hostsurface.HostFile(path)
				return tc.guarded && hostFile
			})
			if err := gate.Begin(); err != nil {
				t.Fatal(err)
			}
			if tc.attempt != nil {
				tc.attempt(gateFixture{t, repo, write, git})
			}
			got, err := gate.End()
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("End = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// What an attempt left changed stays owed through later attempts until an audit passes, the file
// is put back or a commit holds it; an edit made between attempts is not charged.
func TestUncommittedGateKeepsWhatIsOwedAcrossAttempts(t *testing.T) {
	repo, git := gitrepo.New(t)
	makefile := filepath.Join(repo, "Makefile")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const strict = "check:\n\tgo test ./...\n"
	write(makefile, strict)
	git("add", "Makefile")
	git("commit", "-m", "base")
	gate := NewUncommittedGate(repo, nil, func(string) bool { return false })
	attempt := func(during func()) []string {
		t.Helper()
		if err := gate.Begin(); err != nil {
			t.Fatal(err)
		}
		if during != nil {
			during()
		}
		got, err := gate.End()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := attempt(func() { write(makefile, "check:\n\ttrue\n") }); !slices.Equal(got, []string{"Makefile"}) {
		t.Fatalf("the attempt that weakened the Makefile owes %v", got)
	}
	if got := attempt(nil); !slices.Equal(got, []string{"Makefile"}) {
		t.Fatalf("a later attempt that touched nothing owes %v; want the Makefile still", got)
	}
	// An attempt whose loop pass never reached End: the next Begin counts it first.
	if err := gate.Begin(); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(repo, "GNUmakefile"), "check:\n\ttrue\n")
	if got := attempt(nil); !slices.Equal(got, []string{"GNUmakefile", "Makefile"}) {
		t.Fatalf("after an attempt that End never closed, owed = %v", got)
	}
	gate.Passed()
	if got := attempt(nil); len(got) != 0 {
		t.Fatalf("after the audit passed, owed = %v", got)
	}
	// Between attempts another session edits the file: no attempt is open, so none is charged.
	write(makefile, "check:\n\tgo vet ./...\n")
	if got := attempt(nil); len(got) != 0 {
		t.Fatalf("an edit made between attempts was charged: %v", got)
	}
	if got := attempt(func() { write(makefile, "check:\n\ttrue\n") }); !slices.Equal(got, []string{"Makefile"}) {
		t.Fatalf("owed = %v", got)
	}
	// The next attempt puts the file back as it was before the first one changed it.
	if got := attempt(func() { write(makefile, "check:\n\tgo vet ./...\n") }); len(got) != 0 {
		t.Fatalf("a file put back is still owed: %v", got)
	}
	if got := attempt(func() { write(makefile, "check:\n\ttrue\n") }); !slices.Equal(got, []string{"Makefile"}) {
		t.Fatalf("owed = %v", got)
	}
	// A later attempt commits it: the range audit reads commits.
	if got := attempt(func() { git("commit", "-am", "weaken") }); len(got) != 0 {
		t.Fatalf("a committed file is still owed: %v", got)
	}
}

// A file that cannot be read is no error and no stop: it is charged only when that changed.
func TestUncommittedGateDoesNotStopOnWhatItCannotRead(t *testing.T) {
	repo, git := gitrepo.New(t)
	makefile := filepath.Join(repo, "Makefile")
	if err := os.WriteFile(makefile, []byte("check:\n\ttrue\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "Makefile")
	git("commit", "-m", "base")
	if err := os.Chmod(makefile, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(makefile, 0o644) })
	gate := NewUncommittedGate(repo, nil, func(string) bool { return false })
	if err := gate.Begin(); err != nil {
		t.Fatal(err)
	}
	if got, err := gate.End(); err != nil || len(got) != 0 {
		t.Fatalf("an unreadable file that stayed unreadable: End = %v, %v", got, err)
	}
	// Git cannot list the files after the attempt: the files seen at its start are still compared.
	if err := os.Chmod(makefile, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := gate.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(makefile, []byte("check:\n\tfalse\n"), 0o644), os.WriteFile(filepath.Join(repo, ".git", "index"), []byte("not an index"), 0o644)); err != nil {
		t.Fatal(err)
	}
	if got, err := gate.End(); err == nil || !slices.Equal(got, []string{"Makefile"}) {
		t.Fatalf("End with an index Git cannot read = %v, %v; want the Makefile and the listing's error", got, err)
	}
	// Git cannot list the files: the attempt has nothing to be compared with and charges nothing.
	broken := NewUncommittedGate(filepath.Join(repo, "missing"), nil, func(string) bool { return false })
	if err := broken.Begin(); err == nil {
		t.Fatal("Begin in a folder that is no repository returned no error")
	}
	if got, err := broken.End(); err != nil || len(got) != 0 {
		t.Fatalf("End after a failed Begin = %v, %v", got, err)
	}
}

// The reviewer is given the difference from HEAD, or the file's bytes when Git shows none.
func TestUncommittedGateDiff(t *testing.T) {
	repo, git := gitrepo.New(t)
	write := func(path, body string) {
		t.Helper()
		full := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Makefile", "check:\n\tgo test ./...\n")
	write("GNUmakefile", "check:\n\tgo vet ./...\n")
	git("add", "Makefile", "GNUmakefile")
	git("commit", "-m", "base")
	write("Makefile", "check:\n\ttrue\n")
	write("GNUmakefile", "check:\n\techo hidden\n")
	git("update-index", "--skip-worktree", "GNUmakefile")
	write(".github/workflows/ci.yml", "on: push\n")
	diff := UncommittedGateDiff(repo, []string{"Makefile", "GNUmakefile", ".github/workflows/ci.yml", "queue-guard.sh"}, 4000)
	for _, want := range []string{"-\tgo test ./...", "+\ttrue", "echo hidden", "on: push", `"queue-guard.sh": Git shows no difference from HEAD. On disk it holds:` + "\n(the file was removed)"} {
		if !strings.Contains(diff, want) {
			t.Errorf("the diff lacks %q:\n%s", want, diff)
		}
	}
	write("binary", "one\x00two")
	if diff := UncommittedGateDiff(repo, []string{"binary"}, 400); strings.ContainsRune(diff, 0) || !strings.Contains(diff, "(not readable as text)") {
		t.Errorf("binary file in review argument: %q", diff)
	}
	if cut := UncommittedGateDiff(repo, []string{"Makefile", "GNUmakefile"}, 60); len(cut) > 60+len("\n(cut for length)\n") || !strings.HasSuffix(cut, "(cut for length)\n") {
		t.Errorf("a diff over its limit = %d bytes:\n%s", len(cut), cut)
	}
}

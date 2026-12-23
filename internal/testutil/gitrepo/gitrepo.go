// Package gitrepo makes the hermetic temp git repository that coop's git-touching tests run
// against. It is test infrastructure only.
//
// Hermetic means the repo answers to nothing outside itself: GIT_CONFIG_GLOBAL and
// GIT_CONFIG_SYSTEM are pinned at empty files, so the developer's own config — a signing key
// that pops pinentry, a commit template, an alias, a hooksPath — can never reach the commands
// the test runs, and the test behaves the same on a laptop and in CI. Nor does a fixture commit
// start git's automatic maintenance, which would keep writing in the repository after it returns.
package gitrepo

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// New returns a fresh initialized repository and a `git` runner bound to it that fails the test
// on a non-zero exit, so a test's setup commands read as the git commands they are.
func New(t *testing.T) (string, func(...string)) {
	t.Helper()
	repo := t.TempDir()
	// Pinned here, not through hermeticEnv: internal's TestHermeticGitTests reads the pins in the
	// function that runs git init.
	env := append(Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "noglobal"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "nosystem"))
	env = append(env, noMaintenance...)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	// The test deliberately ignores the developer's global config, including init.defaultBranch.
	// Pin HEAD explicitly so a distro whose compiled default is master creates the same fixture as
	// a laptop configured for main. symbolic-ref works on older supported Git versions too; unlike
	// `git init -b`, it does not raise the fixture's Git-version floor.
	run("symbolic-ref", "HEAD", "refs/heads/main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "T")
	return repo, run
}

// ShallowClone returns a clone of src holding only its last depth commits, as `git clone --depth`
// makes one, with its own shallow file, and a runner bound to it like New's.
func ShallowClone(t *testing.T, src string, depth int) (string, func(...string)) {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "shallow")
	env := hermeticEnv(t)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// file:// makes git transfer objects as it would from a server; a plain path ignores --depth.
	clone := exec.Command("git", "clone", "-q", "--depth", strconv.Itoa(depth), "file://"+src, repo)
	clone.Env = env
	if out, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("git clone --depth %d: %v\n%s", depth, err, out)
	}
	run("config", "user.email", "t@t")
	run("config", "user.name", "T")
	return repo, run
}

// PlantTransportPrograms writes into repo's own config a program for each setting a fetch in repo
// runs: remote.origin.uploadpack, core.gitProxy, core.askPass and credential.helper, as an agent
// can in a fork. Each program records its setting's name and fails. ran lists the settings whose
// program has run, so a test can show that a command a person is told to run starts none of them.
// Over a file:// or plain-path remote only remote.<name>.uploadpack can run: core.gitProxy serves
// git:// URLs, and core.askPass and credential.helper answer an HTTP server's challenge.
func PlantTransportPrograms(t *testing.T, repo string) (ran func() []string) {
	t.Helper()
	marks := t.TempDir()
	env := hermeticEnv(t)
	for _, key := range []string{"remote.origin.uploadpack", "core.gitProxy", "core.askPass", "credential.helper"} {
		program := filepath.Join(t.TempDir(), "planted")
		script := "#!/bin/sh\n: > '" + filepath.Join(marks, key) + "'\nexit 1\n"
		if err := os.WriteFile(program, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		value := program
		if key == "credential.helper" {
			value = "!" + program // a helper's value is a git-credential-<name> unless it starts a shell command
		}
		cmd := exec.Command("git", "-C", repo, "config", key, value)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %v\n%s", key, err, out)
		}
	}
	return func() []string {
		entries, err := os.ReadDir(marks)
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
}

// RunPrinted runs line, a command Coop printed for a person, through sh in dir, as a person pastes
// it, with the same hermetic Git config as New. It returns the command's output and exit error.
func RunPrinted(t *testing.T, dir, line string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", line)
	cmd.Dir, cmd.Env = dir, hermeticEnv(t)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// hermeticEnv is the environment every helper here runs Git with: empty global and system
// config, and no automatic maintenance.
func hermeticEnv(t *testing.T) []string {
	env := append(Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "noglobal"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "nosystem"))
	return append(env, noMaintenance...)
}

// localGitEnv is what `git rev-parse --local-env-vars` lists: the variables that tie a Git command
// to one repository.
var localGitEnv = []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
	"GIT_OBJECT_DIRECTORY", "GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_GRAFT_FILE", "GIT_INDEX_FILE",
	"GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE", "GIT_PREFIX", "GIT_INTERNAL_SUPER_PREFIX", "GIT_SHALLOW_FILE", "GIT_COMMON_DIR"}

// Environ is the process environment without the variables that tie Git to one repository. A test
// run started by Git itself, from a hook, `git bisect run` or `git rebase --exec`, inherits them,
// and a fixture's commands would then work in the developer's repository, not the fixture.
func Environ() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains(localGitEnv, name)
	})
}

// noMaintenance turns off the maintenance git starts after a commit, which since git 2.47 runs in
// the background and takes .git/objects/maintenance.lock while a test, or the committed seed, may
// be reading the repository.
var noMaintenance = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false"}

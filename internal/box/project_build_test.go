package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// gitProject is a Git repository with a box Dockerfile, under a Git config that is only the test's
// own: ignoredBuildPaths reads the ambient one, and a developer's excludes must not change what is
// selected.
func gitProject(t testing.TB, dockerfile string) (string, func(rel, body string)) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "build/\n")
	write(".agent/Dockerfile", dockerfile)
	write("main.go", "package main\n")
	cmd := exec.Command("git", "-C", repo, "init", "-q")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return repo, write
}

const reusableDockerfile = "ARG COOP_BASE_IMAGE\nFROM ${COOP_BASE_IMAGE}\nUSER root\nRUN echo layer > /opt/marker\nUSER node\nCOPY main.go /opt/main.go\n"

func TestFilteredProjectImageRequiresExplicitBuild(t *testing.T) {
	f, d := filteredFixture(t)
	derivedImageFixture(t, d)
	definition, _, _, err := lockedImageDefinition(agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"})
	if err != nil {
		t.Fatal(err)
	}
	d.images[definition.Tag] = d.images[fixtureLockedImage]
	repo, _ := gitProject(t, reusableDockerfile)
	// filteredProjectImage holds only the filtered Docker binding, which cannot build: a launch
	// never runs repository build instructions, it asks for an explicit build.
	_, _, err = filteredProjectImage(context.Background(), &config.Config{}, d, f.store,
		RunSpec{Repo: repo, Quiet: true}, fixtureCandidate(), nil)
	if err == nil || !strings.Contains(err.Error(), "coop build --egress filtered") {
		t.Fatalf("missing explicit build recovery: %v", err)
	}
}

// No setup record can match COOP_IMAGE, so a filtered build refuses it up front, as a launch does,
// instead of running the host setup and then asking to run it again.
func TestBuildFilteredProjectRefusesAnImageOverrideBeforeSetup(t *testing.T) {
	cfg, repo, root := admissionFixture(t)
	cfg.ImageOverride = "someone-elses:latest"
	recorder := filepath.Join(t.TempDir(), "docker-calls")
	_, err := BuildFilteredProject(context.Background(), dockerRecorder(t, recorder), cfg, repo, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "unset COOP_IMAGE") {
		t.Fatalf("BuildFilteredProject = %v, want the COOP_IMAGE refusal", err)
	}
	if calls, readErr := os.ReadFile(recorder); readErr == nil {
		t.Fatalf("the refused build ran the runtime: %q", calls)
	}
	if _, statErr := os.Stat(root); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("the refused build created network state: %v", statErr)
	}
}

func projectContextDigest(t *testing.T, repo string) string {
	t.Helper()
	entries, err := buildContextSelection(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := contextDigest(context.Background(), repo, entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// The digest follows everything a build could read from the tree — contents, modes, links, new
// authored files, empty directories, ignore rules — and nothing it cannot: a touched file, ignored
// output and a shadowed secret leave it as it was.
func TestContextDigestFollowsWhatTheBuildReads(t *testing.T) {
	pinHome(t)
	repo, write := gitProject(t, reusableDockerfile)
	write(".env", "SECRET=1\n")
	if err := os.Symlink("main.go", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	digest := projectContextDigest(t, repo)
	for _, step := range []struct {
		name    string
		change  func()
		changes bool
	}{
		{"a touched file", func() {
			if err := os.Chtimes(filepath.Join(repo, "main.go"), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"ignored build output", func() { write("build/out.bin", "generated\n") }, false},
		{"a shadowed secret", func() { write(".env", "SECRET=2\n") }, false},
		{"the project's settings", func() { write(".agent/project.yaml", "box:\n  egress: filtered\n") }, false},
		{"the markers an approval leaves", func() {
			write(networkstate.ProjectApprovalMarker, "marker\n")
			write(serviceApprovalMarker, "marker\n")
		}, false},
		{"a file beside the settings", func() { write(".agent/setup.sh", "true\n") }, true},
		{"another project's settings in this tree", func() { write("web/.agent/project.yaml", "box:\n") }, true},
		{"a file's bytes", func() { write("main.go", "package main // edited\n") }, true},
		// A checkout's other bits are its umask's (Ubuntu's 0002 gives 0664), so a fork of the same commit
		// must match the approval its parent got under another umask.
		{"a file's group write bit", func() {
			if err := os.Chmod(filepath.Join(repo, "main.go"), 0o664); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a file's read bits", func() {
			if err := os.Chmod(filepath.Join(repo, "main.go"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a file's execute bit", func() {
			if err := os.Chmod(filepath.Join(repo, "main.go"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"another umask's execute bits", func() {
			if err := os.Chmod(filepath.Join(repo, "main.go"), 0o775); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"an authored untracked file", func() { write("notes.txt", "draft\n") }, true},
		{"a link's target", func() {
			if err := os.Remove(filepath.Join(repo, "link")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("notes.txt", filepath.Join(repo, "link")); err != nil {
				t.Fatal(err)
			}
		}, true},
		// Git cannot carry an empty directory, so a fork of the same commit would never have it.
		{"an empty directory", func() {
			if err := os.MkdirAll(filepath.Join(repo, "empty", "nested"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a file in that directory", func() { write("empty/nested/kept.txt", "kept\n") }, true},
		{"an ignore rule", func() { write(".gitignore", "build/\nnotes.txt\n") }, true},
	} {
		step.change()
		next := projectContextDigest(t, repo)
		if (next != digest) != step.changes {
			t.Errorf("%s: digest changed = %v, want %v", step.name, next != digest, step.changes)
		}
		digest = next
	}
}

// A staged context is exactly what its digest says, read once: the same digest as the check that
// reads without copying, and each file with the mode Git would record — not one the umask of a
// checkout or of this process would have given it.
func TestStagedContextIsWhatItsDigestSays(t *testing.T) {
	pinHome(t)
	repo, write := gitProject(t, reusableDockerfile)
	write("shared.txt", "group-writable\n")
	if err := os.Chmod(filepath.Join(repo, "shared.txt"), 0o666); err != nil {
		t.Fatal(err)
	}
	write("run.sh", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(repo, "run.sh"), 0o775); err != nil {
		t.Fatal(err)
	}
	defer syscall.Umask(syscall.Umask(0o077))
	if err := os.Symlink("../outside", filepath.Join(repo, "dangling")); err != nil {
		t.Fatal(err)
	}
	entries, err := buildContextSelection(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	checked, err := contextDigest(context.Background(), repo, entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir, staged, cleanup, err := stageContextEntries(context.Background(), repo, entries)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if staged != checked {
		t.Fatalf("the staged context hashed %s, the check %s", staged, checked)
	}
	for name, want := range map[string]fs.FileMode{"shared.txt": 0o644, "run.sh": 0o755} {
		if info, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		} else if info.Mode().Perm() != want {
			t.Fatalf("%s staged with mode %v, want %v", name, info.Mode().Perm(), want)
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "dangling")); err != nil || target != "../outside" {
		t.Fatalf("a link was not staged as itself: %q (%v)", target, err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := contextDigest(cancelled, repo, entries, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled read went on: %v", err)
	}
}

// A linked worktree's .git is a file naming a host path, and a submodule's is too. A file named .git
// is source control like the directory: it stays out of the staged context and the digest, which
// would otherwise cover the pointer and not the gitdir it names. Other dotfiles stay in.
func TestAGitFileStaysOutOfTheBuildContext(t *testing.T) {
	pinHome(t)
	repo, write := gitProject(t, reusableDockerfile)
	write(".gitattributes", "* text=auto\n")
	gitIn := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitIn(repo, "add", ".")
	gitIn(repo, "commit", "-qm", "fixture")
	linked := filepath.Join(t.TempDir(), "linked")
	gitIn(repo, "worktree", "add", "-q", "--detach", linked)
	pointer, err := os.Lstat(filepath.Join(linked, ".git"))
	if err != nil || !pointer.Mode().IsRegular() {
		t.Fatalf("a linked worktree's .git should be a file: %v, %v", pointer, err)
	}
	if err := os.Mkdir(filepath.Join(linked, "vendored"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, "vendored", ".git"), []byte("gitdir: /host/modules/vendored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, "vendored", "lib.go"), []byte("package vendored\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	entries, err := buildContextSelection(t.Context(), linked)
	if err != nil {
		t.Fatal(err)
	}
	dir, digest, cleanup, err := stageContextEntries(t.Context(), linked, entries)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, omit := range []string{".git", "vendored/.git"} {
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(omit))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the staged context holds %s: %v", omit, err)
		}
	}
	for _, keep := range []string{".gitignore", ".gitattributes", ".agent/Dockerfile", "main.go", "vendored"} {
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(keep))); err != nil {
			t.Errorf("the staged context lost %s: %v", keep, err)
		}
	}

	// The same worktree elsewhere has a different pointer and the same files, so the same digest.
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: /another/host/path\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if moved := projectContextDigest(t, linked); moved != digest {
		t.Errorf("the digest follows the .git pointer: %s, then %s", digest, moved)
	}
}

// A file deleted between the selection and its read is left out, as a walk a moment later would
// have left it: an editor or an agent saving while a box starts must not fail the launch.
func TestContextLeavesOutAFileDeletedSinceSelection(t *testing.T) {
	repo, write := gitProject(t, reusableDockerfile)
	write("scratch.txt", "soon gone\n")
	entries, err := buildContextSelection(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "scratch.txt")); err != nil {
		t.Fatal(err)
	}
	want := projectContextDigest(t, repo)
	if got, err := contextDigest(context.Background(), repo, entries, nil); err != nil || got != want {
		t.Fatalf("a deleted file: digest %s (%v), want the tree without it %s", got, err, want)
	}
	dir, staged, cleanup, err := stageContextEntries(context.Background(), repo, entries)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, statErr := os.Lstat(filepath.Join(dir, "scratch.txt")); staged != want || !os.IsNotExist(statErr) {
		t.Fatalf("staged %s with the deleted file present = %v, want %s without it", staged, statErr == nil, want)
	}
}

// An agent can rewrite the checkout while a launch reads it. A directory swapped for a link after the
// selection cannot make the read pick up a file the selection never judged — ignored output here —
// nor leave the repository: the first is left out, the second refuses the read.
func TestContextReadsOnlyTheFilesTheSelectionJudged(t *testing.T) {
	pinHome(t)
	repo, write := gitProject(t, reusableDockerfile)
	write("src/a.txt", "selected\n")
	write("build/a.txt", "ignored output\n")
	entries, err := buildContextSelection(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(repo, "src"), filepath.Join(repo, "src.old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("build", filepath.Join(repo, "src")); err != nil {
		t.Fatal(err)
	}
	dir, _, cleanup, err := stageContextEntries(context.Background(), repo, entries)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if data, err := os.ReadFile(filepath.Join(dir, "src", "a.txt")); err == nil {
		t.Fatalf("a directory swapped for a link staged %q", data)
	}
	outside := t.TempDir()
	writeCopyFixture(t, filepath.Join(outside, "a.txt"), "host file\n")
	if err := os.Remove(filepath.Join(repo, "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "src")); err != nil {
		t.Fatal(err)
	}
	if _, err := contextDigest(context.Background(), repo, entries, nil); err == nil {
		t.Fatal("a link out of the repository was read through")
	}
}

// Docker reads the Dockerfile and its ignore files through a link, straight out of the context: a
// build can be approved only when each is a regular file the digest covered.
func TestProjectBuildNeedsRegularDockerfileAndIgnoreFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agent", "Dockerfile"), []byte(reusableDockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	regular := []contextEntry{{rel: ".agent", mode: fs.ModeDir}, {rel: filepath.Join(".agent", "Dockerfile"), mode: 0o644}}
	if err := validateProjectBuildFiles(dir, regular, ".agent/Dockerfile"); err != nil {
		t.Fatal("a regular Dockerfile of the context and the base was refused")
	}
	for name, entries := range map[string][]contextEntry{
		"a linked Dockerfile": {{rel: filepath.Join(".agent", "Dockerfile"), mode: fs.ModeSymlink, target: "/elsewhere"}},
		"no Dockerfile":       {{rel: ".agent", mode: fs.ModeDir}},
		"a linked .dockerignore": append(regular[:2:2],
			contextEntry{rel: ".dockerignore", mode: fs.ModeSymlink, target: "/elsewhere"}),
		"a linked Dockerfile.dockerignore": append(regular[:2:2],
			contextEntry{rel: filepath.Join(".agent", "Dockerfile.dockerignore"), mode: fs.ModeSymlink, target: "/elsewhere"}),
	} {
		if err := validateProjectBuildFiles(dir, entries, ".agent/Dockerfile"); err == nil {
			t.Errorf("%s: a build that read outside its digest was reusable", name)
		}
	}
	// A link is refused in the plain words PlanBuild gives it, not as a file that is not regular.
	linked := []contextEntry{{rel: filepath.Join(".agent", "Dockerfile"), mode: fs.ModeSymlink, target: "/elsewhere"}}
	if err := validateProjectBuildFiles(dir, linked, ".agent/Dockerfile"); err == nil || err.Error() != ".agent/Dockerfile is a symbolic link. Replace it with the file it points to" {
		t.Errorf("a linked Dockerfile = %v, want the plain refusal", err)
	}
}

func TestFilteredProjectBuildCancellationCleansStaging(t *testing.T) {
	pinHome(t)
	f, d := filteredFixture(t)
	derivedImageFixture(t, d)
	definition, _, _, err := lockedImageDefinition(agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"})
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.images[definition.Tag] = d.images[fixtureLockedImage]
	d.mu.Unlock()
	repo, _ := gitProject(t, reusableDockerfile)
	root := t.TempDir()
	ready := filepath.Join(root, "ready")
	script := filepath.Join(root, "docker")
	body := "#!/bin/sh\nfor arg do staged=$arg; done\nsleep 60 & helper=$!\n" +
		"trap 'kill \"$helper\" 2>/dev/null; wait \"$helper\"; exit 143' TERM\n" +
		"printf '%s\\n%s\\n%s\\n' \"$$\" \"$helper\" \"$staged\" > " + strconv.Quote(ready) + "\nwait \"$helper\"\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait.Deadline)
	finished := make(chan struct{})
	var buildErr error
	projectBuildEndpoint(t)
	rt := frozenProjectRuntime(t, script)
	go func() {
		_, buildErr = buildFilteredProject(ctx, rt, &config.Config{BoxHome: root}, d, f.store, repo, fixtureCandidate(), io.Discard)
		close(finished)
	}()
	defer func() { cancel(); <-finished }()
	var fields []string
	wait.For(t, "the staged project build", func() bool {
		data, err := os.ReadFile(ready)
		fields = strings.Split(strings.TrimSpace(string(data)), "\n")
		return err == nil && len(fields) == 3
	})
	cancel()
	<-finished
	if buildErr == nil {
		t.Fatal("a cancelled build reported success")
	}
	for _, field := range fields[:2] {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 {
			t.Fatalf("invalid fixture process: %q", field)
		}
		if err := syscall.Kill(pid, 0); err == nil {
			t.Errorf("build process %d survived cancellation", pid)
		}
	}
	if _, err := os.Stat(fields[2]); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("staged build input survived cancellation: %v", err)
	}
	records, err := filepath.Glob(filepath.Join(f.store.Path(), "projectbuild-*.json"))
	if err != nil || len(records) != 0 {
		t.Fatalf("cancelled build published approval: %v / %v", records, err)
	}
}

// interruptedCheckDocker is a daemon whose user presses Ctrl-C while the new image's clients are read
// back. Like Docker's own client, it refuses a call whose context is over.
type interruptedCheckDocker struct {
	*filteredDaemonFixture
	interrupt context.CancelFunc
}

func (d interruptedCheckDocker) FileDigest(ctx context.Context, _ runtime.DockerRef, _ string, _ int64) (runtime.DockerFile, error) {
	d.interrupt()
	return runtime.DockerFile{}, ctx.Err()
}

func (d interruptedCheckDocker) RemoveContainer(ctx context.Context, ref runtime.DockerRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.filteredDaemonFixture.RemoveContainer(ctx, ref)
}

// A build interrupted during its last check has an image no tag names, which no later reclaim finds.
// It removes that image and the container that holds it on its way out.
func TestInterruptedProjectBuildRemovesItsImage(t *testing.T) {
	pinHome(t)
	f, d, repo, _ := projectPreparationFixture(t)
	dir := t.TempDir()
	script, removed := filepath.Join(dir, "docker"), filepath.Join(dir, "removed")
	body := "#!/bin/sh\nfor arg do last=$arg; done\ncase \"$*\" in\n" +
		"*--iidfile*) while [ $# -gt 0 ]; do if [ \"$1\" = --iidfile ]; then echo '" + fixtureBuiltImage + "' > \"$2\"; fi; shift; done ;;\n" +
		"*'image inspect'*) echo 0 ;;\n" +
		"*'image rm'*) echo \"$last\" >> " + strconv.Quote(removed) + " ;;\nesac\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rt := frozenProjectRuntime(t, script)
	if _, err := buildFilteredProject(ctx, rt, &config.Config{BoxHome: dir}, interruptedCheckDocker{d, cancel}, f.store, repo, fixtureCandidate(), io.Discard); err == nil || ctx.Err() == nil {
		t.Fatalf("the build was not interrupted during its check: %v", err)
	}
	for name := range d.containers {
		if strings.HasPrefix(name, "coop-image-proof-") {
			t.Errorf("the interrupted check left its container %s", name)
		}
	}
	if got, err := os.ReadFile(removed); err != nil || strings.TrimSpace(string(got)) != fixtureBuiltImage {
		t.Errorf("images removed = %q, %v, want the unnamed build", got, err)
	}
}

// An image the interrupted build could not remove has no name, and nothing finds it later, so the build
// says its ID: when the daemon does not answer, and when a container still holds the image.
func TestInterruptedProjectBuildNamesTheImageItLeft(t *testing.T) {
	for name, answers := range map[string]string{
		"a stuck daemon":        "*'image inspect'*) exec sleep 60 ;;\n",
		"a container left over": "*'image inspect'*) echo 0 ;;\n*'ps '*) echo leftover-proof ;;\n",
	} {
		t.Run(name, func(t *testing.T) {
			pinHome(t)
			saved := interruptedLeftoverTimeout
			interruptedLeftoverTimeout = 2 * time.Second
			t.Cleanup(func() { interruptedLeftoverTimeout = saved })
			f, d, repo, _ := projectPreparationFixture(t)
			dir := t.TempDir()
			script := filepath.Join(dir, "docker")
			body := "#!/bin/sh\ncase \"$*\" in\n" +
				"*--iidfile*) while [ $# -gt 0 ]; do if [ \"$1\" = --iidfile ]; then echo '" + fixtureBuiltImage + "' > \"$2\"; fi; shift; done ;;\n" +
				answers + "esac\n"
			if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var said strings.Builder
			if _, err := buildFilteredProject(ctx, frozenProjectRuntime(t, script), &config.Config{BoxHome: dir}, interruptedCheckDocker{d, cancel}, f.store, repo, fixtureCandidate(), &said); err == nil || ctx.Err() == nil {
				t.Fatalf("the build was not interrupted during its check: %v", err)
			}
			if want := "co:op could not finish removing an image it no longer needs: " + fixtureBuiltImage + ". If \"docker image ls --all\" lists it without a name, remove it with: docker image rm " + fixtureBuiltImage + "\n"; !strings.HasSuffix(said.String(), want) {
				t.Errorf("the build said:\n%s\nwant at its end:\n%s", said.String(), want)
			}
		})
	}
}

// stuckDocker is a daemon that never answers a removal.
type stuckDocker struct{ filteredDocker }

func (stuckDocker) RemoveContainer(ctx context.Context, _ runtime.DockerRef) error {
	<-ctx.Done()
	return ctx.Err()
}

// A stuck daemon must not hold a build after Ctrl-C, whether the key came before its cleanup or
// during it. A build nobody stopped keeps the whole time for it.
func TestInterruptedCleanupLeavesAStuckDaemonSoon(t *testing.T) {
	for name, test := range map[string]struct{ interrupt, want time.Duration }{
		"before the cleanup": {0, 15 * time.Second},
		"during the cleanup": {20 * time.Second, 35 * time.Second},
		"never":              {time.Hour, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if test.interrupt == 0 {
					cancel()
				} else {
					defer time.AfterFunc(test.interrupt, cancel).Stop()
				}
				started := time.Now()
				removeImageProofContainer(ctx, stuckDocker{}, runtime.DockerRef{})
				if took := time.Since(started); took != test.want {
					t.Errorf("the cleanup took %v, want %v", took, test.want)
				}
			})
		})
	}
}

// Only an explicit build executes instructions. Every reuse proves the exact built image; changed
// inputs, lost images and missing host authority stop rather than restoring build networking.
func TestFilteredProjectImageReusesAnUnchangedBuild(t *testing.T) {
	pinHome(t)
	projectBuildEndpoint(t)
	f, d := filteredFixture(t)
	derivedImageFixture(t, d)
	definition, _, _, err := lockedImageDefinition(agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"})
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.images[definition.Tag] = d.images[fixtureLockedImage]
	d.mu.Unlock()
	repo, write := gitProject(t, reusableDockerfile)
	write(".dockerignore", "docs/\n")

	// The runtime's build writes the id in produced to its --iidfile and counts itself, and every
	// invocation is recorded: a launch that REUSED a remembered image must not scan for images to
	// reclaim, and this is where that stays true.
	scratch := t.TempDir()
	reuseCfg := &config.Config{BoxHome: t.TempDir()}
	produced, count := filepath.Join(scratch, "produced"), filepath.Join(scratch, "builds")
	setProduced := func(image string) {
		t.Helper()
		if err := os.WriteFile(produced, []byte(image+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setProduced(fixtureBuiltImage)
	script := filepath.Join(scratch, "docker")
	calls := filepath.Join(scratch, "calls")
	body := "#!/bin/sh\necho \"$@\" >> '" + calls + "'\ncase \"$1 $2\" in \"image ls\") exit 0 ;; esac\n" +
		"printf 'build\\n' >> '" + count + "'\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = --iidfile ]; then cat '" + produced + "' > \"$2\"; fi\n  shift\ndone\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	builds := func() int {
		data, _ := os.ReadFile(count)
		return strings.Count(string(data), "build\n")
	}
	scans := func() int {
		data, _ := os.ReadFile(calls)
		return strings.Count(string(data), "image ls")
	}
	launch := func(ctx context.Context, withStore bool) (string, error) {
		store := f.store
		if !withStore {
			store = nil
		}
		image, _, err := filteredProjectImage(ctx, reuseCfg, d, store, RunSpec{Repo: repo, Quiet: true}, fixtureCandidate(), nil)
		return image, err
	}
	expect := func(step string, withStore bool, image string, wantBuilds int) {
		t.Helper()
		got, err := launch(context.Background(), withStore)
		if err != nil || got != image || builds() != wantBuilds {
			t.Fatalf("%s: image %q (%v) after %d builds, want %q after %d", step, got, err, builds(), image, wantBuilds)
		}
		if err := checkFilteredProjectReadiness(t.Context(), d, f.store, RunSpec{Repo: repo}, fixtureCandidate().Runtime); err != nil {
			t.Fatalf("%s: editor startup refused the explicitly built image: %v", step, err)
		}
		// One scan per build and none per reuse: a launch that changed nothing must not go looking
		// for images to reclaim.
		if scans() != wantBuilds {
			t.Fatalf("%s: %d reclaim scans after %d builds", step, scans(), wantBuilds)
		}
	}

	deny := func(step string, withStore bool, wantBuilds int) {
		t.Helper()
		got, err := launch(context.Background(), withStore)
		if err == nil || got != "" || !strings.Contains(err.Error(), "coop build --egress filtered") || builds() != wantBuilds {
			t.Fatalf("%s: image %q, error %v after %d builds, want denial after %d", step, got, err, builds(), wantBuilds)
		}
	}
	build := func() {
		t.Helper()
		if _, err := buildFilteredProject(context.Background(), frozenProjectRuntime(t, script), reuseCfg, d, f.store, repo, fixtureCandidate(), io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	deny("the first launch", true, 0)
	build()
	// The daily cleanup finds a record's project and daemon in the record itself.
	records, err := filepath.Glob(filepath.Join(f.store.Path(), "projectbuild-*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("build records = %v, %v, want one", records, err)
	}
	var owner struct{ Project, Daemon string }
	if data, err := os.ReadFile(records[0]); err != nil || json.Unmarshal(data, &owner) != nil ||
		owner.Project != canonicalWorkspace(repo) || owner.Daemon == "" || owner.Daemon != fixtureCandidate().Runtime.DaemonID {
		t.Errorf("the build record names %+v, want %s and the daemon that built it", owner, repo)
	}
	expect("an unchanged tree", true, fixtureBuiltImage, 1)
	write("docs/new/source.txt", "authored after the build\n")
	expect("new Docker-excluded source", true, fixtureBuiltImage, 1)
	write("docs/new/source.txt", "edited while the editor reconnects\n")
	expect("edited Docker-excluded source", true, fixtureBuiltImage, 1)
	write("main.go", "package main // edited\n")
	deny("an edited copied file", true, 1)
	build()
	expect("the explicitly rebuilt tree", true, fixtureBuiltImage, 2)
	write("build/out.bin", "generated\n")
	expect("new ignored output", true, fixtureBuiltImage, 2)
	deny("no host authority", false, 2)
	for _, change := range []func(){
		func() {
			if err := os.Chmod(filepath.Join(repo, "main.go"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		func() { write(".dockerignore", "notes.txt\n") },
		func() { write(".agent/Dockerfile.dockerignore", "other.txt\n") },
	} {
		before := builds()
		change()
		deny("changed build input", true, before)
		build()
		expect("explicit recovery", true, fixtureBuiltImage, before+1)
	}

	rebuilt := "sha256:" + strings.Repeat("3", 64)
	d.mu.Lock()
	d.images[rebuilt] = fixtureImage{id: rebuilt, layers: d.images[fixtureBuiltImage].layers, files: d.images[fixtureBuiltImage].files, tree: d.images[fixtureBuiltImage].tree}
	delete(d.images, fixtureBuiltImage)
	d.mu.Unlock()
	setProduced(rebuilt)
	before := builds()
	deny("an approved image that disappeared", true, before)
	build()
	expect("the rebuilt image", true, rebuilt, before+1)

	// External inputs need no cache-purity parser: only the host's explicit build fetches them.
	write(".agent/Dockerfile", "# syntax=docker/dockerfile:1\n"+reusableDockerfile+"ADD https://example.com/tool.tgz /opt/\nRUN --mount=type=cache,target=/tmp/cache true\n")
	before = builds()
	deny("new Dockerfile instructions", true, before)
	build()
	expect("an explicitly built complex Dockerfile", true, rebuilt, before+1)
	expect("no automatic external fetch on reuse", true, rebuilt, before+1)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	before = builds()
	if _, err := launch(cancelled, true); !errors.Is(err, context.Canceled) || builds() != before {
		t.Fatalf("a cancelled launch: %v after %d builds", err, builds())
	}

	// A build may finish while the checkout changes. Only the staged snapshot was approved.
	body += "printf 'edited during build\\n' > '" + filepath.Join(repo, "main.go") + "'\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	build()
	deny("checkout edited during the explicit build", true, before+1)

	// A lost approval store must not print success for an unusable image.
	f.store.Close()
	if _, err := buildFilteredProject(context.Background(), frozenProjectRuntime(t, script), reuseCfg, d, f.store, repo, fixtureCandidate(), io.Discard); err == nil || !strings.Contains(err.Error(), "approval could not be saved") {
		t.Fatalf("approval publication failure was hidden: %v", err)
	}
}

// Docker reports a file Coop left out of the build as "not found", though the person can see it. The
// failed build names the file, why it was left out and what to do; a build that fails for another
// reason gets no guess.
func TestFailedBuildNamesTheCopiedFileCoopLeftOut(t *testing.T) {
	pinHome(t)
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\ncase \"$1\" in build) exit 1 ;; info) echo linux/arm64 ;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := runtime.Runtime{Name: docker}
	for name, tc := range map[string]struct{ copies, want string }{
		"a secret":              {"COPY package.json .npmrc ./", ".npmrc, which is not in the build because co:op hides it as a secret. Remove it from that line and write the settings the build needs, without the secret, in the Dockerfile"},
		"a Git-ignored file":    {`COPY ["build/app.jar", "/opt/"]`, "build/app.jar, which is not in the build because Git ignores it. Create it in the Dockerfile, or stop ignoring it"},
		"an excluded file":      {"ADD --chown=node ./notes.txt /opt/", "notes.txt, which is not in the build because .dockerignore excludes it. Add !notes.txt to that file"},
		"a file nobody has":     {"COPY absent.txt /opt/", ""},
		"another stage's file":  {"COPY --from=deps .npmrc /opt/", ""},
		"an ordinary failure":   {"COPY main.go package.json /opt/", ""},
		"a pattern may be bare": {"COPY .npmrc* /opt/", ""},
	} {
		t.Run(name, func(t *testing.T) {
			repo, write := gitProject(t, "FROM debian\n"+tc.copies+"\n")
			write(".npmrc", "//registry.example/:_authToken=x\n")
			write("package.json", "{}\n")
			write("build/app.jar", "x")
			write("notes.txt", "x")
			write(".dockerignore", "notes.txt\n")
			cfg := &config.Config{BaseImage: "coop-box", ConfigDir: t.TempDir()}
			err := BuildPlanned(t.Context(), rt, cfg, repo, BuildPlan{Project: true, Dockerfile: ".agent/Dockerfile", Image: "coop-x"}, false, "v", nil, io.Discard)
			want := "docker build exited with status 1"
			if tc.want != "" {
				want += "; .agent/Dockerfile copies " + tc.want
			}
			if err == nil || err.Error() != want {
				t.Fatalf("build error = %v\nwant %s", err, want)
			}
		})
	}
}

// Docker names a base image it cannot find in its own output only. The failed build's error names it
// and what to do, on the open build and on the filtered one. An image Docker could not ask about, one
// that is on this computer, and a build that failed later get no guess. The Dockerfile lines Docker prints
// above its error name nothing.
func TestFailedBuildNamesTheBaseImageThatIsGone(t *testing.T) {
	pinHome(t)
	const lookup = "ERROR: failed to build: failed to solve: %[1]s: failed to resolve source metadata for %[1]s: %[2]s"
	const excerpt = "Dockerfile:3\n--------------------\n" +
		"   2 |     # localhost/old:dev: failed to resolve source metadata for localhost/old:dev: EOF\n" +
		"   3 | >>> FROM %[1]s\n--------------------\n"
	for name, tc := range map[string]struct{ image, said, want string }{
		"an image built locally": {"localhost/marker:dev", `failed to do request: Head "https://localhost/v2/marker/manifests/dev": EOF`,
			"localhost/marker:dev, which is not on this computer. Build that image locally first"},
		"an image no registry has": {"marker:dev", "pull access denied, repository does not exist or may require authorization",
			"marker:dev, which is not on this computer, and its registry does not offer it. If you build that image yourself, build it locally first. Otherwise check its name and your registry sign-in"},
		"no network":                {"debian:13", "dial tcp: lookup registry-1.docker.io: no such host", ""},
		"an image on this computer": {"localhost/present:dev", "EOF", ""},
		"a failed step":             {"", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			repo, _ := gitProject(t, "FROM debian\n")
			dir := t.TempDir()
			calls, said := filepath.Join(dir, "calls"), filepath.Join(dir, "said")
			check := "exit 0"
			if tc.image != "" {
				if err := os.WriteFile(said, fmt.Appendf(nil, excerpt+"\x1b[31m"+lookup+"\x1b[0m\n", tc.image, tc.said), 0o600); err != nil {
					t.Fatal(err)
				}
				check = "cat '" + said + "' >&2; exit 1"
			}
			docker := filepath.Join(dir, "docker")
			script := "#!/bin/sh\necho \"$*\" >> '" + calls + "'\ncase \"$*\" in\n" +
				"*' --check '*) " + check + " ;;\nbuild*) exit 1 ;;\ninfo*) echo linux/arm64 ;;\n" +
				"*localhost/present:dev) echo sha256:1 ;;\n*) exit 1 ;;\nesac\n"
			if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			want := "docker build exited with status 1"
			if tc.want != "" {
				want += "; .agent/Dockerfile needs the image " + tc.want
			}
			cfg := &config.Config{BaseImage: "coop-box", ConfigDir: t.TempDir()}
			err := BuildPlanned(t.Context(), runtime.Runtime{Name: docker}, cfg, repo, BuildPlan{Project: true, Dockerfile: ".agent/Dockerfile", Image: "coop-x"}, false, "v", nil, io.Discard)
			if err == nil || err.Error() != want {
				t.Fatalf("build error = %v\nwant %s", err, want)
			}
			ran, _ := os.ReadFile(calls)
			if n := strings.Count(string(ran), "build "); n != 2 {
				t.Errorf("%d builds, want the build and one check:\n%s", n, ran)
			}
		})
	}
}

func TestFailedFilteredBuildNamesTheBaseImageThatIsGone(t *testing.T) {
	pinHome(t)
	f, d, repo, _ := projectPreparationFixture(t)
	docker := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\ncase \"$*\" in\n*' --check '*) echo 'ERROR: localhost/marker:dev: failed to resolve source metadata for localhost/marker:dev: EOF' >&2 ;;\nesac\nexit 1\n"
	if err := os.WriteFile(docker, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := buildFilteredProject(t.Context(), frozenProjectRuntime(t, docker), &config.Config{BoxHome: t.TempDir()}, d, f.store, repo, fixtureCandidate(), io.Discard)
	if err == nil || !strings.HasSuffix(err.Error(), "; .agent/Dockerfile needs the image localhost/marker:dev, which is not on this computer. Build that image locally first") {
		t.Fatalf("filtered build error = %v", err)
	}
}

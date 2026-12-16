package workerconnector

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

type jobSourceGrantFixture struct {
	calls   int
	expired bool
	// public names the repository refs the controller grants as public, without a token.
	public map[string]bool
	// token, when set, replaces whatever the grant would carry.
	token *string
	// slow, when set, holds every grant until it is closed, as a controller that answers late.
	slow chan struct{}
}

func TestSourceStagingRequiresAndMaterializesTheEntireAuthorizedGitlinkTree(t *testing.T) {
	ctx := context.Background()
	leaf, leafGit := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(leaf, "code"), []byte("nested content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	leafGit("add", "code")
	leafGit("commit", "-qm", "leaf")
	value := func(repo, revision string) string {
		t.Helper()
		out, err := sourceGitValue(ctx, repo, "", "file", "rev-parse", revision)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	makeParent := func(childCommit, path string) string {
		t.Helper()
		repo, git := gitrepo.New(t)
		git("update-index", "--add", "--cacheinfo", "160000,"+childCommit+","+path)
		// The worker must not follow this URL or execute its update instruction.
		data := "[submodule \"child\"]\npath = " + path + "\nurl = https://evil.invalid/stolen\nupdate = !exit 99\n"
		if err := os.WriteFile(filepath.Join(repo, ".gitmodules"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", ".gitmodules")
		git("commit", "-qm", "parent")
		return repo
	}
	child := makeParent(value(leaf, "HEAD"), "nested space")
	remote := makeParent(value(child, "HEAD"), "vendor/child")
	source := testJobSource()
	source.Binding.DefaultCommit = value(remote, "HEAD")
	source.Binding.SelectedCommit, source.Binding.BaseCommit = source.Binding.DefaultCommit, source.Binding.DefaultCommit
	source.Binding.AdmittedTree = value(remote, "HEAD^{tree}")
	source.Submodules = []workerproto.JobSubmodule{{Path: "vendor/child", RepositoryRef: "child",
		GitHubRepository: "example/child", GitHubRepositoryID: 18, Commit: value(child, "HEAD"), Tree: value(child, "HEAD^{tree}"),
		Submodules: []workerproto.JobSubmodule{{Path: "nested space", RepositoryRef: "leaf", GitHubRepository: "example/leaf",
			GitHubRepositoryID: 19, Commit: value(leaf, "HEAD"), Tree: value(leaf, "HEAD^{tree}"), Submodules: []workerproto.JobSubmodule{}}}}}
	newStager := func(t *testing.T) (*privateJobSourceStager, *jobSourceGrantFixture) {
		t.Helper()
		root := t.TempDir()
		if err := os.Chmod(root, 0700); err != nil {
			t.Fatal(err)
		}
		grant := &jobSourceGrantFixture{}
		return &privateJobSourceStager{transport: grant, stateRoot: root, remoteForTest: remote,
			submoduleRemotesForTest: map[string]string{"example/child": child, "example/leaf": leaf}}, grant
	}
	for _, scenario := range []string{"missing", "extra", "wrong-tree", "wrong-commit"} {
		t.Run(scenario, func(t *testing.T) {
			encoded, _ := json.Marshal(source)
			var invalid workerproto.JobSource
			if err := json.Unmarshal(encoded, &invalid); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "missing":
				invalid.Submodules = []workerproto.JobSubmodule{}
			case "extra":
				invalid.Submodules[0].Path = "undeclared"
			case "wrong-tree":
				invalid.Submodules[0].Submodules[0].Tree = strings.Repeat("f", 40)
			case "wrong-commit":
				invalid.Submodules[0].Commit = strings.Repeat("f", 40)
			}
			stager, _ := newStager(t)
			if err := stager.Stage(ctx, "job:modules", invalid); err == nil {
				t.Fatal("staged a partial or incorrect source")
			}
			key, _ := invalid.StagingKey()
			if _, err := os.Lstat(filepath.Join(stager.stateRoot, "job-sources", key)); !os.IsNotExist(err) {
				t.Fatalf("failed tree published authority: %v", err)
			}
		})
	}
	stager, grant := newStager(t)
	for range 2 {
		if err := stager.Stage(ctx, "job:modules", source); err != nil {
			t.Fatal(err)
		}
	}
	if grant.calls != 3 {
		t.Fatalf("wanted exactly one grant per repository, got %d", grant.calls)
	}
	key, _ := source.StagingKey()
	nested := filepath.Join(stager.stateRoot, "job-sources", key, "repository", "vendor", "child", "nested space")
	if data, err := os.ReadFile(filepath.Join(nested, "code")); err != nil || string(data) != "nested content\n" {
		t.Fatalf("missing nested content: %q, %v", data, err)
	}
	if info, err := os.Lstat(filepath.Join(nested, ".git")); err != nil || !info.IsDir() {
		t.Fatalf("child must own its Git metadata: %v", err)
	}
}

func (f *jobSourceGrantFixture) FetchJobSourceGrant(_ context.Context, _ string, source workerproto.RepositoryIdentity) (JobSourceGrant, error) {
	if f.slow != nil {
		<-f.slow
	}
	f.calls++
	expires := time.Now().Add(time.Hour)
	if f.expired {
		expires = time.Now().Add(-time.Second)
	}
	grant := JobSourceGrant{RepositoryRef: source.RepositoryRef, GitHubRepository: source.GitHubRepository, GitHubRepositoryID: source.GitHubRepositoryID, Token: "temporary-token", ExpiresAt: expires}
	if f.public[source.RepositoryRef] {
		grant.Public, grant.Token = true, ""
	}
	if f.token != nil {
		grant.Token = *f.token
	}
	return grant, nil
}

// A repository may vendor an open-source library from outside every organization the
// controller's GitHub App reaches (theblitzapp/blitz-core vendors skypjack/entt). The
// controller grants such a public repository without a credential; the worker stages it
// anonymously, and refuses a grant that is neither credentialed nor public, or both.
func TestSourceStagingFetchesAPublicSubmoduleWithoutACredential(t *testing.T) {
	ctx := context.Background()
	library, libraryGit := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(library, "entt.hpp"), []byte("// header\n"), 0600); err != nil {
		t.Fatal(err)
	}
	libraryGit("add", "entt.hpp")
	libraryGit("commit", "-qm", "library")
	value := func(repo, revision string) string {
		t.Helper()
		out, err := sourceGitValue(ctx, repo, "", "file", "rev-parse", revision)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	remote, git := gitrepo.New(t)
	git("update-index", "--add", "--cacheinfo", "160000,"+value(library, "HEAD")+",lib/libentt")
	if err := os.WriteFile(filepath.Join(remote, ".gitmodules"), []byte("[submodule \"entt\"]\npath = lib/libentt\nurl = https://github.com/skypjack/entt.git\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitmodules")
	git("commit", "-qm", "parent")
	source := testJobSource()
	source.Binding.DefaultCommit = value(remote, "HEAD")
	source.Binding.SelectedCommit, source.Binding.BaseCommit = source.Binding.DefaultCommit, source.Binding.DefaultCommit
	source.Binding.AdmittedTree = value(remote, "HEAD^{tree}")
	source.Submodules = []workerproto.JobSubmodule{{Path: "lib/libentt", RepositoryRef: "public:skypjack:entt",
		GitHubRepository: "skypjack/entt", GitHubRepositoryID: 2, Commit: value(library, "HEAD"),
		Tree: value(library, "HEAD^{tree}"), Submodules: []workerproto.JobSubmodule{}}}
	stager := func(grant *jobSourceGrantFixture) *privateJobSourceStager {
		t.Helper()
		root := t.TempDir()
		if err := os.Chmod(root, 0700); err != nil {
			t.Fatal(err)
		}
		return &privateJobSourceStager{transport: grant, stateRoot: root, remoteForTest: remote,
			submoduleRemotesForTest: map[string]string{"skypjack/entt": library}}
	}
	public := map[string]bool{"public:skypjack:entt": true}
	if err := stager(&jobSourceGrantFixture{public: public}).Stage(ctx, "job:public", source); err != nil {
		t.Fatalf("public submodule was not staged: %v", err)
	}
	withToken, none := "temporary-token", ""
	for name, grant := range map[string]*jobSourceGrantFixture{
		"public with a credential":  {public: public, token: &withToken},
		"no credential, not public": {token: &none},
	} {
		if err := stager(grant).Stage(ctx, "job:public", source); !errors.Is(err, ErrJobSourceIntegrity) {
			t.Fatalf("%s: staged with %v", name, err)
		}
	}
}

func TestSourceStagingRefusesChangedOrUnprovenFrozenObjects(t *testing.T) {
	for _, scenario := range []string{"rewritten-default", "rewritten-selected", "wrong-tree", "wrong-base", "unavailable", "cancelled", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			remote, git := gitrepo.New(t)
			git("commit", "--allow-empty", "-qm", "default")
			value := func(revision string) string {
				t.Helper()
				value, err := sourceGitValue(context.Background(), remote, "", "file", "rev-parse", revision)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			base := value("HEAD")
			git("checkout", "-qb", "feature")
			if err := os.WriteFile(filepath.Join(remote, "work.txt"), []byte("selected\n"), 0600); err != nil {
				t.Fatal(err)
			}
			git("add", "work.txt")
			git("commit", "-qm", "selected")
			selected := value("HEAD")
			source := testJobSource()
			ref := "refs/heads/feature"
			source.Binding.Kind, source.Binding.Requested = session.SourceBranch, session.SourceSelector{Kind: session.SourceBranch, Name: "feature"}
			source.Binding.DefaultCommit, source.Binding.BaseCommit = base, base
			source.Binding.SelectedRef, source.Binding.SelectedCommit = &ref, selected
			source.Binding.AdmittedTree = value("HEAD^{tree}")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			grant := &jobSourceGrantFixture{expired: scenario == "expired"}
			switch scenario {
			case "rewritten-default":
				// A force push past the frozen commit: main no longer holds it.
				git("checkout", "-q", "main")
				git("commit", "--amend", "--allow-empty", "-qm", "rewritten")
			case "rewritten-selected":
				git("commit", "--amend", "-qm", "rewritten")
			case "wrong-tree":
				source.Binding.AdmittedTree = value("main^{tree}")
			case "wrong-base":
				source.Binding.BaseCommit = selected
			case "unavailable":
				remote = filepath.Join(t.TempDir(), "absent")
			case "cancelled":
				cancel()
			}
			root := t.TempDir()
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			stager := &privateJobSourceStager{transport: grant, stateRoot: root, remoteForTest: remote}
			err := stager.Stage(ctx, "job:frozen-source", source)
			if err == nil {
				t.Fatal("published an unproven source")
			}
			unproven := !slices.Contains([]string{"unavailable", "cancelled", "expired"}, scenario)
			if unproven && !errors.Is(err, ErrJobSourceIntegrity) {
				t.Fatalf("an unproven source = %v, want it refused", err)
			}
			key, err := source.StagingKey()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(root, "job-sources", key)); !os.IsNotExist(err) {
				t.Fatalf("failed fetch published source authority: %v", err)
			}
			if !unproven {
				return
			}
			// As the worker stages, both downloads in the background: the source is refused, not
			// held while the repository's whole history downloads again at every delivery.
			root = t.TempDir()
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			stager = &privateJobSourceStager{transport: grant, stateRoot: root, remoteForTest: remote,
				backgroundFirstDownload: true, backgroundStaging: true}
			executor := &Executor{jobSourceStager: stager}
			deadline := time.Now().Add(20 * time.Second)
			for {
				pending, _, err := executor.stageJobSources(ctx, "job:frozen-source", []workerproto.JobSource{source})
				if err != nil || len(pending) == 0 {
					if !errors.Is(err, ErrRequestRejected) {
						t.Fatalf("an unproven source staged in the background = %v, want it refused", err)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("an unproven source is still held as downloading")
				}
				time.Sleep(20 * time.Millisecond)
			}
			download := filepath.Dir(firstDownloadRepository(filepath.Join(root, "job-sources"), source.RepositoryIdentity()))
			if _, err := os.Lstat(filepath.Join(download, "source.json")); err != nil {
				t.Fatalf("a refused source threw away the first download: %v", err)
			}
		})
	}
}

// A network error while a copy starts from the repository's first download is reported, and the
// first download, hours of transfer on a large repository, stays for the next try.
func TestAFailedFetchKeepsTheFirstDownload(t *testing.T) {
	remote, source := backgroundStagingFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote,
		backgroundFirstDownload: true, backgroundStaging: true}
	if err := stageWithin(t, stager, source, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	// The copy is gone, as the worker's cleanup removes one, so the next starts from the download.
	key, _ := source.StagingKey()
	if err := os.RemoveAll(filepath.Join(root, "job-sources", key)); err != nil {
		t.Fatal(err)
	}
	later := source
	later.Binding.ResolvedAt = source.Binding.ResolvedAt.Add(time.Hour)
	stager.remoteForTest = filepath.Join(t.TempDir(), "unreachable")
	err := stageWithin(t, stager, later, 20*time.Second)
	if err == nil || errors.Is(err, ErrJobSourceIntegrity) {
		t.Fatalf("a fetch from an unreachable remote = %v, want its transfer error", err)
	}
	download := filepath.Dir(firstDownloadRepository(filepath.Join(root, "job-sources"), source.RepositoryIdentity()))
	if _, err := os.Lstat(filepath.Join(download, "source.json")); err != nil {
		t.Fatalf("a network error threw away the first download: %v", err)
	}
}

// A first download that lost its default commit cannot be started from: it is downloaded again,
// and the copy is staged from the new download.
func TestADamagedFirstDownloadIsDownloadedAgain(t *testing.T) {
	remote, source := backgroundStagingFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote,
		backgroundFirstDownload: true, backgroundStaging: true}
	if err := stageWithin(t, stager, source, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	key, _ := source.StagingKey()
	if err := os.RemoveAll(filepath.Join(root, "job-sources", key)); err != nil {
		t.Fatal(err)
	}
	download := firstDownloadRepository(filepath.Join(root, "job-sources"), source.RepositoryIdentity())
	if err := runSourceGit(context.Background(), download, "", "file", "update-ref", "-d", "refs/remotes/origin/job-default"); err != nil {
		t.Fatal(err)
	}
	later := source
	later.Binding.ResolvedAt = source.Binding.ResolvedAt.Add(time.Hour)
	if err := stageWithin(t, stager, later, 20*time.Second); err != nil {
		t.Fatalf("staging from a damaged first download = %v", err)
	}
	if _, err := sourceGitValue(context.Background(), download, "", "file", "rev-parse", "refs/remotes/origin/job-default"); err != nil {
		t.Fatalf("the damaged first download was not downloaded again: %v", err)
	}
}

// Stopping the worker ends a repository's first download running in the background, its Git child
// included, and waits for it: the child runs in a process group of its own, so a signal to the
// worker's group never reaches it. A stopped stager starts no more downloads.
func TestClosingTheStagerEndsItsBackgroundDownloads(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	bin := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "fetch.pid")
	script := "#!/bin/sh\nfor argument in \"$@\"; do\n\tif [ \"$argument\" = fetch ]; then echo $$ > '" + pidFile +
		"'; exec sleep 300; fi\ndone\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	remote, source := backgroundStagingFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	stager, err := NewJobSourceStager(&jobSourceGrantFixture{}, root)
	if err != nil {
		t.Fatal(err)
	}
	stager.remoteForTest, stager.storageMeasure = remote, nil
	if err := stager.Stage(context.Background(), "job:stopped", source); !errors.Is(err, errJobSourceDownloading) {
		t.Fatalf("a first staging = %v, want its download in the background", err)
	}
	var pid int
	for deadline := time.Now().Add(20 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(pidFile); err == nil && len(bytes.TrimSpace(data)) > 0 {
			if pid, err = strconv.Atoi(string(bytes.TrimSpace(data))); err != nil {
				t.Fatal(err)
			}
		}
		if pid == 0 && time.Now().After(deadline) {
			t.Fatal("the download never started its fetch")
		}
	}
	closed := make(chan struct{})
	go func() { stager.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatal("closing the stager did not end its background download")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("the download's Git child outlived the stager: signal 0 = %v", err)
	}
	later := source
	later.RepositoryRef, later.GitHubRepository, later.GitHubRepositoryID = "repo:two", "example/other", 18
	if err := stager.Stage(context.Background(), "job:stopped", later); err == nil || errors.Is(err, errJobSourceDownloading) {
		t.Fatalf("a stopped stager = %v, want it to start nothing", err)
	}
}

// stageWithin tries a held create again, as the connector does, until it is no longer still
// fetching, and fails the test past the deadline.
func stageWithin(t *testing.T, stager *privateJobSourceStager, source workerproto.JobSource, limit time.Duration) error {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		err := stager.Stage(context.Background(), "job:frozen-source", source)
		if !errors.Is(err, errJobSourceDownloading) {
			return err
		}
		if time.Now().After(deadline) {
			t.Fatal("the source is still held as downloading")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A worker proves a frozen source against its branch as the remote has it now. Requiring the
// branch still to point at the frozen commit refused every create whose branch moved while the
// copy staged, which a busy repository does within minutes, and every task whose copy was removed
// once its branch had moved: the job is frozen, and the same code is still on the branch
// (2026-10-14). A branch that only moved forward stages the frozen commit itself.
func TestSourceStagingTakesAFrozenCommitItsBranchMovedPast(t *testing.T) {
	for _, scenario := range []string{"moved-default", "moved-selected"} {
		t.Run(scenario, func(t *testing.T) {
			remote, git := gitrepo.New(t)
			git("commit", "--allow-empty", "-qm", "default")
			value := func(revision string) string {
				t.Helper()
				value, err := sourceGitValue(context.Background(), remote, "", "file", "rev-parse", revision)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			base := value("HEAD")
			git("checkout", "-qb", "feature")
			if err := os.WriteFile(filepath.Join(remote, "work.txt"), []byte("selected\n"), 0600); err != nil {
				t.Fatal(err)
			}
			git("add", "work.txt")
			git("commit", "-qm", "selected")
			selected := value("HEAD")
			source := testJobSource()
			ref := "refs/heads/feature"
			source.Binding.Kind, source.Binding.Requested = session.SourceBranch, session.SourceSelector{Kind: session.SourceBranch, Name: "feature"}
			source.Binding.DefaultCommit, source.Binding.BaseCommit = base, base
			source.Binding.SelectedRef, source.Binding.SelectedCommit = &ref, selected
			source.Binding.AdmittedTree = value("HEAD^{tree}")
			if scenario == "moved-default" {
				git("checkout", "-q", "main")
			}
			git("commit", "--allow-empty", "-qm", "moved on")
			root := t.TempDir()
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}
			if err := stager.Stage(context.Background(), "job:frozen-source", source); err != nil {
				t.Fatalf("a branch that moved forward refused its frozen commit: %v", err)
			}
			key, _ := source.StagingKey()
			repository := filepath.Join(root, "job-sources", key, "repository")
			head, err := sourceGitValue(context.Background(), repository, "", "file", "rev-parse", "HEAD")
			if err != nil || head != selected {
				t.Fatalf("staged %q (%v), want the frozen commit %s", head, err, selected)
			}
		})
	}
}

func testJobSource() workerproto.JobSource {
	ref := "refs/heads/main"
	commit := strings.Repeat("a", 40)
	return workerproto.JobSource{
		RepositoryRef: "repo:one", GitHubRepository: "example/repository", GitHubRepositoryID: 17,
		Binding: session.SourceBinding{
			Version: 1, Kind: session.SourceDefault, Requested: session.SourceSelector{Kind: session.SourceDefault},
			RemoteIdentity: "origin", DefaultRef: ref, SelectedRef: &ref, DefaultCommit: commit, SelectedCommit: commit, BaseCommit: commit,
			AdmittedTree: strings.Repeat("c", 40), ResolvedAt: time.Now().UTC(),
		}, Submodules: []workerproto.JobSubmodule{},
	}
}

func TestJobSourceStagerFetchesPrivateVerifiedRepository(t *testing.T) {
	remote, git := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(remote, "code"), []byte("full working tree"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "code")
	git("commit", "-qm", "source")
	source := testJobSource()
	commit, err := sourceGitValue(context.Background(), remote, "", "file", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := sourceGitValue(context.Background(), remote, "", "file", "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	source.Binding.DefaultCommit, source.Binding.SelectedCommit, source.Binding.BaseCommit, source.Binding.AdmittedTree = commit, commit, commit, tree
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	transport := &jobSourceGrantFixture{}
	stager := &privateJobSourceStager{transport: transport, stateRoot: root, remoteForTest: remote}
	for range 2 {
		if err := stager.Stage(context.Background(), "job:one", source); err != nil {
			t.Fatal(err)
		}
	}
	if transport.calls != 1 {
		t.Fatalf("fetched grant %d times", transport.calls)
	}
	key, _ := source.StagingKey()
	path := filepath.Join(root, "job-sources", key, "repository", "code")
	identity, err := sourceGitValue(context.Background(), filepath.Dir(path), "", "file", "-c", "user.useConfigOnly=true", "var", "GIT_COMMITTER_IDENT")
	if err != nil || !strings.HasPrefix(identity, "Coop <coop@localhost> ") {
		t.Fatalf("staged automation identity = %q, %v", identity, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "full working tree" {
		t.Fatalf("source %q %v", data, err)
	}
}

// The worker runs one command at a time, and on a tenant install a create staging three moved
// repositories held it for 18 minutes while every routing turn sent meanwhile waited (2026-10-14).
// A copy not staged within stagingInForeground goes on in the background: the create is held as
// still fetching, a try meanwhile asks the controller for nothing, and a later try finds the copy.
func TestASlowStagingGoesOnInTheBackgroundAndALaterTryFindsTheCopy(t *testing.T) {
	ctx := context.Background()
	remote, first := backgroundStagingFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	transport := &jobSourceGrantFixture{}
	stager := &privateJobSourceStager{transport: transport, stateRoot: root, remoteForTest: remote,
		backgroundStaging: true}
	// A repository's first copy stages in the foreground; later ones start from it.
	if err := stager.Stage(ctx, "job:one", first); err != nil {
		t.Fatal(err)
	}
	source := first
	source.Binding.ResolvedAt = first.Binding.ResolvedAt.Add(time.Hour)
	if err := stager.Stage(ctx, "job:one", source); !errors.Is(err, errJobSourceDownloading) {
		t.Fatalf("a new copy = %v, want the create held as still fetching", err)
	}
	if err := stageUntilSettled(t, stager, source); err != nil {
		t.Fatalf("a later try = %v, want the staged copy", err)
	}
	if transport.calls != 2 {
		t.Fatalf("asked the controller for %d grants, want 2: a try while a copy stages asks for none", transport.calls)
	}
	key, _ := source.StagingKey()
	if err := verifyStagedJobSource(filepath.Join(root, "job-sources", key), source); err != nil {
		t.Fatalf("the copy staged in the background: %v", err)
	}
}

// A create that needed 17 new copies held the worker for 70 s on a tenant install, each asking the
// controller for its grant before it went to the background (2026-10-14). The grant is asked for
// in the background too: a try returns at once, however slowly the controller answers.
func TestABackgroundStagingAsksForItsGrantInTheBackground(t *testing.T) {
	ctx := context.Background()
	remote, good := backgroundStagingFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	transport := &jobSourceGrantFixture{}
	stager := &privateJobSourceStager{transport: transport, stateRoot: root, remoteForTest: remote, backgroundStaging: true}
	_ = stager.Stage(ctx, "job:one", good)
	if err := stageUntilSettled(t, stager, good); err != nil {
		t.Fatal(err)
	}
	transport.slow = make(chan struct{})
	source := good
	source.Binding.ResolvedAt = good.Binding.ResolvedAt.Add(time.Hour)
	began := time.Now()
	err := stager.Stage(ctx, "job:one", source)
	if !errors.Is(err, errJobSourceStagingStarted) {
		t.Fatalf("a new copy = %v, want its staging started in the background", err)
	}
	if waited := time.Since(began); waited > time.Second {
		t.Fatalf("the try waited %s for a controller that had not answered", waited)
	}
	close(transport.slow)
	key, _ := source.StagingKey()
	stager.stagingsMu.Lock()
	done := stager.stagings[filepath.Join(root, "job-sources", key)].done
	stager.stagingsMu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the background staging never finished")
	}
	if err := stageUntilSettled(t, stager, source); err != nil {
		t.Fatalf("a later try = %v, want the staged copy", err)
	}
	stager.stagingsMu.Lock()
	remaining := len(stager.stagings)
	stager.stagingsMu.Unlock()
	if remaining != 0 {
		t.Fatalf("successful staging retained %d background receipts", remaining)
	}
}

// A tenant's largest repository carries submodules, and a copy with submodules still staged in
// the foreground: a create fetching only that repository held routing's create and close for 46 s
// (2026-10-14 09:13 UTC). It stages in the background too, submodules and their grants included.
func TestASourceWithSubmodulesStagesInTheBackgroundToo(t *testing.T) {
	ctx := context.Background()
	leaf, leafGit := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(leaf, "code"), []byte("nested content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	leafGit("add", "code")
	leafGit("commit", "-qm", "leaf")
	value := func(repo, revision string) string {
		t.Helper()
		out, err := sourceGitValue(ctx, repo, "", "file", "rev-parse", revision)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	remote, git := gitrepo.New(t)
	git("update-index", "--add", "--cacheinfo", "160000,"+value(leaf, "HEAD")+",vendor/leaf")
	if err := os.WriteFile(filepath.Join(remote, ".gitmodules"), []byte("[submodule \"leaf\"]\npath = vendor/leaf\nurl = https://example.invalid/leaf\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitmodules")
	git("commit", "-qm", "parent")
	first := testJobSource()
	first.Binding.DefaultCommit = value(remote, "HEAD")
	first.Binding.SelectedCommit, first.Binding.BaseCommit = first.Binding.DefaultCommit, first.Binding.DefaultCommit
	first.Binding.AdmittedTree = value(remote, "HEAD^{tree}")
	first.Submodules = []workerproto.JobSubmodule{{Path: "vendor/leaf", RepositoryRef: "leaf",
		GitHubRepository: "example/leaf", GitHubRepositoryID: 19, Commit: value(leaf, "HEAD"), Tree: value(leaf, "HEAD^{tree}"),
		Submodules: []workerproto.JobSubmodule{}}}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote,
		submoduleRemotesForTest: map[string]string{"example/leaf": leaf}, backgroundStaging: true}
	if err := stager.Stage(ctx, "job:modules", first); err != nil {
		t.Fatal(err)
	}
	source := first
	source.Binding.ResolvedAt = first.Binding.ResolvedAt.Add(time.Hour)
	if err := stager.Stage(ctx, "job:modules", source); !errors.Is(err, errJobSourceStagingStarted) {
		t.Fatalf("a new copy with submodules = %v, want its staging started in the background", err)
	}
	if err := stageUntilSettled(t, stager, source); err != nil {
		t.Fatalf("a later try = %v, want the staged copy", err)
	}
	key, _ := source.StagingKey()
	nested := filepath.Join(root, "job-sources", key, "repository", "vendor", "leaf", "code")
	if data, err := os.ReadFile(nested); err != nil || string(data) != "nested content\n" {
		t.Fatalf("the background copy's submodule: %q, %v", data, err)
	}
}

// A copy that fails in the background says why on the next try, once, publishes nothing, and the
// try after that stages it again rather than waiting on a staging that ended.
func TestABackgroundStagingThatFailsSaysWhyOnceAndStartsOver(t *testing.T) {
	ctx := context.Background()
	remote, good := backgroundStagingFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote,
		backgroundStaging: true}
	// An earlier copy is the head start, as on a worker that has staged the repository before.
	_ = stager.Stage(ctx, "job:one", good)
	if err := stageUntilSettled(t, stager, good); err != nil {
		t.Fatal(err)
	}
	source := good
	source.Binding.ResolvedAt = good.Binding.ResolvedAt.Add(time.Hour)
	source.Binding.AdmittedTree = strings.Repeat("d", 40)
	if err := stager.Stage(ctx, "job:one", source); !errors.Is(err, errJobSourceDownloading) {
		t.Fatalf("a staging not done at once = %v, want the create held as still fetching", err)
	}
	if err := stageUntilSettled(t, stager, source); !errors.Is(err, ErrJobSourceIntegrity) {
		t.Fatalf("a later try = %v, want the integrity failure", err)
	}
	key, _ := source.StagingKey()
	if _, err := os.Lstat(filepath.Join(root, "job-sources", key)); !os.IsNotExist(err) {
		t.Fatalf("a failed staging published a copy: %v", err)
	}
	if err := stager.Stage(ctx, "job:one", source); !errors.Is(err, errJobSourceDownloading) {
		t.Fatalf("the try after a failure = %v, want a new staging", err)
	}
	_ = stageUntilSettled(t, stager, source)
}

func TestStagingWaitsForPublishedBackgroundCompletion(t *testing.T) {
	ctx := context.Background()
	remote, source := backgroundStagingFixture(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}
	if err := stager.Stage(ctx, "job:one", source); err != nil {
		t.Fatal(err)
	}
	// Publication precedes the goroutine's completion signal. Model that window without
	// timing a retry against the download's final rename.
	key, _ := source.StagingKey()
	final := filepath.Join(root, "job-sources", key)
	done := make(chan struct{})
	stager.stagings = map[string]*firstDownload{final: {done: done}}
	if err := stager.Stage(ctx, "job:one", source); !errors.Is(err, errJobSourceDownloading) {
		t.Fatalf("published but still staging = %v, want the create held", err)
	}
	close(done)
	if err := stager.Stage(ctx, "job:one", source); err != nil {
		t.Fatalf("completed staging = %v", err)
	}
	if len(stager.stagings) != 0 {
		t.Fatal("completed staging retained its background receipt")
	}
}

func backgroundStagingFixture(t *testing.T) (string, workerproto.JobSource) {
	t.Helper()
	remote, git := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(remote, "code"), []byte("staged in the background"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "code")
	git("commit", "-qm", "source")
	source := testJobSource()
	commit, err := sourceGitValue(context.Background(), remote, "", "file", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := sourceGitValue(context.Background(), remote, "", "file", "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	source.Binding.DefaultCommit, source.Binding.SelectedCommit, source.Binding.BaseCommit, source.Binding.AdmittedTree = commit, commit, commit, tree
	return remote, source
}

// stageUntilSettled tries a held create again, as the connector does, until it is no longer
// still fetching.
func stageUntilSettled(t *testing.T, stager *privateJobSourceStager, source workerproto.JobSource) error {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		err := stager.Stage(context.Background(), "job:one", source)
		if !errors.Is(err, errJobSourceDownloading) {
			return err
		}
		if time.Now().After(deadline) {
			t.Fatal("the background staging never settled")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A worker's maintenance removes copies no session names once they have gone unused for an hour,
// and a create's session is recorded only after its sources are staged. A copy a create reuses is
// marked used first, so the cleanup leaves it to that create.
func TestStagingMarksTheCopyItReusesAsUsed(t *testing.T) {
	remote, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "source")
	source := testJobSource()
	commit, err := sourceGitValue(context.Background(), remote, "", "file", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := sourceGitValue(context.Background(), remote, "", "file", "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	source.Binding.DefaultCommit, source.Binding.SelectedCommit, source.Binding.BaseCommit, source.Binding.AdmittedTree = commit, commit, commit, tree
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}
	if err := stager.Stage(context.Background(), "job:one", source); err != nil {
		t.Fatal(err)
	}
	key, _ := source.StagingKey()
	directory := filepath.Join(root, "job-sources", key)
	unused := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(directory, unused, unused); err != nil {
		t.Fatal(err)
	}
	if err := stager.Stage(context.Background(), "job:two", source); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("a reused copy still looks unused since %s", info.ModTime())
	}
}

// emisar's default branch moved on 2026-10-01, and the next session cloned all 93,414 of its
// objects again at 93 KB/s, past the command's lease, from scratch on every retry, while every
// other worker command, routing's too, waited behind it. A new commit of a repository already
// staged starts from the earlier copy's objects and fetches only what is new.
func TestStagingANewCommitStartsFromTheEarlierCopyOfTheRepository(t *testing.T) {
	ctx := context.Background()
	remote, git := gitrepo.New(t)
	stage := func(content string) (workerproto.JobSource, string) {
		if err := os.WriteFile(filepath.Join(remote, "code"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", "code")
		git("commit", "-qm", content)
		commit, err := sourceGitValue(ctx, remote, "", "file", "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		tree, err := sourceGitValue(ctx, remote, "", "file", "rev-parse", "HEAD^{tree}")
		if err != nil {
			t.Fatal(err)
		}
		source := testJobSource()
		source.Binding.DefaultCommit, source.Binding.SelectedCommit = commit, commit
		source.Binding.BaseCommit, source.Binding.AdmittedTree = commit, tree
		key, err := source.StagingKey()
		if err != nil {
			t.Fatal(err)
		}
		return source, key
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}

	first, firstKey := stage("first version")
	if err := stager.Stage(ctx, "job:one", first); err != nil {
		t.Fatal(err)
	}
	firstRepository := filepath.Join(root, "job-sources", firstKey, "repository")
	firstBlob, err := sourceGitValue(ctx, firstRepository, "", "file", "rev-parse", "HEAD:code")
	if err != nil {
		t.Fatal(err)
	}

	second, secondKey := stage("second version")
	if err := stager.Stage(ctx, "job:two", second); err != nil {
		t.Fatal(err)
	}
	secondRepository := filepath.Join(root, "job-sources", secondKey, "repository")

	object := filepath.Join(".git", "objects", firstBlob[:2], firstBlob[2:])
	earlier, err := os.Stat(filepath.Join(firstRepository, object))
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := os.Stat(filepath.Join(secondRepository, object))
	if err != nil || !os.SameFile(earlier, seeded) {
		t.Fatalf("the new copy did not start from the earlier one: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(secondRepository, "code")); err != nil || string(data) != "second version" {
		t.Fatalf("staged %q %v", data, err)
	}
	if refs, _ := sourceGitValue(ctx, secondRepository, "", "file", "for-each-ref", "refs/coop"); refs != "" {
		t.Fatalf("the seed ref stayed behind: %q", refs)
	}
}

// Linking every pack from a PR kept its discarded commits alive in later jobs.
func TestDiscardedRevisionDoesNotPropagateToLaterDefaultCheckouts(t *testing.T) {
	ctx := context.Background()
	remote, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	base, err := sourceGitValue(ctx, remote, "", "file", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := sourceGitValue(ctx, remote, "", "file", "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	git("commit", "--allow-empty", "-qm", "unmerged")
	head, err := sourceGitValue(ctx, remote, "", "file", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	git("update-ref", "refs/pull/514/head", head)
	git("update-ref", "refs/heads/main", base)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root, remoteForTest: remote}
	source := testJobSource()
	source.Binding.DefaultCommit, source.Binding.SelectedCommit = base, base
	source.Binding.BaseCommit, source.Binding.AdmittedTree = base, tree
	pr := source
	ref := "refs/pull/514/head"
	pr.Binding.Kind, pr.Binding.Requested.Kind = session.SourcePullRequest, session.SourcePullRequest
	pr.Binding.Requested.Number, pr.Binding.PullRequestNumber = 514, 514
	pr.Binding.SelectedRef, pr.Binding.SelectedCommit = &ref, head
	if err := stager.Stage(ctx, "job:pr", pr); err != nil {
		t.Fatal(err)
	}
	if err := stager.Stage(ctx, "job:main", source); err != nil {
		t.Fatal(err)
	}
	key, err := source.StagingKey()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "job-sources", key, "repository")
	if err := runSourceGit(ctx, dir, "", "file", "cat-file", "-e", head); err == nil {
		t.Fatal("default checkout inherited the unmerged commit")
	}
}

func TestJobSourceGrantIsJobAndExactRepositoryBound(t *testing.T) {
	source := testJobSource().RepositoryIdentity()
	grant, _ := (&jobSourceGrantFixture{}).FetchJobSourceGrant(context.Background(), "job:one", source)
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/coop-workers/jobs/job:one/source-grants" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		var requested map[string]any
		expected := map[string]any{"repository_ref": source.RepositoryRef, "github_repository": source.GitHubRepository,
			"github_repository_id": float64(source.GitHubRepositoryID)}
		if err := json.NewDecoder(r.Body).Decode(&requested); err != nil || !reflect.DeepEqual(requested, expected) {
			t.Fatalf("grant request changed source: %+v, %v", requested, err)
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(grant)
	}))
	defer server.Close()
	transport, err := newHTTPTransport(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.FetchJobSourceGrant(context.Background(), "job:one", source); err != nil {
		t.Fatal(err)
	}
	grant.GitHubRepositoryID++
	if _, err := transport.FetchJobSourceGrant(context.Background(), "job:one", source); !errors.Is(err, ErrJobSourceIntegrity) {
		t.Fatalf("wrong repo = %v", err)
	}
	grant.GitHubRepositoryID--
	grant.Public, grant.Token = true, ""
	if fetched, err := transport.FetchJobSourceGrant(context.Background(), "job:one", source); err != nil || !fetched.Public || fetched.Token != "" {
		t.Fatalf("public grant = %+v, %v", fetched, err)
	}
	for _, refused := range []JobSourceGrant{{Public: true, Token: "x"}, {Public: false, Token: ""}} {
		grant.Public, grant.Token = refused.Public, refused.Token
		if _, err := transport.FetchJobSourceGrant(context.Background(), "job:one", source); !errors.Is(err, ErrJobSourceIntegrity) {
			t.Fatalf("grant public=%v token=%q = %v", refused.Public, refused.Token, err)
		}
	}
	// A 403 refuses the repository for good; a review or changes read must not answer it as
	// retry-later. Any other status stays what it was.
	status = http.StatusForbidden
	if _, err := transport.FetchJobSourceGrant(context.Background(), "job:one", source); !errors.Is(err, workerproto.ErrSourceGrantRefused) || !permanentBodyRefusal(err) {
		t.Fatalf("403 grant = %v, want a permanent refusal", err)
	}
	for _, status = range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
		if _, err := transport.FetchJobSourceGrant(context.Background(), "job:one", source); errors.Is(err, workerproto.ErrSourceGrantRefused) {
			t.Fatalf("%d grant = %v, want no 403 refusal", status, err)
		}
	}
}

func TestCreateJobCommandForwardsOnlyTheFrozenJob(t *testing.T) {
	job := workerproto.JobSpec{
		Version: 2, JobRef: "job:one", Source: ptrJobSource(testJobSource()),
		Companions: []workerproto.JobCompanion{}, Targets: []string{"codex"}, Mode: "normal",
		RepositoryReadOnly: true, Egress: workerproto.JobEgress{Mode: "none", Rules: []workerproto.JobRule{}},
		Limits: workerproto.JobLimits{MaxTurns: 1, MaxQueuedTurns: 1, MaxQueuedBytes: 4096,
			TurnTimeoutMS: 60_000, MaxPatchBytes: 1024},
		Environment: map[string]string{}, Check: workerproto.JobCheck{Argv: []string{}, Environment: map[string]string{}},
		Resources: workerproto.JobResources{CPUMillis: 1000, MemoryBytes: 1 << 30, PIDs: 256},
	}
	document, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := job.Digest()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"task": job.JobRef, "job": json.RawMessage(document), "expected_job_digest": digest})
	if err != nil {
		t.Fatal(err)
	}
	stager := &recordingJobSourceStager{}
	executor := &Executor{jobSourceStager: stager}
	if err := executor.stageCreateJobSources(context.Background(), payload); err != nil || len(stager.sources) != 1 || !slices.Equal(stager.jobs, []string{job.JobRef}) ||
		!reflect.DeepEqual(stager.sources[0], *job.Source) {
		t.Fatalf("staged create sources = %+v, err=%v", stager.sources, err)
	}
}

func ptrJobSource(source workerproto.JobSource) *workerproto.JobSource { return &source }

func TestSourceGitCredentialsAreEphemeralAndScopedToGitHub(t *testing.T) {
	cmd := sourceGitCommand(context.Background(), t.TempDir(), "https", "fetch", "origin", "main")
	for _, expected := range []string{
		"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=", "GIT_CONFIG_GLOBAL=/dev/null",
	} {
		if !slices.Contains(cmd.Env, expected) {
			t.Errorf("missing host-only Git configuration %s", strings.SplitN(expected, "=", 2)[0])
		}
	}
	var output sourceGitOutput
	if _, err := output.Write(bytes.Repeat([]byte("x"), 4097)); !errors.Is(err, ErrJobSourceIntegrity) || output.Len() != 0 {
		t.Fatal("Git output was retained beyond its bound")
	}
	var streamed sourceGitOutput
	if _, err := io.Copy(&streamed, io.LimitReader(strings.NewReader(strings.Repeat("x", 8192)), 8192)); !errors.Is(err, ErrJobSourceIntegrity) || streamed.Len() > 4096 {
		t.Fatal("subprocess pipe copying bypassed the Git output bound")
	}
}

func TestSourceLFSDiagnosticsCannotPersistTheGrantToken(t *testing.T) {
	repository, _ := gitrepo.New(t)
	private := privateWorkerRoot(t)
	token := "dummy-lfs-log-protection-token"
	if _, err := sourceGitValue(context.Background(), repository, token, "https", "lfs", "env"); err == nil {
		t.Fatal("authenticated Git fell back to system temp")
	}
	ctx, err := withSourceCredentials(context.Background(), private)
	if err != nil {
		t.Fatal(err)
	}
	output, err := sourceGitValue(ctx, repository, token, "https", "lfs", "env")
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	if strings.Contains(output, token) || strings.Contains(output, encoded) {
		t.Fatal("Git LFS diagnostic environment contains the grant credential")
	}
	header, err := sourceGitValue(ctx, repository, token, "https", "config", "--get-urlmatch", "http.extraheader", "https://github.com/example/repo.git")
	if err != nil || header != "Authorization: Basic "+encoded {
		t.Fatalf("GitHub did not receive its scoped credential: %v", err)
	}
	if _, err := sourceGitValue(ctx, repository, token, "https", "config", "--get-urlmatch", "http.extraheader", "https://unrelated.invalid/repo.git"); err == nil {
		t.Fatal("credential matched an unrelated host")
	}
	entries, err := os.ReadDir(filepath.Join(private, "host-git-tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("credential file survived success/failure cleanup: %v", err)
	}
}

type recordingJobSourceStager struct {
	sources []workerproto.JobSource
	jobs    []string
}

func TestEmptyPrimaryDoesNotSkipAuthorizedCompanionStaging(t *testing.T) {
	source := testJobSource()
	job := workerproto.JobSpec{
		Version: 2, JobRef: "job:empty", Source: nil,
		Companions: []workerproto.JobCompanion{{Name: "library", Source: source}},
		Targets:    []string{"codex"}, Mode: "normal", RepositoryReadOnly: true,
		Egress: workerproto.JobEgress{Mode: "none", Rules: []workerproto.JobRule{}},
		Limits: workerproto.JobLimits{MaxTurns: 1, MaxQueuedTurns: 1, MaxQueuedBytes: 4096,
			TurnTimeoutMS: 60_000, MaxPatchBytes: 1024},
		Environment: map[string]string{}, Check: workerproto.JobCheck{Argv: []string{}, Environment: map[string]string{}},
		Resources: workerproto.JobResources{CPUMillis: 1000, MemoryBytes: 1 << 30, PIDs: 256},
	}
	payload, err := json.Marshal(map[string]any{"job": job})
	if err != nil {
		t.Fatal(err)
	}
	stager := &recordingJobSourceStager{}
	executor := &Executor{jobSourceStager: stager}
	if err := executor.stageCreateJobSources(context.Background(), payload); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stager.sources, []workerproto.JobSource{source}) ||
		!reflect.DeepEqual(stager.jobs, []string{job.JobRef}) {
		t.Fatalf("companion source was not staged: %+v", stager)
	}
	executor.jobSourceStager = nil
	if err := executor.stageCreateJobSources(context.Background(), payload); !errors.Is(err, ErrRequestRejected) {
		t.Fatalf("missing companion transport admitted: %v", err)
	}
}

func (s *recordingJobSourceStager) Stage(_ context.Context, jobRef string, source workerproto.JobSource) error {
	s.jobs = append(s.jobs, jobRef)
	s.sources = append(s.sources, source)
	return nil
}

// theblitzapp/blitz-core's whole history is 15 GB, about 45 minutes at 6 MiB/s (2026-10-03).
// Staging it inside a create command held the worker, which runs one command at a time, and
// blitz's routing queued behind it until the fetch gave up, again and again. The first
// download now runs in the background; the create is tried again on its next delivery, and
// every later copy starts from that download and fetches only what is new.
// While a repository's history downloads, its create comes back about three times a second
// (blitz, 2026-10-03), and every staging asked the controller for a grant first: Ryker mints a
// GitHub token for each one. A retry while the download runs answers without asking.
func TestStagingWhileTheHistoryDownloadsAsksForNoGrant(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	grants := &jobSourceGrantFixture{}
	source := testJobSource()
	under := filepath.Dir(firstDownloadRepository(filepath.Join(root, "job-sources"), source.RepositoryIdentity()))
	stager := &privateJobSourceStager{transport: grants, stateRoot: root, remoteForTest: t.TempDir(),
		backgroundFirstDownload: true, downloads: map[string]*firstDownload{under: {done: make(chan struct{})}}}

	for range 3 {
		if err := stager.Stage(context.Background(), "job:downloading", source); !errors.Is(err, errJobSourceDownloading) {
			t.Fatalf("staging while the history downloads = %v", err)
		}
	}
	if grants.calls != 0 {
		t.Fatalf("staging while the history downloads asked for %d grants", grants.calls)
	}
}

func TestFirstStagingDownloadsTheWholeHistoryInTheBackgroundOnce(t *testing.T) {
	ctx := context.Background()
	remote, git := gitrepo.New(t)
	value := func(revision string) string {
		t.Helper()
		out, err := sourceGitValue(ctx, remote, "", "file", "rev-parse", revision)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	commit := func(content string) workerproto.JobSource {
		t.Helper()
		if err := os.WriteFile(filepath.Join(remote, "code"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "code")
		git("commit", "-qm", content)
		source := testJobSource()
		head := value("HEAD")
		source.Binding.DefaultCommit, source.Binding.SelectedCommit, source.Binding.BaseCommit = head, head, head
		source.Binding.AdmittedTree = value("HEAD^{tree}")
		return source
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	stager := &privateJobSourceStager{transport: &jobSourceGrantFixture{}, stateRoot: root,
		remoteForTest: remote, backgroundFirstDownload: true}

	first := commit("first")
	if err := stager.Stage(ctx, "job:history", first); !errors.Is(err, errJobSourceDownloading) {
		t.Fatalf("a first staging waited for its download: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := stager.Stage(ctx, "job:history", first)
		if err == nil {
			break
		}
		if !errors.Is(err, errJobSourceDownloading) || time.Now().After(deadline) {
			t.Fatalf("staging after its download = %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	download := filepath.Dir(firstDownloadRepository(filepath.Join(root, "job-sources"), first.RepositoryIdentity()))
	if _, err := os.Lstat(filepath.Join(download, "source.json")); err != nil {
		t.Fatalf("the first download is not kept for later copies: %v", err)
	}

	// A new commit is staged on its first delivery, starting from the downloaded history.
	if err := stager.Stage(ctx, "job:history", commit("second")); err != nil {
		t.Fatalf("a later commit was not staged from the download: %v", err)
	}
}

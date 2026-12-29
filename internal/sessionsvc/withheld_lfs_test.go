package sessionsvc

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/testutil/lfsrepo"
)

// shareLFSStorage gives every project of this test one Git LFS store, as an lfs.storage in the person's
// config does, with the payload that leak.bin names.
func shareLFSStorage(t *testing.T) {
	t.Helper()
	storage := t.TempDir()
	_, object := lfsrepo.Pointer(lfsrepo.Secret)
	name, err := filepath.Rel(filepath.Join(".git", "lfs"), object)
	if err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(storage, name)
	if err := os.MkdirAll(filepath.Dir(payload), 0o755); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceWrite(t, payload, lfsrepo.Secret)
	config := filepath.Join(t.TempDir(), "config")
	sessionWorkspaceWrite(t, config, "[lfs]\n\tstorage = "+storage+"\n")
	t.Setenv("GIT_CONFIG_GLOBAL", config)
}

// The checkouts made from a project's commit get no payload that a fork named and did not have, and the
// pointer there stops none of them.
func TestCheckoutsGetNoWithheldPayload(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	lfsrepo.CommitWithheld(t, repo)
	base := gitOut(repo, "rev-parse", "HEAD")
	for name, materialize := range map[string]func(context.Context, string, string, string, ...forkspace.LFSSource) error{
		"session": materializeSessionSubmodules, "fleet result": materializeFleetResultTree,
	} {
		t.Run(name, func(t *testing.T) {
			target := pointerCheckout(t, repo, base)
			if err := materialize(t.Context(), repo, target, base, forkspace.ProjectLFS(repo, base)); err != nil {
				t.Fatal(err)
			}
			lfsrepo.CheckWithheld(t, target, true)
		})
	}
}

// pointerCheckout is a private copy of the project's commit before co:op brings its payloads.
func pointerCheckout(t *testing.T, repo, commit string) string {
	t.Helper()
	target := t.TempDir()
	if err := initializeCheckpointRepository(t.Context(), repo, target, commit); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runSessionCompanionGitContext(t.Context(), target, sessionWorkspaceGitOutputLimit, "reset", "--hard", commit); err != nil {
		t.Fatal(err)
	}
	return target
}

// A worker's staged source has no record of what is withheld, and the machine's shared storage holds other
// projects' files. A payload the source lacks is an error there, and never comes from that storage.
func TestStagedSourceGivesNothingFromSharedStorage(t *testing.T) {
	repo, git := gitrepo.New(t)
	pointer, _ := lfsrepo.Pointer(lfsrepo.Secret)
	sessionWorkspaceWrite(t, filepath.Join(repo, ".gitattributes"), lfsrepo.Attributes)
	sessionWorkspaceWrite(t, filepath.Join(repo, "leak.bin"), pointer)
	git("add", ".gitattributes", "leak.bin")
	git("commit", "-qm", "base")
	base := gitOut(repo, "rev-parse", "HEAD")
	target := pointerCheckout(t, repo, base)
	shareLFSStorage(t)
	if err := materializeSessionSubmodules(t.Context(), repo, target, base, forkspace.ProjectLFS(repo, base)); err == nil {
		t.Fatal("the checkout got a payload that its source does not have")
	}
	if got, err := os.ReadFile(filepath.Join(target, "leak.bin")); err != nil || string(got) != pointer {
		t.Fatalf("leak.bin holds %q, %v", got, err)
	}
}

// A session that commits a pointer to a payload only the project has gets no review copy with that payload.
func TestSessionReviewGetsNoPayloadTheSessionOnlyNames(t *testing.T) {
	repo, git := gitrepo.New(t)
	pointer, object := lfsrepo.Pointer(lfsrepo.Secret)
	sessionWorkspaceWrite(t, filepath.Join(repo, ".gitattributes"), lfsrepo.Attributes)
	if err := os.MkdirAll(filepath.Join(repo, filepath.Dir(object)), 0o755); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceWrite(t, filepath.Join(repo, object), lfsrepo.Secret)
	git("add", ".gitattributes")
	git("commit", "-qm", "base")
	service := newReviewTestService(t, repo, 1024, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		t.Error("the checks ran")
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	shareLFSStorage(t)
	sess := createReviewSession(t, service, "named")
	sessionWorkspaceWrite(t, filepath.Join(sess.Workspace, "leak.bin"), pointer)
	sessionWorkspaceGit(t, sess.Workspace, "add", "leak.bin")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "leak")
	if _, err := service.RunReview(t.Context(), "named-review", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}); err == nil {
		t.Fatal("the review went on")
	}
}

// Sending the project's own checkout to a worker reads the project's store, which holds the payload.
func TestFleetWorkspaceSendsNoWithheldPayload(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	base := gitOut(repo, "rev-parse", "HEAD")
	lfsrepo.CommitWithheld(t, repo)
	var wire bytes.Buffer
	_, err := captureFleetWorkspace(t.Context(), repo, "job", "project", base, nil, &wire, fixtureCheckpointReserve)
	// The person's own copy of the file has the same hash, so committing it would not help.
	if err == nil || !strings.Contains(err.Error(), `"leak.bin"`) || !strings.Contains(err.Error(), "commit different contents") || !strings.Contains(err.Error(), "coop lfs release") {
		t.Fatalf("capture: %v", err)
	}
	if bytes.Contains(wire.Bytes(), []byte(lfsrepo.Secret)) {
		t.Fatal("the archive holds the payload")
	}
	_, object := lfsrepo.Pointer(lfsrepo.Secret)
	if err := forkspace.ReleaseWithheldLFS(t.Context(), repo, filepath.Base(object)); err != nil {
		t.Fatal(err)
	}
	wire.Reset()
	if _, err := captureFleetWorkspace(t.Context(), repo, "job", "project", base, nil, &wire, fixtureCheckpointReserve); err != nil || !bytes.Contains(wire.Bytes(), []byte(lfsrepo.Secret)) {
		t.Fatalf("after a person released the payload: %v", err)
	}
}

// While co:op cannot read a fork, a payload of the project waits, and the refusal names the fork.
func TestFleetWorkspaceWaitsForABrokenFork(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	base := gitOut(repo, "rev-parse", "HEAD")
	pointer, object := lfsrepo.Pointer(lfsrepo.Kept)
	if err := os.MkdirAll(filepath.Join(repo, filepath.Dir(object)), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{".gitattributes": lfsrepo.Attributes, "kept.bin": pointer, object: lfsrepo.Kept} {
		sessionWorkspaceWrite(t, filepath.Join(repo, name), data)
	}
	git("add", ".gitattributes", "kept.bin")
	git("commit", "-qm", "picture")
	fork, err := forkspace.Setup(repo, "perf")
	if err != nil {
		t.Fatal(err)
	}
	capture := func() error {
		var wire bytes.Buffer
		_, err := captureFleetWorkspace(t.Context(), repo, "job", "project", base, nil, &wire, fixtureCheckpointReserve)
		return err
	}
	if err := capture(); err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(fork, ".git", "HEAD")
	if err := os.Remove(head); err != nil {
		t.Fatal(err)
	}
	if err := capture(); err == nil || !strings.Contains(err.Error(), `"kept.bin"`) || !strings.Contains(err.Error(), "coop fork rm perf") || strings.Contains(err.Error(), "coop lfs release") {
		t.Fatalf("capture: %v", err)
	}
}

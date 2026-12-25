package sessionsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

func assertIndependentReviewGate(t *testing.T, request ReviewGateRequest) {
	t.Helper()
	root := filepath.Dir(request.Candidate)
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), request.OperationID+"-") || entry.Name() == filepath.Base(request.Candidate) {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(request.Candidate, "change.txt")); err != nil || string(data) != "reviewed\n" {
			t.Fatalf("check inherited local checkout conversions: %q, %v", data, err)
		}
		frozen := filepath.Join(root, entry.Name())
		head := sessionWorkspaceGit(t, frozen, "rev-parse", "HEAD")
		if got := sessionWorkspaceGit(t, request.Candidate, "rev-parse", "HEAD"); got != head {
			t.Fatalf("gate received %s instead of frozen commit %s", got, head)
		}
		for _, name := range []string{"change.txt", ".git/index", ".git/objects/" + head[:2] + "/" + head[2:]} {
			original, err := os.Stat(filepath.Join(frozen, name))
			if err != nil {
				t.Fatal(err)
			}
			copyInfo, err := os.Stat(filepath.Join(request.Candidate, name))
			if err != nil || os.SameFile(original, copyInfo) {
				t.Fatalf("gate needs its own %s: %v", name, err)
			}
		}
		return
	}
	t.Fatal("no independent frozen review candidate during gate")
}

func TestSessionServiceRunReviewCleanGreenReplayAndIsolation(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	var gateCalls atomic.Int32
	var stagedRepository string
	var gateRequest ReviewGateRequest
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(_ context.Context, request ReviewGateRequest) (ReviewGateResult, error) {
		gateCalls.Add(1)
		gateRequest = request
		assertIndependentReviewGate(t, request)
		if request.Repository != stagedRepository || request.Repository == repo || request.Candidate == request.Repository || request.Candidate == repo || !pathExists(request.Candidate) {
			t.Errorf("gate inputs = (%q, %q)", request.Repository, request.Candidate)
		}
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	service.Job.Runtime = &workerproto.JobRuntime{Version: 1, Dockerfile: ".agent/Dockerfile", Compose: "compose.test.yml", Environment: map[string]string{}}
	service.Job.Environment = map[string]string{"CI": "1", "SHARED": "work"}
	service.Job.Check.Argv = []string{"make", "test"}
	service.Job.Check.Environment = map[string]string{"SHARED": "review", "DATABASE_URL": "postgres://test-db/app"}
	sess := createReviewSession(t, service, "clean")
	stagedRepository = sess.Repository
	if err := os.WriteFile(filepath.Join(sess.Workspace, "change.txt"), []byte("reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "review change")
	parentBefore, sourceBefore := reviewSourceSnapshot(repo), reviewSourceSnapshot(sess.Workspace)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[core]\n\tautocrlf = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)

	dossier, err := service.RunReview(context.Background(), "review-clean", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if gateRequest.SessionID != sess.ID || gateRequest.JobDigest != sess.JobDigest ||
		gateRequest.NetworkMode != sess.NetworkMode || gateRequest.NetworkFingerprint != sess.NetworkFingerprint ||
		gateRequest.NetworkQualification != sess.NetworkQualification || gateRequest.StateRoot != service.stateRoot ||
		gateRequest.OperationID != dossier.OperationID ||
		!reflect.DeepEqual(gateRequest.Command, []string{"make", "test"}) ||
		!reflect.DeepEqual(gateRequest.Environment, map[string]string{"CI": "1", "SHARED": "review", "DATABASE_URL": "postgres://test-db/app"}) ||
		gateRequest.Resources != service.Job.Resources || !reflect.DeepEqual(gateRequest.Runtime, service.Job.Runtime) {
		t.Fatalf("gate lost saved job authority: %+v", gateRequest)
	}
	if !dossier.Publishable || dossier.Rebase != ReviewRebaseClean || dossier.Gate != ReviewGatePassed || dossier.CandidateHead == "" || dossier.CandidateTree == "" || len(dossier.Patch) == 0 || dossier.PatchTruncated {
		t.Fatalf("green review dossier = %+v", dossier)
	}
	if !bytes.Contains(dossier.Patch, []byte("change.txt")) {
		t.Fatalf("candidate patch = %q", dossier.Patch)
	}
	if got := reviewSourceSnapshot(repo); got != parentBefore {
		t.Fatalf("parent changed during review:\nbefore=%s\nafter=%s", parentBefore, got)
	}
	if got := reviewSourceSnapshot(sess.Workspace); got != sourceBefore {
		t.Fatalf("source changed during review:\nbefore=%s\nafter=%s", sourceBefore, got)
	}
	if got := gitOut(repo, "show-ref", "--verify", "refs/heads/review/"+sess.ForkName); got != "" {
		t.Fatalf("review ref created: %s", got)
	}
	assertReviewScratchEmpty(t, tmp)

	replayed, err := service.RunReview(context.Background(), "review-clean", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil || !reflect.DeepEqual(replayed, dossier) {
		t.Fatalf("review replay = %+v, err=%v; original=%+v", replayed, err, dossier)
	}
	if got := gateCalls.Load(); got != 1 {
		t.Fatalf("gate calls after replay = %d, want 1", got)
	}
	if _, err := service.RunReview(context.Background(), "review-clean", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision + 1}); session.CodeOf(err) != session.CodeIdempotencyConflict {
		t.Fatalf("idempotency conflict = %v", err)
	}
}

func TestSessionServiceReviewReportsMissingIdentityAsAnErrorNotAConflict(t *testing.T) {
	global := filepath.Join(t.TempDir(), "global")
	if err := os.WriteFile(global, []byte("[user]\nuseConfigOnly = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "no-system"))
	repo, git := gitrepo.NewCommitted(t)
	fixture := newReviewTestService(t, repo, 1<<20, nil)
	defer fixture.Stop()
	created := createReviewSession(t, fixture, "missing-identity")
	if err := os.WriteFile(filepath.Join(created.Workspace, "work.txt"), []byte("work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, created.Workspace, "add", "work.txt")
	sessionWorkspaceGit(t, created.Workspace, "commit", "-qm", "work")
	git("commit", "--allow-empty", "-qm", "default advanced")
	for _, key := range []string{"user.name", "user.email"} {
		if out, err := exec.Command("git", "-C", created.Repository, "config", "--unset", key).CombinedOutput(); err != nil {
			t.Fatalf("unset %s: %v\n%s", key, err, out)
		}
	}
	dossier, err := fixture.RunReview(context.Background(), "missing-identity-review", RunReviewRequest{
		SessionID: created.ID, ExpectedRevision: created.Revision,
	})
	if err == nil || dossier.Rebase == "conflict" {
		t.Fatalf("missing committer identity was reported as a merge conflict: %s, %v", dossier.Rebase, err)
	}
}

type reviewWarmRunner struct {
	evicted atomic.Bool
	err     error
}

func (*reviewWarmRunner) Run(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
	return turn, nil
}

func (r *reviewWarmRunner) EvictWarmSession(string) error {
	r.evicted.Store(true)
	return r.err
}

func TestSessionServiceRunReviewEvictsWarmWriterBeforeGate(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	runner := &reviewWarmRunner{}
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		if !runner.evicted.Load() {
			t.Fatal("review gate started before the warm writer was evicted")
		}
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	service.runner = runner
	defer service.Stop()
	sess := createReviewSession(t, service, "warm-writer")
	if _, err := service.RunReview(context.Background(), "review-warm-writer", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}); err != nil {
		t.Fatal(err)
	}

	failing := &reviewWarmRunner{err: errors.New("runtime reap unavailable")}
	service.runner = failing
	second := createReviewSession(t, service, "warm-writer-failure")
	if _, err := service.RunReview(context.Background(), "review-warm-writer-failure", RunReviewRequest{SessionID: second.ID, ExpectedRevision: second.Revision}); err == nil {
		t.Fatal("review proceeded without proving warm writer cleanup")
	}
}

func TestSessionServiceRunReviewRejectsDetachedHeadWithoutRetry(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, _ := gitrepo.NewCommitted(t)
	service := newReviewTestService(t, repo, 1<<20, nil)
	defer service.Stop()
	sess := createReviewSession(t, service, "detached")
	sessionWorkspaceGit(t, sess.Workspace, "checkout", "--quiet", "--detach", "HEAD")

	_, err := service.RunReview(
		context.Background(), "review-detached",
		RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision},
	)
	if session.CodeOf(err) != session.CodeInvalidSessionState ||
		!strings.Contains(err.Error(), "bound branch") ||
		!strings.Contains(err.Error(), sess.ForkName) {
		t.Fatalf("detached review error = %v", err)
	}
}

func TestSessionServiceRunReviewDoesNotMisclassifyGitFailureAsDetached(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, _ := gitrepo.NewCommitted(t)
	service := newReviewTestService(t, repo, 1<<20, nil)
	defer service.Stop()
	sess := createReviewSession(t, service, "corrupt-head")
	gitDir := gitOut(sess.Workspace, "rev-parse", "--git-dir")
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(sess.Workspace, gitDir)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("not a valid HEAD\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := service.RunReview(
		context.Background(), "review-corrupt-head",
		RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision},
	)
	if err == nil || session.CodeOf(err) == session.CodeInvalidSessionState ||
		strings.Contains(err.Error(), "bound branch") {
		t.Fatalf("corrupt HEAD error = %v", err)
	}
}

func TestSessionServiceRunReviewUsesConfiguredRemoteParent(t *testing.T) {
	seed, seedGit := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(seed, "version.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedGit("add", "version.txt")
	seedGit("commit", "-qm", "v1")
	seedGit("branch", "-M", "main")
	base := gitOut(seed, "rev-parse", "HEAD")
	remote := filepath.Join(t.TempDir(), "remote.git")
	runGitTest(t, "", "init", "-q", "--bare", remote)
	seedGit("remote", "add", "origin", remote)
	seedGit("push", "-q", "-u", "origin", "main")

	var gateCalls int
	service := newReviewTestService(t, seed, 1<<20, ReviewGateFunc(func(_ context.Context, request ReviewGateRequest) (ReviewGateResult, error) {
		gateCalls++
		for path, want := range map[string]string{"version.txt": "v2\n", "change.txt": "reviewed\n"} {
			data, err := os.ReadFile(filepath.Join(request.Candidate, path))
			if err != nil || string(data) != want {
				t.Errorf("candidate %s=%q, %v", path, data, err)
			}
		}
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "remote-parent")
	if sess.BaseCommit != base {
		t.Fatalf("captured base=%s, want v1 %s", sess.BaseCommit, base)
	}
	savedJob, err := workerproto.DecodeJobSpec(sess.JobDocument)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.Workspace, "change.txt"), []byte("reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "review change")

	// The remote advances AFTER admission and task work. Returning the saved
	// admission head cannot pass: review must refresh its frozen source authority.
	if err := os.WriteFile(filepath.Join(seed, "version.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedGit("commit", "-qam", "v2")
	seedGit("push", "-q", "origin", "main")
	remoteHead := gitOut(seed, "rev-parse", "HEAD")
	parentBefore, sourceBefore := reviewSourceSnapshot(seed), reviewSourceSnapshot(sess.Workspace)
	refreshCalls := 0
	service.sourceRefresher = func(ctx context.Context, jobRef string, source workerproto.JobSource, staged string) (string, error) {
		refreshCalls++
		if jobRef != savedJob.JobRef || !reflect.DeepEqual(source, *savedJob.Source) || staged != sess.Repository || staged == seed || staged == sess.Workspace {
			t.Errorf("refresh lost frozen authority: %q %+v %q", jobRef, source, staged)
		}
		const ref = "refs/coop/review-default"
		cmd := exec.CommandContext(ctx, "git", "-C", staged, "fetch", "--quiet", "--no-tags", remote, "+"+source.Binding.DefaultRef+":"+ref)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("refresh: %s: %w", out, err)
		}
		return sessionWorkspaceCommitContext(ctx, staged, ref)
	}
	dossier, err := service.RunReview(context.Background(), "review-remote-parent", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	// Admission and the post-gate freshness check both refresh the same authority.
	if refreshCalls != 2 || gateCalls != 1 || dossier.ParentHead != remoteHead || !dossier.Publishable || dossier.Rebase != ReviewRebaseClean {
		t.Fatalf("refreshed review=%+v, refreshes=%d gates=%d, want v2 %s", dossier, refreshCalls, gateCalls, remoteHead)
	}
	if got := reviewSourceSnapshot(seed); got != parentBefore {
		t.Fatal("review mutated controller source")
	}
	if got := reviewSourceSnapshot(sess.Workspace); got != sourceBefore {
		t.Fatal("review mutated task source")
	}
	bound, err := service.Store().GetSession(context.Background(), sess.ID)
	if err != nil || bound.BaseCommit != base || !bytes.Equal(bound.JobDocument, sess.JobDocument) || bound.JobDigest != sess.JobDigest {
		t.Fatalf("review rewrote frozen admission: %+v %v", bound, err)
	}
}

// An old task updated onto main could not publish. Replaying the already
// integrated release bumps conflicted on a file the task never changed.
func TestSessionReviewSkipsIntegratedHistoryAfterTaskRebase(t *testing.T) {
	for _, moves := range []bool{false, true} {
		t.Run(fmt.Sprintf("parent-moved-%t", moves), func(t *testing.T) {
			checkRebasedTask(t, moves)
		})
	}
}

func checkRebasedTask(t *testing.T, moves bool) {
	t.Helper()
	repo, git := gitrepo.New(t)
	bump := func(version string) {
		t.Helper()
		sessionWorkspaceWrite(t, filepath.Join(repo, "version.txt"), version+"\n")
		git("add", "version.txt")
		git("commit", "-qm", "release "+version)
	}
	bump("one")
	gates := 0
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(_ context.Context, req ReviewGateRequest) (ReviewGateResult, error) {
		gates++
		files := map[string]string{"version.txt": "three", "alert.txt": "task"}
		if moves {
			files["other.txt"] = "current"
		}
		for file, want := range files {
			got, err := os.ReadFile(filepath.Join(req.Candidate, file))
			if err != nil || strings.TrimSpace(string(got)) != want {
				t.Errorf("reviewed %s = %q, %v, want %q", file, got, err, want)
			}
		}
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "integrated-parent")
	bump("two")
	bump("three")
	sessionWorkspaceGit(t, sess.Workspace, "fetch", "-q", "--no-tags", repo, "HEAD")
	sessionWorkspaceGit(t, sess.Workspace, "rebase", "FETCH_HEAD")
	sessionWorkspaceWrite(t, filepath.Join(sess.Workspace, "alert.txt"), "task\n")
	sessionWorkspaceGit(t, sess.Workspace, "add", "alert.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "task change")
	sourceBefore := reviewSourceSnapshot(sess.Workspace)
	if moves {
		// A matching patch that was later reverted must not hide the task.
		sessionWorkspaceWrite(t, filepath.Join(repo, "alert.txt"), "task\n")
		git("add", "alert.txt")
		git("commit", "-qm", "independent change")
		git("revert", "--no-edit", "HEAD")
		sessionWorkspaceWrite(t, filepath.Join(repo, "other.txt"), "current\n")
		git("add", "other.txt")
		git("commit", "-qm", "unrelated deployment")
	}
	parent := gitOut(repo, "rev-parse", "HEAD")
	dossier, err := service.RunReview(t.Context(), "review-integrated-parent", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil || dossier.Rebase != ReviewRebaseClean || !dossier.Publishable || gates != 1 {
		t.Fatalf("rebase = %q, publishable = %v, gates = %d, err = %v", dossier.Rebase, dossier.Publishable, gates, err)
	}
	if dossier.CreationBase != sess.BaseCommit || dossier.ParentHead != parent || reviewSourceSnapshot(sess.Workspace) != sourceBefore {
		t.Fatal("review changed the admission base, parent or task source")
	}
	if bytes.Count(dossier.Patch, []byte("diff --git ")) != 1 || !bytes.Contains(dossier.Patch, []byte("a/alert.txt b/alert.txt")) {
		t.Fatalf("want only the task's change, got %q", dossier.Patch)
	}
}

func TestSessionServiceRunReviewUsesCapturedBaseAfterParentHistoryRewrite(t *testing.T) {
	repo, git := gitrepo.New(t)
	sessionWorkspaceWrite(t, filepath.Join(repo, "old.txt"), "discarded\n")
	git("add", "old.txt")
	git("commit", "-qm", "original base")
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(_ context.Context, _ ReviewGateRequest) (ReviewGateResult, error) {
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "rewritten-parent")
	if err := os.WriteFile(filepath.Join(sess.Workspace, "change.txt"), []byte("reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "task-local change")

	// Model a rebased/force-pushed parent with no shared first-parent history. The review must replay
	// only the task-local commits after the session's captured creation base.
	git("checkout", "-q", "--orphan", "rewritten")
	git("rm", "-qf", "old.txt")
	git("commit", "-q", "--allow-empty", "-m", "rewritten parent")

	dossier, err := service.RunReview(
		context.Background(),
		"review-rewritten-parent",
		RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !dossier.Publishable || dossier.Rebase != ReviewRebaseClean {
		t.Fatalf("rewritten-parent review = %+v", dossier)
	}
	if !bytes.Contains(dossier.Patch, []byte("change.txt")) || bytes.Contains(dossier.Patch, []byte("old.txt")) {
		t.Fatalf("candidate patch = %q", dossier.Patch)
	}
}

func TestSessionServiceRunReviewAllowsBuildOutputButRejectsSourceMutation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		gateWrite   func(*testing.T, string)
		wantPublish bool
	}{
		{
			name: "ignored build output",
			gateWrite: func(t *testing.T, candidate string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(candidate, "build"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(candidate, "build", "result"), []byte("ok\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantPublish: true,
		},
		{
			name: "changed check base",
			gateWrite: func(t *testing.T, candidate string) {
				sessionWorkspaceGit(t, candidate, "update-ref", "refs/coop/session-parent", "HEAD")
			},
		},
		{
			name: "tracked mutation hidden by index",
			gateWrite: func(t *testing.T, candidate string) {
				sessionWorkspaceGit(t, candidate, "update-index", "--assume-unchanged", "change.txt")
				if err := os.WriteFile(filepath.Join(candidate, "change.txt"), []byte("not the reviewed file\n"), 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unfinished operation with clean files",
			gateWrite: func(t *testing.T, candidate string) {
				if err := os.WriteFile(filepath.Join(candidate, ".git", "MERGE_HEAD"), []byte("pending\n"), 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "staged change with restored files",
			gateWrite: func(t *testing.T, candidate string) {
				file := filepath.Join(candidate, "change.txt")
				if err := os.WriteFile(file, []byte("only in index\n"), 0644); err != nil {
					t.Fatal(err)
				}
				sessionWorkspaceGit(t, candidate, "add", "change.txt")
				if err := os.WriteFile(file, []byte("reviewed\n"), 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "tracked source mutation",
			gateWrite: func(t *testing.T, candidate string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(candidate, "change.txt"), []byte("mutated by gate\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "untracked source mutation",
			gateWrite: func(t *testing.T, candidate string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(candidate, "unexpected.txt"), []byte("created by gate\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("/build/\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", ".gitignore")
			git("commit", "-qm", "base")
			service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(_ context.Context, request ReviewGateRequest) (ReviewGateResult, error) {
				tc.gateWrite(t, request.Candidate)
				return ReviewGateResult{Configured: true, Passed: true}, nil
			}))
			defer service.Stop()
			sess := createReviewSession(t, service, strings.ReplaceAll(tc.name, " ", "-"))
			if err := os.WriteFile(filepath.Join(sess.Workspace, "change.txt"), []byte("reviewed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
			sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "review change")

			dossier, err := service.RunReview(context.Background(), "review-"+strings.ReplaceAll(tc.name, " ", "-"), RunReviewRequest{
				SessionID: sess.ID, ExpectedRevision: sess.Revision,
			})
			if err != nil {
				t.Fatal(err)
			}
			if dossier.Publishable != tc.wantPublish {
				t.Fatalf("publishable = %t, reasons = %v", dossier.Publishable, dossier.NotPublishableReasons)
			}
			if !tc.wantPublish && !containsReviewReason(dossier.NotPublishableReasons, "gate_modified_candidate") {
				t.Fatalf("reasons = %v, want gate_modified_candidate", dossier.NotPublishableReasons)
			}
		})
	}
}

func TestSessionServiceRunReviewGateOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		gate          ReviewGateResult
		wantGate      ReviewGateStatus
		wantPublish   bool
		wantReason    string
		wantGateError string
		noGate        bool
	}{
		{name: "absent", noGate: true, wantGate: ReviewGateNone, wantReason: "gate_not_configured"},
		{name: "none", gate: ReviewGateResult{}, wantGate: ReviewGateNone, wantReason: "gate_not_configured"},
		{name: "red", gate: ReviewGateResult{Configured: true}, wantGate: ReviewGateFailed, wantReason: "gate_failed"},
		{name: "startup", gate: ReviewGateResult{Configured: true, StartupError: "runtime unavailable\nsecret"}, wantGate: ReviewGateStartupError, wantReason: "gate_startup_error", wantGateError: "runtime unavailable secret"},
		{name: "green", gate: ReviewGateResult{Configured: true, Passed: true}, wantGate: ReviewGatePassed, wantPublish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := gitrepo.NewCommitted(t)
			service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
				return tc.gate, nil
			}))
			if tc.noGate {
				service.reviewGate = nil
			}
			defer service.Stop()
			sess := createReviewSession(t, service, tc.name)
			if err := os.WriteFile(filepath.Join(sess.Workspace, "change.txt"), []byte("reviewed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
			sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "review change")
			dossier, err := service.RunReview(context.Background(), "review-"+tc.name, RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
			if err != nil {
				t.Fatal(err)
			}
			if dossier.Gate != tc.wantGate || dossier.Publishable != tc.wantPublish {
				t.Fatalf("review dossier = %+v", dossier)
			}
			if tc.wantReason != "" && !containsReviewReason(dossier.NotPublishableReasons, tc.wantReason) {
				t.Fatalf("reasons = %v, want %q", dossier.NotPublishableReasons, tc.wantReason)
			}
			if dossier.GateError != tc.wantGateError {
				t.Fatalf("gate error = %q, want %q", dossier.GateError, tc.wantGateError)
			}
		})
	}
}

func TestSessionServiceRunReviewConflictAndDirtyReject(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		repo, git := gitrepo.New(t)
		if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-qm", "base")
		service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
			t.Fatal("gate ran on rebase conflict")
			return ReviewGateResult{}, nil
		}))
		defer service.Stop()
		sess := createReviewSession(t, service, "conflict")
		if err := os.WriteFile(filepath.Join(sess.Workspace, "shared.txt"), []byte("fork\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sessionWorkspaceGit(t, sess.Workspace, "add", "shared.txt")
		sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "fork conflict")
		if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("parent\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "shared.txt")
		git("commit", "-qm", "parent conflict")
		parentBefore, sourceBefore := reviewSourceSnapshot(repo), reviewSourceSnapshot(sess.Workspace)
		dossier, err := service.RunReview(context.Background(), "review-conflict", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
		if err != nil || dossier.Rebase != ReviewRebaseConflict || dossier.Gate != ReviewGateNotRun || dossier.CandidateHead != "" || dossier.CandidateTree != "" || dossier.Publishable {
			t.Fatalf("conflict review = %+v, err=%v", dossier, err)
		}
		if got := reviewSourceSnapshot(repo); got != parentBefore {
			t.Fatalf("parent changed on conflict:\nbefore=%s\nafter=%s", parentBefore, got)
		}
		if got := reviewSourceSnapshot(sess.Workspace); got != sourceBefore {
			t.Fatalf("source changed on conflict:\nbefore=%s\nafter=%s", sourceBefore, got)
		}
	})

	t.Run("dirty", func(t *testing.T) {
		repo, _ := gitrepo.NewCommitted(t)
		service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
			t.Fatal("gate ran for dirty source")
			return ReviewGateResult{}, nil
		}))
		defer service.Stop()
		sess := createReviewSession(t, service, "dirty")
		if err := os.WriteFile(filepath.Join(sess.Workspace, "untracked.txt"), []byte("dirty\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := service.RunReview(context.Background(), "review-dirty", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
		if session.CodeOf(err) != session.CodeInvalidSessionState ||
			!strings.Contains(err.Error(), "clean committed task workspace") {
			t.Fatalf("dirty review err = %v", err)
		}
		op, err := service.Store().GetOperation(context.Background(), "review-dirty")
		if err != nil || op.State != session.OperationFailed {
			t.Fatalf("dirty operation = %+v, err=%v", op, err)
		}
	})
}

func TestSessionServiceRunReviewMovementMakesDossierNonPublishable(t *testing.T) {
	repo, git := gitrepo.NewCommitted(t)
	var moved atomic.Bool
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		if moved.Swap(true) {
			return ReviewGateResult{Configured: true, Passed: true}, nil
		}
		if err := os.WriteFile(filepath.Join(repo, "parent-moved.txt"), []byte("parent\n"), 0o644); err != nil {
			return ReviewGateResult{}, err
		}
		git("add", "parent-moved.txt")
		git("commit", "-qm", "parent moved")
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "movement")
	if err := os.WriteFile(filepath.Join(sess.Workspace, "fork-moved.txt"), []byte("fork\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "fork-moved.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "fork moved")
	// The source move is made by the gate callback through the candidate's bound source path
	// after the service has captured its immutable intent.
	gate := service.reviewGate
	service.reviewGate = ReviewGateFunc(func(ctx context.Context, request ReviewGateRequest) (ReviewGateResult, error) {
		result, err := gate.Run(ctx, request)
		if err != nil {
			return result, err
		}
		if err := os.WriteFile(filepath.Join(sess.Workspace, "source-moved.txt"), []byte("source\n"), 0o644); err != nil {
			return ReviewGateResult{}, err
		}
		sessionWorkspaceGit(t, sess.Workspace, "add", "source-moved.txt")
		sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "source moved")
		return result, nil
	})
	dossier, err := service.RunReview(context.Background(), "review-movement", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil || dossier.Publishable || !containsReviewReason(dossier.NotPublishableReasons, "parent_moved") || !containsReviewReason(dossier.NotPublishableReasons, "source_moved") {
		t.Fatalf("movement review = %+v, err=%v", dossier, err)
	}
}

func TestSessionReviewIntentUsesCapturedObjectsBeforePublishabilityCheck(t *testing.T) {
	repo, git := gitrepo.NewCommitted(t)
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "captured-objects")
	if err := os.WriteFile(filepath.Join(sess.Workspace, "captured.txt"), []byte("captured\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "captured.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "captured source")
	op, replay, err := service.Store().ReserveOperation(context.Background(), "RunReview", "review-captured", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil || replay {
		t.Fatalf("reserve review = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent, err := service.captureReviewIntent(context.Background(), op.ID, RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	intentData, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().MarkOperationRunning(context.Background(), op.ID, intentData); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "parent-moved.txt"), []byte("parent moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "parent-moved.txt")
	git("commit", "-qm", "parent moved")
	if err := os.WriteFile(filepath.Join(sess.Workspace, "source-moved.txt"), []byte("source moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "source-moved.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "source moved")

	dossier, err := service.executeReviewIntent(context.Background(), op, intent)
	if err != nil {
		t.Fatal(err)
	}
	if dossier.ParentHead != intent.ParentHead || dossier.ParentTree != intent.ParentTree || dossier.SourceHead != intent.SourceHead || dossier.SourceTree != intent.SourceTree {
		t.Fatalf("review evidence moved with refs: dossier=%+v intent=%+v", dossier, intent)
	}
	if !bytes.Contains(dossier.Patch, []byte("captured.txt")) || bytes.Contains(dossier.Patch, []byte("source-moved.txt")) {
		t.Fatalf("captured candidate patch = %q", dossier.Patch)
	}
	if dossier.Publishable || !containsReviewReason(dossier.NotPublishableReasons, "parent_moved") || !containsReviewReason(dossier.NotPublishableReasons, "source_moved") {
		t.Fatalf("captured movement publishability = %+v", dossier)
	}
}

// A failed prepare has already removed its scratch by the time it returns, so it must hand back the
// ZERO value: a struct still naming that directory invites a caller to clean up or read a path that
// no longer exists. forkctl.prepareForkReviewCandidate zeroes its named result the same way.
func TestSessionReviewScratchIsZeroedOnFailedPrepare(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	tmp := t.TempDir()
	service := &Service{stateRoot: tmp}

	// Fails after the scratch clone exists, which is the only case where the result could leak a path.
	scratch, err := service.prepareForkReviewCandidateFromIntent(context.Background(), "op-invalid", sessionReviewIntent{
		Repository: repo, SourceBranch: "main", ParentHead: gitOut(repo, "rev-parse", "HEAD"), ParentTree: strings.Repeat("0", 40),
	})
	if err == nil {
		t.Fatal("a mismatched parent tree should fail the prepare")
	}
	if scratch != (reviewScratch{}) {
		t.Fatalf("failed prepare returned %+v, want the zero value", scratch)
	}
	assertReviewScratchEmpty(t, filepath.Join(tmp, "review-candidates", ".staging"))
}

func TestSessionServiceRunReviewResumesFrozenRunningAndUncertainIntent(t *testing.T) {
	for _, initialState := range []session.OperationState{
		session.OperationRunning,
		session.OperationUncertain,
	} {
		t.Run(string(initialState), func(t *testing.T) {
			repo, _ := gitrepo.NewCommitted(t)
			var gateCalls atomic.Int32
			service := newReviewTestService(
				t,
				repo,
				1<<20,
				ReviewGateFunc(
					func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
						gateCalls.Add(1)
						return ReviewGateResult{Configured: true, Passed: true}, nil
					},
				),
			)
			defer service.Stop()
			sess := createReviewSession(t, service, string(initialState))
			if err := os.WriteFile(
				filepath.Join(sess.Workspace, "change.txt"),
				[]byte("reviewed\n"),
				0o644,
			); err != nil {
				t.Fatal(err)
			}
			sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
			sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "review change")
			req := RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}
			key := "review-" + string(initialState)
			op, replay, err := service.Store().ReserveOperation(
				context.Background(),
				"RunReview",
				key,
				req,
			)
			if err != nil || replay {
				t.Fatalf("reserve review = %+v, replay=%v, err=%v", op, replay, err)
			}
			intent, err := service.captureReviewIntent(context.Background(), op.ID, req)
			if err != nil {
				t.Fatal(err)
			}
			intentData, err := json.Marshal(intent)
			if err != nil {
				t.Fatal(err)
			}
			if err := service.Store().MarkOperationRunning(
				context.Background(),
				op.ID,
				intentData,
			); err != nil {
				t.Fatal(err)
			}
			if initialState == session.OperationUncertain {
				if err := service.Store().MarkOperationUncertain(
					context.Background(),
					op.ID,
				); err != nil {
					t.Fatal(err)
				}
			}

			dossier, err := service.RunReview(context.Background(), key, req)
			if err != nil || !dossier.Publishable || dossier.OperationID != op.ID ||
				gateCalls.Load() != 1 {
				t.Fatalf(
					"resumed review = %+v, err=%v, gate calls=%d",
					dossier,
					err,
					gateCalls.Load(),
				)
			}
			got, err := service.Store().GetOperation(context.Background(), key)
			if err != nil || got.State != session.OperationSucceeded ||
				got.ID != op.ID {
				t.Fatalf("resumed operation = %+v, err=%v", got, err)
			}
		})
	}
}

func TestSessionServiceRunReviewMalformedRunningIntentBecomesUncertain(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	var gateCalls atomic.Int32
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		gateCalls.Add(1)
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "malformed")
	req := RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}
	op, replay, err := service.Store().ReserveOperation(
		context.Background(),
		"RunReview",
		"review-malformed",
		req,
	)
	if err != nil || replay {
		t.Fatalf("reserve malformed review = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent := []byte(`{"session_id":`)
	if err := service.Store().MarkOperationRunning(context.Background(), op.ID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RunReview(
		context.Background(),
		"review-malformed",
		req,
	); !errors.Is(err, session.ErrOperationUncertain) {
		t.Fatalf("malformed replay err = %v", err)
	}
	got, err := service.Store().GetOperation(context.Background(), "review-malformed")
	if err != nil || got.State != session.OperationUncertain ||
		string(got.Result) != string(intent) || gateCalls.Load() != 0 {
		t.Fatalf(
			"malformed replay operation = %+v, err=%v, gate calls=%d",
			got,
			err,
			gateCalls.Load(),
		)
	}
}

func TestSessionServiceRunReviewConcurrentReplayWaitsForFirst(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var gateCalls atomic.Int32
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		if gateCalls.Add(1) == 1 {
			close(started)
		}
		<-release
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "concurrent")
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	if err := os.WriteFile(filepath.Join(sess.Workspace, "change.txt"), []byte("reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "review change")

	type result struct {
		dossier ReviewDossier
		err     error
	}
	req := RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}
	results := make(chan result, 2)
	var callers sync.WaitGroup
	callers.Add(2)
	go func() {
		defer callers.Done()
		dossier, err := service.RunReview(context.Background(), "review-concurrent", req)
		results <- result{dossier: dossier, err: err}
	}()
	select {
	case <-started:
	case early := <-results:
		t.Fatalf("review ended before gate entry: %+v, %v", early.dossier, early.err)
	case <-time.After(wait.Deadline):
		t.Fatal("review did not enter gate")
	}
	go func() {
		defer callers.Done()
		dossier, err := service.RunReview(context.Background(), "review-concurrent", req)
		results <- result{dossier: dossier, err: err}
	}()
	select {
	case got := <-results:
		t.Fatalf("duplicate review returned before the first completed: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	callers.Wait()
	close(results)

	var dossiers []ReviewDossier
	for got := range results {
		if got.err != nil {
			t.Fatal(got.err)
		}
		dossiers = append(dossiers, got.dossier)
	}
	if len(dossiers) != 2 || !reflect.DeepEqual(dossiers[0], dossiers[1]) || gateCalls.Load() != 1 {
		t.Fatalf("concurrent review results = %+v, gate calls=%d", dossiers, gateCalls.Load())
	}
}

func TestSessionServiceRunReviewKeepsBoundedPreviewAndExactCandidate(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	service := newReviewTestService(t, repo, 48, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "truncated")
	// Just over the 64 MiB a review's retained artifact was once capped at.
	if err := os.WriteFile(filepath.Join(sess.Workspace, "large.txt"), []byte(strings.Repeat("large review line\n", (64<<20)/18+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "large.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "large review")
	dossier, err := service.RunReview(context.Background(), "review-truncated", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil || !dossier.PatchTruncated || !dossier.Publishable ||
		len(dossier.NotPublishableReasons) != 0 || len(dossier.Patch) > 48 ||
		!dossier.CandidateRetained {
		t.Fatalf("truncated review = %+v, err=%v", dossier, err)
	}
	retained, artifactDossier, err := service.retainedReviewCandidate(context.Background(), dossier.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(artifactDossier, dossier) || !strings.Contains(gitOut(retained, "show", dossier.CandidateHead+":large.txt"), "large review line") {
		t.Fatal("retained candidate does not match the complete reviewed result")
	}
	if pathExists(filepath.Join(retained, "large.txt")) {
		t.Fatal("retaining a candidate duplicated its working tree")
	}
	if data, err := json.Marshal(dossier); err != nil || len(data) > session.MaxOperationResultBytes {
		t.Fatalf("truncated dossier size = %d, err=%v", len(data), err)
	}
}

func TestSessionReviewArtifactIsRemovedWithDiscardedSession(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	service := newReviewTestService(
		t,
		repo,
		48,
		ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
			return ReviewGateResult{Configured: true, Passed: true}, nil
		}),
	)
	defer service.Stop()
	sess := createReviewSession(t, service, "artifact-gc")
	if err := os.WriteFile(
		filepath.Join(sess.Workspace, "change.txt"),
		[]byte("review artifact cleanup\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "artifact cleanup")
	dossier, err := service.RunReview(
		context.Background(),
		"review-artifact-gc",
		RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision},
	)
	if err != nil {
		t.Fatal(err)
	}
	artifactPath := filepath.Join(
		service.stateRoot,
		"review-candidates",
		dossier.OperationID,
	)
	if !pathExists(artifactPath) {
		t.Fatal("review artifact was not created")
	}
	// A second review retained its candidate but lost its completion write.
	// Ownership comes from the durable intent, not a completed resource receipt.
	pending, _, err := service.Store().ReserveOperation(context.Background(), "RunReview", "interrupted-artifact-gc", nil)
	if err != nil {
		t.Fatal(err)
	}
	intent, _ := json.Marshal(sessionReviewIntent{SessionID: sess.ID})
	if err := service.Store().MarkOperationRunning(context.Background(), pending.ID, intent); err != nil {
		t.Fatal(err)
	}
	pendingPath, err := service.reviewCandidatePath(pending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(pendingPath, 0700); err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(
		context.Background(),
		"close-artifact-gc",
		session.CloseSessionRequest{
			SessionID: sess.ID, ExpectedRevision: sess.Revision,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := service.PlanDiscard(
		context.Background(),
		"plan-artifact-gc",
		PlanDiscardRequest{
			SessionID: sess.ID, ExpectedRevision: closed.Revision,
			AcceptUnmerged: true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Discard(
		context.Background(),
		"discard-artifact-gc",
		DiscardRequest{PlanOperationID: plan.OperationID},
	); err != nil {
		t.Fatal(err)
	}
	if pathExists(artifactPath) {
		t.Fatal("review artifact remained after session discard")
	}
	if pathExists(pendingPath) {
		t.Fatal("interrupted review candidate remained after discard")
	}
	if op, err := service.Store().GetOperationByID(context.Background(), pending.ID); err != nil || op.State != session.OperationFailed {
		t.Fatal("discard did not settle interrupted review custody")
	}
}

func TestExistingPullReviewPreservesHumanCommitsOnItsPinnedParent(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "default")
	base := gitOut(repo, "rev-parse", "HEAD")
	git("checkout", "-qb", "human-pr")
	if err := os.WriteFile(filepath.Join(repo, "original.txt"), []byte("human change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "original.txt")
	git("commit", "-qm", "human change")
	selected := gitOut(repo, "rev-parse", "HEAD")
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(_ context.Context, request ReviewGateRequest) (ReviewGateResult, error) {
		content, err := os.ReadFile(filepath.Join(request.Candidate, "original.txt"))
		if err != nil || string(content) != "human change\n" {
			t.Errorf("review lost the original PR change: %q, %v", content, err)
		}
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	service.pullSource(t, repo, 42, selected, base, base)
	sess := createReviewSession(t, service, "existing-pr")
	if err := os.WriteFile(filepath.Join(sess.Workspace, "fix.txt"), []byte("selected fix\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "fix.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "selected fix")
	git("checkout", "-q", "main")
	git("commit", "--allow-empty", "-qm", "default advanced")
	req := RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, ParentHead: selected}
	dossier, err := service.RunReview(context.Background(), "review-existing-pr", req)
	if err != nil || !dossier.Publishable || dossier.ParentHead != selected {
		t.Fatalf("pinned review = %+v, %v", dossier, err)
	}
	if bytes.Contains(dossier.Patch, []byte("original.txt")) || !bytes.Contains(dossier.Patch, []byte("fix.txt")) {
		t.Fatalf("review must contain only the fix above the original head: %q", dossier.Patch)
	}
	publication := workerproto.PublishRequest{Mode: "existing_pull_request", AuthorizationRef: "selected-findings",
		CandidateHead: dossier.CandidateHead, CandidateTree: dossier.CandidateTree, Branch: "human-pr", BaseBranch: "main",
		ExpectedHead: selected, PullRequestNumber: 42, Title: "Unused", Body: "Unused"}
	service.reviewPublisher = func(_ context.Context, directory string, intent workerproto.PublishIntent) (workerproto.PublishResult, error) {
		if gitOut(directory, "show", "HEAD:original.txt") != "human change" || gitOut(directory, "show", "HEAD:fix.txt") != "selected fix" {
			t.Error("publication lost the author's work or the selected fix")
		}
		return workerproto.PublishResult{Status: "published", Receipt: &workerproto.PublicationReceipt{
			Repository: intent.Repository.RepositoryRef, BranchRef: "refs/heads/human-pr", CandidateTree: dossier.CandidateTree,
			CommitSHA: dossier.CandidateHead, PullRequestNumber: 42, PullRequestURL: "https://github.com/" + intent.Repository.GitHubRepository + "/pull/42",
		}}, nil
	}
	op, err := service.PublishReview(t.Context(), "publish-existing-pr", sess.ID, dossier.OperationID, publication)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.runPublishOperation(t.Context(), op.ID); err != nil {
		t.Fatal(err)
	}
	_, result, err := service.GetPublication(t.Context(), sess.ID, op.ID)
	if err != nil || result.Status != "published" {
		t.Fatalf("existing PR publication: %+v %v", result, err)
	}
	req.ParentHead = base
	if _, err := service.RunReview(context.Background(), "review-existing-pr", req); session.CodeOf(err) != session.CodeIdempotencyConflict {
		t.Fatalf("changing a saved review parent = %v", err)
	}
	if _, err := service.RunReview(context.Background(), "review-wrong-parent", req); err == nil {
		t.Fatal("review accepted a parent outside its admitted source")
	}
}

func newReviewTestService(t *testing.T, repo string, maxPatchBytes int, gate ReviewGate) *sessionFixture {
	t.Helper()
	service := newSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), ReviewGate: gate,
		Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) { return turn, nil }),
	}, repo)
	service.Job.Limits.MaxPatchBytes = maxPatchBytes
	return service
}

func createReviewSession(t *testing.T, service *sessionFixture, task string) session.Session {
	t.Helper()
	sess, err := service.CreateRemoteSession(context.Background(), "create-"+task, service.request(t, task))
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func containsReviewReason(reasons []string, want string) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}

// 2026-09-30: every controller review of a repository with a gate stopped
// before its gate started, "resolve trusted review base commit". The
// worker-owned checker (forkctl.ReviewControllerJob) reads the trusted base
// it hands the gate as COOP_REVIEW_BASE from the candidate's
// refs/coop/session-parent, and the candidate a review prepares never had that
// ref; only tests that build a candidate by hand set it. Ryker's emisar task
// could not open its pull request, however often its review was asked again.
// 2026-09-30: once the review reached emisar's gate, its dependency-age check refused to run,
// "base ref \"origin/main\" does not resolve; fetch it ... refusing to skip the age check". A CI
// checkout and a developer's clone both name the default branch as origin/<branch>; the candidate
// a review prepares named none, so Ryker's emisar task still could not open its pull request.
func TestSessionReviewCandidateNamesTheDefaultBranchForTheGate(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	var named string
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(_ context.Context, request ReviewGateRequest) (ReviewGateResult, error) {
		named = strings.TrimSpace(gitOut(request.Candidate, "rev-parse", "--verify", "--quiet", "origin/main^{commit}"))
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	binding := service.Job.Source.Binding
	if binding.DefaultRef != "refs/heads/main" {
		t.Fatalf("fixture default branch = %q, want refs/heads/main", binding.DefaultRef)
	}
	// The worker's stager keeps what it fetched as origin/* beside a detached HEAD, with no
	// local branch, and a clone never copies another repository's origin/* refs.
	key, err := service.Job.Source.StagingKey()
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(service.stateRoot, "job-sources", key, "repository")
	for _, args := range [][]string{
		{"update-ref", "--no-deref", "HEAD", binding.DefaultCommit},
		{"update-ref", "refs/remotes/origin/main", binding.DefaultCommit},
		{"update-ref", "-d", "refs/heads/main"},
	} {
		if output, err := exec.Command("git", append([]string{"-C", staged}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, output)
		}
	}
	sess := createReviewSession(t, service, "default-branch")
	if err := os.WriteFile(filepath.Join(sess.Workspace, "change.txt"), []byte("reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "review change")

	if _, err := service.RunReview(context.Background(), "review-default-branch", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}); err != nil {
		t.Fatal(err)
	}
	if named == "" || named != binding.DefaultCommit {
		t.Fatalf("the gate's candidate names origin/main %q, want the pinned default commit %q", named, binding.DefaultCommit)
	}
}

func TestSessionReviewCandidateNamesItsTrustedParentForTheGate(t *testing.T) {
	repo, _ := gitrepo.NewCommitted(t)
	var named string
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(_ context.Context, request ReviewGateRequest) (ReviewGateResult, error) {
		named = strings.TrimSpace(gitOut(request.Candidate, "rev-parse", "--verify", "--quiet", "refs/coop/session-parent^{commit}"))
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "trusted-parent")
	if err := os.WriteFile(filepath.Join(sess.Workspace, "change.txt"), []byte("reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "change.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "review change")

	dossier, err := service.RunReview(context.Background(), "review-trusted-parent", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if named == "" || named != dossier.ParentHead {
		t.Fatalf("the gate's candidate names trusted parent %q, want the parent it was rebased onto %q", named, dossier.ParentHead)
	}
	if dossier.Gate != ReviewGatePassed || !dossier.Publishable {
		t.Fatalf("review with a named parent = %+v", dossier)
	}
}

// 2026-11-19: a controller's 403 to the source grant a review or a changes read asks for answered
// 503 repository_unavailable, which a controller reads as "try again later". The 403 is for good.
func TestRefusedSourceGrantAnswersAsPermanent(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "base")
	service := newReviewTestService(t, repo, 1024, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		return ReviewGateResult{Configured: true, Passed: true}, nil
	}))
	defer service.Stop()
	sess := createReviewSession(t, service, "refused-grant")
	for _, tc := range []struct {
		name   string
		err    error
		code   session.ErrorCode
		status int
	}{
		{"refused", fmt.Errorf("fetch grant: %w", workerproto.ErrSourceGrantRefused), session.CodeInvalidSessionState, http.StatusConflict},
		{"unavailable", errors.New("controller body request returned HTTP 503"), session.CodeRepositoryUnavailable, http.StatusServiceUnavailable},
	} {
		service.sourceRefresher = func(context.Context, string, workerproto.JobSource, string) (string, error) { return "", tc.err }
		_, changesErr := service.GetChanges(context.Background(), sess.ID)
		_, reviewErr := service.RunReview(context.Background(), "review-"+tc.name, RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
		_, replayErr := service.RunReview(context.Background(), "review-"+tc.name, RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
		if _, _, first := sessionHTTPError(reviewErr); first != publicDetail(replayErr) {
			t.Errorf("%s review replay detail = %q, want the first answer's %q", tc.name, publicDetail(replayErr), first)
		}
		for what, err := range map[string]error{"changes": changesErr, "review": reviewErr, "review replay": replayErr} {
			if code, status, _ := sessionHTTPError(err); code != string(tc.code) || status != tc.status {
				t.Errorf("%s %s = %d %s (%v), want %d %s", tc.name, what, status, code, err, tc.status, tc.code)
			}
		}
	}
}

func publicDetail(err error) string {
	_, _, detail := sessionHTTPError(err)
	return detail
}

// 2026-11-19: an existing-PR publish of a review with no check was refused as "not based on its
// authorized head" although the head was right; the missing check was the reason.
func TestExistingPullPublishOfAnUncheckedReviewNamesTheCheck(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "default")
	base := gitOut(repo, "rev-parse", "HEAD")
	git("checkout", "-qb", "human-pr")
	git("commit", "--allow-empty", "-qm", "human change")
	selected := gitOut(repo, "rev-parse", "HEAD")
	checked := false
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		return ReviewGateResult{Configured: checked, Passed: checked}, nil
	}))
	defer service.Stop()
	service.pullSource(t, repo, 42, selected, base, base)
	sess := createReviewSession(t, service, "unchecked-existing-pr")
	sessionWorkspaceWrite(t, filepath.Join(sess.Workspace, "fix.txt"), "selected fix\n")
	sessionWorkspaceGit(t, sess.Workspace, "add", "fix.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "selected fix")
	service.reviewPublisher = func(context.Context, string, workerproto.PublishIntent) (workerproto.PublishResult, error) {
		t.Fatal("refused publication reached the publisher")
		return workerproto.PublishResult{}, nil
	}
	publish := func(key, expected string) error {
		t.Helper()
		review, err := service.RunReview(context.Background(), "review-"+key, RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, ParentHead: selected})
		if err != nil || !review.CandidateRetained || review.Publishable != checked {
			t.Fatalf("review %s = %+v, %v", key, review, err)
		}
		_, err = service.PublishReview(t.Context(), "publish-"+key, sess.ID, review.OperationID, workerproto.PublishRequest{
			Mode: "existing_pull_request", AuthorizationRef: "selected-findings", CandidateHead: review.CandidateHead, CandidateTree: review.CandidateTree,
			Branch: "human-pr", BaseBranch: "main", ExpectedHead: expected, PullRequestNumber: 42, Title: "Unused", Body: "Unused"})
		return err
	}
	if err := publish("unchecked", selected); session.CodeOf(err) != session.CodeInvalidRequest || !strings.Contains(err.Error(), "check passed") {
		t.Fatalf("unchecked existing PR publish = %v, want a refusal that names the check", err)
	}
	checked = true
	review, err := service.RunReview(t.Context(), "review-green", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, ParentHead: selected})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.publicationCandidate(t.Context(), workerproto.PublishIntent{
		SessionID: sess.ID, ReviewOperationID: review.OperationID, JobDigest: review.JobDigest,
		Request: workerproto.PublishRequest{Mode: "existing_pull_request", CheckOverride: true, ExpectedHead: selected, CandidateHead: review.CandidateHead, CandidateTree: review.CandidateTree},
	})
	if session.CodeOf(err) != session.CodeInvalidRequest {
		t.Fatalf("green review should use the ordinary checked path: %v", err)
	}
	if err := publish("moved-head", base); session.CodeOf(err) != session.CodeInvalidRequest || !strings.Contains(err.Error(), "not based on its authorized head") {
		t.Fatalf("existing PR publish on another head = %v, want the head refusal", err)
	}
}

// A missing check once stranded an otherwise retained fix on its worker. An
// explicit controller decision may hand that one check to CI on the same PR.
func TestApprovedExistingPRMayHandItsOnlyFailedOrMissingCheckToCI(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "--allow-empty", "-qm", "default")
	base := gitOut(repo, "rev-parse", "HEAD")
	git("checkout", "-qb", "human-pr")
	git("commit", "--allow-empty", "-qm", "human change")
	selected := gitOut(repo, "rev-parse", "HEAD")
	var gate ReviewGateResult
	service := newReviewTestService(t, repo, 1<<20, ReviewGateFunc(func(context.Context, ReviewGateRequest) (ReviewGateResult, error) {
		return gate, nil
	}))
	defer service.Stop()
	service.pullSource(t, repo, 42, selected, base, base)
	sess := createReviewSession(t, service, "approved-check")
	sessionWorkspaceWrite(t, filepath.Join(sess.Workspace, "fix.txt"), "selected fix\n")
	sessionWorkspaceGit(t, sess.Workspace, "add", "fix.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "selected fix")

	for _, tc := range []struct {
		name   string
		result ReviewGateResult
	}{
		{"missing", ReviewGateResult{}},
		{"failed", ReviewGateResult{Configured: true}},
		{"unavailable", ReviewGateResult{StartupError: "check runner unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate = tc.result
			review, err := service.RunReview(t.Context(), "review-"+tc.name, RunReviewRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, ParentHead: selected})
			if err != nil || !review.CandidateRetained || review.Publishable {
				t.Fatalf("expected a retained review with an unsuccessful check: %+v, %v", review, err)
			}
			req := workerproto.PublishRequest{Mode: "existing_pull_request", AuthorizationRef: "approval:one", CandidateHead: review.CandidateHead, CandidateTree: review.CandidateTree, Branch: "human-pr", BaseBranch: "main", ExpectedHead: selected, PullRequestNumber: 42, Title: "Selected fix", Body: "Selected fix"}
			intent := workerproto.PublishIntent{SessionID: sess.ID, ReviewOperationID: review.OperationID, JobDigest: review.JobDigest, Request: req}
			if _, err := service.publicationCandidate(t.Context(), intent); err == nil {
				t.Fatal("an ordinary grant accepted a blocked change")
			}
			intent.Request.CheckOverride = true
			if dir, err := service.publicationCandidate(t.Context(), intent); err != nil || dir == "" {
				t.Fatalf("approved push must use the retained candidate: %v", err)
			}
			intent.Request.ExpectedHead = base
			if _, err := service.publicationCandidate(t.Context(), intent); err == nil {
				t.Fatal("approval transferred to a different head")
			}
		})
	}
}

func TestCIHandoffRequiresTheSoleReasonToMatchTheLocalCheck(t *testing.T) {
	for _, tc := range []struct {
		gate    ReviewGateStatus
		reasons []string
	}{
		{ReviewGateFailed, []string{"gate_failed", "gate_modified_candidate"}},
		{ReviewGateFailed, []string{"gate_not_configured"}},
		{ReviewGateNone, []string{"source_moved"}},
		{ReviewGateNotRun, []string{"rebase_conflict"}},
		{ReviewGatePassed, []string{"policy_findings"}},
		{ReviewGateStartupError, nil},
	} {
		review := ReviewDossier{Gate: tc.gate, NotPublishableReasons: tc.reasons}
		if review.onlyLocalCheckBlocked() {
			t.Fatalf("cannot hand review %s %v to CI", tc.gate, tc.reasons)
		}
	}
}

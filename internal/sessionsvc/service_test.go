package sessionsvc

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/testutil/wait"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

func TestSessionServiceCreateReplayUsesPersistedIntentAndWorkspaceBase(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := gitOut(repo, "rev-parse", "HEAD")
	root := t.TempDir()
	service := newTestSessionService(t, filepath.Join(root, "state"), repo, nil)
	defer service.Stop()
	request := service.request(t, "task-1")
	op, replay, err := service.Store().ReserveOperation(context.Background(), "CreateRemoteSession", "create-1", request)
	if err != nil || replay {
		t.Fatalf("reserve create = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent, err := service.captureCreateIntent(context.Background(), op, request)
	if err != nil {
		t.Fatal(err)
	}
	intentBytes, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().MarkOperationRunning(context.Background(), op.ID, intentBytes); err != nil {
		t.Fatal(err)
	}
	git("commit", "-q", "--allow-empty", "-m", "parent advanced")
	sess, err := service.CreateRemoteSession(context.Background(), "create-1", request)
	if err != nil {
		t.Fatal(err)
	}
	if sess.BaseCommit != base || sess.ID != intent.SessionID || sess.ForkName != intent.ForkName ||
		sess.JobDigest != request.ExpectedJobDigest ||
		sess.JobRef != intent.Task ||
		sess.TurnTimeout != time.Duration(service.Job.Limits.TurnTimeoutMS)*time.Millisecond || sess.MaxPatchBytes != service.Job.Limits.MaxPatchBytes {
		t.Fatalf("replayed session = %+v, intent=%+v", sess, intent)
	}
	if got := gitOut(sess.Workspace, "rev-parse", "HEAD"); got != base {
		t.Fatalf("workspace HEAD = %s, want persisted base %s", got, base)
	}
	if !forkspace.ValidGeneration(forkspace.Generation(sess.ForkGeneration)) {
		t.Fatalf("created session has no immutable fork generation: %+v", sess)
	}
	identity, ok, err := forkspace.ReadGeneration(sess.Repository, sess.ForkName)
	if err != nil || !ok || string(identity.Generation) != sess.ForkGeneration {
		t.Fatalf("session generation authority = %+v, ok=%v err=%v", identity, ok, err)
	}
	reservation, reserved, err := forkspace.ReadWorkspaceReservation(sess.Repository, identity)
	if err != nil || !reserved || !reservation.MatchesSessionOwner(service.Store().ID(), sess.ID) {
		t.Fatalf("session workspace reservation = %+v, reserved=%v err=%v", reservation, reserved, err)
	}
	if owned, err := service.Store().OwnsSessionFork(context.Background(), sess.ID); err != nil || !owned {
		t.Fatalf("session store binding: owned=%t err=%v", owned, err)
	}
	replayed, err := service.CreateRemoteSession(context.Background(), "create-1", request)
	if err != nil || replayed.ID != sess.ID || replayed.Workspace != sess.Workspace {
		t.Fatalf("create replay = %+v, err=%v", replayed, err)
	}
	if _, err := service.Store().GetOperation(context.Background(), "create-session-"+op.ID); !errors.Is(err, session.ErrOperationNotFound) {
		t.Fatalf("remote create persisted a synthetic inner operation: %v", err)
	}
}

func TestSessionCreateReplaysAmbiguousReservationPublication(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	request := service.request(t, "reservation-replay")
	previous := reserveSessionWorkspaceLocked
	publicationErr := errors.New("reservation directory sync was uncertain")
	failedOnce := false
	reserveSessionWorkspaceLocked = func(repo string, reservation forkspace.WorkspaceReservation) error {
		if err := previous(repo, reservation); err != nil {
			return err
		}
		if !failedOnce {
			failedOnce = true
			return publicationErr
		}
		return nil
	}
	t.Cleanup(func() { reserveSessionWorkspaceLocked = previous })
	if _, err := service.CreateRemoteSession(t.Context(), "reservation-replay", request); !errors.Is(err, publicationErr) {
		t.Fatalf("ambiguous publication = %v", err)
	}
	op, err := service.Store().GetOperation(t.Context(), "reservation-replay")
	if err != nil || op.State != session.OperationRunning {
		t.Fatalf("create intent was not replayable: op=%+v err=%v", op, err)
	}
	intent := sessionCreateIntent{}
	if err := json.Unmarshal(op.Result, &intent); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store().GetSession(t.Context(), intent.SessionID); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("session row published before create completion: %v", err)
	}
	replayed, err := service.CreateRemoteSession(t.Context(), "reservation-replay", request)
	if err != nil {
		t.Fatalf("same-owner create replay: %v", err)
	}
	if owned, err := service.Store().OwnsSessionFork(t.Context(), replayed.ID); err != nil || !owned {
		t.Fatalf("replayed session store binding: owned=%t err=%v", owned, err)
	}
}

// Two creates stuck on publication must not restart each other with no delay: one still running
// after its attempt hands no slot over and waits for the ticker.
func TestStuckCreatesDoNotRescheduleEachOther(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: &periodicCleanupRunner{}, CleanupInterval: time.Hour,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	previous := reserveSessionWorkspaceLocked
	var attempts atomic.Int32
	reserveSessionWorkspaceLocked = func(repo string, reservation forkspace.WorkspaceReservation) error {
		attempts.Add(1)
		if err := previous(repo, reservation); err != nil {
			return err
		}
		return errors.New("reservation directory sync keeps failing")
	}
	t.Cleanup(func() { reserveSessionWorkspaceLocked = previous })
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"stuck-a", "stuck-b"} {
		if _, err := service.CreateRemoteSessionAsync(context.Background(), key, service.request(t, key)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1500 * time.Millisecond)
	if got := attempts.Load(); got > 3 {
		t.Fatalf("two stuck creates made %d reservation attempts before the ticker", got)
	}
	for _, key := range []string{"stuck-a", "stuck-b"} {
		if op, err := service.Store().GetOperation(context.Background(), key); err != nil || op.State != session.OperationRunning {
			t.Fatalf("stuck create %s = %+v, %v; want it left running", key, op, err)
		}
	}
}

func TestSessionCreateReplaysAmbiguousGenerationPublication(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	request := service.request(t, "generation-replay")
	previous := ensureSessionGenerationLocked
	publicationErr := errors.New("generation directory sync was uncertain")
	failedOnce := false
	ensureSessionGenerationLocked = func(repo, name string) (forkspace.Identity, error) {
		identity, err := previous(repo, name)
		if err == nil && !failedOnce {
			failedOnce = true
			return forkspace.Identity{}, publicationErr
		}
		return identity, err
	}
	t.Cleanup(func() { ensureSessionGenerationLocked = previous })
	if _, err := service.CreateRemoteSession(t.Context(), "generation-replay", request); !errors.Is(err, publicationErr) {
		t.Fatalf("ambiguous generation publication = %v", err)
	}
	op, err := service.Store().GetOperation(t.Context(), "generation-replay")
	if err != nil || op.State != session.OperationRunning {
		t.Fatalf("create intent was not replayable: op=%+v err=%v", op, err)
	}
	replayed, err := service.CreateRemoteSession(t.Context(), "generation-replay", request)
	if err != nil || replayed.ForkGeneration == "" {
		t.Fatalf("same-owner generation replay: session=%+v err=%v", replayed, err)
	}
}

func TestStartupRestoresOnlyItsOwnNewSessionReservation(t *testing.T) {
	for _, wrongOwner := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrong-owner-%t", wrongOwner), func(t *testing.T) {
			repo, git := gitrepo.New(t)
			git("commit", "-q", "--allow-empty", "-m", "base")
			stateRoot := filepath.Join(t.TempDir(), "state")
			before := newTestSessionService(t, stateRoot, repo, nil)
			sess, err := before.CreateRemoteSession(t.Context(), "create-owner", before.request(t, "owner"))
			if err != nil {
				t.Fatal(err)
			}
			storeID := before.Store().ID()
			repo = sess.Repository
			identity := forkspace.Identity{Name: sess.ForkName, Generation: forkspace.Generation(sess.ForkGeneration)}
			if err := before.Stop(); err != nil {
				t.Fatal(err)
			}
			unlock, err := forkspace.LockState(repo, identity.Name)
			if err != nil {
				t.Fatal(err)
			}
			reservation, present, err := forkspace.ReadWorkspaceReservation(repo, identity)
			if err == nil && present {
				err = forkspace.RemoveWorkspaceReservationIfMatchesLocked(repo, reservation)
			}
			if err == nil && wrongOwner {
				reservation.OwnerStoreID = "store_other"
				err = forkspace.ReserveWorkspaceLocked(repo, reservation)
			}
			unlock()
			if err != nil || !present {
				t.Fatalf("prepare reservation: present=%t err=%v", present, err)
			}
			after := newTestSessionService(t, stateRoot, repo, nil)
			defer after.Stop()
			if err := after.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			current, present, err := forkspace.ReadWorkspaceReservation(repo, identity)
			if err != nil || !present {
				t.Fatalf("reservation after startup: present=%t err=%v", present, err)
			}
			if wrongOwner {
				if !after.sessionQuarantined(sess.ID) || current.OwnerStoreID != "store_other" {
					t.Fatalf("wrong store acquired session: quarantined=%t reservation=%+v", after.sessionQuarantined(sess.ID), current)
				}
			} else if after.sessionQuarantined(sess.ID) || !current.MatchesSessionOwner(storeID, sess.ID) {
				t.Fatalf("own missing reservation was not recovered: quarantined=%t reservation=%+v", after.sessionQuarantined(sess.ID), current)
			}
		})
	}
}

func TestInterruptedOldCreateCannotRelabelItsPublishedReservation(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	var err error
	repo, err = filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	request := service.request(t, "old-create")
	op, replay, err := service.Store().ReserveOperation(t.Context(), "CreateRemoteSession", "old-create", request)
	if err != nil || replay {
		t.Fatalf("reserve old create: replay=%t err=%v", replay, err)
	}
	intent, err := service.captureCreateIntent(t.Context(), op, request)
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := forkspace.Setup(repo, intent.ForkName)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, intent.ForkName)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, intent.ForkName)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	reservationDir := filepath.Join(forkspace.StateDir(repo), "reservations")
	if err := os.MkdirAll(reservationDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(forkspace.WorkspaceReservation{
		Version: 1, Fork: identity, Kind: forkspace.WorkspaceReservationRemoteSession,
		OwnerID: intent.SessionID, CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reservationDir, identity.Name+"."+string(identity.Generation)+".json"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	intent.OwnerStoreID = "" // A pre-upgrade durable intent has no store provenance.
	data, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().MarkOperationRunning(t.Context(), op.ID, data); err != nil {
		t.Fatal(err)
	}
	op, err = service.Store().GetOperationByID(t.Context(), op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.replayCreateOperation(t.Context(), op); session.CodeOf(err) != session.CodeOperationUncertain {
		t.Fatalf("old create replay = %v, want uncertain", err)
	}
	if current := readVersion1Reservation(t, repo, identity); current.Version != 1 {
		t.Fatalf("old reservation changed: %+v", current)
	}
	if _, err := os.Stat(workspace); err != nil {
		t.Fatalf("old workspace was changed: %v", err)
	}
	if _, err := service.Store().GetSession(t.Context(), intent.SessionID); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("old create gained a session row: %v", err)
	}
}

func TestConfirmedEngineeringSessionEnsuresOneDurableWorkspaceTask(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create-task-session", service.request(t, "record:task_offer:0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	draft := tasks.ControllerTaskDraft{
		OfferRef: "record:task_offer:0123456789abcdef", Title: "Fix parser retries",
		Prompt:          "Change the parser and preserve idempotency.",
		SuccessChecks:   []string{"focused tests pass", "retry remains idempotent"},
		AuthorityLimits: []string{"must not deploy"}, InstructionRef: "input:trusted:1",
	}
	bound, err := service.EnsureWorkspaceTask(context.Background(), "ensure-workspace-task", EnsureWorkspaceTaskRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Task: draft,
	})
	if err != nil {
		t.Fatal(err)
	}
	if bound.Revision != sess.Revision+1 || bound.WorkspaceTask == nil ||
		bound.WorkspaceTask.QueueID == "" || bound.WorkspaceTask.TaskID == "" ||
		bound.WorkspaceTask.ID == "" || bound.WorkspaceTask.DraftSHA256 == "" {
		t.Fatalf("workspace task binding = %+v", bound)
	}
	item, ok := mustCurrentTask(t, filepath.Join(bound.Workspace, tasks.TasksRoot), bound.WorkspaceTask.ID)
	if !ok || item.State != tasks.StateTodo || len(item.Subtasks) != 2 {
		t.Fatalf("workspace task = %+v, ok=%v", item, ok)
	}
	// Two production turns were rejected as dirty solely because of the seven files the
	// controller had just generated. They remain durable task custody, not product changes.
	if status := gitOut(bound.Workspace, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("controller bookkeeping counted as unfinished product changes:\n%s", status)
	}
	if status, truncated, err := sessionWorkspaceStatusContext(t.Context(), bound.Workspace); err != nil || truncated || len(status) != 0 {
		t.Fatalf("host status counts controller bookkeeping: %q, truncated=%t, err=%v", status, truncated, err)
	}
	replayed, err := service.EnsureWorkspaceTask(context.Background(), "ensure-workspace-task", EnsureWorkspaceTaskRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Task: draft,
	})
	if err != nil || replayed.WorkspaceTask == nil || *replayed.WorkspaceTask != *bound.WorkspaceTask {
		t.Fatalf("workspace task replay = %+v, err=%v", replayed, err)
	}
	changed := draft
	changed.Prompt = "Different task bytes."
	if _, err := service.EnsureWorkspaceTask(context.Background(), "ensure-workspace-task", EnsureWorkspaceTaskRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Task: changed,
	}); err == nil {
		t.Fatal("changed ensure-workspace replay was accepted")
	}
}

func TestParkedEngineeringWorkspaceCheckpointCapturesExactCodeAndTaskState(t *testing.T) {
	repo, git := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agent/tasks/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitignore", "tracked.txt")
	git("commit", "-qm", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "checkpoint-create", service.request(t, "record:task_offer:checkpoint"))
	if err != nil {
		t.Fatal(err)
	}
	draft := tasks.ControllerTaskDraft{
		OfferRef: "record:task_offer:checkpoint", Title: "Checkpoint exact workspace",
		Prompt: "Preserve code and task state.", SuccessChecks: []string{"focused tests pass"},
	}
	sess, err = service.EnsureWorkspaceTask(context.Background(), "checkpoint-ensure", EnsureWorkspaceTaskRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Task: draft,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.Workspace, "tracked.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.Workspace, "helper.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	queue := filepath.Join(sess.Workspace, tasks.TasksRoot)
	item, ok := mustCurrentTask(t, queue, sess.WorkspaceTask.ID)
	if !ok {
		t.Fatal("workspace task disappeared")
	}
	body, err := os.ReadFile(filepath.Join(item.Dir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Dir, "task.md"), bytes.Replace(body, []byte("- [ ]"), []byte("- [x]"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	item, _ = mustCurrentTask(t, queue, item.ID)
	if err := tasks.MoveTaskDir(queue, item, tasks.StateInProgress); err != nil {
		t.Fatal(err)
	}

	result, err := service.CheckpointWorkspace(context.Background(), "checkpoint-once", CheckpointWorkspaceRequest{
		SessionID: sess.ID, SessionRef: "session-work-1", ExpectedRevision: sess.Revision,
		PlacementGeneration: 3, RepositoryRef: "responder",
	})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := result.Checkpoint
	if checkpoint.PlacementGeneration != 3 || checkpoint.RepositoryRef != "responder" ||
		checkpoint.Task.State != "in_progress" || len(checkpoint.Task.Subtasks) != 1 || !checkpoint.Task.Subtasks[0] {
		t.Fatalf("checkpoint = %+v", checkpoint)
	}
	bundle, err := readCheckpointBundle(t, service.Service, result.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	bundleSHA := fmt.Sprintf("%x", sha256.Sum256(bundle))
	if int64(len(bundle)) != checkpoint.Bundle.ByteSize || bundleSHA != checkpoint.Bundle.SHA256 {
		t.Fatalf("bundle identity = bytes=%d sha=%s descriptor=%+v", len(bundle), bundleSHA, checkpoint.Bundle)
	}
	if _, err := workerproto.ReadWorkspaceCheckpointBundle(checkpoint, bytes.NewReader(bundle), nil); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(bytes.NewReader(bundle))
	var names []string
	var manifest workerproto.WorkspaceCheckpointBundleManifest
	for {
		header, nextErr := reader.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		names = append(names, header.Name)
		member, readErr := io.ReadAll(reader)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if header.Name == "manifest.json" {
			manifest, err = workerproto.DecodeWorkspaceCheckpointBundleManifest(member)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(names) < 4 || names[0] != "manifest.json" || names[1] != "repository.tar" ||
		names[2] != "untracked/000000" || !strings.HasPrefix(names[3], "task/") {
		t.Fatalf("bundle order = %+v", names)
	}
	if err := workerproto.ValidateWorkspaceCheckpointPair(checkpoint, manifest); err != nil {
		t.Fatal(err)
	}
	replayed, err := service.CheckpointWorkspace(context.Background(), "checkpoint-once", CheckpointWorkspaceRequest{
		SessionID: sess.ID, SessionRef: "session-work-1", ExpectedRevision: sess.Revision,
		PlacementGeneration: 3, RepositoryRef: "responder",
	})
	if err != nil || replayed.Checkpoint.CheckpointRef != checkpoint.CheckpointRef ||
		replayed.Checkpoint.Bundle != checkpoint.Bundle {
		t.Fatalf("checkpoint replay = %+v, err=%v", replayed, err)
	}
	ctx := context.Background()
	// Historical capture receipts never recorded a local owner. Discard must not
	// infer that owner from a controller-supplied session_ref or filename.
	legacy, _, err := service.Store().ReserveOperation(ctx, "CheckpointWorkspace", "historical-unmapped", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().CompleteOperation(ctx, legacy.ID, "workspace_checkpoint", "historical", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(service.stateRoot, "workspace-checkpoints", legacy.ID+".checkpoint")
	if err := os.WriteFile(legacyPath, []byte("historical custody"), 0600); err != nil {
		t.Fatal(err)
	}
	intent, _ := json.Marshal(map[string]string{"session_id": sess.ID})
	pending, _, err := service.Store().ReserveOperation(ctx, "RestoreWorkspaceCheckpoint", "discard-pending-restore", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().MarkOperationRunning(ctx, pending.ID, intent); err != nil {
		t.Fatal(err)
	}
	pendingPath := filepath.Join(service.stateRoot, "workspace-checkpoints", pending.ID+".checkpoint")
	if err := os.WriteFile(pendingPath, []byte("interrupted custody"), 0600); err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(ctx, "checkpoint-close", session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := service.PlanDiscard(ctx, "checkpoint-discard-plan", PlanDiscardRequest{
		SessionID: sess.ID, ExpectedRevision: closed.Revision, AcceptDirty: true, AcceptUnmerged: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Discard(ctx, "checkpoint-discard", DiscardRequest{PlanOperationID: plan.OperationID}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{result.OperationID, pending.ID} {
		if _, err := os.Stat(filepath.Join(service.stateRoot, "workspace-checkpoints", id+".checkpoint")); !os.IsNotExist(err) {
			t.Fatalf("discard retained checkpoint %s: %v", id, err)
		}
	}
	if got, err := os.ReadFile(legacyPath); err != nil || string(got) != "historical custody" {
		t.Fatal("discard touched unproven historical custody")
	}
	if op, err := service.Store().GetOperationByID(ctx, pending.ID); err != nil || op.State != session.OperationFailed {
		t.Fatalf("discard left a recoverable restore for a deleted session: %+v, %v", op, err)
	}
}

func TestExhaustedOneTurnEngineeringSessionStillCapturesItsWorkspaceCheckpoint(t *testing.T) {
	repo, git := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agent/tasks/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitignore")
	git("commit", "-qm", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	service.Job.Limits.MaxTurns = 1
	defer service.Stop()

	sess, err := service.CreateRemoteSession(context.Background(), "checkpoint-exhausted-create", service.request(t, "record:task_offer:checkpoint-exhausted"))
	if err != nil {
		t.Fatal(err)
	}
	sess, err = service.EnsureWorkspaceTask(context.Background(), "checkpoint-exhausted-ensure", EnsureWorkspaceTaskRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision,
		Task: tasks.ControllerTaskDraft{
			OfferRef: "record:task_offer:checkpoint-exhausted", Title: "Checkpoint exhausted workspace",
			Prompt: "Preserve the final writable state.", SuccessChecks: []string{"focused tests pass"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.Store().SubmitTurn(context.Background(), "checkpoint-exhausted-turn", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "Finish the task.",
	})
	if err != nil {
		t.Fatal(err)
	}
	leased, ok, err := service.Store().LeaseNextTurn(context.Background(), sess.ID)
	if err != nil || !ok || leased.ID != turn.ID {
		t.Fatalf("leased turn = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if _, err := service.Store().MarkTurnSendIntent(context.Background(), sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store().MarkTurnSent(context.Background(), sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store().CompleteTurn(context.Background(), session.CompleteTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID, Message: "done",
	}); err != nil {
		t.Fatal(err)
	}
	exhausted, err := service.Store().GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if exhausted.State != session.SessionExhausted || exhausted.Activity != session.ActivityParked {
		t.Fatalf("completed session = %+v", exhausted)
	}

	captured, err := service.CheckpointWorkspace(context.Background(), "checkpoint-exhausted-capture", CheckpointWorkspaceRequest{
		SessionID: exhausted.ID, SessionRef: "work-session-exhausted", ExpectedRevision: exhausted.Revision,
		PlacementGeneration: 2, RepositoryRef: "responder",
	})
	if err != nil {
		t.Fatal(err)
	}
	if captured.Checkpoint.SessionRef != "work-session-exhausted" || captured.Checkpoint.Task.ID != exhausted.WorkspaceTask.ID {
		t.Fatalf("captured checkpoint = %+v", captured.Checkpoint)
	}
}

func TestClosedWorkspaceRestoresExactCheckpointBeforeBindingTheDurableTask(t *testing.T) {
	gitConfig := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(gitConfig, "global"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(gitConfig, "system"))
	repo, git := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile := func(workspace, name, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"committed-old.txt", "staged-old.txt", "committed-delete.txt", "staged-delete.txt", "kept.txt"} {
		writeFile(repo, name, name+"\n", 0o644)
	}
	writeFile(repo, "binary.bin", "base\x00binary\n", 0o644)
	git("add", ".")
	git("commit", "-qm", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()

	source, err := service.CreateRemoteSession(context.Background(), "restore-source-create", service.request(t, "record:task_offer:restore"))
	if err != nil {
		t.Fatal(err)
	}
	draft := tasks.ControllerTaskDraft{
		OfferRef: "record:task_offer:restore", Title: "Restore exact workspace",
		Prompt: "Move this writable task without losing work.", SuccessChecks: []string{"focused tests pass"},
	}
	source, err = service.EnsureWorkspaceTask(context.Background(), "restore-source-ensure", EnsureWorkspaceTaskRequest{
		SessionID: source.ID, ExpectedRevision: source.Revision, Task: draft,
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceGit := func(args ...string) {
		t.Helper()
		git(append([]string{"-C", source.Workspace}, args...)...)
	}
	writeFile(source.Workspace, "committed.txt", "committed addition\n", 0o644)
	writeFile(source.Workspace, "committed.bin", "committed\x00binary\n", 0o644)
	sourceGit("mv", "committed-old.txt", "committed-new.txt")
	sourceGit("rm", "committed-delete.txt")
	sourceGit("add", "committed.txt", "committed.bin")
	sourceGit("commit", "-qm", "candidate committed changes")
	writeFile(source.Workspace, "staged.txt", "staged addition\n", 0o644)
	writeFile(source.Workspace, "staged.bin", "staged\x00binary\n", 0o644)
	writeFile(source.Workspace, "executable.sh", "#!/bin/sh\necho tracked\n", 0o755)
	writeFile(source.Workspace, "empty.txt", "", 0o644)
	writeFile(source.Workspace, "binary.bin", "changed\x00binary\n", 0o644)
	sourceGit("mv", "staged-old.txt", "staged-new.txt")
	sourceGit("rm", "staged-delete.txt")
	sourceGit("rm", "--cached", "kept.txt")
	sourceGit("add", "staged.txt", "staged.bin", "executable.sh", "empty.txt", "binary.bin")
	writeFile(source.Workspace, "staged.txt", "staged addition with later unstaged edit\n", 0o644)
	if err := os.WriteFile(filepath.Join(source.Workspace, "tracked.txt"), []byte("restored change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source.Workspace, "helper.sh"), []byte("#!/bin/sh\necho restored\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A follow-up task the agent filed is workspace content, not the bound task's projection.
	followUp := filepath.Join(tasks.TasksRoot, "00_todo", "follow-up", "task.md")
	if err := os.MkdirAll(filepath.Join(source.Workspace, filepath.Dir(followUp)), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(source.Workspace, followUp, "# Follow up\n", 0o644)
	queue := filepath.Join(source.Workspace, tasks.TasksRoot)
	item, ok := mustCurrentTask(t, queue, source.WorkspaceTask.ID)
	if !ok {
		t.Fatal("source workspace task disappeared")
	}
	body, err := os.ReadFile(filepath.Join(item.Dir, "task.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Dir, "task.md"), bytes.Replace(body, []byte("- [ ]"), []byte("- [x]"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	item, _ = mustCurrentTask(t, queue, item.ID)
	if err := tasks.MoveTaskDir(queue, item, tasks.StateInProgress); err != nil {
		t.Fatal(err)
	}

	// October 24: the host closed a completed session before checkpointing.
	// Capture must preserve its exact work without reopening model execution.
	source, err = service.Close(context.Background(), "restore-source-close", session.CloseSessionRequest{
		SessionID: source.ID, ExpectedRevision: source.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, invalid := range []string{"discarded", "running", "active turn", "queued turn", "read only", "unbound", "stale revision"} {
		t.Run("closed capture refuses "+invalid, func(t *testing.T) {
			candidate := source
			revision := source.Revision
			switch invalid {
			case "discarded":
				candidate.State = session.SessionDiscarded
			case "running":
				candidate.Activity = session.ActivityRunning
			case "active turn":
				candidate.ActiveTurnID = "turn-active"
			case "queued turn":
				candidate.QueuedTurnCount = 1
			case "read only":
				candidate.RepositoryReadOnly = true
			case "unbound":
				candidate.WorkspaceTask = nil
			case "stale revision":
				revision++
			}
			if err := service.validateCheckpointSession(context.Background(), candidate, revision); err == nil {
				t.Fatal("closed capture lost an existing eligibility guard")
			}
		})
	}

	captured, err := service.CheckpointWorkspace(context.Background(), "restore-source-checkpoint", CheckpointWorkspaceRequest{
		SessionID: source.ID, SessionRef: "work-session-source", ExpectedRevision: source.Revision,
		PlacementGeneration: 4, RepositoryRef: "responder",
	})
	if err != nil {
		t.Fatal(err)
	}
	if captured.Checkpoint.CommittedRevision == captured.Checkpoint.BaseRevision {
		t.Fatal("checkpoint fixture did not include committed candidate changes")
	}
	stillClosed, err := service.Store().GetSession(context.Background(), source.ID)
	if err != nil || stillClosed.State != session.SessionClosed || stillClosed.Revision != source.Revision {
		t.Fatalf("capture changed the closed source: %+v, %v", stillClosed, err)
	}
	if _, err := service.Store().SubmitTurn(context.Background(), "closed-cannot-run", session.SubmitTurnRequest{
		SessionID: source.ID, ExpectedRevision: source.Revision, Prompt: "Must not run.",
	}); err == nil {
		t.Fatal("capture reopened model execution")
	}

	bundle, err := readCheckpointBundle(t, service.Service, captured.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	target, err := service.CreateRemoteSession(context.Background(), "restore-target-create", service.request(t, "record:task_offer:restore"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(target.Workspace, "restore-canary.txt", "must survive rejected bundles\n", 0o644)
	for _, invalid := range []string{"corrupt bundle", "crossed descriptor", "historical checkpoint"} {
		t.Run(invalid, func(t *testing.T) {
			req := RestoreWorkspaceCheckpointRequest{
				SessionID: target.ID, ExpectedRevision: target.Revision,
				Checkpoint: captured.Checkpoint, Stream: bytes.NewReader(bundle),
			}
			if invalid == "corrupt bundle" {
				req.Stream = strings.NewReader("not a checkpoint bundle")
			} else if invalid == "historical checkpoint" {
				req.Checkpoint.Version = 1
			} else {
				req.Checkpoint.CandidateTreeSHA256 = strings.Repeat("0", 64)
			}
			if _, err := service.RestoreWorkspaceCheckpoint(context.Background(), "restore-invalid-"+invalid, req); err == nil {
				t.Fatal("invalid checkpoint restored")
			}
			if got, err := os.ReadFile(filepath.Join(target.Workspace, "restore-canary.txt")); err != nil || string(got) != "must survive rejected bundles\n" {
				t.Fatalf("rejected bundle changed workspace: %q, %v", got, err)
			}
			if current := mustSession(t, service, target.ID); current.Revision != target.Revision || current.WorkspaceTask != nil {
				t.Fatalf("rejected bundle published a task binding: %+v", current)
			}
		})
	}
	t.Run("post-restore task verification", func(t *testing.T) {
		unbound, err := service.CreateRemoteSession(context.Background(), "restore-unbound-create", service.request(t, "record:task_offer:restore"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(unbound.Workspace, "untouched.txt", "validation must precede replacement\n", 0o644)
		checkpoint := captured.Checkpoint
		checkpoint.Task.Subtasks = append([]bool(nil), checkpoint.Task.Subtasks...)
		checkpoint.Task.Subtasks[0] = !checkpoint.Task.Subtasks[0]
		if _, err := workerproto.ReadWorkspaceCheckpointBundle(checkpoint, bytes.NewReader(bundle), nil); err != nil {
			t.Fatalf("fixture must reach post-restore verification: %v", err)
		}
		for range 2 {
			_, err := service.RestoreWorkspaceCheckpoint(context.Background(), "restore-unbound-once", RestoreWorkspaceCheckpointRequest{
				SessionID: unbound.ID, ExpectedRevision: unbound.Revision, Checkpoint: checkpoint, Stream: bytes.NewReader(bundle),
			})
			if err == nil || !strings.Contains(err.Error(), "restored workspace task projection does not match") {
				t.Fatalf("restore verification error = %v", err)
			}
			if current := mustSession(t, service, unbound.ID); current.Revision != unbound.Revision || current.WorkspaceTask != nil {
				t.Fatalf("failed verification published a task binding: %+v", current)
			}
		}
		if got, err := os.ReadFile(filepath.Join(unbound.Workspace, "untouched.txt")); err != nil || string(got) != "validation must precede replacement\n" {
			t.Fatalf("failed validation changed the live workspace: %q, %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(unbound.Workspace, "committed.bin")); !os.IsNotExist(err) {
			t.Fatal("unverified checkpoint content reached the live workspace")
		}
	})
	// The replacement session must carry the checkpoint's task offer. Another task is the
	// caller's mistake, refused as one (it answered 500 internal_error, which invites a retry).
	t.Run("another task offer", func(t *testing.T) {
		other, err := service.CreateRemoteSession(context.Background(), "restore-mismatch-create", service.request(t, "record:task_offer:mismatch"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.RestoreWorkspaceCheckpoint(context.Background(), "restore-mismatch-once", RestoreWorkspaceCheckpointRequest{
			SessionID: other.ID, ExpectedRevision: other.Revision, Checkpoint: captured.Checkpoint, Stream: bytes.NewReader(bundle),
		})
		if session.CodeOf(err) != session.CodeInvalidRequest || !strings.Contains(err.Error(), "task offer") {
			t.Fatalf("restore into another task = %v (code %q), want invalid_request naming the task offer", err, session.CodeOf(err))
		}
		if current := mustSession(t, service, other.ID); current.Revision != other.Revision || current.WorkspaceTask != nil {
			t.Fatalf("refused restore published a task binding: %+v", current)
		}
		if _, err := os.Stat(filepath.Join(other.Workspace, "committed.bin")); !os.IsNotExist(err) {
			t.Fatal("refused checkpoint content reached the live workspace")
		}
	})
	restored, err := service.RestoreWorkspaceCheckpoint(context.Background(), "restore-target-once", RestoreWorkspaceCheckpointRequest{
		SessionID: target.ID, ExpectedRevision: target.Revision,
		Checkpoint: captured.Checkpoint, Stream: bytes.NewReader(bundle),
	})
	if err != nil {
		t.Fatal(err)
	}
	if restored.WorkspaceTask == nil || *restored.WorkspaceTask != *source.WorkspaceTask ||
		restored.BaseCommit != captured.Checkpoint.BaseRevision {
		t.Fatalf("restored session = %+v, source task = %+v", restored, source.WorkspaceTask)
	}
	if head, err := sessionWorkspaceCommit(restored.Workspace, "HEAD"); err != nil || head != captured.Checkpoint.CommittedRevision {
		t.Fatalf("restore lost committed history: HEAD=%s, err=%v", head, err)
	}
	if err := forkspace.ValidateGenerationWorkspace(restored.Repository, forkspace.Identity{
		Name: restored.ForkName, Generation: forkspace.Generation(restored.ForkGeneration),
	}); err != nil {
		t.Fatalf("checkpoint restore destroyed the fork authority marker: %v", err)
	}
	wantPatch, _, err := runSessionWorkspaceGit(source.Workspace, workerproto.MaxWorkspaceCheckpointBundleBytes+1,
		"diff", "--no-ext-diff", "--no-textconv", "--binary", captured.Checkpoint.BaseRevision, "--")
	if err != nil {
		t.Fatal(err)
	}
	gotPatch, _, err := runSessionWorkspaceGit(restored.Workspace, workerproto.MaxWorkspaceCheckpointBundleBytes+1,
		"diff", "--no-ext-diff", "--no-textconv", "--binary", captured.Checkpoint.BaseRevision, "--")
	if err != nil || !bytes.Equal(gotPatch, wantPatch) {
		t.Fatalf("restored tracked patch differs: err=%v\nwant=%q\n got=%q", err, wantPatch, gotPatch)
	}
	wantTracked, _, err := runSessionWorkspaceGit(source.Workspace, sessionWorkspaceGitOutputLimit, "ls-files", "-z")
	if err != nil {
		t.Fatal(err)
	}
	gotTracked, _, err := runSessionWorkspaceGit(restored.Workspace, sessionWorkspaceGitOutputLimit, "ls-files", "-z")
	if err != nil || !bytes.Equal(gotTracked, wantTracked) {
		t.Fatalf("restored tracked membership differs: err=%v\nwant=%q\n got=%q", err, wantTracked, gotTracked)
	}
	wantUntracked, err := checkpointUntrackedFiles(context.Background(), source.Workspace, source.WorkspaceTask.ID)
	if err != nil || len(wantUntracked) != 3 {
		t.Fatalf("source untracked files = %+v, err=%v", wantUntracked, err)
	}
	gotUntracked, err := checkpointUntrackedFiles(context.Background(), restored.Workspace, source.WorkspaceTask.ID)
	if err != nil || !checkpointFileEntriesEqual(checkpointEntries(gotUntracked), checkpointEntries(wantUntracked)) {
		t.Fatalf("restored untracked entries differ: err=%v\nwant=%+v\n got=%+v", err, wantUntracked, gotUntracked)
	}
	if got, err := os.ReadFile(filepath.Join(restored.Workspace, followUp)); err != nil || string(got) != "# Follow up\n" {
		t.Fatalf("restore dropped the agent's follow-up task: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(restored.Workspace, "helper.sh")); err != nil || string(got) != "#!/bin/sh\necho restored\n" {
		t.Fatalf("restored untracked file = %q, err=%v", got, err)
	}
	restoredItem, ok := mustCurrentTask(t, filepath.Join(restored.Workspace, tasks.TasksRoot), source.WorkspaceTask.ID)
	if !ok || restoredItem.State != tasks.StateInProgress || len(restoredItem.Subtasks) != 1 || !restoredItem.Subtasks[0] {
		t.Fatalf("restored task = %+v, ok=%v", restoredItem, ok)
	}
	if status := gitOut(restored.Workspace, "status", "--porcelain", "--untracked-files=all"); strings.Contains(status, source.WorkspaceTask.ID) ||
		strings.Contains(status, tasks.QueueIdentityFile) || !strings.Contains(status, filepath.ToSlash(followUp)) {
		t.Fatalf("restored task custody counted as product changes:\n%s", status)
	}
	// The bundle carries files only, so the empty state folders (50_blocked and 99_done here) come
	// back from restore itself: a queue missing one fails lint and a task moved there is renamed.
	for _, state := range tasks.TaskStates {
		if entries, err := os.ReadDir(filepath.Join(source.Workspace, tasks.TasksRoot, state)); err != nil {
			t.Fatalf("source queue lacks %s: %v", state, err)
		} else if (state == tasks.StateBlocked || state == tasks.StateDone) && len(entries) != 0 {
			t.Fatalf("fixture's %s is not empty: %v", state, entries)
		}
		if info, err := os.Lstat(filepath.Join(restored.Workspace, tasks.TasksRoot, state)); err != nil || !info.IsDir() {
			t.Fatalf("restored queue lacks the %s folder: %v", state, err)
		}
	}
	replayed, err := service.RestoreWorkspaceCheckpoint(context.Background(), "restore-target-once", RestoreWorkspaceCheckpointRequest{
		SessionID: target.ID, ExpectedRevision: target.Revision,
		Checkpoint: captured.Checkpoint, Stream: bytes.NewReader(bundle),
	})
	if err != nil || replayed.ID != restored.ID || replayed.Revision != restored.Revision {
		t.Fatalf("restore replay = %+v, err=%v", replayed, err)
	}
	t.Run("same task cannot replace a completed restore", func(t *testing.T) {
		writeFile(source.Workspace, "helper.sh", "changed after first capture\n", 0o755)
		next, err := service.CheckpointWorkspace(context.Background(), "restore-source-next", CheckpointWorkspaceRequest{
			SessionID: source.ID, SessionRef: "work-session-source", ExpectedRevision: source.Revision,
			PlacementGeneration: 4, RepositoryRef: "responder",
		})
		if err != nil {
			t.Fatal(err)
		}
		nextBundle, err := readCheckpointBundle(t, service.Service, next.OperationID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.RestoreWorkspaceCheckpoint(context.Background(), "restore-target-new-key", RestoreWorkspaceCheckpointRequest{
			SessionID: restored.ID, ExpectedRevision: restored.Revision, Checkpoint: next.Checkpoint, Stream: bytes.NewReader(nextBundle),
		})
		if err == nil {
			t.Fatal("another checkpoint for the same task replaced a completed restore")
		}
		if got, err := os.ReadFile(filepath.Join(restored.Workspace, "helper.sh")); err != nil || string(got) != "#!/bin/sh\necho restored\n" {
			t.Fatalf("refused checkpoint changed the workspace: %q, %v", got, err)
		}
	})

	// Exactly one of a restore and a first turn wins. A turn submitted while the restore is
	// rewriting the workspace is refused (and the same key is accepted afterwards); a turn queued
	// before the restore makes the restore refuse before it touches a file.
	t.Run("interrupted completion replays the retained body under a durable fence", func(t *testing.T) {
		ctx := context.Background()
		replacement, err := service.CreateRemoteSession(ctx, "restore-interrupted-create", service.request(t, "record:task_offer:restore"))
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(service.Store().Root(), "session.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TRIGGER interrupt_restore_completion BEFORE UPDATE ON operations
			WHEN NEW.method = 'RestoreWorkspaceCheckpoint' AND NEW.state = 'succeeded'
			BEGIN SELECT RAISE(ABORT, 'injected completion loss'); END`); err != nil {
			t.Fatal(err)
		}
		req := RestoreWorkspaceCheckpointRequest{SessionID: replacement.ID, ExpectedRevision: replacement.Revision,
			Checkpoint: captured.Checkpoint, Stream: bytes.NewReader(bundle)}
		if _, err := service.RestoreWorkspaceCheckpoint(ctx, "restore-interrupted", req); err == nil || !strings.Contains(err.Error(), "injected completion loss") {
			t.Fatalf("missing injected completion failure: %v", err)
		}
		op, err := service.Store().GetOperation(ctx, "restore-interrupted")
		if err != nil || op.State != session.OperationRunning {
			t.Fatalf("restore lost recovery intent: %+v, %v", op, err)
		}
		bound := mustSession(t, service, replacement.ID)
		turn := session.SubmitTurnRequest{SessionID: replacement.ID, ExpectedRevision: bound.Revision, Prompt: "Only after recovery."}
		if _, err := service.Store().SubmitTurn(ctx, "restore-recovery-turn", turn); err == nil {
			t.Fatal("admitted a turn before restore receipt recovery")
		}
		if _, err := service.RestoreWorkspaceCheckpoint(ctx, "restore-interrupted-new-key", req); err == nil {
			t.Fatal("another operation bypassed the recovery fence")
		}
		writeFile(replacement.Workspace, "tracked.txt", "partial restore must be replaced\n", 0644)
		if _, err := db.Exec("DROP TRIGGER interrupt_restore_completion"); err != nil {
			t.Fatal(err)
		}
		if err := service.reconcileInterruptedOperations(ctx, true); err != nil {
			t.Fatal(err)
		}
		op, err = service.Store().GetOperation(ctx, "restore-interrupted")
		if err != nil || op.State != session.OperationSucceeded {
			t.Fatalf("startup recovery did not complete restore: %+v, %v", op, err)
		}
		if got, err := os.ReadFile(filepath.Join(replacement.Workspace, "tracked.txt")); err != nil || string(got) != "restored change\n" {
			t.Fatalf("recovery lost exact workspace: %q, %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(service.stateRoot, "workspace-checkpoints", op.ID+".checkpoint")); !os.IsNotExist(err) {
			t.Fatalf("completed restore retained its redundant body: %v", err)
		}
		if _, err := service.Store().SubmitTurn(ctx, "restore-recovery-turn", turn); err != nil {
			t.Fatalf("recovery did not release admission: %v", err)
		}
	})
	t.Run("restore and first turn are serialized", func(t *testing.T) {
		racer, err := service.CreateRemoteSession(context.Background(), "restore-racer-create", service.request(t, "record:task_offer:restore"))
		if err != nil {
			t.Fatal(err)
		}
		var duringErr error
		service.testDuringRestoreFiles = func() {
			_, duringErr = service.SubmitTurn(context.Background(), "restore-racer-turn", session.SubmitTurnRequest{
				SessionID: racer.ID, ExpectedRevision: racer.Revision, Prompt: "Start before the files are back.",
			})
		}
		defer func() { service.testDuringRestoreFiles = nil }()
		bound, err := service.RestoreWorkspaceCheckpoint(context.Background(), "restore-racer-once", RestoreWorkspaceCheckpointRequest{
			SessionID: racer.ID, ExpectedRevision: racer.Revision, Checkpoint: captured.Checkpoint, Stream: bytes.NewReader(bundle),
		})
		if err != nil || bound.WorkspaceTask == nil {
			t.Fatalf("racer restore = %+v, err=%v", bound, err)
		}
		if duringErr == nil || !strings.Contains(duringErr.Error(), "restore is in progress") {
			t.Fatalf("turn submitted mid-restore = %v; want a refusal to retry", duringErr)
		}
		service.testDuringRestoreFiles = nil
		if _, err := service.SubmitTurn(context.Background(), "restore-racer-turn", session.SubmitTurnRequest{
			SessionID: racer.ID, ExpectedRevision: bound.Revision, Prompt: "Start before the files are back.",
		}); err != nil {
			t.Fatalf("turn after the restore = %v; want it accepted on the restored workspace", err)
		}

		queued, err := service.CreateRemoteSession(context.Background(), "restore-queued-create", service.request(t, "record:task_offer:restore"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(queued.Workspace, "restore-canary.txt", "must survive a refused restore\n", 0o644)
		if _, err := service.Store().SubmitTurn(context.Background(), "restore-queued-turn", session.SubmitTurnRequest{
			SessionID: queued.ID, ExpectedRevision: queued.Revision, Prompt: "Queued first.",
		}); err != nil {
			t.Fatal(err)
		}
		current := mustSession(t, service, queued.ID)
		if _, err := service.RestoreWorkspaceCheckpoint(context.Background(), "restore-queued-once", RestoreWorkspaceCheckpointRequest{
			SessionID: queued.ID, ExpectedRevision: current.Revision, Checkpoint: captured.Checkpoint, Stream: bytes.NewReader(bundle),
		}); err == nil || !strings.Contains(err.Error(), "unused writable open session") {
			t.Fatalf("restore over a queued turn = %v; want the unused-session refusal", err)
		}
		if got, err := os.ReadFile(filepath.Join(queued.Workspace, "restore-canary.txt")); err != nil || string(got) != "must survive a refused restore\n" {
			t.Fatalf("refused restore touched the workspace: %q, %v", got, err)
		}
	})

	// A bound but still unused session must refuse a DIFFERENT checkpoint before touching the
	// workspace. The revision fence is skipped for task-bound sessions, and the store's "already
	// bound to another task" refusal used to come only after reset --hard and clean had already
	// replaced the restored files — leaving the workspace holding one checkpoint and the session
	// record another.
	t.Run("other checkpoint onto a bound unused session", func(t *testing.T) {
		other, err := service.CreateRemoteSession(context.Background(), "restore-other-create", service.request(t, "record:task_offer:restore-other"))
		if err != nil {
			t.Fatal(err)
		}
		other, err = service.EnsureWorkspaceTask(context.Background(), "restore-other-ensure", EnsureWorkspaceTaskRequest{
			SessionID: other.ID, ExpectedRevision: other.Revision, Task: tasks.ControllerTaskDraft{
				OfferRef: "record:task_offer:restore-other", Title: "Another task entirely",
				Prompt: "Different work.", SuccessChecks: []string{"focused tests pass"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(other.Workspace, "other-only.txt", "from the other checkpoint\n", 0o644)
		otherCaptured, err := service.CheckpointWorkspace(context.Background(), "restore-other-checkpoint", CheckpointWorkspaceRequest{
			SessionID: other.ID, SessionRef: "work-session-other", ExpectedRevision: other.Revision,
			PlacementGeneration: 1, RepositoryRef: "responder",
		})
		if err != nil {
			t.Fatal(err)
		}
		otherBundle, err := readCheckpointBundle(t, service.Service, otherCaptured.OperationID)
		if err != nil {
			t.Fatal(err)
		}
		current := mustSession(t, service, restored.ID)
		_, err = service.RestoreWorkspaceCheckpoint(context.Background(), "restore-target-other", RestoreWorkspaceCheckpointRequest{
			SessionID: restored.ID, ExpectedRevision: current.Revision, Checkpoint: otherCaptured.Checkpoint, Stream: bytes.NewReader(otherBundle),
		})
		if err == nil || !strings.Contains(err.Error(), "already bound to another restored workspace task") {
			t.Fatalf("other checkpoint restore error = %v; want the binding refusal", err)
		}
		if got, err := os.ReadFile(filepath.Join(restored.Workspace, "helper.sh")); err != nil || string(got) != "#!/bin/sh\necho restored\n" {
			t.Fatalf("refused restore still replaced the workspace: helper.sh = %q, %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(restored.Workspace, "other-only.txt")); !os.IsNotExist(err) {
			t.Fatalf("refused restore wrote the other checkpoint's files: %v", err)
		}
		if after := mustSession(t, service, restored.ID); after.Revision != current.Revision || *after.WorkspaceTask != *restored.WorkspaceTask {
			t.Fatalf("refused restore changed the session: %+v", after)
		}
	})
}

func createLegacyBoundSession(
	t *testing.T,
	service interface{ Store() *session.Store },
	repo, forkName, sessionID, reservationOwner string,
) (session.Session, forkspace.Identity) {
	t.Helper()
	workspace, err := forkspace.Setup(repo, forkName)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := forkspace.LockState(repo, forkName)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := forkspace.EnsureGenerationLocked(repo, forkName)
	if err == nil && reservationOwner != "" {
		body, marshalErr := json.Marshal(forkspace.WorkspaceReservation{
			Version: 1,
			Fork:    identity, Kind: forkspace.WorkspaceReservationRemoteSession,
			OwnerID: reservationOwner, CreatedAt: time.Now().UTC(),
		})
		if marshalErr != nil {
			err = marshalErr
		} else {
			reservationDir := filepath.Join(forkspace.StateDir(repo), "reservations")
			if err = os.MkdirAll(reservationDir, 0o700); err == nil {
				err = os.WriteFile(filepath.Join(reservationDir, forkName+"."+string(identity.Generation)+".json"), body, 0o600)
			}
		}
	}
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := service.Store().CreateSession(context.Background(), sessionID+"-create", session.CreateSessionRequest{JobDocument: storedTestJobDocument, JobDigest: storedTestJobDigest,
		ID: sessionID, Target: "codex@work",
		Repository: repo, Workspace: workspace, ForkName: forkName, BaseCommit: gitOut(repo, "rev-parse", "HEAD"),
		MaxTurns: 3, MaxQueuedTurns: 3, MaxQueuedBytes: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess.ForkGeneration != "" {
		t.Fatalf("legacy fixture unexpectedly has generation %q", sess.ForkGeneration)
	}
	sess = clearHistoricalJob(t, service.Store(), sess.ID)
	return sess, identity
}

func mustSession(t *testing.T, service interface{ Store() *session.Store }, sessionID string) session.Session {
	t.Helper()
	sess, err := service.Store().GetSession(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func TestLegacySessionForkAuthorityRejectsSameNameReplacement(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, identity := createLegacyBoundSession(t, service, repo, "legacy-replaced", "legacy-session", "foreign-session")

	if _, err := service.ensureSessionForkAuthority(context.Background(), sess); !errors.Is(err, errLegacySessionForkUnproven) {
		t.Fatalf("legacy replacement authority error = %v", err)
	}
	persisted, err := service.Store().GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.ForkGeneration != "" {
		t.Fatalf("replacement generation was adopted: %+v", persisted)
	}
	if reservation := readVersion1Reservation(t, repo, identity); reservation.OwnerID != "foreign-session" {
		t.Fatalf("foreign reservation changed: %+v", reservation)
	}
}

func TestLegacySessionForkAuthorityDoesNotRelabelExactReservation(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, identity := createLegacyBoundSession(t, service, repo, "legacy-exact", "legacy-session", "legacy-session")

	if _, err := service.ensureSessionForkAuthority(context.Background(), sess); !errors.Is(err, errLegacySessionForkUnproven) {
		t.Fatalf("legacy authority error = %v", err)
	}
	persisted, err := service.Store().GetSession(context.Background(), sess.ID)
	if err != nil || persisted.ForkGeneration != "" {
		t.Fatalf("legacy session was relabeled: %+v, err=%v", persisted, err)
	}
	if reservation := readVersion1Reservation(t, repo, identity); reservation.Version != 1 || reservation.OwnerStoreID != "" {
		t.Fatalf("legacy reservation changed: %+v", reservation)
	}
}

func TestStartupQuarantinesExactlyReservedLegacySessionGenerations(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, boundGeneration := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d-bound-%t", version, boundGeneration), func(t *testing.T) {
				repo, git := gitrepo.New(t)
				git("commit", "-q", "--allow-empty", "-m", "base")
				service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
				defer service.Stop()
				sess, identity := createLegacyBoundSession(t, service, repo, "legacy-upgrade", "legacy-session", "legacy-session")
				if boundGeneration {
					sess = setSyntheticSessionGeneration(t, service.Store(), sess.ID, string(identity.Generation))
				}
				downgradeSessionGeneration(t, repo, identity, version)
				if err := service.Start(t.Context()); err != nil {
					t.Fatalf("start with exact legacy reservation: %v", err)
				}
				if !service.sessionQuarantined(sess.ID) {
					t.Fatal("legacy session gained a new owner-store identity")
				}
				persisted := mustSession(t, service, sess.ID)
				if persisted.ForkGeneration != sess.ForkGeneration {
					t.Fatalf("legacy generation changed: %q", persisted.ForkGeneration)
				}
				if err := service.validateSessionForkAuthority(t.Context(), persisted); err == nil {
					t.Fatal("legacy session gained executable workspace authority")
				}
			})
		}
	}
}

func downgradeSessionGeneration(t *testing.T, repo string, identity forkspace.Identity, version int) []byte {
	t.Helper()
	workspace := forkspace.Workspace(repo, identity.Name)
	info, err := os.Stat(workspace)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	path := forkspace.GenerationPath(repo, identity.Name)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(body, &record); err != nil {
		t.Fatal(err)
	}
	set := func(key string, value any) {
		t.Helper()
		record[key], err = json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
	}
	set("version", version)
	set("workspace_device", uint64(stat.Dev))
	set("workspace_inode", uint64(stat.Ino))
	if version == 2 {
		set("workspace_birth_sec", int64(1))
	}
	delete(record, "workspace_anchor")
	body, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(workspace, forkspace.GenerationMarkerName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(forkspace.StateDir(repo), "generation-"+string(identity.Generation)+".anchor")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestStartupRejectsUnreservedOrForeignLegacySessionGeneration(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, owner := range []string{"", "foreign-session"} {
			t.Run(fmt.Sprintf("v%d-owner-%q", version, owner), func(t *testing.T) {
				repo, git := gitrepo.New(t)
				git("commit", "-q", "--allow-empty", "-m", "base")
				service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
				defer service.Stop()
				sess, identity := createLegacyBoundSession(t, service, repo, "legacy-denied", "legacy-session", owner)
				before := downgradeSessionGeneration(t, repo, identity, version)
				reservationFile := filepath.Join(forkspace.StateDir(repo), "reservations", identity.Name+"."+string(identity.Generation)+".json")
				reservationBefore, reservationErr := os.ReadFile(reservationFile)
				if err := service.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !service.sessionQuarantined(sess.ID) {
					t.Fatal("unproven legacy generation was adopted")
				}
				after, err := os.ReadFile(forkspace.GenerationPath(repo, identity.Name))
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("legacy generation changed: %v", err)
				}
				// The version 1 reservation this test plants is refused by its reader, so check the
				// file itself: startup must leave it exactly as it was, or leave none.
				reservationAfter, err := os.ReadFile(reservationFile)
				if (reservationErr == nil) != (owner != "") || (err == nil) != (reservationErr == nil) || !bytes.Equal(reservationBefore, reservationAfter) {
					t.Fatalf("reservation changed: before %v, after %v", reservationErr, err)
				}
				if got := mustSession(t, service, sess.ID); got.ForkGeneration != "" {
					t.Fatalf("unproven generation bound into session: %q", got.ForkGeneration)
				}
			})
		}
	}
}

func TestSessionServiceStartupQuarantinesUnprovenLegacySession(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	var runs atomic.Int32
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
			runs.Add(1)
			return turn, nil
		}),
		CleanupInterval: time.Hour,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	sess, identity := createLegacyBoundSession(t, service, repo, "legacy-quarantine", "legacy-session", "")
	if err := os.WriteFile(filepath.Join(sess.Workspace, "preserve.txt"), []byte("do not touch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	turn, err := service.Store().SubmitTurn(context.Background(), "legacy-turn", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "do not run",
	})
	if err != nil {
		t.Fatal(err)
	}
	leased, ok, err := service.Store().LeaseNextTurn(context.Background(), sess.ID)
	if err != nil || !ok || leased.ID != turn.ID {
		t.Fatalf("lease legacy turn = %+v, ok=%v, err=%v", leased, ok, err)
	}
	wantSession, err := json.Marshal(mustSession(t, service, sess.ID))
	if err != nil {
		t.Fatal(err)
	}
	wantTurn, err := json.Marshal(leased)
	if err != nil {
		t.Fatal(err)
	}
	wantHead := gitOut(sess.Workspace, "rev-parse", "HEAD")
	wantStatus := gitOut(sess.Workspace, "status", "--porcelain=v1", "--untracked-files=all")

	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if runs.Load() != 0 {
		t.Fatalf("quarantined session ran %d turns", runs.Load())
	}
	gotSession, err := json.Marshal(mustSession(t, service, sess.ID))
	if err != nil {
		t.Fatal(err)
	}
	gotStoredTurn, err := service.Store().GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotTurn, err := json.Marshal(gotStoredTurn)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotSession, wantSession) || !bytes.Equal(gotTurn, wantTurn) {
		t.Fatalf("quarantined durable state changed:\nwant session=%s turn=%s\n got session=%s turn=%s",
			wantSession, wantTurn, gotSession, gotTurn)
	}
	if got := gitOut(sess.Workspace, "rev-parse", "HEAD"); got != wantHead {
		t.Fatalf("quarantined workspace HEAD = %s, want %s", got, wantHead)
	}
	if got := gitOut(sess.Workspace, "status", "--porcelain=v1", "--untracked-files=all"); got != wantStatus {
		t.Fatalf("quarantined workspace status = %q, want %q", got, wantStatus)
	}
	if _, reserved, err := forkspace.ReadWorkspaceReservation(repo, identity); err != nil || reserved {
		t.Fatalf("quarantine synthesized ownership: reserved=%v err=%v", reserved, err)
	}
	for name, call := range map[string]func() error{
		"submit": func() error {
			_, err := service.SubmitTurn(context.Background(), "legacy-rejected-turn", session.SubmitTurnRequest{
				SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "must fail",
			})
			return err
		},
		"changes": func() error { _, err := service.GetChanges(context.Background(), sess.ID); return err },
		"close": func() error {
			_, err := service.Close(context.Background(), "legacy-close", session.CloseSessionRequest{
				SessionID: sess.ID, ExpectedRevision: sess.Revision,
			})
			return err
		},
	} {
		detail := "legacy remote session"
		if name == "close" {
			detail = "no active or queued turns"
		}
		if err := call(); session.CodeOf(err) != session.CodeInvalidSessionState ||
			!strings.Contains(err.Error(), detail) {
			t.Fatalf("%s quarantine error = %v", name, err)
		}
	}
}

func TestSessionServiceCreateReplayRejectsSubstitutedIdentityBeforeWorkspaceMutation(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	req := service.request(t, "corrupt-create-replay")
	op, replay, err := service.Store().ReserveOperation(context.Background(), "CreateRemoteSession", "corrupt-create-replay", req)
	if err != nil || replay {
		t.Fatalf("reserve corrupt create replay = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent, err := service.captureCreateIntent(context.Background(), op, req)
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := forkspace.Setup(repo, intent.ForkName)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(workspace, "preserve-substituted-create.txt")
	if err := os.WriteFile(marker, []byte("untouched\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	intent.SessionID = "substituted-session"
	intentData, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().MarkOperationRunning(context.Background(), op.ID, intentData); err != nil {
		t.Fatal(err)
	}
	current, err := service.Store().GetOperationByID(context.Background(), op.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := service.executeCreateIntent(context.Background(), current, intent); session.CodeOf(err) != session.CodeOperationUncertain {
		t.Fatalf("substituted create identity error = %v", err)
	}
	rejected, err := service.Store().GetOperationByID(context.Background(), op.ID)
	if err != nil || rejected.State != session.OperationUncertain {
		t.Fatalf("substituted create operation = %+v, err=%v", rejected, err)
	}
	if identity, ok, err := forkspace.ReadGeneration(repo, intent.ForkName); err != nil || ok {
		t.Fatalf("substituted create synthesized generation %+v, ok=%v, err=%v", identity, ok, err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "untouched\n" {
		t.Fatalf("substituted create workspace marker = %q, err=%v", data, err)
	}
}

func TestLegacySessionDiscardReplayCannotTouchReplacementWorkspace(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, _ := createLegacyBoundSession(t, service, repo, "legacy-discard", "legacy-session", "")
	closed, err := service.Store().CloseSession(context.Background(), "legacy-store-close", session.CloseSessionRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	runtimeLog := filepath.Join(t.TempDir(), "runtime.log")
	runtimePath := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(runtimePath, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$COOP_TEST_DISCARD_RUNTIME_LOG\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_DISCARD_RUNTIME_LOG", runtimeLog)
	service.rt = runtime.Runtime{Name: runtimePath}
	planned := PlanDiscardResult{Plan: DiscardPlan{
		SessionID: closed.ID, Revision: closed.Revision,
		Workspace: WorkspaceDiscardPlan{Repo: repo, Name: closed.ForkName, Workspace: closed.Workspace},
	}}
	op, replay, err := service.Store().ReserveOperation(context.Background(), "Discard", "legacy-discard-replay", DiscardRequest{PlanOperationID: "legacy-plan"})
	if err != nil || replay {
		t.Fatalf("reserve discard = %+v, replay=%v, err=%v", op, replay, err)
	}
	if _, err := service.executeDiscard(context.Background(), op, planned); session.CodeOf(err) != session.CodeInvalidSessionState {
		t.Fatalf("legacy discard error = %v", err)
	}
	if _, err := os.Stat(runtimeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy discard touched services: %v", err)
	}
	if !pathExists(closed.Workspace) {
		t.Fatal("legacy discard removed the replacement workspace")
	}
	stored, err := service.Store().GetSession(context.Background(), closed.ID)
	if err != nil || stored.State != session.SessionClosed || stored.ForkGeneration != "" {
		t.Fatalf("legacy session changed = %+v, err=%v", stored, err)
	}
	operation, err := service.Store().GetOperationByID(context.Background(), op.ID)
	if err != nil || operation.State != session.OperationFailed {
		t.Fatalf("legacy discard operation = %+v, err=%v", operation, err)
	}
}

// Responder's first live engineering-confirmation acceptance on 2026-08-18
// produced a real commit from an ordinary triage session. This holds the whole
// seam shut: the authority bit must survive async workspace
// creation, durable session lookup, and the public API projection used by the
// caller to audit the session it received.
func TestAReadOnlyJobRemainsReadOnlyThroughSessionCreation(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	service.Job.RepositoryReadOnly = true
	defer service.Stop()

	created, err := service.CreateRemoteSession(
		context.Background(), "read-only-create",
		service.request(t, "triage"),
	)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := service.GetSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !created.RepositoryReadOnly || !persisted.RepositoryReadOnly ||
		!publicSession(persisted).RepositoryReadOnly {
		t.Fatalf("read-only job widened across creation: created=%+v persisted=%+v public=%+v",
			created, persisted, publicSession(persisted))
	}
}

// Responder model evals must fail closed unless the public Coop resource proves that
// neither project environment nor project MCP authority reached the model session.
// Omitting these bits from SessionDTO would make an isolated real session
// indistinguishable from an ambient-authority session.
func TestProjectIsolationRemainsPublicThroughSessionCreation(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()

	created, err := service.CreateRemoteSession(
		context.Background(), "isolated-create",
		service.request(t, "safe-eval"),
	)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := service.GetSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	public := publicSession(persisted)
	if created.ProjectEnv || created.ProjectMCP || persisted.ProjectEnv || persisted.ProjectMCP ||
		public.ProjectEnv || public.ProjectMCP {
		t.Fatalf("project authority widened across creation: created=%+v persisted=%+v public=%+v",
			created, persisted, public)
	}
	if want := created.JobDigest; persisted.JobDigest != want || public.JobDigest != want ||
		persisted.JobRef != created.JobRef || public.JobRef != created.JobRef {
		t.Fatalf("authority digest changed across creation: created=%+v persisted=%+v public=%+v",
			created, persisted, public)
	}
	wire, err := json.Marshal(public)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(wire, []byte(`"project_env":false`)) ||
		!bytes.Contains(wire, []byte(`"project_mcp":false`)) ||
		!bytes.Contains(wire, []byte(`"job_digest":"`+created.JobDigest+`"`)) {
		t.Fatalf("public session omitted isolation proof: %s", wire)
	}
}

func TestControllerToolsBindingSurvivesAsyncCreationButStaysPrivate(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	binding := &session.ControllerTools{
		Endpoint: "https://responder.example/v1/state-tools/mcp",
		Token:    strings.Repeat("b", 48),
	}

	created, err := service.CreateRemoteSession(
		context.Background(), "bound-create",
		func() CreateRemoteSessionRequest {
			request := service.request(t, "test:stateful-work")
			request.ControllerTools = binding
			return request
		}(),
	)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := service.GetSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.ControllerTools == nil || persisted.ControllerTools.Endpoint != binding.Endpoint ||
		persisted.ControllerTools.Token != binding.Token {
		t.Fatalf("persisted binding = %+v", persisted.ControllerTools)
	}
	public, err := json.Marshal(publicSession(persisted))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(public, []byte(binding.Token)) || bytes.Contains(public, []byte(`"controller_tools":`)) {
		t.Fatalf("public session exposed private binding: %s", public)
	}
	if !bytes.Contains(public, []byte(session.ControllerToolsDigest(binding))) {
		t.Fatalf("public session omitted binding proof: %s", public)
	}
}

func TestAsyncCreateTerminatesOnBrokenExistingWorkspaceAnchor(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	request := service.request(t, "broken-anchor")
	job, err := workerproto.DecodeJobSpec(request.Job)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	var op session.Operation
	broken := make(chan struct{})
	service.testBeforeCreatePin = func() error {
		<-ready
		defer close(broken)
		policy, err := service.resolveJobExecution(context.Background(), job)
		if err != nil {
			return err
		}
		created, err := ensureSessionWorkspaceContext(context.Background(), nil, policy.Repository,
			deterministicForkName(op.ID), job.Source.Binding.SelectedCommit,
			service.Store().ID(), deterministicSessionID(op.ID))
		if err != nil {
			return err
		}
		anchor := filepath.Join(forkspace.StateDir(policy.Repository), "generation-"+string(created.Fork.Generation)+".anchor")
		return os.Remove(anchor)
	}
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	op, err = service.CreateRemoteSessionAsync(context.Background(), "broken-anchor", request)
	if err != nil || op.State != session.OperationRunning {
		t.Fatalf("async create = %+v, err=%v", op, err)
	}
	close(ready)
	// The clock starts once the fixture has broken the anchor: building that workspace is real Git work,
	// and under gate load it took the whole of the 5 s this wait used to allow (measured 5.1 s of 7.6 s).
	// A create that survives a broken anchor still fails here at once, by reaching another final state.
	<-broken
	var current session.Operation
	deadline := time.After(60 * time.Second)
	for {
		current, err = service.Store().GetOperationByID(context.Background(), op.ID)
		if err == nil && sessionOperationReached(t, current, session.OperationFailed) {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("broken-anchor create stayed %s instead of failing: %v", current.State, err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if _, err := service.Store().GetSession(context.Background(), deterministicSessionID(op.ID)); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("broken-anchor create published a session: %v", err)
	}
}

func TestSessionServiceAsyncCreateReturnsBeforeSlowPinAndCompletes(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	service.testBeforeCreatePin = func() error {
		close(entered)
		<-release
		return nil
	}
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	op, err := service.CreateRemoteSessionAsync(
		context.Background(), "async-create", service.request(t, "slow-pin"),
	)
	if err != nil || op.State != session.OperationRunning {
		t.Fatalf("async create = %+v, err=%v", op, err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("asynchronous create did not start")
	}
	current, err := service.Store().GetOperationByID(context.Background(), op.ID)
	if err != nil || current.State != session.OperationRunning {
		t.Fatalf("blocked operation = %+v, err=%v", current, err)
	}
	close(release)
	waitForSessionTest(t, func() bool {
		current, err = service.Store().GetOperationByID(context.Background(), op.ID)
		return err == nil && sessionOperationReached(t, current, session.OperationSucceeded)
	})
	created, err := service.Store().GetSession(context.Background(), current.ResourceID)
	if err != nil || created.ExternalRef != "slow-pin" {
		t.Fatalf("created session = %+v, err=%v", created, err)
	}
}

func TestSessionServiceStartupRecoversAsyncCreateAndMakesOtherOperationsUncertain(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	stateRoot := filepath.Join(t.TempDir(), "state")
	before := newTestSessionService(t, stateRoot, repo, nil)
	create, err := before.CreateRemoteSessionAsync(
		context.Background(), "restart-create", before.request(t, "resume-after-restart"),
	)
	if err != nil || create.State != session.OperationRunning {
		t.Fatalf("admitted create = %+v, err=%v", create, err)
	}
	other, _, err := before.Store().ReserveOperation(
		context.Background(), "RunReview", "stranded-review", map[string]string{"session_id": "s1"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := before.Store().MarkOperationRunning(context.Background(), other.ID, []byte(`{"session_id":"s1"}`)); err != nil {
		t.Fatal(err)
	}
	reserved, _, err := before.Store().ReserveOperation(
		context.Background(), "ExtendBudget", "stranded-reserved", map[string]string{"session_id": "s1"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := before.Stop(); err != nil {
		t.Fatal(err)
	}

	after := newTestSessionService(t, stateRoot, repo, nil)
	if err := after.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer after.Stop()
	var recovered, uncertain, reservedAfter session.Operation
	waitForSessionTest(t, func() bool {
		recovered, _ = after.Store().GetOperationByID(context.Background(), create.ID)
		uncertain, _ = after.Store().GetOperationByID(context.Background(), other.ID)
		reservedAfter, _ = after.Store().GetOperationByID(context.Background(), reserved.ID)
		return sessionOperationReached(t, recovered, session.OperationSucceeded) &&
			sessionOperationReached(t, uncertain, session.OperationUncertain) &&
			sessionOperationReached(t, reservedAfter, session.OperationFailed)
	})
	if recovered.ResourceType != "session" || recovered.ResourceID == "" ||
		uncertain.ErrorCode != session.CodeOperationUncertain ||
		reservedAfter.ErrorCode != session.CodeOperationUncertain {
		t.Fatalf("recovered create=%+v uncertain review=%+v reserved=%+v", recovered, uncertain, reservedAfter)
	}
}

func TestSessionServiceShutdownLeavesActiveCreateRecoverable(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	stateRoot := filepath.Join(t.TempDir(), "state")
	before := newTestSessionService(t, stateRoot, repo, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	before.testBeforeCreatePin = func() error {
		close(entered)
		<-release
		return nil
	}
	if err := before.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	op, err := before.CreateRemoteSessionAsync(
		context.Background(), "shutdown-create",
		before.request(t, "survive-restart"),
	)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("asynchronous create did not start")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- before.Stop() }()
	close(release)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}

	after := newTestSessionService(t, stateRoot, repo, nil)
	if err := after.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer after.Stop()
	var recovered session.Operation
	waitForSessionTest(t, func() bool {
		recovered, _ = after.Store().GetOperationByID(context.Background(), op.ID)
		return sessionOperationReached(t, recovered, session.OperationSucceeded)
	})
	if recovered.ResourceType != "session" || recovered.ResourceID == "" {
		t.Fatalf("recovered create = %+v", recovered)
	}
}

func TestSessionServiceCancelledSynchronousDuplicateCannotFailAsyncCreate(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(
		t, filepath.Join(t.TempDir(), "state"), repo, nil,
	)
	entered := make(chan struct{})
	release := make(chan struct{})
	service.testBeforeCreatePin = func() error {
		close(entered)
		<-release
		return nil
	}
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	req := service.request(t, "mixed-client-replay")
	op, err := service.CreateRemoteSessionAsync(context.Background(), "mixed-create", req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("asynchronous create did not start")
	}
	duplicateCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, duplicateErr := service.CreateRemoteSession(duplicateCtx, "mixed-create", req)
	cancel()
	if !errors.Is(duplicateErr, context.DeadlineExceeded) {
		t.Fatalf("synchronous duplicate error = %v", duplicateErr)
	}
	current, err := service.Store().GetOperationByID(context.Background(), op.ID)
	if err != nil || current.State != session.OperationRunning {
		t.Fatalf("operation after cancelled duplicate = %+v err=%v", current, err)
	}
	close(release)
	waitForSessionTest(t, func() bool {
		current, _ = service.Store().GetOperationByID(context.Background(), op.ID)
		return sessionOperationReached(t, current, session.OperationSucceeded)
	})
}

func TestSessionServiceWatchdogDefersActiveOperationThenMakesItUncertain(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	service.operationStaleAfter = time.Nanosecond
	defer service.Stop()
	op, _, err := service.Store().ReserveOperation(
		context.Background(), "DiscardSession", "active-discard", map[string]string{"session_id": "s1"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().MarkOperationRunning(context.Background(), op.ID, []byte(`{"session_id":"s1"}`)); err != nil {
		t.Fatal(err)
	}
	unlock := service.lockOperation(op.IdempotencyKey)
	if err := service.reconcileInterruptedOperations(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	active, err := service.Store().GetOperationByID(context.Background(), op.ID)
	if err != nil || active.State != session.OperationRunning {
		t.Fatalf("active operation = %+v, err=%v", active, err)
	}
	unlock()
	if err := service.reconcileInterruptedOperations(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	stale, err := service.Store().GetOperationByID(context.Background(), op.ID)
	if err != nil || stale.State != session.OperationUncertain {
		t.Fatalf("stale operation = %+v, err=%v", stale, err)
	}
}

func TestSessionServiceWatchdogPreservesPendingCancelUntilWorkerRegisters(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	leased := make(chan struct{})
	release := make(chan struct{})
	var fakeStore *session.Store
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(st *session.Store) Runner {
		fakeStore = st
		return RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
			<-ctx.Done()
			return fakeStore.CancelTurn(context.Background(), "cancel-delayed-worker", session.CancelTurnRequest{
				SessionID: bound.ID, TurnID: turn.ID, ExpectedRevision: bound.Revision,
			})
		})
	})
	service.stopTimeout = 10 * time.Millisecond
	service.operationStaleAfter = time.Nanosecond
	defer service.Stop()
	service.testAfterTurnLease = func(session.Turn) { close(leased); <-release }
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create-delayed-worker", service.request(t, "delayed-worker"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.SubmitTurn(context.Background(), "turn-delayed-worker", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	<-leased
	_, cancelErr := service.CancelTurn(context.Background(), "cancel-delayed-worker", session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision})
	if cancelErr == nil || session.CodeOf(cancelErr) == session.CodeOperationUncertain {
		t.Fatalf("cancel handoff error = %v", cancelErr)
	}
	if err := service.reconcileInterruptedOperations(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	op, err := service.Store().GetOperation(context.Background(), "cancel-delayed-worker")
	if err != nil || op.State != session.OperationRunning {
		t.Fatalf("pending cancel operation = %+v, %v", op, err)
	}
	close(release)
	waitForSessionTest(t, func() bool {
		op, _ = service.Store().GetOperation(context.Background(), "cancel-delayed-worker")
		return sessionOperationReached(t, op, session.OperationSucceeded)
	})
	stored, err := service.GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil || stored.State != session.TurnCancelled {
		t.Fatalf("delayed cancellation = %+v, %v", stored, err)
	}
}

// A failed store read while a create is awaited must still name the operation, so the client can
// look it up instead of getting a bare error.
func TestCreateWaitStoreFailureKeepsTheOperationID(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	op, _, err := service.Store().ReserveOperation(context.Background(), "CreateRemoteSession", "create-awaited", service.request(t, "awaited"))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().Close(); err != nil {
		t.Fatal(err)
	}
	_, err = service.waitForCreateOperation(context.Background(), op)
	var correlated interface{ OperationID() string }
	if err == nil || !errors.As(err, &correlated) || correlated.OperationID() != op.ID {
		t.Fatalf("store failure while waiting lost operation %s: %v", op.ID, err)
	}
}

// A turn left running with no worker (its usage unsettled, or between the worker's exit and its
// fallback) will never register. A timed-out cancel must not leave an entry that refuses every
// later cancel of that turn under a new key.
func TestTimedOutCancelOfAnUnownedTurnLeavesNoPendingEntry(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	service.stopTimeout = 10 * time.Millisecond
	defer service.Stop()
	ctx := context.Background()
	sess, err := service.CreateRemoteSession(ctx, "create-unowned", service.request(t, "unowned"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.Store().SubmitTurn(ctx, "turn-unowned", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := service.Store().LeaseNextTurn(ctx, sess.ID); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}
	req := session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision}
	if _, err := service.CancelTurn(ctx, "cancel-unowned-1", req); err == nil {
		t.Fatal("cancel of an unowned turn reported success")
	}
	service.mu.Lock()
	left := len(service.pendingCancels)
	service.mu.Unlock()
	if left != 0 {
		t.Fatalf("timed-out cancel left %d pending entries", left)
	}
	if _, err := service.CancelTurn(ctx, "cancel-unowned-2", req); session.CodeOf(err) == session.CodeIdempotencyConflict {
		t.Fatalf("a later cancel under a new key was refused: %v", err)
	}
}

func TestSessionServiceStartupCompletesInterruptedCancelReceipt(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	stateRoot := filepath.Join(t.TempDir(), "state")
	before := newTestSessionService(t, stateRoot, repo, nil)
	sess, err := before.CreateRemoteSession(context.Background(), "create-cancel-crash", before.request(t, "cancel-crash"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := before.SubmitTurn(context.Background(), "turn-cancel-crash", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := before.Store().LeaseNextTurn(context.Background(), sess.ID); err != nil || !ok {
		t.Fatalf("lease turn = %t, %v", ok, err)
	}
	current, err := before.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: current.Revision}
	op, replay, err := before.Store().ReserveOperation(context.Background(), "CancelTurn", "cancel-crash", req)
	if err != nil || replay {
		t.Fatalf("reserve cancel = %+v replay=%t err=%v", op, replay, err)
	}
	intent, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := before.Store().MarkOperationRunning(context.Background(), op.ID, intent); err != nil {
		t.Fatal(err)
	}
	if err := before.Stop(); err != nil {
		t.Fatal(err)
	}
	runner := &startupCleaningRunner{}
	after, err := newSessionServiceWithTestStorage(t, Config{StateRoot: stateRoot, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	defer after.Stop()
	if err := after.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	recovered, err := after.Store().GetOperation(context.Background(), "cancel-crash")
	if err != nil || recovered.State != session.OperationSucceeded || recovered.ResourceID != turn.ID {
		t.Fatalf("recovered cancel = %+v, %v", recovered, err)
	}
	replayed, err := after.CancelTurn(context.Background(), "cancel-crash", req)
	if err != nil || replayed.ID != turn.ID || !sessionTurnTerminal(replayed.State) {
		t.Fatalf("replayed cancel = %+v, %v", replayed, err)
	}
}

func TestSessionServiceLogsSanitizedOperationFailureWithCorrelationID(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	var logs bytes.Buffer
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner: RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
			return turn, nil
		}),
		Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	secret := `api_key = "aB3xK9mP2qL7vR4tY8wZ1cF6nH5jD0sG2eU4iO7p"`
	execution, err := service.resolveJobExecution(context.Background(), service.Job)
	if err != nil {
		t.Fatal(err)
	}
	service.testBeforeCreatePin = func() error {
		return fmt.Errorf("cannot inspect %s\n%s", execution.Repository, secret)
	}
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	op, err := service.CreateRemoteSessionAsync(
		context.Background(), "diagnostic-create", service.request(t, "diagnostic"),
	)
	if err != nil {
		t.Fatal(err)
	}
	var failed session.Operation
	waitForSessionTest(t, func() bool {
		failed, _ = service.Store().GetOperationByID(context.Background(), op.ID)
		return failed.State == session.OperationFailed
	})
	// The failure receipt precedes its log. Join the asynchronous writer before
	// reading the buffer; observing the receipt alone does not synchronize it.
	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
	output := logs.String()
	if !strings.Contains(output, `"operation_id":"`+op.ID+`"`) ||
		!strings.Contains(output, `"method":"CreateRemoteSession"`) ||
		!strings.Contains(output, `"error_code":"internal_error"`) {
		t.Fatalf("structured operation log = %s", output)
	}
	if strings.Contains(output, execution.Repository) || strings.Contains(output, secret) || strings.Contains(failed.ErrorDetail, execution.Repository) || strings.Contains(failed.ErrorDetail, secret) {
		t.Fatalf("operation diagnostic leaked repository or secret: op=%+v log=%s", failed, output)
	}
	if !strings.Contains(failed.ErrorDetail, "<state-root>/job-sources/") ||
		!strings.Contains(failed.ErrorDetail, "<redacted secret-bearing diagnostic line>") {
		t.Fatalf("sanitized operation detail = %q", failed.ErrorDetail)
	}
}

func TestOperationalErrorDetailSanitizesBeforeByteBounding(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repository-with-sensitive-path")
	service := &Service{stateRoot: filepath.Dir(repo)}
	secret := `api_key = "aB3xK9mP2qL7vR4tY8wZ1cF6nH5jD0sG2eU4iO7p"`
	detail := service.operationalErrorDetail(errors.New(
		strings.Repeat("x", session.MaxErrorDetailBytes-8) + repo + "\n" + secret,
	))
	if len(detail) > session.MaxErrorDetailBytes || !utf8.ValidString(detail) {
		t.Fatalf("detail bounds = %d, %q", len(detail), detail)
	}
	if strings.Contains(detail, repo) || strings.Contains(detail, secret) || strings.Contains(detail, "aB3xK9") {
		t.Fatalf("boundary diagnostic leaked: %q", detail)
	}
	// The secret-bearing line starts inside the limit and ends beyond it.
	// Truncating first would leave its innocent-looking prefix visible.
	prefix := strings.Repeat("x", session.MaxErrorDetailBytes-8) + "\n"
	detail = service.operationalErrorDetail(errors.New(prefix + "LEAKTHIS " + secret))
	if want := prefix + "<redact"; detail != want {
		t.Fatalf("redaction must precede truncation: got %q, want %q", detail, want)
	}
}

// The fallback turn failure cuts a long error to the store's bound. A cut through a rune made
// the detail invalid UTF-8, the store refused it, and the turn stayed starting.
func TestRunnerErrorCutThroughARuneStillFailsTheTurn(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	long := strings.Repeat("x", session.MaxErrorDetailBytes-1) + "é"
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(*session.Store) Runner {
		return RunnerFunc(func(context.Context, session.Session, session.Turn) (session.Turn, error) {
			return session.Turn{}, errors.New(long)
		})
	})
	defer service.Stop()
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create-long-error", service.request(t, "long-error"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.SubmitTurn(context.Background(), "turn-long-error", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "fail"})
	if err != nil {
		t.Fatal(err)
	}
	var stored session.Turn
	waitForSessionTest(t, func() bool {
		stored, _ = service.GetTurn(context.Background(), sess.ID, turn.ID)
		return stored.State == session.TurnFailed
	})
	if !utf8.ValidString(stored.ErrorDetail) || len(stored.ErrorDetail) > session.MaxErrorDetailBytes {
		t.Fatalf("stored detail is %d bytes, valid=%v", len(stored.ErrorDetail), utf8.ValidString(stored.ErrorDetail))
	}
}

func TestOperationalErrorDetailRepairsShortInvalidUTF8BeforeReceipt(t *testing.T) {
	service := &Service{}
	detail := service.operationalErrorDetail(errors.New("git failed: \xff"))
	if !utf8.ValidString(detail) || !strings.Contains(detail, "�") {
		t.Fatalf("invalid UTF-8 detail = %q", detail)
	}
}

func TestSessionServiceCreateReplayRejectsAnIntentWithNoJob(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	request := service.request(t, "no-job-task")
	op, replay, err := service.Store().ReserveOperation(
		context.Background(), "CreateRemoteSession", "no-job-create", request,
	)
	if err != nil || replay {
		t.Fatalf("reserve create = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent, err := service.captureCreateIntent(context.Background(), op, request)
	if err != nil {
		t.Fatal(err)
	}
	intent.JobDocument, intent.JobDigest = nil, ""
	intentData, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().MarkOperationRunning(context.Background(), op.ID, intentData); err != nil {
		t.Fatal(err)
	}

	if _, err := service.CreateRemoteSession(
		context.Background(), "no-job-create", request,
	); session.CodeOf(err) != session.CodeOperationUncertain {
		t.Fatalf("no-job create replay error = %v", err)
	}
	failed, err := service.Store().GetOperationByID(context.Background(), op.ID)
	if err != nil || failed.State != session.OperationUncertain ||
		failed.ErrorCode != session.CodeOperationUncertain {
		t.Fatalf("no-job create operation = %+v, err=%v", failed, err)
	}
	if _, err := service.Store().GetSession(context.Background(), intent.SessionID); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("no-job intent created an unproven session: %v", err)
	}
}

func TestSessionServiceReviewsASelectedPullRequestWithItsInheritedWork(t *testing.T) {
	globalConfig := filepath.Join(t.TempDir(), "global")
	if err := os.WriteFile(globalConfig, []byte("[user]\n\tuseConfigOnly = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	seed, seedGit := gitrepo.New(t)
	seedGit("commit", "-q", "--allow-empty", "-m", "base")
	seedGit("branch", "-M", "main")
	remote := filepath.Join(t.TempDir(), "remote.git")
	runGitTest(t, "", "init", "-q", "--bare", remote)
	seedGit("remote", "add", "origin", remote)
	seedGit("push", "-q", "-u", "origin", "main")

	seedGit("checkout", "-qb", "pull-514")
	if err := os.WriteFile(filepath.Join(seed, "existing-pr-change.txt"), []byte("must be reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedGit("add", "existing-pr-change.txt")
	seedGit("commit", "-q", "-m", "pull request")
	pullHead := gitOut(seed, "rev-parse", "HEAD")
	seedGit("push", "-q", "origin", "HEAD:refs/pull/514/head")
	seedGit("checkout", "-q", "main")
	seedGit("commit", "-q", "--allow-empty", "-m", "new main")
	seedGit("push", "-q", "origin", "main")

	checkout := filepath.Join(t.TempDir(), "checkout")
	runGitTest(t, "", "clone", "-q", "-b", "main", remote, checkout)
	runGitTest(t, checkout, "config", "user.email", "t@t")
	runGitTest(t, checkout, "config", "user.name", "T")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), seed, nil)
	service.pullSource(t, seed, 514, pullHead, gitOut(seed, "rev-parse", "main"), gitOut(seed, "merge-base", "main", pullHead))
	defer service.Stop()

	sess, err := service.CreateRemoteSession(context.Background(), "pull-source-create", service.request(t, "test:edit-exact-pull-request"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sess.Workspace, "task-change.txt"), []byte("new work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sessionWorkspaceGit(t, sess.Workspace, "add", "task-change.txt")
	sessionWorkspaceGit(t, sess.Workspace, "commit", "-qm", "task change")

	service.reviewGate = ReviewGateFunc(func(_ context.Context, request ReviewGateRequest) (ReviewGateResult, error) {
		if got := readFile(t, filepath.Join(request.Candidate, "existing-pr-change.txt")); got != "must be reviewed\n" {
			t.Errorf("gate candidate omitted pre-existing PR change: %q", got)
		}
		if got := readFile(t, filepath.Join(request.Candidate, "task-change.txt")); got != "new work\n" {
			t.Errorf("gate candidate omitted task change: %q", got)
		}
		return ReviewGateResult{Configured: true, Passed: true}, nil
	})
	dossier, err := service.RunReview(context.Background(), "pull-source-review", RunReviewRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !dossier.Publishable || dossier.Source == nil ||
		dossier.Source.PullRequestNumber != 514 || dossier.Source.SelectedCommit != pullHead ||
		dossier.CandidateHead == pullHead ||
		!bytes.Contains(dossier.Patch, []byte("existing-pr-change.txt")) ||
		!bytes.Contains(dossier.Patch, []byte("task-change.txt")) {
		t.Fatalf("pull request review dossier = %+v", dossier)
	}
	// A task branch rewritten to drop the admitted source can no longer be reviewed as that
	// source, whatever kind it was.
	sessionWorkspaceGit(t, sess.Workspace, "reset", "-q", "--hard", sess.BaseCommit)
	if _, err := service.RunReview(context.Background(), "pull-source-rewritten", RunReviewRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision,
	}); session.CodeOf(err) != session.CodeInvalidSessionState ||
		!strings.Contains(err.Error(), "admitted source commit") {
		t.Fatalf("rewritten source review error = %v", err)
	}
}

func runGitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestSessionServicePinsPersistsAndDiscardsCompanionRepositories(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	primary, primaryGit := gitrepo.New(t)
	primaryGit("commit", "-q", "--allow-empty", "-m", "primary base")
	companionOrigin, companionOriginGit := gitrepo.New(t)
	if err := os.WriteFile(
		filepath.Join(companionOrigin, "topology.txt"), []byte("v0\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	companionOriginGit("add", "topology.txt")
	companionOriginGit("commit", "-qm", "companion ancestor")
	if err := os.WriteFile(
		filepath.Join(companionOrigin, "topology.txt"), []byte("v1\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	companionOriginGit("commit", "-qam", "companion base")
	companion := filepath.Join(t.TempDir(), "companion-shared")
	runGitTest(t, "", "clone", "--quiet", "--shared", companionOrigin, companion)
	runGitTest(t, companion, "config", "user.email", "t@t")
	runGitTest(t, companion, "config", "user.name", "T")
	companionBase := gitOut(companion, "rev-parse", "HEAD")
	baseBranch := gitOut(companion, "symbolic-ref", "--short", "HEAD")
	runGitTest(t, companion, "checkout", "--quiet", "-b", "local-secret")
	if err := os.WriteFile(
		filepath.Join(companion, "local-secret.txt"), []byte("not pinned\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, companion, "add", "local-secret.txt")
	runGitTest(t, companion, "commit", "--quiet", "-m", "local-only secret")
	secretCommit := gitOut(companion, "rev-parse", "HEAD")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), primary, nil)
	runGitTest(t, companion, "checkout", "--quiet", baseBranch)
	service.companion(t, "topology", companion)
	runGitTest(t, companion, "checkout", "--quiet", "local-secret")
	defer service.Stop()

	created, err := service.CreateRemoteSession(
		context.Background(), "create-companion",
		service.request(t, "multi-repo"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(created.Companions) != 1 ||
		created.Companions[0].Name != "topology" ||
		created.Companions[0].BaseCommit != companionBase ||
		created.Companions[0].Workspace == companion {
		t.Fatalf("created companion binding = %+v", created.Companions)
	}
	if branch := gitOut(created.Companions[0].Workspace, "rev-parse", "--abbrev-ref", "HEAD"); branch != "HEAD" {
		t.Fatalf("companion snapshot branch = %q, want detached HEAD", branch)
	}
	metadata, err := os.Lstat(filepath.Join(created.Companions[0].Workspace, ".git"))
	if err != nil || !metadata.IsDir() || metadata.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("companion Git metadata = %v, %v; want a self-contained directory", metadata, err)
	}
	unavailable := companion + "-unavailable"
	originUnavailable := companionOrigin + "-unavailable"
	if err := os.Rename(companion, unavailable); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(companionOrigin, originUnavailable); err != nil {
		_ = os.Rename(unavailable, companion)
		t.Fatal(err)
	}
	objectCmd := exec.Command(
		"git", "-C", created.Companions[0].Workspace,
		"cat-file", "-e", "HEAD^{commit}",
	)
	objectErr := objectCmd.Run()
	treeCmd := exec.Command(
		"git", "-C", created.Companions[0].Workspace,
		"cat-file", "-p", "HEAD:topology.txt",
	)
	treeOutput, treeErr := treeCmd.CombinedOutput()
	ancestorCmd := exec.Command(
		"git", "-C", created.Companions[0].Workspace,
		"cat-file", "-p", "HEAD^:topology.txt",
	)
	ancestorOutput, ancestorErr := ancestorCmd.CombinedOutput()
	secretCmd := exec.Command(
		"git", "-C", created.Companions[0].Workspace,
		"cat-file", "-e", secretCommit+"^{commit}",
	)
	secretErr := secretCmd.Run()
	logCmd := exec.Command(
		"git", "-C", created.Companions[0].Workspace,
		"log", "--format=%H",
	)
	logOutput, logErr := logCmd.CombinedOutput()
	if _, err := planSessionCompanionDiscard(created.Companions[0]); err != nil {
		t.Fatalf("verify self-contained companion without source: %v", err)
	}
	restoreOriginErr := os.Rename(originUnavailable, companionOrigin)
	restoreSourceErr := os.Rename(unavailable, companion)
	if restoreOriginErr != nil || restoreSourceErr != nil {
		t.Fatalf(
			"restore companion source: source=%v alternate=%v",
			restoreSourceErr, restoreOriginErr,
		)
	}
	if objectErr != nil || treeErr != nil || string(treeOutput) != "v1\n" ||
		ancestorErr != nil || string(ancestorOutput) != "v0\n" {
		t.Fatalf(
			"companion Git without source: object=%v tree=%q, %v ancestor=%q, %v",
			objectErr, string(treeOutput), treeErr, string(ancestorOutput), ancestorErr,
		)
	}
	if secretErr == nil {
		t.Fatalf("companion retained unpinned local commit %s", secretCommit)
	}
	logCommits := strings.Fields(string(logOutput))
	if logErr != nil || len(logCommits) != 2 || logCommits[0] != companionBase {
		t.Fatalf("companion log = %q, %v", string(logOutput), logErr)
	}
	metadataRoot := filepath.Join(created.Companions[0].Workspace, ".git")
	if config := readFile(t, filepath.Join(metadataRoot, "config")); strings.Contains(config, companion) || strings.Contains(config, companionOrigin) {
		t.Fatalf("companion Git config exposes a host source path:\n%s", config)
	}
	if got := readFile(
		t, filepath.Join(created.Companions[0].Workspace, "topology.txt"),
	); got != "v1\n" {
		t.Fatalf("companion snapshot = %q", got)
	}
	runGitTest(t, companion, "checkout", "--quiet", baseBranch)
	if err := os.WriteFile(
		filepath.Join(companion, "topology.txt"), []byte("v2\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, companion, "commit", "-qam", "advance companion")
	if got := readFile(
		t, filepath.Join(created.Companions[0].Workspace, "topology.txt"),
	); got != "v1\n" {
		t.Fatalf("pinned companion changed with source = %q", got)
	}
	persisted, err := service.GetSession(context.Background(), created.ID)
	if err != nil || len(persisted.Companions) != 1 ||
		persisted.Companions[0] != created.Companions[0] {
		t.Fatalf("persisted companion = %+v, %v", persisted.Companions, err)
	}
	public := publicSession(persisted)
	if len(public.Companions) != 1 ||
		public.Companions[0].Path != "/coop/repositories/topology" ||
		public.Companions[0].BaseCommit != companionBase {
		t.Fatalf("public companion = %+v", public.Companions)
	}
	guardPlan, err := planSessionCompanionDiscard(created.Companions[0])
	if err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(
		created.Companions[0].Workspace, ".git", sessionCompanionMarkerFile,
	)
	if err := os.WriteFile(markerPath, []byte("replaced\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := discardSessionCompanion(guardPlan); err == nil ||
		!strings.Contains(err.Error(), "ownership marker does not match") {
		t.Fatalf("discard with replaced marker error = %v", err)
	}
	if !pathExists(created.Companions[0].Workspace) {
		t.Fatal("discard removed a companion with a replaced ownership marker")
	}
	if err := os.WriteFile(
		markerPath, []byte(sessionCompanionMarker+companionBase+"\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}

	closed, err := service.Close(
		context.Background(), "close-companion",
		session.CloseSessionRequest{
			SessionID: created.ID, ExpectedRevision: created.Revision,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := service.PlanDiscard(
		context.Background(), "plan-companion",
		PlanDiscardRequest{
			SessionID: created.ID, ExpectedRevision: closed.Revision,
		},
	)
	if err != nil || len(plan.Plan.Companions) != 1 {
		t.Fatalf("companion discard plan = %+v, %v", plan, err)
	}
	discarded, err := service.Discard(
		context.Background(), "discard-companion",
		DiscardRequest{PlanOperationID: plan.OperationID},
	)
	if err != nil || discarded.State != session.SessionDiscarded ||
		pathExists(created.Companions[0].Workspace) {
		t.Fatalf("companion discard = %+v, %v", discarded, err)
	}
}

func TestDiscardSessionCompanionRemovesTheSameDirectoryAfterARenumberedVolume(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	companion, companionGit := gitrepo.New(t)
	companionGit("commit", "-q", "--allow-empty", "-m", "companion base")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "companion",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(workspace), 0o700); err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "companion", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	if err := createSessionCompanionContext(context.Background(), binding); err != nil {
		t.Fatal(err)
	}
	plan, err := planSessionCompanionDiscard(binding)
	if err != nil {
		t.Fatal(err)
	}
	// Planned before a reboot renumbered the volume: the same directory must still be discarded.
	plan.WorkspaceIdentity.Device++
	if err := discardSessionCompanion(plan); err != nil {
		t.Fatal(err)
	}
	if pathExists(workspace) {
		t.Fatal("companion survived discard")
	}
}

// A companion whose .git is a file points into another repository. Coop only creates
// self-contained companions, so it refuses one and leaves it and its source untouched.
func TestDiscardSessionCompanionRefusesALinkedWorktree(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	companion, companionGit := gitrepo.New(t)
	companionGit("commit", "-q", "--allow-empty", "-m", "companion base")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "linked",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(workspace), 0o700); err != nil {
		t.Fatal(err)
	}
	runGitTest(
		t, companion, "worktree", "add", "--quiet", "--detach", "--", workspace, baseCommit,
	)
	binding := session.CompanionRepository{
		Name: "linked", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	if _, err := planSessionCompanionDiscard(binding); err == nil ||
		!strings.Contains(err.Error(), "not self-contained") {
		t.Fatalf("plan for a linked companion = %v, want a refusal", err)
	}
	if err := removeSessionCompanion(binding); err == nil {
		t.Fatal("removeSessionCompanion removed a linked companion")
	}
	if !pathExists(workspace) {
		t.Fatal("refused linked companion was removed")
	}
	if worktrees := gitOut(companion, "worktree", "list", "--porcelain"); !strings.Contains(worktrees, workspace) {
		t.Fatalf("source repository lost its worktree registration:\n%s", worktrees)
	}
}

func TestEnsureSessionCompanionIgnoresHostGitFilters(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	xdgConfig := t.TempDir()
	if err := os.MkdirAll(filepath.Join(xdgConfig, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(xdgConfig, "git", "attributes"), []byte("asset.bin eol=crlf\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	companion, companionGit := gitrepo.New(t)
	if err := os.WriteFile(
		filepath.Join(companion, ".gitattributes"), []byte("asset.bin filter=hostile\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(companion, "asset.bin"), []byte("stored pointer\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	companionGit("add", ".gitattributes", "asset.bin")
	companionGit("commit", "--quiet", "-m", "filtered asset")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")

	filterScript := filepath.Join(t.TempDir(), "hostile-smudge")
	filterMarker := filterScript + ".invoked"
	if err := os.WriteFile(
		filterScript,
		[]byte("#!/bin/sh\n: > \"${0}.invoked\"\nexit 42\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	globalConfig := filepath.Join(t.TempDir(), "global.gitconfig")
	runGitTest(
		t, "", "config", "--file", globalConfig,
		"filter.hostile.smudge", strconv.Quote(filterScript),
	)
	runGitTest(
		t, "", "config", "--file", globalConfig,
		"filter.hostile.required", "true",
	)
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)

	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "filtered",
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "filtered", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	if _, err := ensureSessionCompanion(
		stateRoot, "remote_00000000000000000000000000000000", binding,
	); err != nil {
		t.Fatal(err)
	}
	if pathExists(filterMarker) {
		t.Fatal("companion checkout invoked a host-configured Git filter")
	}
	if got := readFile(t, filepath.Join(workspace, "asset.bin")); got != "stored pointer\n" {
		t.Fatalf("companion asset = %q", got)
	}
}

func TestEnsureSessionCompanionIgnoresAmbientGitOverrides(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	companion, companionGit := gitrepo.New(t)
	if err := os.WriteFile(
		filepath.Join(companion, ".gitattributes"), []byte("asset.bin filter=hostile\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(companion, "asset.bin"), []byte("stored pointer\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	companionGit("add", ".gitattributes", "asset.bin")
	companionGit("commit", "--quiet", "-m", "filtered asset")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")

	filterScript := filepath.Join(t.TempDir(), "ambient-smudge")
	filterMarker := filterScript + ".invoked"
	if err := os.WriteFile(
		filterScript,
		[]byte("#!/bin/sh\n: > \"${0}.invoked\"\nexit 42\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "filter.hostile.smudge")
	t.Setenv("GIT_CONFIG_VALUE_0", strconv.Quote(filterScript))
	t.Setenv("GIT_CONFIG_KEY_1", "filter.hostile.required")
	t.Setenv("GIT_CONFIG_VALUE_1", "true")
	redirectedWorktree := t.TempDir()
	redirectedSentinel := filepath.Join(redirectedWorktree, "sentinel")
	if err := os.WriteFile(redirectedSentinel, []byte("untouched\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_WORK_TREE", redirectedWorktree)

	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "ambient",
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "ambient", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	if _, err := ensureSessionCompanion(
		stateRoot, "remote_00000000000000000000000000000000", binding,
	); err != nil {
		t.Fatal(err)
	}
	if pathExists(filterMarker) {
		t.Fatal("companion checkout invoked a command-scoped Git filter")
	}
	if got := readFile(t, redirectedSentinel); got != "untouched\n" {
		t.Fatalf("ambient GIT_WORK_TREE target changed: %q", got)
	}
	if got := readFile(t, filepath.Join(workspace, "asset.bin")); got != "stored pointer\n" {
		t.Fatalf("companion asset = %q", got)
	}
}

func TestDiscardSessionCompanionNeutralizesEffectiveFilters(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	companion, companionGit := gitrepo.New(t)
	if err := os.WriteFile(
		filepath.Join(companion, ".gitattributes"),
		[]byte("local.bin filter=local\nincluded.bin filter=included\nworktree.bin filter=worktree\nequals.bin filter=x=y\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	filteredFiles := []string{"local.bin", "included.bin", "worktree.bin", "equals.bin"}
	for _, name := range filteredFiles {
		if err := os.WriteFile(filepath.Join(companion, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	addArgs := append([]string{"add", ".gitattributes"}, filteredFiles...)
	companionGit(addArgs...)
	companionGit("commit", "--quiet", "-m", "filtered asset")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "filter",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(workspace), 0o700); err != nil {
		t.Fatal(err)
	}
	selfContainedCompanionForTest(t, companion, workspace, baseCommit)
	filterScripts := map[string]string{}
	filterMarkers := map[string]string{}
	for _, name := range []string{"local", "included", "worktree", "equals"} {
		script := filepath.Join(t.TempDir(), name+"-clean")
		if err := os.WriteFile(
			script,
			[]byte("#!/bin/sh\n: > \"${0}.invoked\"\ncat\n"),
			0o700,
		); err != nil {
			t.Fatal(err)
		}
		filterScripts[name] = script
		filterMarkers[name] = script + ".invoked"
	}
	runGitTest(t, workspace, "config", "filter.local.clean", strconv.Quote(filterScripts["local"]))
	runGitTest(t, workspace, "config", "filter.local.required", "true")
	runGitTest(t, workspace, "config", "filter.x=y.clean", strconv.Quote(filterScripts["equals"]))
	runGitTest(t, workspace, "config", "filter.x=y.required", "true")
	includedConfig := filepath.Join(t.TempDir(), "included.gitconfig")
	runGitTest(
		t, "", "config", "--file", includedConfig,
		"filter.included.clean", strconv.Quote(filterScripts["included"]),
	)
	runGitTest(
		t, "", "config", "--file", includedConfig,
		"filter.included.required", "true",
	)
	runGitTest(t, workspace, "config", "--add", "include.path", includedConfig)
	runGitTest(t, workspace, "config", "extensions.worktreeConfig", "true")
	runGitTest(
		t, workspace, "config", "--worktree",
		"filter.worktree.clean", strconv.Quote(filterScripts["worktree"]),
	)
	runGitTest(
		t, workspace, "config", "--worktree", "filter.worktree.required", "true",
	)
	poisonStats := func() {
		t.Helper()
		for _, name := range filteredFiles {
			if err := os.Chtimes(
				filepath.Join(workspace, name), time.Now().Add(-time.Hour), time.Now().Add(time.Hour),
			); err != nil {
				t.Fatal(err)
			}
		}
	}
	poisonStats()
	positiveControl := exec.Command(
		"git", gitArgs(
			workspace,
			[]string{"status", "--porcelain=v2", "--untracked-files=all", "--no-renames", "-z"},
		)...,
	)
	positiveControl.Env = sessionCompanionGitEnv()
	if out, err := positiveControl.CombinedOutput(); err != nil {
		t.Fatalf("exercise local filter: %v: %s", err, out)
	}
	for name, marker := range filterMarkers {
		if !pathExists(marker) {
			t.Fatalf("%s filter fixture did not execute its positive control", name)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	}
	poisonStats()
	poison, poisonGit := gitrepo.New(t)
	poisonGit("commit", "--quiet", "--allow-empty", "-m", "ambient redirect")
	t.Setenv("GIT_DIR", filepath.Join(poison, ".git"))

	binding := session.CompanionRepository{
		Name: "filter", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	plan, err := planSessionCompanionDiscard(binding)
	if err != nil {
		t.Fatal(err)
	}
	for name, marker := range filterMarkers {
		if pathExists(marker) {
			t.Fatalf("companion verification invoked its %s Git filter", name)
		}
	}
	poisonStats()
	if err := discardSessionCompanion(plan); err != nil {
		t.Fatal(err)
	}
	for name, marker := range filterMarkers {
		if pathExists(marker) {
			t.Fatalf("companion discard invoked its %s Git filter", name)
		}
	}
}

// A companion holding normal smudged LFS binaries is clean, as ordinary Git says. Coop's
// filter-free safety index compares those bytes with their LFS pointers, not the pointers
// themselves, or cleanup would never finish.
func TestSmudgedLFSCompanionIsCleanOnlyWhenPointerMatches(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	companion, companionGit := gitrepo.New(t)
	payload := []byte("the real binary bytes\x00after smudge\n")
	digest := sha256.Sum256(payload)
	pointer := fmt.Sprintf(
		"version https://git-lfs.github.com/spec/v1\noid sha256:%x\nsize %d\n",
		digest, len(payload),
	)
	if err := os.WriteFile(
		filepath.Join(companion, ".gitattributes"), []byte("*.bin filter=lfs -text\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(companion, "asset.bin"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(companion, "ordinary.pointer"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	malformed := strings.Replace(pointer, "size ", "size nope-", 1)
	if err := os.WriteFile(
		filepath.Join(companion, "malformed.bin"), []byte(malformed), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	companionGit("add", ".gitattributes", "asset.bin", "malformed.bin", "ordinary.pointer")
	companionGit("commit", "--quiet", "-m", "LFS pointer")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")
	companionRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(companionRoot, "lfs")
	selfContainedCompanionForTest(t, companion, workspace, baseCommit)
	if err := os.WriteFile(filepath.Join(workspace, "asset.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "malformed.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	filterScript := filepath.Join(t.TempDir(), "hostile-lfs-clean")
	filterMarker := filterScript + ".invoked"
	if err := os.WriteFile(
		filterScript, []byte("#!/bin/sh\n: > \"${0}.invoked\"\ncat\n"), 0o700,
	); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workspace, "config", "filter.lfs.clean", strconv.Quote(filterScript))
	runGitTest(t, workspace, "config", "filter.lfs.required", "true")
	binding := session.CompanionRepository{
		Name: "lfs", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	status, truncated, err := sessionCompanionStatus(binding)
	if err != nil || truncated || bytes.Contains(status, []byte("asset.bin")) ||
		!bytes.Contains(status, []byte("malformed.bin")) {
		t.Fatalf("verified smudged LFS object status = %q, truncated=%v, err=%v", status, truncated, err)
	}
	if pathExists(filterMarker) {
		t.Fatal("companion status invoked the checkout's LFS filter")
	}
	if err := os.WriteFile(filepath.Join(workspace, "ordinary.pointer"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	status, truncated, err = sessionCompanionStatus(binding)
	if err != nil || truncated || !bytes.Contains(status, []byte("ordinary.pointer")) {
		t.Fatalf("non-LFS pointer payload status = %q, truncated=%v, err=%v", status, truncated, err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "ordinary.pointer"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(workspace, "asset.bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	status, truncated, err = sessionCompanionStatus(binding)
	if err != nil || truncated || !bytes.Contains(status, []byte("asset.bin")) {
		t.Fatalf("mode-changed LFS object status = %q, truncated=%v, err=%v", status, truncated, err)
	}
	if err := os.Chmod(filepath.Join(workspace, "asset.bin"), 0o644); err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), payload...)
	tampered[0] ^= 1
	if err := os.WriteFile(filepath.Join(workspace, "asset.bin"), tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	status, truncated, err = sessionCompanionStatus(binding)
	if err != nil || truncated || !bytes.Contains(status, []byte("asset.bin")) ||
		!bytes.Contains(status, []byte("malformed.bin")) {
		t.Fatalf("mismatched smudged LFS object status = %q, truncated=%v, err=%v", status, truncated, err)
	}
	if pathExists(filterMarker) {
		t.Fatal("mismatch verification invoked the checkout's LFS filter")
	}
	forgedDigest := sha256.Sum256(tampered)
	forgedPointer := fmt.Sprintf(
		"version https://git-lfs.github.com/spec/v1\noid sha256:%x\nsize %d\n",
		forgedDigest, len(tampered),
	)
	forgedPath := filepath.Join(companion, "forged.pointer")
	if err := os.WriteFile(forgedPath, []byte(forgedPointer), 0o600); err != nil {
		t.Fatal(err)
	}
	originalBlob := gitOut(companion, "rev-parse", baseCommit+":asset.bin")
	forgedBlob := gitOut(workspace, "hash-object", "-w", "--", forgedPath)
	runGitTest(t, workspace, "replace", originalBlob, forgedBlob)
	status, truncated, err = sessionCompanionStatus(binding)
	if err != nil || truncated || !bytes.Contains(status, []byte("asset.bin")) {
		t.Fatalf("replacement-forged LFS object status = %q, truncated=%v, err=%v", status, truncated, err)
	}
	runGitTest(t, workspace, "replace", "-d", originalBlob)
	if err := os.WriteFile(filepath.Join(workspace, "asset.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(workspace, "malformed.bin"), []byte(malformed), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	plan, err := planSessionCompanionDiscard(binding)
	if err != nil {
		t.Fatalf("plan verified LFS companion discard: %v", err)
	}
	if err := discardSessionCompanion(plan); err != nil {
		t.Fatalf("discard verified LFS companion: %v", err)
	}
	if pathExists(workspace) {
		t.Fatal("verified LFS companion survived discard")
	}
	if pathExists(filterMarker) {
		t.Fatal("companion discard invoked the checkout's LFS filter")
	}

	stateRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	selfContainedWorkspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_11111111111111111111111111111111", "self-contained-lfs",
	)
	if err != nil {
		t.Fatal(err)
	}
	selfContained := session.CompanionRepository{
		Name: "self-contained-lfs", Repository: companion,
		Workspace: selfContainedWorkspace, BaseCommit: baseCommit,
	}
	if _, err := ensureSessionCompanion(stateRoot, "remote_11111111111111111111111111111111", selfContained); err == nil {
		t.Fatal("created a new companion from missing or malformed LFS content")
	}
	if pathExists(selfContainedWorkspace) {
		t.Fatal("published an incomplete LFS companion")
	}
}

func TestLFSPointerRequiresCanonicalDecimalSize(t *testing.T) {
	for _, size := range []string{"+8", "-0", "08"} {
		pointer := []byte(
			"version https://git-lfs.github.com/spec/v1\n" +
				"oid sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n" +
				"size " + size + "\n",
		)
		if _, _, ok := forkspace.ParseLFSPointer(pointer); ok {
			t.Fatalf("noncanonical LFS size %q was accepted", size)
		}
	}
	for _, size := range []string{"0", "8", "80"} {
		pointer := []byte(
			"version https://git-lfs.github.com/spec/v1\n" +
				"oid sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n" +
				"size " + size + "\n",
		)
		if _, _, ok := forkspace.ParseLFSPointer(pointer); !ok {
			t.Fatalf("canonical LFS size %q was rejected", size)
		}
	}
}

func TestSessionCompanionStatusIgnoresMutableInfoAttributes(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	companion, companionGit := gitrepo.New(t)
	if err := os.WriteFile(
		filepath.Join(companion, ".gitattributes"), []byte("asset.bin filter=race\n"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(companion, "asset.bin"), []byte("asset\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	companionGit("add", ".gitattributes", "asset.bin")
	companionGit("commit", "--quiet", "-m", "filtered asset")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "race",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(workspace), 0o700); err != nil {
		t.Fatal(err)
	}
	selfContainedCompanionForTest(t, companion, workspace, baseCommit)
	binding := session.CompanionRepository{
		Name: "race", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	filterScript := filepath.Join(t.TempDir(), "info-clean")
	filterMarker := filterScript + ".invoked"
	if err := os.WriteFile(
		filterScript,
		[]byte("#!/bin/sh\n: > \"${0}.invoked\"\ncat\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workspace, "config", "filter.info.clean", strconv.Quote(filterScript))
	runGitTest(t, workspace, "config", "filter.info.required", "true")
	if err := os.MkdirAll(filepath.Join(workspace, ".git", "info"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(workspace, ".git", "info", "attributes"),
		[]byte("asset.bin filter=info\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	poisonStat := func() {
		t.Helper()
		if err := os.Chtimes(
			filepath.Join(workspace, "asset.bin"), time.Now().Add(-time.Hour), time.Now().Add(time.Hour),
		); err != nil {
			t.Fatal(err)
		}
	}
	poisonStat()
	positiveControl := exec.Command(
		"git", gitArgs(
			workspace,
			[]string{"status", "--porcelain=v2", "--untracked-files=all", "--no-renames", "-z"},
		)...,
	)
	positiveControl.Env = sessionCompanionGitEnv()
	if out, err := positiveControl.CombinedOutput(); err != nil {
		t.Fatalf("exercise info-attribute filter: %v: %s", err, out)
	}
	if !pathExists(filterMarker) {
		t.Fatal("info-attribute filter fixture did not execute its positive control")
	}
	if err := os.Remove(filterMarker); err != nil {
		t.Fatal(err)
	}
	poisonStat()
	status, truncated, err := sessionCompanionStatus(binding)
	if err != nil || truncated || len(status) != 0 {
		t.Fatalf("protected status = %q, truncated=%v, err=%v", status, truncated, err)
	}
	if pathExists(filterMarker) {
		t.Fatal("mutable info-attribute filter executed during isolated status")
	}
}

func TestSessionCompanionDiscardRejectsModifiedGitlinkWorktree(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	submodule, submoduleGit := gitrepo.New(t)
	submoduleGit("commit", "--quiet", "--allow-empty", "-m", "submodule base")
	submoduleCommit := gitOut(submodule, "rev-parse", "HEAD")

	companion, companionGit := gitrepo.New(t)
	companionGit(
		"update-index", "--add", "--cacheinfo", "160000,"+submoduleCommit+",dependency",
	)
	companionGit("commit", "--quiet", "-m", "add gitlink")
	companionGit("clone", "--quiet", "--no-local", submodule, "dependency")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "gitlink",
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "gitlink", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	if _, err := ensureSessionCompanion(
		stateRoot, "remote_00000000000000000000000000000000", binding,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(workspace, "dependency", "modified"), []byte("modified\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := planSessionCompanionDiscard(binding); err == nil {
		t.Fatal("discard planned for a companion with modified nested work")
	}
	if err := os.Remove(filepath.Join(workspace, "dependency", "modified")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(workspace, "dependency")); err != nil {
		t.Fatal(err)
	}
	if _, err := planSessionCompanionDiscard(binding); err == nil {
		t.Fatal("discard planned for a companion with a deleted gitlink worktree")
	}
}

func TestEnsureSessionCompanionPublishesAroundInterruptedStage(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	companion, companionGit := gitrepo.New(t)
	companionGit("commit", "-q", "--allow-empty", "-m", "companion base")
	baseCommit := gitOut(companion, "rev-parse", "HEAD")
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "topology",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(workspace), 0o700); err != nil {
		t.Fatal(err)
	}
	interrupted := filepath.Join(filepath.Dir(workspace), ".topology-interrupted")
	if err := os.Mkdir(interrupted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(interrupted, "partial"), []byte("operator-owned\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "topology", Repository: companion,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	if _, err := ensureSessionCompanion(
		stateRoot, "remote_00000000000000000000000000000000", binding,
	); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(interrupted, "partial")); got != "operator-owned\n" {
		t.Fatalf("interrupted staging directory changed: %q", got)
	}
	plan, err := planSessionCompanionDiscard(binding)
	if err != nil {
		t.Fatal(err)
	}
	if err := discardSessionCompanion(plan); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureSessionCompanionDoesNotHydrateUnavailablePartialHistory(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	origin, originGit := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(origin, "asset.txt"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	originGit("add", "asset.txt")
	originGit("commit", "--quiet", "-m", "old asset")
	if err := os.WriteFile(filepath.Join(origin, "asset.txt"), []byte("current\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	originGit("commit", "--quiet", "-am", "current asset")
	originGit("config", "uploadpack.allowFilter", "true")
	partial := filepath.Join(t.TempDir(), "partial")
	runGitTest(
		t, "", "clone", "--quiet", "--filter=blob:none", "--no-checkout",
		"file://"+origin, partial,
	)
	runGitTest(t, partial, "checkout", "--quiet", "HEAD")
	if gitOut(partial, "config", "--bool", "--get", "remote.origin.promisor") != "true" {
		t.Fatal("partial-clone fixture is not marked as a promisor repository")
	}
	baseCommit := gitOut(partial, "rev-parse", "HEAD")
	ancestorBlob := gitOut(origin, "rev-parse", "HEAD^:asset.txt")
	missingCmd := exec.Command("git", "-C", partial, "cat-file", "-e", ancestorBlob)
	missingCmd.Env = sessionCompanionGitEnv()
	if err := missingCmd.Run(); err == nil {
		t.Fatal("partial-clone fixture already contains its historical blob")
	}
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "partial",
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "partial", Repository: partial,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	originUnavailable := origin + "-unavailable"
	if err := os.Rename(origin, originUnavailable); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Rename(originUnavailable, origin) }()
	if _, err := ensureSessionCompanion(stateRoot, "remote_00000000000000000000000000000000", binding); err == nil {
		t.Fatal("admitted a source with missing historical objects")
	}
	if pathExists(workspace) {
		t.Fatal("incomplete companion was published")
	}
	missingCmd = exec.Command("git", "-C", partial, "cat-file", "-e", ancestorBlob)
	missingCmd.Env = sessionCompanionGitEnv()
	if err := missingCmd.Run(); err == nil {
		t.Fatal("companion creation silently hydrated historical objects")
	}
}

func TestEnsureSessionCompanionDoesNotLazyFetchPinnedTree(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	origin, originGit := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(origin, "asset.txt"), []byte("current\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	originGit("add", "asset.txt")
	originGit("commit", "--quiet", "-m", "asset")
	originGit("config", "uploadpack.allowFilter", "true")
	partial := filepath.Join(t.TempDir(), "partial")
	runGitTest(
		t, "", "clone", "--quiet", "--filter=blob:none", "--no-checkout",
		"file://"+origin, partial,
	)
	baseCommit := gitOut(partial, "rev-parse", "HEAD")
	assetBlob := gitOut(origin, "rev-parse", "HEAD:asset.txt")
	missingCmd := exec.Command("git", "-C", partial, "cat-file", "-e", assetBlob)
	missingCmd.Env = sessionCompanionGitEnv()
	if err := missingCmd.Run(); err == nil {
		t.Fatal("partial-clone fixture already contains its pinned blob")
	}
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "partial",
	)
	if err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "partial", Repository: partial,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	_, err = ensureSessionCompanion(
		stateRoot, "remote_00000000000000000000000000000000", binding,
	)
	if err == nil || !strings.Contains(err.Error(), "copy companion history") {
		t.Fatalf("create with unavailable pinned tree error = %v", err)
	}
	missingCmd = exec.Command("git", "-C", partial, "cat-file", "-e", assetBlob)
	missingCmd.Env = sessionCompanionGitEnv()
	if err := missingCmd.Run(); err == nil {
		t.Fatal("companion creation lazy-fetched its pinned blob")
	}
	if pathExists(workspace) {
		t.Fatal("failed partial companion workspace survived")
	}
}

func TestCreateSessionCompanionKeepsFullHistoryAndRefusesOtherMarkers(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	source, sourceGit := gitrepo.New(t)
	if err := os.WriteFile(filepath.Join(source, "asset.txt"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sourceGit("add", "asset.txt")
	sourceGit("commit", "--quiet", "-m", "old asset")
	ancestorCommit := gitOut(source, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(source, "asset.txt"), []byte("current\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sourceGit("commit", "--quiet", "-am", "current asset")
	baseCommit := gitOut(source, "rev-parse", "HEAD")
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "large",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(workspace), 0o700); err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "large", Repository: source,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	if err := createSessionCompanionContext(context.Background(), binding); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(workspace, "asset.txt")); got != "current\n" {
		t.Fatalf("companion content = %q", got)
	}
	if got := gitOut(workspace, "rev-parse", "--is-shallow-repository"); got != "false" {
		t.Fatalf("new companion unexpectedly has shallow history: %q", got)
	}
	ancestorCmd := exec.Command("git", "-C", workspace, "cat-file", "-e", ancestorCommit)
	if err := ancestorCmd.Run(); err != nil {
		t.Fatalf("companion lost ancestor %s: %v", ancestorCommit, err)
	}
	// Creation always records full history; any other marker, or none, is refused.
	historyPath := filepath.Join(workspace, ".git", sessionCompanionHistoryFile)
	for marker, want := range map[string]string{"shallow\n": "history marker is invalid", "bounded\n": "history marker is invalid", "": "history marker is unavailable"} {
		if marker == "" {
			if err := os.Remove(historyPath); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(historyPath, []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := planSessionCompanionDiscard(binding); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("plan with history marker %q = %v, want %q", marker, err, want)
		}
	}
	if err := os.WriteFile(historyPath, []byte(sessionCompanionHistoryFull), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".git", "shallow"), []byte(baseCommit+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := planSessionCompanionDiscard(binding); err == nil ||
		!strings.Contains(err.Error(), "full history is marked shallow") {
		t.Fatalf("plan with a shallow full companion = %v", err)
	}
	if err := os.Remove(filepath.Join(workspace, ".git", "shallow")); err != nil {
		t.Fatal(err)
	}
	plan, err := planSessionCompanionDiscard(binding)
	if err != nil {
		t.Fatal(err)
	}
	if err := discardSessionCompanion(plan); err != nil {
		t.Fatal(err)
	}
}

func TestCreateSessionCompanionCopiesSelfContainedExternalDelta(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	source, sourceGit := gitrepo.New(t)
	payload := make([]byte, 16<<20)
	var counter [8]byte
	for offset := 0; offset < len(payload); offset += sha256.Size {
		binary.LittleEndian.PutUint64(counter[:], uint64(offset/sha256.Size))
		digest := sha256.Sum256(counter[:])
		copy(payload[offset:], digest[:])
	}
	asset := filepath.Join(source, "asset.bin")
	if err := os.WriteFile(asset, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sourceGit("add", "asset.bin")
	sourceGit("commit", "--quiet", "-m", "base root")
	commitA := gitOut(source, "rev-parse", "HEAD")
	sourceGit("checkout", "--quiet", "--orphan", "delta-root")
	sourceGit("rm", "--quiet", "-rf", ".")
	payload[len(payload)/2] ^= 0xff
	if err := os.WriteFile(asset, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sourceGit("add", "asset.bin")
	sourceGit("commit", "--quiet", "-m", "delta root")
	commitB := gitOut(source, "rev-parse", "HEAD")
	sourceGit("repack", "--quiet", "-a", "-d", "-f", "--window=50", "--depth=50")
	usage := func(commit string) uint64 {
		t.Helper()
		value, err := strconv.ParseUint(
			gitOut(source, "rev-list", "--disk-usage", "--objects", commit), 10, 64,
		)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	baseCommit, diskUsage := commitA, usage(commitA)
	if other := usage(commitB); other < diskUsage {
		baseCommit, diskUsage = commitB, other
	}
	const limit = uint64(1 << 20)
	if diskUsage >= limit {
		t.Fatalf("external-delta fixture disk usage = %d, want below %d", diskUsage, limit)
	}
	packPrefix := filepath.Join(t.TempDir(), "pack")
	packCmd := exec.Command(
		"git", gitArgs(source, []string{"pack-objects", "--quiet", "--revs", packPrefix})...,
	)
	packCmd.Stdin = strings.NewReader(baseCommit + "\n")
	if out, err := packCmd.CombinedOutput(); err != nil {
		t.Fatalf("pack external-delta commit: %v\n%s", err, out)
	}
	packFiles, err := filepath.Glob(packPrefix + "-*.pack")
	if err != nil || len(packFiles) != 1 {
		t.Fatalf("self-contained pack files = %v, %v", packFiles, err)
	}
	packInfo, err := os.Stat(packFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	if packInfo.Size() <= int64(limit) {
		t.Fatalf("self-contained pack size = %d, want above %d", packInfo.Size(), limit)
	}
	stateRoot := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	workspace, err := sessionCompanionWorkspace(
		stateRoot, "remote_00000000000000000000000000000000", "delta",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(workspace), 0o700); err != nil {
		t.Fatal(err)
	}
	binding := session.CompanionRepository{
		Name: "delta", Repository: source,
		Workspace: workspace, BaseCommit: baseCommit,
	}
	if err := createSessionCompanionContext(context.Background(), binding); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(workspace, ".git", sessionCompanionHistoryFile)); got != sessionCompanionHistoryFull {
		t.Fatalf("external-delta companion history mode = %q", got)
	}
	plan, err := planSessionCompanionDiscard(binding)
	if err != nil {
		t.Fatal(err)
	}
	if err := discardSessionCompanion(plan); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureSessionCompanionPinsObjectFormatAndIgnoresTemplate(t *testing.T) {
	for _, test := range []struct {
		name, sourceFormat, ambientFormat string
	}{
		{name: "sha1", sourceFormat: "sha1", ambientFormat: "sha256"},
		{name: "sha256", sourceFormat: "sha256", ambientFormat: "sha1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
			t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
			t.Setenv("GIT_DEFAULT_HASH", test.ambientFormat)
			poisonedTemplate := t.TempDir()
			if err := os.WriteFile(
				filepath.Join(poisonedTemplate, "credential-sentinel"),
				[]byte("must not be mounted\n"), 0o600,
			); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GIT_TEMPLATE_DIR", poisonedTemplate)
			source := filepath.Join(t.TempDir(), "source")
			runGitTest(
				t, "", "init", "--quiet", "--object-format="+test.sourceFormat,
				"--template="+t.TempDir(), source,
			)
			runGitTest(t, source, "config", "user.email", "t@t")
			runGitTest(t, source, "config", "user.name", "T")
			runGitTest(t, source, "commit", "--quiet", "--allow-empty", "-m", "base")
			baseCommit := gitOut(source, "rev-parse", "HEAD")
			stateRoot := filepath.Join(t.TempDir(), "state")
			if err := os.MkdirAll(stateRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			workspace, err := sessionCompanionWorkspace(
				stateRoot, "remote_00000000000000000000000000000000", "format",
			)
			if err != nil {
				t.Fatal(err)
			}
			binding := session.CompanionRepository{
				Name: "format", Repository: source,
				Workspace: workspace, BaseCommit: baseCommit,
			}
			if _, err := ensureSessionCompanion(
				stateRoot, "remote_00000000000000000000000000000000", binding,
			); err != nil {
				t.Fatal(err)
			}
			if got := gitOut(workspace, "rev-parse", "--show-object-format"); got != test.sourceFormat {
				t.Fatalf("companion object format = %q, want %q", got, test.sourceFormat)
			}
			if pathExists(filepath.Join(workspace, ".git", "credential-sentinel")) {
				t.Fatal("ambient Git template content entered companion metadata")
			}
			plan, err := planSessionCompanionDiscard(binding)
			if err != nil {
				t.Fatal(err)
			}
			if err := discardSessionCompanion(plan); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSessionServiceCreateRollsBackPartialMultiRepositoryWorkspace(t *testing.T) {
	primary, primaryGit := gitrepo.New(t)
	primaryGit("commit", "-q", "--allow-empty", "-m", "primary base")
	first, firstGit := gitrepo.New(t)
	firstGit("commit", "-q", "--allow-empty", "-m", "first base")
	blocked, blockedGit := gitrepo.New(t)
	blockedGit("commit", "-q", "--allow-empty", "-m", "blocked base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), primary, nil)
	service.companion(t, "first", first)
	service.companion(t, "blocked", blocked)
	defer service.Stop()
	ctx := context.Background()
	request := service.request(t, "partial-multi-repository-create")
	op, replay, err := service.Store().ReserveOperation(
		ctx, "CreateRemoteSession", "create-partial-cleanup", request,
	)
	if err != nil || replay {
		t.Fatalf("reserve create = %+v, replay=%t, err=%v", op, replay, err)
	}
	sessionID := deterministicSessionID(op.ID)
	blockedPath, err := sessionCompanionWorkspace(
		service.Store().Root(), sessionID, "blocked",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(blockedPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blockedPath, []byte("operator-owned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = service.CreateRemoteSession(ctx, "create-partial-cleanup", request)
	if err == nil || !strings.Contains(err.Error(), `ensure companion "blocked"`) {
		t.Fatalf("create error = %v", err)
	}
	primaryPath := forkspace.Workspace(primary, deterministicForkName(op.ID))
	firstPath, err := sessionCompanionWorkspace(
		service.Store().Root(), sessionID, "first",
	)
	if err != nil {
		t.Fatal(err)
	}
	if pathExists(primaryPath) || pathExists(firstPath) {
		t.Fatalf(
			"partial workspaces survived: primary=%t companion=%t",
			pathExists(primaryPath), pathExists(firstPath),
		)
	}
	if got := readFile(t, blockedPath); got != "operator-owned\n" {
		t.Fatalf("ambiguous blocked path was changed: %q", got)
	}
}

func TestSessionServiceFIFOOneWorkerAndCancel(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	var mu sync.Mutex
	var prompts []string
	var running, maxRunning atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var fakeStore *session.Store
	runner := RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
		n := running.Add(1)
		for {
			old := maxRunning.Load()
			if n <= old || maxRunning.CompareAndSwap(old, n) {
				break
			}
		}
		mu.Lock()
		prompts = append(prompts, turn.Prompt)
		mu.Unlock()
		if turn.Prompt == "cancel" {
			started <- struct{}{}
			<-ctx.Done()
		} else if turn.Prompt == "first" {
			started <- struct{}{}
			<-release
		}
		defer running.Add(-1)
		if err := ctx.Err(); err != nil {
			return turn, err
		}
		if _, err := fakeStore.MarkTurnSendIntent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		if _, err := fakeStore.MarkTurnSent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		return fakeStore.CompleteTurn(context.Background(), session.CompleteTurnRequest{SessionID: bound.ID, TurnID: turn.ID, Message: turn.Prompt})
	})
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(store *session.Store) Runner {
		fakeStore = store
		return runner
	})
	defer service.Stop()
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create", service.request(t, "fifo"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.SubmitTurn(context.Background(), "turn-1", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "first"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.SubmitTurn(context.Background(), "turn-2", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "second"})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if got := service.Store(); got == nil {
		t.Fatal("service lost its store")
	}
	close(release)
	waitForSessionTest(t, func() bool {
		got, err := service.GetTurn(context.Background(), sess.ID, second.ID)
		return err == nil && got.State == session.TurnCompleted
	})
	if maxRunning.Load() != 1 {
		t.Fatalf("maximum concurrent workers = %d", maxRunning.Load())
	}
	mu.Lock()
	if len(prompts) != 2 || prompts[0] != "first" || prompts[1] != "second" {
		t.Fatalf("FIFO prompts = %v", prompts)
	}
	mu.Unlock()

	third, err := service.SubmitTurn(context.Background(), "turn-3", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	cancelled, err := service.CancelTurn(context.Background(), "cancel-3", session.CancelTurnRequest{SessionID: sess.ID, TurnID: third.ID, ExpectedRevision: sess.Revision})
	if err != nil || cancelled.State != session.TurnCancelled {
		t.Fatalf("active cancellation = %+v, err=%v", cancelled, err)
	}
	replayedCancel, err := service.CancelTurn(context.Background(), "cancel-3", session.CancelTurnRequest{SessionID: sess.ID, TurnID: third.ID, ExpectedRevision: sess.Revision})
	if err != nil || replayedCancel.ID != cancelled.ID || replayedCancel.State != session.TurnCancelled {
		t.Fatalf("active cancellation replay = %+v, err=%v", replayedCancel, err)
	}
}

func TestSessionServiceQueuedCancelReplaysAfterRevisionChange(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create", service.request(t, "queued-cancel"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.SubmitTurn(context.Background(), "turn", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	req := session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision}
	cancelled, err := service.CancelTurn(context.Background(), "cancel-queued", req)
	if err != nil || cancelled.State != session.TurnCancelled {
		t.Fatalf("queued cancellation = %+v, err=%v", cancelled, err)
	}
	replayed, err := service.CancelTurn(context.Background(), "cancel-queued", req)
	if err != nil || replayed.ID != cancelled.ID || replayed.State != session.TurnCancelled {
		t.Fatalf("queued cancellation replay = %+v, err=%v", replayed, err)
	}
}

func TestSessionServiceCancellationWaitsForTurnWorkerRegistration(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	leased := make(chan struct{})
	release := make(chan struct{})
	var fakeStore *session.Store
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(st *session.Store) Runner {
		fakeStore = st
		return RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
			<-ctx.Done()
			return fakeStore.CancelTurn(context.Background(), "cancel-missing-worker", session.CancelTurnRequest{
				SessionID: bound.ID, TurnID: turn.ID, ExpectedRevision: bound.Revision,
			})
		})
	})
	defer service.Stop()
	service.testAfterTurnLease = func(session.Turn) { close(leased); <-release }
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(
		context.Background(), "create-missing-cancel-worker",
		service.request(t, "missing-cancel-worker"),
	)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.SubmitTurn(
		context.Background(), "turn-missing-cancel-worker",
		session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "queued"},
	)
	if err != nil {
		t.Fatal(err)
	}
	<-leased
	result := make(chan error, 1)
	go func() {
		_, cancelErr := service.CancelTurn(
			context.Background(), "cancel-missing-worker",
			session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision},
		)
		result <- cancelErr
	}()
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	stored, err := service.GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil || stored.State != session.TurnCancelled {
		t.Fatalf("turn after registration handoff = %+v, %v", stored, err)
	}
	op, err := service.Store().GetOperation(context.Background(), "cancel-missing-worker")
	if err != nil || op.State != session.OperationSucceeded {
		t.Fatalf("cancel operation = %+v err=%v", op, err)
	}
}

func TestSessionServiceCancelNaturalCompletionReplaysObservedTerminalTurn(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	started := make(chan struct{})
	release := make(chan struct{})
	var fakeStore *session.Store
	runner := RunnerFunc(func(_ context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
		if _, err := fakeStore.MarkTurnSendIntent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		if _, err := fakeStore.MarkTurnSent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		close(started)
		<-release
		return fakeStore.CompleteTurn(context.Background(), session.CompleteTurnRequest{SessionID: bound.ID, TurnID: turn.ID, Message: "natural"})
	})
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(store *session.Store) Runner {
		fakeStore = store
		return runner
	})
	defer service.Stop()
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create", service.request(t, "natural-race"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.SubmitTurn(context.Background(), "turn", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "natural"})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	req := session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision}
	result := make(chan struct {
		turn session.Turn
		err  error
	}, 1)
	go func() {
		cancelled, err := service.CancelTurn(context.Background(), "cancel-natural", req)
		result <- struct {
			turn session.Turn
			err  error
		}{cancelled, err}
	}()
	waitForSessionTest(t, func() bool {
		service.mu.Lock()
		defer service.mu.Unlock()
		active := service.active[turn.ID]
		return active != nil && active.requested
	})
	close(release)
	response := <-result
	if response.err != nil || response.turn.State != session.TurnCompleted || response.turn.AssistantMessage != "natural" {
		t.Fatalf("natural completion won cancellation = %+v, err=%v", response.turn, response.err)
	}
	replayed, err := service.CancelTurn(context.Background(), "cancel-natural", req)
	if err != nil || replayed.ID != response.turn.ID || replayed.State != session.TurnCompleted || replayed.AssistantMessage != "natural" {
		t.Fatalf("natural completion cancellation replay = %+v, err=%v", replayed, err)
	}
}

func TestSessionServiceStopWaitsForWorkerBeforeClosingStore(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	started := make(chan struct{})
	release := make(chan struct{})
	runner := RunnerFunc(func(ctx context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
		close(started)
		<-ctx.Done()
		<-release
		return turn, ctx.Err()
	})
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    runner, StopTimeout: time.Millisecond,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create", service.request(t, "stop"))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SubmitTurn(context.Background(), "turn", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "stop"}); err != nil {
		t.Fatal(err)
	}
	<-started
	stopped := make(chan error, 1)
	go func() { stopped <- service.Stop() }()
	select {
	case err := <-stopped:
		t.Fatalf("Stop returned while worker was still blocked: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if len(service.workers) != 0 || len(service.active) != 0 {
		t.Fatalf("stopped service retained workers=%d active=%d", len(service.workers), len(service.active))
	}
}

func TestSessionServiceStopCancelsInFlightCreateGitAndRestartRecovers(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	stateRoot := filepath.Join(t.TempDir(), "state")
	service := newTestSessionService(t, stateRoot, repo, nil)
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	realPath := os.Getenv("PATH")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	started := filepath.Join(bin, "started")
	// Admission verifies the already-staged source synchronously. Stall the actual
	// asynchronous workspace clone, not those read-only identity checks.
	// Trusted local transfers intentionally scrub the process environment.
	script := fmt.Appendf(nil, "#!/bin/sh\nfor arg do\n  if [ \"$arg\" = clone ]; then\n    : > %q\n    exec /bin/sleep 30\n  fi\ndone\nexec %q \"$@\"\n", started, realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), script, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Setenv("PATH", bin); err != nil {
		t.Fatal(err)
	}
	defer os.Setenv("PATH", realPath)

	op, err := service.CreateRemoteSessionAsync(context.Background(), "create-stop-git", service.request(t, "cancel-in-flight-git"))
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionTest(t, func() bool { _, err := os.Stat(started); return err == nil })
	stoppedAt := time.Now()
	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(stoppedAt); elapsed > 2*time.Second {
		t.Fatalf("Stop took %s with cancellable Git", elapsed)
	}
	if err := os.Setenv("PATH", realPath); err != nil {
		t.Fatal(err)
	}

	after := newTestSessionService(t, stateRoot, repo, nil)
	defer after.Stop()
	if err := after.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	var current session.Operation
	waitForSessionTest(t, func() bool {
		current, _ = after.Store().GetOperationByID(context.Background(), op.ID)
		return sessionOperationReached(t, current, session.OperationSucceeded)
	})
}

type startupCleaningRunner struct {
	// Start drains historical runtimes on its own goroutine, so cleanups can
	// arrive while the test reads them; mu guards cleaned.
	mu      sync.Mutex
	cleaned []string
	// release, when set, holds every cleanup until the test closes it.
	release   chan struct{}
	reaped    []string
	err       error
	reapErr   error
	reapError map[string]error
}

type awaitingValidationSnapshot struct {
	sessionJSON []byte
	turnJSON    []byte
	artifact    session.OutputArtifact
}

func stageAwaitingValidationTurn(t *testing.T, service *sessionFixture, key string) (session.Session, session.Turn, awaitingValidationSnapshot) {
	t.Helper()
	ctx := context.Background()
	job := service.Job
	job.Limits.MaxTurns, job.Limits.MaxQueuedTurns, job.Limits.MaxQueuedBytes = 3, 3, 4096
	sess, err := service.CreateRemoteSession(ctx, key+"-session", jobRequest(t, job, key))
	if err != nil {
		t.Fatal(err)
	}
	return stageCandidateOnSession(t, service, key, sess)
}

func stageCandidateOnSession(t *testing.T, service *sessionFixture, key string, sess session.Session) (session.Session, session.Turn, awaitingValidationSnapshot) {
	t.Helper()
	ctx := t.Context()
	var err error
	if sess, err = service.Store().BindNativeSession(ctx, sess.ID, "native-"+key); err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{"type":"object","properties":{"reply":{"type":"string"}},"required":["reply"],"additionalProperties":false}`)
	schemaDigest := sha256.Sum256(schema)
	admitted, err := service.Store().SubmitTurn(ctx, key+"-turn", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "preserve the candidate",
		OutputContract: &session.OutputContract{
			JSONSchema: schema, SHA256: fmt.Sprintf("%x", schemaDigest), RequireSemanticValidation: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	leased, ok, err := service.Store().LeaseNextTurn(ctx, sess.ID)
	if err != nil || !ok || leased.ID != admitted.ID {
		t.Fatalf("lease awaiting-validation turn = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if _, err := service.Store().MarkTurnSendIntent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Store().MarkTurnSent(ctx, sess.ID, leased.ID); err != nil {
		t.Fatal(err)
	}
	artifactData := []byte("\x89PNG\r\n\x1a\ncandidate artifact bytes")
	artifactDigest := sha256.Sum256(artifactData)
	artifact := session.OutputArtifact{
		ID: "artifact_" + key, Name: "candidate.png", MediaType: "image/png",
		SHA256: fmt.Sprintf("%x", artifactDigest), Bytes: int64(len(artifactData)), Data: artifactData,
	}
	message := `{"reply":"preserved"}`
	messageDigest := sha256.Sum256([]byte(message))
	staged, err := service.Store().StageTurnCandidate(ctx, session.StageTurnCandidateRequest{
		SessionID: sess.ID, TurnID: leased.ID, Message: message,
		SHA256: fmt.Sprintf("%x", messageDigest), Attempt: 2,
		Artifacts: []session.OutputArtifact{artifact},
		Usage: session.Usage{
			InputTokens: 11, CachedInputTokens: 3, OutputTokens: 7, ReasoningTokens: 5,
		},
		CumulativeCostUSD: 0.125, CostRecorded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess, err = service.Store().GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	return sess, staged, snapshotAwaitingValidation(t, service, sess, staged)
}

func snapshotAwaitingValidation(t *testing.T, service interface{ Store() *session.Store }, sess session.Session, turn session.Turn) awaitingValidationSnapshot {
	t.Helper()
	sessionJSON, err := json.Marshal(sess)
	if err != nil {
		t.Fatal(err)
	}
	turnJSON, err := json.Marshal(turn)
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := service.Store().GetOutputArtifact(context.Background(), sess.ID, turn.ID, turn.OutputArtifacts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return awaitingValidationSnapshot{sessionJSON: sessionJSON, turnJSON: turnJSON, artifact: artifact}
}

func assertAwaitingValidationUnchanged(t *testing.T, service interface{ Store() *session.Store }, sess session.Session, turn session.Turn, want awaitingValidationSnapshot) {
	t.Helper()
	gotSession, err := service.Store().GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotTurn, err := service.Store().GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := snapshotAwaitingValidation(t, service, gotSession, gotTurn)
	if !bytes.Equal(got.sessionJSON, want.sessionJSON) || !bytes.Equal(got.turnJSON, want.turnJSON) ||
		got.artifact.ID != want.artifact.ID || got.artifact.Name != want.artifact.Name ||
		got.artifact.MediaType != want.artifact.MediaType || got.artifact.SHA256 != want.artifact.SHA256 ||
		got.artifact.Bytes != want.artifact.Bytes || !bytes.Equal(got.artifact.Data, want.artifact.Data) {
		t.Fatalf("awaiting-validation state changed during runtime cleanup:\nwant session=%s turn=%s artifact=%+v\n got session=%s turn=%s artifact=%+v",
			want.sessionJSON, want.turnJSON, want.artifact, got.sessionJSON, got.turnJSON, got.artifact)
	}
}

type recoveredTurnCleanupRunner struct {
	cleaned          sync.Map
	ran              chan struct{}
	runBeforeCleanup atomic.Bool
}

func (r *recoveredTurnCleanupRunner) CleanupSession(_ context.Context, sess session.Session) error {
	r.cleaned.Store(sess.ID, true)
	return nil
}

func (r *recoveredTurnCleanupRunner) Run(_ context.Context, sess session.Session, turn session.Turn) (session.Turn, error) {
	if _, cleaned := r.cleaned.Load(sess.ID); !cleaned {
		r.runBeforeCleanup.Store(true)
	}
	close(r.ran)
	return turn, errors.New("fixture stops after the ordering assertion")
}

func TestSessionServiceCleansOutlivedRuntimeBeforeFirstRecoveredTurn(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &recoveredTurnCleanupRunner{ran: make(chan struct{})}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	ctx := context.Background()
	job := service.Job
	job.Limits.MaxTurns, job.Limits.MaxQueuedTurns, job.Limits.MaxQueuedBytes = 2, 2, 1024
	sess, err := service.CreateRemoteSession(ctx, "outlived-runtime", jobRequest(t, job, "outlived-runtime"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SubmitTurn(ctx, "recovered-turn", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "resume",
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runner.ran:
	case <-time.After(2 * time.Second):
		t.Fatal("recovered turn did not start")
	}
	if runner.runBeforeCleanup.Load() {
		t.Fatal("recovered turn started before its outlived runtime was cleaned")
	}
}

func (*startupCleaningRunner) Run(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
	return turn, nil
}

func (r *startupCleaningRunner) CleanupSession(_ context.Context, sess session.Session) error {
	if r.release != nil {
		<-r.release
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleaned = append(r.cleaned, sess.ID)
	return r.err
}

func (r *startupCleaningRunner) cleanedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.cleaned)
}

func (r *startupCleaningRunner) ReapInterruptedTurn(_ context.Context, _ session.Session, turn session.Turn) error {
	r.reaped = append(r.reaped, turn.ID)
	if err := r.reapError[turn.ID]; err != nil {
		return err
	}
	return r.reapErr
}

// Cleaning every session that outlived the last daemon synchronously would make
// a restart issue more than one hundred serial Docker inventory calls before the
// control socket is useful. Interrupted turns have their exact reaper above; the
// ordinary parked backlog must remain bounded janitor work.
func TestSessionServiceDefersOutlivedParkedCleanupWithoutDelayingStartup(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	// Every cleanup blocks until released, so Start returning first proves it
	// never waits on one. Each cleanup also fails, which ends the background
	// drain after its first pass and leaves that pass's size observable.
	runner := &startupCleaningRunner{err: errors.New("runtime still in use"), release: make(chan struct{})}
	service, err := openSessionFixture(t, Config{
		StateRoot:       filepath.Join(t.TempDir(), "state"),
		Runner:          runner,
		CleanupInterval: time.Hour,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	for i := 0; i < 10; i++ {
		if _, err := service.Store().CreateSession(context.Background(), fmt.Sprintf("create-%d", i), session.CreateSessionRequest{JobDocument: storedTestJobDocument, JobDigest: storedTestJobDigest, Target: "codex@work"}); err != nil {
			t.Fatal(err)
		}
	}
	drained := make(chan struct{})
	service.testAfterStartupDrain = func() { close(drained) }
	started := make(chan error, 1)
	go func() { started <- service.Start(context.Background()) }()
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(wait.Deadline):
		close(runner.release)
		t.Fatal("startup waited on outlived parked cleanup")
	}
	close(runner.release)
	select {
	case <-drained:
	case <-time.After(wait.Deadline):
		t.Fatal("the startup drain never finished")
	}
	if got := runner.cleanedCount(); got != runtimeCleanupBatchSize {
		t.Fatalf("startup drain attempted %d outlived parked cleanups, want one bounded batch of %d", got, runtimeCleanupBatchSize)
	}
	service.cleanupIdleSessionRuntimes(context.Background())
	if got := runner.cleanedCount(); got != 2*runtimeCleanupBatchSize {
		t.Fatalf("deferred cleanup pass attempted %d more, want %d", got-runtimeCleanupBatchSize, runtimeCleanupBatchSize)
	}
}

func TestSessionServiceCleanupFailureDoesNotBrickStartup(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &startupCleaningRunner{err: errors.New("old provider is unavailable")}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	if _, err := service.Store().CreateSession(context.Background(), "create", session.CreateSessionRequest{JobDocument: storedTestJobDocument, JobDigest: storedTestJobDigest, Target: "removed-provider@old"}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(context.Background()); err != nil {
		t.Fatalf("startup failed because one outlived cleanup failed: %v", err)
	}
}

type closedCleaningRunner struct {
	startupCalls atomic.Int32
	closedCalls  atomic.Int32
}

func (*closedCleaningRunner) Run(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
	return turn, nil
}

func (r *closedCleaningRunner) CleanupSession(_ context.Context, _ session.Session) error {
	r.startupCalls.Add(1)
	return nil
}

func (r *closedCleaningRunner) CleanupClosedSession(_ context.Context, _ session.Session) error {
	r.closedCalls.Add(1)
	return nil
}

func TestSessionServiceCloseUsesKnownRuntimeCleanupWithoutStartupScan(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &closedCleaningRunner{}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create-close-cleanup", service.request(t, "close-cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	req := session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}
	closed, err := service.Close(context.Background(), "close-cleanup", req)
	if err != nil || closed.State != session.SessionClosed {
		t.Fatalf("close = %+v, err=%v", closed, err)
	}
	if _, err := service.Close(context.Background(), "close-cleanup", req); err != nil {
		t.Fatalf("close replay = %v", err)
	}
	if got := runner.closedCalls.Load(); got != 1 {
		t.Fatalf("closed cleanup calls = %d, want 1", got)
	}
	if got := runner.startupCalls.Load(); got != 0 {
		t.Fatalf("startup cleanup calls during close = %d, want 0", got)
	}
}

type failingClosedCleaningRunner struct {
	closedCleaningRunner
	err atomic.Pointer[error]
}

func (r *failingClosedCleaningRunner) CleanupClosedSession(ctx context.Context, bound session.Session) error {
	if err := r.err.Load(); err != nil {
		return *err
	}
	return r.closedCleaningRunner.CleanupClosedSession(ctx, bound)
}

// A close whose runtime the janitor still has to clean up is refused as retryable, not as an
// internal server error, and the same close succeeds once the cleanup does.
func TestSessionServiceCloseAfterFailedRuntimeCleanupIsRetryable(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &failingClosedCleaningRunner{}
	cause := error(acpFailure(sessionACPCleanupError, "ACP process cleanup remains unproven"))
	runner.err.Store(&cause)
	service, err := openSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	ctx := context.Background()
	sess, err := service.CreateRemoteSession(ctx, "create-close-unproven", service.request(t, "close-unproven"))
	if err != nil {
		t.Fatal(err)
	}
	req := session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision}
	_, err = service.Close(ctx, "close-unproven", req)
	if code, status, detail := sessionHTTPError(err); code != string(sessionACPCleanupError) ||
		status != http.StatusServiceUnavailable || detail != "session runtime cleanup is temporarily unavailable" {
		t.Fatalf("close with unproven cleanup = %q %d %q (%v); want 503 session_cleanup_error", code, status, detail, err)
	}
	runner.err.Store(nil)
	closed, err := service.Close(ctx, "close-unproven", req)
	if err != nil || closed.State != session.SessionClosed {
		t.Fatalf("close retry = %+v, %v", closed, err)
	}
}

// A close the store will refuse for a queued turn must not first tear down the runtime that turn
// is about to use. The refusal keeps the receipt a same-key retry replays.
func TestSessionServiceCloseWithAQueuedTurnKeepsTheRuntime(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &closedCleaningRunner{}
	service, err := openSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	ctx := context.Background()
	sess, err := service.CreateRemoteSession(ctx, "create-close-queued", service.request(t, "close-queued"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.Store().SubmitTurn(ctx, "turn-close-queued", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := service.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: queued.Revision}
	if _, err := service.Close(ctx, "close-queued", req); session.CodeOf(err) != session.CodeInvalidSessionState {
		t.Fatalf("close with a queued turn = %v", err)
	}
	if got := runner.closedCalls.Load(); got != 0 {
		t.Fatalf("refused close ran closed cleanup %d times", got)
	}
	if op, err := service.Store().GetOperation(ctx, "close-queued"); err != nil || op.State != session.OperationFailed ||
		op.ErrorCode != session.CodeInvalidSessionState {
		t.Fatalf("refused close receipt = %+v, %v", op, err)
	}
	cancelled, err := service.CancelTurn(ctx, "cancel-close-queued", session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: queued.Revision})
	if err != nil {
		t.Fatal(err)
	}
	parked, err := service.GetSession(ctx, cancelled.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(ctx, "close-drained", session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: parked.Revision})
	if err != nil || closed.State != session.SessionClosed || runner.closedCalls.Load() != 1 {
		t.Fatalf("close after the queue drained = %+v, %v, cleanups=%d", closed, err, runner.closedCalls.Load())
	}
}

type periodicCleanupRunner struct {
	calls      atomic.Int32
	mu         sync.Mutex
	cleaned    []string
	started    chan struct{}
	release    chan struct{}
	fail       bool
	warm       atomic.Bool
	prepareErr error
}

func (r *periodicCleanupRunner) Run(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
	close(r.started)
	<-r.release
	return turn, errors.New("test turn complete")
}

func (r *periodicCleanupRunner) CleanupSession(_ context.Context, sess session.Session) error {
	r.mu.Lock()
	r.cleaned = append(r.cleaned, sess.ID)
	r.mu.Unlock()
	r.calls.Add(1)
	if r.fail {
		return errors.New("runtime inventory unavailable")
	}
	return nil
}

func (r *periodicCleanupRunner) WarmSessionReady(session.Session) bool {
	return r.warm.Load()
}

func (r *periodicCleanupRunner) PrepareSession(_ context.Context, _ session.Session, _ time.Duration) error {
	if r.prepareErr != nil {
		return r.prepareErr
	}
	r.warm.Store(true)
	return nil
}

// A runtime someone holds is not idle. The janitor must pass over it, not park the one
// maintenance goroutine behind a review gate or a turn.
func TestRuntimeJanitorSkipsAHeldRuntime(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &periodicCleanupRunner{}
	service, err := openSessionFixture(t, Config{StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	ctx := context.Background()
	held, err := service.CreateRemoteSession(ctx, "held-runtime", service.request(t, "held-runtime"))
	if err != nil {
		t.Fatal(err)
	}
	idle, err := service.CreateRemoteSession(ctx, "idle-runtime", service.request(t, "idle-runtime"))
	if err != nil {
		t.Fatal(err)
	}
	unlock := service.lockSessionRuntime(held.ID)
	done := make(chan int, 1)
	go func() { done <- service.cleanupIdleSessionRuntimes(ctx) }()
	select {
	case proven := <-done:
		unlock()
		runner.mu.Lock()
		cleaned := slices.Clone(runner.cleaned)
		runner.mu.Unlock()
		if proven != 1 || !slices.Equal(cleaned, []string{idle.ID}) {
			t.Fatalf("janitor proved %d, cleaned %v; want only %s", proven, cleaned, idle.ID)
		}
	case <-time.After(5 * time.Second):
		unlock()
		<-done
		t.Fatal("janitor waited on a held runtime")
	}
	service.cleanupIdleSessionRuntimes(ctx)
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if !slices.Contains(runner.cleaned, held.ID) {
		t.Fatalf("released runtime was not checked on the next pass: %v", runner.cleaned)
	}
}

func TestPreparingWarmRuntimeInvalidatesEarlierCleanupProof(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &periodicCleanupRunner{started: make(chan struct{}), release: make(chan struct{})}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	service.Job.Limits.WarmIdleTimeoutMS = 60_000
	defer service.Stop()
	ctx := context.Background()
	sess, err := service.CreateRemoteSession(ctx, "prepared-warm-cleanup", service.request(t, "prepared-warm-cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	service.cleanupIdleSessionRuntimes(ctx)
	service.cleanupIdleSessionRuntimes(ctx)
	if got := runner.calls.Load(); got != 1 {
		t.Fatalf("initial clean runtime was not cached: calls=%d", got)
	}
	if _, err := service.PrepareSession(ctx, sess.ID, sess.Revision); err != nil {
		t.Fatal(err)
	}
	// Model the warm-expiry timer removing its in-memory entry after its own
	// best-effort runtime cleanup failed. The janitor must inspect the session
	// again even though its durable revision did not change.
	runner.warm.Store(false)
	service.cleanupIdleSessionRuntimes(ctx)
	service.cleanupIdleSessionRuntimes(ctx)
	if got := runner.calls.Load(); got != 2 {
		t.Fatalf("warm lifecycle remained hidden behind old cleanup proof: calls=%d, want 2", got)
	}
}

func TestPreparingWarmRuntimeCannotRaceSuccessfulCleanupStamp(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &periodicCleanupRunner{started: make(chan struct{}), release: make(chan struct{})}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	service.Job.Limits.WarmIdleTimeoutMS = 60_000
	defer service.Stop()
	ctx := context.Background()
	sess, err := service.CreateRemoteSession(ctx, "prepare-cleanup-stamp-race", service.request(t, "serialize-cleanup-proof"))
	if err != nil {
		t.Fatal(err)
	}
	stampReady := make(chan struct{})
	allowStamp := make(chan struct{})
	service.testBeforeCleanupStamp = func() {
		service.testBeforeCleanupStamp = nil
		close(stampReady)
		<-allowStamp
	}
	cleanupDone := make(chan struct{})
	go func() {
		service.cleanupIdleSessionRuntimes(ctx)
		close(cleanupDone)
	}()
	<-stampReady
	prepared := make(chan error, 1)
	go func() {
		_, err := service.PrepareSession(ctx, sess.ID, sess.Revision)
		prepared <- err
	}()
	select {
	case err := <-prepared:
		t.Fatalf("warm prepare crossed an unstamped cleanup proof: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(allowStamp)
	<-cleanupDone
	if err := <-prepared; err != nil {
		t.Fatal(err)
	}

	// The prepare invalidated the proof after cleanup stamped it under the same
	// runtime lock. Once the warm entry expires, the janitor must clean again.
	runner.warm.Store(false)
	service.cleanupIdleSessionRuntimes(ctx)
	service.cleanupIdleSessionRuntimes(ctx)
	if got := runner.calls.Load(); got != 2 {
		t.Fatalf("warm prepare invalidation was overwritten: cleanup calls=%d, want 2", got)
	}
}

func TestSessionMaintenanceRechecksWarmRuntimeAfterItsLeaseExpires(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &periodicCleanupRunner{started: make(chan struct{}), release: make(chan struct{})}
	runner.warm.Store(true)
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	ctx := context.Background()
	if _, err := service.CreateRemoteSession(ctx, "warm-parked-cleanup", service.request(t, "warm-parked-cleanup")); err != nil {
		t.Fatal(err)
	}

	service.cleanupIdleSessionRuntimes(ctx)
	runner.warm.Store(false)
	service.cleanupIdleSessionRuntimes(ctx)
	service.cleanupIdleSessionRuntimes(ctx)
	if got := runner.calls.Load(); got != 2 {
		t.Fatalf("warm runtime was cached past expiry or clean runtime was rescanned: calls=%d, want 2", got)
	}
}

// On 2026-08-18 both Responder daemons repeatedly scanned every historical
// parked session. Each scan asks Docker for its container inventory; under host
// load that amplified into binding and cleanup timeouts for a newly accepted
// alert. An unchanged runtime that was already cleaned must not be rescanned,
// and one maintenance tick must have a hard cleanup budget even when Docker is
// failing.
func TestSessionMaintenanceBoundsAndRemembersParkedRuntimeCleanup(t *testing.T) {
	const cleanupBatchSize = 2
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &periodicCleanupRunner{started: make(chan struct{}), release: make(chan struct{})}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	ctx := context.Background()
	for i := 0; i < cleanupBatchSize+2; i++ {
		if _, err := service.CreateRemoteSession(ctx, fmt.Sprintf("parked-cleanup-%02d", i), service.request(t, "bounded-parked-cleanup")); err != nil {
			t.Fatal(err)
		}
	}

	service.cleanupIdleSessionRuntimes(ctx)
	if got := runner.calls.Load(); got != cleanupBatchSize {
		t.Fatalf("first cleanup sweep calls = %d, want bounded batch %d", got, cleanupBatchSize)
	}
	service.cleanupIdleSessionRuntimes(ctx)
	if got := runner.calls.Load(); got != cleanupBatchSize+2 {
		t.Fatalf("second cleanup sweep rescanned clean sessions: calls=%d, want %d",
			got, cleanupBatchSize+2)
	}
	service.cleanupIdleSessionRuntimes(ctx)
	if got := runner.calls.Load(); got != cleanupBatchSize+2 {
		t.Fatalf("unchanged clean sessions were rescanned: calls=%d", got)
	}
}

func TestSessionMaintenanceAdvancesPastParkedCleanupFailures(t *testing.T) {
	const cleanupBatchSize = 2
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &periodicCleanupRunner{
		started: make(chan struct{}), release: make(chan struct{}), fail: true,
	}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runner:    runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	ctx := context.Background()
	want := make(map[string]bool)
	for i := 0; i < cleanupBatchSize+2; i++ {
		sess, err := service.CreateRemoteSession(ctx, fmt.Sprintf("failing-parked-cleanup-%02d", i), service.request(t, "failing-parked-cleanup"))
		if err != nil {
			t.Fatal(err)
		}
		want[sess.ID] = true
	}

	service.cleanupIdleSessionRuntimes(ctx)
	service.cleanupIdleSessionRuntimes(ctx)
	if got := runner.calls.Load(); got != cleanupBatchSize*2 {
		t.Fatalf("cleanup failure did not retain its per-sweep budget: calls=%d, want %d",
			got, cleanupBatchSize*2)
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.cleaned) != len(want) {
		t.Fatalf("cleanup identities=%v, want %v", runner.cleaned, want)
	}
	for _, id := range runner.cleaned {
		if !want[id] {
			t.Fatalf("repeated or foreign cleanup %q: %v", id, runner.cleaned)
		}
		delete(want, id)
	}
}

func TestSessionServiceRetriesParkedCleanupWithoutRacingActiveTurn(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &periodicCleanupRunner{started: make(chan struct{}), release: make(chan struct{})}
	service, err := openSessionFixture(t, Config{
		StateRoot:       filepath.Join(t.TempDir(), "state"),
		Runner:          runner,
		CleanupInterval: 10 * time.Millisecond,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create-periodic-cleanup", service.request(t, "periodic-cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionTest(t, func() bool { return runner.calls.Load() > 0 })

	turn, err := service.SubmitTurn(context.Background(), "run-during-cleanup", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "run",
	})
	if err != nil {
		t.Fatal(err)
	}
	<-runner.started
	during := runner.calls.Load()
	time.Sleep(40 * time.Millisecond)
	if got := runner.calls.Load(); got != during {
		t.Fatalf("parked cleanup raced active turn: calls changed from %d to %d", during, got)
	}
	close(runner.release)
	waitForSessionTest(t, func() bool {
		got, err := service.GetTurn(context.Background(), sess.ID, turn.ID)
		return err == nil && got.State == session.TurnFailed
	})
	waitForSessionTest(t, func() bool { return runner.calls.Load() > during })
}

// A clean stop (SIGTERM) must leave a running turn the way a crash does: the next start records it
// interrupted. It used to be failed on the spot as if someone had cancelled it.
func TestSessionServiceStopLeavesRunningTurnInterruptedNotCancelled(t *testing.T) {
	t.Run("Stop", func(t *testing.T) {
		testSessionServiceStopLeavesRunningTurnInterrupted(t, func(func()) {})
	})
	// `coop sessions connect` cancels the context it started the service with on SIGTERM and calls
	// Stop only afterwards. The real binary recorded the turn as a person's cancel on this path.
	t.Run("the caller's context ends first", func(t *testing.T) {
		testSessionServiceStopLeavesRunningTurnInterrupted(t, func(cancelParent func()) { cancelParent() })
	})
}

func testSessionServiceStopLeavesRunningTurnInterrupted(t *testing.T, beforeStop func(cancelParent func())) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	var fakeStore *session.Store
	started := make(chan struct{})
	runner := RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
		if _, err := fakeStore.MarkTurnSendIntent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		if _, err := fakeStore.MarkTurnSent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		close(started)
		<-ctx.Done()
		if !sessionServiceStopping(ctx) {
			t.Errorf("the turn's context does not say the service is stopping: %v", context.Cause(ctx))
		}
		return turn, ctx.Err()
	})
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(store *session.Store) Runner {
		fakeStore = store
		return runner
	})
	defer service.Stop()
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	if err := service.Start(parent); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create-stop", service.request(t, "stop"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.SubmitTurn(context.Background(), "turn-stop", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "long"})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	beforeStop(cancelParent)
	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
	store, err := session.Open(service.Store().Root())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	stopped, err := store.GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil || stopped.State != session.TurnRunning {
		t.Fatalf("turn after a clean stop = %+v %v, want it still running for the next start", stopped, err)
	}
	if _, err := store.ReconcileInterruptedTurns(context.Background()); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil || recovered.State != session.TurnInterrupted || recovered.ErrorCode != session.CodeTurnInterrupted {
		t.Fatalf("turn after restart = %+v %v, want interrupted", recovered, err)
	}
}

func TestSessionServiceWorkerRetiresParkedSessionAndStartsAgain(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	var fakeStore *session.Store
	var calls atomic.Int32
	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	runner := RunnerFunc(func(_ context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
		calls.Add(1)
		if _, err := fakeStore.MarkTurnSendIntent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		if _, err := fakeStore.MarkTurnSent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		if turn.Prompt == "second" {
			close(secondStarted)
			<-releaseSecond
		}
		return fakeStore.CompleteTurn(context.Background(), session.CompleteTurnRequest{SessionID: bound.ID, TurnID: turn.ID, Message: turn.Prompt})
	})
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(store *session.Store) Runner {
		fakeStore = store
		return runner
	})
	defer service.Stop()
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create-worker-lifecycle", service.request(t, "worker-lifecycle"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.SubmitTurn(context.Background(), "worker-first", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "first"})
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionTest(t, func() bool {
		got, err := service.GetTurn(context.Background(), sess.ID, first.ID)
		return err == nil && got.State == session.TurnCompleted
	})
	waitForSessionTest(t, func() bool {
		service.mu.Lock()
		defer service.mu.Unlock()
		return len(service.workers) == 0
	})
	current, err := service.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.SubmitTurn(context.Background(), "worker-second", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: current.Revision, Prompt: "second"})
	if err != nil {
		t.Fatal(err)
	}
	<-secondStarted
	service.mu.Lock()
	workerCount := len(service.workers)
	service.mu.Unlock()
	if workerCount != 1 {
		t.Fatalf("later turn worker count = %d, want a new worker", workerCount)
	}
	close(releaseSecond)
	waitForSessionTest(t, func() bool {
		got, err := service.GetTurn(context.Background(), sess.ID, second.ID)
		return err == nil && got.State == session.TurnCompleted
	})
	waitForSessionTest(t, func() bool {
		service.mu.Lock()
		defer service.mu.Unlock()
		return len(service.workers) == 0
	})
	if calls.Load() != 2 {
		t.Fatalf("runner calls = %d, want 2", calls.Load())
	}
}

func TestSessionServiceRecoveryCleanupFailureLeavesTurnActiveForRetry(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &startupCleaningRunner{reapErr: errors.New("runtime unavailable")}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	sess, err := service.Store().CreateSession(context.Background(), "create-recovery", session.CreateSessionRequest{JobDocument: storedTestJobDocument, JobDigest: storedTestJobDigest, Target: "codex@work"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.Store().SubmitTurn(context.Background(), "turn-recovery", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "recover"})
	if err != nil {
		t.Fatal(err)
	}
	leased, ok, err := service.Store().LeaseNextTurn(context.Background(), sess.ID)
	if err != nil || !ok {
		t.Fatalf("lease recovery turn = %+v, ok=%v, err=%v", leased, ok, err)
	}
	if _, err := service.Store().MarkTurnSendIntent(context.Background(), sess.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(context.Background()); err == nil {
		t.Fatal("startup succeeded despite interrupted runtime cleanup failure")
	}
	active, err := service.Store().GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil || active.State != session.TurnStarting {
		t.Fatalf("turn after failed recovery = %+v, err=%v", active, err)
	}
	runner.reapErr = nil
	if err := service.Start(context.Background()); err != nil {
		t.Fatalf("startup retry = %v", err)
	}
	recovered, err := service.Store().GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil || recovered.State != session.TurnInterrupted {
		t.Fatalf("recovered sent-intent turn = %+v, err=%v", recovered, err)
	}
	if len(runner.reaped) != 2 || runner.reaped[0] != turn.ID || runner.reaped[1] != turn.ID {
		t.Fatalf("reaped turns = %v, want two retries for %s", runner.reaped, turn.ID)
	}
}

func TestSessionServiceStartupReapsAwaitingValidationRuntimeWithoutChangingCandidate(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &startupCleaningRunner{}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
		CleanupInterval: time.Hour,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	sess, turn, before := stageAwaitingValidationTurn(t, service, "startup-candidate")
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertAwaitingValidationUnchanged(t, service, sess, turn, before)
	if len(runner.reaped) != 1 || runner.reaped[0] != turn.ID {
		t.Fatalf("startup reaped turns = %v, want %s", runner.reaped, turn.ID)
	}
	service.cleanupIdleSessionRuntimes(context.Background())
	if len(runner.reaped) != 1 {
		t.Fatalf("periodic cleanup repeated successful startup reap: %v", runner.reaped)
	}
}

func TestSessionServiceStartupAttemptsEveryAwaitingRuntimeBeforeFailing(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &startupCleaningRunner{reapError: make(map[string]error)}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
		CleanupInterval: time.Hour,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	firstSession, firstTurn, firstBefore := stageAwaitingValidationTurn(t, service, "startup_a")
	secondSession, secondTurn, secondBefore := stageAwaitingValidationTurn(t, service, "startup_b")
	runner.reapError[firstTurn.ID] = errors.New("first runtime is unavailable")

	if err := service.Start(context.Background()); err == nil {
		t.Fatal("startup succeeded despite one awaiting-runtime cleanup failure")
	}
	if len(runner.reaped) != 2 || !contains(runner.reaped, firstTurn.ID) || !contains(runner.reaped, secondTurn.ID) {
		t.Fatalf("startup cleanup attempts = %v, want each candidate once", runner.reaped)
	}
	assertAwaitingValidationUnchanged(t, service, firstSession, firstTurn, firstBefore)
	assertAwaitingValidationUnchanged(t, service, secondSession, secondTurn, secondBefore)

	delete(runner.reapError, firstTurn.ID)
	if err := service.Start(context.Background()); err != nil {
		t.Fatalf("startup cleanup retry = %v", err)
	}
	if len(runner.reaped) != 3 || runner.reaped[2] != firstTurn.ID {
		t.Fatalf("startup retry repeated an already-clean candidate: got %v, want only %s retried", runner.reaped, firstTurn.ID)
	}
	assertAwaitingValidationUnchanged(t, service, firstSession, firstTurn, firstBefore)
	assertAwaitingValidationUnchanged(t, service, secondSession, secondTurn, secondBefore)
}

func TestSessionServiceRetriesAwaitingValidationRuntimeCleanupWithoutChangingCandidate(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	runner := &startupCleaningRunner{reapErr: errors.New("runtime inventory unavailable")}
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
		CleanupInterval: time.Hour,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	sess, turn, before := stageAwaitingValidationTurn(t, service, "retry-candidate")

	if err := service.Start(context.Background()); err == nil {
		t.Fatal("startup succeeded despite awaiting-validation runtime cleanup failure")
	}
	assertAwaitingValidationUnchanged(t, service, sess, turn, before)
	if len(runner.reaped) != 1 {
		t.Fatalf("startup cleanup attempts = %v, want one", runner.reaped)
	}

	service.cleanupIdleSessionRuntimes(context.Background())
	if len(runner.reaped) != 2 {
		t.Fatalf("failed periodic cleanup was not retried: %v", runner.reaped)
	}
	assertAwaitingValidationUnchanged(t, service, sess, turn, before)

	runner.reapErr = nil
	service.cleanupIdleSessionRuntimes(context.Background())
	service.cleanupIdleSessionRuntimes(context.Background())
	if len(runner.reaped) != 3 {
		t.Fatalf("successful periodic cleanup was repeated: %v", runner.reaped)
	}
	assertAwaitingValidationUnchanged(t, service, sess, turn, before)
}

type candidateDecisionCleanupRunner struct {
	mu         sync.Mutex
	reapErr    error
	reaped     []string
	runOnce    sync.Once
	runStarted chan struct{}
}

func (r *candidateDecisionCleanupRunner) ReapInterruptedTurn(_ context.Context, _ session.Session, turn session.Turn) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reaped = append(r.reaped, turn.ID)
	return r.reapErr
}

func (r *candidateDecisionCleanupRunner) Run(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
	r.runOnce.Do(func() { close(r.runStarted) })
	return turn, errors.New("fixture stops after runtime serialization assertion")
}

func (r *candidateDecisionCleanupRunner) setReapError(err error) {
	r.mu.Lock()
	r.reapErr = err
	r.mu.Unlock()
}

func (r *candidateDecisionCleanupRunner) reapedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reaped)
}

func newCandidateDecisionService(t *testing.T, key string, runner *candidateDecisionCleanupRunner) (*sessionFixture, session.Session, session.Turn) {
	t.Helper()
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service, err := openSessionFixture(t, Config{
		StateRoot: filepath.Join(t.TempDir(), "state"), Runner: runner,
		CleanupInterval: time.Hour,
	}, repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Stop() })
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, turn, _ := stageAwaitingValidationTurn(t, service, key)
	return service, sess, turn
}

func TestSessionServiceCandidateDecisionsReapRuntimeBeforeTransition(t *testing.T) {
	for _, verdict := range []string{"accept", "cancel"} {
		t.Run(verdict, func(t *testing.T) {
			runner := &candidateDecisionCleanupRunner{runStarted: make(chan struct{})}
			service, sess, turn := newCandidateDecisionService(t, verdict+"-candidate", runner)
			var got session.Turn
			var err error
			switch verdict {
			case "accept":
				got, err = service.AcceptTurnCandidate(
					context.Background(), "accept-candidate", sess.ID, turn.ID, turn.Candidate.SHA256,
				)
				if err == nil && got.State != session.TurnCompleted {
					t.Fatalf("accepted candidate state = %q", got.State)
				}
			case "cancel":
				got, err = service.CancelTurn(context.Background(), "cancel-candidate", session.CancelTurnRequest{
					SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision,
				})
				if err == nil && got.State != session.TurnCancelled {
					t.Fatalf("cancelled candidate state = %q", got.State)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := runner.reapedCount(); got != 1 {
				t.Fatalf("%s cleanup calls = %d, want 1", verdict, got)
			}
		})
	}
}

func TestSessionServiceAwaitingCancelRequiresFreshKeyAfterCleanupFailure(t *testing.T) {
	runner := &candidateDecisionCleanupRunner{runStarted: make(chan struct{})}
	runner.setReapError(acpFailure(sessionACPCleanupError, "runtime inventory unavailable"))
	service, sess, turn := newCandidateDecisionService(t, "failed-cancel-candidate", runner)
	request := session.CancelTurnRequest{
		SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision,
	}
	const failedKey = "cancel-before-cleanup"
	if _, err := service.CancelTurn(context.Background(), failedKey, request); err == nil {
		t.Fatal("awaiting candidate cancelled despite failed prior-runtime cleanup")
	}
	got, err := service.GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil || got.State != session.TurnAwaitingValidation || got.Candidate == nil ||
		got.Candidate.SHA256 != turn.Candidate.SHA256 {
		t.Fatalf("candidate after failed cancel cleanup = %+v, err=%v", got, err)
	}
	runner.setReapError(nil)
	if _, err := service.CancelTurn(context.Background(), failedKey, request); err == nil {
		t.Fatal("terminal cancel cleanup failure did not replay for the same idempotency key")
	}
	if got := runner.reapedCount(); got != 1 {
		t.Fatalf("failed cancel replay repeated runtime cleanup: calls=%d", got)
	}
	cancelled, err := service.CancelTurn(context.Background(), "cancel-after-cleanup", request)
	if err != nil || cancelled.State != session.TurnCancelled {
		t.Fatalf("cancel after runtime recovery = %+v, err=%v", cancelled, err)
	}
	if got := runner.reapedCount(); got != 2 {
		t.Fatalf("cancel cleanup calls = %d, want failed attempt plus retry", got)
	}
}

func TestSessionServiceDoesNotRestartRejectedCandidateWhenRuntimeReapFails(t *testing.T) {
	runner := &candidateDecisionCleanupRunner{runStarted: make(chan struct{})}
	runner.setReapError(acpFailure(sessionACPCleanupError, "runtime inventory unavailable"))
	service, sess, turn := newCandidateDecisionService(t, "failed-reject-candidate", runner)
	request := session.RejectTurnCandidateRequest{
		SessionID: sess.ID, TurnID: turn.ID, CandidateSHA256: turn.Candidate.SHA256,
		Violations: []string{"candidate requires repair"},
	}
	const failedKey = "reject-before-cleanup"
	if _, err := service.RejectTurnCandidate(context.Background(), failedKey, request); err == nil {
		t.Fatal("candidate rejection succeeded despite failed prior-runtime cleanup")
	}
	got, err := service.GetTurn(context.Background(), sess.ID, turn.ID)
	if err != nil || got.State != session.TurnAwaitingValidation || got.Candidate == nil ||
		got.Candidate.SHA256 != turn.Candidate.SHA256 {
		t.Fatalf("candidate after rejected cleanup = %+v, err=%v", got, err)
	}
	service.mu.Lock()
	workers := len(service.workers)
	service.mu.Unlock()
	if workers != 0 {
		t.Fatalf("failed cleanup scheduled %d replacement workers", workers)
	}

	runner.setReapError(nil)
	if _, err := service.RejectTurnCandidate(context.Background(), failedKey, request); err == nil {
		t.Fatal("terminal cleanup failure did not replay for the same idempotency key")
	}
	if got := runner.reapedCount(); got != 1 {
		t.Fatalf("failed decision replay repeated runtime cleanup: calls=%d", got)
	}

	replacementLeased := make(chan struct{})
	service.testAfterTurnLease = func(leased session.Turn) {
		if leased.ID == turn.ID {
			close(replacementLeased)
		}
	}
	if _, err := service.RejectTurnCandidate(context.Background(), "reject-after-cleanup", request); err != nil {
		t.Fatal(err)
	}
	select {
	case <-replacementLeased:
	case <-time.After(2 * time.Second):
		t.Fatal("cleaned rejected candidate was not re-leased")
	}
	select {
	case <-runner.runStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("cleaned rejected candidate did not restart")
	}
	if got := runner.reapedCount(); got != 2 {
		t.Fatalf("candidate cleanup calls = %d, want failed attempt plus retry", got)
	}
}

func TestSessionServiceDiscardPlanAndReplay(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create", service.request(t, "discard"))
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(context.Background(), "close", session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := service.PlanDiscard(context.Background(), "plan", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if plan.OperationID == "" || plan.Plan.Workspace.Head == "" {
		t.Fatalf("discard plan = %+v", plan)
	}
	if _, err := service.PlanDiscard(context.Background(), "plan", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision}); err != nil {
		t.Fatalf("plan replay = %v", err)
	}
	sessionWorkspaceGit(t, plan.Plan.Workspace.Workspace, "commit", "--allow-empty", "-qm", "head changed")
	_, err = service.Discard(context.Background(), "stale-discard", DiscardRequest{PlanOperationID: plan.OperationID})
	if code, status, detail := sessionHTTPError(err); code != string(session.CodeDiscardPlanStale) ||
		status != http.StatusConflict || detail != "discard plan no longer matches workspace state" {
		t.Fatalf("stale discard = %s %d %q (%v)", code, status, detail, err)
	}

	// A current plan made without the acknowledgement its work needs names the missing flag:
	// the workspace did not change, so "no longer matches" would send the controller astray.
	workspace := plan.Plan.Workspace.Workspace
	for _, test := range []struct {
		name, want         string
		dirty, acceptDirty bool
		acceptUnmerged     bool
	}{
		{name: "unmerged", want: session.DiscardNeedsAcceptUnmerged},
		{name: "dirty", dirty: true, acceptUnmerged: true, want: session.DiscardNeedsAcceptDirty},
		{name: "both", dirty: true, want: session.DiscardNeedsAcceptDirtyAndUnmerged},
	} {
		if test.dirty {
			if err := os.WriteFile(filepath.Join(workspace, "loose.txt"), []byte("work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		unacknowledged, err := service.PlanDiscard(context.Background(), "plan-"+test.name, PlanDiscardRequest{
			SessionID: sess.ID, ExpectedRevision: closed.Revision,
			AcceptDirty: test.acceptDirty, AcceptUnmerged: test.acceptUnmerged,
		})
		if err != nil || !unacknowledged.Plan.Workspace.Unmerged || unacknowledged.Plan.Workspace.Dirty != test.dirty {
			t.Fatalf("%s plan = %+v, err=%v", test.name, unacknowledged.Plan.Workspace, err)
		}
		_, err = service.Discard(context.Background(), "discard-"+test.name, DiscardRequest{PlanOperationID: unacknowledged.OperationID})
		if code, status, detail := sessionHTTPError(err); code != string(session.CodeDiscardPlanStale) ||
			status != http.StatusConflict || detail != test.want {
			t.Fatalf("%s discard = %s %d %q (%v)", test.name, code, status, detail, err)
		}
		if !pathExists(workspace) {
			t.Fatalf("%s refusal removed the workspace", test.name)
		}
		if test.dirty {
			if err := os.Remove(filepath.Join(workspace, "loose.txt")); err != nil {
				t.Fatal(err)
			}
		}
	}
	plan, err = service.PlanDiscard(context.Background(), "plan-2", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision, AcceptUnmerged: true})
	if err != nil {
		t.Fatal(err)
	}
	discarded, err := service.Discard(context.Background(), "discard", DiscardRequest{PlanOperationID: plan.OperationID})
	if err != nil || discarded.State != session.SessionDiscarded {
		t.Fatalf("discard = %+v, err=%v", discarded, err)
	}
	// The discard unlinks the fork's lifecycle lock as coop fork rm does; its name is never used again.
	if lock := forkspace.LockPath(plan.Plan.Workspace.Repo, plan.Plan.Workspace.Name); pathExists(lock) {
		t.Fatalf("the discard left the fork's lock %s", lock)
	}
	replayed, err := service.Discard(context.Background(), "discard", DiscardRequest{PlanOperationID: plan.OperationID})
	if err != nil || replayed.ID != discarded.ID || pathExists(plan.Plan.Workspace.Workspace) {
		t.Fatalf("discard replay = %+v, err=%v", replayed, err)
	}
}

func TestSessionDiscardRejectsSubstitutedWorkspaceBeforeServiceTeardown(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create-substitution", service.request(t, "discard"))
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(context.Background(), "close-substitution", session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := service.PlanDiscard(context.Background(), "plan-substitution", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision})
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.MkdirAll(filepath.Join(victim, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, ".agent", "compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runtimeLog := filepath.Join(t.TempDir(), "runtime.log")
	runtimePath := filepath.Join(t.TempDir(), "runtime")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$COOP_TEST_DISCARD_RUNTIME_LOG\"\n"
	if err := os.WriteFile(runtimePath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_DISCARD_RUNTIME_LOG", runtimeLog)
	service.rt = runtime.Runtime{Name: runtimePath}

	planned.Plan.Workspace.Workspace = victim
	op, replay, err := service.Store().ReserveOperation(context.Background(), "Discard", "discard-substitution", DiscardRequest{PlanOperationID: planned.OperationID})
	if err != nil || replay {
		t.Fatalf("reserve forged discard = %+v, replay=%v, err=%v", op, replay, err)
	}
	if _, err := service.executeDiscard(context.Background(), op, planned); session.CodeOf(err) != session.CodeDiscardPlanStale {
		t.Fatalf("substituted discard error = %v", err)
	}
	if _, err := os.Stat(runtimeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("substituted discard touched victim services: %v", err)
	}
	if !pathExists(sess.Workspace) || !pathExists(victim) {
		t.Fatal("substituted discard removed a workspace")
	}
}

func TestSessionDiscardRejectsChangedWorkspaceBeforeServiceTeardown(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create-stale-services", service.request(t, "discard"))
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(context.Background(), "close-stale-services", session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := service.PlanDiscard(context.Background(), "plan-stale-services", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision})
	if err != nil {
		t.Fatal(err)
	}
	runtimeLog := filepath.Join(t.TempDir(), "runtime.log")
	runtimePath := filepath.Join(t.TempDir(), "runtime")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$COOP_TEST_DISCARD_RUNTIME_LOG\"\n"
	if err := os.WriteFile(runtimePath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_DISCARD_RUNTIME_LOG", runtimeLog)
	service.rt = runtime.Runtime{Name: runtimePath}
	sessionWorkspaceGit(t, planned.Plan.Workspace.Workspace, "commit", "--allow-empty", "-qm", "changed after plan")
	if _, err := service.Discard(context.Background(), "discard-stale-services", DiscardRequest{PlanOperationID: planned.OperationID}); session.CodeOf(err) != session.CodeDiscardPlanStale {
		t.Fatalf("stale discard error = %v", err)
	}
	if _, err := os.Stat(runtimeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale discard touched services: %v", err)
	}
	if !pathExists(sess.Workspace) {
		t.Fatal("stale discard removed the workspace")
	}
}

// A controller job's boxes never start its repository's services, so discarding its session runs no
// Compose teardown: Ryker's dind worker (a tcp:// Docker, which Compose refuses) could not discard
// such a session at all, and a project file written for a newer Coop must not fail cleanup either.
func TestSessionDiscardRunsNoComposeTeardown(t *testing.T) {
	repo, git := gitrepo.New(t)
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".agent/compose.yml")
	git("commit", "-q", "-m", "services")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create-services", service.request(t, "discard"))
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(context.Background(), "close-services", session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := service.PlanDiscard(context.Background(), "plan-services", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(planned.Plan.Workspace.Repo, ".agent", "project.yaml"), []byte("from_a_newer_coop: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runtimeLog := filepath.Join(t.TempDir(), "runtime.log")
	runtimePath := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(runtimePath, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$COOP_TEST_DISCARD_RUNTIME_LOG\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_DISCARD_RUNTIME_LOG", runtimeLog)
	service.rt = runtime.Runtime{Name: runtimePath}
	discarded, err := service.Discard(context.Background(), "discard-services", DiscardRequest{PlanOperationID: planned.OperationID})
	if err != nil || discarded.State != session.SessionDiscarded {
		t.Fatalf("discard = %+v, %v", discarded, err)
	}
	calls, _ := os.ReadFile(runtimeLog)
	if strings.Contains(string(calls), " down ") {
		t.Fatalf("a controller job's discard ran a Compose teardown; runtime calls:\n%s", calls)
	}
}

func TestSessionServiceDiscardReplayAfterWorkspaceRemovalBeforeTombstone(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create", service.request(t, "discard-crash"))
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(context.Background(), "close", session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := service.PlanDiscard(context.Background(), "plan", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision})
	if err != nil {
		t.Fatal(err)
	}
	discardRequest := DiscardRequest{PlanOperationID: plan.OperationID}
	op, replay, err := service.Store().ReserveOperation(context.Background(), "Discard", "discard-crash", discardRequest)
	if err != nil || replay {
		t.Fatalf("reserve discard = %+v, replay=%v, err=%v", op, replay, err)
	}
	intent, err := json.Marshal(discardIntent{Plan: plan})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Store().MarkOperationRunning(context.Background(), op.ID, intent); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(plan.Plan.Workspace.Workspace); err != nil {
		t.Fatal(err)
	}
	discarded, err := service.Discard(context.Background(), "discard-crash", discardRequest)
	if err != nil || discarded.State != session.SessionDiscarded {
		t.Fatalf("replayed missing-workspace discard = %+v, err=%v", discarded, err)
	}
	replayed, err := service.Discard(context.Background(), "discard-crash", discardRequest)
	if err != nil || replayed.State != session.SessionDiscarded {
		t.Fatalf("discard tombstone replay = %+v, err=%v", replayed, err)
	}
}

func TestSessionServiceDiscardReplaysAfterPostDeleteCleanupFailure(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	stateRoot := filepath.Join(t.TempDir(), "state")
	service := newTestSessionService(t, stateRoot, repo, nil)
	defer service.Stop()
	sess, err := service.CreateRemoteSession(context.Background(), "create-post-delete", service.request(t, "post-delete"))
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(context.Background(), "close-post-delete", session.CloseSessionRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := service.PlanDiscard(context.Background(), "plan-post-delete", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: closed.Revision})
	if err != nil {
		t.Fatal(err)
	}
	privateRoot := filepath.Join(stateRoot, "acp")
	if err := os.MkdirAll(privateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	privateState := filepath.Join(privateRoot, sess.ID)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Symlink(outside, privateState); err != nil {
		t.Fatal(err)
	}
	request := DiscardRequest{PlanOperationID: plan.OperationID}
	if _, err := service.Discard(context.Background(), "discard-post-delete", request); !errors.Is(err, session.ErrOperationUncertain) {
		t.Fatalf("post-delete cleanup error = %v, want operation_uncertain", err)
	}
	op, err := service.Store().GetOperation(context.Background(), "discard-post-delete")
	if err != nil || op.State != session.OperationRunning {
		t.Fatalf("post-delete operation = %+v, err=%v, want running", op, err)
	}
	if pathExists(plan.Plan.Workspace.Workspace) {
		t.Fatal("workspace survived before cleanup repair")
	}
	if err := os.Remove(privateState); err != nil {
		t.Fatal(err)
	}
	discarded, err := service.Discard(context.Background(), "discard-post-delete", request)
	if err != nil || discarded.State != session.SessionDiscarded {
		t.Fatalf("repaired discard replay = %+v, err=%v", discarded, err)
	}
	op, err = service.Store().GetOperation(context.Background(), "discard-post-delete")
	if err != nil || op.State != session.OperationSucceeded {
		t.Fatalf("repaired discard operation = %+v, err=%v", op, err)
	}
}

// mustTargets builds a policy's target ladder from wire-form literals.
func mustTargets(values ...string) []agents.Target {
	ladder := make([]agents.Target, len(values))
	for i, value := range values {
		target, err := agents.ParseTarget(value)
		if err != nil {
			panic(err)
		}
		ladder[i] = target
	}
	return ladder
}

func newTestSessionService(t *testing.T, stateRoot, repository string, factory RunnerFactory) *sessionFixture {
	t.Helper()
	cfg := Config{StateRoot: stateRoot, RunnerFactory: factory}
	if factory == nil {
		cfg.Runner = RunnerFunc(func(_ context.Context, _ session.Session, turn session.Turn) (session.Turn, error) {
			return turn, nil
		})
	}
	return newSessionFixture(t, cfg, repository)
}

func waitForSessionTest(t *testing.T, condition func() bool) {
	t.Helper()
	wait.For(t, "session condition", condition)
}

// Editing a policy must not orphan the sessions created under its previous
// shape. The digest guard stops a drifted policy from steering a running
// session; teardown steers nothing, and refusing it leaves workspaces nobody
// can ever reclaim — cleanup retried into permanent failure while forks leaked.
func TestSessionServiceDiscardsFrozenJobsAfterRestart(t *testing.T) {
	// The fork workspace's commit below runs git with the process environment, not gitrepo's.
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noglobal"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "nosystem"))
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(t.TempDir(), "state")

	before := newTestSessionService(t, stateRoot, repo, nil)
	clean, err := before.CreateRemoteSession(
		context.Background(), "drift-create-clean",
		before.request(t, "clean-drift"),
	)
	if err != nil {
		t.Fatal(err)
	}
	unmerged, err := before.CreateRemoteSession(
		context.Background(), "drift-create-unmerged",
		before.request(t, "unmerged-drift"),
	)
	if err != nil {
		t.Fatal(err)
	}
	// Frozen historical jobs remain removable after restart without losing
	// custody of committed-but-unpublished work in the second fork.
	if err := os.WriteFile(filepath.Join(unmerged.Workspace, "wip.txt"), []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, unmerged.Workspace, "add", "wip.txt")
	runGitTest(t, unmerged.Workspace, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "wip")
	before.Stop()

	// No policy registry is needed for exact-owned cleanup after restart.
	service := newTestSessionService(t, stateRoot, repo, nil)
	// These targets govern future admission, not this session's frozen job.
	service.Job.Targets = []string{"codex:another-model@work"}
	defer service.Stop()

	closed, err := service.Close(
		context.Background(), "drift-close-clean",
		session.CloseSessionRequest{SessionID: clean.ID, ExpectedRevision: clean.Revision},
	)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := service.PlanDiscard(
		context.Background(), "drift-plan-clean",
		PlanDiscardRequest{SessionID: clean.ID, ExpectedRevision: closed.Revision},
	)
	if err != nil {
		t.Fatalf("drifted session could not be planned for discard: %v", err)
	}
	discarded, err := service.Discard(
		context.Background(), "drift-discard-clean",
		DiscardRequest{PlanOperationID: plan.OperationID},
	)
	if err != nil || discarded.State != session.SessionDiscarded || pathExists(clean.Workspace) {
		t.Fatalf("drifted discard = %+v, %v (workspace present=%t)", discarded, err, pathExists(clean.Workspace))
	}

	closedUnmerged, err := service.Close(
		context.Background(), "drift-close-unmerged",
		session.CloseSessionRequest{SessionID: unmerged.ID, ExpectedRevision: unmerged.Revision},
	)
	if err != nil {
		t.Fatal(err)
	}
	guarded, err := service.PlanDiscard(
		context.Background(), "drift-plan-unmerged",
		PlanDiscardRequest{SessionID: unmerged.ID, ExpectedRevision: closedUnmerged.Revision},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !guarded.Plan.Workspace.Unmerged {
		t.Fatal("drift fallback lost the unmerged guard; committed work would be destroyed silently")
	}
}

// A rung index that names no rung is refused AT ADMISSION. This is the only
// layer that knows the policy, so it is the only one whose refusal can say how
// many rungs there are; accepting it here and failing the turn a minute later
// would spend a correction's whole latency to deliver the same news.
func TestAnEscalationFloorOffTheLadderIsRefusedAtAdmission(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	service.Job.Targets = []string{"codex@work", "codex:fallback-model@work"}
	defer service.Stop()
	sess, err := service.CreateRemoteSession(
		context.Background(), "floor-create",
		service.request(t, "escalation"),
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = service.SubmitTurn(context.Background(), "floor-too-high", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "escalate", MinTargetIndex: 2,
	})
	if session.CodeOf(err) != session.CodeInvalidRequest || !strings.Contains(err.Error(), "2-rung") {
		t.Fatalf("off-ladder floor error = %v, want an invalid_request naming the ladder's size", err)
	}
	turns, err := service.ListTurns(context.Background(), sess.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 0 {
		t.Fatalf("a refused escalation still queued %d turns", len(turns))
	}

	admitted, err := service.SubmitTurn(context.Background(), "floor-ok", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "escalate", MinTargetIndex: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if admitted.MinTargetIndex != 1 {
		t.Fatalf("admitted turn floor = %d, want 1", admitted.MinTargetIndex)
	}
}

// The ladder has to reach the runner through the real turn path, for the real
// sessions a deployment holds — including ones that survived a policy edit.
// The rotation logic had unit tests; what production hit was the wiring above
// it: a digest-strict guard that silently withheld the ladder from every
// surviving session, leaving them pinned to a rate-limited rung.
func TestSessionServiceUsesItsFrozenLadderAcrossRestarts(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	stateRoot := filepath.Join(t.TempDir(), "state")
	var mu sync.Mutex
	var ladders [][]string
	targets := []string{"codex:gpt-5.6-sol/medium@work", "codex:gpt-5.6-terra/high@work", "claude:claude-opus-4-6/high@backup"}
	factory := func(store *session.Store) Runner {
		return RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
			ladder, _ := ctx.Value(sessionTargetLadderContextKey{}).([]agents.Target)
			var rendered []string
			for _, target := range ladder {
				rendered = append(rendered, target.String())
			}
			mu.Lock()
			ladders = append(ladders, rendered)
			mu.Unlock()
			if _, err := store.MarkTurnSendIntent(ctx, bound.ID, turn.ID); err != nil {
				return turn, err
			}
			if _, err := store.MarkTurnSent(ctx, bound.ID, turn.ID); err != nil {
				return turn, err
			}
			return store.CompleteTurn(ctx, session.CompleteTurnRequest{SessionID: bound.ID, TurnID: turn.ID, Message: "done"})
		})
	}
	var id string
	for iteration := range 3 {
		service := newTestSessionService(t, stateRoot, repo, factory)
		if iteration == 0 {
			service.Job.Targets = targets
			created, err := service.CreateRemoteSession(context.Background(), "frozen-ladder", service.request(t, "test:frozen-ladder"))
			if err != nil {
				t.Fatal(err)
			}
			id = created.ID
		} else {
			// Future controller requests may differ; this cannot change the saved job.
			service.Job.Targets = []string{"claude@work"}
		}
		if err := service.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		bound, err := service.GetSession(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		turn, err := service.SubmitTurn(context.Background(), fmt.Sprintf("frozen-turn-%d", iteration), session.SubmitTurnRequest{
			SessionID: id, ExpectedRevision: bound.Revision, Prompt: "run",
		})
		if err != nil {
			t.Fatal(err)
		}
		waitForSessionTest(t, func() bool {
			current, err := service.GetTurn(context.Background(), id, turn.ID)
			return err == nil && current.State == session.TurnCompleted
		})
		if err := service.Stop(); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(ladders, [][]string{targets, targets, targets}) {
		t.Fatalf("frozen target ladders = %v", ladders)
	}
}

func TestSessionServiceDiscardsASessionWhoseWorkspaceVanished(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	companion, companionGit := gitrepo.New(t)
	companionGit("commit", "-q", "--allow-empty", "-m", "companion base")
	companion, err = filepath.EvalSymlinks(companion)
	if err != nil {
		t.Fatal(err)
	}
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	service.companion(t, "sidecar", companion)
	defer service.Stop()

	ghost, err := service.CreateRemoteSession(
		context.Background(), "vanish-create",
		service.request(t, "vanish"),
	)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.Close(
		context.Background(), "vanish-close",
		session.CloseSessionRequest{SessionID: ghost.ID, ExpectedRevision: ghost.Revision},
	)
	if err != nil {
		t.Fatal(err)
	}
	// The whole point: fork and companion snapshot removed out of band.
	if err := os.RemoveAll(ghost.Workspace); err != nil {
		t.Fatal(err)
	}
	if len(ghost.Companions) != 1 {
		t.Fatalf("companions = %+v, want one", ghost.Companions)
	}
	if err := os.RemoveAll(ghost.Companions[0].Workspace); err != nil {
		t.Fatal(err)
	}
	plan, err := service.PlanDiscard(
		context.Background(), "vanish-plan",
		PlanDiscardRequest{SessionID: ghost.ID, ExpectedRevision: closed.Revision},
	)
	if err != nil {
		t.Fatalf("vanished workspace could not be planned: %v", err)
	}
	if plan.Plan.Workspace.Dirty || plan.Plan.Workspace.Unmerged {
		t.Fatalf("vanished workspace plan invented work to protect: %+v", plan.Plan.Workspace)
	}
	discarded, err := service.Discard(
		context.Background(), "vanish-discard",
		DiscardRequest{PlanOperationID: plan.OperationID},
	)
	if err != nil || discarded.State != session.SessionDiscarded {
		t.Fatalf("vanished discard = %+v, %v", discarded, err)
	}

	// Absence is the ONLY shortcut. A workspace that exists but fails
	// inspection may hold work, so it must keep failing loudly.
	broken, err := service.CreateRemoteSession(
		context.Background(), "broken-create",
		service.request(t, "broken"),
	)
	if err != nil {
		t.Fatal(err)
	}
	closedBroken, err := service.Close(
		context.Background(), "broken-close",
		session.CloseSessionRequest{SessionID: broken.ID, ExpectedRevision: broken.Revision},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(broken.Workspace); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken.Workspace, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := service.PlanDiscard(
		context.Background(), "broken-plan",
		PlanDiscardRequest{SessionID: broken.ID, ExpectedRevision: closedBroken.Revision},
	); err == nil {
		t.Fatal("a corrupted-but-present workspace planned as if absent")
	}
}

// A submit while a turn runs must queue behind it, never wait on the line for it to finish; a
// review in the same window is the documented state conflict, reported at once.
func TestSubmitTurnDoesNotWaitForARunningTurn(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var fakeStore *session.Store
	runner := RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
		if turn.Prompt == "first" {
			started <- struct{}{}
			<-release
		}
		if _, err := fakeStore.MarkTurnSendIntent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		if _, err := fakeStore.MarkTurnSent(context.Background(), bound.ID, turn.ID); err != nil {
			return turn, err
		}
		return fakeStore.CompleteTurn(context.Background(), session.CompleteTurnRequest{SessionID: bound.ID, TurnID: turn.ID, Message: turn.Prompt})
	})
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(store *session.Store) Runner {
		fakeStore = store
		return runner
	})
	defer service.Stop()
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(context.Background(), "create", service.request(t, "no-wait"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SubmitTurn(context.Background(), "turn-1", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "first"}); err != nil {
		t.Fatal(err)
	}
	<-started // the first turn is executing and owns the session runtime
	current, err := service.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}

	submitted := make(chan error, 1)
	go func() {
		_, err := service.SubmitTurn(context.Background(), "turn-2", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: current.Revision, Prompt: "second"})
		submitted <- err
	}()
	select {
	case err := <-submitted:
		if err != nil {
			t.Fatalf("submit during a running turn: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("submit waited for the running turn instead of queueing behind it")
	}

	reviewed := make(chan error, 1)
	go func() {
		_, err := service.RunReview(context.Background(), "review-1", RunReviewRequest{SessionID: sess.ID, ExpectedRevision: current.Revision})
		reviewed <- err
	}()
	select {
	case err := <-reviewed:
		if session.CodeOf(err) != session.CodeInvalidSessionState {
			t.Fatalf("review during a running turn = %v, want invalid_session_state", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("review waited for the running turn instead of failing fast")
	}

	close(release)
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for {
		current, err := service.GetSession(context.Background(), sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Activity == session.ActivityParked && current.ActiveTurnID == "" && current.QueuedTurnCount == 0 && current.TurnsUsed == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both turns should complete in order after release, session = %+v", current)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// One session whose workspace vanished out of band — or whose discard crashed between removing
// the workspace and marking the row — must not keep the daemon from starting for everyone else.
func TestStartQuarantinesASessionWhoseWorkspaceVanished(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	state := filepath.Join(t.TempDir(), "state")
	service := newTestSessionService(t, state, repo, nil)
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	gone, err := service.CreateRemoteSession(context.Background(), "create-gone", service.request(t, "gone"))
	if err != nil {
		t.Fatal(err)
	}
	kept, err := service.CreateRemoteSession(context.Background(), "create-kept", service.request(t, "kept"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Close(context.Background(), "close-gone", session.CloseSessionRequest{SessionID: gone.ID, ExpectedRevision: gone.Revision}); err != nil {
		t.Fatal(err)
	}
	if err := service.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gone.Workspace); err != nil {
		t.Fatal(err)
	}

	restarted := newTestSessionService(t, state, repo, nil)
	defer restarted.Stop()
	if err := restarted.Start(context.Background()); err != nil {
		t.Fatalf("the daemon refused to start over one vanished workspace: %v", err)
	}
	if !restarted.sessionQuarantined(gone.ID) {
		t.Fatal("the session without a workspace must be quarantined")
	}
	if restarted.sessionQuarantined(kept.ID) {
		t.Fatal("a healthy session must not be quarantined")
	}
	current, err := restarted.GetSession(context.Background(), kept.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.SubmitTurn(context.Background(), "kept-turn", session.SubmitTurnRequest{SessionID: kept.ID, ExpectedRevision: current.Revision, Prompt: "still works"}); err != nil {
		t.Fatalf("healthy session refused a turn after the restart: %v", err)
	}
	if _, err := restarted.GetChanges(context.Background(), gone.ID); session.CodeOf(err) != session.CodeInvalidSessionState {
		t.Fatalf("changes on the vanished session = %v, want invalid_session_state", err)
	}
}

// A quarantined record — one Coop cannot prove workspace authority over — is retired as a
// tombstone through the discard endpoint, without touching the workspace it does not own.
func TestRetireQuarantinedSessionTombstonesWithoutTouchingTheWorkspace(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, nil)
	defer service.Stop()
	sess, _ := createLegacyBoundSession(t, service, repo, "legacy-retire", "legacy-retire-session", "")
	if _, err := service.Store().SubmitTurn(context.Background(), "legacy-queued", session.SubmitTurnRequest{
		SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "never runs",
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !service.sessionQuarantined(sess.ID) {
		t.Fatal("legacy session must be quarantined")
	}
	if service.RuntimeCapacity().TurnSlotsFree != 0 {
		t.Fatal("quarantined runtime advertised free capacity")
	}
	current := mustSession(t, service, sess.ID)
	if _, err := service.PlanDiscard(context.Background(), "plan-quarantined", PlanDiscardRequest{SessionID: sess.ID, ExpectedRevision: current.Revision}); session.CodeOf(err) != session.CodeInvalidSessionState {
		t.Fatalf("plan discard of a quarantined session = %v, want invalid_session_state", err)
	}
	if _, err := service.Discard(context.Background(), "retire-stale", DiscardRequest{RetireQuarantined: true, SessionID: sess.ID, ExpectedRevision: current.Revision + 7}); session.CodeOf(err) != session.CodeRevisionConflict {
		t.Fatalf("retire with a stale revision = %v, want revision_conflict", err)
	}
	retire := DiscardRequest{RetireQuarantined: true, SessionID: sess.ID, ExpectedRevision: current.Revision}
	retired, err := service.Discard(context.Background(), "retire", retire)
	if err != nil || retired.State != session.SessionDiscarded || retired.QueuedTurnCount != 0 || retired.ActiveTurnID != "" {
		t.Fatalf("retire = %+v, %v; want a discarded tombstone", retired, err)
	}
	if _, err := os.Stat(sess.Workspace); err != nil {
		t.Fatalf("retirement must leave the workspace on disk: %v", err)
	}
	if again, err := service.Discard(context.Background(), "retire", retire); err != nil || again.ID != retired.ID || again.State != session.SessionDiscarded {
		t.Fatalf("retire replay = %+v, %v", again, err)
	}
	if service.sessionQuarantined(sess.ID) {
		t.Fatal("a retired session must leave quarantine")
	}
	if service.RuntimeCapacity().TurnSlotsFree != 0 {
		t.Fatal("record-only retirement pretended to clean runtime capacity")
	}
	retiredIDs, err := service.Store().RetiredQuarantinedSessions(context.Background())
	if err != nil || len(retiredIDs) != 1 || retiredIDs[0] != sess.ID {
		t.Fatalf("durable retired runtime uncertainty=%v, %v", retiredIDs, err)
	}
	healthy, err := service.CreateRemoteSession(context.Background(), "create-healthy", service.request(t, "healthy"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Discard(context.Background(), "retire-healthy", DiscardRequest{RetireQuarantined: true, SessionID: healthy.ID, ExpectedRevision: healthy.Revision}); session.CodeOf(err) != session.CodeInvalidSessionState {
		t.Fatalf("retire of a healthy session = %v, want invalid_session_state", err)
	}
}

// selfContainedCompanionForTest builds a companion the way createSessionCompanionContext does,
// without filling in submodules or LFS objects, so a test can stage content creation would refuse.
func selfContainedCompanionForTest(t *testing.T, source, workspace, commit string) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.GitCopyPinnedHistoryContext(ctx, source, workspace, commit); err != nil {
		t.Fatal(err)
	}
	if err := forkspace.GitRefCommand(ctx, workspace, "update-ref", "--no-deref", "HEAD", commit).Run(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runSessionWorkspaceGitWithEnvContext(ctx, workspace, sessionWorkspaceGitOutputLimit,
		sessionCompanionCheckoutGitEnv(), "reset", "--hard", "--quiet", commit); err != nil {
		t.Fatal(err)
	}
	metadata := filepath.Join(workspace, ".git")
	if err := os.RemoveAll(filepath.Join(metadata, "logs")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metadata, sessionCompanionMarkerFile),
		[]byte(sessionCompanionMarker+commit+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metadata, sessionCompanionHistoryFile),
		[]byte(sessionCompanionHistoryFull), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readVersion1Reservation reads a version 1 workspace reservation's file as it is. Coop no longer
// reads one: ReadWorkspaceReservation refuses it by name, so the tests that prove it was left
// alone look at the bytes.
func readVersion1Reservation(t *testing.T, repo string, identity forkspace.Identity) forkspace.WorkspaceReservation {
	t.Helper()
	if _, _, err := forkspace.ReadWorkspaceReservation(repo, identity); err == nil || !strings.Contains(err.Error(), "version 1 fork workspace reservation") {
		t.Fatalf("ReadWorkspaceReservation = %v; want a refusal naming the version 1 reservation", err)
	}
	data, err := os.ReadFile(filepath.Join(forkspace.StateDir(repo), "reservations", identity.Name+"."+string(identity.Generation)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var record forkspace.WorkspaceReservation
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

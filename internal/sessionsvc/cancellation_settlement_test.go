package sessionsvc

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
	"github.com/AndrewDryga/coop/internal/workerconnector"
)

func TestCancellationSettlesAfterCallerStopsWaiting(t *testing.T) {
	for _, mode := range []string{"caller", "deadline", "natural"} {
		t.Run(mode, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			git("commit", "-q", "--allow-empty", "-m", "base")
			started, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(store *session.Store) Runner {
				return RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
					if _, err := store.MarkTurnSendIntent(ctx, bound.ID, turn.ID); err != nil {
						return turn, err
					}
					if _, err := store.MarkTurnSent(ctx, bound.ID, turn.ID); err != nil {
						return turn, err
					}
					close(started)
					<-ctx.Done()
					<-release
					if mode == "natural" {
						return store.CompleteTurn(context.Background(), session.CompleteTurnRequest{SessionID: bound.ID, TurnID: turn.ID, Message: "natural"})
					}
					return turn, ctx.Err()
				})
			})
			defer service.Stop()
			defer releaseOnce.Do(func() { close(release) })
			if mode == "deadline" {
				service.testCancelCleanupWait = 20 * time.Millisecond
			}
			if err := service.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			sess, err := service.CreateRemoteSession(t.Context(), "create", service.request(t, "late-cleanup"))
			if err != nil {
				t.Fatal(err)
			}
			turn, err := service.SubmitTurn(t.Context(), "turn", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "cancel"})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(wait.Deadline):
				t.Fatal("runner did not start")
			}
			req := session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision}
			caller, cancel := context.WithCancel(t.Context())
			defer cancel()
			response := make(chan error, 1)
			go func() { _, err := service.CancelTurn(caller, "cancel-late", req); response <- err }()
			var active *activeSessionTurn
			waitForSessionTest(t, func() bool {
				service.mu.Lock()
				defer service.mu.Unlock()
				active = service.active[turn.ID]
				return active != nil && active.requested
			})
			if mode != "deadline" {
				cancel()
			}
			select {
			case err := <-response:
				if session.CodeOf(err) != session.CodeOperationUncertain {
					t.Fatalf("waiting result: %v", err)
				}
			case <-time.After(wait.Deadline):
				t.Fatal("cancel caller did not return")
			}
			if _, err := service.store.CancelTurn(t.Context(), "cancel-late", req); session.CodeOf(err) != session.CodeOperationUncertain {
				t.Fatalf("ordinary store retry assumed cleanup: %v", err)
			}
			current, err := service.store.GetTurn(t.Context(), sess.ID, turn.ID)
			if err != nil || sessionTurnTerminal(current.State) {
				t.Fatalf("cleanup still held but turn terminal: %+v %v", current, err)
			}
			releaseOnce.Do(func() { close(release) })
			select {
			case <-active.done:
			case <-time.After(wait.Deadline):
				t.Fatal("worker did not settle")
			}
			got, err := service.CancelTurn(t.Context(), "cancel-late", req)
			want := session.TurnCancelled
			if mode == "natural" {
				want = session.TurnCompleted
			}
			if err != nil || got.State != want {
				t.Fatalf("settled replay: %+v %v", got, err)
			}
			op, err := service.store.GetOperation(t.Context(), "cancel-late")
			hash, _ := session.CanonicalRequestHash(req)
			if err != nil || op.State != session.OperationSucceeded || op.ErrorCode != "" || op.ErrorDetail != "" || op.RequestHash != hash {
				t.Fatalf("settled receipt: %+v %v", op, err)
			}
		})
	}
}

// A cleanup that outlasts the service's shutdown budget but stays inside the cancel's wait is a
// successful cancel, not an uncertain one. One past the wait answers uncertain and settles later:
// the "deadline" case of TestCancellationSettlesAfterCallerStopsWaiting.
func TestCancellationWaitsForASlowButBoundedCleanup(t *testing.T) {
	repo, git := gitrepo.New(t)
	git("commit", "-q", "--allow-empty", "-m", "base")
	started := make(chan struct{})
	service := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(store *session.Store) Runner {
		return RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
			if _, err := store.MarkTurnSendIntent(ctx, bound.ID, turn.ID); err != nil {
				return turn, err
			}
			if _, err := store.MarkTurnSent(ctx, bound.ID, turn.ID); err != nil {
				return turn, err
			}
			close(started)
			<-ctx.Done()
			time.Sleep(300 * time.Millisecond) // the child uses its stop grace
			return turn, ctx.Err()
		})
	})
	defer service.Stop()
	service.stopTimeout = 20 * time.Millisecond
	if err := service.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	sess, err := service.CreateRemoteSession(t.Context(), "create", service.request(t, "slow-cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := service.SubmitTurn(t.Context(), "turn", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(wait.Deadline):
		t.Fatal("runner did not start")
	}
	req := session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision}
	got, err := service.CancelTurn(t.Context(), "cancel-slow", req)
	if err != nil || got.State != session.TurnCancelled {
		t.Fatalf("slow cleanup cancel = %+v, %v", got, err)
	}
	op, err := service.store.GetOperation(t.Context(), "cancel-slow")
	if err != nil || op.State != session.OperationSucceeded {
		t.Fatalf("slow cleanup receipt: %+v %v", op, err)
	}
}

// The cancel covers an ordinary child's slowest successful stop, and stays well under the
// connector's own wait for a local API answer, which would otherwise hide it.
func TestSessionCancelCleanupWaitCoversAnOrdinaryStopAndFitsTheConnector(t *testing.T) {
	ordinary := 2*sessionACPStopGrace + 2*sessionACPKillGrace
	if sessionCancelCleanupWait <= ordinary {
		t.Errorf("cancel waits %v, an ordinary child's slowest successful stop takes %v", sessionCancelCleanupWait, ordinary)
	}
	if sessionCancelCleanupWait > workerconnector.LocalAPITimeout/2 {
		t.Errorf("cancel waits %v, too close to the connector's %v", sessionCancelCleanupWait, workerconnector.LocalAPITimeout)
	}
}

func TestCancellationDoesNotCertifyTerminalTurnWithPendingCleanup(t *testing.T) {
	cases := []struct {
		name    string
		joined  bool
		expired bool
	}{
		{name: "recorded cleanup"},
		{name: "joined failure", joined: true},
		{name: "recorded cleanup after deadline", expired: true},
		{name: "joined failure after deadline", joined: true, expired: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			git("commit", "-q", "--allow-empty", "-m", "base")
			started, finish := make(chan struct{}), make(chan struct{})
			var finishOnce sync.Once
			var service *Service
			fixture := newTestSessionService(t, filepath.Join(t.TempDir(), "state"), repo, func(store *session.Store) Runner {
				return RunnerFunc(func(ctx context.Context, bound session.Session, turn session.Turn) (session.Turn, error) {
					if tc.expired {
						var cancel context.CancelFunc
						ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
						defer cancel()
						if ctx.Err() != context.DeadlineExceeded {
							t.Errorf("runner context before start = %v, want deadline exceeded", ctx.Err())
						}
					}
					close(started)
					// A deadline also closes ctx.Done; only an accepted cancel may release cleanup.
					<-finish
					if ctx.Err() == nil {
						return turn, errors.New("runner context was not canceled after cancel admission")
					}
					if !sessionCancelRequested(ctx) {
						return turn, errors.New("runner did not observe the accepted session cancel request")
					}
					if !tc.joined {
						service.runtimeCleanupFailed(bound.ID)
					}
					failed, err := store.FailTurn(context.Background(), session.FailTurnRequest{SessionID: bound.ID, TurnID: turn.ID, ErrorCode: session.CodeInternal, ErrorDetail: "provider failed"})
					if err != nil {
						return failed, err
					}
					if tc.joined {
						return failed, errors.Join(acpFailure(sessionACPProcessError, "provider failed"), acpFailure(sessionACPCleanupError, "cleanup pending"))
					}
					return failed, nil
				})
			})
			service = fixture.Service
			caller, cancelCaller := context.WithCancel(t.Context())
			response, cancelDone := make(chan error, 1), make(chan struct{})
			cancelStarted := false
			defer func() {
				finishOnce.Do(func() { close(finish) })
				cancelCaller()
				if cancelStarted {
					select {
					case <-cancelDone:
					case <-time.After(wait.Deadline):
						t.Errorf("cancel caller did not stop")
					}
				}
				service.Stop()
			}()
			if err := service.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			sess, err := service.CreateRemoteSession(t.Context(), "create", fixture.request(t, "pending-cleanup"))
			if err != nil {
				t.Fatal(err)
			}
			turn, err := service.SubmitTurn(t.Context(), "turn", session.SubmitTurnRequest{SessionID: sess.ID, ExpectedRevision: sess.Revision, Prompt: "cancel"})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(wait.Deadline):
				t.Fatal("runner did not start")
			}
			req := session.CancelTurnRequest{SessionID: sess.ID, TurnID: turn.ID, ExpectedRevision: sess.Revision}
			go func() {
				defer close(cancelDone)
				_, err := service.CancelTurn(caller, "cancel-pending", req)
				response <- err
			}()
			cancelStarted = true
			waitForSessionTest(t, func() bool {
				service.mu.Lock()
				defer service.mu.Unlock()
				active := service.active[turn.ID]
				return active != nil && active.requested
			})
			finishOnce.Do(func() { close(finish) })
			select {
			case err = <-response:
			case <-time.After(wait.Deadline):
				t.Fatal("cancel caller did not return")
			}
			if session.CodeOf(err) != session.CodeOperationUncertain {
				t.Fatalf("pending cleanup certified: %v", err)
			}
			op, err := service.store.GetOperation(t.Context(), "cancel-pending")
			if err != nil || op.State != session.OperationUncertain {
				t.Fatalf("pending cleanup receipt: %+v %v", op, err)
			}
			failed, err := service.store.GetTurn(t.Context(), sess.ID, turn.ID)
			if err != nil || failed.State != session.TurnFailed {
				t.Fatalf("pending cleanup turn: %+v %v", failed, err)
			}
		})
	}
}

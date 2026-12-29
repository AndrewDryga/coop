package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Parse only co:op's options. In particular, a command's arguments
// and a provider's own resume switches never select a private checkout.
func takeSessionResume(args []string) (string, []string, error) {
	var key string
	var rest []string
	for i := 0; i < len(args); {
		if args[i] == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		value, n, match, err := ui.FlagValue(args, i, "--resume-checkout")
		if !match {
			rest = append(rest, args[i])
			i++
			continue
		}
		if err != nil {
			return "", nil, err
		}
		if key != "" {
			return "", nil, errors.New("give --resume-checkout only once")
		}
		if !validCheckoutKey(value) {
			return "", nil, errors.New("--resume-checkout needs the 32-character checkout key")
		}
		key = value
		i += n
	}
	return key, rest, nil
}

func sessionLaunch(spec box.RunSpec, base sessionHead, resume string) (bool, error) {
	if spec.Repo == "" || (spec.ActivityKind != forkspace.ExecutionForkInteractive && (spec.Repo != spec.ActivityRepo || spec.ActivityKind != forkspace.ExecutionInteractive || spec.ForkName != "")) || spec.Login || spec.RepoReadOnly || spec.ControllerJob || spec.HandshakeOnly {
		return false, nil
	}
	return projectCheckout(spec.Repo, base, resume)
}

// sessionHead is the commit a session starts from and the branch it is on, "HEAD" when detached.
// Both are empty for a folder without Git, a branch with no commit and a read that failed.
type sessionHead struct{ commit, branch string }

// sessionRevision reads both in one Git call. box.OpenSessionCheckout reads them again when it copies the project.
func sessionRevision(repo string) sessionHead {
	if _, err := os.Lstat(filepath.Join(repo, ".git")); err != nil {
		return sessionHead{}
	}
	out, err := forkspace.ObserveGit(context.Background(), repo, "rev-parse", "--revs-only", "HEAD^{commit}", "--symbolic-full-name", "HEAD")
	if err != nil {
		return sessionHead{}
	}
	commit, branch, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if !forkspace.ValidObjectID(commit) {
		return sessionHead{}
	}
	return sessionHead{commit, branch}
}

func projectCheckout(repo string, base sessionHead, resume string) (bool, error) {
	if resume != "" {
		return true, nil
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git")); errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	if !forkspace.ValidObjectID(base.commit) {
		head, err := forkspace.ObserveGit(context.Background(), repo, "rev-parse", "--revs-only", "HEAD")
		if err != nil || len(head) != 0 {
			return false, errors.Join(errors.New("could not confirm the project Git revision"), err)
		}
		_, _, err = forkspace.UnbornBranch(context.Background(), repo)
		return err == nil, err
	}
	if base.branch != "HEAD" && !strings.HasPrefix(base.branch, "refs/heads/") {
		return false, errors.New("could not confirm the checked out branch")
	}
	return true, nil
}

// The provider can resume a conversation with a new working copy. Only
// include the checkout key when there is private Git work to resume too.
type sessionRun struct {
	resume, kept     string
	pending, started bool
	published        bool // its commits reached the project
}

func (a *app) runSessionCheckout(spec box.RunSpec, launch *sessionRun) (code int, err error) {
	// Setup needs a context. A nil launch context keeps the CLI's own
	// interrupt listener in charge of a foreground box.
	launchCtx := spec.Ctx
	resume := launch.resume
	var checkpoint box.SessionCheckpoint
	if spec.Ctx == nil {
		spec.Ctx = context.Background()
	}
	if resume != "" {
		checkpoint, err = box.SavedSessionCheckpoint(spec.Repo, resume)
		if err != nil {
			return 1, err
		}
	}
	g, run, checkpoint, err := box.OpenSessionCheckout(a.cfg, a.rt, spec, checkpoint)
	if err != nil {
		return 1, err
	}
	defer func() {
		if closeErr := g.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
			if code == 0 {
				code = 1
			}
		}
	}()
	if resume != "" {
		if err := g.ContinueSession(spec.Ctx); err != nil {
			if !errors.Is(err, box.ErrPendingSession) {
				return 1, err
			}
			commits, recoveryErr := a.publishStoppedSession(spec.Ctx, spec.Repo, g)
			if recoveryErr != nil {
				return 1, errors.Join(errors.New("command not started"), recoveryErr)
			}
			if spec.ForkName == "" {
				a.signSession(spec.Repo, commits)
			}
			return 1, errors.New("finished the interrupted session update. Run the command again")
		}
	}
	if err := bindSessionTasks(g, run); err != nil {
		return 1, err
	}
	before := box.SessionGitFacts(run.Repo)
	run.Ctx = launchCtx
	code, runErr := g.Run(a.cfg, a.rt, run)
	launch.started = code >= 0
	if before != nil && !spec.Quiet {
		for _, change := range before.Changes() {
			ui.Note("Private checkout · %s", change.Row(ui.SafeInline))
		}
	}
	if code < 0 && runErr != nil {
		launch.kept = checkpoint.Key
		return code, fmt.Errorf("kept the private checkout for coop shell --resume-checkout %s: %w", checkpoint.Key, runErr)
	}
	// A command that returned a nonzero status may still have produced
	// useful work. Keep its status and check publication independently.
	commits, err := a.publishStoppedSession(spec.Ctx, spec.Repo, g)
	if err == nil {
		launch.published = commits.Base != commits.Tip
		if resume != "" || g.HasSessionGitWork(before) {
			if spec.ForkName != "" {
				ui.Note("Run the next command from %s", ui.SafeInline(spec.Repo))
			}
			launch.kept = checkpoint.Key
			ui.Note("Reopen this private checkout with coop shell --resume-checkout %s", checkpoint.Key)
		} else if code == 0 && runErr == nil {
			runErr = g.CloseIdleCommand(spec.Ctx)
			if runErr != nil {
				code = 1
			}
		}
		if spec.ForkName == "" {
			a.signSession(spec.Repo, commits)
		}
		return code, runErr
	}
	if errors.Is(err, box.ErrDeclinedSession) {
		launch.kept = checkpoint.Key
		ui.Note("Declined changes remain private. Reopen with coop shell --resume-checkout %s", checkpoint.Key)
		return code, runErr
	}
	launch.pending = true
	if spec.ForkName != "" {
		ui.Note("Continue in fork %s from %s", ui.SafeInline(spec.ForkName), ui.SafeInline(spec.Repo))
	}
	var paused *forkspace.GitOperationError
	switch {
	case errors.Is(err, box.ErrSessionApproval):
		launch.kept = checkpoint.Key
		ui.Note("%s. After your decision, reopen with coop shell --resume-checkout %s", box.ErrSessionApproval, checkpoint.Key)
	case errors.Is(err, box.ErrPrivateOperation) && errors.As(err, &paused):
		launch.kept = checkpoint.Key
		ui.Note("The private %s is still in progress. Continue with coop shell --resume-checkout %s", ui.SafeInline(paused.Name), checkpoint.Key)
	default:
		if code == 0 {
			code = 1
		}
		return code, errors.Join(runErr, fmt.Errorf("kept the private checkout %s: %w", checkpoint.Key, err))
	}
	return code, runErr
}

func (a *app) publishStoppedSession(ctx context.Context, repo string, g *box.GateCheckout) (box.SessionCommits, error) {
	release, err := tasks.LockRefAuthority(a.cfg, repo)
	if err != nil {
		return box.SessionCommits{}, err
	}
	defer release()
	if err := g.PublishSession(a.withTaskCloses(ctx)); err != nil {
		return box.SessionCommits{}, err
	}
	return g.PublishedSession()
}

func bindSessionTasks(g *box.GateCheckout, run box.RunSpec) error {
	if run.TaskTools == nil {
		return nil
	}
	server, ok := run.TaskTools.(*taskmcp.Server)
	if !ok {
		return errors.New("the session task channel cannot defer completions")
	}
	write, previous, err := g.SessionTaskWriter()
	if err != nil {
		return err
	}
	pending := make([]tasks.SessionCompletion, len(previous))
	for i, data := range previous {
		if err := json.Unmarshal(data, &pending[i]); err != nil {
			return err
		}
	}
	if err := server.DeferSessionCompletion(run.Repo, g.FolderSession(), func(request tasks.SessionCompletion) error {
		data, err := json.Marshal(request)
		if err != nil {
			return err
		}
		return write(data)
	}, pending...); err != nil {
		return err
	}
	if run.ActivityKind == forkspace.ExecutionACP {
		guard, err := g.EditorTaskGuard()
		if err != nil {
			return err
		}
		return server.SynchronizeEditorTasks(guard)
	}
	return nil
}

// withTaskCloses lets a publication under ctx close the tasks it finished.
func (a *app) withTaskCloses(ctx context.Context) context.Context {
	return box.WithSessionCompletions(ctx, func(repo, tip string, queues []string, request json.RawMessage) error {
		return a.finishSessionTask(ctx, repo, tip, queues, request)
	})
}

// finishSessionTask closes a task whose commit landed. A refusal is printed
// and returned: the checkout keeps the request and its reason.
func (a *app) finishSessionTask(ctx context.Context, repo, tip string, queues []string, request json.RawMessage) error {
	var intent tasks.SessionCompletion
	if err := json.Unmarshal(request, &intent); err != nil {
		return err
	}
	earlier, err := a.closeSessionTask(ctx, repo, tip, queues, intent)
	if err != nil {
		if ctx.Err() != nil {
			return err // stopped, not refused
		}
		if passingFailure(err) {
			err = box.PassingFailure{Err: err}
		}
		ui.Warning(ui.SafeInline(intent.Instance.Ref.ID)+" stayed open", ui.SafeInline(err.Error()), "Its commit is in the project. Review the task in coop tasks.")
		return err
	}
	if earlier != "" {
		ui.Note("%s", ui.SafeInline(earlier))
	}
	return nil
}

// passingFailure reports a close that did not judge the task: another process
// or loop is at work there, or this computer failed, as with a full disk.
func passingFailure(err error) bool {
	extra := new(tasks.ExtraBindingsError)
	return errors.Is(err, tasks.ErrTaskLeased) || errors.Is(err, tasks.ErrCompletionWindowSetup) || errors.As(err, new(syscall.Errno)) ||
		errors.As(err, &extra) && (extra.Running || extra.Transient)
}

// Reopen only a queue both captured at launch and still owned by the
// project. An old approval cannot grant authority over a moved queue.
func (a *app) closeSessionTask(ctx context.Context, repo, tip string, queues []string, intent tasks.SessionCompletion) (string, error) {
	roots, _, err := sessionQueueRoots(a.cfg, repo)
	if err != nil {
		return "", err
	}
	if !slices.Contains(queues, intent.Root) || !slices.Contains(roots, intent.Root) {
		return "", errors.New("the task queue changed after launch")
	}
	release, err := tasks.PinQueues(repo, []string{intent.Root})
	if err != nil {
		return "", err
	}
	defer release()
	// A close that began runs to its end. A stop only ends the waits around it.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		earlier, err := tasks.FinishSessionCompletion(repo, intent, tip)
		if !errors.Is(err, tasks.ErrTaskLeased) || time.Now().After(deadline) {
			return earlier, err
		}
	}
}

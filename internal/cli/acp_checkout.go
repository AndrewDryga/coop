package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/acpctl"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

const editorLeaseEnv = "COOP_ACP_CHECKOUT_FD"

// The supervisor opens the checkout on the first working child, after
// admission. A connection that merely holds prompts needs no file access.
type editorSession struct {
	mu                       sync.Mutex
	spawns                   sync.RWMutex
	children                 map[*exec.Cmd]func()
	requested                atomic.Bool
	review                   string
	lastWorkspace            string
	lastRuntime              runtime.Runtime
	project, supervisor, key string
	authority                string
	fork                     *forkspace.Identity
	owner                    *box.EditorCheckout
	waitServices             func()
	initial                  *forkspace.GitFacts
	resumed                  bool
	closed                   bool
	retrySaved, stopRetries  func() // set once before the first child, see startSavedRetries
}

func (a *app) prepareEditorSession(repo, supervisor string) error {
	controller, err := box.ControllerJobFromEnvironment()
	if err != nil || controller {
		return err
	}
	authority, fork, err := forkspace.ResolveProjectBinding(repo)
	if err != nil {
		return err
	}
	var key string
	if a.acpResume != nil {
		key = a.acpResume.Checkout
	}
	use, err := projectCheckout(repo, sessionRevision(repo), key)
	if err != nil || !use {
		return err
	}
	a.editor = &editorSession{project: repo, authority: authority, fork: fork, supervisor: supervisor, key: key, resumed: key != ""}
	if a.acpResume != nil {
		a.editor.review = a.acpResume.CheckoutReview
	}
	return nil
}

func (a *app) lendEditor(ctx context.Context, cmd *exec.Cmd, env *[]string, provider string, ctrl *acpctl.Control, warm *box.CapturedEgress) (*os.File, error) {
	s := a.editor
	s.mu.Lock()
	defer s.mu.Unlock()
	if box.EditorReviewPending(s.project, s.review) {
		return nil, errACPBoxWaiting
	}
	if s.closed {
		return nil, errors.New("editor session has ended")
	}
	if s.owner == nil {
		spec := box.RunSpec{Ctx: ctx, Repo: s.project, ActivityRepo: s.project, ActivityKind: forkspace.ExecutionACP, ActivitySession: "acp-" + s.supervisor, Workdir: s.project, Cache: a.cfg.Cache}
		if id := s.fork; id != nil {
			spec.ActivityRepo, spec.ActivityKind = s.authority, forkspace.ExecutionForkACP
			spec.ForkName, spec.ForkGeneration = id.Name, string(id.Generation)
			spec.ForkOwner = forkctl.ForkContainerOwner(s.authority, id.Name, id.Generation)
		} else {
			spec.TaskTools = a.sessionTaskTools(s.project, provider, os.Getpid())
			spec.CapturedEgress = warm
		}
		if os.Getenv("COOP_DESKTOP_ACP") == "1" {
			desktopACPStep("checkout")
		}
		owner, err := box.OpenEditorCheckout(a.cfg, a.rt, spec, s.key)
		if err != nil {
			return nil, err
		}
		s.owner, s.key, s.review = owner, owner.Key(), ""
		s.lastWorkspace, s.lastRuntime = owner.Workspace(), owner.Runtime()
		if s.initial == nil {
			s.initial = box.SessionGitFacts(owner.Workspace())
		}
		if ctrl != nil {
			s.waitServices = a.listEditorServices(ctrl, owner.Workspace(), s.supervisor)
		}
	}
	f, err := s.owner.Lend()
	if err != nil {
		return nil, err
	}
	*env = append(*env, editorLeaseEnv+"="+strconv.Itoa(3+len(cmd.ExtraFiles))+","+s.key)
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	return f, nil
}

func (s *editorSession) workspace(repo string) string {
	if s == nil {
		return repo
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastWorkspace != "" {
		return s.lastWorkspace
	}
	return repo
}

func (s *editorSession) serviceSpec(spec box.RunSpec) box.RunSpec {
	if s == nil {
		return spec
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner != nil {
		return s.owner.ServiceSpec(spec)
	}
	return spec
}

// No provider can select a workspace. Consume the inherited descriptor
// before invoking even the first helper, and never forward the variable.
type editorLease struct {
	file *os.File
	key  string
}

func inheritedEditorLease() (*editorLease, error) {
	value, ok := os.LookupEnv(editorLeaseEnv)
	if !ok {
		return nil, nil
	}
	if err := os.Unsetenv(editorLeaseEnv); err != nil {
		return nil, err
	}
	index, key, ok := strings.Cut(value, ",")
	fd, err := strconv.Atoi(index)
	if !ok || err != nil || fd < 3 || len(key) != 32 || os.Getenv("COOP_ACP_INNER") == "" {
		return nil, errors.New("invalid inherited editor checkout")
	}
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "editor checkout")
	if f == nil {
		return nil, errors.New("missing inherited editor checkout")
	}
	return &editorLease{file: f, key: key}, nil
}

func (a *app) runEditorChild(spec box.RunSpec) (code int, err error) {
	if spec.Ctx == nil {
		spec.Ctx = context.Background()
	}
	if spec.OnSetupStep != nil {
		spec.OnSetupStep("verify")
	}
	g, run, err := box.AttachEditorCheckout(a.cfg, a.rt, spec, a.editorLease.key, a.editorLease.file)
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
	if err := bindSessionTasks(g, run); err != nil {
		return 1, err
	}
	return g.Run(a.cfg, a.rt, run)
}

// No access is lent after shutdown starts. On reload preserve the exact
// checkout without publishing half of a conversation's work.
func (a *app) finishEditor(cleanup error, reload bool) (key string, err error) {
	s := a.editor
	if s == nil {
		return "", cleanup
	}
	if s.stopRetries != nil {
		s.stopRetries() // it may hold another checkout, and a reload replaces this process
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return s.key, cleanup
	}
	s.closed = true
	if s.fork != nil && s.key != "" && !reload {
		ui.Note("Resume private work from %s", ui.SafeInline(s.project))
	}
	if s.waitServices != nil {
		s.waitServices()
	}
	if s.owner == nil {
		if s.key != "" && !reload {
			ui.Note("Reopen this private checkout with coop shell --resume-checkout %s", s.key)
		}
		return s.key, cleanup
	}
	key = s.key
	defer func() {
		if err != nil {
			err = fmt.Errorf("kept private editor checkout %s: %w", key, err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	g, err := s.owner.Stop(ctx, cleanup)
	if err != nil {
		return key, err
	}
	defer func() { err = errors.Join(err, g.Close()) }()
	if reload {
		return key, nil
	}
	commits, err := a.publishStoppedSession(ctx, s.project, g)
	var held *box.EditorGitHeld
	var moved *box.SessionFollowHeld
	switch {
	case errors.As(err, &held):
		ui.Note("%s. Commit the rest of the file and the session's commits follow", ui.SafeInline(held.Error()))
		return key, nil
	case errors.As(err, &moved):
		ui.Note("%s. Rebase the session's commits with coop shell --resume-checkout %s", ui.SafeInline(moved.Error()), key)
		return key, nil
	case errors.Is(err, box.ErrSessionApproval):
		ui.Note("%s. After your decision, reopen with coop shell --resume-checkout %s", box.ErrSessionApproval, key)
		return key, nil
	case errors.Is(err, box.ErrDeclinedSession):
		ui.Note("Reopen the declined changes with coop shell --resume-checkout %s", key)
		return key, nil
	case errors.Is(err, box.ErrPrivateOperation):
		ui.Note("Continue the private Git operation with coop shell --resume-checkout %s", key)
		return key, nil
	case err != nil:
		return key, err
	}
	keep := s.resumed || g.HasSessionGitWork(s.initial)
	if keep {
		ui.Note("Reopen this private checkout with coop shell --resume-checkout %s", s.key)
	}
	if s.fork == nil {
		a.signSession(s.project, commits)
		if !keep && commits.Tip == commits.Base {
			if err := g.CloseIdleCommand(ctx); err != nil {
				return key, err
			}
		}
	}
	return key, nil
}

func (a *app) editorRuntime() runtime.Runtime {
	s := a.editor
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.lastWorkspace != "" {
			return s.lastRuntime
		}
	}
	return a.rt
}

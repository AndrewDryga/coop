package sessionsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

const (
	sessionWorkspaceGitOutputLimit = 1 << 20
	sessionWorkspacePatchLimit     = 1 << 20
	sessionWorkspaceErrorLimit     = 8 << 10
)

var (
	errSessionWorkspaceDetachedHead   = errors.New("workspace HEAD is detached")
	ensureSessionGenerationLocked     = forkspace.EnsureGenerationLocked
	reserveSessionWorkspaceLocked     = forkspace.ReserveWorkspaceLocked
	removeSessionGenerationIfMatches  = forkspace.RemoveGenerationIfMatchesLocked
	removeSessionReservationIfMatches = forkspace.RemoveWorkspaceReservationIfMatchesLocked
	stageSessionWorkspaceDiscard      = forkspace.StageWorkspaceDiscardLocked
)

// sessionWorkspace is the host-owned identity captured when a remote session fork is created.
// The fields are exported so the unexported boundary remains directly JSON-marshalable.
type sessionWorkspace struct {
	Repo       string             `json:"repo"`
	Name       string             `json:"name"`
	Path       string             `json:"path"`
	Branch     string             `json:"branch"`
	BaseCommit string             `json:"base_commit"`
	ForkHead   string             `json:"fork_head"`
	Fork       forkspace.Identity `json:"fork"`
}

type sessionWorkspaceChange struct {
	Path         string `json:"path"`
	PathBytes    []byte `json:"path_bytes"`
	OldPath      string `json:"old_path,omitempty"`
	OldPathBytes []byte `json:"old_path_bytes,omitempty"`
	Status       string `json:"status"`
}

type sessionWorkspaceParentDivergence struct {
	Ahead        int  `json:"ahead"`
	Behind       int  `json:"behind"`
	BaseToFork   int  `json:"base_to_fork"`
	BaseToParent int  `json:"base_to_parent"`
	Diverged     bool `json:"diverged"`
}

type WorkspaceChanges struct {
	BaseCommit          string                           `json:"base_commit"`
	ForkHead            string                           `json:"fork_head"`
	ForkTree            string                           `json:"fork_tree"`
	AdmittedSourceTree  string                           `json:"admitted_source_tree,omitempty"`
	WorkingSourceDigest string                           `json:"working_source_digest,omitempty"`
	ParentHead          string                           `json:"parent_head"`
	Committed           []sessionWorkspaceChange         `json:"committed,omitempty"`
	Staged              []sessionWorkspaceChange         `json:"staged,omitempty"`
	Unstaged            []sessionWorkspaceChange         `json:"unstaged,omitempty"`
	Untracked           []sessionWorkspaceChange         `json:"untracked,omitempty"`
	Conflicts           []sessionWorkspaceChange         `json:"conflicts,omitempty"`
	ParentDivergence    sessionWorkspaceParentDivergence `json:"parent_divergence"`
	Patch               string                           `json:"patch,omitempty"`
	Truncated           bool                             `json:"truncated"`
	PatchDigest         string                           `json:"patch_digest,omitempty"`
	PatchBytes          int64                            `json:"patch_bytes"`
	PatchOffset         int64                            `json:"patch_offset"`
	PatchNextOffset     int64                            `json:"patch_next_offset"`
	PatchHasMore        bool                             `json:"patch_has_more"`
}

// sessionWorkspaceIdentity is the directory a discard plan or a staging area was made for. Compare
// with sameDirectory: the device is recorded for diagnosis but not compared, because a reboot
// renumbers the volume while a plan made before it still names the same directory. (A
// reflect.DeepEqual of two identities would compare it too.)
type sessionWorkspaceIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`

	_ [0]func() // not comparable with ==, which would compare the device
}

// sameDirectory is one stale-plan signal. An inode may be reused after unlink, so discard also
// requires the immutable fork generation, reservation, branch, HEAD, status and a live pinned
// handle before it mutates anything.
func (i sessionWorkspaceIdentity) sameDirectory(other sessionWorkspaceIdentity) bool {
	return i.Inode == other.Inode
}

type WorkspaceDiscardPlan struct {
	Repo              string                          `json:"repo"`
	Name              string                          `json:"name"`
	Workspace         string                          `json:"workspace"`
	WorkspaceIdentity sessionWorkspaceIdentity        `json:"workspace_identity"`
	Branch            string                          `json:"branch"`
	Head              string                          `json:"head"`
	ParentHead        string                          `json:"parent_head"`
	StatusDigest      string                          `json:"status_digest"`
	Dirty             bool                            `json:"dirty"`
	Unmerged          bool                            `json:"unmerged"`
	Running           bool                            `json:"running"`
	AcceptedDirty     bool                            `json:"accepted_dirty,omitempty"`
	AcceptedUnmerged  bool                            `json:"accepted_unmerged,omitempty"`
	Fork              *forkspace.Identity             `json:"fork,omitempty"`
	Reservation       *forkspace.WorkspaceReservation `json:"reservation,omitempty"`
}

type sessionWorkspaceLimitedWriter struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

type sessionWorkspaceWindowWriter struct {
	buf    bytes.Buffer
	digest hash.Hash
	offset int64
	limit  int64
	total  int64
}

func (w *sessionWorkspaceLimitedWriter) Write(p []byte) (int, error) {
	if w.limit < 0 {
		return 0, errors.New("negative output limit")
	}
	remaining := w.limit - w.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			_, _ = w.buf.Write(p)
		} else {
			_, _ = w.buf.Write(p[:remaining])
		}
	}
	if len(p) > remaining {
		w.truncated = true
	}
	return len(p), nil
}

func runSessionWorkspaceGit(dir string, limit int, args ...string) ([]byte, bool, error) {
	return runSessionWorkspaceGitWithEnv(dir, limit, nil, args...)
}

func runSessionWorkspaceGitWithEnv(
	dir string, limit int, env []string, args ...string,
) ([]byte, bool, error) {
	return runSessionWorkspaceGitWithEnvContext(
		context.Background(), dir, limit, env, args...,
	)
}

// runSessionWorkspaceGitRealContext asks the repository's REAL git dir — for the path queries
// (`rev-parse --git-common-dir`, `--git-path`) whose answer under the trusted view would name the
// view. Nothing executes on a path lookup; the hardening still applies.
func runSessionWorkspaceGitRealContext(
	ctx context.Context, dir string, limit int, env []string, args ...string,
) ([]byte, bool, error) {
	stdout := &sessionWorkspaceLimitedWriter{limit: limit}
	stderr := &sessionWorkspaceLimitedWriter{limit: sessionWorkspaceErrorLimit}
	cmd := forkspace.GitRefCommand(ctx, dir, args...)
	if env != nil {
		cmd.Env = env
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		if detail := strings.TrimSpace(stderr.buf.String()); detail != "" {
			return nil, false, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, detail)
		}
		return nil, false, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.buf.Bytes(), stdout.truncated, nil
}

func runSessionWorkspaceGitWithEnvContext(
	ctx context.Context, dir string, limit int, env []string, args ...string,
) ([]byte, bool, error) {
	stdout := &sessionWorkspaceLimitedWriter{limit: limit}
	stderr := &sessionWorkspaceLimitedWriter{limit: sessionWorkspaceErrorLimit}
	if env == nil {
		env = os.Environ()
	}
	var runErr error
	if len(args) > 0 && args[0] == "fsck" {
		runErr = forkspace.RunGitFsck(ctx, dir, env, stdout, stderr, args[1:]...)
	} else {
		cmd, err := forkspace.GitCommandWithEnv(ctx, dir, env, args...)
		if err != nil {
			return nil, false, err
		}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		runErr = cmd.Run()
	}
	if err := runErr; err != nil {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		detail := strings.TrimSpace(stderr.buf.String())
		if detail != "" {
			return nil, false, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, detail)
		}
		return nil, false, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.buf.Bytes(), stdout.truncated, nil
}

func sessionWorkspaceStatusContext(ctx context.Context, workspace string) ([]byte, bool, error) {
	status := &sessionWorkspaceLimitedWriter{limit: sessionWorkspaceGitOutputLimit}
	err := streamSessionWorkspaceStatus(ctx, workspace, status)
	return status.buf.Bytes(), status.truncated, err
}

func streamSessionWorkspaceStatus(ctx context.Context, workspace string, output io.Writer) error {
	command, cleanup, err := forkspace.StatusSnapshotCommand(ctx, workspace, sessionCompanionCheckoutGitEnv())
	if err != nil {
		return err
	}
	defer cleanup()
	return forkspace.RunLFSStatus(ctx, workspace, command, output, func(limit int, args ...string) ([]byte, error) {
		output, truncated, err := runSessionPrivateGitContext(ctx, workspace, limit, command.Env, args...)
		if truncated {
			return nil, errors.New("LFS status read exceeds its bound")
		}
		return output, err
	})
}

// The caller just created this private metadata and index. Passing it through
// GitCommandWithEnv would replace GIT_DIR/GIT_INDEX_FILE with the real checkout
// view and accidentally reset the agent's index during an inspection.
func runSessionPrivateGitContext(ctx context.Context, workspace string, limit int, env []string, args ...string) ([]byte, bool, error) {
	stdout := &sessionWorkspaceLimitedWriter{limit: limit}
	command := forkspace.TrustedGitCommand(ctx, workspace, env, args...)
	command.Stdout = stdout
	if err := command.Run(); err != nil {
		return nil, false, errors.Join(err, ctx.Err())
	}
	return stdout.buf.Bytes(), stdout.truncated, nil
}

func (w *sessionWorkspaceWindowWriter) Write(p []byte) (int, error) {
	if w.offset < 0 || w.limit < 0 {
		return 0, errors.New("negative output window")
	}
	if w.digest == nil {
		w.digest = sha256.New()
	}
	_, _ = w.digest.Write(p)
	start := w.total
	w.total += int64(len(p))
	windowStart := w.offset
	windowEnd := w.offset + w.limit
	chunkEnd := start + int64(len(p))
	copyStart := max(start, windowStart)
	copyEnd := min(chunkEnd, windowEnd)
	if copyStart < copyEnd {
		from := copyStart - start
		to := copyEnd - start
		_, _ = w.buf.Write(p[from:to])
	}
	return len(p), nil
}

func runSessionWorkspaceGitWindow(
	dir string,
	offset int64,
	limit int,
	base string,
) ([]byte, int64, string, bool, error) {
	if offset < 0 || limit < 1 || limit > sessionWorkspacePatchLimit {
		return nil, 0, "", false, errors.New("invalid output window")
	}
	stdout := &sessionWorkspaceWindowWriter{
		digest: sha256.New(),
		offset: offset,
		limit:  int64(limit),
	}
	if err := streamSessionTrackedPatch(context.Background(), dir, base, stdout); err != nil {
		return nil, 0, "", false, err
	}
	if offset > stdout.total {
		return nil, stdout.total, hex.EncodeToString(stdout.digest.Sum(nil)), false,
			errors.New("output window starts beyond the patch")
	}
	hasMore := offset+int64(stdout.buf.Len()) < stdout.total
	return stdout.buf.Bytes(), stdout.total,
		hex.EncodeToString(stdout.digest.Sum(nil)), hasMore, nil
}

func sessionWorkspaceGitText(dir string, limit int, args ...string) ([]byte, error) {
	return sessionWorkspaceGitTextContext(context.Background(), dir, limit, args...)
}

func sessionWorkspaceGitTextContext(ctx context.Context, dir string, limit int, args ...string) ([]byte, error) {
	out, truncated, err := runSessionWorkspaceGitWithEnvContext(ctx, dir, limit, nil, args...)
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, fmt.Errorf("git %s output exceeds %d bytes", strings.Join(args, " "), limit)
	}
	return out, nil
}

func sessionWorkspaceCommit(dir, revision string) (string, error) {
	return sessionWorkspaceCommitContext(context.Background(), dir, revision)
}

func sessionWorkspaceCommitContext(ctx context.Context, dir, revision string) (string, error) {
	if revision == "" || strings.ContainsAny(revision, "\x00\r\n") {
		return "", errors.New("invalid commit revision")
	}
	out, truncated, err := runSessionWorkspaceGitWithEnvContext(
		ctx, dir, sessionWorkspaceGitOutputLimit, nil,
		"rev-parse", "--verify", "--end-of-options", revision+"^{commit}",
	)
	if err != nil {
		return "", fmt.Errorf("resolve commit %q: %w", revision, err)
	}
	if truncated {
		return "", fmt.Errorf("resolve commit %q: output exceeds bounds", revision)
	}
	commit := strings.TrimSpace(string(out))
	if !forkspace.ValidObjectID(commit) {
		return "", fmt.Errorf("resolve commit %q: malformed identity %q", revision, commit)
	}
	return commit, nil
}

func sessionWorkspaceBranch(dir string) (string, error) {
	return sessionWorkspaceBranchContext(context.Background(), dir)
}

func sessionWorkspaceBranchContext(ctx context.Context, dir string) (string, error) {
	out, err := sessionWorkspaceGitTextContext(ctx, dir, 4<<10, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", errSessionWorkspaceDetachedHead
		}
		return "", fmt.Errorf("resolve workspace branch: %w", err)
	}
	branch, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "refs/heads/")
	if !ok || branch == "" || strings.ContainsAny(branch, "\x00\r\n") {
		return "", errors.New("workspace has no valid branch")
	}
	return branch, nil
}

// forkAllocationGuard is the atomic pre-allocation pressure check. It only ever sees a workspace
// that does not exist yet: adopting an existing one is recovery of work this worker already
// accepted, and refusing that would strand the session instead of protecting the disk.
type forkAllocationGuard interface {
	admitNewFork(repo, name string) (func(), error)
}

// ensureSessionWorkspaceForJobContext creates or adopts only the deterministic workspace bound to an
// already-persisted base. An existing path is read-only inspected: a crash-recovery retry must
// never reset, clean, or replace an ambiguous workspace it did not create.
func ensureSessionWorkspaceForJobContext(ctx context.Context, guard forkAllocationGuard, repo, generatedName, base, storeID, sessionID string, primary *primarySnapshotSource, job *workerproto.JobSpec) (sessionWorkspace, error) {
	if repo == "" || !filepath.IsAbs(repo) || !forkspace.ValidName(generatedName) || !forkspace.ValidObjectID(base) {
		return sessionWorkspace{}, errors.New("invalid session workspace binding")
	}
	if storeID == "" || sessionID == "" {
		return sessionWorkspace{}, errors.New("invalid session workspace reservation")
	}
	ws := forkspace.Workspace(repo, generatedName)
	unlock, err := forkspace.LockStateContext(ctx, repo, generatedName)
	if err != nil {
		return sessionWorkspace{}, fmt.Errorf("lock session workspace %s: %w", generatedName, err)
	}
	defer unlock()

	_, statErr := os.Lstat(ws)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !created {
		return sessionWorkspace{}, fmt.Errorf("inspect session workspace %q: %w", generatedName, statErr)
	}
	if !created {
		// A retry may hydrate submodules in an existing worktree. Prove no other
		// reservation owns this name before that first write, not after hydration.
		if err := preflightExistingSessionReservationLocked(repo, generatedName, storeID, sessionID); err != nil {
			return sessionWorkspace{}, err
		}
	}
	if created {
		// Create rollback retires generation authority before its reservation. A crash between
		// those durable steps leaves an exact old reservation but no workspace or generation for
		// name-based planning to discover. Remove only this session owner's now-unbound records
		// before minting a replacement generation, or every retry leaks another phantom owner.
		if err := removeStaleSessionWorkspaceReservationsLocked(repo, generatedName, storeID, sessionID); err != nil {
			return sessionWorkspace{}, fmt.Errorf("clean stale session workspace reservation: %w", err)
		}
	}
	if created && guard != nil {
		// Under the fork lifecycle lock and before the first byte is written, so a refusal leaves
		// nothing behind and a concurrent discard's returned space is visible to this decision.
		release, err := guard.admitNewFork(repo, generatedName)
		if err != nil {
			return sessionWorkspace{}, err
		}
		defer release()
	}
	if created {
		createdPath := ws
		var createErr error
		if primary != nil {
			createErr = createReadOnlyPrimarySnapshot(ctx, primary, repo, generatedName, ws)
		} else if job != nil && job.Source != nil && !job.RepositoryReadOnly {
			createdPath, createErr = forkspace.SetupStagedWritableContext(ctx, repo, generatedName, base)
		} else {
			createdPath, createErr = forkspace.SetupPinnedContext(ctx, repo, generatedName, base)
		}
		if createErr != nil {
			return sessionWorkspace{}, removeCreatedSessionWorkspace(ws, fmt.Errorf("create session workspace: %w", createErr))
		}
		if createdPath != ws {
			return sessionWorkspace{}, fmt.Errorf("setup fork returned unexpected workspace %q", createdPath)
		}

		if head, headErr := sessionWorkspaceCommitContext(ctx, ws, "HEAD"); headErr != nil {
			return sessionWorkspace{}, removeCreatedSessionWorkspace(ws, fmt.Errorf("verify new session workspace HEAD: %w", headErr))
		} else if head != base {
			if primary != nil {
				return sessionWorkspace{}, removeCreatedSessionWorkspace(ws, errors.New("immutable primary pin changed"))
			}
			if _, _, resetErr := runSessionWorkspaceGitWithEnvContext(
				ctx, ws, sessionWorkspaceGitOutputLimit, forkspace.CheckoutEnv(), "reset", "--hard", base,
			); resetErr != nil {
				return sessionWorkspace{}, removeCreatedSessionWorkspace(ws, fmt.Errorf("reset new session workspace to persisted base: %w", resetErr))
			}
		}
	}

	shared, materializeErr := verifyPrimarySnapshotProjection(ctx, primary, repo, ws)
	if materializeErr == nil && !shared {
		materializeErr = materializeSessionSubmodules(ctx, repo, ws, base, forkspace.ProjectLFS(repo, base))
	}
	if materializeErr != nil {
		if created {
			return sessionWorkspace{}, removeCreatedSessionWorkspace(ws, materializeErr)
		}
		return sessionWorkspace{}, materializeErr
	}
	if created && primary == nil && job != nil && job.Source != nil && !job.RepositoryReadOnly && job.Runtime != nil && job.Runtime.Compose != "" {
		if err := box.PrepareControllerServiceFiles(ctx, repo, ws, job.Runtime.Compose); err != nil {
			return sessionWorkspace{}, removeCreatedSessionWorkspace(ws, err)
		}
	}
	workspace, err := verifySessionWorkspaceContext(ctx, repo, generatedName, ws, base)
	if err != nil {
		if created {
			return sessionWorkspace{}, removeCreatedSessionWorkspace(ws, err)
		}
		return sessionWorkspace{}, fmt.Errorf("refusing to adopt existing session workspace: %w", err)
	}
	identity, err := ensureSessionGenerationLocked(repo, generatedName)
	if err != nil {
		if created {
			cause := fmt.Errorf("bind new session workspace generation: %w", err)
			// A rename may already have published a valid generation before its directory
			// sync reported failure. Preserve that anchored workspace for the persisted
			// create intent to retry; deleting it would strand the visible authority record.
			if _, present, inspectErr := forkspace.ReadGeneration(repo, generatedName); present || inspectErr != nil {
				return sessionWorkspace{}, fmt.Errorf("%w: %w", errSessionWorkspacePublicationPending, errors.Join(cause, inspectErr))
			}
			return sessionWorkspace{}, removeCreatedSessionWorkspace(ws, cause)
		}
		published, present, inspectErr := forkspace.ReadGeneration(repo, generatedName)
		if inspectErr == nil && present {
			inspectErr = forkspace.ValidateGenerationWorkspace(repo, published)
		}
		if inspectErr == nil && present {
			return sessionWorkspace{}, fmt.Errorf("%w: bind session workspace generation: %w", errSessionWorkspacePublicationPending, err)
		}
		return sessionWorkspace{}, fmt.Errorf("bind existing session workspace generation: %w", errors.Join(err, inspectErr))
	}
	workspace.Fork = identity
	reservation := forkspace.WorkspaceReservation{
		Version: forkspace.WorkspaceReservationVersion, Fork: identity, Kind: forkspace.WorkspaceReservationRemoteSession,
		OwnerStoreID: storeID, OwnerID: sessionID, CreatedAt: time.Now().UTC(),
	}
	if err := reserveSessionWorkspaceLocked(repo, reservation); err != nil {
		if created {
			cause := fmt.Errorf("reserve new session workspace: %w", err)
			// Keep the valid anchored generation and workspace whether publication is
			// definitely absent, visible-but-unsynced, or uninspectable. Beginning a second
			// authority teardown here has a fatal crash prefix: generation retirement can
			// unlink the public marker before its directory sync fails, leaving the retained
			// record unable to validate on retry. The persisted create intent can instead
			// retry reservation publication idempotently against this complete workspace.
			return sessionWorkspace{}, fmt.Errorf("%w: %w", errSessionWorkspacePublicationPending, cause)
		}
		published, present, inspectErr := forkspace.ReadWorkspaceReservation(repo, identity)
		if inspectErr == nil && present && published.MatchesSessionOwner(storeID, sessionID) {
			return sessionWorkspace{}, fmt.Errorf("%w: reserve session workspace: %w", errSessionWorkspacePublicationPending, err)
		}
		return sessionWorkspace{}, fmt.Errorf("reserve existing session workspace: %w", errors.Join(err, inspectErr))
	}
	return workspace, nil
}

var errSessionWorkspacePublicationPending = errors.New("session workspace authority publication needs replay")

func preflightExistingSessionReservationLocked(repo, name, storeID, sessionID string) error {
	identity, hasGeneration, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return err
	}
	records, problems := forkspace.WorkspaceReservations(repo)
	if len(problems) != 0 {
		return errors.Join(problems...)
	}
	for _, record := range records {
		if record.Fork.Name == name && (!hasGeneration || record.Fork != identity ||
			!record.MatchesSessionOwner(storeID, sessionID)) {
			return errors.New("existing session workspace reservation has another or unproven owner")
		}
	}
	return nil
}

func removeStaleSessionWorkspaceReservationsLocked(repo, name, storeID, sessionID string) error {
	staged, err := forkspace.StagedDiscards(repo, name)
	if err != nil {
		return err
	}
	if len(staged) != 0 {
		return fmt.Errorf("fork %s is still being discarded at %s — finish that discard before recreating its session workspace", name, staged[0])
	}
	current, present, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return err
	}
	records, problems := forkspace.WorkspaceReservations(repo)
	if len(problems) != 0 {
		return errors.Join(problems...)
	}
	for _, record := range records {
		if record.Fork.Name != name || !record.MatchesSessionOwner(storeID, sessionID) || present && record.Fork == current {
			continue
		}
		if err := removeSessionReservationIfMatches(repo, record); err != nil {
			return err
		}
	}
	return forkspace.RequireForkNameAvailable(repo, name)
}

func removeCreatedSessionWorkspace(path string, cause error) error {
	handle, info, pinErr := forkspace.Pin(path)
	if errors.Is(pinErr, os.ErrNotExist) {
		return cause
	}
	if pinErr != nil {
		return errors.Join(cause, fmt.Errorf("cannot prove ownership of new workspace %q: %w", path, pinErr))
	}
	defer handle.Close()
	if !forkspace.SamePinned(path, info) {
		return errors.Join(cause, fmt.Errorf("new workspace %q changed before cleanup", path))
	}
	if err := os.RemoveAll(path); err != nil {
		return errors.Join(cause, fmt.Errorf("remove new workspace %q: %w", path, err))
	}
	return cause
}

func verifySessionWorkspaceContext(ctx context.Context, repo, name, workspace, base string) (sessionWorkspace, error) {
	info, err := os.Lstat(workspace)
	if err != nil {
		return sessionWorkspace{}, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return sessionWorkspace{}, errors.New("workspace is not a real directory")
	}
	branch, err := sessionWorkspaceBranchContext(ctx, workspace)
	if err != nil {
		return sessionWorkspace{}, err
	}
	head, err := sessionWorkspaceCommitContext(ctx, workspace, "HEAD")
	if err != nil {
		return sessionWorkspace{}, err
	}
	if branch != name {
		return sessionWorkspace{}, fmt.Errorf("workspace branch is %q, want %q", branch, name)
	}
	if head != base {
		return sessionWorkspace{}, fmt.Errorf("workspace HEAD is %s, want persisted base %s", head, base)
	}
	status, truncated, err := sessionWorkspaceStatusContext(ctx, workspace)
	if err != nil {
		return sessionWorkspace{}, fmt.Errorf("verify workspace cleanliness: %w", err)
	}
	if truncated || len(status) != 0 {
		return sessionWorkspace{}, errors.New("workspace is not clean")
	}
	origin, originTruncated, err := runSessionWorkspaceGitWithEnvContext(
		ctx, workspace, 4<<10, nil, "remote", "get-url", "origin",
	)
	if err != nil {
		return sessionWorkspace{}, fmt.Errorf("verify workspace origin: %w", err)
	}
	if originTruncated {
		return sessionWorkspace{}, errors.New("workspace origin exceeds bounds")
	}
	if !sameRealPath(strings.TrimSpace(string(origin)), repo) {
		return sessionWorkspace{}, fmt.Errorf("workspace origin is not repository %q", repo)
	}
	return sessionWorkspace{Repo: repo, Name: name, Path: workspace, Branch: branch, BaseCommit: base, ForkHead: head}, nil
}

func sameRealPath(left, right string) bool {
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	leftReal, leftErr := filepath.EvalSymlinks(leftAbs)
	rightReal, rightErr := filepath.EvalSymlinks(rightAbs)
	if leftErr != nil || rightErr != nil {
		return filepath.Clean(leftAbs) == filepath.Clean(rightAbs)
	}
	return filepath.Clean(leftReal) == filepath.Clean(rightReal)
}

func sessionWorkspaceChangeFor(status string, path, oldPath []byte) sessionWorkspaceChange {
	change := sessionWorkspaceChange{
		Path:      string(path),
		PathBytes: append([]byte(nil), path...),
		Status:    status,
	}
	if len(oldPath) > 0 {
		change.OldPath = string(oldPath)
		change.OldPathBytes = append([]byte(nil), oldPath...)
	}
	return change
}

func appendSessionWorkspaceXY(changes *WorkspaceChanges, xy string, path, oldPath []byte) error {
	if len(xy) != 2 {
		return fmt.Errorf("malformed Git status code %q", xy)
	}
	if changes == nil {
		return nil
	}
	if xy[0] != '.' {
		changes.Staged = append(changes.Staged, sessionWorkspaceChangeFor(string(xy[0]), path, oldPath))
	}
	if xy[1] != '.' {
		changes.Unstaged = append(changes.Unstaged, sessionWorkspaceChangeFor(string(xy[1]), path, oldPath))
	}
	if xy[0] == 'U' || xy[1] == 'U' {
		changes.Conflicts = append(changes.Conflicts, sessionWorkspaceChangeFor(xy, path, oldPath))
	}
	return nil
}

func parseSessionWorkspaceStatus(raw []byte) (WorkspaceChanges, error) {
	var changes WorkspaceChanges
	records := bytes.Split(raw, []byte{0})
	for i := 0; i < len(records); i++ {
		record := records[i]
		var oldPath []byte
		if len(record) > 0 && record[0] == '2' && i+1 < len(records) {
			i++
			oldPath = records[i]
		}
		if err := parseSessionWorkspaceStatusRecord(record, oldPath, &changes); err != nil {
			return WorkspaceChanges{}, err
		}
	}
	return changes, nil
}

// A nil changes accumulator validates the record without retaining paths.
func parseSessionWorkspaceStatusRecord(record, oldPath []byte, changes *WorkspaceChanges) error {
	if len(record) == 0 {
		return nil
	}
	switch record[0] {
	case '1':
		fields := strings.SplitN(string(record), " ", 9)
		if len(fields) != 9 {
			return errors.New("malformed ordinary Git status record")
		}
		return appendSessionWorkspaceXY(changes, fields[1], []byte(fields[8]), nil)
	case '2':
		fields := strings.SplitN(string(record), " ", 10)
		if len(fields) != 10 || len(oldPath) == 0 {
			return errors.New("malformed rename Git status record")
		}
		return appendSessionWorkspaceXY(changes, fields[1], []byte(fields[9]), oldPath)
	case 'u':
		fields := strings.SplitN(string(record), " ", 11)
		if len(fields) != 11 {
			return errors.New("malformed unmerged Git status record")
		}
		if changes != nil {
			changes.Conflicts = append(changes.Conflicts, sessionWorkspaceChangeFor(fields[1], []byte(fields[10]), nil))
		}
	case '?':
		if len(record) < 3 || record[1] != ' ' {
			return errors.New("malformed untracked Git status record")
		}
		if changes != nil {
			changes.Untracked = append(changes.Untracked, sessionWorkspaceChangeFor("??", record[2:], nil))
		}
	case '!':
		// Ignored entries are not requested. Fail closed if that changes.
		return errors.New("unexpected ignored Git status record")
	default:
		return fmt.Errorf("unknown Git status record %q", record[0])
	}
	return nil
}

func parseSessionWorkspaceNameStatus(raw []byte) ([]sessionWorkspaceChange, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	records := bytes.Split(raw, []byte{0})
	changes := make([]sessionWorkspaceChange, 0, len(records)/2)
	for i := 0; i < len(records); i++ {
		if len(records[i]) == 0 {
			continue
		}
		if i+1 >= len(records) || len(records[i+1]) == 0 {
			return nil, errors.New("malformed Git name-status output")
		}
		changes = append(changes, sessionWorkspaceChangeFor(string(records[i]), records[i+1], nil))
		i++
	}
	return changes, nil
}

func sessionWorkspaceCounts(dir string, args ...string) (int, int, error) {
	out, err := sessionWorkspaceGitText(dir, 128, args...)
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("malformed Git count output %q", string(out))
	}
	left, leftErr := strconv.Atoi(fields[0])
	right, rightErr := strconv.Atoi(fields[1])
	if leftErr != nil || rightErr != nil || left < 0 || right < 0 {
		return 0, 0, fmt.Errorf("malformed Git counts %q", string(out))
	}
	return left, right, nil
}

func sessionWorkspaceCount(dir string, args ...string) (int, error) {
	out, err := sessionWorkspaceGitText(dir, 128, args...)
	if err != nil {
		return 0, err
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || count < 0 {
		return 0, fmt.Errorf("malformed Git count %q", string(out))
	}
	return count, nil
}

func inspectSessionChangesPageAtParent(
	repo string,
	workspace string,
	base string,
	parent string,
	patchOffset int64,
	patchLimit int,
) (WorkspaceChanges, error) {
	if repo == "" || workspace == "" {
		return WorkspaceChanges{}, errors.New("repository and workspace are required")
	}
	if patchOffset < 0 {
		return WorkspaceChanges{}, errors.New("patch offset must not be negative")
	}
	if patchLimit < 1 || patchLimit > sessionWorkspacePatchLimit {
		return WorkspaceChanges{}, fmt.Errorf("patch limit must be between 1 and %d bytes", sessionWorkspacePatchLimit)
	}
	baseCommit, err := sessionWorkspaceCommit(repo, base)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("resolve inspection base: %w", err)
	}
	forkHead, err := sessionWorkspaceCommit(workspace, "HEAD")
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("resolve workspace HEAD: %w", err)
	}
	if err := verifySessionSubmodules(context.Background(), workspace, forkHead); err != nil {
		return WorkspaceChanges{}, fmt.Errorf("inspect nested workspace: %w", err)
	}
	forkTree, err := sessionWorkspaceTree(workspace, forkHead)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("resolve workspace tree: %w", err)
	}
	parentHead, err := sessionWorkspaceCommit(repo, parent)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("resolve current parent: %w", err)
	}

	statusRaw, statusTruncated, err := sessionWorkspaceStatusContext(context.Background(), workspace)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("inspect workspace status: %w", err)
	}
	if statusTruncated {
		return WorkspaceChanges{}, fmt.Errorf("workspace status exceeds %d bytes", sessionWorkspaceGitOutputLimit)
	}
	changes, err := parseSessionWorkspaceStatus(statusRaw)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("parse workspace status: %w", err)
	}
	committedRaw, committedTruncated, err := runSessionWorkspaceGit(workspace, sessionWorkspaceGitOutputLimit,
		"diff", "--name-status", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", "--submodule=short", "-z", baseCommit, forkHead, "--")
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("inspect committed workspace changes: %w", err)
	}
	if committedTruncated {
		return WorkspaceChanges{}, fmt.Errorf("committed workspace changes exceed %d bytes", sessionWorkspaceGitOutputLimit)
	}
	changes.Committed, err = parseSessionWorkspaceNameStatus(committedRaw)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("parse committed workspace changes: %w", err)
	}

	patch, patchBytes, patchDigest, patchHasMore, err := runSessionWorkspaceGitWindow(
		workspace,
		patchOffset,
		patchLimit,
		baseCommit)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("inspect tracked workspace patch: %w", err)
	}
	// The parent may have advanced since this fork was cloned. Import only the exact trusted
	// parent commit into the fork object database, without updating FETCH_HEAD or any ref, so the
	// cross-repository divergence calculation does not turn a normal parent advance into "bad object".
	if err := fetchSessionParent(repo, workspace, parentHead); err != nil {
		return WorkspaceChanges{}, fmt.Errorf("read current parent for comparison: %w", err)
	}
	ahead, behind, err := sessionWorkspaceCounts(workspace, "rev-list", "--left-right", "--count", parentHead+"..."+forkHead)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("compare workspace with current parent: %w", err)
	}
	baseToFork, err := sessionWorkspaceCount(workspace, "rev-list", "--count", baseCommit+".."+forkHead)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("count workspace commits from base: %w", err)
	}
	baseToParent, err := sessionWorkspaceCount(repo, "rev-list", "--count", baseCommit+".."+parentHead)
	if err != nil {
		return WorkspaceChanges{}, fmt.Errorf("count parent commits from base: %w", err)
	}
	changes.BaseCommit = baseCommit
	changes.ForkHead = forkHead
	changes.ForkTree = forkTree
	changes.ParentHead = parentHead
	changes.ParentDivergence = sessionWorkspaceParentDivergence{
		Ahead:        behind,
		Behind:       ahead,
		BaseToFork:   baseToFork,
		BaseToParent: baseToParent,
		Diverged:     ahead > 0 && behind > 0,
	}
	changes.Patch = string(patch)
	changes.PatchDigest = patchDigest
	changes.PatchBytes = patchBytes
	changes.PatchOffset = patchOffset
	changes.PatchNextOffset = patchOffset + int64(len(patch))
	changes.PatchHasMore = patchHasMore
	changes.Truncated = patchOffset > 0 || patchHasMore
	return changes, nil
}

func sessionWorkspaceTree(dir, revision string) (string, error) {
	out, err := sessionWorkspaceGitText(
		dir, sessionWorkspaceGitOutputLimit,
		"rev-parse", "--verify", "--end-of-options", revision+"^{tree}",
	)
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(string(out))
	if !forkspace.ValidObjectID(tree) {
		return "", fmt.Errorf("malformed tree identity %q", tree)
	}
	return tree, nil
}

func sessionWorkspaceName(repo, workspace string) (string, error) {
	if repo == "" || workspace == "" {
		return "", errors.New("repository and workspace are required")
	}
	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace path: %w", err)
	}
	name := filepath.Base(absWorkspace)
	if !forkspace.ValidExistingName(name) {
		return "", fmt.Errorf("invalid session workspace path %q", workspace)
	}
	expected, err := filepath.Abs(forkspace.Workspace(repo, name))
	if err != nil || filepath.Clean(expected) != filepath.Clean(absWorkspace) {
		return "", fmt.Errorf("workspace %q is not a fork of repository %q", workspace, repo)
	}
	return name, nil
}

func sessionWorkspaceIdentityFor(info os.FileInfo) (sessionWorkspaceIdentity, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return sessionWorkspaceIdentity{}, errors.New("workspace has unsupported inode metadata")
	}
	return sessionWorkspaceIdentity{Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}, nil
}

func sessionWorkspaceStatusDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type sessionWorkspaceDiscardStatusWriter struct {
	digest hash.Hash
	dirty  bool
	rename []byte
}

func (w *sessionWorkspaceDiscardStatusWriter) Write(data []byte) (int, error) {
	if len(data) == 0 || data[len(data)-1] != 0 {
		return 0, errors.New("unterminated Git status record")
	}
	record := data[:len(data)-1]
	var err error
	switch {
	case w.rename != nil:
		err = parseSessionWorkspaceStatusRecord(w.rename, record, nil)
		w.rename = nil
	case len(record) > 0 && record[0] == '2':
		w.rename = bytes.Clone(record)
	default:
		err = parseSessionWorkspaceStatusRecord(record, nil, nil)
	}
	if err != nil {
		return 0, err
	}
	w.dirty = true
	return w.digest.Write(data)
}

func sessionWorkspaceDiscardStatus(ctx context.Context, workspace string) (string, bool, error) {
	// Hash every filtered record, including its NUL, to keep existing plans
	// comparable without retaining the workspace's file listing.
	status := &sessionWorkspaceDiscardStatusWriter{digest: sha256.New()}
	if err := streamSessionWorkspaceStatus(ctx, workspace, status); err != nil {
		return "", false, err
	}
	if status.rename != nil {
		return "", false, errors.New("malformed rename Git status record")
	}
	return hex.EncodeToString(status.digest.Sum(nil)), status.dirty, nil
}

func planSessionWorkspaceDiscardAtParent(
	repo, workspace, parent string,
	acceptDirty, acceptUnmerged bool,
) (WorkspaceDiscardPlan, error) {
	name, err := sessionWorkspaceName(repo, workspace)
	if err != nil {
		return WorkspaceDiscardPlan{}, err
	}
	generation, hasGeneration, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return WorkspaceDiscardPlan{}, fmt.Errorf("read session workspace generation: %w", err)
	}
	var plannedFork *forkspace.Identity
	var plannedReservation *forkspace.WorkspaceReservation
	if hasGeneration {
		copy := generation
		plannedFork = &copy
		reservation, reserved, reserveErr := forkspace.ReadWorkspaceReservation(repo, generation)
		if reserveErr != nil {
			return WorkspaceDiscardPlan{}, fmt.Errorf("read session workspace reservation: %w", reserveErr)
		}
		if reserved {
			copyReservation := reservation
			plannedReservation = &copyReservation
		}
	}
	handle, info, err := forkspace.Pin(workspace)
	if errors.Is(err, os.ErrNotExist) {
		// The workspace is already gone — crashed teardown, manual removal, a
		// reinstalled machine. There is nothing to inspect and nothing the dirty
		// or unmerged guards could protect, and discardSessionWorkspace already
		// treats a missing workspace as removed. Refusing to PLAN here was the
		// gap that made such sessions unremovable: the record could never reach
		// discarded, and cleanup retried into a permanent internal_error. Only
		// absence takes this path; a workspace that exists but fails inspection
		// still fails loudly, because that one may hold work.
		return WorkspaceDiscardPlan{
			Repo: repo, Name: name, Workspace: workspace,
			StatusDigest: sessionWorkspaceStatusDigest(nil), Fork: plannedFork, Reservation: plannedReservation,
		}, nil
	}
	if err != nil {
		return WorkspaceDiscardPlan{}, fmt.Errorf("pin session workspace for discard: %w", err)
	}
	defer handle.Close()
	if _, _, err := forkspace.ReadImmutablePrimarySnapshot(workspace); err != nil {
		return WorkspaceDiscardPlan{}, err
	}
	if hasGeneration {
		if err := forkspace.ValidateGenerationWorkspace(repo, generation); err != nil {
			return WorkspaceDiscardPlan{}, fmt.Errorf("validate session workspace generation: %w", err)
		}
	}
	identity, err := sessionWorkspaceIdentityFor(info)
	if err != nil {
		return WorkspaceDiscardPlan{}, err
	}
	branch, err := sessionWorkspaceBranch(workspace)
	if err != nil {
		return WorkspaceDiscardPlan{}, err
	}
	head, err := sessionWorkspaceCommit(workspace, "HEAD")
	if err != nil {
		return WorkspaceDiscardPlan{}, err
	}
	if err := verifySessionSubmodules(context.Background(), workspace, head); err != nil {
		return WorkspaceDiscardPlan{}, fmt.Errorf("nested work needs separate custody before discard: %w", err)
	}
	statusDigest, dirty, err := sessionWorkspaceDiscardStatus(context.Background(), workspace)
	if err != nil {
		return WorkspaceDiscardPlan{}, fmt.Errorf("inspect discard status: %w", err)
	}
	if !forkspace.SamePinned(workspace, info) {
		return WorkspaceDiscardPlan{}, errors.New("workspace changed while planning discard")
	}
	// "Unmerged" means committed work that is not already contained by the parent, matching
	// `coop fork rm`; a clean fork with valuable commits still requires explicit loss consent.
	parentHead, err := sessionWorkspaceCommit(repo, parent)
	if err != nil {
		return WorkspaceDiscardPlan{}, fmt.Errorf("resolve discard parent: %w", err)
	}
	unmerged, err := sessionWorkspaceUnmergedFromParent(repo, workspace, parentHead)
	if err != nil {
		return WorkspaceDiscardPlan{}, fmt.Errorf("compare workspace with discard parent: %w", err)
	}
	return WorkspaceDiscardPlan{
		Repo:              repo,
		Name:              name,
		Workspace:         workspace,
		WorkspaceIdentity: identity,
		Branch:            branch,
		Head:              head,
		ParentHead:        parentHead,
		StatusDigest:      statusDigest,
		Dirty:             dirty,
		Unmerged:          unmerged,
		Running:           forkspace.NeedsStop(repo, name),
		AcceptedDirty:     dirty && acceptDirty,
		AcceptedUnmerged:  unmerged && acceptUnmerged,
		Fork:              plannedFork,
		Reservation:       plannedReservation,
	}, nil
}

func discardSessionWorkspace(plan WorkspaceDiscardPlan) error {
	name, err := sessionWorkspaceName(plan.Repo, plan.Workspace)
	if err != nil || name != plan.Name {
		if err != nil {
			return fmt.Errorf("invalid discard plan: %w", err)
		}
		return errors.New("invalid discard plan: workspace name changed")
	}
	unlock, err := forkspace.LockState(plan.Repo, plan.Name)
	if err != nil {
		return fmt.Errorf("lock session workspace discard: %w", err)
	}
	defer unlock()
	return discardSessionWorkspaceLocked(plan)
}

type validatedSessionWorkspaceDiscard struct {
	workspacePresent bool
	handle           *os.File
	info             os.FileInfo
}

func (validated *validatedSessionWorkspaceDiscard) close() error {
	if validated == nil || validated.handle == nil {
		return nil
	}
	err := validated.handle.Close()
	validated.handle = nil
	return err
}

// validateSessionWorkspaceDiscardLocked proves the complete destructive plan without changing
// services, workspace state, or lifecycle authority. The service runs it once, under LockState,
// before any teardown, and destroys with its result.
func validateSessionWorkspaceDiscardLocked(plan WorkspaceDiscardPlan) (*validatedSessionWorkspaceDiscard, error) {
	if _, _, err := forkspace.ReadImmutablePrimarySnapshot(plan.Workspace); err != nil {
		return nil, err
	}
	name, err := sessionWorkspaceName(plan.Repo, plan.Workspace)
	if err != nil || name != plan.Name {
		if err != nil {
			return nil, fmt.Errorf("invalid discard plan: %w", err)
		}
		return nil, errors.New("invalid discard plan: workspace name changed")
	}
	if plan.Running || forkspace.NeedsStop(plan.Repo, plan.Name) {
		return nil, errors.New("refusing to discard a running or cleanup-pending workspace")
	}
	currentFork, hasGeneration, err := forkspace.ReadGeneration(plan.Repo, plan.Name)
	if err != nil {
		return nil, fmt.Errorf("read session workspace generation during discard: %w", err)
	}
	_, workspaceErr := os.Lstat(plan.Workspace)
	workspacePresent := workspaceErr == nil
	if workspaceErr != nil && !errors.Is(workspaceErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect session workspace during discard: %w", workspaceErr)
	}
	if plan.Fork == nil && plan.Reservation != nil {
		return nil, errors.New("discard plan is stale: reservation has no fork generation")
	}
	if plan.Fork == nil && hasGeneration || plan.Fork != nil && hasGeneration && *plan.Fork != currentFork {
		return nil, errors.New("discard plan is stale: fork generation changed")
	}
	var currentReservation forkspace.WorkspaceReservation
	hasReservation := false
	if plan.Fork != nil {
		currentReservation, hasReservation, err = forkspace.ReadWorkspaceReservation(plan.Repo, *plan.Fork)
		if err != nil {
			return nil, err
		}
		if plan.Reservation == nil && hasReservation ||
			plan.Reservation != nil && hasReservation && currentReservation != *plan.Reservation {
			return nil, errors.New("discard plan is stale: workspace reservation changed")
		}
	}
	if workspacePresent && (plan.Fork != nil && !hasGeneration || plan.Reservation != nil && !hasReservation) {
		return nil, errors.New("discard plan is stale: workspace lifecycle authority disappeared before its workspace")
	}
	if hasGeneration {
		if err := forkspace.RequireNoRebaseInstall(plan.Repo, currentFork); err != nil {
			return nil, err
		}
		if _, err := os.Lstat(forkspace.LandIntentPath(plan.Repo, currentFork)); err == nil {
			return nil, errors.New("refusing to discard a workspace with an interrupted fork land")
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if active, err := tasks.ForkTaskState(plan.Repo, currentFork); err != nil {
			return nil, err
		} else if active {
			return nil, errors.New("refusing to discard a session workspace that owns canonical task authority")
		}
		if err := forkspace.RequireNoForkExecutionsLocked(plan.Repo, currentFork); err != nil {
			return nil, fmt.Errorf("refusing to discard a session workspace with sandbox activity: %w", err)
		}
	}
	handle, info, err := forkspace.Pin(plan.Workspace)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if plan.Running || forkspace.NeedsStop(plan.Repo, plan.Name) {
				return nil, errors.New("refusing to discard a missing workspace with active or pending work")
			}
			return &validatedSessionWorkspaceDiscard{}, nil
		}
		return nil, fmt.Errorf("discard plan is stale: pin workspace: %w", err)
	}
	validated := &validatedSessionWorkspaceDiscard{workspacePresent: true, handle: handle, info: info}
	fail := func(err error) (*validatedSessionWorkspaceDiscard, error) {
		return nil, errors.Join(err, validated.close())
	}
	identity, err := sessionWorkspaceIdentityFor(info)
	if err != nil {
		return fail(fmt.Errorf("discard plan is stale: %w", err))
	}
	if !identity.sameDirectory(plan.WorkspaceIdentity) || !forkspace.SamePinned(plan.Workspace, info) {
		return fail(errors.New("discard plan is stale: workspace was replaced"))
	}
	branch, err := sessionWorkspaceBranch(plan.Workspace)
	if err != nil {
		return fail(fmt.Errorf("discard plan is stale: branch: %w", err))
	}
	head, err := sessionWorkspaceCommit(plan.Workspace, "HEAD")
	if err != nil {
		return fail(fmt.Errorf("discard plan is stale: HEAD: %w", err))
	}
	if err := verifySessionSubmodules(context.Background(), plan.Workspace, head); err != nil {
		return fail(fmt.Errorf("discard plan is stale: nested work changed: %w", err))
	}
	statusDigest, dirty, err := sessionWorkspaceDiscardStatus(context.Background(), plan.Workspace)
	if err != nil {
		return fail(fmt.Errorf("discard plan is stale: status: %w", err))
	}
	unmerged, err := sessionWorkspaceUnmergedFromParent(plan.Repo, plan.Workspace, plan.ParentHead)
	if err != nil {
		return fail(fmt.Errorf("discard plan is stale: compare parent: %w", err))
	}
	if branch != plan.Branch || head != plan.Head || statusDigest != plan.StatusDigest || dirty != plan.Dirty || unmerged != plan.Unmerged {
		return fail(errors.New("discard plan is stale: workspace HEAD, branch, or status changed"))
	}
	// The workspace still matches the plan, but the plan lacks a loss acknowledgement its work
	// needs. The text is one of session's fixed sentences, the only discard details the API shows.
	switch missingDirty, missingUnmerged := dirty && !plan.AcceptedDirty, unmerged && !plan.AcceptedUnmerged; {
	case missingDirty && missingUnmerged:
		return fail(errors.New(session.DiscardNeedsAcceptDirtyAndUnmerged))
	case missingDirty:
		return fail(errors.New(session.DiscardNeedsAcceptDirty))
	case missingUnmerged:
		return fail(errors.New(session.DiscardNeedsAcceptUnmerged))
	}
	if plan.Running || forkspace.NeedsStop(plan.Repo, plan.Name) {
		return fail(errors.New("refusing to discard a workspace that started running"))
	}
	if !forkspace.SamePinned(plan.Workspace, info) {
		return fail(errors.New("discard plan is stale: workspace was replaced before removal"))
	}
	return validated, nil
}

func applySessionWorkspaceDiscardLocked(plan WorkspaceDiscardPlan, validated *validatedSessionWorkspaceDiscard) error {
	if validated == nil {
		return errors.New("session workspace discard was not validated")
	}
	if !validated.workspacePresent {
		if plan.Fork != nil {
			if err := removeSessionGenerationIfMatches(plan.Repo, *plan.Fork); err != nil {
				return err
			}
		}
		if plan.Reservation != nil {
			if err := removeSessionReservationIfMatches(plan.Repo, *plan.Reservation); err != nil {
				return err
			}
		}
		return finishSessionWorkspaceDiscardLocked(plan)
	}
	if plan.Running || forkspace.NeedsStop(plan.Repo, plan.Name) {
		return errors.New("refusing to discard a workspace that started running")
	}
	if !forkspace.SamePinned(plan.Workspace, validated.info) {
		return errors.New("discard plan is stale: workspace was replaced before removal")
	}
	// Stage the proven inode out of the fork root FIRST. The rename is atomic, so a crash between
	// here and the end of the removal leaves unambiguous garbage a later pass can finish instead
	// of a half-deleted directory no plan could ever inspect again.
	if _, err := stageSessionWorkspaceDiscard(plan.Repo, plan.Name, validated.info); err != nil {
		return fmt.Errorf("discard session workspace: %w", err)
	}
	// Any services are already down: a job with a project runtime stops them before the discard,
	// and other jobs never start them. So this only drops the fork's review ref and prunes an empty
	// fork root.
	if err := forkspace.Destroy(plan.Repo, plan.Name, nil); err != nil {
		return fmt.Errorf("discard session workspace: %w", err)
	}
	if plan.Fork != nil {
		if err := removeSessionGenerationIfMatches(plan.Repo, *plan.Fork); err != nil {
			return fmt.Errorf("remove discarded session workspace generation: %w", err)
		}
	}
	if plan.Reservation != nil {
		if err := removeSessionReservationIfMatches(plan.Repo, *plan.Reservation); err != nil {
			return fmt.Errorf("remove discarded session workspace reservation: %w", err)
		}
	}
	return finishSessionWorkspaceDiscardLocked(plan)
}

// finishSessionWorkspaceDiscardLocked confirms the workspace is gone, then unlinks the fork's lock,
// which the caller still holds, as coop fork rm does: forkspace.Destroy keeps it for the caller, and
// a discarded fork's remote-<hex> name is never locked again.
func finishSessionWorkspaceDiscardLocked(plan WorkspaceDiscardPlan) error {
	if err := confirmSessionWorkspaceRemoved(plan); err != nil {
		return err
	}
	forkspace.RemoveLockLocked(plan.Repo, plan.Name)
	return nil
}

// confirmSessionWorkspaceRemoved is the receipt rule: a discard has not succeeded until this
// fork's bytes are physically gone. A removal interrupted partway leaves a staged tree behind, and
// reporting success over it is how storage accumulates with every operation claiming it cleaned up.
func confirmSessionWorkspaceRemoved(plan WorkspaceDiscardPlan) error {
	if _, err := forkspace.PurgeStagedDiscards(plan.Repo, plan.Name); err != nil {
		return fmt.Errorf("finish discarding session workspace %s: %w", plan.Name, err)
	}
	staged, err := forkspace.StagedDiscards(plan.Repo, plan.Name)
	if err != nil {
		return fmt.Errorf("confirm session workspace %s was removed: %w", plan.Name, err)
	}
	if len(staged) > 0 {
		return fmt.Errorf("session workspace %s still holds storage at %s", plan.Name, staged[0])
	}
	if _, err := os.Lstat(plan.Workspace); err == nil {
		return fmt.Errorf("session workspace %s remains after removal", plan.Name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("confirm session workspace %s was removed: %w", plan.Name, err)
	}
	return nil
}

// discardSessionWorkspaceLocked performs the exact-plan revalidation and removal while its caller
// holds the fork lifecycle lock. Only the locking wrapper above calls it (create rollback and
// tests); executeDiscard calls the validate and apply halves itself so service teardown and
// workspace destruction share one reservation/generation window.
func discardSessionWorkspaceLocked(plan WorkspaceDiscardPlan) error {
	validated, err := validateSessionWorkspaceDiscardLocked(plan)
	if err != nil {
		return err
	}
	defer validated.close()
	return applySessionWorkspaceDiscardLocked(plan, validated)
}

func fetchSessionParent(repo, workspace, commit string) error {
	err := forkspace.GitFetchPinnedContext(context.Background(), repo, workspace, commit)
	if err != nil && len(err.Error()) > sessionWorkspaceErrorLimit {
		return errors.New("could not fetch the selected parent commit (Git error output exceeded the session limit)")
	}
	return err
}

func sessionWorkspaceUnmergedFromParent(repo, workspace, parentHead string) (bool, error) {
	if !forkspace.ValidObjectID(parentHead) {
		return false, errors.New("parent commit is invalid")
	}
	if err := fetchSessionParent(repo, workspace, parentHead); err != nil {
		return false, fmt.Errorf("fetch parent commit: %w", err)
	}
	head, err := sessionWorkspaceCommit(workspace, "HEAD")
	if err != nil {
		return false, err
	}
	cmd, err := forkspace.GitCommand(context.Background(), workspace, "merge-base", "--is-ancestor", head, parentHead)
	if err != nil {
		return false, err
	}
	err = cmd.Run()
	if err == nil {
		return false, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return true, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor: %w", err)
}

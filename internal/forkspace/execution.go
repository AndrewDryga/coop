package forkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/randid"
)

const (
	executionRecordVersion = 1
	executionRecordLimit   = 64 << 10
	executionRecordCount   = 4096
	executionRegistryV1    = "v1"
	serviceLaunchLockName  = ".service-launch.lock"
	projectLaunchLockName  = ".project-launch.lock"
	serviceStartLockInfix  = ".service-start-"
	serviceStartLockSuffix = ".lock"
	servePublishLockName   = ".serve-publish.lock"
)

// TestExecutionRegistryRootEnv is the user-state fallback a test binary must name; production
// ignores it.
const TestExecutionRegistryRootEnv = "COOP_TEST_EXECUTION_REGISTRY_ROOT"

type ExecutionKind string
type ExecutionRole string

const (
	ExecutionLocalLoop       ExecutionKind = "local-loop"
	ExecutionForkLoop        ExecutionKind = "fork-loop"
	ExecutionInteractive     ExecutionKind = "interactive"
	ExecutionACP             ExecutionKind = "acp"
	ExecutionForkInteractive ExecutionKind = "fork-interactive"
	ExecutionForkACP         ExecutionKind = "fork-acp"
	ExecutionRemoteSession   ExecutionKind = "remote-session"
	ExecutionReview          ExecutionKind = "review"
	ExecutionGate            ExecutionKind = "gate"
)

const (
	ExecutionRoleSandbox        ExecutionRole = "sandbox"
	ExecutionRoleController     ExecutionRole = "controller"
	ExecutionRoleDetachedWorker ExecutionRole = "detached-worker"
	ExecutionRoleActive         ExecutionRole = "active"
	ExecutionRoleWarm           ExecutionRole = "warm"
	ExecutionRoleProbe          ExecutionRole = "probe"
	ExecutionRoleActiveTurn     ExecutionRole = "active-turn"
)

// ExecutionTaskRef is an optional task binding carried by a supervised sandbox. QueueID and TaskID
// are durable authorities when known; local work may truthfully carry only the readable ID.
type ExecutionTaskRef struct {
	QueueID    string `json:"queue_id,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	ID         string `json:"id"`
	Assignment string `json:"assignment_id,omitempty"`
}

type ExecutionSpec struct {
	Kind      ExecutionKind
	Role      ExecutionRole
	Workspace string
	Fork      *Identity
	Task      *ExecutionTaskRef
	SourceID  string
	// ReservationOwner is required only for a remote-session sandbox. Every other fork launch
	// must observe an unreserved workspace, closing the race between session ownership and box
	// publication under the same lifecycle lock.
	ReservationOwner   string
	ReservationStoreID string
}

// ExecutionRecord is host-owned liveness evidence for one box-supervising Coop process. It lives
// outside every agent-writable workspace: normally beside fork lifecycle state, with a durable
// user-state fallback when an ordinary repository's parent is read-only. One project snapshot can
// therefore enumerate local loops, fork loops, interactive boxes, ACP, and remote-session turns.
type ExecutionRecord struct {
	Version   int               `json:"version"`
	ID        string            `json:"id"`
	Kind      ExecutionKind     `json:"kind"`
	Role      ExecutionRole     `json:"role"`
	Workspace string            `json:"workspace"`
	Fork      *Identity         `json:"fork,omitempty"`
	Task      *ExecutionTaskRef `json:"task,omitempty"`
	SourceID  string            `json:"source_id,omitempty"`
	PID       int               `json:"pid"`
	Token     string            `json:"token"`
	StartedAt time.Time         `json:"started_at"`
	registry  string
}

type ExecutionObservation struct {
	Record  ExecutionRecord
	Running bool
	Stale   bool
	Active  bool
	// Foreign is a record another operating system wrote: a pid this kernel cannot check.
	Foreign bool
	// WaitingForServices: the running box waits for the service launch lock to start its services
	// (NoteServiceLaunchWaiting).
	WaitingForServices bool
}

// Path is the file the record was read from, for a refusal that tells a person which file to remove.
func (o ExecutionObservation) Path() string {
	return filepath.Join(o.Record.registry, o.Record.ID+".json")
}

// ShortExecutionIDLength is how much of a box's ID Coop shows when no other box shares that prefix.
const ShortExecutionIDLength = 8

// ShortExecutionID is the shortest prefix of id, ShortExecutionIDLength characters or more, that no
// other box in all shares: the ID that coop stop takes and Coop's rows and refusals show.
func ShortExecutionID(id string, all []ExecutionObservation) string {
	for n := ShortExecutionIDLength; n < len(id); n++ {
		shared := false
		for _, other := range all {
			if other.Record.ID != id && strings.HasPrefix(other.Record.ID, id[:n]) {
				shared = true
				break
			}
		}
		if !shared {
			return id[:n]
		}
	}
	return id
}

// executionFolder holds the project's execution records, in its fork records folder.
const executionFolder = "executions"

func executionDir(repo string) string { return filepath.Join(StateDir(repo), executionFolder) }

// openExecutionRegistry opens the project's registry, which is in its fork records, through
// OpenStateRoot like every record.
func openExecutionRegistry(repo string, create bool) (*os.Root, error) {
	return OpenStateRoot(repo, executionFolder, create)
}

// oldExecutionDir is where builds up to v12.1.0 could keep a project's execution records when its
// own registry could not be made. Nothing writes or reads records there now; Executions reports
// anything found there, and the service-launch locks beside it are unaffected.
func oldExecutionDir(repo string) (string, error) {
	canonical := filepath.Clean(repo)
	if resolved, err := filepath.EvalSymlinks(canonical); err == nil {
		canonical = resolved
	} else if absolute, absErr := filepath.Abs(canonical); absErr == nil {
		canonical = absolute
	} else {
		return "", absErr
	}
	root, err := executionRegistryRoot()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join(root, fmt.Sprintf("%x", sum)), nil
}

// executionRegistryRoot holds the service-launch locks and every project's old execution folder.
func executionRegistryRoot() (string, error) {
	if strings.HasSuffix(filepath.Base(os.Args[0]), ".test") {
		// Falling back to HOME let tests leave tens of thousands of service-launch locks in the
		// developer's real registry, so a test binary that names no root fails instead.
		if root := os.Getenv(TestExecutionRegistryRootEnv); root != "" {
			return root, nil
		}
		return "", fmt.Errorf("a test binary must set %s (internal/testutil/teststate does); without it, tests write the real execution registry", TestExecutionRegistryRootEnv)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "coop", "executions", executionRegistryV1), nil
}

// ExecutionRegistryDirs returns every host-private execution folder a project may have, the old
// one included. Callers that expose arbitrary host mounts must protect these paths prospectively:
// whatever is in the old folder is still refused by Executions, so a box may not write it.
func ExecutionRegistryDirs(repo string) ([]string, error) {
	old, err := oldExecutionDir(repo)
	if err != nil {
		return []string{executionDir(repo)}, err
	}
	if old == executionDir(repo) {
		return []string{old}, nil
	}
	return []string{executionDir(repo), old}, nil
}

// oldExecutionRecords reports each entry of the old execution folder, by path: Coop no longer reads
// records there, and one may belong to a process still running, so none is ignored. The folder is
// left as it is; whoever reads the problem removes a record once its process is gone.
func oldExecutionRecords(repo string) []error {
	dir, err := oldExecutionDir(repo)
	if err != nil {
		return []error{err}
	}
	folder, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []error{fmt.Errorf("%s: %w", dir, err)}
	}
	entries, err := folder.ReadDir(executionRecordCount + 1)
	closeErr := folder.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return []error{errors.Join(err, closeErr)}
	}
	var problems []error
	for i, entry := range entries {
		if i == executionRecordCount {
			problems = append(problems, fmt.Errorf("%s: more than %d entries", dir, executionRecordCount))
			break
		}
		problems = append(problems, fmt.Errorf("%s: an execution record of co:op v12.1.0 or earlier, which no longer reads this folder — co:op left it unchanged; if its process is gone remove the file, otherwise stop that process or use that build to end it", filepath.Join(dir, entry.Name())))
	}
	return problems
}

func validExecutionKind(kind ExecutionKind) bool {
	switch kind {
	case ExecutionLocalLoop, ExecutionForkLoop, ExecutionInteractive, ExecutionACP, ExecutionForkInteractive,
		ExecutionForkACP, ExecutionRemoteSession, ExecutionReview, ExecutionGate:
		return true
	default:
		return false
	}
}

func validExecutionRole(role ExecutionRole) bool {
	switch role {
	case ExecutionRoleSandbox, ExecutionRoleController, ExecutionRoleDetachedWorker,
		ExecutionRoleActive, ExecutionRoleWarm, ExecutionRoleProbe, ExecutionRoleActiveTurn:
		return true
	default:
		return false
	}
}

func executionRoleActive(role ExecutionRole) bool {
	return role != ExecutionRoleWarm && role != ExecutionRoleProbe
}

func validExecutionID(id string) bool {
	if len(id) != 32 || id != strings.ToLower(id) {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func validateExecutionRecord(record ExecutionRecord) error {
	if processidentity.OldLinuxToken(record.Token) {
		return fmt.Errorf("project execution record %s names its process in a Linux format from an older co:op, which this co:op no longer reads — it is left as it is; delete it from the project's execution folder once that process is gone", record.ID)
	}
	if record.Version != executionRecordVersion || !validExecutionID(record.ID) ||
		!validExecutionKind(record.Kind) || !validExecutionRole(record.Role) || !filepath.IsAbs(record.Workspace) ||
		filepath.Clean(record.Workspace) != record.Workspace || record.PID <= 1 ||
		!StableProcToken(record.Token) || record.StartedAt.IsZero() || len(record.SourceID) > 512 {
		return errors.New("invalid project execution record")
	}
	if record.Fork != nil && (!ValidExistingName(record.Fork.Name) || !ValidGeneration(record.Fork.Generation)) {
		return errors.New("invalid fork identity in project execution record")
	}
	if record.Task != nil {
		if record.Task.ID == "" || filepath.Base(record.Task.ID) != record.Task.ID || len(record.Task.ID) > 255 {
			return errors.New("invalid task binding in project execution record")
		}
		if (record.Task.QueueID == "") != (record.Task.TaskID == "") {
			return errors.New("partial durable task binding in project execution record")
		}
		for _, id := range []string{record.Task.QueueID, record.Task.TaskID, record.Task.Assignment} {
			if id != "" && !validExecutionID(id) {
				return errors.New("invalid durable task binding in project execution record")
			}
		}
	}
	return nil
}

func decodeExecutionRecord(data []byte) (ExecutionRecord, error) {
	dec := json.NewDecoder(io.LimitReader(bytes.NewReader(data), executionRecordLimit+1))
	dec.DisallowUnknownFields()
	var record ExecutionRecord
	if err := dec.Decode(&record); err != nil {
		return ExecutionRecord{}, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return ExecutionRecord{}, errors.New("project execution record contains multiple JSON values")
		}
		return ExecutionRecord{}, err
	}
	if err := validateExecutionRecord(record); err != nil {
		return ExecutionRecord{}, err
	}
	return record, nil
}

func ensureServiceLockDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("service launch lock folder is not a real directory")
	}
	return os.Chmod(dir, 0o700)
}

func newExecutionID() string { return randid.Hex(16) }

// LockServiceLaunch coordinates the short daemon-mount boundary with running sandboxes, one
// workspace at a time. A service launch takes the exclusive lock of the workspace its bind sources
// come from while Docker opens them; every sandbox holds the shared lock of its own workspace only
// while its agent process can replace those paths. This serializes the dangerous instant, not the
// users or their independently owned service stacks.
func LockServiceLaunch(ctx context.Context, repo string, exclusive bool) (func(), error) {
	return lockLaunch(ctx, repo, serviceLaunchLockName, exclusive)
}

// LockProjectLaunch is the project-wide side of that barrier: every sandbox in the project, a fork's
// too, holds its shared side for its whole life, and an approval change that every box's mounts
// depend on takes it exclusively. It is a file apart from the main checkout's workspace lock, though
// both are keyed by the same folder: as one file, a service start in the main checkout waited for
// every fork's boxes.
func LockProjectLaunch(ctx context.Context, repo string, exclusive bool) (func(), error) {
	return lockLaunch(ctx, repo, projectLaunchLockName, exclusive)
}

// LockServiceStart serializes the starts of one Compose project (a name ComposeProjectFor gives),
// and nothing else: a start waits for another start of the same stack, never for a box. Two `compose
// up` runs of one project would otherwise recreate each other's containers. A caller that only reads
// what a start leaves (a box joining its session's services) takes the shared side.
func LockServiceStart(ctx context.Context, repo, project string, exclusive bool) (func(), error) {
	if project == "" || strings.ContainsAny(project, "/\\\x00") || project == "." || project == ".." {
		return nil, errors.New("service start lock needs a Compose project name")
	}
	return lockLaunch(ctx, repo, serviceStartLockInfix+project+serviceStartLockSuffix, exclusive)
}

// ClaimServePublish is one box's claim on a workspace's host ports, from the moment it finds them
// free until Docker has bound them. It never waits: claimed is false while another launch in the
// workspace holds the claim, and that launch's box gets the ports. Without it two boxes started
// together both find a port free, and Docker refuses to start the second.
func ClaimServePublish(repo string) (release func(), claimed bool, err error) {
	once, cancel := context.WithCancel(context.Background())
	cancel() // flockWaiting tries once before it looks at its context
	release, err = lockLaunch(once, repo, servePublishLockName, true)
	if errors.Is(err, context.Canceled) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return release, true, nil
}

func lockLaunch(ctx context.Context, repo, name string, exclusive bool) (func(), error) {
	path, err := launchLockPath(repo, name)
	if err != nil {
		return nil, err
	}
	if err := ensureServiceLockDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	recorded, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		f, info, err := openServiceLaunchLock(path, recorded)
		if err != nil {
			return nil, err
		}
		serviceLaunchLockOpened(path)
		if err := flockWaiting(ctx, f, how); err != nil {
			_ = f.Close()
			return nil, err
		}
		// The daily sweep removes a lock whose repository is gone while it holds that lock. A lock
		// taken on the file it removed guards nothing, so it is taken again on the file now there.
		if current, err := os.Lstat(path); err == nil && os.SameFile(info, current) {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

// ServiceLaunchTaken reports whether a service launch would have to wait right now. Asking holds the
// exclusive side for an instant, which anyone else's wait polls past, and says nothing about who holds it.
func ServiceLaunchTaken(repo string) (bool, error) {
	once, cancel := context.WithCancel(context.Background())
	cancel() // flockWaiting tries once before it looks at its context
	unlock, err := LockServiceLaunch(once, repo, true)
	if errors.Is(err, context.Canceled) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	unlock()
	return false, nil
}

// serviceLaunchLockOpened is a test seam between opening the lock file and locking it, where the
// sweep can remove it.
var serviceLaunchLockOpened = func(string) {}

// openServiceLaunchLock opens the lock file, making it if it is missing, and records in it which
// repository it serves, so the sweep can tell when that repository is gone. The record is a hint:
// a lock is safe however the sweep reads it, since LockServiceLaunch checks the file it locked is
// still the one there.
func openServiceLaunchLock(path, repo string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	current, pathErr := os.Lstat(path)
	stat, ok := info.Sys().(*syscall.Stat_t)
	if pathErr != nil || !ok || !info.Mode().IsRegular() || stat.Nlink != 1 || !os.SameFile(info, current) {
		_ = f.Close()
		return nil, nil, errors.New("service launch authority changed while opening")
	}
	record := []byte(repo + "\n")
	held := make([]byte, len(record)+1)
	if n, _ := f.ReadAt(held, 0); !bytes.Equal(held[:n], record) {
		if err := errors.Join(f.Truncate(0), func() error { _, err := f.WriteAt(record, 0); return err }()); err != nil {
			_ = f.Close()
			return nil, nil, err
		}
	}
	return f, info, nil
}

func flockWaiting(ctx context.Context, f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// ServiceLaunchLockPath follows the repository directory's current filesystem identity rather
// than its pathname. A moved checkout keeps the same mount barrier; a replacement at its old
// pathname cannot borrow that barrier or accidentally wait on its old executions.
func ServiceLaunchLockPath(repo string) (string, error) {
	return launchLockPath(repo, serviceLaunchLockName)
}

func launchLockPath(repo, name string) (string, error) {
	registryRoot, err := executionRegistryRoot()
	if err != nil {
		return "", err
	}
	info, err := os.Stat(repo)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("service launch repository is not a directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("service launch repository has no filesystem identity")
	}
	key := fmt.Sprintf("%x-%x", uint64(stat.Dev), uint64(stat.Ino))
	return filepath.Join(registryRoot, "service-locks", key+name), nil
}

// launchHolderFolder has one empty file for each execution whose box holds the service launch lock now,
// named by its record. A record is published before any lock is taken, so being there says nothing. A
// field in it would not do either: its supervisor rewrites the record from another process to change its
// role, which would lose the field, and a running older build refuses a record it cannot fully read,
// which stops work on forks.
const launchHolderFolder = "launch-holders"

// launchWaiterFolder is the same for each execution whose box waits for the lock before it starts its
// services, so that coop tasks watch can say its task waits.
const launchWaiterFolder = "launch-waiters"

// NoteServiceLaunchHeld says execution id now holds the lock, and returns the call that says it no longer
// does. It only tells a waiter who to name, so a failure leaves this box unnamed and changes no lock.
func NoteServiceLaunchHeld(repo, id string) func() {
	return noteExecution(repo, launchHolderFolder, id)
}

// ServiceLaunchHeldBy reports what NoteServiceLaunchHeld last said. A crashed box's note means nothing:
// callers ask only about a running record, and EndExecution removes the note with the record.
func ServiceLaunchHeldBy(repo, id string) bool { return executionNoted(repo, launchHolderFolder, id) }

// NoteServiceLaunchWaiting says execution id waits for the lock to start its services, and returns the
// call that says the wait is over. Like NoteServiceLaunchHeld it is only a hint, read beside a running
// record (ExecutionObservation.WaitingForServices).
func NoteServiceLaunchWaiting(repo, id string) func() {
	return noteExecution(repo, launchWaiterFolder, id)
}

// noteExecution leaves an empty file named by execution id in folder, and returns the call that removes it.
func noteExecution(repo, folder, id string) func() {
	if !validExecutionID(id) {
		return func() {}
	}
	err := createInStateFolder(repo, folder, func(root *os.Root) error {
		f, err := root.OpenFile(id, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}
		return f.Close()
	})
	if err != nil {
		return func() {}
	}
	return func() { forgetExecutionNote(repo, folder, id) }
}

func executionNoted(repo, folder, id string) bool {
	root, err := OpenStateRoot(repo, folder, false)
	if err != nil {
		return false
	}
	defer root.Close()
	_, err = root.Lstat(id)
	return err == nil
}

func forgetExecutionNote(repo, folder, id string) {
	root, err := OpenStateRoot(repo, folder, false)
	if err != nil {
		return
	}
	_ = root.Remove(id)
	_ = root.Close()
	pruneEmptyStateFolders(repo, folder)
}

// BeginExecution publishes one execution before its sandbox starts. The caller must EndExecution
// with the returned exact record; a crash leaves a stale, visibly non-running observation rather
// than making ongoing project work disappear from the unified view, until whatever removes the
// crashed launch's box ends the record too (the launch's lifeline, coop fork stop).
func BeginExecution(repo string, spec ExecutionSpec) (ExecutionRecord, error) {
	if spec.Role == "" {
		spec.Role = ExecutionRoleSandbox
	}
	if spec.Fork != nil {
		unlock, err := LockState(repo, spec.Fork.Name)
		if err != nil {
			return ExecutionRecord{}, err
		}
		defer unlock()
		if err := ValidateGenerationWorkspace(repo, *spec.Fork); err != nil {
			return ExecutionRecord{}, err
		}
		reservation, reserved, err := ReadWorkspaceReservation(repo, *spec.Fork)
		if err != nil {
			return ExecutionRecord{}, err
		}
		if spec.Kind == ExecutionRemoteSession {
			if !reserved || !reservation.MatchesSessionOwner(spec.ReservationStoreID, spec.ReservationOwner) {
				return ExecutionRecord{}, errors.New("remote-session workspace reservation is absent or belongs to another owner")
			}
		} else if reserved {
			return ExecutionRecord{}, fmt.Errorf("fork workspace is reserved by %s %s", reservation.Kind, reservation.OwnerID)
		} else if spec.ReservationOwner != "" || spec.ReservationStoreID != "" {
			return ExecutionRecord{}, errors.New("ordinary fork activity cannot claim a session reservation owner")
		}
		// One controller owns a fork loop from projection preparation through acceptance. Per-box
		// records remain independent, but a second controller could otherwise restore the first
		// controller's completed projection and execute the same task twice.
		if spec.Kind == ExecutionForkLoop &&
			(spec.Role == ExecutionRoleController || spec.Role == ExecutionRoleDetachedWorker) {
			observations, problems := Executions(repo)
			if len(problems) > 0 {
				return ExecutionRecord{}, errors.Join(append([]error{errors.New("sandbox activity registry is unreadable")}, problems...)...)
			}
			for _, observation := range observations {
				if observation.Record.Fork == nil || *observation.Record.Fork != *spec.Fork ||
					observation.Record.Kind != ExecutionForkLoop ||
					(observation.Record.Role != ExecutionRoleController && observation.Record.Role != ExecutionRoleDetachedWorker) {
					continue
				}
				state := "unverified"
				if observation.Running {
					state = "running"
				} else if observation.Stale {
					state = "cleanup-pending"
				}
				return ExecutionRecord{}, fmt.Errorf("fork %s already has %s loop controller %s", spec.Fork.Name, state, observation.Record.ID)
			}
		}
	}
	// Every record goes to the project's own registry, in Coop's private fork records, which it
	// can always make.
	registry := executionDir(repo)
	id := newExecutionID()
	token := ProcStartToken(os.Getpid())
	record := ExecutionRecord{
		Version: executionRecordVersion, ID: id, Kind: spec.Kind, Role: spec.Role,
		Workspace: filepath.Clean(spec.Workspace), Fork: spec.Fork, Task: spec.Task,
		SourceID: spec.SourceID, PID: os.Getpid(), Token: token, StartedAt: time.Now().UTC(),
		registry: registry,
	}
	if err := validateExecutionRecord(record); err != nil {
		return ExecutionRecord{}, err
	}
	body, err := json.Marshal(record)
	if err != nil {
		return ExecutionRecord{}, err
	}
	err = createInStateFolder(repo, executionFolder, func(root *os.Root) error {
		return publishExecutionRecord(root, id, append(body, '\n'))
	})
	if err != nil {
		return ExecutionRecord{}, err
	}
	return record, nil
}

// executionNewSuffix follows a record's ID in the name of the file the record is written into
// before it is published.
const executionNewSuffix = ".new"

// beforeExecutionPublished lets a test read the registry while a new record is written but not yet
// published.
var beforeExecutionPublished = func() {}

// publishExecutionRecord writes a new record whole and only then gives it its name. Anyone may
// list the registry at any moment, and a record that does not decode makes the whole registry
// unreadable to them, so the name must never hold a partly written file.
//
// It never replaces a record. The file is first created under the ID's one unpublished name, which
// only one writer can hold, and that writer renames it only while the record's name is free. Not a
// hard link: the reader refuses a record with a second name, which a link would give this one
// until its first name was removed. Not the kernel's no-replace rename either, which not every
// filesystem supports, and a box must start on all of them.
func publishExecutionRecord(root *os.Root, id string, body []byte) (err error) {
	name, unpublished := id+".json", "."+id+executionNewSuffix
	f, err := root.OpenFile(unpublished, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = root.Remove(unpublished)
		}
	}()
	if _, err = f.Write(body); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	beforeExecutionPublished()
	unlock, err := lockExecutionRegistry(root, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err = root.Lstat(name); err == nil {
		return &os.PathError{Op: "publish", Path: name, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return root.Rename(unpublished, name)
}

func readExecutionFile(root *os.Root, name string) (ExecutionRecord, error) {
	data, err := ReadRecordIn(root, name, "project execution record", executionRecordLimit)
	if err != nil {
		return ExecutionRecord{}, err
	}
	return decodeExecutionRecord(data)
}

// sameExecutionOwner compares the immutable cleanup authority. Role is deliberately mutable: a
// long-lived ACP child transitions active -> warm -> active without changing its supervising
// process, token, source, or execution ID.
func sameExecutionOwner(left, right ExecutionRecord) bool {
	left.Role = right.Role
	left.registry = ""
	right.registry = ""
	return reflect.DeepEqual(left, right)
}

// EndExecution removes only the record this exact process authority published. Replacement or
// corrupt evidence is retained for the snapshot to report; cleanup never guesses ownership from
// a filename. A host-owned role transition does not revoke the original cleanup authority.
func EndExecution(repo string, expected ExecutionRecord) error {
	if !validExecutionID(expected.ID) {
		return errors.New("invalid project execution identity")
	}
	root, err := openExecutionRegistry(repo, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	unlock, err := lockExecutionRegistry(root, syscall.LOCK_EX)
	if err != nil {
		_ = root.Close()
		return err
	}
	current, readErr := readExecutionFile(root, expected.ID+".json")
	if errors.Is(readErr, os.ErrNotExist) {
		unlock()
		return root.Close()
	}
	if readErr != nil {
		unlock()
		_ = root.Close()
		return readErr
	}
	if !sameExecutionOwner(current, expected) {
		unlock()
		_ = root.Close()
		return errors.New("project execution record changed before cleanup")
	}
	removeErr := root.Remove(expected.ID + ".json")
	unlock() // before the prune below, which may remove the folder the lock is on
	closeErr := root.Close()
	forgetExecutionNote(repo, launchHolderFolder, expected.ID)
	forgetExecutionNote(repo, launchWaiterFolder, expected.ID)
	pruneEmptyStateFolders(repo, executionFolder)
	return errors.Join(removeErr, closeErr)
}

// Executions returns valid records plus explicit per-file problems. A corrupt record never hides
// healthy siblings and never becomes an authorization input.
func Executions(repo string) ([]ExecutionObservation, []error) {
	observations, problems := executionsInRegistry(executionDir(repo))
	problems = append(problems, oldExecutionRecords(repo)...)
	for i := range observations {
		observations[i].WaitingForServices = observations[i].Running && executionNoted(repo, launchWaiterFolder, observations[i].Record.ID)
	}
	sort.Slice(observations, func(i, j int) bool {
		if observations[i].Record.StartedAt.Equal(observations[j].Record.StartedAt) {
			return observations[i].Record.ID < observations[j].Record.ID
		}
		return observations[i].Record.StartedAt.Before(observations[j].Record.StartedAt)
	})
	return observations, problems
}

// afterExecutionDirectoryRead lets a test change the registry between the directory read and the
// record reads.
var afterExecutionDirectoryRead = func() {}

// lockExecutionRegistry takes how (syscall.LOCK_SH or LOCK_EX) on the registry folder root is
// open on, through a descriptor of its own, and returns the unlock. A scan holds it shared while
// it lists and reads the records, and every change of a record holds it exclusively, so a scan
// never meets a change half done. btrfs needs this: a directory read skips a name renamed over
// after the directory was opened, and a record being removed answers for milliseconds with a file
// that has no link left, longer than ReadSettled looks again. So a scan opens the folder it reads
// only after it holds the lock. A binary from before this lock still races as it always did.
func lockExecutionRegistry(root *os.Root, how int) (func(), error) {
	dir, err := root.OpenFile(".", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fd := int(dir.Fd())
	for {
		if err = syscall.Flock(fd, how); err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("lock the project execution registry: %w", err)
	}
	return func() {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = dir.Close()
	}, nil
}

// executionRoleTemp reports whether name is the file replaceExecutionRole writes beside a record
// before renaming it into place.
func executionRoleTemp(name string) bool {
	id, suffix, ok := strings.Cut(strings.TrimPrefix(name, "."), ".role-")
	return ok && strings.HasPrefix(name, ".") && validExecutionID(id) && suffix != ""
}

// executionNewTemp reports whether name is the file publishExecutionRecord writes a new record
// into before renaming it into place.
func executionNewTemp(name string) bool {
	id, ok := strings.CutSuffix(strings.TrimPrefix(name, "."), executionNewSuffix)
	return ok && strings.HasPrefix(name, ".") && validExecutionID(id)
}

func executionsInRegistry(registry string) ([]ExecutionObservation, []error) {
	root, err := os.OpenRoot(registry)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []error{err}
	}
	defer root.Close()
	unlock, err := lockExecutionRegistry(root, syscall.LOCK_SH)
	if err != nil {
		return nil, []error{err}
	}
	defer unlock()
	dir, err := root.OpenFile(".", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, []error{err}
	}
	entries, err := dir.ReadDir(executionRecordCount + 1)
	closeErr := dir.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, []error{errors.Join(err, closeErr)}
	}
	if closeErr != nil {
		return nil, []error{closeErr}
	}
	if len(entries) > executionRecordCount {
		return nil, []error{fmt.Errorf("project execution registry exceeds %d entries", executionRecordCount)}
	}
	afterExecutionDirectoryRead()
	var observations []ExecutionObservation
	var problems []error
	for _, entry := range entries {
		// A new record's file and a role update's replacement have no authority until they are
		// renamed into place, and one a killed process left behind never gains any.
		if executionNewTemp(entry.Name()) || executionRoleTemp(entry.Name()) {
			continue
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			problems = append(problems, fmt.Errorf("%s: unsupported project execution registry entry", filepath.Join(registry, entry.Name())))
			continue
		}
		record, err := readExecutionFile(root, entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			// Removed after the directory was read, by something that does not take the registry's
			// lock (an older binary, a person). A read a moment later would not list it.
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", entry.Name(), err))
			continue
		}
		record.registry = registry
		identity := ProcessIdentityOf(record.PID, record.Token)
		observations = append(observations, ExecutionObservation{
			Record: record, Running: identity == ProcessIdentityMatch,
			Stale: OwnerProvablyDead(identity), Active: identity == ProcessIdentityMatch && executionRoleActive(record.Role),
			Foreign: identity == ProcessIdentityForeign,
		})
	}
	return observations, problems
}

// RequireNoForkExecutionsLocked is the mutation-time fence for an exact generation. The caller
// holds LockState(repo, identity.Name), the same lock BeginExecution takes before publication.
// Corrupt registry evidence blocks every fork mutation because it cannot safely prove placement.
func RequireNoForkExecutionsLocked(repo string, identity Identity) error {
	observations, problems := Executions(repo)
	if len(problems) > 0 {
		return errors.Join(append([]error{errors.New("sandbox activity registry is unreadable")}, problems...)...)
	}
	for _, observation := range observations {
		if observation.Record.Fork == nil || *observation.Record.Fork != identity {
			continue
		}
		state := ActivityUnverified
		if observation.Running {
			state = ActivityRunning
		} else if observation.Stale {
			state = ActivityCleanupPending
		}
		return &ForkActivityError{Fork: identity.Name, State: state, Role: observation.Record.Role, ID: observation.Record.ID}
	}
	return nil
}

// ForkActivityState is how a fork's registered sandbox stands: its process runs, it died and its box
// is left to clean up, or Coop cannot tell.
type ForkActivityState string

const (
	ActivityRunning        ForkActivityState = "running"
	ActivityCleanupPending ForkActivityState = "cleanup-pending"
	ActivityUnverified     ForkActivityState = "unverified"
)

// ForkActivityError is RequireNoForkExecutionsLocked's refusal. A command that stops here says it in
// plain words by State; the text below is for logs and for callers that only wrap it, and names the
// sandbox by its record.
type ForkActivityError struct {
	Fork  string
	State ForkActivityState
	Role  ExecutionRole
	ID    string
}

func (e *ForkActivityError) Error() string {
	return fmt.Sprintf("fork %s has %s %s activity %s — stop or clean that exact sandbox before changing its workspace",
		e.Fork, e.State, e.Role, e.ID)
}

// RemoveDeadExecutionsBySource removes only exact records whose supervising process is provably
// dead. Callers invoke it after successful runtime cleanup; unknown or live evidence is retained.
func RemoveDeadExecutionsBySource(repo, sourceID string) error {
	if sourceID == "" {
		return nil
	}
	observations, problems := Executions(repo)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	var errs []error
	for _, observation := range observations {
		if observation.Record.SourceID == sourceID && observation.Stale {
			errs = append(errs, EndExecution(repo, observation.Record))
		}
	}
	return errors.Join(errs...)
}

// RemoveDeadForkExecutionsLocked clears only provably-dead records for one exact generation and
// role. It is used by fork stop after both process and runtime cleanup have succeeded.
func RemoveDeadForkExecutionsLocked(repo string, identity Identity, role ExecutionRole) error {
	observations, problems := Executions(repo)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	var errs []error
	for _, observation := range observations {
		if observation.Record.Fork != nil && *observation.Record.Fork == identity &&
			(role == "" || observation.Record.Role == role) && observation.Stale {
			errs = append(errs, EndExecution(repo, observation.Record))
		}
	}
	return errors.Join(errs...)
}

// UpdateExecutionRoleBySource changes only live exact records for a logical child. It lets warm
// ACP/session sandboxes remain visible without keeping the task watcher active while parked.
func UpdateExecutionRoleBySource(repo, sourceID string, role ExecutionRole) error {
	if sourceID == "" || !validExecutionRole(role) {
		return errors.New("invalid execution role update")
	}
	observations, problems := Executions(repo)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	var matched int
	for _, observation := range observations {
		if observation.Record.SourceID != sourceID || !observation.Running {
			continue
		}
		matched++
		if err := replaceExecutionRole(repo, observation.Record, role); err != nil {
			return err
		}
	}
	if matched == 0 {
		return errors.New("live execution record is not yet available")
	}
	return nil
}

func UpdateExecutionRoleByPID(repo string, pid int, role ExecutionRole) error {
	if pid <= 1 || !validExecutionRole(role) {
		return errors.New("invalid execution process role update")
	}
	observations, problems := Executions(repo)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	for _, observation := range observations {
		if observation.Record.PID == pid && observation.Running {
			return replaceExecutionRole(repo, observation.Record, role)
		}
	}
	return errors.New("live execution process record is not yet available")
}

func replaceExecutionRole(repo string, expected ExecutionRecord, role ExecutionRole) error {
	root, err := openExecutionRegistry(repo, false)
	if err != nil {
		return err
	}
	defer root.Close()
	unlock, err := lockExecutionRegistry(root, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer unlock()
	name := expected.ID + ".json"
	current, err := readExecutionFile(root, name)
	if err != nil {
		return err
	}
	if !sameExecutionOwner(current, expected) {
		return errors.New("project execution record changed before role update")
	}
	next := current
	next.Role = role
	body, err := json.Marshal(next)
	if err != nil {
		return err
	}
	tmp := "." + expected.ID + ".role-" + fmt.Sprint(os.Getpid(), "-", time.Now().UnixNano())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	if _, err := f.Write(append(body, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

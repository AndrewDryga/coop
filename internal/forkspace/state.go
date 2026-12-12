package forkspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/fsidentity"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// The wire header stays line-oriented, so the file remains readable with `sed -n 1,4p` when an
// operator has to recover one by hand.
const (
	OwnerStateV2  = "owner-v2\n"
	GenerationTag = "generation="
)

// workerStateLimit caps a lifecycle record read. A real record is about 150 bytes.
const workerStateLimit = 4 << 10

var (
	// ErrUnsupportedWorkerStateVersion keeps a future writer's state fail-closed until that version
	// can interpret its own lifecycle contract.
	ErrUnsupportedWorkerStateVersion = errors.New("unsupported detached-worker state version")
	// ErrOldWorkerState matches an owner-v1 record, written by Coop v8.1.0 and earlier for a worker
	// that serves no fork generation. Coop no longer reads one, and never treats it as no worker.
	ErrOldWorkerState = errors.New("detached-worker record owner-v1 from Coop v8.1.0 or earlier")
	// ErrNotAStateFile matches an error that says what Coop found at a fork state file's name in place
	// of a file it wrote: a link, a named pipe, a folder, a socket, a device, or a lifecycle record
	// larger than any Coop writes. The records folder is private, but a name in it can still hold
	// anything, so reading one could wait forever or never end: the readers stay bounded and no-follow.
	ErrNotAStateFile = errors.New("not a file Coop wrote")
	// folderChecked, swapped only by tests, runs where Coop has checked a folder of the forks tree
	// and is about to work in it: the moment a box could swap that folder for a link. The work after
	// it goes through the checked folder's descriptor, which the tests prove by swapping it here.
	folderChecked = func(path string) {}
)

// SignalPID is the kill(2) the lifecycle probes and the supervisor share, as one seam so a test can
// stub liveness once for both.
var SignalPID = syscall.Kill

// PrivateStateRootEnv names a test binary's private state root, which holds service approvals
// too (box.ServiceStateRootEnv); internal/testutil/teststate sets it.
const PrivateStateRootEnv = "COOP_SERVICE_STATE_ROOT"

// PrivateStateRoot is coop's private per-user state folder, ~/.local/state/coop, which holds its
// fork records and service approvals. No box ever mounts it: box.authorityProtection refuses any
// bind that overlaps it.
func PrivateStateRoot() (string, error) {
	if strings.HasSuffix(filepath.Base(os.Args[0]), ".test") {
		if root := os.Getenv(PrivateStateRootEnv); root != "" {
			return root, nil
		}
		return "", fmt.Errorf("a test binary must set %s (internal/testutil/teststate does); without it, tests write the real fork records", PrivateStateRootEnv)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find coop's private state folder: %w", err)
	}
	return filepath.Join(home, ".local", "state", "coop"), nil
}

// forkRecordsKey names repo's record folder: the sha256 of its real path in the spelling the disk
// stores (fsidentity.StoredPath), so two spellings of one folder on a disk that ignores letter case
// share one record folder. StateDir runs for every record and StoredPath reads the folders on the
// way, so an existing folder's key is remembered for the process.
func forkRecordsKey(repo string) string {
	if key, ok := recordsKeys.Load(repo); ok {
		return key.(string)
	}
	canonical, err := fsidentity.StoredPath(repo)
	if err != nil {
		canonical = filepath.Clean(repo)
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))
	// A folder made later could be spelled otherwise, so only an existing one is remembered.
	if _, err := os.Lstat(repo); err == nil {
		recordsKeys.Store(repo, key)
	}
	return key
}

var recordsKeys sync.Map

// StateDir holds repo's fork records — lifecycle locks, pidfiles and logs, generations,
// reservations, candidates, assignments, land journals, execution records — at
// <private state>/forks/<key>. Fork workspaces stay in Home(repo). The records left <repo>-forks/.coop
// because a box whose mount holds another project's forks folder could write that project's records
// there; RequireNoOldForkRecords refuses what a build before that move left behind.
func StateDir(repo string) string {
	return recordsPath(repo)
}

// oldForkRecordsScan bounds how many entries of the old records folder are looked at; a real one
// held a few files per fork.
const oldForkRecordsScan = 4096

// RequireNoOldForkRecords refuses a project whose old records folder, <repo>-forks/.coop, still
// holds anything but lock files. Builds up to v12.1.0 moved those records into Coop's private state
// on first use and this build does not, so reading the private folder alone would show a fork whose
// generation or reservation is still there as unbound or free. The folder is left exactly as it is.
// A link or other special file at that place is never followed, and one that is not a folder holds
// nothing an older build wrote.
func RequireNoOldForkRecords(repo string) error {
	// Builds up to v12.1.0 never touched the old folder again once this project's private records
	// folder existed, so anything left there afterwards is a copy they set aside, not a record.
	if _, err := os.Lstat(recordsPath(repo)); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	old := filepath.Join(Home(repo), ".coop")
	dir, err := os.OpenFile(old, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the old fork records folder %s: %w", old, err)
	}
	defer dir.Close()
	entries, err := dir.ReadDir(oldForkRecordsScan + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read the old fork records folder %s: %w", old, err)
	}
	if len(entries) <= oldForkRecordsScan {
		onlyLocks := true
		for _, entry := range entries {
			onlyLocks = onlyLocks && entry.Type().IsRegular() &&
				(strings.HasSuffix(entry.Name(), ".lock") || entry.Name() == ".DS_Store")
		}
		if onlyLocks {
			return nil
		}
	}
	return fmt.Errorf("fork records from a Coop build up to v11.3.0 are still in %s, and Coop no longer moves them — it left them unchanged; open this project once with Coop v12.1.0, which moves them into %s, then retry; if those forks are gone, delete %s instead", old, recordsPath(repo), old)
}

func recordsPath(repo string) string {
	root, err := PrivateStateRoot()
	if err != nil {
		// A folder nothing can open; openStateDir reports err itself.
		root = filepath.Join(string(filepath.Separator), "coop-private-state-unavailable")
	}
	return filepath.Join(root, "forks", forkRecordsKey(repo))
}

func LogPath(repo, name string) string  { return filepath.Join(StateDir(repo), name+".log") }
func PidPath(repo, name string) string  { return filepath.Join(StateDir(repo), name+".pid") }
func LockPath(repo, name string) string { return filepath.Join(StateDir(repo), name+".lock") }

// EnsureStateDir creates or tightens repo's fork record folder, owner-only.
func EnsureStateDir(repo string) error {
	dir, err := openStateDir(repo)
	if err != nil {
		return err
	}
	return dir.Close()
}

// openStateDir is EnsureStateDir returning the folder open. It is made under the private state
// root through descriptors that never follow a link, and the lock, log and worker record are
// opened, renamed and removed relative to the returned handle.
func openStateDir(repo string) (*os.File, error) {
	return openForkRecords(repo, true)
}

// openForkRecords opens repo's record folder under the private state root, making it and the
// forks folder above it owner-only when create; without create a missing one is os.ErrNotExist.
func openForkRecords(repo string, create bool) (*os.File, error) {
	root, err := PrivateStateRoot()
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, err
		}
	}
	if err := RequireNoOldForkRecords(repo); err != nil {
		return nil, err
	}
	base, err := safefile.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	forks, err := openStateChild(base, filepath.Join(root, "forks"), "forks", create)
	if err != nil {
		return nil, err
	}
	defer forks.Close()
	return openStateChild(forks, recordsPath(repo), forkRecordsKey(repo), create)
}

func ensureForkHome(repo string) error {
	home := Home(repo)
	// A fork home is a direct sibling of an existing project, so its parent already exists.
	if err := os.Mkdir(home, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("fork home path %q is not a real directory", home)
	}
	folderChecked(filepath.Dir(home))
	return nil
}

// openForkHome opens repo's forks folder as a root without following a link at it, so a box that
// replaced the folder with a link cannot point a fork command at another folder. The folders above
// it, the project's own parent, may be reached through a link.
func openForkHome(repo string) (*os.Root, error) {
	home := Home(repo)
	dir, err := safefile.OpenRoot(home)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("%w; remove it if you did not make it", err)
	}
	defer dir.Close()
	// os.OpenRoot follows a link at home: it must be the folder just opened without one.
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, err
	}
	want, err := dir.Stat()
	if err == nil {
		var got os.FileInfo
		if got, err = root.Stat("."); err == nil && !os.SameFile(want, got) {
			err = fmt.Errorf("the forks folder %s changed while Coop opened it", home)
		}
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

// LockState serializes a detached start through its child's record, the child's confirmation and
// cleanup, and stop for one fork. The lock file persists, but flock ownership does not: the kernel
// releases it if a coop process crashes.
func LockState(repo, name string) (func(), error) {
	return LockStateContext(context.Background(), repo, name)
}

// LockStateContext acquires a lifecycle lock without making service shutdown
// wait forever behind another process. The ordinary command path passes a
// background context, so it blocks until the lock is free.
func LockStateContext(ctx context.Context, repo, name string) (func(), error) {
	f, err := lockStateFile(repo, name, func(f *os.File) error { return flockWaiting(ctx, f, syscall.LOCK_EX) })
	if err != nil {
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// CompanionSnapshotLockPrefix starts the name of the sessions service's companion snapshot locks,
// which it takes through LockStateContext in a records folder of its own. coop fork rm --gone leaves
// a folder holding one alone (forkLockFile).
const CompanionSnapshotLockPrefix = "companion-snapshot-"

// lockRelinkAttempts bounds how often a lock is taken again because the file it locked was unlinked
// meanwhile. Each unlink is a fork's removal or a person's coop fork rm --gone, so a second attempt
// all but always holds.
const lockRelinkAttempts = 8

// lockStateFile opens fork name's lock file and locks it. A removed fork's lock file is unlinked
// while its remover holds it (RemoveLockLocked, and coop fork rm --gone for a folder of lock files
// alone), so a command that waited on that file would then hold a lock no later command can see.
// Once locked, it checks that the path still names the file it holds, and else locks the one there
// now, which createStateFile makes again.
func lockStateFile(repo, name string, lock func(*os.File) error) (*os.File, error) {
	for range lockRelinkAttempts {
		f, err := createStateFile(repo, name+".lock", os.O_RDWR)
		if err != nil {
			return nil, err
		}
		if err := lock(f); err != nil {
			_ = f.Close()
			return nil, err
		}
		if lockStillLinked(repo, name, f) {
			return f, nil
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
	return nil, fmt.Errorf("lock fork %s: its lock file %s kept being removed while Coop waited for it", name, LockPath(repo, name))
}

// lockStillLinked says whether fork name's lock path names the file f. Only a path that is gone or
// names another file says no: one Coop cannot read keeps the lock as before this check existed.
func lockStillLinked(repo, name string, f *os.File) bool {
	held, err := f.Stat()
	if err != nil {
		return true
	}
	linked, err := os.Lstat(LockPath(repo, name))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	return err != nil || os.SameFile(held, linked)
}

// RemoveLockLocked unlinks a removed fork's lock file, which the caller still holds, then removes the
// records folder if nothing is left in it. A command waiting on the unlinked file locks the new one
// instead (lockStateFile). A landed or discarded fork's candidate history stays on purpose (see the
// fork-candidate-review-rounds KB card). Best effort: a lock file left behind is one coop fork rm
// --gone may remove later.
func RemoveLockLocked(repo, name string) {
	dir, err := openExistingStateDir(repo)
	if err != nil {
		return
	}
	// Safe while held: flock locks the file, not the name, so a command already waiting on this file
	// would end up holding a lock no later command sees; lockStateFile's re-check after the flock
	// sends it to the new file instead. A process of a build before that re-check is the residual.
	_ = unix.Unlinkat(int(dir.Fd()), name+".lock", 0)
	_ = dir.Close()
	pruneEmptyStateFolders(repo)
}

// TryLockState is used by worker-exit cleanup: if stop already owns the lifecycle lock, the
// worker must be allowed to exit rather than wait behind the command that's waiting for its exit.
func TryLockState(repo, name string) (func(), bool) {
	f, err := lockStateFile(repo, name, func(f *os.File) error {
		return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	})
	if err != nil {
		return nil, false
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true
}

// ProcessIdentity is what the kernel can prove about the process a fork's state names:
// processidentity's answer, under the names the fork lifecycle uses.
type ProcessIdentity = processidentity.State

const (
	ProcessIdentityMatch   = processidentity.Match
	ProcessIdentityUnknown = processidentity.Unknown
	ProcessIdentityForeign = processidentity.Foreign // another operating system wrote the token
)

// ProcessIdentityOf is processidentity.Inspect through this package's SignalPID and
// ReadProcStartToken, so a test that stubs them steers every lifecycle probe. Destructive guards
// retain unknown and foreign state, but status calls only a corroborated identity running.
func ProcessIdentityOf(pid int, token string) ProcessIdentity {
	return processidentity.Kernel{Signal: SignalPID, StartToken: ReadProcStartToken}.Inspect(pid, token)
}

// processAlive reports the one identity that authorizes treating a fork as running.
func processAlive(pid int, token string) bool {
	return ProcessIdentityOf(pid, token) == ProcessIdentityMatch
}

// OwnerProvablyDead is the ONE test the fork lifecycle shares for "the process this record names is
// not running any more": the kernel says its pid is gone, or that pid now belongs to a different
// process than the one recorded. A live match and — deliberately — an identity coop could not read
// or one another operating system recorded are all unproven, so every caller (stop, the merge's
// rebase recovery) fails closed on them. Identity is pid + start token or nothing: no file age, no
// elapsed time.
func OwnerProvablyDead(identity ProcessIdentity) bool { return identity.ProvesGone() }

// StateOwner reports the worker a fork's lifecycle record still names as possibly running, so a
// recovery that would disturb the fork can keep its hands off one somebody else owns. held is false
// ONLY when there is no record at all, or its worker is provably dead; a record coop cannot read and
// an identity it cannot verify both hold the fork. pid is the recorded worker (0 when unreadable).
func StateOwner(repo, name string) (pid int, held bool) {
	state, err := ReadWorkerState(repo, name)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false
	}
	if err != nil {
		return 0, true
	}
	return state.Pid, !OwnerProvablyDead(ProcessIdentityOf(state.Pid, state.Token))
}

// RunningPid returns the live pid of a detached loop for name, or 0. It deliberately preserves a
// dead or reused worker's record: that worker may have orphaned its box, and only a successful
// forkStop may discard the exact-label reap handle.
func RunningPid(repo, name string) int {
	state, err := ReadWorkerState(repo, name)
	if err != nil || !processAlive(state.Pid, state.Token) {
		return 0
	}
	return state.Pid
}

// NeedsStop is the destructive-operation guard: any lifecycle record — a live worker, a dead or
// reused one, or bytes Coop cannot read — must be resolved by `fork stop` before the worktree can be
// merged, replaced, pruned, or removed.
func NeedsStop(repo, name string) bool {
	return pathExists(PidPath(repo, name))
}

// WorkerElsewhere names the operating system that started the fork's background loop when another
// one wrote its record, as a coop in a Linux container sharing this folder with macOS does, or "".
// Such a record is neither running nor left for cleanup here: fork stop refuses it, so the fork
// listing and the task board both name that system instead.
func WorkerElsewhere(repo, name string) string {
	state, err := ReadWorkerState(repo, name)
	if err != nil || ProcessIdentityOf(state.Pid, state.Token) != ProcessIdentityForeign {
		return ""
	}
	return ProcTokenSystem(state.Token)
}

// parsePidfile reads a record's "<pid>\n<start-token>" body. pid 0 means unparseable.
func parsePidfile(s string) (int, string) {
	lines := strings.SplitN(strings.TrimSpace(s), "\n", 2)
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil {
		return 0, ""
	}
	if len(lines) == 2 {
		return pid, strings.TrimSpace(lines[1])
	}
	return pid, ""
}

// WorkerState is the one parse/validate/marshal boundary for a fork's lifecycle record: the
// detached worker's pid and start token, scoped to the fork generation it serves.
type WorkerState struct {
	Pid        int
	Token      string
	Generation Generation
}

func ParseWorkerState(raw string) (WorkerState, error) {
	first, _, _ := strings.Cut(raw, "\n")
	if first == "owner-v1" {
		return WorkerState{}, ErrOldWorkerState
	}
	if !strings.HasPrefix(raw, OwnerStateV2) {
		if strings.HasPrefix(first, "owner-") {
			return WorkerState{}, fmt.Errorf("%w %q", ErrUnsupportedWorkerStateVersion, first)
		}
		return WorkerState{}, errors.New("detached worker state is missing a supported owner header")
	}
	state := WorkerState{}
	line, body, ok := strings.Cut(strings.TrimPrefix(raw, OwnerStateV2), "\n")
	if !ok || !strings.HasPrefix(line, GenerationTag) {
		return WorkerState{}, errors.New("detached worker state is missing its fork generation")
	}
	state.Generation = Generation(strings.TrimPrefix(line, GenerationTag))
	if !ValidGeneration(state.Generation) {
		return WorkerState{}, errors.New("detached worker state has an invalid fork generation")
	}
	state.Pid, state.Token = parsePidfile(body)
	if err := state.validate(); err != nil {
		return WorkerState{}, err
	}
	return state, nil
}

func (state WorkerState) Marshal() ([]byte, error) {
	if !ValidGeneration(state.Generation) {
		return nil, errors.New("invalid fork state: malformed generation")
	}
	if err := state.validate(); err != nil {
		return nil, err
	}
	return []byte(fmt.Sprintf("%s%s%s\n%d\n%s\n", OwnerStateV2, GenerationTag, state.Generation, state.Pid, state.Token)), nil
}

// validate refuses a record that names no process identity: a pid of 1 or below, or a start token
// of no known shape. Without the token no kernel can say which process, or even which system, the
// pid was, so stop could never prove that worker gone.
func (state WorkerState) validate() error {
	if state.Pid <= 1 {
		return fmt.Errorf("invalid detached worker pid %d", state.Pid)
	}
	if !StableProcToken(state.Token) {
		return fmt.Errorf("detached worker pid %d has no stable process identity", state.Pid)
	}
	return nil
}

// ReadWorkerState reads and parses a fork's lifecycle record. A failure to read it is an
// *os.PathError, os.ErrNotExist when there is no record. Any other error means a record is there
// that Coop cannot own: ErrNotAStateFile, or bytes ParseWorkerState refuses.
func ReadWorkerState(repo, name string) (WorkerState, error) {
	path := PidPath(repo, name)
	data, err := readWorkerRecord(unix.AT_FDCWD, path, path)
	if err != nil {
		return WorkerState{}, err
	}
	return ParseWorkerState(string(data))
}

// OpenStateFile opens a file in a project's fork records for reading. A name there can hold anything,
// so the open neither follows a link nor waits on a named pipe, and anything but a regular file is refused with
// an error that matches ErrNotAStateFile and says what is there. Any other failure, a missing file included, is an *os.PathError.
func OpenStateFile(path string) (*os.File, error) {
	return openStateFile(unix.AT_FDCWD, path, path, os.O_RDONLY)
}

// openStateFile is OpenStateFile for name relative to the folder dirfd (unix.AT_FDCWD for a path),
// with path naming it in errors and flag adding the access mode and how to open it. A file opened
// with O_CREATE, whether it was just made or was already there, is set to 0600 through its
// descriptor, never by path.
func openStateFile(dirfd int, name, path string, flag int) (*os.File, error) {
	fd, err := openFileAt(dirfd, name, flag|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		// O_NOFOLLOW refuses a link with ELOOP, a folder opened to write fails with EISDIR, and
		// open(2) refuses a socket with ENXIO on Linux and EOPNOTSUPP on macOS, as it does a named
		// pipe opened to write that nobody reads with ENXIO. Lstat names what is there; if that
		// changed meanwhile, the open's error stands.
		var st unix.Stat_t
		if (errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENXIO) || errors.Is(err, unix.EOPNOTSUPP)) &&
			unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
			return nil, &notAStateFile{path, fileKind(uint32(st.Mode))}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, &notAStateFile{path, fileKind(uint32(st.Mode))}
	}
	f := os.NewFile(uintptr(fd), path)
	if flag&os.O_CREATE != 0 {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

// createStateFile opens base in repo's fork records folder through openStateDir's handle, creating
// it if it is missing. It is an owner-only regular file, or refused as OpenStateFile refuses a reader's.
// The folder is made again when a release removed it, empty, between opening and creating
// (pruneEmptyStateFolders).
func createStateFile(repo, base string, flag int) (f *os.File, err error) {
	for range stateFolderAttempts {
		var dir *os.File
		if dir, err = openStateDir(repo); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			f, err = openStateFile(int(dir.Fd()), base, filepath.Join(dir.Name(), base), flag|os.O_CREATE)
			_ = dir.Close()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
	}
	return nil, stateFolderGone(repo, err)
}

// stateFolderAttempts bounds how often a writer makes a record folder again that a release removed
// under it. Each removal needs the folder empty again, so a second attempt all but always succeeds.
const stateFolderAttempts = 3

// createInStateFolder runs create in repo's record folder sub, made if missing, and again in a new
// one when a release removed the folder, empty, before create made its file there: making a file in
// a removed folder fails with ENOENT on Linux and macOS, so nothing is ever written into one.
func createInStateFolder(repo, sub string, create func(*os.Root) error) (err error) {
	for range stateFolderAttempts {
		var root *os.Root
		if root, err = OpenStateRoot(repo, sub, true); err == nil {
			err = create(root)
			_ = root.Close()
		}
		if !stateFolderRemoved(err) {
			return err
		}
	}
	return stateFolderGone(repo, err)
}

// pruneEmptyStateFolders removes repo's record folders subs, then repo's record folder itself, each
// only when it holds nothing, so an ended execution or reservation leaves no empty folder behind.
// rmdir removes an empty folder or nothing: a record, and a lock file another process may hold,
// always stay. No one lock covers these folders (each fork's records take its own lifecycle lock, a
// plain loop's executions none), so the writers that make them retry instead
// (createInStateFolder, createStateFile, OpenStateRoot). A failure only leaves a folder behind.
func pruneEmptyStateFolders(repo string, subs ...string) {
	project, err := openExistingStateDir(repo)
	if err != nil {
		return
	}
	for _, sub := range subs {
		_ = unix.Unlinkat(int(project.Fd()), sub, unix.AT_REMOVEDIR)
	}
	_ = project.Close()
	root, err := PrivateStateRoot()
	if err != nil {
		return
	}
	base, err := safefile.OpenRoot(root)
	if err != nil {
		return
	}
	defer base.Close()
	forks, err := openStateChild(base, filepath.Join(root, "forks"), "forks", false)
	if err != nil {
		return
	}
	defer forks.Close()
	_ = unix.Unlinkat(int(forks.Fd()), forkRecordsKey(repo), unix.AT_REMOVEDIR)
}

// OpenLog opens a fork's log for a loop's output. Earlier runs' output stays, and a run that starts
// in a log that already holds some begins with a plain line saying so (LogRunStart), so coop fork
// logs can be read run by run. Writes append: a child whose start died before its record still holds
// an earlier open, and its refusal must land after a newer start's output, not over it.
func OpenLog(repo, name string) (*os.File, error) {
	f, err := createStateFile(repo, name+".log", os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err == nil && info.Size() > 0 {
		_, _ = f.WriteString("\n" + LogRunStart(name, time.Now()) + "\n") // a line only for the reader: the run goes on without it
	}
	return f, nil
}

// LogRunStart is the line that begins a new run's output in a log that already holds an earlier run's.
func LogRunStart(name string, at time.Time) string {
	return logRunStartPrefix + name + " started again at " + at.Format("2006-01-02 15:04:05") + " ──"
}

const logRunStartPrefix = "── Fork "

// IsLogRunStart reports whether line is LogRunStart's, for a reader that wants only the last run.
func IsLogRunStart(line string) bool {
	return strings.HasPrefix(line, logRunStartPrefix) && strings.Contains(line, " started again at ")
}

// RemoveLog removes a fork's log; one that is not there is no error. A fork made new starts with no
// log, so the output of an earlier fork of the same name never reads as its own.
func RemoveLog(repo, name string) error {
	dir, err := openExistingStateDir(repo)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Unlinkat(int(dir.Fd()), name+".log", 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "remove", Path: LogPath(repo, name), Err: err}
	}
	return nil
}

// notAStateFile says what Coop found at a fork state file's name. It is deliberately not an
// *os.PathError: callers tell a failed read from a file Coop cannot own by that type.
type notAStateFile struct{ path, found string }

func (e *notAStateFile) Error() string        { return e.path + " is " + e.found }
func (e *notAStateFile) Is(target error) bool { return target == ErrNotAStateFile }

// fileKind names, in plain words, the type of a file that is not a regular file from its stat mode.
func fileKind(mode uint32) string {
	switch mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return "a link"
	case unix.S_IFIFO:
		return "a named pipe"
	case unix.S_IFDIR:
		return "a folder"
	case unix.S_IFSOCK:
		return "a socket"
	case unix.S_IFCHR, unix.S_IFBLK:
		return "a device"
	default:
		return "not a regular file"
	}
}

// readWorkerRecord returns the bytes of the lifecycle record name, relative to dirfd as
// openStateFile opens it, and never more than workerStateLimit of them.
func readWorkerRecord(dirfd int, name, path string) ([]byte, error) {
	f, err := openStateFile(dirfd, name, path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, workerStateLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > workerStateLimit {
		size := int64(len(data))
		if info, err := f.Stat(); err == nil {
			size = max(size, info.Size())
		}
		return nil, &notAStateFile{path, fmt.Sprintf("%d bytes, larger than any record", size)}
	}
	return data, nil
}

// WriteWorkerState atomically replaces the record, so a reader sees either the previous complete
// record or the new one, never a truncated identity.
func WriteWorkerState(repo, name string, state WorkerState) error {
	data, err := state.Marshal()
	if err != nil {
		return err
	}
	return replaceStateFile(repo, name+".pid", data)
}

// replaceStateFile atomically replaces the file base in repo's fork records with data: it is written
// under another name, renamed into place and, on failure, removed, all through openStateDir's handle.
// The fork's lifecycle lock file, which the caller holds, keeps the records folder non-empty, so no
// release removes it (pruneEmptyStateFolders) before the file is made.
func replaceStateFile(repo, base string, data []byte) error {
	dir, err := openStateDir(repo)
	if err != nil {
		return err
	}
	defer dir.Close()
	tmp := "." + base + "-" + rand.Text()
	f, err := openStateFile(int(dir.Fd()), tmp, filepath.Join(dir.Name(), tmp), os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(int(dir.Fd()), tmp, 0) // after the rename there is nothing left to remove
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := unix.Renameat(int(dir.Fd()), tmp, int(dir.Fd()), base); err != nil {
		return &os.LinkError{Op: "rename", Old: f.Name(), New: filepath.Join(StateDir(repo), base), Err: err}
	}
	return nil
}

// WriteWorkerContinue notes, beside a detached worker's record, the command that continues its loop
// the way it was started, for coop fork stop to repeat: the stop is the one place a person learns how
// to go on, and nothing else records the run's queues or network flags. The start writes it under
// the lifecycle lock, after the record. It replaces the last start's note, and one it cannot write
// leaves no note at all, so a stop never repeats another run's command.
func WriteWorkerContinue(repo, name, command string) error {
	if !validContinue(name, command) {
		return errors.Join(fmt.Errorf("fork %s: %q is not a coop fork command", name, command), RemoveWorkerContinue(repo, name))
	}
	if err := replaceStateFile(repo, name+".continue", []byte(command+"\n")); err != nil {
		return errors.Join(err, RemoveWorkerContinue(repo, name))
	}
	return nil
}

// ReadWorkerContinue is the command WriteWorkerContinue noted for fork name's worker, or "" when there
// is none or the file holds anything else.
func ReadWorkerContinue(repo, name string) string {
	path := filepath.Join(StateDir(repo), name+".continue")
	data, err := readWorkerRecord(unix.AT_FDCWD, path, path)
	if err != nil {
		return ""
	}
	command := strings.TrimSuffix(string(data), "\n")
	if !validContinue(name, command) {
		return ""
	}
	return command
}

// checkRunSuffix ends the name of a fork's record of its last check run, <name>.checks.json.
const checkRunSuffix = ".checks.json"

// checkRunLimit bounds a check run record read. A gate's commands come from a project file of at
// most 1 MiB, and the record holds no output.
const checkRunLimit = 4 << 20

// WriteCheckRun replaces fork name's record of its last check run with data. The record lives here,
// in Coop's private state, so neither the fork's box nor the checks it ran can write it.
func WriteCheckRun(repo, name string, data []byte) error {
	return replaceStateFile(repo, name+checkRunSuffix, data)
}

// ReadCheckRun is fork name's record of its last check run; a missing one matches os.ErrNotExist.
func ReadCheckRun(repo, name string) ([]byte, error) {
	return ReadRecord(filepath.Join(StateDir(repo), name+checkRunSuffix), "fork check run", checkRunLimit)
}

// RemoveCheckRun removes that record; one that is not there is no error. A fork made new starts
// without one, so the checks of an earlier fork of the same name never read as its own.
func RemoveCheckRun(repo, name string) error {
	dir, err := openExistingStateDir(repo)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Unlinkat(int(dir.Fd()), name+checkRunSuffix, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "remove", Path: filepath.Join(StateDir(repo), name+checkRunSuffix), Err: err}
	}
	return nil
}

// RemoveWorkerContinue removes the note; one that is not there is no error.
func RemoveWorkerContinue(repo, name string) error {
	dir, err := openExistingStateDir(repo)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Unlinkat(int(dir.Fd()), name+".continue", 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "remove", Path: filepath.Join(StateDir(repo), name+".continue"), Err: err}
	}
	return nil
}

// validContinue is a note a person may be shown to paste: one line of plain text that continues this
// fork's loop.
func validContinue(name, command string) bool {
	return strings.HasPrefix(command, "coop fork "+name+" ") && !strings.ContainsFunc(command, unicode.IsControl)
}

// RemoveWorkerState deletes a fork's lifecycle record through openStateDir's handle, never by
// name. As with os.Remove, a missing record is an *os.PathError that matches os.ErrNotExist. The caller holds the lifecycle lock.
func RemoveWorkerState(repo, name string) error {
	dir, err := openStateDir(repo)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Unlinkat(int(dir.Fd()), name+".pid", 0); err != nil {
		return &os.PathError{Op: "remove", Path: PidPath(repo, name), Err: err}
	}
	return nil
}

// RemoveLeftoverRecordsLocked removes what a deleted fork leaves in the records folder that nothing
// else can use: its log, its continue note, its last check run, the record of its last isolated
// publication and the private copies its reviews kept. identity is the fork's, or the zero Identity
// for a fork that never had a generation, which has no publication record or review copies to
// remove. The caller holds the lifecycle lock.
//
// The lock file stays here: the caller unlinks it last, with RemoveLockLocked, once nothing more of the
// removal needs the lock.
func RemoveLeftoverRecordsLocked(repo, name string, identity Identity) error {
	state, err := OpenStateRoot(repo, "", false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer state.Close()
	folder, err := state.Open(".")
	if err != nil {
		return err
	}
	entries, err := folder.ReadDir(-1)
	_ = folder.Close()
	if err != nil {
		return err
	}
	// Without a valid generation the prefixes would match every fork's records.
	var prefixes []string
	if ValidGeneration(identity.Generation) {
		for _, kind := range []string{"candidate", "preview", "source"} {
			prefixes = append(prefixes, IsolatedRecordPrefix(kind, identity))
		}
	}
	var failures []error
	for _, entry := range entries {
		// The continue note only repeats a stopped worker's start command, which a removed fork has no use for.
		leftover := entry.Name() == name+".log" || entry.Name() == name+".continue" || entry.Name() == name+checkRunSuffix
		for _, prefix := range prefixes {
			leftover = leftover || strings.HasPrefix(entry.Name(), prefix)
		}
		if !leftover {
			continue
		}
		if err := state.RemoveAll(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// WritePid records a detached worker: its pid, its kernel start token, so a pid reused after a crash
// or a reboot is never mistaken for it, and the fork generation it serves. The caller holds the
// lifecycle lock. A process without a stable token is refused: stop could never prove it is the same.
func WritePid(repo, name string, pid int, generation Generation) error {
	state, err := workerStateForPID(pid, generation)
	if err != nil {
		return err
	}
	return WriteWorkerState(repo, name, state)
}

func workerStateForPID(pid int, generation Generation) (WorkerState, error) {
	token := ProcStartToken(pid)
	if !StableProcToken(token) {
		return WorkerState{}, fmt.Errorf("detached worker pid %d has no stable process identity", pid)
	}
	return WorkerState{Pid: pid, Token: token, Generation: generation}, nil
}

// ConfirmWorker is a detached worker's first act. Its parent holds the lifecycle lock from before the
// child starts until the child's record is written, so once this process holds the lock the record
// is final. It must name this exact process, pid and start token. A parent that died before writing
// it, or a stop that removed it first, leaves nothing to confirm: the child exits untouched.
func ConfirmWorker(repo, name string) (WorkerState, error) {
	unlock, err := LockState(repo, name)
	if err != nil {
		return WorkerState{}, err
	}
	defer unlock()
	recorded, err := ReadWorkerState(repo, name)
	if errors.Is(err, os.ErrNotExist) {
		return WorkerState{}, errors.New("no lifecycle record names this process")
	}
	if err != nil {
		return WorkerState{}, err
	}
	mine, err := workerStateForPID(os.Getpid(), recorded.Generation)
	if err != nil {
		return WorkerState{}, err
	}
	if recorded != mine {
		return WorkerState{}, errors.New("the lifecycle record names another process")
	}
	return recorded, nil
}

// ClearPidIfMine removes the fork's record only while it still names THIS process for generation,
// so an exiting worker never deletes a replacement that reused its numeric pid. It gives up rather
// than wait when stop holds the lock: stop is waiting for this process to exit and removes the
// record itself once the box is gone. The record it compares is the one it removes: both go
// through one openStateDir handle.
func ClearPidIfMine(repo, name string, generation Generation) {
	unlock, ok := TryLockState(repo, name)
	if !ok {
		return
	}
	defer unlock()
	dir, err := openStateDir(repo)
	if err != nil {
		return
	}
	defer dir.Close()
	data, err := readWorkerRecord(int(dir.Fd()), name+".pid", PidPath(repo, name))
	if err != nil {
		return
	}
	mine, err := workerStateForPID(os.Getpid(), generation)
	if err != nil {
		return
	}
	if expected, err := mine.Marshal(); err == nil && bytes.Equal(data, expected) {
		_ = unix.Unlinkat(int(dir.Fd()), name+".pid", 0)
	}
}

// ReadProcStartToken returns an opaque identity for pid that's fixed for the process's lifetime —
// its numeric kernel start time. A pid reused by a later process reports a different token. Empty
// means the caller cannot authorize a signal and must retain cleanup state. It is a var so a test
// can make identity unreadable.
var ReadProcStartToken = processidentity.StartToken

func ProcStartToken(pid int) string { return ReadProcStartToken(pid) }

func StableProcToken(token string) bool {
	return processidentity.Stable(token)
}

// ProcTokenSystem names where token's process runs ("Linux", "macOS", or another container or host
// for this system's token from another PID namespace), so a refusal of a foreign record can say
// where its worker can be checked.
func ProcTokenSystem(token string) string { return processidentity.Origin(token) }

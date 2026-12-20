package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

const (
	forkAssignmentIndexVersion = 1
	forkAssignmentIndexLimit   = 64 << 10
	forkAssignmentIndexCount   = 4096
)

// ForkAssignmentIndex is the immutable host-side reverse index for one assignment. Task owner
// records remain the phase authority; this record makes the assignment discoverable without
// trusting a configured queue list or anything inside the fork workspace.
type ForkAssignmentIndex struct {
	Version       int                `json:"version"`
	Fork          forkspace.Identity `json:"fork"`
	AssignmentID  string             `json:"assignment_id"`
	CanonicalRoot string             `json:"canonical_root"`
	Task          TaskInstance       `json:"task"`
	Projection    string             `json:"projection"`
	BaselineHead  string             `json:"baseline_head"`
	CreatedAt     time.Time          `json:"created_at"`
}

func forkAssignmentIndexDir(repo string, identity forkspace.Identity) string {
	return filepath.Join(forkspace.StateDir(repo), "assignments", identity.Name+"."+string(identity.Generation))
}

func validateForkAssignmentIndex(record ForkAssignmentIndex) error {
	if record.Version != forkAssignmentIndexVersion ||
		!forkspace.ValidExistingName(record.Fork.Name) || !forkspace.ValidGeneration(record.Fork.Generation) ||
		!validAssignmentID(record.AssignmentID) || !filepath.IsAbs(record.CanonicalRoot) ||
		filepath.Clean(record.CanonicalRoot) != record.CanonicalRoot || record.Task.Ref.ID == "" ||
		!durableIdentityRE.MatchString(record.Task.Ref.QueueID) ||
		!durableIdentityRE.MatchString(record.Task.Ref.TaskID) ||
		record.Task.Generation.Device == 0 || record.Task.Generation.Inode == 0 ||
		!filepath.IsAbs(record.Projection) || filepath.Clean(record.Projection) != record.Projection ||
		!validCommitID(record.BaselineHead) || record.BaselineHead == "" || record.CreatedAt.IsZero() {
		return errors.New("invalid fork assignment index")
	}
	return nil
}

// openStateRoot opens dir, a folder in repo's fork records (forkspace.StateDir), through
// forkspace.OpenStateRoot: never through a link on the way, made when create.
func openStateRoot(repo, dir string, create bool) (*os.Root, error) {
	rel, err := filepath.Rel(forkspace.StateDir(repo), dir)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%s is not in the fork state folder", dir)
	}
	return forkspace.OpenStateRoot(repo, rel, create)
}

func decodeForkAssignmentIndex(data []byte) (ForkAssignmentIndex, error) {
	var record ForkAssignmentIndex
	if err := decodeStrictTaskJSON(io.LimitReader(bytes.NewReader(data), forkAssignmentIndexLimit+1), &record, "fork assignment index"); err != nil {
		return ForkAssignmentIndex{}, err
	}
	if err := validateForkAssignmentIndex(record); err != nil {
		return ForkAssignmentIndex{}, err
	}
	return record, nil
}

// Stays bounded and no-follow, as every read of a record a box could once write.
func readForkAssignmentIndexFile(root *os.Root, name string) (ForkAssignmentIndex, error) {
	data, err := readForkRegistryFile(root, name, "fork assignment index", forkAssignmentIndexLimit)
	if err != nil {
		return ForkAssignmentIndex{}, err
	}
	return decodeForkAssignmentIndex(data)
}

// RegisterForkAssignmentIndex publishes the reverse index before canonical ownership changes.
// Existing exact contents are an idempotent crash replay; any replacement is retained and refused.
func RegisterForkAssignmentIndex(repo string, record ForkAssignmentIndex) error {
	if err := validateForkAssignmentIndex(record); err != nil {
		return err
	}
	root, err := openStateRoot(repo, forkAssignmentIndexDir(repo, record.Fork), true)
	if err != nil {
		return err
	}
	defer root.Close()
	name := record.AssignmentID + ".json"
	if current, err := readForkAssignmentIndexFile(root, name); err == nil {
		if sameForkAssignmentIndex(current, record) {
			return nil
		}
		return errors.New("fork assignment index identity collision")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return publishRegistryRecord(root, registryTemp, name, append(body, '\n'))
}

// sameForkAssignmentIndex reports whether next replays current. The queue root matches by folder:
// a queue reached through a link, such as an absolute COOP_TASKS, or in another case on a
// case-insensitive disk, is recorded in that spelling, and a resume may name it in another.
func sameForkAssignmentIndex(current, next ForkAssignmentIndex) bool {
	if !box.SameFolder(current.CanonicalRoot, next.CanonicalRoot) {
		return false
	}
	current.CanonicalRoot = next.CanonicalRoot
	return current == next
}

// IndexedForkAssignments enumerates the exact generation registry. Per-record corruption is
// reported without hiding healthy siblings; callers must fail closed before lifecycle mutation.
func IndexedForkAssignments(repo string, identity forkspace.Identity) ([]ForkAssignmentIndex, []error) {
	dir := forkAssignmentIndexDir(repo, identity)
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []error{err}
	}
	defer root.Close()
	handle, err := root.OpenFile(".", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, []error{err}
	}
	entries, readErr := handle.ReadDir(forkAssignmentIndexCount + 1)
	closeErr := handle.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, []error{errors.Join(readErr, closeErr)}
	}
	if closeErr != nil {
		return nil, []error{closeErr}
	}
	if len(entries) > forkAssignmentIndexCount {
		return nil, []error{fmt.Errorf("fork assignment registry exceeds %d entries", forkAssignmentIndexCount)}
	}
	afterRegistryDirectoryRead()
	var records []ForkAssignmentIndex
	var problems []error
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), registryTemp) {
			continue
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			problems = append(problems, fmt.Errorf("%s: unsupported fork assignment registry entry", entry.Name()))
			continue
		}
		record, err := readForkAssignmentIndexFile(root, entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			// Its task landed or was discarded after the directory was read. A read a moment later
			// would not list it.
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", entry.Name(), err))
			continue
		}
		if record.Fork != identity {
			problems = append(problems, fmt.Errorf("%s: assignment belongs to another fork generation", entry.Name()))
			continue
		}
		if entry.Name() != record.AssignmentID+".json" {
			problems = append(problems, fmt.Errorf("%s: assignment filename does not match its identity", entry.Name()))
			continue
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].AssignmentID < records[j].AssignmentID })
	return records, problems
}

// AllIndexedForkAssignments enumerates every generation-scoped reverse index. It is the project
// view's source for external --tasks queues and for assignments whose workspace or generation
// record disappeared; configured queue discovery is deliberately not required.
func AllIndexedForkAssignments(repo string) ([]ForkAssignmentIndex, []error) {
	base := filepath.Join(forkspace.StateDir(repo), "assignments")
	info, err := os.Lstat(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []error{err}
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, []error{errors.New("fork assignment registry root is not a real directory")}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, []error{err}
	}
	defer root.Close()
	handle, err := root.OpenFile(".", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, []error{err}
	}
	entries, readErr := handle.ReadDir(forkAssignmentIndexCount + 1)
	closeErr := handle.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, []error{errors.Join(readErr, closeErr)}
	}
	if closeErr != nil {
		return nil, []error{closeErr}
	}
	if len(entries) > forkAssignmentIndexCount {
		return nil, []error{fmt.Errorf("fork assignment generation registry exceeds %d entries", forkAssignmentIndexCount)}
	}
	afterRegistryDirectoryRead()
	var records []ForkAssignmentIndex
	var problems []error
	for _, entry := range entries {
		entryInfo, err := root.Lstat(entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue // removed with its last index after the directory was read
		}
		if err != nil || !entryInfo.IsDir() || entryInfo.Mode()&os.ModeSymlink != 0 {
			problems = append(problems, fmt.Errorf("%s: fork assignment generation is not a real directory", entry.Name()))
			continue
		}
		name, generationText, ok := strings.Cut(entry.Name(), ".")
		if ok {
			// Fork names may contain dots; split from the immutable generation at the right edge.
			if last := strings.LastIndexByte(entry.Name(), '.'); last > 0 {
				name, generationText = entry.Name()[:last], entry.Name()[last+1:]
			}
		}
		identity := forkspace.Identity{Name: name, Generation: forkspace.Generation(generationText)}
		if !ok || !forkspace.ValidExistingName(identity.Name) || !forkspace.ValidGeneration(identity.Generation) {
			problems = append(problems, fmt.Errorf("%s: invalid fork assignment generation identity", entry.Name()))
			continue
		}
		generationRecords, generationProblems := IndexedForkAssignments(repo, identity)
		records = append(records, generationRecords...)
		for _, problem := range generationProblems {
			problems = append(problems, fmt.Errorf("%s: %w", entry.Name(), problem))
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Fork.Name != records[j].Fork.Name {
			return records[i].Fork.Name < records[j].Fork.Name
		}
		if records[i].Fork.Generation != records[j].Fork.Generation {
			return records[i].Fork.Generation < records[j].Fork.Generation
		}
		return records[i].AssignmentID < records[j].AssignmentID
	})
	return records, problems
}

// RemoveForkAssignmentIndex removes only an exact immutable record after landing or discard.
func RemoveForkAssignmentIndex(repo string, expected ForkAssignmentIndex) error {
	root, err := openStateRoot(repo, forkAssignmentIndexDir(repo, expected.Fork), false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	name := expected.AssignmentID + ".json"
	current, err := readForkAssignmentIndexFile(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return root.Close()
	}
	if err != nil {
		return errors.Join(err, root.Close())
	}
	if current != expected {
		return errors.Join(errors.New("fork assignment index changed before removal"), root.Close())
	}
	removeErr := root.Remove(name)
	closeErr := root.Close()
	if err := errors.Join(removeErr, closeErr); err != nil {
		return err
	}
	dir := forkAssignmentIndexDir(repo, expected.Fork)
	parent, err := openStateRoot(repo, filepath.Dir(dir), false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := parent.Remove(filepath.Base(dir)); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		return err
	}
	return nil
}

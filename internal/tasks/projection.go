package tasks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/randid"
	"golang.org/x/sys/unix"
)

const (
	projectionManifestVersion = 1
	ProjectionManifestFile    = ".coop-execution.json"
	projectionMaxFiles        = 4096
	projectionMaxFileBytes    = 64 << 20
	projectionMaxTotalBytes   = 256 << 20
)

type projectionManifest struct {
	Version       int               `json:"version"`
	Task          TaskInstance      `json:"task"`
	Fork          forkspaceIdentity `json:"fork"`
	AssignmentID  string            `json:"assignment_id"`
	CanonicalRoot string            `json:"canonical_root"`
	CreatedAt     time.Time         `json:"created_at"`
}

// forkspaceIdentity mirrors the two-string wire shape without making projection validation accept
// arbitrary fields through an interface. Conversion stays explicit at the host boundary.
type forkspaceIdentity struct {
	Name       string `json:"name"`
	Generation string `json:"generation"`
}

type ProjectionResult struct {
	Item   Item
	State  string
	Digest string
	// TaskCopiesDiffer is set by a hand-back that kept the project's task.md because a person's edit
	// to it and the fork's copy cannot both stand: an unfinished task whose two files changed
	// differently, which stops the fork's next resume, or a finished one whose project file holds
	// another checklist than the fork finished, which stops the land.
	TaskCopiesDiffer *TaskCopiesDifferError
}

func boundedRegular(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || stat.Nlink != 1 {
		return nil, fmt.Errorf("%q is not a single-link regular file", path)
	}
	if info.Size() < 0 || info.Size() > projectionMaxFileBytes {
		return nil, fmt.Errorf("%q exceeds the %d-byte projection file limit", path, projectionMaxFileBytes)
	}
	return info, nil
}

func openProjectionRoot(dir string) (*os.Root, os.FileInfo, error) {
	before, err := os.Lstat(dir)
	if err != nil {
		return nil, nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("projection root %q is not a real directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		_ = root.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errors.New("projection root changed while opening")
	}
	return root, before, nil
}

// projectionRootRegular checks rel in folder before it is hashed or copied: a regular file with
// one name, within the file limit. An agent or a person may save a task file by rename while a
// fork takes or returns the task, and a lookup that races the save answers with the old file and
// no link left, so the name is looked up again (forkspace.ReadSettled). The caller's open and
// same-file check still refuse a file that changes after this.
func projectionRootRegular(folder forkspace.RecordFolder, rel string) (os.FileInfo, error) {
	var info os.FileInfo
	_, err := forkspace.ReadSettled(fmt.Sprintf("projection entry %q", rel), func() (_ []byte, err error) {
		if info, err = folder.Lstat(rel); err == nil && forkspace.NoLinkLeft(info) {
			err = forkspace.ErrRecordChanged
		}
		return nil, err
	})
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || stat.Nlink != 1 {
		return nil, fmt.Errorf("projection entry %q is not a single-link regular file", rel)
	}
	if info.Size() < 0 || info.Size() > projectionMaxFileBytes {
		return nil, fmt.Errorf("projection entry %q exceeds the %d-byte file limit", rel, projectionMaxFileBytes)
	}
	return info, nil
}

func copyProjectionRootFile(srcRoot, dstRoot *os.Root, srcRel, dstRel string, before os.FileInfo) error {
	in, err := srcRoot.OpenFile(srcRel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	after, err := in.Stat()
	if err != nil || !os.SameFile(before, after) {
		if err != nil {
			return err
		}
		return errors.New("projection source changed while opening")
	}
	out, err := dstRoot.OpenFile(dstRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, before.Mode().Perm()&0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyN(out, in, before.Size()+1)
	switch {
	case copyErr == nil:
		copyErr = fmt.Errorf("projection source %q grew while copying", srcRel)
	case errors.Is(copyErr, io.EOF):
		copyErr = nil
	}
	return errors.Join(copyErr, out.Sync(), out.Close())
}

// TaskFolderLinksRule is the one sentence that tells an agent where link-heavy scratch goes. The
// work prompt, the tasks_get description, AGENTS.md and the task README all carry it word for word.
const TaskFolderLinksRule = "A task folder cannot hold symbolic links: create virtual environments, node_modules and similar link-heavy trees under /tmp, not the task's tmp/."

// projectionSymlinkError refuses a symbolic link in a fork's copy of a task folder, which a box
// writes, and says the way on: a virtual environment under the task's tmp/ stopped a fork here with
// nothing but the link's name (2026-12-13).
func projectionSymlinkError(name string) error {
	return fmt.Errorf("task projection contains symlink %q: a task folder cannot hold symbolic links; move it outside the task folder (for example /tmp), then run the fork again", name)
}

// walkOpenedProjectionRoot keeps an open handle for every directory while descending. Unlike a
// pathname walk, an agent cannot swap a checked parent for a symlink between lstat and the child
// read: each child is resolved relative to the already-open parent inode.
func walkOpenedProjectionRoot(root *os.Root, visit func(string, *os.Root, string, os.FileInfo) error) error {
	entriesSeen := 0
	var walk func(*os.Root, string) error
	walk = func(current *os.Root, prefix string) error {
		dir, err := current.Open(".")
		if err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(projectionMaxFiles + 1)
		closeErr := dir.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return errors.Join(readErr, closeErr)
		}
		if closeErr != nil {
			return closeErr
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			entriesSeen++
			if entriesSeen > projectionMaxFiles {
				return fmt.Errorf("task projection exceeds its %d-entry limit", projectionMaxFiles)
			}
			name := entry.Name()
			if name == "." || name == ".." || filepath.Base(name) != name {
				return errors.New("task projection contains an invalid path component")
			}
			info, err := current.Lstat(name)
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return projectionSymlinkError(filepath.Join(prefix, name))
			}
			rel := name
			if prefix != "" {
				rel = filepath.Join(prefix, name)
			}
			if err := visit(rel, current, name, info); err != nil {
				if info.IsDir() && err == fs.SkipDir {
					continue
				}
				return err
			}
			if !info.IsDir() {
				continue
			}
			child, err := openSubrootNoWait(current, name)
			if err != nil {
				return err
			}
			opened, statErr := child.Stat(".")
			if statErr != nil || !opened.IsDir() || !os.SameFile(info, opened) {
				_ = child.Close()
				if statErr != nil {
					return statErr
				}
				return fmt.Errorf("projection directory %q changed while opening", rel)
			}
			walkErr := walk(child, rel)
			closeErr := child.Close()
			if err := errors.Join(walkErr, closeErr); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, "")
}

func hashOpenedProjectionTree(root *os.Root) (string, error) {
	hash := sha256.New()
	total := int64(0)
	err := walkOpenedProjectionRoot(root, func(rel string, parent *os.Root, name string, info os.FileInfo) error {
		if info.IsDir() {
			fmt.Fprintf(hash, "d\x00%s\x00", filepath.ToSlash(rel))
			return nil
		}
		before, err := projectionRootRegular(parent, name)
		if err != nil {
			return err
		}
		total += before.Size()
		if total > projectionMaxTotalBytes {
			return errors.New("task projection exceeds its bounded byte limit")
		}
		fmt.Fprintf(hash, "f\x00%s\x00%d\x00", filepath.ToSlash(rel), before.Size())
		f, err := parent.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		after, statErr := f.Stat()
		if statErr != nil || !os.SameFile(before, after) {
			_ = f.Close()
			if statErr != nil {
				return statErr
			}
			return errors.New("task projection changed while hashing")
		}
		_, copyErr := io.CopyN(hash, f, before.Size()+1)
		if copyErr == nil {
			copyErr = errors.New("task projection file grew while hashing")
		} else if errors.Is(copyErr, io.EOF) {
			copyErr = nil
		}
		if err := errors.Join(copyErr, f.Close()); err != nil {
			return err
		}
		hash.Write([]byte{0})
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func copyOpenedProjectionTree(srcRoot, dstRoot *os.Root) error {
	beforeDigest, err := hashOpenedProjectionTree(srcRoot)
	if err != nil {
		return err
	}
	if err := copyOpenedProjectionEntries(srcRoot, dstRoot); err != nil {
		return err
	}
	afterDigest, err := hashOpenedProjectionTree(srcRoot)
	if err != nil {
		return err
	}
	destinationDigest, err := hashOpenedProjectionTree(dstRoot)
	if err != nil {
		return err
	}
	if beforeDigest != afterDigest || beforeDigest != destinationDigest {
		return errors.New("task projection changed while the host copied it")
	}
	return nil
}

// copyOpenedProjectionEntries bounds the copy itself: source growth after the initial hash
// must not fill the destination before the final consistency check can reject it.
func copyOpenedProjectionEntries(srcRoot, dstRoot *os.Root) error {
	total := int64(0)
	entriesSeen := 0
	var copyDir func(*os.Root, *os.Root) error
	copyDir = func(src, dst *os.Root) error {
		dir, err := src.Open(".")
		if err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(projectionMaxFiles + 1)
		closeErr := dir.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return errors.Join(readErr, closeErr)
		}
		if closeErr != nil {
			return closeErr
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			entriesSeen++
			if entriesSeen > projectionMaxFiles {
				return fmt.Errorf("task projection exceeds its %d-entry limit", projectionMaxFiles)
			}
			name := entry.Name()
			info, err := src.Lstat(name)
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return projectionSymlinkError(name)
			}
			if info.IsDir() {
				if err := dst.Mkdir(name, 0o755); err != nil {
					return err
				}
				srcChild, err := openSubrootNoWait(src, name)
				if err != nil {
					return err
				}
				srcOpened, err := srcChild.Stat(".")
				if err != nil || !os.SameFile(info, srcOpened) {
					_ = srcChild.Close()
					if err != nil {
						return err
					}
					return errors.New("projection source directory changed while opening")
				}
				dstInfo, err := dst.Lstat(name)
				if err != nil {
					_ = srcChild.Close()
					return err
				}
				dstChild, err := openSubrootNoWait(dst, name)
				if err != nil {
					_ = srcChild.Close()
					return err
				}
				dstOpened, err := dstChild.Stat(".")
				if err != nil || !os.SameFile(dstInfo, dstOpened) {
					_ = srcChild.Close()
					_ = dstChild.Close()
					if err != nil {
						return err
					}
					return errors.New("projection destination directory changed while opening")
				}
				err = copyDir(srcChild, dstChild)
				err = errors.Join(err, srcChild.Close(), dstChild.Close())
				if err != nil {
					return err
				}
				continue
			}
			before, err := projectionRootRegular(src, name)
			if err != nil {
				return err
			}
			total += before.Size()
			if total > projectionMaxTotalBytes {
				return errors.New("task projection exceeds its bounded byte limit")
			}
			if err := copyProjectionRootFile(src, dst, name, name, before); err != nil {
				return err
			}
		}
		return nil
	}
	return copyDir(srcRoot, dstRoot)
}

func copyPathTreeToOpened(src string, dstRoot *os.Root) error {
	srcRoot, _, err := openProjectionRoot(src)
	if err != nil {
		return err
	}
	defer srcRoot.Close()
	return copyOpenedProjectionTree(srcRoot, dstRoot)
}

// copyOpenedTreeInto copies srcRoot into the new folder name below parent, through parent.
func copyOpenedTreeInto(srcRoot, parent *os.Root, name string) error {
	if err := parent.Mkdir(name, 0o755); err != nil {
		return err
	}
	dstRoot, err := openSubrootNoWait(parent, name)
	if err != nil {
		return err
	}
	defer dstRoot.Close()
	return copyOpenedProjectionTree(srcRoot, dstRoot)
}

func openAssignedProjection(authorityRepo string, owner ForkTaskOwner) (*os.Root, error) {
	rel, err := forkProjectionRel(authorityRepo, owner)
	if err != nil {
		return nil, err
	}
	workspace, err := forkspace.OpenGenerationWorkspaceRoot(authorityRepo, owner.Fork)
	if err != nil {
		return nil, err
	}
	defer workspace.Close()
	return openRealSubroot(workspace, rel)
}

func projectionManifestForAssignment(assignment ForkAssignment) (projectionManifest, error) {
	canonical, err := canonicalTaskRoot(assignment.Task.Root)
	if err != nil {
		return projectionManifest{}, err
	}
	record, ok, err := ReadTaskOwnerRecord(assignment.Task.Root, assignment.Task.Item.ID)
	if err != nil || !ok || record.Kind != TaskOwnerFork || record.Fork == nil ||
		!sameForkAssignment(*record.Fork, assignment.Owner) {
		return projectionManifest{}, errors.New("task assignment changed before projection materialization")
	}
	return projectionManifest{
		Version: projectionManifestVersion, Task: *record.Task,
		Fork:         forkspaceIdentity{Name: assignment.Owner.Fork.Name, Generation: string(assignment.Owner.Fork.Generation)},
		AssignmentID: assignment.Owner.AssignmentID, CanonicalRoot: canonical, CreatedAt: time.Now().UTC(),
	}, nil
}

func writeProjectionManifestRoot(root *os.Root, assignment ForkAssignment) error {
	manifest, err := projectionManifestForAssignment(assignment)
	if err != nil {
		return err
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	return AtomicWriteTaskFile(root, ProjectionManifestFile, append(body, '\n'))
}

// MaterializeForkProjection creates the four-state execution queue and copies only the assigned
// canonical task. Canonical siblings are never exposed. Existing exact projections are retained for
// crash resume and validated before reuse.
func MaterializeForkProjection(assignment ForkAssignment) error {
	_, err := materializeForkProjection(assignment)
	return err
}

// resumeProjectedTaskFile brings a retained fork copy's task.md up to date with the project's before
// the fork works on it again, and returns the text digest the owner record should hold. A person
// continues a paused task on the host and edits the project's task.md, which the fork's box never
// sees; the next hand-back would replace that file with the fork's copy. So text only the project
// changed is copied into the fork's copy, and text both changed stops the resume with both files
// as they are. The copy is written through its opened folder, never by the path validation returned.
func resumeProjectedTaskFile(assignment ForkAssignment, existing *os.Root, projected ProjectionResult) (digest string, copied bool, err error) {
	owner, id := assignment.Owner, assignment.Task.Item.ID
	taskRoot, err := openProjectedTask(existing, projected.State, id)
	if err != nil {
		return "", false, err
	}
	defer taskRoot.Close()
	fork, err := ReadTaskMetadataFile(taskRoot, "task.md")
	if err != nil {
		return "", false, err
	}
	// The hand-back that paused the assignment made both files the same, and the copy's digest says
	// nothing in it changed since.
	accepted := owner.Phase == ForkAssignmentPaused && owner.ProjectionDigest == projected.Digest
	base := owner.TaskTextDigest
	if base == "" && accepted {
		base = taskTextDigest(fork) // paused by a Coop that did not record the text yet
	}
	// Only clear the accepted handoff. A newer projected reason after a crash still needs the host.
	if accepted && assignment.Task.Item.NeedsHost == "" && projected.Item.NeedsHost != "" {
		fork = []byte(withFrontmatterField(string(fork), needsHostField, ""))
		if err := AtomicWriteTaskFile(taskRoot, "task.md", fork); err != nil {
			return "", false, fmt.Errorf("clear the resumed host handoff from the paused fork copy: %w", err)
		}
	}
	project, err := readTaskFile(assignment.Task.Item.Dir)
	if err != nil {
		return "", false, err
	}
	changed, onlyProject := projectTaskTextChanged(base, project, fork)
	switch {
	case changed && !onlyProject:
		return "", false, &TaskCopiesDifferError{
			ID: id, Project: filepath.Join(assignment.Task.Item.Dir, "task.md"), Fork: filepath.Join(projected.Item.Dir, "task.md"),
		}
	case changed:
		// The copy keeps its own needs_host line: a reason it gained after the hand-back still holds.
		if err := AtomicWriteTaskFile(taskRoot, "task.md", []byte(withNeedsHostOf(string(project), string(fork)))); err != nil {
			return "", false, fmt.Errorf("copy the project's task.md into the fork's copy: %w", err)
		}
		return taskTextDigest(project), true, nil
	case taskTextDigest(project) == taskTextDigest(fork):
		return taskTextDigest(project), false, nil // the same edit in both files is the text they now share
	}
	return base, false, nil
}

// materializeForkProjection is MaterializeForkProjection, and reports whether it copied the
// project's task.md into a fork copy that was already there.
func materializeForkProjection(assignment ForkAssignment) (copied bool, err error) {
	if assignment.Outcome != ForkAssignmentSelected || assignment.Lease == nil {
		return false, errors.New("cannot materialize an unselected fork assignment")
	}
	if existing, err := openAssignedProjection(assignment.AuthorityRepo, assignment.Owner); err == nil {
		defer existing.Close()
		projected, err := validateForkProjectionOpened(assignment.Task.Root, assignment.Task.Item.ID, assignment.Owner, existing)
		if err != nil {
			return false, err
		}
		digest, copied, err := resumeProjectedTaskFile(assignment, existing, projected)
		if err != nil {
			return false, err
		}
		if err := ensureForkProposalOutbox(assignment.AuthorityRepo, assignment.Owner); err != nil {
			return false, err
		}
		// The copy is written before the record: a stop between the two leaves both files with the
		// same text, which the next resume records.
		if assignment.Owner.Phase == ForkAssignmentPreparing || digest != assignment.Owner.TaskTextDigest {
			_, err := UpdateForkTaskAssignment(assignment.Task.Root, assignment.Task.Item.ID, assignment.Owner, func(owner *ForkTaskOwner) error {
				if owner.Phase == ForkAssignmentPreparing {
					owner.Phase = ForkAssignmentWorking
				}
				owner.TaskTextDigest = digest
				return nil
			})
			return copied, err
		}
		return copied, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	canonicalEntries, err := os.ReadDir(assignment.Task.Item.Dir)
	if err != nil {
		return false, err
	}
	if err := checkProjectionTopLevel(canonicalEntries, assignment.Task.Item.Dir, false); err != nil {
		return false, err
	}
	rel, err := forkProjectionRel(assignment.AuthorityRepo, assignment.Owner)
	if err != nil {
		return false, err
	}
	workspace, err := forkspace.OpenGenerationWorkspaceRoot(assignment.AuthorityRepo, assignment.Owner.Fork)
	if err != nil {
		return false, err
	}
	defer workspace.Close()
	parent, err := ensureRealSubroot(workspace, filepath.Dir(rel), 0o755)
	if err != nil {
		return false, err
	}
	defer parent.Close()
	tmpName := ""
	var tmpRoot *os.Root
	for attempt := 0; attempt < 16; attempt++ {
		tmpName = ".tasks-" + randid.Hex(16)
		if err := parent.Mkdir(tmpName, 0o700); errors.Is(err, os.ErrExist) {
			continue
		} else if err != nil {
			return false, err
		}
		info, err := parent.Lstat(tmpName)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false, errors.Join(err, errors.New("temporary task projection is not a real directory"))
		}
		tmpRoot, err = openSubrootNoWait(parent, tmpName)
		if err != nil {
			return false, err
		}
		opened, statErr := tmpRoot.Stat(".")
		if statErr != nil || !os.SameFile(info, opened) {
			_ = tmpRoot.Close()
			return false, errors.Join(statErr, errors.New("temporary task projection changed while opening"))
		}
		break
	}
	if tmpRoot == nil {
		return false, errors.New("could not allocate a temporary task projection")
	}
	cleanup := true
	defer func() {
		if tmpRoot != nil {
			_ = tmpRoot.Close()
		}
		if cleanup {
			_ = parent.RemoveAll(tmpName)
		}
	}()
	for _, state := range TaskStates {
		if err := tmpRoot.Mkdir(state, 0o755); err != nil {
			return false, err
		}
	}
	canonicalQueue, _, err := openProjectionRoot(assignment.Task.Root)
	if err != nil {
		return false, err
	}
	queueInfo, err := projectionRootRegular(canonicalQueue, QueueIdentityFile)
	if err == nil {
		err = copyProjectionRootFile(canonicalQueue, tmpRoot, QueueIdentityFile, QueueIdentityFile, queueInfo)
	}
	err = errors.Join(err, canonicalQueue.Close())
	if err != nil {
		return false, err
	}
	inProgress, err := openRealSubroot(tmpRoot, StateInProgress)
	if err != nil {
		return false, err
	}
	if err := inProgress.Mkdir(assignment.Task.Item.ID, 0o755); err != nil {
		_ = inProgress.Close()
		return false, err
	}
	taskRoot, err := openRealSubroot(inProgress, assignment.Task.Item.ID)
	if err != nil {
		_ = inProgress.Close()
		return false, err
	}
	err = copyPathTreeToOpened(assignment.Task.Item.Dir, taskRoot)
	textDigest := ""
	if text, readErr := ReadTaskMetadataFile(taskRoot, "task.md"); readErr == nil {
		textDigest = taskTextDigest(text) // of the bytes the copy holds; a copy without task.md fails validation
	}
	err = errors.Join(err, taskRoot.Close(), inProgress.Close())
	if err != nil {
		return false, err
	}
	if err := writeProjectionManifestRoot(tmpRoot, assignment); err != nil {
		return false, err
	}
	if err := tmpRoot.Close(); err != nil {
		return false, err
	}
	tmpRoot = nil
	if err := parent.Rename(tmpName, filepath.Base(rel)); err != nil {
		return false, err
	}
	cleanup = false
	if err := ensureForkProposalOutbox(assignment.AuthorityRepo, assignment.Owner); err != nil {
		return false, err
	}
	_, err = UpdateForkTaskAssignment(assignment.Task.Root, assignment.Task.Item.ID, assignment.Owner, func(owner *ForkTaskOwner) error {
		owner.Phase = ForkAssignmentWorking
		owner.TaskTextDigest = textDigest
		return nil
	})
	return false, err
}

func readProjectionManifest(root *os.Root) (projectionManifest, error) {
	data, err := ReadTaskMetadataFile(root, ProjectionManifestFile)
	if err != nil {
		return projectionManifest{}, err
	}
	var manifest projectionManifest
	if err := decodeIdentityRecord(data, &manifest); err != nil {
		return projectionManifest{}, err
	}
	if manifest.Version != projectionManifestVersion || manifest.Task.Ref.ID == "" ||
		manifest.Fork.Name == "" || manifest.Fork.Generation == "" ||
		!validAssignmentID(manifest.AssignmentID) || !filepath.IsAbs(manifest.CanonicalRoot) || manifest.CreatedAt.IsZero() {
		return projectionManifest{}, errors.New("invalid task projection manifest")
	}
	return manifest, nil
}

func hashProjectionTree(dir string) (string, error) {
	root, _, err := openProjectionRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return hashOpenedProjectionTree(root)
}

func readProjectionQueueIdentity(root *os.Root) (queueIdentityRecord, error) {
	data, err := ReadTaskMetadataFile(root, QueueIdentityFile)
	if err != nil {
		return queueIdentityRecord{}, err
	}
	var record queueIdentityRecord
	if err := decodeIdentityRecord(data, &record); err != nil {
		return queueIdentityRecord{}, err
	}
	if err := validateIdentity(record.Version, record.ID, record.CreatedAt); err != nil {
		return queueIdentityRecord{}, err
	}
	return record, nil
}

func readProjectionTaskIdentity(root *os.Root) (taskIdentityRecord, error) {
	data, err := ReadTaskMetadataFile(root, TaskIdentityFile)
	if err != nil {
		return taskIdentityRecord{}, err
	}
	var record taskIdentityRecord
	if err := decodeIdentityRecord(data, &record); err != nil {
		return taskIdentityRecord{}, err
	}
	if err := validateIdentity(record.Version, record.ID, record.CreatedAt); err != nil {
		return taskIdentityRecord{}, err
	}
	return record, nil
}

func openProjectedTask(root *os.Root, state, id string) (*os.Root, error) {
	if !slices.Contains(TaskStates, state) || id == "" || filepath.Base(id) != id || id == "." || id == ".." {
		return nil, errors.New("invalid projected task location")
	}
	stateRoot, err := openRealSubroot(root, state)
	if err != nil {
		return nil, err
	}
	defer stateRoot.Close()
	return openRealSubroot(stateRoot, id)
}

func validateForkProjectionOpened(canonicalRoot, id string, owner ForkTaskOwner, root *os.Root) (ProjectionResult, error) {
	manifest, err := readProjectionManifest(root)
	if err != nil {
		return ProjectionResult{}, err
	}
	canonical, err := canonicalTaskRoot(canonicalRoot)
	if err != nil {
		return ProjectionResult{}, err
	}
	if manifest.CanonicalRoot != canonical || manifest.AssignmentID != owner.AssignmentID ||
		manifest.Fork.Name != owner.Fork.Name || manifest.Fork.Generation != string(owner.Fork.Generation) ||
		manifest.Task.Ref.ID != id {
		return ProjectionResult{}, errors.New("task projection does not match its assignment")
	}
	queue, err := readProjectionQueueIdentity(root)
	if err != nil || queue.ID != manifest.Task.Ref.QueueID {
		return ProjectionResult{}, errors.Join(err, errors.New("task projection queue identity changed"))
	}
	foundState := ""
	for _, state := range TaskStates {
		stateRoot, err := openRealSubroot(root, state)
		if err != nil {
			return ProjectionResult{}, err
		}
		dir, err := stateRoot.Open(".")
		if err != nil {
			_ = stateRoot.Close()
			return ProjectionResult{}, err
		}
		entries, readErr := dir.ReadDir(2)
		closeErr := dir.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			_ = stateRoot.Close()
			return ProjectionResult{}, errors.Join(readErr, closeErr)
		}
		if closeErr != nil {
			_ = stateRoot.Close()
			return ProjectionResult{}, closeErr
		}
		for _, entry := range entries {
			if entry.Name() != id || foundState != "" {
				_ = stateRoot.Close()
				return ProjectionResult{}, errors.New("task projection contains work outside its one assigned task")
			}
			info, err := stateRoot.Lstat(entry.Name())
			if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				_ = stateRoot.Close()
				return ProjectionResult{}, errors.Join(err, errors.New("projected task is not a real directory"))
			}
			foundState = state
		}
		if err := stateRoot.Close(); err != nil {
			return ProjectionResult{}, err
		}
	}
	if foundState == "" {
		return ProjectionResult{}, errors.New("task projection lost its assigned task")
	}
	taskRoot, err := openProjectedTask(root, foundState, id)
	if err != nil {
		return ProjectionResult{}, err
	}
	defer taskRoot.Close()
	taskIdentity, err := readProjectionTaskIdentity(taskRoot)
	if err != nil || taskIdentity.ID != manifest.Task.Ref.TaskID {
		return ProjectionResult{}, errors.Join(err, errors.New("task projection identity changed"))
	}
	digest, err := hashOpenedProjectionTree(taskRoot)
	if err != nil {
		return ProjectionResult{}, err
	}
	item := Item{ID: id, State: foundState, Dir: filepath.Join(owner.Projection, foundState, id)}
	data, err := ReadTaskMetadataFile(taskRoot, "task.md")
	if err != nil {
		return ProjectionResult{}, fmt.Errorf("read projected task.md: %w", err)
	}
	fields, body := SplitFrontmatter(string(data))
	item.Subtasks, item.SubtaskLabels = scanSubtasks(body)
	item.NeedsHost = sanitizeCell(strings.TrimSpace(fields[needsHostField]))
	return ProjectionResult{Item: item, State: foundState, Digest: digest}, nil
}

func ValidateForkProjection(authorityRepo, canonicalRoot, id string, owner ForkTaskOwner) (ProjectionResult, error) {
	root, err := openAssignedProjection(authorityRepo, owner)
	if err != nil {
		return ProjectionResult{}, err
	}
	defer root.Close()
	return validateForkProjectionOpened(canonicalRoot, id, owner, root)
}

func moveProjectedTask(root *os.Root, fromState, toState, id string) error {
	from, err := openRealSubroot(root, fromState)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := openRealSubroot(root, toState)
	if err != nil {
		return err
	}
	defer to.Close()
	return renameFolderBetween(from, id, to, id)
}

// beforeTaskFolderRename runs once both folders of a move are open, just before the rename; tests
// swap a folder there.
var beforeTaskFolderRename = func() {}

// renameFolderBetween moves the real folder fromName in from to toName in to, through the two
// folders' own handles, so a link swapped in for either folder's path cannot redirect it.
func renameFolderBetween(from *os.Root, fromName string, to *os.Root, toName string) error {
	before, err := from.Lstat(fromName)
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return errors.Join(err, errors.New("task folder to move is not a real directory"))
	}
	if _, err := to.Lstat(toName); err == nil {
		return errors.New("task folder destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fromDir, err := from.Open(".")
	if err != nil {
		return err
	}
	defer fromDir.Close()
	toDir, err := to.Open(".")
	if err != nil {
		return err
	}
	defer toDir.Close()
	beforeTaskFolderRename()
	if err := unix.Renameat(int(fromDir.Fd()), fromName, int(toDir.Fd()), toName); err != nil {
		return err
	}
	after, err := to.Lstat(toName)
	if err != nil || !os.SameFile(before, after) {
		return errors.Join(err, errors.New("task folder changed while it was moved"))
	}
	return nil
}

// syncForkDecision copies the canonical decision.md, which holds the answer a person gave in the
// project, into the fork's copy of the task, and notes the unblock in the copy's log.md as the
// project's log notes it: the fork's next acceptance copies that log over the project's. An unblock
// notes itself even when the copy already holds this decision, or there is none, and a retried one
// only once. The caller holds the canonical task's lease, so no worker is on that copy. The copy's
// other notes, artifacts and scratch stay the fork's own. On resume, the copy changes only when it
// lacks the answer to its own question: a copy that asks another question keeps it, since its worker
// died after parking a new question, before acceptance carried it to the project, and the project's
// answer is to the earlier one.
func syncForkDecision(authorityRepo, root, id string, owner ForkTaskOwner, resume bool) error {
	if owner.Phase != ForkAssignmentBlocked && owner.Phase != ForkAssignmentPaused {
		return fmt.Errorf("fork assignment is not blocked or paused")
	}
	canonical, ok, err := CurrentTask(root, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("canonical task %s is missing", id)
	}
	body, decided, err := readOptionalTaskMetadataPath(filepath.Join(canonical.Dir, "decision.md"))
	if err != nil || resume && !decided {
		return err
	}
	projection, err := openAssignedProjection(authorityRepo, owner)
	if err != nil {
		return err
	}
	defer projection.Close()
	result, err := validateForkProjectionOpened(root, id, owner, projection)
	if err != nil {
		return err
	}
	manifest, err := readProjectionManifest(projection)
	if err != nil {
		return err
	}
	instance, err := ReadTaskInstance(root, canonical)
	if err != nil {
		return err
	}
	if !sameTaskInstance(instance, manifest.Task) {
		return fmt.Errorf("the fork's copy is from another task with the id %s", id)
	}
	dest, err := openProjectedTask(projection, result.State, id)
	if err != nil {
		return err
	}
	defer dest.Close()
	if decided {
		// The fork's loop reads where an answer came from by the copy's queue, so the host's record
		// of the answers goes with the file.
		if err := copyDecisionAnswers(root, owner.Projection, id); err != nil {
			return fmt.Errorf("copy the task's decision answer record: %w", err)
		}
		current, exists, err := readOptionalTaskMetadataFile(dest, "decision.md")
		if err != nil {
			return err
		}
		carried := exists && bytes.Equal(current, body)
		if resume && (carried || exists && !slices.Equal(decisionQuestions(current), decisionQuestions(body))) {
			return nil
		}
		if !carried {
			if err := AtomicWriteTaskFile(dest, "decision.md", body); err != nil {
				return fmt.Errorf("write %s: %w", filepath.Join(result.Item.Dir, "decision.md"), err)
			}
		}
	}
	// Best-effort, as the project's own line is: the answer is what the worker needs.
	note := unblockedNote(joinedAnswers(parseDecisions(string(body))))
	if log, _, err := readOptionalTaskMetadataFile(dest, "log.md"); err == nil && !strings.HasSuffix(string(log), taskLogNote(note)) {
		_ = appendTaskLogNoteIn(dest, note)
	}
	return nil
}

// forkCopyParked says whether the fork's copy of item is parked on a question its project has not
// seen. A paused assignment is at work again only once its next pass took item back into progress:
// until then it waits, answered, in todo, and its blocked copy is no new question. Even at work, its
// copy stays blocked, holding the project's answer, until the pass restores it, so a paused copy
// counts only when it asks another question than item's decision.md.
func forkCopyParked(authorityRepo, root string, item Item, owner ForkTaskOwner) (bool, error) {
	if owner.Phase == ForkAssignmentPaused && item.State != StateInProgress {
		return false, nil
	}
	projection, err := openAssignedProjection(authorityRepo, owner)
	if err != nil {
		return false, err
	}
	defer projection.Close()
	result, err := validateForkProjectionOpened(root, item.ID, owner, projection)
	if err != nil || result.State != StateBlocked {
		return false, err
	}
	if owner.Phase != ForkAssignmentPaused {
		return true, nil
	}
	copied, err := openProjectedTask(projection, StateBlocked, item.ID)
	if err != nil {
		return false, err
	}
	defer copied.Close()
	asked, _, err := readOptionalTaskMetadataFile(copied, "decision.md")
	if err != nil {
		return false, err
	}
	answered, _, err := readOptionalTaskMetadataPath(filepath.Join(item.Dir, "decision.md"))
	if err != nil {
		return false, err
	}
	return !slices.Equal(decisionQuestions(asked), decisionQuestions(answered)), nil
}

// decisionQuestions is the questions a decision.md body asks, in order: what tells one round of
// questions from another.
func decisionQuestions(body []byte) []string {
	var questions []string
	for _, s := range parseDecisions(string(body)) {
		questions = append(questions, s.Question)
	}
	return questions
}

// ForkCopyAnswered reports whether the fork's own copy of an assigned task's decision.md holds an
// answer to any of its questions. Coop never acts on it, since the fork's box can write that copy:
// unblock reads the project's. It only lets a stopped fork tell a person that an answer was written
// in the wrong copy.
func ForkCopyAnswered(authorityRepo string, assignment LocatedForkAssignment) (bool, error) {
	if assignment.Record.Fork == nil {
		return false, fmt.Errorf("task %s is not assigned to a fork", assignment.Item.ID)
	}
	owner := *assignment.Record.Fork
	projection, err := openAssignedProjection(authorityRepo, owner)
	if err != nil {
		return false, err
	}
	defer projection.Close()
	result, err := validateForkProjectionOpened(assignment.Root, assignment.Item.ID, owner, projection)
	if err != nil {
		return false, err
	}
	task, err := openProjectedTask(projection, result.State, assignment.Item.ID)
	if err != nil {
		return false, err
	}
	defer task.Close()
	body, _, err := readOptionalTaskMetadataFile(task, "decision.md")
	if err != nil {
		return false, err
	}
	return answeredCount(parseDecisions(string(body))) > 0, nil
}

// PrepareForkProjectionForRun closes the crash window between an execution-local completion and
// host acceptance. A done folder whose canonical assignment is still working was not known to have
// passed final signoff, so it is restored for a fresh range-bound loop attempt. Once acceptance has
// moved the owner to reviewing/ready this function is never called.
func PrepareForkProjectionForRun(authorityRepo, root, id string, expected ForkTaskOwner) error {
	return prepareForkProjection(authorityRepo, root, id, expected, true)
}

// RestoreFailedForkProjection reopens an unaccepted completion while preserving any decision
// the failed run left blocked. Only the next run may resume an explicitly unblocked owner.
func RestoreFailedForkProjection(authorityRepo, root, id string, expected ForkTaskOwner) error {
	return prepareForkProjection(authorityRepo, root, id, expected, false)
}

func prepareForkProjection(authorityRepo, root, id string, expected ForkTaskOwner, resume bool) error {
	projection, err := openAssignedProjection(authorityRepo, expected)
	if err != nil {
		return err
	}
	defer projection.Close()
	result, err := validateForkProjectionOpened(root, id, expected, projection)
	if err != nil {
		return err
	}
	if resume && result.State == StateBlocked && expected.Phase == ForkAssignmentPaused {
		// An unblock that stopped before copying the answer left this copy without it. Copy it now,
		// before the worker reads it.
		if err := syncForkDecision(authorityRepo, root, id, expected, true); err != nil {
			return fmt.Errorf("copy the answer into the fork's copy of task %s: %w", id, err)
		}
		if err := moveProjectedTask(projection, StateBlocked, StateInProgress, id); err != nil {
			return fmt.Errorf("restore unblocked fork projection: %w", err)
		}
		restored, err := openProjectedTask(projection, StateInProgress, id)
		if err != nil {
			return err
		}
		defer restored.Close()
		return normalizeTaskStateRoot(
			id,
			restored,
			"in progress — canonical decision was unblocked",
			"resume implementation in this same fork generation",
			"blocked projection retained its artifacts and decision context",
			"only exact candidate landing completes the canonical task",
		)
	}
	if result.State != StateDone {
		return nil
	}
	if expected.Phase != ForkAssignmentPreparing && expected.Phase != ForkAssignmentWorking && expected.Phase != ForkAssignmentPaused {
		return fmt.Errorf("done projection is already in assignment phase %s", expected.Phase)
	}
	// A worker killed during its final review leaves that review's completion window, with this folder
	// archived in its baseline. Settle the window the way a loop's own start does, now, while the folder
	// is still done: once the restore below has moved it, the loop's recovery would read the host's own
	// move as a lifecycle change nobody was entitled to make, and the first resume after a crash would
	// end there. Only a window nobody holds is settled, and a change it cannot explain still stops the run.
	queue, err := forkProjectionQueue(authorityRepo, expected)
	if err != nil {
		return err
	}
	if _, err := ReconcileCompletionWindowsWithActivity([]string{queue}); err != nil {
		return fmt.Errorf("recover interrupted completion window: %w", err)
	}
	// The recovery restores an unreceipted completion itself, so the folder may no longer be done.
	if result, err = validateForkProjectionOpened(root, id, expected, projection); err != nil {
		return err
	}
	if result.State != StateDone {
		return nil
	}
	// The next projection lease clears the old completion receipt under the same global authority
	// flock. Avoid reopening a sandbox-controlled pathname here merely to clear it early.
	reopen, err := restoreInterruptedProjection(projection, forkspace.Workspace(authorityRepo, expected.Fork.Name), queue, id)
	if err != nil {
		return fmt.Errorf("restore interrupted projected completion: %w", err)
	}
	restored, err := openProjectedTask(projection, StateInProgress, id)
	if err != nil {
		return err
	}
	defer restored.Close()
	if reopen != nil {
		// state.md is the worker's own file and proves nothing: the lease reads the record.
		return normalizeTaskStateRoot(
			id,
			restored,
			"in progress — completion signoff interrupted",
			"verify the accepted commit, then call tasks_complete without outcome and with no new commit",
			"co:op accepted this task's commit, then stopped before its final review gave a verdict",
			"never amend the accepted commit; projected done is not canonical completion until exact fork landing",
		)
	}
	return normalizeTaskStateRoot(
		id,
		restored,
		"in progress — completion signoff interrupted",
		"re-run the fork loop to validate and sign off this exact candidate",
		"implementation was committed before the host accepted completion",
		"projected done is not canonical completion until exact fork landing",
	)
}

var projectionSyncTopLevel = map[string]bool{
	"task.md": true, "spec.md": true, "log.md": true, "state.md": true, "decision.md": true,
	"screenshots": true, "artifacts": true, "tmp": true,
}

// checkProjectionTopLevel refuses a task folder holding a top-level name that never travels between
// the project and a fork. The fork's copy is written by a box, so the hand-back crosses this fixed
// list; sending a task to a fork checks the same list, so a task a fork can take is one it can hand
// back. shown is the folder as the person finds it, so the refusal names the file to move.
func checkProjectionTopLevel(entries []os.DirEntry, shown string, completed bool) error {
	for _, entry := range entries {
		name := entry.Name()
		if name == TaskIdentityFile || projectionSyncTopLevel[name] && !(completed && name == "tmp") {
			continue
		}
		allowed := "task.md, spec.md, log.md, state.md, decision.md, screenshots/, artifacts/ and tmp/"
		if completed {
			allowed = "task.md, spec.md, log.md, state.md, decision.md, screenshots/ and artifacts/"
		}
		return fmt.Errorf("%s cannot travel between the project and its fork: a task folder holds only %s at its top level; move it into artifacts/ or delete it, then run the fork again",
			filepath.Join(shown, name), allowed)
	}
	return nil
}

// syncProjectionTree copies the captured fork copy src into the project's task folder dst. shown is
// the fork's own task folder that src was captured from. keepProjectText leaves the project's
// task.md as it is but for its needs_host line, which becomes the fork's. Without it the project's
// task.md becomes the fork's, but for its rank line, which stays the project's.
func syncProjectionTree(src, dst, shown string, completed, keepProjectText bool) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	// Every name is checked before the first write, so a refusal leaves the canonical folder as it was.
	if err := checkProjectionTopLevel(entries, shown, completed); err != nil {
		return err
	}
	sourceNames := make(map[string]bool, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if name == TaskIdentityFile {
			continue
		}
		sourceNames[name] = true
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		info, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return projectionSymlinkError(from)
		}
		if info.IsDir() {
			if err := syncProjectionDirectory(from, to); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("task projection contains unsupported entry %q", from)
		}
		if target, err := os.Lstat(to); err == nil && target.IsDir() {
			if err := removeCanonicalProjectionEntry(to); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		switch name {
		case "decision.md":
			err = syncProjectionDecision(src, dst)
		case "log.md":
			err = syncProjectionLog(src, dst)
		case "task.md":
			if keepProjectText {
				err = syncProjectionHostWait(src, dst)
			} else {
				err = syncProjectionTaskFile(src, dst)
			}
		default:
			err = replaceProjectionFile(from, to)
		}
		if err != nil {
			return err
		}
	}
	destination, err := os.ReadDir(dst)
	if err != nil {
		return err
	}
	for _, entry := range destination {
		name := entry.Name()
		if name == TaskIdentityFile || !projectionSyncTopLevel[name] || sourceNames[name] {
			continue
		}
		if name == "log.md" {
			continue // the fork's copy has none, so every line in it is the project's own
		}
		if err := removeCanonicalProjectionEntry(filepath.Join(dst, name)); err != nil {
			return err
		}
	}
	return nil
}

// syncProjectionTaskFile copies the fork's task.md into the project's task folder dst and keeps the
// project's rank line. The rank is the task's place in the project's queue: a person sets it with
// coop tasks edit, and reordering another task renumbers it, both in the project's file alone. The
// fork's copy holds the rank from when the fork took the task, so copying it undid the reordering.
func syncProjectionTaskFile(src, dst string) error {
	plain := func() error {
		return replaceProjectionFile(filepath.Join(src, "task.md"), filepath.Join(dst, "task.md"))
	}
	copied, _, err := openProjectionRoot(src)
	if err != nil {
		return err
	}
	defer copied.Close()
	fork, err := ReadTaskMetadataFile(copied, "task.md")
	if err != nil {
		return err
	}
	project, err := OpenTaskMetadataRoot(dst)
	if err != nil {
		return err
	}
	defer project.Close()
	current, exists, err := readOptionalTaskMetadataFile(project, "task.md")
	if err != nil {
		return err
	}
	if !exists {
		return plain() // no project file, so no rank of its own
	}
	updated := withFieldOf(string(fork), string(current), rankField)
	if updated == string(fork) {
		return plain()
	}
	return AtomicWriteTaskFile(project, "task.md", []byte(updated))
}

// syncProjectionHostWait gives the project's task.md in dst the needs_host line of the fork's copy
// in src, or removes the line when the copy has none, and keeps every other line of the project's file.
func syncProjectionHostWait(src, dst string) error {
	copied, _, err := openProjectionRoot(src)
	if err != nil {
		return err
	}
	defer copied.Close()
	fork, err := ReadTaskMetadataFile(copied, "task.md")
	if err != nil {
		return err
	}
	project, err := OpenTaskMetadataRoot(dst)
	if err != nil {
		return err
	}
	defer project.Close()
	current, err := ReadTaskMetadataFile(project, "task.md")
	if err != nil {
		return err
	}
	updated := withNeedsHostOf(string(current), string(fork))
	if updated == string(current) {
		return nil
	}
	return AtomicWriteTaskFile(project, "task.md", []byte(updated))
}

// syncProjectionDecision copies the fork's decision.md into the project's task folder dst, but never
// an answer the fork wrote. The fork's box can write its copy, and the Resolution line of the
// project's decision.md is the person's answer, written on the host by hand, by coop tasks unblock or
// by decisions -i. So unless the copy is the project's decision.md byte for byte, every Resolution
// line in it goes back to the unanswered placeholder, and the person's answer is written back in
// while the copy still asks the question it answers. The fork's question still shows.
func syncProjectionDecision(src, dst string) error {
	copied, _, err := openProjectionRoot(src)
	if err != nil {
		return err
	}
	defer copied.Close()
	body, err := ReadTaskMetadataFile(copied, "decision.md")
	if err != nil {
		return err
	}
	project, err := OpenTaskMetadataRoot(dst)
	if err != nil {
		return err
	}
	defer project.Close()
	// A project's decision.md that cannot be read is replaced like any other, without an answer.
	if current, exists, err := readOptionalTaskMetadataFile(project, "decision.md"); err != nil || !exists {
		body = withoutAnswers(body)
	} else if !bytes.Equal(current, body) {
		body = withAnswerOf(withoutAnswers(body), current)
	}
	return AtomicWriteTaskFile(project, "decision.md", body)
}

// syncProjectionLog copies the fork's log.md into the project's task folder dst and keeps, after the
// fork's lines, the notes Coop wrote only into the project's log.md. Such a note reaches just the
// project's log while the fork holds the task: an answer changed in coop tasks decisions -i, for
// one. The fork's copy never held it, so copying that copy over the project's log dropped the note.
// A hand-back does not fail over a note: a log that cannot be read for this, or that would pass the
// task file limit with the notes added, is copied as it is.
func syncProjectionLog(src, dst string) error {
	plain := func() error {
		return replaceProjectionFile(filepath.Join(src, "log.md"), filepath.Join(dst, "log.md"))
	}
	copied, _, err := openProjectionRoot(src)
	if err != nil {
		return plain()
	}
	defer copied.Close()
	project, err := OpenTaskMetadataRoot(dst)
	if err != nil {
		return plain()
	}
	defer project.Close()
	fork, err := ReadTaskMetadataFile(copied, "log.md")
	if err != nil {
		return plain()
	}
	current, exists, err := readOptionalTaskMetadataFile(project, "log.md")
	if err != nil || !exists {
		return plain()
	}
	kept := projectOnlyLogNotes(current, fork)
	if kept == "" || len(fork)+len(kept) > taskMetadataFileLimit {
		return plain()
	}
	// One rename, so the project's log is never left without its own notes.
	return AtomicWriteTaskFile(project, "log.md", slices.Concat(fork, []byte(kept)))
}

// projectOnlyLogNotes returns the notes Coop wrote into project, the project's log.md, that fork,
// the fork's copy, lacks, each as appending it writes it (taskLogNote). Only Coop's own one-line
// notes, by their known openings (coopLogNote): nothing records which side changed a line, so any
// other line the fork lacks may be one its agent reworded or removed, and an agent rewrites its
// earlier entries on most passes. A hand edit to the project's log of a task a fork holds is
// replaced with the fork's copy, like the task's other files. A note the fork's copy holds
// somewhere, such as the unblock note the host writes into both, is not repeated.
//
// One note brings more than its line: the old text of a state.md Coop rewrote, quoted on the lines
// under the note (stateQuote). Every such note opens with the same sentence, so its first line does
// not say whether the fork's log holds it. The lines it quotes do: the note is kept with each quoted
// line the fork's log does not quote under a note of its own, and left out when the fork's log
// quotes them all. Nothing a note quoted is lost, and no line is quoted a second time.
func projectOnlyLogNotes(project, fork []byte) string {
	inFork := make(map[string]bool)
	for _, line := range strings.Split(string(fork), "\n") {
		inFork[line] = true
	}
	quotedInFork := stateLinesQuotedIn(string(fork))
	var kept strings.Builder
	lines := strings.Split(string(project), "\n")
	for i := 0; i < len(lines); i++ {
		note, ok := strings.CutPrefix(lines[i], "- ")
		if !ok || !coopLogNote(note) {
			continue
		}
		end := i + 1
		for strings.HasPrefix(note, stateRewriteNote) && end < len(lines) && strings.HasPrefix(lines[end], stateQuote) {
			end++
		}
		own := []string{note}
		for _, quoted := range lines[i+1 : end] {
			if !quotedInFork[strings.TrimPrefix(quoted, stateQuote)] {
				own = append(own, quoted)
			}
		}
		// A note that quotes lines is the project's own by those lines, any other note by its one line.
		if len(own) > 1 || end == i+1 && !inFork[lines[i]] {
			kept.WriteString(taskLogNote(strings.Join(own, "\n")))
		}
		i = end - 1
	}
	return kept.String()
}

// withAnswerOf writes the person's answers from project, the project's decision.md, into body, the
// fork's copy without its answers, as coop tasks unblock writes them. It does so only while the copy
// asks the project's questions first, in the same order: the same round, perhaps with questions the
// fork added after them, as AddDecision appends them. Each answer then goes to the question at its own
// place. A copy that asks other questions, fewer, or the same in another order is another round,
// whose questions wait for new answers, as a decision coop tasks block replaces does. Nor is anything
// carried when either file asks one question twice, which leaves open which of the two an answer is
// to. A section without a question heading says nothing about what its answer is to, so its answer
// stays behind.
func withAnswerOf(body, project []byte) []byte {
	asked := parseDecisions(string(project))
	out := string(body)
	sections := parseDecisions(out)
	if len(sections) < len(asked) || askedTwice(asked) || askedTwice(sections) {
		return body
	}
	for i, s := range asked {
		if sections[i].Question != s.Question {
			return body
		}
	}
	// From the last question back, so each write leaves the byte ranges of the ones before it valid.
	for i := len(asked) - 1; i >= 0; i-- {
		if s := asked[i]; s.Answered && s.Question != "" {
			out = withAnswer(out, sections[i], s.Answer)
		}
	}
	return []byte(out)
}

// askedTwice reports whether two of the questions ask the same thing.
func askedTwice(sections []decisionSection) bool {
	seen := make(map[string]bool, len(sections))
	for _, s := range sections {
		if seen[s.Question] {
			return true
		}
		seen[s.Question] = true
	}
	return false
}

// withoutAnswers is a decision.md body with every Resolution line, indented or not, back to the
// unanswered placeholder.
func withoutAnswers(body []byte) []byte {
	lines := strings.Split(string(body), "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), decisionResolutionPrefix) {
			lines[i] = strings.TrimSuffix(decisionResolutionLine, "\n")
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// syncProjectionDirectory updates a canonical artifact directory without the create-only copy
// primitive used for initial materialization. Every source entry is revalidated and every file is
// atomically replaced, so resuming a fork may update an artifact it copied on the first attempt.
func syncProjectionDirectory(src, dst string) error {
	srcInfo, err := os.Lstat(src)
	if err != nil || !srcInfo.IsDir() || srcInfo.Mode()&os.ModeSymlink != 0 {
		if err != nil {
			return err
		}
		return fmt.Errorf("task projection directory %q is not a real directory", src)
	}
	if dstInfo, err := os.Lstat(dst); err == nil {
		if !dstInfo.IsDir() || dstInfo.Mode()&os.ModeSymlink != 0 {
			if err := removeCanonicalProjectionEntry(dst); err != nil {
				return err
			}
			if err := os.Mkdir(dst, 0o755); err != nil {
				return err
			}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(dst, 0o755); err != nil {
			return err
		}
	} else {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	sourceNames := make(map[string]bool, len(entries))
	for _, entry := range entries {
		sourceNames[entry.Name()] = true
		from, to := filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())
		info, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return projectionSymlinkError(from)
		}
		if info.IsDir() {
			if err := syncProjectionDirectory(from, to); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("task projection contains unsupported entry %q", from)
		}
		if target, err := os.Lstat(to); err == nil && target.IsDir() {
			if err := removeCanonicalProjectionEntry(to); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := replaceProjectionFile(from, to); err != nil {
			return err
		}
	}
	destination, err := os.ReadDir(dst)
	if err != nil {
		return err
	}
	for _, entry := range destination {
		if sourceNames[entry.Name()] {
			continue
		}
		if err := removeCanonicalProjectionEntry(filepath.Join(dst, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func removeCanonicalProjectionEntry(path string) error {
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	parent := filepath.Dir(path)
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(path)
	tmp := fmt.Sprintf(".%s-remove-%d-%d", name, os.Getpid(), time.Now().UnixNano())
	if err := root.Rename(name, tmp); err != nil {
		return err
	}
	moved, err := root.Lstat(tmp)
	if err != nil || !os.SameFile(before, moved) {
		restoreErr := root.Rename(tmp, name)
		if err != nil {
			return errors.Join(err, restoreErr)
		}
		return errors.Join(errors.New("canonical task entry changed before replacement"), restoreErr)
	}
	return root.RemoveAll(tmp)
}

func replaceProjectionFile(src, dst string) error {
	before, err := boundedRegular(src)
	if err != nil {
		return err
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	after, err := in.Stat()
	if err != nil || !os.SameFile(before, after) {
		if err != nil {
			return err
		}
		return errors.New("projection source changed while opening")
	}
	parent := filepath.Dir(dst)
	parentInfo, err := os.Lstat(parent)
	if err != nil || !parentInfo.IsDir() || parentInfo.Mode()&os.ModeSymlink != 0 {
		if err != nil {
			return err
		}
		return fmt.Errorf("canonical task parent %q is not a real directory", parent)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	tmp := fmt.Sprintf(".%s-%d-%d", filepath.Base(dst), os.Getpid(), time.Now().UnixNano())
	out, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, before.Mode().Perm()&0o755)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, copyErr := io.CopyN(out, in, before.Size()+1)
	switch {
	case copyErr == nil:
		copyErr = fmt.Errorf("projection source %q grew while copying", src)
	case errors.Is(copyErr, io.EOF):
		copyErr = nil
	}
	if err := errors.Join(copyErr, out.Sync(), out.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, filepath.Base(dst))
}

// AcceptForkProjection synchronizes bounded task metadata back to the one canonical folder and
// records the execution overlay. Projected done becomes reviewing; only a later exact candidate
// land may move the canonical folder to done.
func AcceptForkProjection(authorityRepo, root, id string, expected ForkTaskOwner) (ProjectionResult, error) {
	if !filepath.IsAbs(authorityRepo) || filepath.Clean(authorityRepo) != authorityRepo {
		return ProjectionResult{}, errors.New("projection acceptance requires a clean absolute authority repo")
	}
	unlockFork, err := forkspace.LockState(authorityRepo, expected.Fork.Name)
	if err != nil {
		return ProjectionResult{}, err
	}
	defer unlockFork()
	if err := forkspace.ValidateGenerationWorkspace(authorityRepo, expected.Fork); err != nil {
		return ProjectionResult{}, err
	}
	return acceptForkProjectionLocked(authorityRepo, root, id, expected)
}

// acceptForkProjectionLocked performs acceptance while the caller holds the fork lifecycle lock.
// AssignForkTask uses it to replay a durable blocking intent before selecting more work.
func acceptForkProjectionLocked(authorityRepo, root, id string, expected ForkTaskOwner) (ProjectionResult, error) {
	projection, err := openAssignedProjection(authorityRepo, expected)
	if err != nil {
		return ProjectionResult{}, err
	}
	defer projection.Close()
	lock, err := lockTaskOwner(root, id)
	if err != nil {
		return ProjectionResult{}, err
	}
	defer lock.Close()
	record, ok, err := lock.Read()
	if err != nil || !ok || record.Kind != TaskOwnerFork || record.Fork == nil ||
		!sameForkAssignment(*record.Fork, expected) {
		return ProjectionResult{}, errors.Join(err, errors.New("task assignment changed before projection acceptance"))
	}
	manifest, err := readProjectionManifest(projection)
	if err != nil || record.Task == nil || !sameTaskInstance(manifest.Task, *record.Task) {
		return ProjectionResult{}, errors.Join(err, errors.New("task projection manifest does not match canonical assignment identity"))
	}
	result, snapshot, err := snapshotForkProjection(authorityRepo, root, id, expected, projection)
	if err != nil {
		return ProjectionResult{}, err
	}
	defer os.RemoveAll(filepath.Dir(snapshot))
	if record.Fork.Phase == ForkAssignmentBlocking {
		if result.State != StateBlocked {
			return ProjectionResult{}, errors.New("blocking assignment no longer has a blocked projection")
		}
		if record.Fork.ProjectionDigest != result.Digest {
			return ProjectionResult{}, errors.New("blocked projection changed after its durable transition intent")
		}
	}
	canonical, exists, err := CurrentTask(root, id)
	if err != nil {
		return ProjectionResult{}, err
	}
	if !exists {
		return ProjectionResult{}, errors.New("canonical task disappeared before projection acceptance")
	}
	// Refused before the copy's files reach the project's folder: one in todo waits, answered, for the
	// fork's next pass, and its decision.md holds the person's answer.
	if result.State == StateBlocked && canonical.State != StateInProgress && canonical.State != StateBlocked {
		return ProjectionResult{}, fmt.Errorf("blocked projection has canonical task in unsupported state %s", canonical.State)
	}
	queue, err := forkProjectionQueue(authorityRepo, expected)
	if err != nil {
		return ProjectionResult{}, err
	}
	var command bool
	if result.State == StateDone {
		held, err := holdCommandReceipt(authorityRepo, LocatedForkAssignment{Root: root, Item: canonical, Record: record}, queue)
		if err != nil {
			return ProjectionResult{}, err
		}
		if held != nil {
			defer unlockLeaseFile(held)
			command = true
		}
	}
	// A person may have edited the project's task.md while the fork held the task. Text the fork's
	// copy lacks stays in the project's file. For an unfinished task the fork's next resume copies it
	// or stops on it. A finished task's copy holds the ticked checklist the completion was checked
	// against, so the land keeps the project's text only with that same checklist, and stops otherwise
	// (landKeepsProjectTaskText).
	forkText, err := readTaskFile(snapshot)
	if err != nil {
		return ProjectionResult{}, err
	}
	projectText, err := readTaskFile(canonical.Dir)
	if err != nil {
		return ProjectionResult{}, err
	}
	keepProjectText, onlyProject := projectTaskTextChanged(record.Fork.TaskTextDigest, projectText, forkText)
	cannotBothStand := keepProjectText && !onlyProject
	if result.State == StateDone {
		cannotBothStand = keepProjectText && !sameChecklist(projectText, forkText)
	}
	if err := syncProjectionTree(snapshot, canonical.Dir, filepath.Join(queue, result.State, id), result.State == StateDone, keepProjectText); err != nil {
		return ProjectionResult{}, err
	}
	if !keepProjectText {
		record.Fork.TaskTextDigest = taskTextDigest(forkText)
	}
	switch result.State {
	case StateDone:
		record.Fork.Phase = ForkAssignmentReviewing
		record.Fork.ProjectionDigest = result.Digest
		if err := NormalizeTaskState(id, canonical.Dir, "candidate ready for project landing", "review and land with coop fork merge "+record.Fork.Fork.Name, "implementation and fork review complete", "canonical task stays in progress until exact landing"); err != nil {
			return ProjectionResult{}, err
		}
	case StateBlocked:
		if record.Fork.Phase != ForkAssignmentBlocking {
			record.Fork.Phase = ForkAssignmentBlocking
			record.Fork.ProjectionDigest = result.Digest
			record.Fork.UpdatedAt = time.Now().UTC()
			if err := lock.Write(record); err != nil {
				return ProjectionResult{}, err
			}
		}
		if canonical.State != StateBlocked {
			if err := MoveTaskDir(root, canonical, StateBlocked); err != nil {
				return ProjectionResult{}, err
			}
			canonical.Dir = filepath.Join(root, StateBlocked, id)
		}
		record.Fork.Phase = ForkAssignmentBlocked
		record.Fork.ProjectionDigest = result.Digest
		// A filled-in decision.md alone does not send the task back, so the step names the command.
		next := "answer it with coop tasks unblock " + id + ` "<answer>"; fork ` + record.Fork.Fork.Name + " then picks it up on its next pass"
		if err := NormalizeTaskState(id, canonical.Dir, "blocked in fork "+record.Fork.Fork.Name, next, "fork synced its blocked state", "assignment is retained"); err != nil {
			return ProjectionResult{}, err
		}
	case StateInProgress:
		record.Fork.Phase = ForkAssignmentPaused
		record.Fork.ProjectionDigest = result.Digest
	default:
		return ProjectionResult{}, fmt.Errorf("assigned projection ended in unsupported state %s", result.State)
	}
	record.Fork.UpdatedAt = time.Now().UTC()
	if err := lock.Write(record); err != nil {
		return ProjectionResult{}, err
	}
	// Keep the receipt through the owner checkpoint. A restart before
	// that write must still recognize work already installed in the fork.
	if command {
		if err := removePendingReviewRecord(queue, id); err != nil {
			return ProjectionResult{}, err
		}
	}
	if cannotBothStand {
		// Named last: a blocked hand-back moved the project's folder above. The fork's file by the
		// path the resume names it (resumeProjectedTaskFile).
		result.TaskCopiesDiffer = &TaskCopiesDifferError{
			ID: id, Project: filepath.Join(canonical.Dir, "task.md"), Fork: filepath.Join(expected.Projection, result.State, id, "task.md"),
		}
	}
	return result, nil
}

// snapshotForkProjection securely copies and verifies the mutable projection once into host-owned
// state. Acceptance hashes and synchronizes these exact bytes, never a second read of the sandbox
// tree after recording its digest.
func snapshotForkProjection(authorityRepo, root, id string, expected ForkTaskOwner, projection *os.Root) (ProjectionResult, string, error) {
	before, err := validateForkProjectionOpened(root, id, expected, projection)
	if err != nil {
		return ProjectionResult{}, "", err
	}
	// The snapshot is made and filled through the fork records' own folders, never by name; callers
	// remove it by path once it is hashed.
	snapshots := filepath.Join(forkspace.StateDir(authorityRepo), "projection-snapshots")
	state, err := openStateRoot(authorityRepo, snapshots, true)
	if err != nil {
		return ProjectionResult{}, "", err
	}
	defer state.Close()
	tmpName, err := forkspace.MkdirTempIn(state, "."+expected.AssignmentID+"-")
	if err != nil {
		return ProjectionResult{}, "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = state.RemoveAll(tmpName)
		}
	}()
	snapshot := filepath.Join(snapshots, tmpName, id)
	taskRoot, err := openProjectedTask(projection, before.State, id)
	if err != nil {
		return ProjectionResult{}, "", err
	}
	copyErr := copyOpenedTreeInto(taskRoot, state, filepath.Join(tmpName, id))
	copyErr = errors.Join(copyErr, taskRoot.Close())
	if copyErr != nil {
		return ProjectionResult{}, "", copyErr
	}
	digest, err := hashProjectionTree(snapshot)
	if err != nil {
		return ProjectionResult{}, "", err
	}
	after, err := validateForkProjectionOpened(root, id, expected, projection)
	if err != nil {
		return ProjectionResult{}, "", err
	}
	if before.State != after.State || before.Digest != after.Digest || digest != before.Digest {
		return ProjectionResult{}, "", errors.New("task projection changed while the host captured it")
	}
	// Check the exact captured bytes acceptance will consume, not metadata
	// read separately from the mutable projection's digest. Recovery only
	// validates identity, so an unfinished done projection can still resume.
	if before.State == StateDone {
		if err := requireCurrentCompletedChecklist(snapshot); err != nil {
			return ProjectionResult{}, "", err
		}
	}
	before.Item.Dir = snapshot
	before.Digest = digest
	cleanup = false
	return before, snapshot, nil
}

// ProjectionQueueRel is a recorded projection's path inside the fork workspace, as
// forkProjectionRel checks it. Below the workspace a projection is
// .coop/task-executions/<generation>/<assignment>/<leaf>: those box-writable parts are taken as
// text and never followed, and only the host-owned workspace above them is matched, by folder.
func ProjectionQueueRel(workspace, projection string) (string, error) {
	recorded, rel := filepath.Clean(projection), ""
	for range 5 {
		rel = filepath.Join(filepath.Base(recorded), rel)
		recorded = filepath.Dir(recorded)
	}
	if !strings.HasPrefix(rel, filepath.Join(".coop", "task-executions")+string(filepath.Separator)) ||
		!box.SameFolder(recorded, workspace) {
		return "", errors.New("task projection is outside its fork workspace")
	}
	return rel, nil
}

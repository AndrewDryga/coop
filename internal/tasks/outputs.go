package tasks

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// PrepareQueueMounts makes the empty mount points of optional projects
// as the host user, before a container runtime can create them as root.
// Never recreate a missing assignment.
func (l *TaskLease) PrepareQueueMounts(workspace string, roots []string) error {
	return ensureQueueMounts(workspace, roots, l.root)
}

// PrepareSessionQueues creates empty mountpoints for a session's optional members.
func PrepareSessionQueues(workspace string, roots []string) error {
	return ensureQueueMounts(workspace, roots, "")
}
func ensureQueueMounts(workspace string, roots []string, assigned string) error {
	base, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer base.Close()
	for _, root := range roots {
		if root == assigned {
			continue
		}
		rel, ok := pathBelow(workspace, root)
		if !ok || rel == "." {
			return errors.New("invalid task queue path")
		}
		dir, err := ensureRealSubroot(base, rel, 0755)
		if err != nil {
			return err
		}
		dir.Close()
	}
	return nil
}

// TaskOutputs is one launch's private copy of the three folders the worker
// can edit directly. The channel serializes publication with task moves.
// Only the children are mounted. Neither this parent nor the lease is shared.
type TaskOutputs struct {
	check  func(string) error
	task   *os.Root
	verify func() error
	source *os.Root
	dir    string
	base   map[string]outputVersion
	sealed bool
}

type outputVersion struct {
	kind   os.FileMode
	sum    [sha256.Size]byte
	exists bool
}

var outputFolders = [...]string{"artifacts", "screenshots", "tmp"}

// PrepareOutputs records a baseline after the host's repository copy has
// omitted secrets and private paths. Never seed it by copying the raw queue.
func (l *TaskLease) PrepareOutputs(dir string, check func(string) error) (*TaskOutputs, error) {
	return prepareOutputs(dir, l.assignedTask, check, func() error { return l.CheckAssignment(l.root, l.id, StateInProgress) })
}

func prepareOutputs(dir string, task *os.Root, check func(string) error, verify func() error) (*TaskOutputs, error) {
	if err := verify(); err != nil {
		return nil, err
	}
	dst, _, err := openProjectionRoot(dir)
	if err != nil {
		return nil, err
	}
	defer dst.Close()
	for _, name := range outputFolders {
		if err := dst.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	versions, err := outputVersions(dst)
	if err != nil {
		return nil, err
	}
	for path, version := range versions {
		parent, err := openRealSubroot(task, filepath.Dir(path))
		if err != nil {
			return nil, err
		}
		current, _, err := readOutput(parent, filepath.Base(path))
		parent.Close()
		if err != nil || current != version {
			return nil, fmt.Errorf("task output %q changed during launch", path)
		}
	}
	return &TaskOutputs{task: task, verify: verify, dir: dir, base: versions, check: check}, verify()
}

// The worker can rename a file while the host reads it. Check the opened
// inode, link count, byte bound and final size before using its contents.
func readOutput(parent *os.Root, name string) (outputVersion, []byte, error) {
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return outputVersion{}, nil, nil
	}
	if err != nil {
		return outputVersion{}, nil, err
	}
	if info.IsDir() {
		return outputVersion{kind: os.ModeDir, exists: true}, nil, nil
	}
	before, err := projectionRootRegular(parent, name)
	if err != nil {
		return outputVersion{}, nil, err
	}
	file, err := parent.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return outputVersion{}, nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return outputVersion{}, nil, errors.New("task output changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(file, before.Size()+1))
	if err != nil {
		return outputVersion{}, nil, err
	}
	after, err := projectionRootRegular(parent, name)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) || int64(len(data)) != before.Size() || after.Size() != before.Size() {
		return outputVersion{}, nil, errors.New("task output changed while reading")
	}
	return outputVersion{kind: before.Mode().Perm() & 0111, sum: sha256.Sum256(data), exists: true}, data, nil
}

func outputVersions(root *os.Root) (map[string]outputVersion, error) {
	return scanOutputs(root, false)
}

func scanOutputs(root *os.Root, durableOnly bool) (map[string]outputVersion, error) {
	versions := map[string]outputVersion{}
	var total int64
	err := walkOpenedProjectionRoot(root, func(rel string, parent *os.Root, name string, info os.FileInfo) error {
		if durableOnly && rel == "tmp" && info.IsDir() {
			return fs.SkipDir
		}
		first, _, _ := strings.Cut(rel, string(filepath.Separator))
		if !slices.Contains(outputFolders[:], first) || rel == first && !info.IsDir() {
			return fmt.Errorf("unexpected task output %q", rel)
		}
		if rel == first {
			return nil
		}
		version, body, err := readOutput(parent, name)
		if err != nil {
			return err
		}
		if !version.exists || version.kind.IsDir() != info.IsDir() {
			return fmt.Errorf("task output %q changed", rel)
		}
		total += int64(len(body))
		if total > projectionMaxTotalBytes {
			return errors.New("assigned task outputs exceed the projection byte limit")
		}
		versions[rel] = version
		return nil
	})
	return versions, err
}

// Seal permanently disconnects this launch, including open guest descriptors.
// A successful move ends the assignment even when a later normalization fails.
func (o *TaskOutputs) Seal() { o.sealed = true }

// Flush copies changes only. A new or edited host file that the worker did
// not touch survives. A conflict leaves the private copy intact for recovery.
// Retrying after a partial publication accepts an already identical result.
func (o *TaskOutputs) Flush() error { return o.flush(false) }

// FlushCompletion keeps ordinary scratch available through finalization.
// If a build outgrew its copy budget, validate and save the durable folders
// independently. A failed move can still retry with the original scratch.
func (o *TaskOutputs) FlushCompletion() error { return o.flush(true) }

func (o *TaskOutputs) flush(completing bool) error {
	if o.sealed {
		return nil
	}
	src, info, err := openProjectionRoot(o.dir)
	if err != nil {
		return err
	}
	defer src.Close()
	if o.source != nil && !sameRootInfo(o.source, info) {
		return errors.New("session output folder changed")
	}
	next, err := outputVersions(src)
	if err != nil && completing {
		next, err = scanOutputs(src, true)
		if err == nil {
			for path, v := range o.base {
				if strings.HasPrefix(path, "tmp/") {
					next[path] = v
				}
			}
		}
	}
	if err != nil {
		return err
	}
	// Remove children before their parents, and create parents first.
	prior := slices.Sorted(maps.Keys(o.base))
	slices.Reverse(prior)
	var changes []string
	for _, path := range prior {
		if _, ok := next[path]; !ok {
			changes = append(changes, path)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(next)) {
		if next[path] != o.base[path] {
			changes = append(changes, path)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if err := o.verify(); err != nil {
		return err
	}
	if o.check != nil {
		for _, path := range changes {
			if err := o.check(path); err != nil {
				return err
			}
		}
	}
	for _, path := range changes {
		if err := o.verify(); err != nil {
			return err
		}
		if err := o.publish(src, path, next[path]); err != nil {
			return fmt.Errorf("save task output %s: %w", path, err)
		}
		// A later path can conflict. A retry must see this publication even
		// if the worker puts this file back to its original contents.
		if version, ok := next[path]; ok {
			o.base[path] = version
		} else {
			delete(o.base, path)
		}
	}
	return nil
}

func (o *TaskOutputs) publish(src *os.Root, path string, want outputVersion) error {
	dir, name := filepath.Split(path)
	dst, err := openRealSubroot(o.task, dir)
	if errors.Is(err, os.ErrNotExist) {
		if !want.exists {
			return nil
		}
		if o.base[path].exists {
			return errors.New("parent removed on the host")
		}
		dst, err = ensureRealSubroot(o.task, dir, 0755)
	}
	if err != nil {
		return err
	}
	defer dst.Close()
	current, _, err := readOutput(dst, name)
	if err != nil {
		return err
	}
	if current == want {
		return nil
	}
	if current != o.base[path] {
		return errors.New("also changed on the host, both versions kept")
	}
	if !want.exists {
		return o.replaceOutput(dst, name, "", current, want)
	}
	if want.kind.IsDir() {
		return dst.Mkdir(name, 0755)
	}
	parent, err := openRealSubroot(src, dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	got, body, err := readOutput(parent, name)
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("still changing, retry when the writer stops")
	}
	mode := os.FileMode(0600)
	if current.exists {
		info, err := projectionRootRegular(dst, name)
		if err != nil {
			return err
		}
		mode = info.Mode().Perm() & 0666
	}
	return stageTaskFile(dst, name, body, mode|want.kind, func(tmp string) error {
		// Reading and syncing a large draft may take time. Recheck the
		// destination and assignment after staging, just before publication.
		if o.check != nil {
			if err := o.check(path); err != nil {
				return err
			}
		}
		latest, _, err := readOutput(dst, name)
		if err != nil {
			return err
		}
		if latest != current {
			return errors.New("also changed on the host, both versions kept")
		}
		return o.replaceOutput(dst, name, tmp, current, want)
	})
}

// A host editor does not take the task lease. Check the version actually
// displaced by the operation. An interrupted exchange leaves the new file
// in place and the prior entry beside it under the named staging prefix.
func (o *TaskOutputs) replaceOutput(dst *os.Root, name, staged string, current, want outputVersion) error {
	dir, err := dst.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	var candidate os.FileInfo
	if staged != "" {
		candidate, err = projectionRootRegular(dst, staged)
		if err != nil {
			return err
		}
	}
	if err := o.verify(); err != nil {
		return err
	}
	fd := int(dir.Fd())
	if !current.exists {
		if err := dst.Link(staged, name); err != nil {
			return err
		}
		if err := dst.Remove(staged); err != nil {
			return err
		}
		if err := o.verify(); err != nil {
			_, undo := withdrawOutput(dst, fd, name, candidate, want)
			return errors.Join(err, undo)
		}
		return nil
	}
	held := staged
	if staged != "" {
		err = safefile.Exchange(fd, staged, fd, name)
	} else {
		held = previousOutputName(name)
		err = safefile.RenameNew(fd, name, fd, held)
	}
	if err != nil {
		return err
	}
	before, known := stampIn(dst, held)
	actual, _, err := readOutput(dst, held)
	if actual != current || !known || !before.present {
		err = errors.Join(errors.New("also changed on the host, both versions kept"), err)
	}
	if err == nil {
		err = o.verify()
	}
	// A host writer may still hold the old descriptor during validation.
	if after, ok := stampIn(dst, held); !ok || before != after {
		err = errors.Join(err, errors.New("also changed on the host, both versions kept"))
	}
	if err == nil {
		err = dst.Remove(held)
		if err == nil {
			return nil
		}
	}
	// Never swap back blindly. A second editor save or deletion wins.
	if staged != "" {
		removed, undo := withdrawOutput(dst, fd, name, candidate, want)
		err = errors.Join(err, undo)
		if !removed {
			return fmt.Errorf("previous entry kept as %s: %w", held, err)
		}
	}
	if restore := safefile.RenameNew(fd, held, fd, name); restore != nil {
		return fmt.Errorf("previous entry kept as %s: %w", held, errors.Join(err, restore))
	}
	return err
}

func previousOutputName(name string) string {
	if len(name) > 200 {
		name = fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
	}
	return "." + name + ".coop-previous-" + randid.Hex(12)
}

func withdrawOutput(dst *os.Root, fd int, name string, candidate os.FileInfo, want outputVersion) (bool, error) {
	slot := previousOutputName(name)
	if err := safefile.RenameNew(fd, name, fd, slot); err != nil {
		return false, err
	}
	got, _, err := readOutput(dst, slot)
	info, statErr := dst.Lstat(slot)
	if err == nil && statErr == nil && os.SameFile(info, candidate) && info.Mode() == candidate.Mode() && got == want {
		if err := dst.Remove(slot); err != nil {
			return true, fmt.Errorf("withdrawn output kept as %s: %w", slot, err)
		}
		return true, nil
	}
	if restore := safefile.RenameNew(fd, slot, fd, name); restore != nil {
		return false, fmt.Errorf("another edit kept as %s: %w", slot, restore)
	}
	return false, errors.New("a newer host save was preserved")
}

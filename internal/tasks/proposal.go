package tasks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

const (
	forkProposalVersion    = 1
	forkProposalFileLimit  = TaskProposalFileLimit
	forkProposalCountLimit = 32
	forkProposalTotalLimit = 1 << 20
)

type ForkProposalKind string

const (
	ForkProposalTask    ForkProposalKind = "task"
	ForkProposalBacklog ForkProposalKind = "backlog"
)

// ForkTaskProposal is the only sandbox-writable discovered-work contract. Destination paths are
// absent by design: kind selects todo/backlog and the host binds it to the assignment's queue.
type ForkTaskProposal struct {
	Version    int              `json:"version"`
	ID         string           `json:"id"`
	Kind       ForkProposalKind `json:"kind"`
	Title      string           `json:"title"`
	Context    string           `json:"context"`
	Acceptance string           `json:"acceptance"`
	Approach   string           `json:"approach"`
	Subtasks   []string         `json:"subtasks"`
	NotBefore  string           `json:"not_before,omitempty"` // as written; kind task only
}

type ImportedForkProposal struct {
	TaskID string
	Kind   ForkProposalKind
}

func ForkProposalOutbox(owner ForkTaskOwner) string {
	return filepath.Join(filepath.Dir(owner.Projection), "proposals")
}

func ForkProposalOutboxRel(workspace string, owner ForkTaskOwner) (string, error) {
	return ProjectionQueueRel(workspace, ForkProposalOutbox(owner))
}

func validProposalText(value string, allowNewlines bool, limit int) bool {
	if strings.TrimSpace(value) == "" || len(value) > limit || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r == '\r' || r == 0 || unicode.IsControl(r) && !(allowNewlines && (r == '\n' || r == '\t')) {
			return false
		}
	}
	return true
}

func validateForkTaskProposal(proposal ForkTaskProposal) error {
	if proposal.Version != forkProposalVersion || !validAssignmentID(proposal.ID) {
		return errors.New("fork task proposal requires version 1 and a 32-character lowercase hex id")
	}
	if proposal.Kind != ForkProposalTask && proposal.Kind != ForkProposalBacklog {
		return errors.New("kind must be task or backlog")
	}
	if !validProposalText(proposal.Title, false, TaskTitleLimit) || slugify(proposal.Title) == "" {
		return fmt.Errorf("title must be %s, and contain a letter or digit for its task id", TaskTextRequirement(false, TaskTitleLimit))
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"context", proposal.Context},
		{"acceptance", proposal.Acceptance},
		{"approach", proposal.Approach},
	} {
		if !validProposalText(field.value, true, TaskBlockLimit) {
			return fmt.Errorf("%s must be %s", field.name, TaskTextRequirement(true, TaskBlockLimit))
		}
	}
	if len(proposal.Subtasks) == 0 || len(proposal.Subtasks) > TaskListLimit {
		return fmt.Errorf("subtasks needs 1 to %d entries", TaskListLimit)
	}
	for i, subtask := range proposal.Subtasks {
		if !validProposalText(subtask, false, TaskLineLimit) {
			return fmt.Errorf("subtasks[%d] must be %s", i, TaskTextRequirement(false, TaskLineLimit))
		}
	}
	if proposal.NotBefore != "" {
		// As coop backlog add has no --not-before: an idea in the backlog has no start to hold back.
		if proposal.Kind != ForkProposalTask {
			return errors.New("not_before is for kind task only: an idea in the backlog has no start to hold back")
		}
		if _, err := parseNotBefore(proposal.NotBefore); err != nil {
			return errNotBeforeFormat
		}
	}
	return nil
}

func decodeForkTaskProposal(data []byte) (ForkTaskProposal, error) {
	var proposal ForkTaskProposal
	if err := decodeStrictTaskJSON(io.LimitReader(bytes.NewReader(data), forkProposalFileLimit+1), &proposal, "fork task proposal"); err != nil {
		return ForkTaskProposal{}, err
	}
	if err := validateForkTaskProposal(proposal); err != nil {
		return ForkTaskProposal{}, err
	}
	return proposal, nil
}

// openSubrootNoWait opens the folder name in root as an os.Root. os.Root.OpenRoot waits on a FIFO
// that a box swaps in after the folder was checked, so the folder is opened O_DIRECTORY|O_NONBLOCK
// first, which fails at once on anything else, and the root is opened through that descriptor's
// own name, never the folder's name again.
func openSubrootNoWait(root *os.Root, name string) (*os.Root, error) {
	dir, err := root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	descriptor := fmt.Sprintf("/dev/fd/%d", dir.Fd())
	if runtime.GOOS == "linux" {
		descriptor = fmt.Sprintf("/proc/self/fd/%d", dir.Fd())
	}
	return os.OpenRoot(descriptor)
}

func openRealSubroot(base *os.Root, rel string) (*os.Root, error) {
	return realSubroot(base, rel, false, 0)
}

func ensureRealSubroot(base *os.Root, rel string, mode os.FileMode) (*os.Root, error) {
	return realSubroot(base, rel, true, mode)
}

func realSubroot(base *os.Root, rel string, create bool, mode os.FileMode) (*os.Root, error) {
	rel = filepath.Clean(rel)
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("rooted task path escapes its workspace")
	}
	if rel == "." {
		return base.OpenRoot(".")
	}
	root := base
	for component := range strings.SplitSeq(rel, string(filepath.Separator)) {
		next, err := realChild(root, component, create, mode)
		if root != base {
			root.Close()
		}
		if err != nil {
			return nil, err
		}
		root = next
	}
	return root, nil
}

func realChild(root *os.Root, component string, create bool, mode os.FileMode) (*os.Root, error) {
	if component == "" || component == "." || component == ".." {
		return nil, errors.New("invalid rooted task path component")
	}
	before, err := root.Lstat(component)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := root.Mkdir(component, mode); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		before, err = root.Lstat(component)
	}
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%q is a link or not a real directory", component)
	}
	next, err := openSubrootNoWait(root, component)
	if err != nil {
		return nil, err
	}
	after, err := next.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		next.Close()
		if err != nil {
			return nil, err
		}
		if create {
			return nil, errors.New("rooted task path changed while creating")
		}
		return nil, errors.New("rooted task path changed while opening")
	}
	return next, nil
}

func ensureForkProposalOutbox(authorityRepo string, owner ForkTaskOwner) error {
	workspace, err := forkspace.OpenGenerationWorkspaceRoot(authorityRepo, owner.Fork)
	if err != nil {
		return err
	}
	defer workspace.Close()
	rel, err := forkProposalParentRel(authorityRepo, owner)
	if err != nil {
		return err
	}
	parent, err := openRealSubroot(workspace, rel)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := parent.Mkdir("proposals", 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	before, err := parent.Lstat("proposals")
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		if err != nil {
			return err
		}
		return errors.New("fork proposal outbox is not a real directory")
	}
	opened, err := openSubrootNoWait(parent, "proposals")
	if err != nil {
		return err
	}
	defer opened.Close()
	after, err := opened.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		if err != nil {
			return err
		}
		return errors.New("fork proposal outbox changed while opening")
	}
	return nil
}

func openForkProposalOutbox(authorityRepo string, owner ForkTaskOwner) (*os.Root, error) {
	workspace, err := forkspace.OpenGenerationWorkspaceRoot(authorityRepo, owner.Fork)
	if err != nil {
		return nil, err
	}
	defer workspace.Close()
	rel, err := forkProposalOutboxRel(authorityRepo, owner)
	if err != nil {
		return nil, err
	}
	return openRealSubroot(workspace, rel)
}

func forkProjectionRel(authorityRepo string, owner ForkTaskOwner) (string, error) {
	if !validAssignmentID(owner.AssignmentID) || !forkspace.ValidExistingName(owner.Fork.Name) ||
		!forkspace.ValidGeneration(owner.Fork.Generation) {
		return "", errors.New("invalid fork projection identity")
	}
	workspace := forkspace.Workspace(authorityRepo, owner.Fork.Name)
	rel := filepath.Join(".coop", "task-executions", string(owner.Fork.Generation), owner.AssignmentID, "tasks")
	// The parts below the workspace are box-writable, so they are matched as text and never
	// followed; only the host-owned workspace is matched by folder, since the recorded path keeps
	// the spelling it was written in (box.SameFolder). Callers open rel under the workspace they
	// derive, never this path.
	recorded, ok := strings.CutSuffix(filepath.Clean(owner.Projection), string(filepath.Separator)+rel)
	if !ok || !box.SameFolder(recorded, workspace) {
		return "", errors.New("fork projection path does not match its host-owned assignment")
	}
	return rel, nil
}

// forkProjectionQueue is the projection's folder as a loop names its queue: the path forkProjectionRel
// checks, below the fork's workspace.
func forkProjectionQueue(authorityRepo string, owner ForkTaskOwner) (string, error) {
	rel, err := forkProjectionRel(authorityRepo, owner)
	if err != nil {
		return "", err
	}
	return filepath.Join(forkspace.Workspace(authorityRepo, owner.Fork.Name), rel), nil
}

func forkProposalParentRel(authorityRepo string, owner ForkTaskOwner) (string, error) {
	projection, err := forkProjectionRel(authorityRepo, owner)
	if err != nil {
		return "", err
	}
	return filepath.Dir(projection), nil
}

func forkProposalOutboxRel(authorityRepo string, owner ForkTaskOwner) (string, error) {
	parent, err := forkProposalParentRel(authorityRepo, owner)
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, "proposals"), nil
}

// readForkProposalFile reads the proposal name in an outbox and returns the status of the file it
// read, which a caller compares when it later moves or removes that file. The fork's box can write
// the outbox, and the host renames an imported proposal away under the fork's lock, while coop fork
// rm, coop fork merge and --fresh read it without that lock (ReadForkTaskStateSummary). So a
// proposal replaced or removed during the read is looked up again (forkspace.ReadSettled), not
// refused for its link count.
func readForkProposalFile(folder forkspace.RecordFolder, name string) ([]byte, os.FileInfo, error) {
	var status os.FileInfo
	data, err := forkspace.ReadSettled("fork task proposal", func() (data []byte, err error) {
		data, status, err = readForkProposalFileOnce(folder, name)
		return data, err
	})
	if err != nil {
		return nil, nil, err
	}
	return data, status, nil
}

func readForkProposalFileOnce(folder forkspace.RecordFolder, name string) ([]byte, os.FileInfo, error) {
	before, err := folder.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if forkspace.NoLinkLeft(before) {
		return nil, nil, forkspace.ErrRecordChanged
	}
	stat, ok := before.Sys().(*syscall.Stat_t)
	if !ok || !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 || stat.Nlink != 1 ||
		before.Size() < 0 || before.Size() > forkProposalFileLimit {
		return nil, nil, errors.New("fork task proposal is not a bounded single-link regular file")
	}
	f, err := folder.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(before, after) {
		return nil, nil, forkspace.ErrRecordChanged // replaced between the lookup and the open
	}
	data, err := io.ReadAll(io.LimitReader(f, forkProposalFileLimit+1))
	if err != nil || len(data) > forkProposalFileLimit {
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errors.New("fork task proposal exceeds its size limit")
	}
	return data, before, nil
}

func proposalDigest(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func ownerForProposalIndex(index ForkAssignmentIndex) (ForkTaskOwner, error) {
	record, ok, err := ReadTaskOwnerRecord(index.CanonicalRoot, index.Task.Ref.ID)
	if err != nil || !ok || record.Fork == nil || record.Fork.Fork != index.Fork ||
		record.Fork.AssignmentID != index.AssignmentID || record.Task == nil || !sameTaskInstance(*record.Task, index.Task) {
		return ForkTaskOwner{}, errors.Join(err, errors.New("fork proposal assignment no longer matches canonical authority"))
	}
	return *record.Fork, nil
}

func proposalTaskFiles(record ForkProposalRecord) (map[string]string, error) {
	proposal := *record.Proposal
	values := map[string]string{
		"Context":             proposal.Context,
		"Acceptance criteria": proposal.Acceptance,
		"Approach":            proposal.Approach,
	}
	queue, err := os.OpenRoot(record.CanonicalRoot)
	if err != nil {
		return nil, err
	}
	defer queue.Close()
	template, err := loadTaskTemplate(queue)
	if err != nil {
		return nil, err
	}
	files, err := newTaskFiles(template, record.Task.Ref.ID, proposal.Title, record.CreatedAt.Format(time.RFC3339), values, proposal.Subtasks)
	if err != nil {
		return nil, err
	}
	files["task.md"] = taskHeader{notBefore: proposal.NotBefore}.apply(files["task.md"])
	return files, nil
}

func proposalTaskIdentity(record ForkProposalRecord) taskIdentityRecord {
	return taskIdentityRecord{Version: taskIdentityVersion, ID: record.Task.Ref.TaskID, CreatedAt: record.CreatedAt}
}

func exactImportedProposal(record ForkProposalRecord) (Item, bool, error) {
	item, ok, err := CurrentTask(record.CanonicalRoot, record.Task.Ref.ID)
	if err != nil {
		return Item{}, false, err
	}
	backlogItems, err := ReadBacklog(record.CanonicalRoot)
	if err != nil {
		return Item{}, false, err
	}
	for _, backlog := range backlogItems {
		if backlog.ID != record.Task.Ref.ID {
			continue
		}
		if ok {
			return Item{}, false, fmt.Errorf("proposal task id %s exists in both lifecycle and backlog", record.Task.Ref.ID)
		}
		item, ok = backlog, true
		break
	}
	if !ok {
		return Item{}, false, nil
	}
	instance, err := ReadTaskInstance(record.CanonicalRoot, item)
	if err != nil || instance.Ref != record.Task.Ref {
		return Item{}, false, errors.Join(err, fmt.Errorf("proposal task id %s collides with another task", record.Task.Ref.ID))
	}
	if record.Phase == ForkProposalImported && !instance.Generation.SameInstanceAs(record.Task.Generation) {
		return Item{}, false, errors.New("imported proposal task was replaced")
	}
	return item, true, nil
}

func verifyProposalQueue(record ForkProposalRecord) error {
	queue, err := readQueueIdentity(record.CanonicalRoot)
	if err != nil {
		return err
	}
	if queue.ID != record.QueueID || record.Task.Ref.QueueID != record.QueueID {
		return errors.New("fork proposal canonical queue identity changed")
	}
	return nil
}

func materializeForkProposal(record ForkProposalRecord) (ForkProposalRecord, bool, error) {
	if record.Phase == ForkProposalImported {
		_, ok, err := exactImportedProposal(record)
		return record, false, errors.Join(err, func() error {
			if !ok && err == nil {
				return errors.New("imported proposal canonical task is missing")
			}
			return nil
		}())
	}
	if err := verifyProposalQueue(record); err != nil {
		return record, false, err
	}
	authority, err := lockLeaseAuthority(record.CanonicalRoot, record.Task.Ref.ID, true, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return record, false, fmt.Errorf("proposal task %s is busy in another controller", record.Task.Ref.ID)
		}
		return record, false, err
	}
	defer unlockLeaseFile(authority)
	if item, imported, err := exactImportedProposal(record); err != nil || imported {
		if err != nil {
			return record, false, err
		}
		instance, err := ReadTaskInstance(record.CanonicalRoot, item)
		if err != nil {
			return record, false, err
		}
		next := record
		next.Task = instance
		next.Phase = ForkProposalImported
		next.UpdatedAt = time.Now().UTC()
		return next, true, nil
	}
	if pathExists(filepath.Join(record.CanonicalRoot, StateBacklog, record.Task.Ref.ID)) {
		return record, false, fmt.Errorf("proposal task id %s collides with a backlog item", record.Task.Ref.ID)
	}
	files, err := proposalTaskFiles(record)
	if err != nil {
		return record, false, err
	}
	identityBody, err := json.Marshal(proposalTaskIdentity(record))
	if err != nil {
		return record, false, err
	}
	files[TaskIdentityFile] = string(identityBody) + "\n"
	destinationState := StateTodo
	if record.Proposal.Kind == ForkProposalBacklog {
		destinationState = StateBacklog
	}
	files["log.md"] += taskLogNote(transitionAt("new", destinationState, record.CreatedAt))
	if err := publishProposalTask(record.CanonicalRoot, destinationState, record.ProposalID, record.Task.Ref.ID, files); err != nil {
		if _, imported, inspectErr := exactImportedProposal(record); inspectErr != nil || !imported {
			return record, false, errors.Join(err, inspectErr)
		}
	}
	target := filepath.Join(record.CanonicalRoot, destinationState, record.Task.Ref.ID)
	item := Item{ID: record.Task.Ref.ID, State: destinationState, Dir: target}
	instance, err := ReadTaskInstance(record.CanonicalRoot, item)
	if err != nil || instance.Ref != record.Task.Ref {
		return record, false, errors.Join(err, errors.New("imported proposal task identity changed during publication"))
	}
	next := record
	next.Task = instance
	next.Phase = ForkProposalImported
	next.UpdatedAt = time.Now().UTC()
	return next, true, nil
}

// publishProposalTask writes an imported proposal's files into a folder staged in the canonical
// queue, then moves it into its state folder. A box can write that queue, so every step goes
// through a handle on a folder checked to be real, never by path: a link planted for the queue's
// folders or the staged one makes the import fail and writes nothing outside the queue.
func publishProposalTask(canonicalRoot, state, proposalID, id string, files map[string]string) error {
	queue, err := OpenTaskMetadataRoot(canonicalRoot)
	if err != nil {
		return err
	}
	defer queue.Close()
	for _, st := range append(slices.Clone(TaskStates), state) {
		dir, err := ensureRealSubroot(queue, st, 0o755)
		if err != nil {
			return err
		}
		dir.Close()
	}
	staging, err := ensureRealSubroot(queue, ".coop-proposal-staging", 0o700)
	if err != nil {
		return err
	}
	defer staging.Close()
	var name string
	for attempt := 0; ; attempt++ {
		name = fmt.Sprintf(".%s-%d-%d-%d", proposalID, os.Getpid(), time.Now().UnixNano(), attempt)
		if err = staging.Mkdir(name, 0o700); err == nil || !errors.Is(err, os.ErrExist) || attempt == 99 {
			break
		}
	}
	if err != nil {
		return err
	}
	defer staging.RemoveAll(name)
	staged, err := openRealSubroot(staging, name)
	if err != nil {
		return err
	}
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if err := AtomicWriteTaskFile(staged, file, []byte(files[file])); err != nil {
			staged.Close()
			return err
		}
	}
	if err := staged.Close(); err != nil {
		return err
	}
	// Staged private, published with the mode coop tasks add gives a task folder.
	if err := staging.Chmod(name, 0o755); err != nil {
		return err
	}
	destination, err := openRealSubroot(queue, state)
	if err != nil {
		return err
	}
	defer destination.Close()
	return renameFolderBetween(staging, name, destination, id)
}

func removeImportedProposalSource(authorityRepo string, owner ForkTaskOwner, record ForkProposalRecord) error {
	root, err := openForkProposalOutbox(authorityRepo, owner)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	name := record.ProposalID + ".json"
	data, before, err := readForkProposalFile(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if proposalDigest(data) != record.SourceDigest {
		return fmt.Errorf("fork task proposal %s was reused with different content", record.ProposalID)
	}
	tmp := fmt.Sprintf(".%s-imported-%d-%d", name, os.Getpid(), time.Now().UnixNano())
	if err := root.Rename(name, tmp); err != nil {
		return err
	}
	moved, err := root.Lstat(tmp)
	if err != nil || !os.SameFile(before, moved) {
		restoreErr := root.Rename(tmp, name)
		if err != nil {
			return errors.Join(err, restoreErr)
		}
		return errors.Join(errors.New("fork task proposal changed before removal"), restoreErr)
	}
	return root.Remove(tmp)
}

// importedLeftoverID is the proposal id in name when name is what removeImportedProposalSource
// renames an imported proposal to before it removes it: `.<id>.json-imported-<pid>-<nanos>`.
func importedLeftoverID(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, ".")
	if !ok {
		return "", false
	}
	id, tail, ok := strings.Cut(rest, ".json-imported-")
	if !ok || !validAssignmentID(id) {
		return "", false
	}
	pid, nanos, ok := strings.Cut(tail, "-")
	digits := func(s string) bool {
		return s != "" && strings.Trim(s, "0123456789") == ""
	}
	return id, ok && digits(pid) && digits(nanos)
}

// clearImportedLeftover removes name from the outbox when it is what a host process killed inside
// removeImportedProposalSource left behind: the leftover name of a proposal the host already
// imported, holding exactly the source that import recorded. The box can write the outbox, so the
// name alone proves nothing; anything else is left for the caller to refuse.
func clearImportedLeftover(root *os.Root, name string, records map[string]ForkProposalRecord) (bool, error) {
	id, ok := importedLeftoverID(name)
	if !ok {
		return false, nil
	}
	record, ok := records[id]
	if !ok || record.Phase != ForkProposalImported {
		return false, nil
	}
	data, before, err := readForkProposalFile(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil || proposalDigest(data) != record.SourceDigest {
		return false, nil
	}
	if after, err := root.Lstat(name); err != nil || !os.SameFile(before, after) {
		return false, nil
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, nil
}

func sourceMatchesRecord(authorityRepo string, owner ForkTaskOwner, record ForkProposalRecord, required bool) error {
	root, err := openForkProposalOutbox(authorityRepo, owner)
	if err != nil {
		return err
	}
	defer root.Close()
	data, _, err := readForkProposalFile(root, record.ProposalID+".json")
	if errors.Is(err, os.ErrNotExist) && !required {
		return nil
	}
	if err != nil {
		return err
	}
	if proposalDigest(data) != record.SourceDigest {
		return fmt.Errorf("fork task proposal %s changed after host preparation", record.ProposalID)
	}
	return nil
}

func reconcileForkProposalRecord(authorityRepo string, owner ForkTaskOwner, record ForkProposalRecord, requireSource bool) (ImportedForkProposal, bool, error) {
	if owner.Fork != record.Fork || owner.AssignmentID != record.AssignmentID || owner.Projection == "" {
		return ImportedForkProposal{}, false, errors.New("fork proposal record does not match its assignment")
	}
	if record.Phase == ForkProposalPrepared {
		if err := sourceMatchesRecord(authorityRepo, owner, record, requireSource); err != nil {
			return ImportedForkProposal{}, false, err
		}
	}
	next, transitioned, err := materializeForkProposal(record)
	if err != nil {
		return ImportedForkProposal{}, false, err
	}
	if transitioned {
		if err := updateForkProposalRecord(authorityRepo, record, next); err != nil {
			return ImportedForkProposal{}, false, err
		}
		record = next
	}
	if err := removeImportedProposalSource(authorityRepo, owner, record); err != nil {
		return ImportedForkProposal{}, false, err
	}
	return ImportedForkProposal{
		TaskID: record.Task.Ref.ID,
		Kind: func() ForkProposalKind {
			if record.Proposal != nil {
				return record.Proposal.Kind
			}
			return ""
		}(),
	}, transitioned, nil
}

func newForkProposalRecord(index ForkAssignmentIndex, proposal ForkTaskProposal, data []byte) (ForkProposalRecord, error) {
	queue, err := readQueueIdentity(index.CanonicalRoot)
	if err != nil {
		return ForkProposalRecord{}, err
	}
	if queue.ID != index.Task.Ref.QueueID {
		return ForkProposalRecord{}, errors.New("fork proposal assignment queue identity changed")
	}
	taskIdentity := newDurableIdentity()
	local := time.Now()
	now := local.UTC()
	// The ID's date is local, as createTaskFolderIn's is; the record's times stay UTC.
	readableID := local.Format("2006-01-02") + "-" + slugify(proposal.Title) + "-" + proposal.ID[:8]
	copyProposal := proposal
	record := ForkProposalRecord{
		Version: forkProposalRecordVersion, Fork: index.Fork, AssignmentID: index.AssignmentID,
		CanonicalRoot: index.CanonicalRoot, QueueID: queue.ID, ProposalID: proposal.ID,
		SourceDigest: proposalDigest(data),
		Task:         TaskInstance{Ref: TaskRef{QueueID: queue.ID, TaskID: taskIdentity, ID: readableID}},
		Phase:        ForkProposalPrepared, Proposal: &copyProposal, CreatedAt: now, UpdatedAt: now,
	}
	return record, validateForkProposalRecord(record)
}

func scanForkProposalOutbox(authorityRepo string, index ForkAssignmentIndex, owner ForkTaskOwner, existing []ForkProposalRecord) ([]ImportedForkProposal, error) {
	root, err := openForkProposalOutbox(authorityRepo, owner)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := readDirBounded(root, forkProposalCountLimit)
	if err != nil {
		return nil, fmt.Errorf("read fork proposal outbox: %w", err)
	}
	recordsByID := make(map[string]ForkProposalRecord, len(existing))
	for _, record := range existing {
		recordsByID[record.ProposalID] = record
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	total := 0
	var imported []ImportedForkProposal
	for _, entry := range entries {
		if cleared, err := clearImportedLeftover(root, entry.Name(), recordsByID); err != nil {
			return nil, fmt.Errorf("remove the leftover of imported fork task proposal %s: %w", entry.Name(), err)
		} else if cleared {
			continue
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			return nil, fmt.Errorf("fork proposal outbox contains unsupported entry %q", entry.Name())
		}
		data, _, err := readForkProposalFile(root, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read fork task proposal %s: %w", entry.Name(), err)
		}
		total += len(data)
		if total > forkProposalTotalLimit {
			return nil, fmt.Errorf("fork proposal outbox exceeds its %d-byte limit", forkProposalTotalLimit)
		}
		proposal, err := decodeForkTaskProposal(data)
		if err != nil {
			return nil, fmt.Errorf("validate fork task proposal %s: %w", entry.Name(), err)
		}
		if entry.Name() != proposal.ID+".json" {
			return nil, errors.New("fork task proposal filename must match its stable id")
		}
		record, exists := recordsByID[proposal.ID]
		if exists {
			if record.SourceDigest != proposalDigest(data) {
				return nil, fmt.Errorf("fork task proposal %s was reused with different content", proposal.ID)
			}
			result, transitioned, err := reconcileForkProposalRecord(authorityRepo, owner, record, true)
			if err != nil {
				return nil, err
			}
			if transitioned {
				imported = append(imported, result)
			}
			continue
		}
		record, err = newForkProposalRecord(index, proposal, data)
		if err != nil {
			return nil, err
		}
		if err := createForkProposalRecord(authorityRepo, record); err != nil {
			return nil, err
		}
		result, transitioned, err := reconcileForkProposalRecord(authorityRepo, owner, record, true)
		if err != nil {
			return nil, err
		}
		if transitioned {
			imported = append(imported, result)
		}
	}
	return imported, nil
}

// ImportForkProposals replays prepared host records and then captures new outbox entries for one
// exact generation. The fork lifecycle lock fences workspace replacement for the whole transaction.
func ImportForkProposals(authorityRepo string, identity forkspace.Identity) ([]ImportedForkProposal, error) {
	unlock, err := forkspace.LockState(authorityRepo, identity.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return importForkProposalsLocked(authorityRepo, identity)
}

// importForkProposalsLocked is ImportForkProposals for a caller that already holds the fork's
// lifecycle lock.
func importForkProposalsLocked(authorityRepo string, identity forkspace.Identity) ([]ImportedForkProposal, error) {
	if err := forkspace.ValidateGenerationWorkspace(authorityRepo, identity); err != nil {
		return nil, err
	}
	indexes, problems := IndexedForkAssignments(authorityRepo, identity)
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	owners := make(map[string]ForkTaskOwner, len(indexes))
	indexesByAssignment := make(map[string]ForkAssignmentIndex, len(indexes))
	for _, index := range indexes {
		owner, err := ownerForProposalIndex(index)
		if err != nil {
			return nil, err
		}
		owners[index.AssignmentID] = owner
		indexesByAssignment[index.AssignmentID] = index
	}
	records, problems := forkProposalRecords(authorityRepo, identity)
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	recordsByAssignment := make(map[string][]ForkProposalRecord)
	var imported []ImportedForkProposal
	for _, record := range records {
		owner, ok := owners[record.AssignmentID]
		if !ok {
			return nil, fmt.Errorf("fork proposal %s has no exact assignment", record.ProposalID)
		}
		index := indexesByAssignment[record.AssignmentID]
		if record.CanonicalRoot != index.CanonicalRoot || record.QueueID != index.Task.Ref.QueueID {
			return nil, errors.New("fork proposal record changed canonical queue authority")
		}
		result, transitioned, err := reconcileForkProposalRecord(authorityRepo, owner, record, false)
		if err != nil {
			return nil, err
		}
		if transitioned {
			imported = append(imported, result)
		}
		updated, errs := forkProposalRecordsForAssignment(authorityRepo, identity, record.AssignmentID)
		if len(errs) > 0 {
			return nil, errors.Join(errs...)
		}
		recordsByAssignment[record.AssignmentID] = updated
	}
	for _, index := range indexes {
		existing := recordsByAssignment[index.AssignmentID]
		if existing == nil {
			existing, problems = forkProposalRecordsForAssignment(authorityRepo, identity, index.AssignmentID)
			if len(problems) > 0 {
				return nil, errors.Join(problems...)
			}
		}
		results, err := scanForkProposalOutbox(authorityRepo, index, owners[index.AssignmentID], existing)
		if err != nil {
			return nil, err
		}
		imported = append(imported, results...)
	}
	return imported, nil
}

func forkProposalsDrained(authorityRepo string, identity forkspace.Identity) error {
	records, problems := forkProposalRecords(authorityRepo, identity)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	for _, record := range records {
		if record.Phase != ForkProposalImported {
			return errors.New("fork has an unfinished task proposal import")
		}
	}
	indexes, problems := IndexedForkAssignments(authorityRepo, identity)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	for _, index := range indexes {
		owner, err := ownerForProposalIndex(index)
		if err != nil {
			return err
		}
		imported := map[string]ForkProposalRecord{}
		for _, record := range records {
			if record.AssignmentID == index.AssignmentID {
				imported[record.ProposalID] = record
			}
		}
		drained, err := outboxDrained(authorityRepo, owner, imported)
		if err != nil {
			return err
		}
		if !drained {
			return fmt.Errorf("fork assignment %s has unimported task proposals", index.AssignmentID)
		}
	}
	return nil
}

// outboxDrained reports whether an assignment's outbox is empty once the leftover of a removal a
// killed host interrupted is cleared.
func outboxDrained(authorityRepo string, owner ForkTaskOwner, records map[string]ForkProposalRecord) (bool, error) {
	root, err := openForkProposalOutbox(authorityRepo, owner)
	if err != nil {
		return false, err
	}
	defer root.Close()
	entries, err := readDirBounded(root, forkProposalCountLimit)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		cleared, err := clearImportedLeftover(root, entry.Name(), records)
		if err != nil {
			return false, fmt.Errorf("remove the leftover of imported fork task proposal %s: %w", entry.Name(), err)
		}
		if !cleared {
			return false, nil
		}
	}
	return true, nil
}

func finalizeForkProposalRecords(authorityRepo string, index ForkAssignmentIndex) error {
	records, problems := forkProposalRecordsForAssignment(authorityRepo, index.Fork, index.AssignmentID)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	for _, record := range records {
		if record.Phase != ForkProposalImported {
			return errors.New("cannot finalize assignment with a prepared task proposal")
		}
		if _, ok, err := exactImportedProposal(record); err != nil || !ok {
			return errors.Join(err, errors.New("imported proposal task is missing before assignment finalization"))
		}
		if err := removeForkProposalRecord(authorityRepo, record); err != nil {
			return err
		}
	}
	_ = os.Remove(forkProposalAssignmentRecordRoot(authorityRepo, index.Fork, index.AssignmentID))
	return nil
}

func discardForkProposalsLocked(authorityRepo string, identity forkspace.Identity) error {
	records, problems := forkProposalRecords(authorityRepo, identity)
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	for _, record := range records {
		if item, exists, err := exactImportedProposal(record); err != nil {
			return err
		} else if exists && record.Phase == ForkProposalPrepared {
			instance, err := ReadTaskInstance(record.CanonicalRoot, item)
			if err != nil {
				return err
			}
			next := record
			next.Task = instance
			next.Phase = ForkProposalImported
			next.UpdatedAt = time.Now().UTC()
			if err := updateForkProposalRecord(authorityRepo, record, next); err != nil {
				return err
			}
			record = next
		}
		if err := removeForkProposalRecord(authorityRepo, record); err != nil {
			return err
		}
	}
	_ = os.RemoveAll(forkProposalRecordRoot(authorityRepo, identity))
	return nil
}

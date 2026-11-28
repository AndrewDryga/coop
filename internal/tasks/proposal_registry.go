package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

const (
	forkProposalRecordVersion = 1
	forkProposalRecordLimit   = 512 << 10
)

type ForkProposalPhase string

const (
	ForkProposalPrepared ForkProposalPhase = "prepared"
	ForkProposalImported ForkProposalPhase = "imported"
)

// ForkProposalRecord is host authority for one stable sandbox proposal. Imported receipts remain
// until the owning assignment lands or is explicitly discarded, so recreating a source file can
// never create a second canonical task.
type ForkProposalRecord struct {
	Version       int                `json:"version"`
	Fork          forkspace.Identity `json:"fork"`
	AssignmentID  string             `json:"assignment_id"`
	CanonicalRoot string             `json:"canonical_root"`
	QueueID       string             `json:"queue_id"`
	ProposalID    string             `json:"proposal_id"`
	SourceDigest  string             `json:"source_digest"`
	Task          TaskInstance       `json:"task"`
	Phase         ForkProposalPhase  `json:"phase"`
	Proposal      *ForkTaskProposal  `json:"proposal,omitempty"`
	CreatedAt     time.Time          `json:"created_at"`
	UpdatedAt     time.Time          `json:"updated_at"`
}

func forkProposalRecordRoot(repo string, identity forkspace.Identity) string {
	return filepath.Join(forkspace.StateDir(repo), "proposals", identity.Name+"."+string(identity.Generation))
}

func forkProposalAssignmentRecordRoot(repo string, identity forkspace.Identity, assignmentID string) string {
	return filepath.Join(forkProposalRecordRoot(repo, identity), assignmentID)
}

func validateForkProposalRecord(record ForkProposalRecord) error {
	if record.Version != forkProposalRecordVersion ||
		!forkspace.ValidExistingName(record.Fork.Name) || !forkspace.ValidGeneration(record.Fork.Generation) ||
		!validAssignmentID(record.AssignmentID) || !filepath.IsAbs(record.CanonicalRoot) ||
		filepath.Clean(record.CanonicalRoot) != record.CanonicalRoot || !durableIdentityRE.MatchString(record.QueueID) ||
		!validAssignmentID(record.ProposalID) || !validDigest(record.SourceDigest) ||
		record.Task.Ref.QueueID != record.QueueID || record.Task.Ref.ID == "" ||
		!durableIdentityRE.MatchString(record.Task.Ref.TaskID) || record.CreatedAt.IsZero() || record.UpdatedAt.IsZero() {
		return errors.New("invalid fork proposal record")
	}
	switch record.Phase {
	case ForkProposalPrepared:
		if record.Proposal == nil || record.Task.Generation != (TaskGeneration{}) {
			return errors.New("prepared fork proposal has invalid task state")
		}
	case ForkProposalImported:
		if record.Task.Generation.Device == 0 || record.Task.Generation.Inode == 0 {
			return errors.New("imported fork proposal has no task generation")
		}
	default:
		return errors.New("invalid fork proposal phase")
	}
	if record.Proposal != nil {
		if err := validateForkTaskProposal(*record.Proposal); err != nil || record.Proposal.ID != record.ProposalID {
			return errors.Join(err, errors.New("fork proposal payload identity mismatch"))
		}
	}
	return nil
}

func decodeForkProposalRecord(data []byte) (ForkProposalRecord, error) {
	var record ForkProposalRecord
	if err := decodeStrictTaskJSON(io.LimitReader(bytes.NewReader(data), forkProposalRecordLimit+1), &record, "fork proposal record"); err != nil {
		return ForkProposalRecord{}, err
	}
	if err := validateForkProposalRecord(record); err != nil {
		return ForkProposalRecord{}, err
	}
	return record, nil
}

func readForkProposalRecordFile(root *os.Root, name string) (ForkProposalRecord, error) {
	data, err := readForkRegistryFile(root, name, "fork proposal record", forkProposalRecordLimit)
	if err != nil {
		return ForkProposalRecord{}, err
	}
	return decodeForkProposalRecord(data)
}

// writeForkProposalRecordFile writes the record whole to a temp file, then publishes it: a replace
// renames over name, a create renames it to a name the caller found free under the fork lock. A
// process killed mid-write leaves at most a temp file, which the lister skips, never a partial record.
func writeForkProposalRecordFile(root *os.Root, name string, record ForkProposalRecord, replace bool) error {
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf(".%s-%d-%d", name, os.Getpid(), time.Now().UnixNano())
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
	if !replace {
		return renameToFreeName(root, tmp, name)
	}
	return root.Rename(tmp, name)
}

// forkProposalRecordTempRE is writeForkProposalRecordFile's own temp name. One left by a killed
// process holds nothing the record does not, so the lister skips it; any other stray name refuses.
var forkProposalRecordTempRE = regexp.MustCompile(`^\.([^/]+)\.json-[0-9]+-[0-9]+$`)

func forkProposalRecordTemp(name string) bool {
	m := forkProposalRecordTempRE.FindStringSubmatch(name)
	return m != nil && validAssignmentID(m[1])
}

// emptyForkProposalRecord reports a zero-byte record, which only an older Coop killed between
// creating the record and writing it leaves behind. Its import never started, since the record is
// written before the task is, so the proposal is still in the outbox and is prepared again.
func emptyForkProposalRecord(root *os.Root, name string) bool {
	id, ok := strings.CutSuffix(name, ".json")
	if !ok || !validAssignmentID(id) {
		return false
	}
	info, err := root.Lstat(name)
	return err == nil && info.Mode().IsRegular() && info.Size() == 0
}

func createForkProposalRecord(repo string, record ForkProposalRecord) error {
	// The check also keeps AssignmentID safe as a path component below.
	if err := validateForkProposalRecord(record); err != nil {
		return err
	}
	root, err := openStateRoot(repo, forkProposalAssignmentRecordRoot(repo, record.Fork, record.AssignmentID), true)
	if err != nil {
		return err
	}
	defer root.Close()
	name := record.ProposalID + ".json"
	if emptyForkProposalRecord(root, name) {
		if err := root.Remove(name); err != nil {
			return err
		}
	}
	if current, err := readForkProposalRecordFile(root, name); err == nil {
		if reflect.DeepEqual(current, record) {
			return nil
		}
		return errors.New("fork proposal id was reused with different content")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeForkProposalRecordFile(root, name, record, false)
}

func updateForkProposalRecord(repo string, expected, next ForkProposalRecord) error {
	if err := validateForkProposalRecord(expected); err != nil {
		return err
	}
	if err := validateForkProposalRecord(next); err != nil {
		return err
	}
	if expected.Fork != next.Fork || expected.AssignmentID != next.AssignmentID ||
		expected.ProposalID != next.ProposalID || expected.CanonicalRoot != next.CanonicalRoot ||
		expected.QueueID != next.QueueID || expected.SourceDigest != next.SourceDigest ||
		expected.Task.Ref != next.Task.Ref || expected.CreatedAt != next.CreatedAt {
		return errors.New("fork proposal immutable identity changed")
	}
	root, err := openStateRoot(repo, forkProposalAssignmentRecordRoot(repo, expected.Fork, expected.AssignmentID), false)
	if err != nil {
		return err
	}
	defer root.Close()
	name := expected.ProposalID + ".json"
	current, err := readForkProposalRecordFile(root, name)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, expected) {
		return errors.New("fork proposal record changed before update")
	}
	return writeForkProposalRecordFile(root, name, next, true)
}

func removeForkProposalRecord(repo string, expected ForkProposalRecord) error {
	root, err := openStateRoot(repo, forkProposalAssignmentRecordRoot(repo, expected.Fork, expected.AssignmentID), false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	name := expected.ProposalID + ".json"
	current, err := readForkProposalRecordFile(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, expected) {
		return errors.New("fork proposal record changed before removal")
	}
	return root.Remove(name)
}

// readDirBounded enumerates at most limit+1 entries without letting an untrusted directory make
// os.ReadDir allocate its entire contents first.
func readDirBounded(root *os.Root, limit int) ([]os.DirEntry, error) {
	dir, err := root.OpenFile(".", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > limit {
		return nil, fmt.Errorf("directory exceeds its %d-entry limit", limit)
	}
	return entries, nil
}

func forkProposalRecordsForAssignment(repo string, identity forkspace.Identity, assignmentID string) ([]ForkProposalRecord, []error) {
	dir := forkProposalAssignmentRecordRoot(repo, identity, assignmentID)
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []error{err}
	}
	defer root.Close()
	var records []ForkProposalRecord
	var problems []error
	opened, err := root.OpenFile(".", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, []error{err}
	}
	for {
		entries, readErr := opened.ReadDir(128)
		afterRegistryDirectoryRead()
		for _, entry := range entries {
			if entry.Type().IsRegular() && (forkProposalRecordTemp(entry.Name()) || emptyForkProposalRecord(root, entry.Name())) {
				continue
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				problems = append(problems, fmt.Errorf("%s: unsupported fork proposal record entry", entry.Name()))
				continue
			}
			record, err := readForkProposalRecordFile(root, entry.Name())
			if errors.Is(err, os.ErrNotExist) {
				continue // removed after the directory was read: its task landed or was discarded
			}
			if err != nil {
				problems = append(problems, fmt.Errorf("%s: %w", entry.Name(), err))
				continue
			}
			if record.Fork != identity || record.AssignmentID != assignmentID || entry.Name() != record.ProposalID+".json" {
				problems = append(problems, fmt.Errorf("%s: fork proposal record identity mismatch", entry.Name()))
				continue
			}
			records = append(records, record)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			problems = append(problems, readErr)
			break
		}
	}
	if err := opened.Close(); err != nil {
		problems = append(problems, err)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].ProposalID < records[j].ProposalID })
	return records, problems
}

func forkProposalRecords(repo string, identity forkspace.Identity) ([]ForkProposalRecord, []error) {
	root, err := os.OpenRoot(forkProposalRecordRoot(repo, identity))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []error{err}
	}
	defer root.Close()
	assignments, err := readDirBounded(root, 4096)
	if err != nil {
		return nil, []error{err}
	}
	var records []ForkProposalRecord
	var problems []error
	for _, entry := range assignments {
		if !entry.IsDir() || !validAssignmentID(entry.Name()) {
			problems = append(problems, fmt.Errorf("%s: unsupported fork proposal assignment entry", entry.Name()))
			continue
		}
		found, errs := forkProposalRecordsForAssignment(repo, identity, entry.Name())
		records = append(records, found...)
		problems = append(problems, errs...)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].AssignmentID != records[j].AssignmentID {
			return records[i].AssignmentID < records[j].AssignmentID
		}
		return records[i].ProposalID < records[j].ProposalID
	})
	return records, problems
}

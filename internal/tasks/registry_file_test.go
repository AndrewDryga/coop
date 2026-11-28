package tasks

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// changingFolder is a folder whose name changes under the read, as in forkspace's own reader test.
// Each lookup takes the next of lookups: nil answers with a file that has no link left, as macOS
// does for a lookup that races a removal or a rename over the name; anything else is returned as
// it is. Each open takes the next of opens, a path to open instead of the file, until they run out.
// replace, when set, runs once after the first open: a writer's rename that lands between the open
// and the status read from the open file.
type changingFolder struct {
	path    string
	lookups []error
	opens   []string
	replace func()
	looked  int
}

func (f *changingFolder) Lstat(string) (fs.FileInfo, error) {
	f.looked++
	info, err := os.Lstat(f.path)
	if err != nil || len(f.lookups) == 0 {
		return info, err
	}
	next := f.lookups[0]
	f.lookups = f.lookups[1:]
	if next != nil {
		return nil, next
	}
	info.Sys().(*syscall.Stat_t).Nlink = 0 // still the file's own status, so it compares as the same file
	return info, nil
}

func (f *changingFolder) OpenFile(_ string, flag int, perm fs.FileMode) (*os.File, error) {
	path := f.path
	if len(f.opens) > 0 {
		path, f.opens = f.opens[0], f.opens[1:]
	}
	file, err := os.OpenFile(path, flag, perm)
	if err == nil && f.replace != nil {
		f.replace()
		f.replace = nil
	}
	return file, err
}

// changedFiles makes dir/name holding "new", beside "other" holding "old" under a second name
// (a hard link), and returns the path of each.
func changedFiles(t *testing.T, name string) (path, other string) {
	t.Helper()
	dir := t.TempDir()
	path, other = filepath.Join(dir, name), filepath.Join(dir, "other")
	for file, body := range map[string]string{path: "new", other: "old"} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(other, filepath.Join(dir, "twin")); err != nil {
		t.Fatal(err)
	}
	return path, other
}

// A registry record replaced or removed while it is read is looked up again, never refused. A fork
// changes its records under its own lock, and coop fork ls and coop tasks watch read them without
// it; a lookup that races the change answers with a link count of 0 on macOS, for a removal and
// for a rename over the name alike. That used to be refused as "not a bounded single-link regular
// file", which the two commands showed as a problem with the project's fork activity.
func TestRegistryFileIsReadAgainWhenItChangedUnderTheRead(t *testing.T) {
	path, other := changedFiles(t, "record")
	read := func(folder *changingFolder) ([]byte, error) {
		return readForkRegistryFile(folder, "record", "test registry", 4)
	}

	replaced := &changingFolder{path: path, lookups: []error{nil}}
	if data, err := read(replaced); err != nil || string(data) != "new" || replaced.looked != 2 {
		t.Fatalf("a record replaced during the lookup = %q, %v after %d lookups; want it read on the second", data, err, replaced.looked)
	}
	removed := &changingFolder{path: path, lookups: []error{nil, fs.ErrNotExist}}
	if _, err := read(removed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a record removed during the lookup = %v, want absent", err)
	}
	swapped := &changingFolder{path: path, opens: []string{other}}
	if data, err := read(swapped); err != nil || string(data) != "new" || swapped.looked != 2 {
		t.Fatalf("a record replaced between the lookup and the open = %q, %v after %d lookups; want the record itself", data, err, swapped.looked)
	}
	// The candidate state, the rebase request and the discard intent are read as control files.
	if data, exists, err := readForkControlFile(&changingFolder{path: path, lookups: []error{nil}}, "record", "test control file", 4); err != nil || !exists || string(data) != "new" {
		t.Fatalf("a control file replaced during the lookup = %q, %v, %v; want it read", data, exists, err)
	}
	if data, exists, err := readForkControlFile(&changingFolder{path: path, lookups: []error{nil, fs.ErrNotExist}}, "record", "test control file", 4); err != nil || exists || data != nil {
		t.Fatalf("a control file removed during the lookup = %q, %v, %v; want none", data, exists, err)
	}
	// The second look runs every check again, and a name that never settles is not absence.
	linked := &changingFolder{path: other, lookups: []error{nil}}
	if _, err := read(linked); err == nil || !strings.Contains(err.Error(), "has another name") || linked.looked != 2 {
		t.Fatalf("a hard-linked record met on the second look = %v after %d lookups; want it refused", err, linked.looked)
	}
	if _, err := read(&changingFolder{path: path, lookups: make([]error, 64)}); err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("a record that never settles = %v; want a refusal that is not absence", err)
	}
}

// A task file replaced or removed while it is read is looked up again. AtomicWriteTaskFile renames
// a new file over task.md, state.md or decision.md while coop tasks, coop tasks watch and every
// loop read the queue without a lock, and the lookup that races it got a link count of 0: the
// whole queue then failed to read with "is not a single-link regular file".
func TestTaskFileIsReadAgainWhenItChangedUnderTheRead(t *testing.T) {
	path, other := changedFiles(t, "task.md")
	read := func(folder *changingFolder) ([]byte, error) { return readTaskMetadataFile(folder, "task.md") }

	replaced := &changingFolder{path: path, lookups: []error{nil}}
	if data, err := read(replaced); err != nil || string(data) != "new" || replaced.looked != 2 {
		t.Fatalf("a task file replaced during the lookup = %q, %v after %d lookups; want it read on the second", data, err, replaced.looked)
	}
	removed := &changingFolder{path: path, lookups: []error{nil, fs.ErrNotExist}}
	if _, err := read(removed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a task file removed during the lookup = %v, want absent", err)
	}
	if data, exists, err := readOptionalTaskMetadataFile(&changingFolder{path: path, lookups: []error{nil, fs.ErrNotExist}}, "task.md"); err != nil || exists || data != nil {
		t.Fatalf("an optional task file removed during the lookup = %q, %v, %v; want none", data, exists, err)
	}
	swapped := &changingFolder{path: path, opens: []string{other}}
	if data, err := read(swapped); err != nil || string(data) != "new" || swapped.looked != 2 {
		t.Fatalf("a task file replaced between the lookup and the open = %q, %v after %d lookups; want the file itself", data, err, swapped.looked)
	}
	// The second look runs every check again, and a name that never settles is not absence.
	linked := &changingFolder{path: other, lookups: []error{nil}}
	if _, err := read(linked); err == nil || !strings.Contains(err.Error(), "single-link regular file") || linked.looked != 2 {
		t.Fatalf("a hard-linked task file met on the second look = %v after %d lookups; want it refused", err, linked.looked)
	}
	if _, err := read(&changingFolder{path: path, lookups: make([]error, 64)}); err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("a task file that never settles = %v; want a refusal that is not absence", err)
	}
	// A real rename over the name after the open: the open file then has no name left.
	renamed := &changingFolder{path: path, replace: func() {
		root, err := os.OpenRoot(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := AtomicWriteTaskFile(root, "task.md", []byte("newer")); err != nil {
			t.Fatal(err)
		}
	}}
	if data, err := read(renamed); err != nil || string(data) != "newer" || renamed.looked != 2 {
		t.Fatalf("a task file replaced after the open = %q, %v after %d lookups; want the new file", data, err, renamed.looked)
	}
}

// A reopen record replaced while a loop's start looks for it is still a record. coop sign renames a
// new record over it under the task's lock, and the loop's first look, taken without that lock, got
// a link count of 0 and read it as no record: a task whose reopening a killed Coop did not finish
// then stayed in done for the whole run.
func TestReopenRecordIsLookedUpAgainWhenItChangedUnderTheLook(t *testing.T) {
	path, other := changedFiles(t, "record")

	replaced := &changingFolder{path: path, lookups: []error{nil}}
	if found := singleLinkFileIn(replaced, "record"); !found || replaced.looked != 2 {
		t.Fatalf("a record replaced during the lookup: found %v after %d lookups; want it found on the second", found, replaced.looked)
	}
	if singleLinkFileIn(&changingFolder{path: path, lookups: []error{nil, fs.ErrNotExist}}, "record") {
		t.Fatal("a record removed during the lookup was found, want none")
	}
	// The second look runs every check again, and a name that never settles is not absence.
	linked := &changingFolder{path: other, lookups: []error{nil}}
	if singleLinkFileIn(linked, "record") || linked.looked != 2 {
		t.Fatalf("a hard-linked record met on the second look counted after %d lookups; want it refused", linked.looked)
	}
	if !singleLinkFileIn(&changingFolder{path: path, lookups: make([]error, 64)}, "record") {
		t.Fatal("a record that never settles read as no record; want it left to the locked read")
	}
}

// A proposal replaced or removed while it is read is looked up again, and the status returned is
// that of the file read, since a caller compares it before it moves or removes the proposal. The
// host renames an imported proposal away and the fork's box can rewrite one, while coop fork rm,
// coop fork merge and --fresh read the outbox without the fork's lock: the lookup that raced the
// change got a link count of 0 and failed them with "not a bounded single-link regular file".
func TestForkProposalIsReadAgainWhenItChangedUnderTheRead(t *testing.T) {
	path, other := changedFiles(t, "proposal.json")
	want, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	read := func(folder *changingFolder) ([]byte, os.FileInfo, error) {
		return readForkProposalFile(folder, "proposal.json")
	}

	replaced := &changingFolder{path: path, lookups: []error{nil}}
	if data, status, err := read(replaced); err != nil || string(data) != "new" || !os.SameFile(status, want) || replaced.looked != 2 {
		t.Fatalf("a proposal replaced during the lookup = %q, %v after %d lookups; want it and its status on the second", data, err, replaced.looked)
	}
	removed := &changingFolder{path: path, lookups: []error{nil, fs.ErrNotExist}}
	if _, _, err := read(removed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a proposal removed during the lookup = %v, want absent", err)
	}
	swapped := &changingFolder{path: path, opens: []string{other}}
	if data, status, err := read(swapped); err != nil || string(data) != "new" || !os.SameFile(status, want) || swapped.looked != 2 {
		t.Fatalf("a proposal replaced between the lookup and the open = %q, %v after %d lookups; want the proposal itself", data, err, swapped.looked)
	}
	// The second look runs every check again, and a name that never settles is not absence.
	linked := &changingFolder{path: other, lookups: []error{nil}}
	if _, _, err := read(linked); err == nil || !strings.Contains(err.Error(), "single-link regular file") || linked.looked != 2 {
		t.Fatalf("a hard-linked proposal met on the second look = %v after %d lookups; want it refused", err, linked.looked)
	}
	if _, _, err := read(&changingFolder{path: path, lookups: make([]error, 64)}); err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("a proposal that never settles = %v; want a refusal that is not absence", err)
	}
}

// A proposal the host imports, or its box removes, after the outbox was listed is left out of the
// fork's task state, as a read a moment later would leave it out. A fork's loop imports its
// proposals after every task, and the state coop fork rm, coop fork merge and --fresh take without
// the fork's lock used to fail then with "no such file or directory".
func TestForkTaskStateLeavesOutAProposalRemovedAfterTheOutboxWasRead(t *testing.T) {
	repo, _, assignment := proposalAssignment(t, "summarised")
	proposal := testForkProposal(strings.Repeat("c", 32), "Read beside an import")
	writeForkProposal(t, assignment.Owner, proposal)
	t.Cleanup(func() { afterRegistryDirectoryRead = func() {} })

	// The outbox is the last directory the state reads, so count the reads first.
	reads := 0
	afterRegistryDirectoryRead = func() { reads++ }
	if summary, err := ReadForkTaskStateSummary(repo, assignment.Owner.Fork); err != nil || summary.PendingProposals != 1 {
		t.Fatalf("the task state beside a waiting proposal = %+v, %v; want one pending proposal", summary, err)
	}
	last := reads
	reads = 0
	afterRegistryDirectoryRead = func() {
		if reads++; reads != last {
			return
		}
		if err := os.Remove(filepath.Join(ForkProposalOutbox(assignment.Owner), proposal.ID+".json")); err != nil {
			t.Errorf("remove the proposal: %v", err)
		}
	}
	if summary, err := ReadForkTaskStateSummary(repo, assignment.Owner.Fork); err != nil || summary.PendingProposals != 0 || reads != last {
		t.Fatalf("the task state beside a removal = %+v, %v after %d directory reads; want no pending proposal and no error", summary, err, reads)
	}
}

// A task file saved by rename while a fork takes or returns its task is looked up again before it
// is hashed or copied. The lookup that raced the save got a link count of 0, and the fork's run
// stopped with "is not a single-link regular file".
func TestProjectionEntryIsLookedUpAgainWhenItChangedUnderTheLook(t *testing.T) {
	path, other := changedFiles(t, "task.md")
	want, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	replaced := &changingFolder{path: path, lookups: []error{nil}}
	if info, err := projectionRootRegular(replaced, "task.md"); err != nil || !os.SameFile(info, want) || forkspace.NoLinkLeft(info) || replaced.looked != 2 {
		t.Fatalf("an entry replaced during the lookup = %v after %d lookups; want its status from the second", err, replaced.looked)
	}
	removed := &changingFolder{path: path, lookups: []error{nil, fs.ErrNotExist}}
	if _, err := projectionRootRegular(removed, "task.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an entry removed during the lookup = %v, want absent", err)
	}
	// The second look runs every check again, and a name that never settles is not absence.
	linked := &changingFolder{path: other, lookups: []error{nil}}
	if _, err := projectionRootRegular(linked, "task.md"); err == nil || !strings.Contains(err.Error(), "single-link regular file") || linked.looked != 2 {
		t.Fatalf("a hard-linked entry met on the second look = %v after %d lookups; want it refused", err, linked.looked)
	}
	if _, err := projectionRootRegular(&changingFolder{path: path, lookups: make([]error, 64)}, "task.md"); err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("an entry that never settles = %v; want a refusal that is not absence", err)
	}
}

// A note for log.md goes to the file the name has now when another writer replaced the log before
// the line was written. A fork's accepted copy and a rolled-back move rename a new log.md into
// place, and the lookup or the open that raced it refused the note ("is not a single-link regular
// file", "task log changed while opening"): a command failed on it, and a best-effort note was lost.
func TestTaskLogNoteIsAppendedAfterTheLogChangedUnderIt(t *testing.T) {
	path, other := changedFiles(t, "log.md")
	contents := func(file string) string {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	replaced := &changingFolder{path: path, lookups: []error{nil}}
	if err := appendTaskLogChunkIn(replaced, "\n- one\n"); err != nil || replaced.looked != 2 {
		t.Fatalf("a note beside a log replaced during the lookup = %v after %d lookups; want it appended on the second", err, replaced.looked)
	}
	swapped := &changingFolder{path: path, opens: []string{other}}
	if err := appendTaskLogChunkIn(swapped, "\n- two\n"); err != nil || swapped.looked != 2 {
		t.Fatalf("a note beside a log replaced between the lookup and the open = %v after %d lookups; want it appended on the second", err, swapped.looked)
	}
	if got := contents(path); got != "new\n- one\n\n- two\n" {
		t.Fatalf("the log after two notes = %q", got)
	}
	// A real rename over the name after the open: the open file then has no name left.
	renamed := &changingFolder{path: path, replace: func() {
		root, err := os.OpenRoot(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := AtomicWriteTaskFile(root, "log.md", []byte("newer")); err != nil {
			t.Fatal(err)
		}
	}}
	if err := appendTaskLogChunkIn(renamed, "\n- three\n"); err != nil || renamed.looked != 2 || contents(path) != "newer\n- three\n" {
		t.Fatalf("a note beside a log replaced after the open = %v after %d lookups, log %q; want it in the new log", err, renamed.looked, contents(path))
	}
	// The second look runs every check again, a name that never settles is refused, and no refused
	// attempt writes anything.
	linked := &changingFolder{path: other, lookups: []error{nil}}
	if err := appendTaskLogChunkIn(linked, "\n- four\n"); err == nil || !strings.Contains(err.Error(), "single-link regular file") || linked.looked != 2 {
		t.Fatalf("a note for a hard-linked log met on the second look = %v after %d lookups; want it refused", err, linked.looked)
	}
	if err := appendTaskLogChunkIn(&changingFolder{path: path, lookups: make([]error, 64)}, "\n- five\n"); err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("a note for a log that never settles = %v; want a refusal that is not absence", err)
	}
	if contents(path) != "newer\n- three\n" || contents(other) != "old" {
		t.Fatalf("refused notes were written: log %q, the other file %q", contents(path), contents(other))
	}
}

// A record removed after a registry's directory was read is left out, as a read a moment later
// would leave it out: its task landed or was discarded meanwhile. It used to be a problem line
// ("no such file or directory") in coop fork ls and coop tasks watch.
func TestRegistryScansSkipARecordRemovedAfterTheDirectoryRead(t *testing.T) {
	repo, _, assignment := proposalAssignment(t, "scanned")
	identity, index := assignment.Owner.Fork, assignmentIndex(t, repo, assignment)
	proposal := testForkProposal(strings.Repeat("a", 32), "Scan beside a removal")
	record, err := newForkProposalRecord(index, proposal, writeForkProposal(t, assignment.Owner, proposal))
	if err != nil {
		t.Fatal(err)
	}
	if err := createForkProposalRecord(repo, record); err != nil {
		t.Fatal(err)
	}
	// removedMeanwhile runs remove once, between the next directory read and its record reads.
	removedMeanwhile := func(remove func() error) {
		t.Helper()
		afterRegistryDirectoryRead = func() {
			afterRegistryDirectoryRead = func() {}
			if err := remove(); err != nil {
				t.Errorf("remove the record: %v", err)
			}
		}
	}
	t.Cleanup(func() { afterRegistryDirectoryRead = func() {} })

	removedMeanwhile(func() error { return removeForkProposalRecord(repo, record) })
	if records, problems := forkProposalRecordsForAssignment(repo, identity, index.AssignmentID); len(records) != 0 || len(problems) != 0 {
		t.Fatalf("proposal records beside a removal = %+v, %v; want none and no problem", records, problems)
	}
	removedMeanwhile(func() error { return RemoveForkAssignmentIndex(repo, index) })
	if indexes, problems := IndexedForkAssignments(repo, identity); len(indexes) != 0 || len(problems) != 0 {
		t.Fatalf("a fork's indexes beside a removal = %+v, %v; want none and no problem", indexes, problems)
	}
	// The removal of a fork's last index takes its folder too, which the scan of every fork lists.
	if err := RegisterForkAssignmentIndex(repo, index); err != nil {
		t.Fatal(err)
	}
	removedMeanwhile(func() error { return RemoveForkAssignmentIndex(repo, index) })
	if indexes, problems := AllIndexedForkAssignments(repo); len(indexes) != 0 || len(problems) != 0 {
		t.Fatalf("every fork's indexes beside a removal = %+v, %v; want none and no problem", indexes, problems)
	}
}

// A new registry record gets its name only once it is whole, and never has a second name. An
// index, a candidate round and a discard intent used to be created under their own name and
// written afterwards, so a reader without the fork lock met an empty record ("EOF"); a proposal
// record was hard-linked into place, so one met a record with two names and refused it.
func TestRegistryRecordsArePublishedWhole(t *testing.T) {
	published := 0
	// beside runs read each time a record is written but not yet published, counting from now.
	beside := func(read func() error) {
		published = 0
		beforeRegistryRecordPublished = func() {
			published++
			if err := read(); err != nil {
				t.Errorf("a read beside publication %d: %v", published, err)
			}
		}
	}
	// A fixture publishes records of its own before the test reads beside any.
	quiet := func() { beforeRegistryRecordPublished = func() {} }
	t.Cleanup(quiet)

	t.Run("assignment index", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "tasks")
		taskForLease(t, root, StateTodo, "assigned")
		repo := filepath.Join(t.TempDir(), "project")
		workspace, identity := testAssignmentFork(t, repo, "indexed")
		beside(func() error {
			_, problems := AllIndexedForkAssignments(repo)
			return errors.Join(problems...)
		})
		assignment, err := AssignForkTask([]string{root}, ForkAssignmentRequest{
			AuthorityRepo: repo, Fork: identity, WorkspaceRoot: workspace,
			BaselineHead: strings.Repeat("a", 40), LeaseOwner: testLeaseOwner(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := assignment.Lease.Release(); err != nil {
			t.Fatal(err)
		}
		if indexes, problems := AllIndexedForkAssignments(repo); published != 1 || len(indexes) != 1 || len(problems) != 0 {
			t.Fatalf("after %d publications the indexes = %+v, %v; want the one index", published, indexes, problems)
		}
	})

	t.Run("candidate round and discard intent", func(t *testing.T) {
		quiet()
		f := newCandidateRoundFixture(t, "alpha")
		beside(func() error {
			if _, _, err := ReadForkCandidateRoundStatus(f.repo, f.identity); err != nil {
				return fmt.Errorf("candidate status: %w", err)
			}
			if _, _, err := readForkDiscard(f.repo, f.identity); err != nil {
				return fmt.Errorf("discard intent: %w", err)
			}
			return nil
		})
		head, tree := f.headTree()
		if _, ok, err := reviewAndPublishForkCandidate(t, f.repo, f.identity, head, tree); err != nil || !ok {
			t.Fatalf("publish the candidate = %v, %v", ok, err)
		}
		if published != 1 {
			t.Fatalf("the candidate round was published %d times, want once", published)
		}
		unlock, err := forkspace.LockState(f.repo, f.identity.Name)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := DiscardForkTaskStateLocked(f.repo, f.identity); err != nil {
			t.Fatal(err)
		}
		if published != 2 {
			t.Fatalf("the round and the discard intent were published %d times, want twice", published)
		}
	})

	t.Run("proposal record", func(t *testing.T) {
		quiet()
		repo, _, assignment := proposalAssignment(t, "proposed")
		index := assignmentIndex(t, repo, assignment)
		proposal := testForkProposal(strings.Repeat("b", 32), "Publish beside a reader")
		record, err := newForkProposalRecord(index, proposal, writeForkProposal(t, assignment.Owner, proposal))
		if err != nil {
			t.Fatal(err)
		}
		beside(func() error {
			_, problems := forkProposalRecordsForAssignment(repo, index.Fork, index.AssignmentID)
			return errors.Join(problems...)
		})
		if err := createForkProposalRecord(repo, record); err != nil {
			t.Fatal(err)
		}
		if records, problems := forkProposalRecordsForAssignment(repo, index.Fork, index.AssignmentID); published != 1 || len(records) != 1 || len(problems) != 0 {
			t.Fatalf("after %d publications the proposal records = %+v, %v; want the one record", published, records, problems)
		}
		// A record that is already there is never replaced by a new one.
		root, err := os.OpenRoot(forkProposalAssignmentRecordRoot(repo, index.Fork, index.AssignmentID))
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := renameToFreeName(root, "missing", record.ProposalID+".json"); err == nil || !strings.Contains(err.Error(), "was created while") {
			t.Fatalf("publishing over an existing record = %v, want a refusal", err)
		}
	})
}

func TestReadForkRegistryFile(t *testing.T) {
	for _, kind := range []string{"small", "exact limit", "oversized", "missing", "directory", "symlink", "in-root symlink", "hardlink", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			path := filepath.Join(dir, "record")
			outside := filepath.Join(t.TempDir(), "original")
			if err := os.WriteFile(outside, []byte("safe"), 0o600); err != nil {
				t.Fatal(err)
			}
			var want string
			switch kind {
			case "small":
				want = "ok"
				err = os.WriteFile(path, []byte(want), 0o600)
			case "exact limit":
				want = "1234"
				err = os.WriteFile(path, []byte(want), 0o600)
			case "oversized":
				err = os.WriteFile(path, []byte("12345"), 0o600)
			case "directory":
				err = os.Mkdir(path, 0o700)
			case "in-root symlink":
				inside := filepath.Join(dir, "safe")
				if err := os.WriteFile(inside, []byte("safe"), 0o600); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink("safe", path)
			case "symlink":
				err = os.Symlink(outside, path)
			case "hardlink":
				err = os.Link(outside, path)
			case "fifo":
				err = syscall.Mkfifo(path, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := readForkRegistryFile(root, "record", "test registry", 4)
			if want != "" {
				if err != nil || string(data) != want {
					t.Fatalf("read = %q, %v; want %q", data, err, want)
				}
			} else if err == nil || data != nil {
				t.Fatalf("unsafe read = %q, %v; want refusal", data, err)
			}
			if kind == "missing" && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing file error = %v", err)
			}
			if data, err := os.ReadFile(outside); err != nil || string(data) != "safe" {
				t.Fatalf("refused target changed: %q, %v", data, err)
			}
		})
	}
}

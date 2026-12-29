package forkspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/AndrewDryga/coop/internal/fsidentity"
)

// These records decide which Git LFS payloads of the project a fork's files may get. A fork's box can
// commit a pointer to any hash and move its branch to any commit, so co:op's own records say it, and
// nothing in the fork does.

// forkBasesSuffix ends the name of the record of the project's commits that co:op put fork <name> on.
const forkBasesSuffix = ".bases.json"

// forkBasesKept bounds that record. A failed check puts the fork back on the commit before its last
// rebase, and it can fail several times in a row.
const forkBasesKept = 8

// startForkBases records the commit the new fork name at ws starts on. It ends the record that an earlier
// fork of the name may have left. A fork of a project with no commit yet starts on none.
func startForkBases(ctx context.Context, repo, name, ws string) error {
	if err := removeStateFile(repo, name+forkBasesSuffix); err != nil {
		return err
	}
	head, err := gitOutputContext(ctx, ws, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return ctx.Err()
	}
	return RecordForkBase(repo, name, head)
}

// RecordForkBase records that co:op put fork name on the project's commit.
func RecordForkBase(repo, name, commit string) error {
	if !ValidObjectID(commit) {
		return errors.New("invalid fork base commit")
	}
	bases, err := readForkBases(repo, name)
	if err != nil {
		bases = nil // an unreadable record allows nothing, and this commit starts a new one
	}
	bases = slices.DeleteFunc(bases, func(base string) bool { return base == commit })
	bases = append([]string{commit}, bases...)
	return writeMergeRecord(repo, name+forkBasesSuffix, bases[:min(len(bases), forkBasesKept)])
}

func readForkBases(repo, name string) (bases []string, err error) {
	_, err = readMergeRecord(repo, name+forkBasesSuffix, &bases)
	if err == nil && slices.ContainsFunc(bases, func(base string) bool { return !ValidObjectID(base) }) {
		err = errors.New("invalid fork base record")
	}
	if err != nil {
		return nil, err
	}
	return bases, nil
}

// withheldLFSName is the project's record of withheld payloads. The dot keeps it from the name of any fork.
const withheldLFSName = ".lfs-withheld.json"

const withheldLFSLock = ".lfs-withheld"

const withheldLFSLimit = 16 << 20

// withheldLFS is the hashes that a box named in pointers, in commits that landed or in files it saved, without
// having their payloads. The project's stores may hold one, as another branch's or another project's file. Without this
// record the landed commit would make it look like the project's own, and every later fork could read it.
type withheldLFS struct {
	Project  string   `json:"project"` // so that co:op can tell whose folder this is once the project is gone
	Payloads []string `json:"payloads"`
	// Earlier has commits of the project that named a payload when it went on record. While the checked-out
	// branch contains one, the payload is the project's own file (withheldNow).
	Earlier map[string][]string `json:"earlier,omitempty"`
	// Released is the payloads that a person gave to boxes. No pointer of a box puts one back on the list.
	Released []string `json:"released,omitempty"`
	// Unlanded is the payloads on the list that only commits of a fork named so far (recordForkPointers).
	Unlanded []string `json:"unlanded,omitempty"`
}

// lfsRecord is withheldLFS as it is read and changed.
type lfsRecord struct {
	withheld           map[string][]string // with the earlier commits
	released, unlanded map[string]bool
}

// withheldLFSProject is the folder whose records hold the project's list. Its linked worktrees share one
// Git LFS store, so they share the list. The folder comes from the .git files on the project's side, read
// as strictly as for every Git command there.
func withheldLFSProject(repo string) (string, error) {
	_, common, err := gitDirsOf(repo)
	if err != nil {
		return "", err
	}
	if filepath.Base(common) == ".git" {
		common = filepath.Dir(common)
	}
	return fsidentity.StoredPath(common)
}

// withheldPayloads is what boxes must not get from the project now: the listed hashes, and every payload while
// a fork is unread.
type withheldPayloads struct {
	listed map[string]bool
	unread unreadForks
}

func (w withheldPayloads) has(oid string) bool { return len(w.unread) > 0 || w.listed[oid] }

func (w withheldPayloads) any() bool { return len(w.unread) > 0 || len(w.listed) > 0 }

func readWithheldLFS(ctx context.Context, repo string) (withheldPayloads, error) {
	return readWithheldLFSWithin(ctx, repo, forkLookLimit)
}

func readWithheldLFSWithin(ctx context.Context, repo string, limit time.Duration) (withheldPayloads, error) {
	project, err := withheldLFSProject(repo)
	if err != nil {
		return withheldPayloads{}, err
	}
	unread, err := recordForkPointersWithin(ctx, repo, limit)
	if err != nil {
		return withheldPayloads{}, err
	}
	listed, err := listWithheldLFS(project)
	if err != nil {
		return withheldPayloads{}, err
	}
	now, err := withheldNow(ctx, repo, listed)
	return withheldPayloads{now, unread}, err
}

// WaitingLFS is why boxes get all of the project's Git LFS files as pointers now, or nil.
func WaitingLFS(ctx context.Context, repo string) (reason, err error) {
	unread, err := recordForkPointers(ctx, repo)
	return unread.reason(), err
}

// ErrWithheldLFSUnreadable is a record that is there and cannot be read. Nothing it may list goes to a box.
var ErrWithheldLFSUnreadable = errors.New("co:op cannot read which Git LFS files to keep from boxes")

// listWithheldLFS is the hashes on record, each with its earlier commits.
func listWithheldLFS(project string) (map[string][]string, error) {
	record, err := loadLFSRecord(project)
	return record.withheld, err
}

// unlandedLFS is the hashes on record that only a fork's commits named so far.
func unlandedLFS(repo string) (map[string]bool, error) {
	project, err := withheldLFSProject(repo)
	if err != nil {
		return nil, err
	}
	record, err := loadLFSRecord(project)
	return record.unlanded, err
}

func loadLFSRecord(project string) (lfsRecord, error) {
	loaded := lfsRecord{withheld: map[string][]string{}, released: map[string]bool{}, unlanded: map[string]bool{}}
	path := filepath.Join(StateDir(project), withheldLFSName)
	data, err := ReadRecord(path, "record of withheld Git LFS payloads", withheldLFSLimit)
	if errors.Is(err, os.ErrNotExist) {
		return loaded, nil
	}
	var record withheldLFS
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	if err != nil {
		return lfsRecord{}, fmt.Errorf("%w: %s: %w. Restore that file from a backup. If you have none, delete it: "+
			"boxes can then get every file it listed", ErrWithheldLFSUnreadable, path, err)
	}
	for _, oid := range record.Payloads {
		loaded.withheld[oid] = record.Earlier[oid]
	}
	for _, oid := range record.Released {
		loaded.released[oid] = true
	}
	for _, oid := range record.Unlanded {
		loaded.unlanded[oid] = true
	}
	return loaded, nil
}

// changeWithheldLFS replaces the list with what change makes of it. A payload that a person released stays off.
func changeWithheldLFS(ctx context.Context, repo string, change func(map[string][]string) error) error {
	return changeLFSRecord(ctx, repo, func(record lfsRecord) error { return change(record.withheld) })
}

// changeLFSRecord replaces the record with what change makes of it. Two worktrees of the project can land at
// once, so it holds the record's own lock.
func changeLFSRecord(ctx context.Context, repo string, change func(lfsRecord) error) error {
	project, err := withheldLFSProject(repo)
	if err != nil {
		return err
	}
	unlock, err := LockStateContext(ctx, project, withheldLFSLock)
	if err != nil {
		return err
	}
	defer unlock()
	record, err := loadLFSRecord(project)
	if err != nil {
		return err
	}
	before := lfsRecord{maps.Clone(record.withheld), maps.Clone(record.released), maps.Clone(record.unlanded)}
	if err := change(record); err != nil {
		return err
	}
	maps.DeleteFunc(record.withheld, func(oid string, _ []string) bool { return record.released[oid] })
	maps.DeleteFunc(record.unlanded, func(oid string, _ bool) bool { _, listed := record.withheld[oid]; return !listed })
	if maps.EqualFunc(before.withheld, record.withheld, slices.Equal) && maps.Equal(before.released, record.released) && maps.Equal(before.unlanded, record.unlanded) {
		return nil
	}
	if len(record.withheld) == 0 && len(record.released) == 0 {
		return removeStateFile(project, withheldLFSName)
	}
	written := withheldLFS{Project: project, Payloads: slices.Sorted(maps.Keys(record.withheld)), Earlier: maps.Clone(record.withheld),
		Released: slices.Sorted(maps.Keys(record.released)), Unlanded: slices.Sorted(maps.Keys(record.unlanded))}
	maps.DeleteFunc(written.Earlier, func(_ string, commits []string) bool { return len(commits) == 0 })
	data, err := json.Marshal(written)
	if err == nil && len(data) >= withheldLFSLimit {
		err = errors.New("boxes named too many Git LFS files that they did not have")
	}
	if err != nil {
		return err
	}
	return replaceStateFile(project, withheldLFSName, append(data, '\n'))
}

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

// readWithheldLFS is the hashes that boxes must not get from the project now.
func readWithheldLFS(ctx context.Context, repo string) (map[string]bool, error) {
	project, err := withheldLFSProject(repo)
	if err != nil {
		return nil, err
	}
	listed, err := listWithheldLFS(project)
	if err != nil {
		return nil, err
	}
	return withheldNow(ctx, repo, listed)
}

// ErrWithheldLFSUnreadable is a record that is there and cannot be read. Nothing it may list goes to a box.
var ErrWithheldLFSUnreadable = errors.New("co:op cannot read which Git LFS files to keep from boxes")

// listWithheldLFS is the whole record: the hashes, each with its earlier commits.
func listWithheldLFS(project string) (map[string][]string, error) {
	withheld := map[string][]string{}
	path := filepath.Join(StateDir(project), withheldLFSName)
	data, err := ReadRecord(path, "record of withheld Git LFS payloads", withheldLFSLimit)
	if errors.Is(err, os.ErrNotExist) {
		return withheld, nil
	}
	var record withheldLFS
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w. Restore that file from a backup. If you have none, delete it: "+
			"boxes can then get every file it listed", ErrWithheldLFSUnreadable, path, err)
	}
	for _, oid := range record.Payloads {
		withheld[oid] = record.Earlier[oid]
	}
	return withheld, nil
}

// changeWithheldLFS replaces the list with what change makes of it. Two worktrees of the project can land
// at once, so it holds the list's own lock.
func changeWithheldLFS(ctx context.Context, repo string, change func(map[string][]string) error) error {
	project, err := withheldLFSProject(repo)
	if err != nil {
		return err
	}
	unlock, err := LockStateContext(ctx, project, withheldLFSLock)
	if err != nil {
		return err
	}
	defer unlock()
	withheld, err := listWithheldLFS(project)
	if err != nil {
		return err
	}
	before := maps.Clone(withheld)
	if err := change(withheld); err != nil || maps.EqualFunc(before, withheld, slices.Equal) {
		return err
	}
	if len(withheld) == 0 {
		return removeStateFile(project, withheldLFSName)
	}
	record := withheldLFS{Project: project, Payloads: slices.Sorted(maps.Keys(withheld)), Earlier: maps.Clone(withheld)}
	maps.DeleteFunc(record.Earlier, func(_ string, commits []string) bool { return len(commits) == 0 })
	data, err := json.Marshal(record)
	if err == nil && len(data) >= withheldLFSLimit {
		err = errors.New("boxes named too many Git LFS files that they did not have")
	}
	if err != nil {
		return err
	}
	return replaceStateFile(project, withheldLFSName, append(data, '\n'))
}

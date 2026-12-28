package forkspace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// rebaseSuffix ends the name of the record that a merge rebases fork <name> and has not yet checked
// what the rebase left out.
const rebaseSuffix = ".rebase.json"

// UncheckedRebase is where a merge's rebase of a fork started: the branch's commit before it and the
// parent commit it goes onto. A co:op killed after the rebase and before its check leaves the
// rebased branch as the only visible one, so without this the next merge has nothing to compare with.
type UncheckedRebase struct {
	Tip  string `json:"tip"`
	Onto string `json:"onto"`
}

// WriteUncheckedRebase records r for fork name. The caller holds the lifecycle lock until
// RemoveUncheckedRebase.
func WriteUncheckedRebase(repo, name string, r UncheckedRebase) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return replaceStateFile(repo, name+rebaseSuffix, append(data, '\n'))
}

// ReadUncheckedRebase is that record; ok is false when there is none.
func ReadUncheckedRebase(repo, name string) (r UncheckedRebase, ok bool, err error) {
	data, err := ReadRecord(filepath.Join(StateDir(repo), name+rebaseSuffix), "fork rebase", 4<<10)
	if errors.Is(err, os.ErrNotExist) {
		return UncheckedRebase{}, false, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &r)
	}
	if err == nil && (!ValidObjectID(r.Tip) || !ValidObjectID(r.Onto)) {
		err = errors.New("invalid fork rebase record")
	}
	return r, err == nil, err
}

// RemoveUncheckedRebase removes that record; one that is not there is no error.
func RemoveUncheckedRebase(repo, name string) error {
	return removeStateFile(repo, name+rebaseSuffix)
}

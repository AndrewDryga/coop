package forkspace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// A merge of a fork changes two things in several steps, the fork's branch and the project's checkout.
// Each record here says where such a change started, for the next merge to understand what a killed
// one left behind. The caller holds the fork's lifecycle lock from the write until the removal.

// rebaseSuffix ends the name of the record that a merge rebases fork <name> and has not yet checked
// what the rebase left out.
const rebaseSuffix = ".rebase.json"

// UncheckedRebase is where a merge's rebase of a fork started: the branch's commit before it and the
// parent commit it goes onto. A co:op killed after the rebase and before its check leaves the
// rebased branch as the only visible one, so without this the next merge has nothing to compare with.
type UncheckedRebase struct {
	Tip  string `json:"tip"`
	Onto string `json:"onto"`
	// Named says that the rebase puts co:op's own name in the reflog. A co:op from before that left the
	// words Git also writes for a rebase by hand.
	Named bool `json:"named,omitempty"`
}

// WriteUncheckedRebase records r for fork name.
func WriteUncheckedRebase(repo, name string, r UncheckedRebase) error {
	return writeMergeRecord(repo, name+rebaseSuffix, r)
}

// ReadUncheckedRebase is that record; ok is false when there is none.
func ReadUncheckedRebase(repo, name string) (r UncheckedRebase, ok bool, err error) {
	ok, err = readMergeRecord(repo, name+rebaseSuffix, &r)
	if ok && (!ValidObjectID(r.Tip) || !ValidObjectID(r.Onto)) {
		return UncheckedRebase{}, false, errors.New("invalid fork rebase record")
	}
	return r, ok, err
}

// RemoveUncheckedRebase removes that record; one that is not there is no error.
func RemoveUncheckedRebase(repo, name string) error {
	return removeStateFile(repo, name+rebaseSuffix)
}

// checkoutSuffix ends the name of the record that a merge moves the project's checkout to fork
// <name>'s commits.
const checkoutSuffix = ".checkout.json"

// MergeCheckout is that move: from the project's commit to the fork's checked one. Git writes the
// files first and moves the branch last, so a killed one leaves files of To on a branch at From.
type MergeCheckout struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// WriteMergeCheckout records m for fork name.
func WriteMergeCheckout(repo, name string, m MergeCheckout) error {
	return writeMergeRecord(repo, name+checkoutSuffix, m)
}

// ReadMergeCheckout is that record; ok is false when there is none.
func ReadMergeCheckout(repo, name string) (m MergeCheckout, ok bool, err error) {
	ok, err = readMergeRecord(repo, name+checkoutSuffix, &m)
	if ok && (!ValidObjectID(m.From) || !ValidObjectID(m.To)) {
		return MergeCheckout{}, false, errors.New("invalid fork merge record")
	}
	return m, ok, err
}

// RemoveMergeCheckout removes that record; one that is not there is no error.
func RemoveMergeCheckout(repo, name string) error {
	return removeStateFile(repo, name+checkoutSuffix)
}

// sparseSuffix ends the name of the record of the project's sparse checkout when fork <name> was reviewed.
const sparseSuffix = ".sparse.json"

// ReviewedSparse is the SparseCheckout.ID of the project when the fork's commit Head was reviewed. A box
// in the project can change that selection later, which would keep merged files out of the folder that
// the person expects there, so a merge takes only the reviewed one.
type ReviewedSparse struct {
	Head   string `json:"head"`
	Sparse string `json:"sparse"`
}

// WriteReviewedSparse records r for fork name. Unlike the records above it needs no lock: it is
// replaced whole.
func WriteReviewedSparse(repo, name string, r ReviewedSparse) error {
	return writeMergeRecord(repo, name+sparseSuffix, r)
}

// ReadReviewedSparse is that record; ok is false when there is none.
func ReadReviewedSparse(repo, name string) (r ReviewedSparse, ok bool, err error) {
	ok, err = readMergeRecord(repo, name+sparseSuffix, &r)
	if ok && !ValidObjectID(r.Head) {
		return ReviewedSparse{}, false, errors.New("invalid reviewed sparse checkout record")
	}
	return r, ok, err
}

func writeMergeRecord(repo, base string, record any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return replaceStateFile(repo, base, append(data, '\n'))
}

func readMergeRecord(repo, base string, record any) (bool, error) {
	data, err := ReadRecord(filepath.Join(StateDir(repo), base), "fork merge record", 4<<10)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err == nil {
		err = json.Unmarshal(data, record)
	}
	return err == nil, err
}

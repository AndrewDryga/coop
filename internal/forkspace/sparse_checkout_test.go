package forkspace

import (
	"os"
	"path/filepath"
	"testing"
)

// A review can end after its fork was removed and another was made with its name.
func TestReviewedSparseCountsOnlyForItsOwnFork(t *testing.T) {
	repo := committedSetupRepo(t)
	if _, err := Setup(repo, "api"); err != nil {
		t.Fatal(err)
	}
	now, _, err := ReadGeneration(repo, "api")
	if err != nil {
		t.Fatal(err)
	}
	const earlier = Generation("0123456789abcdef0123456789abcdef")
	path := filepath.Join(StateDir(repo), "api"+sparseSuffix)

	if err := WriteReviewedSparse(repo, "api", ReviewedSparse{Generation: earlier, Sparse: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("a review of the removed fork left its record: %v", err)
	}
	// Written between that check and the fork's removal.
	if err := writeMergeRecord(repo, "api"+sparseSuffix, ReviewedSparse{Generation: earlier, Sparse: "old"}); err != nil {
		t.Fatal(err)
	}
	if r, ok, err := ReadReviewedSparse(repo, "api"); ok || err != nil {
		t.Fatalf("the removed fork's record counts: %+v, %v", r, err)
	}
	want := ReviewedSparse{Generation: now.Generation, Sparse: "new"}
	if err := WriteReviewedSparse(repo, "api", want); err != nil {
		t.Fatal(err)
	}
	if r, ok, err := ReadReviewedSparse(repo, "api"); !ok || err != nil || r != want {
		t.Fatalf("record = %+v, %v, %v", r, ok, err)
	}
}

package networkstate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The count names only files no rule removes, by kind, and never removes one: the records a run,
// a launch, a setup check and a worker session leave are not counted.
func TestUnretainedFilesCountsOnlyWhatNoRuleRemoves(t *testing.T) {
	s, live := executionFixture(t)
	finishedRun(t, s, live)
	// A worker session's job snapshot, named by its run: its session service removes it.
	sessionRun(t, s, live, JobSnapshotRef{JobDigest: strings.Repeat("a", 64), SessionID: "remote_one"})
	planted := map[string]int{
		"snapshot-" + strings.Repeat("1", 64) + ".json":               3,  // no admitted mark, no session run
		"projectbuild-" + strings.Repeat("2", 64) + ".json":           5,  // names no approved project
		"bundle-" + strings.Repeat("4", 64) + ".json":                 11, // a kind nothing writes
		"qualification-evidence-" + strings.Repeat("5", 32) + ".json": 13,
		".publish-" + strings.Repeat("6", 32):                         17,
	}
	// An image's memos and the build records of a project someone approved a build for have rules.
	image := "sha256:" + strings.Repeat("8", 64)
	if err := s.RememberImageTree(image, "/opt/client", ImageTree{Size: 1, SHA256: strings.Repeat("9", 64)}); err != nil {
		t.Fatal(err)
	}
	approvedBuild(t, s, t.TempDir(), image)
	// So have a lock left alone and a record that names its project, with no approval beside them.
	if err := os.WriteFile(filepath.Join(s.Path(), "projectbuild-lock-"+strings.Repeat("3", 32)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveBuildOf(BuildOwner{Project: t.TempDir()}, "apple-coop-box-app", strings.Repeat("a", 64), image); err != nil {
		t.Fatal(err)
	}
	// And co:op's own Apple image, and a refused build, whichever project it names.
	if err := s.ApproveProjectBuild("apple-stock-coop-box:1", strings.Repeat("a", 64), image); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordProjectBuildRefusal("", "coop-app-filtered:0123456789abcdef", strings.Repeat("a", 64), "refused"); err != nil {
		t.Fatal(err)
	}
	for name, size := range planted {
		if err := os.WriteFile(filepath.Join(s.Path(), name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	evidence, err := OpenEvidence(s.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	got, err := evidence.UnretainedFiles(testBuildImage)
	if err != nil {
		t.Fatal(err)
	}
	want := []UnretainedKind{
		{Kind: ".publish-*", Files: 1, Bytes: 17},
		{Kind: "qualification-evidence-*.json", Files: 1, Bytes: 13},
		{Kind: "bundle-*.json", Files: 1, Bytes: 11},
		{Kind: "projectbuild-*.json", Files: 1, Bytes: 5},
		{Kind: "snapshot-*.json with no admitted mark", Files: 1, Bytes: 3},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("UnretainedFiles = %+v\nwant %+v", got, want)
	}
	for name := range planted {
		if _, err := os.Lstat(filepath.Join(s.Path(), name)); err != nil {
			t.Fatalf("counting removed %s: %v", name, err)
		}
	}

	// An unread run record may be the worker session run that names a snapshot: no count at all.
	if err := os.WriteFile(filepath.Join(s.Path(), "execution-"+strings.Repeat("7", 32)+".json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := evidence.UnretainedFiles(testBuildImage); err == nil {
		t.Fatalf("UnretainedFiles with an unreadable run record = %+v, want an error", got)
	}
}

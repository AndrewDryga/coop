package networkstate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testBuildImage stands in for box's name of a project's builds, which also ends in the folder name
// and a hash of its path.
func testBuildImage(project string) string {
	return "coop-" + projectBuildReviewID(project)[:8] + "-filtered"
}

// approvedBuild leaves what building project on a person's word leaves, and returns the names.
func approvedBuild(t *testing.T, s *Store, project, image string) []string {
	t.Helper()
	tag, inputs := testBuildImage(project)+":0123456789abcdef", strings.Repeat("a", 64)
	err := s.LockProjectBuild(t.Context(), project, nil, func() error {
		if err := s.ApproveProjectBuild(tag, inputs, image); err != nil {
			return err
		}
		if err := s.RecordProjectBuildRefusal(testBuildImage(project)+":fedcba9876543210", inputs, "refused"); err != nil {
			return err
		}
		if err := s.RememberBuildText(project, false, BuildComparison{Approval: inputs}); err != nil {
			return err
		}
		return s.RecordProjectBuildReview(project, inputs, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	built, _ := s.projectBuildID(tag)
	refused, _ := s.projectBuildID(testBuildImage(project) + ":fedcba9876543210")
	return []string{projectBuildRecordName(built), projectBuildRefusalName(refused), buildTextName(project, false),
		projectBuildLockName(project), projectBuildReviewName(projectBuildReviewID(project))}
}

func TestBuildRecordsGoOnlyWithAGoneProjectAfterRetention(t *testing.T) {
	s := openStore(t)
	evidence := retentionEvidence(t, s)
	image := "sha256:" + strings.Repeat("1", 64)
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "neighbor"), 0o755); err != nil {
		t.Fatal(err)
	}
	type project struct {
		path, why string
		records   []string
	}
	add := func(why, path string, old bool) project {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		p := project{path: path, why: why, records: approvedBuild(t, s, path, image)}
		if old {
			for _, name := range p.records {
				ageRecord(t, s, name)
			}
		}
		return p
	}
	remove := func(path string) {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	gone := add("gone", filepath.Join(home, "gone"), true)
	remove(gone.path)
	live := add("live", filepath.Join(home, "live"), true)
	recent := add("gone, removed too recently", filepath.Join(home, "recent"), false)
	remove(recent.path)
	rebuilt := add("gone, one build recent", filepath.Join(home, "rebuilt"), true)
	remove(rebuilt.path)
	now := time.Now()
	if err := os.Chtimes(filepath.Join(s.Path(), rebuilt.records[0]), now, now); err != nil {
		t.Fatal(err)
	}
	// Its whole disk may be away: nothing shows the project was deleted.
	away := add("folder above missing", filepath.Join(home, "disk", "away"), true)
	remove(filepath.Join(home, "disk"))
	busy := add("gone, being built", filepath.Join(home, "busy"), true)
	remove(busy.path)

	check := func(p project, want bool) {
		t.Helper()
		for _, name := range p.records {
			if recordExists(t, s, name) != want {
				t.Errorf("%s: %s kept = %v, want %v", p.why, name, !want, want)
			}
		}
	}
	err := s.LockProjectBuild(t.Context(), busy.path, nil, func() error {
		removed, err := evidence.RemoveGoneProjectBuilds(t.Context(), testBuildImage, now)
		if err != nil || removed != 1 {
			t.Errorf("RemoveGoneProjectBuilds = %d, %v, want only the gone project", removed, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	check(gone, false)
	for _, kept := range []project{live, recent, rebuilt, away, busy} {
		check(kept, true)
	}
	if !s.ProjectBuildReviewed(live.path, strings.Repeat("a", 64)) ||
		s.ApprovedProjectBuild(testBuildImage(live.path)+":0123456789abcdef", strings.Repeat("a", 64)) != image {
		t.Error("the live project lost its approved build")
	}
	if removed, err := evidence.RemoveGoneProjectBuilds(t.Context(), testBuildImage, now); err != nil || removed != 1 {
		t.Fatalf("second pass = %d, %v, want the project whose build ended", removed, err)
	}
	check(busy, false)
}

func TestImageMemosGoOnlyWithAGoneImageAfterRetention(t *testing.T) {
	s := openStore(t)
	evidence := retentionEvidence(t, s)
	id := func(digit string) string { return "sha256:" + strings.Repeat(digit, 64) }
	paths := []string{"/usr/bin/client"}
	file := ImageFile{Mode: 0o755, Size: 1, SHA256: strings.Repeat("9", 64)}
	for _, image := range []string{id("1"), id("2"), id("3")} {
		if err := s.RememberImageFiles(image, paths, map[string]ImageFile{paths[0]: file}); err != nil {
			t.Fatal(err)
		}
		if err := s.RememberImageTree(image, "/opt/client", ImageTree{Size: 1, SHA256: file.SHA256}); err != nil {
			t.Fatal(err)
		}
	}
	for _, image := range []string{id("1"), id("2")} { // gone and present; 3 is gone but recent
		files, _, _ := s.imageFilesID(image, paths)
		tree, _ := s.imageTreeID(image, "/opt/client")
		ageRecord(t, s, imageFilesRecord(files))
		ageRecord(t, s, imageTreeRecordName(tree))
	}
	remembered := func(image string) bool {
		_, tree := s.ImageTreeDigest(image, "/opt/client")
		files := s.ImageFileDigests(image, paths) != nil
		if tree != files {
			t.Fatalf("one of %s's two memos went", image)
		}
		return tree
	}
	if removed, err := evidence.RemoveGoneImageRecords(t.Context(), nil, time.Now()); err == nil || removed != 0 {
		t.Fatalf("with no image listing = %d, %v, want an error and nothing removed", removed, err)
	}
	removed, err := evidence.RemoveGoneImageRecords(t.Context(), map[string]bool{id("2"): true}, time.Now())
	if err != nil || removed != 2 || remembered(id("1")) || !remembered(id("2")) || !remembered(id("3")) {
		t.Fatalf("RemoveGoneImageRecords = %d, %v; kept 1 %v, 2 %v, 3 %v", removed, err, remembered(id("1")), remembered(id("2")), remembered(id("3")))
	}
}

package networkstate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
		if err := s.RecordProjectBuildRefusal("", testBuildImage(project)+":fedcba9876543210", inputs, "refused"); err != nil {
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

// A refused build and an Apple one leave no approval, and a failed one leaves only its lock. The first
// two name their project; an old lock nobody holds needs no owner.
func TestBuildRecordsWithNoApprovalGoWithTheProjectTheyName(t *testing.T) {
	s := openStore(t)
	evidence := retentionEvidence(t, s)
	image, inputs := "sha256:"+strings.Repeat("1", 64), strings.Repeat("a", 64)
	home := t.TempDir()
	live, gone := filepath.Join(home, "live"), filepath.Join(home, "gone")
	if err := os.Mkdir(live, 0o755); err != nil {
		t.Fatal(err)
	}
	build := func(project string) []string {
		apple, refused := "apple-coop-box-"+filepath.Base(project), testBuildImage(project)+":0123456789abcdef"
		if err := s.ApproveBuildOf(BuildOwner{Project: project}, apple, inputs, image); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordProjectBuildRefusal(project, refused, inputs, "refused"); err != nil {
			t.Fatal(err)
		}
		if err := s.RememberBuildText(project, true, BuildComparison{Approval: inputs}); err != nil {
			t.Fatal(err)
		}
		built, _ := s.projectBuildID(apple)
		refusal, _ := s.projectBuildID(refused)
		return []string{projectBuildRecordName(built), projectBuildRefusalName(refusal), buildTextName(project, true)}
	}
	lock := func(project string) string {
		if err := s.LockProjectBuild(t.Context(), project, nil, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		return projectBuildLockName(project)
	}
	kept, removed := append(build(live), lock(live)), append(build(gone), lock(gone))
	recent, busy, alone := lock(filepath.Join(home, "recent")), filepath.Join(home, "busy"), lock(filepath.Join(home, "alone"))
	lock(busy)
	// The clients co:op ships for Apple Container belong to no project.
	if err := s.ApproveProjectBuild("apple-stock-coop-box:1", inputs, image); err != nil {
		t.Fatal(err)
	}
	stock, _ := s.projectBuildID("apple-stock-coop-box:1")
	removed = append(removed, alone)
	kept = append(kept, projectBuildLockName(busy), projectBuildRecordName(stock))
	for _, name := range append(append([]string{}, kept...), removed...) {
		ageRecord(t, s, name)
	}
	kept = append(kept, recent)
	err := s.LockProjectBuild(t.Context(), busy, nil, func() error {
		if n, err := evidence.RemoveGoneProjectBuilds(t.Context(), testBuildImage, time.Now()); err != nil || n != 2 {
			t.Errorf("RemoveGoneProjectBuilds = %d, %v, want the gone project and the lone lock", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range kept {
		if !recordExists(t, s, name) {
			t.Errorf("%s was removed", name)
		}
	}
	for _, name := range removed {
		if recordExists(t, s, name) {
			t.Errorf("%s was kept", name)
		}
	}
	if s.ApprovedProjectBuild("apple-coop-box-live", inputs) != image {
		t.Error("the live project lost its approved build")
	}
}

// The image name holds only part of the path's hash, so two folders of one name can share it. The
// live one's old build records must not go with the deleted one.
func TestBuildRecordsStayWhenTwoProjectsShareTheirImageName(t *testing.T) {
	s := openStore(t)
	evidence := retentionEvidence(t, s)
	image, inputs := "sha256:"+strings.Repeat("1", 64), strings.Repeat("a", 64)
	home := t.TempDir()
	live, gone := filepath.Join(home, "live"), filepath.Join(home, "gone")
	if err := os.Mkdir(live, 0o755); err != nil {
		t.Fatal(err)
	}
	const tag = "coop-shared-filtered:0123456789abcdef"
	if err := s.ApproveProjectBuild(tag, inputs, image); err != nil {
		t.Fatal(err)
	}
	record, _ := s.projectBuildID(tag)
	ageRecord(t, s, projectBuildRecordName(record))
	for _, project := range []string{live, gone} {
		if err := s.RecordProjectBuildReview(project, inputs, nil); err != nil {
			t.Fatal(err)
		}
		ageRecord(t, s, projectBuildReviewName(projectBuildReviewID(project)))
	}
	// The listing comes in no fixed order, so either project could have claimed the records.
	names := []string{projectBuildRecordName(record), projectBuildReviewName(projectBuildReviewID(live)), projectBuildReviewName(projectBuildReviewID(gone))}
	shared := func(string) string { return "coop-shared-filtered" }
	for range 2 {
		for project, files := range s.projectBuildFiles(names, shared) {
			if len(files) != 1 {
				t.Errorf("%s owns %v, want its review alone", filepath.Base(project), files)
			}
		}
		names[1], names[2] = names[2], names[1]
	}
	if removed, err := evidence.RemoveGoneProjectBuilds(t.Context(), shared, time.Now()); err != nil || removed != 1 {
		t.Fatalf("RemoveGoneProjectBuilds = %d, %v, want the gone project's review", removed, err)
	}
	if s.ApprovedProjectBuild(tag, inputs) != image || s.ProjectBuildReviewed(gone, inputs) {
		t.Error("the live project lost its approved build, or the gone one kept its review")
	}
}

// Each co:op upgrade gives a project one more record. Those whose image its own daemon no longer has go.
func TestBuildRecordsOfALiveProjectGoWithTheirImage(t *testing.T) {
	s := openStore(t)
	evidence := retentionEvidence(t, s)
	project, inputs := t.TempDir(), strings.Repeat("a", 64)
	held, gone := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	busy := t.TempDir()
	records := []struct {
		why, image string
		owner      BuildOwner
		old, kept  bool
	}{
		{"image gone", gone, BuildOwner{project, "daemon-a"}, true, false},
		{"image here", held, BuildOwner{project, "daemon-a"}, true, true},
		{"recent", gone, BuildOwner{project, "daemon-a"}, false, true},
		{"another daemon", gone, BuildOwner{project, "daemon-b"}, true, true},
		{"no daemon, an older co:op", gone, BuildOwner{Project: project}, true, true},
		{"no project", gone, BuildOwner{Daemon: "daemon-a"}, true, true},
		{"project being built", gone, BuildOwner{busy, "daemon-a"}, true, true},
	}
	tag := func(i int) string { return "coop-app-filtered:" + strings.Repeat("0", 15) + strconv.Itoa(i) }
	for i, record := range records {
		if err := s.ApproveBuildOf(record.owner, tag(i), inputs, record.image); err != nil {
			t.Fatal(err)
		}
		if id, _ := s.projectBuildID(tag(i)); record.old {
			ageRecord(t, s, projectBuildRecordName(id))
		}
	}
	if n, err := evidence.RemoveBuildsWithoutImages(t.Context(), "daemon-a", nil, time.Now()); err == nil || n != 0 {
		t.Fatalf("with no listing = %d, %v, want an error and nothing removed", n, err)
	}
	if n, err := evidence.RemoveBuildsWithoutImages(t.Context(), "", map[string]bool{held: true}, time.Now()); err == nil || n != 0 {
		t.Fatalf("with no daemon = %d, %v, want an error and nothing removed", n, err)
	}
	err := s.LockProjectBuild(t.Context(), busy, nil, func() error {
		if n, err := evidence.RemoveBuildsWithoutImages(t.Context(), "daemon-a", map[string]bool{held: true}, time.Now()); err != nil || n != 1 {
			t.Errorf("RemoveBuildsWithoutImages = %d, %v, want the one gone image's record", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, record := range records {
		if kept := s.ApprovedProjectBuild(tag(i), inputs) == record.image; kept != record.kept {
			t.Errorf("%s: kept = %v, want %v", record.why, kept, record.kept)
		}
	}
}

// Each co:op upgrade can leave a project one more refused build, and no launch asks about an earlier
// client image again.
func TestOldBuildRefusalsOfALiveProjectGo(t *testing.T) {
	s := openStore(t)
	evidence := retentionEvidence(t, s)
	project, busy, inputs := t.TempDir(), t.TempDir(), strings.Repeat("a", 64)
	records := []struct {
		why, project string
		old, kept    bool
	}{
		{"old", project, true, false},
		{"recent", project, false, true},
		{"old, from an older co:op", "", true, false},
		{"project being built", busy, true, true},
	}
	tag := func(i int) string { return "coop-app-filtered:" + strings.Repeat("0", 15) + strconv.Itoa(i) }
	for i, record := range records {
		if err := s.RecordProjectBuildRefusal(record.project, tag(i), inputs, "refused"); err != nil {
			t.Fatal(err)
		}
		if id, _ := s.projectBuildID(tag(i)); record.old {
			ageRecord(t, s, projectBuildRefusalName(id))
		}
	}
	err := s.LockProjectBuild(t.Context(), busy, nil, func() error {
		if n, err := evidence.RemoveOldBuildRefusals(t.Context(), time.Now()); err != nil || n != 2 {
			t.Errorf("RemoveOldBuildRefusals = %d, %v, want the two old ones", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, record := range records {
		if kept := s.ProjectBuildRefusal(tag(i), inputs) != ""; kept != record.kept {
			t.Errorf("%s: kept = %v, want %v", record.why, kept, record.kept)
		}
	}
}

// The records of co:op's own Apple image carry its definition in their name, so each upgrade that
// changes it leaves two that nothing reads.
func TestOldAppleImageRecordsOfAnEarlierDefinitionGo(t *testing.T) {
	s := openStore(t)
	evidence := retentionEvidence(t, s)
	inputs, image := strings.Repeat("a", 64), "sha256:"+strings.Repeat("1", 64)
	records := []struct {
		tag       string
		old, kept bool
	}{
		{"apple-stock-coop-box:now", true, true},
		{"apple-smoke-coop-box:now", true, true},
		{"apple-stock-coop-box:before", true, false},
		{"apple-smoke-coop-box:before", true, false},
		{"apple-stock-coop-box:recent", false, true},
		{"apple-coop-box-app", true, true}, // a project's own image
	}
	for _, record := range records {
		if err := s.ApproveProjectBuild(record.tag, inputs, image); err != nil {
			t.Fatal(err)
		}
		if id, _ := s.projectBuildID(record.tag); record.old {
			ageRecord(t, s, projectBuildRecordName(id))
		}
	}
	if n, err := evidence.RemoveOldAppleRecords(t.Context(), "coop-box:now", time.Now()); err != nil || n != 2 {
		t.Errorf("RemoveOldAppleRecords = %d, %v, want the earlier definition's two", n, err)
	}
	for _, record := range records {
		if kept := s.ApprovedProjectBuild(record.tag, inputs) != ""; kept != record.kept {
			t.Errorf("%s: kept = %v, want %v", record.tag, kept, record.kept)
		}
	}
}

// midSweep runs act at each point where a sweep asks whether to go on.
type midSweep struct {
	context.Context
	act func()
}

func (c midSweep) Err() error { c.act(); return nil }

// An earlier co:op takes no lock when it writes its Apple record again, so one it writes after the
// sweep judged the old one must stay.
func TestAnAppleRecordWrittenDuringTheSweepStays(t *testing.T) {
	s := openStore(t)
	evidence := retentionEvidence(t, s)
	const tag = "apple-stock-coop-box:before"
	before, after := strings.Repeat("a", 64), strings.Repeat("b", 64)
	approve := func(inputs string) {
		t.Helper()
		if err := s.ApproveProjectBuild(tag, inputs, "sha256:"+inputs); err != nil {
			t.Fatal(err)
		}
	}
	approve(before)
	id, _ := s.projectBuildID(tag)
	ageRecord(t, s, projectBuildRecordName(id))
	n, err := evidence.RemoveOldAppleRecords(midSweep{t.Context(), func() { approve(after) }}, "coop-box:now", time.Now())
	if err != nil || n != 0 || s.ApprovedProjectBuild(tag, after) == "" {
		t.Errorf("RemoveOldAppleRecords = %d, %v; the record written meanwhile is left: %v", n, err, s.ApprovedProjectBuild(tag, after) != "")
	}
	if names, err := s.recordNames(); err != nil || slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(name, ".publish-") }) {
		t.Errorf("the sweep left its own file: %q, %v", names, err)
	}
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

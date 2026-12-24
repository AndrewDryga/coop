package box

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
)

// ReviewApprovalFiles is the first waiting group, for tests about one group.
func ReviewApprovalFiles(cfg *config.Config, repo string) (HostFilesReview, error) {
	groups, err := ReviewApprovalGroups(cfg, repo)
	if err != nil || len(groups) == 0 {
		return HostFilesReview{Repo: repo}, err
	}
	return groups[0], nil
}

// Every agent's files wait together, and each group keeps its own answer.
func TestApprovalGroupsShowEverythingAtOnce(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	for provider, file := range map[string]string{"claude": "settings.json", "codex": "rules/a.rules"} {
		home, err := PrepareNativeHome(t.Context(), cfg, provider, "work", repo, false)
		if err != nil {
			t.Fatal(err)
		}
		writeCopyFixture(t, filepath.Join(home, file), `{"theme":"dark"}`)
	}
	groups, err := ReviewApprovalGroups(cfg, repo)
	if err != nil || len(groups) != 2 || groups[0].PersonalKind() == groups[1].PersonalKind() {
		t.Fatalf("groups %+v %v", groups, err)
	}
	if paths, err := PendingApprovalFilePaths(cfg, repo); err != nil || len(paths) != 2 {
		t.Fatalf("paths %v %v", paths, err)
	}
	// Answering one leaves the other exactly as it was shown.
	if _, err := groups[0].Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	left, err := ReviewApprovalGroups(cfg, repo)
	if err != nil || len(left) != 1 || left[0].Digest() != groups[1].Digest() {
		t.Fatalf("left %+v %v", left, err)
	}
	if _, ok := FindApprovalGroup(left, groups[0].Digest()); ok {
		t.Fatal("an answered group was found again")
	}
}

// What a built-in plugin notes for itself changes with every session and installs nothing.
func TestBuiltinPluginCountersAreNotAskedAbout(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	if _, err := PrepareNativeHome(t.Context(), cfg, "claude", "work", repo, false); err != nil {
		t.Fatal(err)
	}
	d, err := resolveHistory(repo)
	if err != nil {
		t.Fatal(err)
	}
	h := personalRoleFolder(cfg, d, "claude", "work", false).plugins()
	before, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	counter := "store/cc-plugin-agents-md_builtin-b049b47b3618.json"
	dir := t.TempDir()
	writeCopyFixture(t, filepath.Join(dir, "plugins", counter), `{"usage":"1"}`)
	if err := h.savePlugins(dir, before); err != nil {
		t.Fatal(err)
	}
	// A proposal saved before this rule holds the counter alone.
	manifest, _ := json.Marshal(map[string]string{counter: "x"})
	if err := h.saveChanges(t.Context(), before, map[string]personalFile{"plugins": {Data: manifest}}); err != nil {
		t.Fatal(err)
	}
	if groups, err := ReviewApprovalGroups(cfg, repo); err != nil || len(groups) != 0 {
		t.Fatalf("asked about a counter: %+v %v", groups, err)
	}
	// Anything else in the folder is still asked about, without the counter.
	writeCopyFixture(t, filepath.Join(dir, "plugins", "store/other.json"), "{}")
	if err := h.savePlugins(dir, before); err != nil {
		t.Fatal(err)
	}
	r, err := ReviewApprovalFiles(cfg, repo)
	if err != nil || len(r.Applicable()) != 1 {
		t.Fatalf("review %+v %v", r, err)
	}
	files, err := ReadApprovalFileText(cfg, repo, r.Digest())
	if err != nil || len(files) != 1 || !slices.ContainsFunc(files, func(f ApprovalFileText) bool { return filepath.Base(f.Path) == "other.json" }) {
		t.Fatalf("files %+v %v", files, err)
	}
}

// The same change from two boxes is one question, and none once it is accepted.
func TestTheSameChangeIsAskedOnce(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	repo := t.TempDir()
	if _, err := PrepareNativeHome(t.Context(), cfg, "claude", "work", repo, false); err != nil {
		t.Fatal(err)
	}
	d, err := resolveHistory(repo)
	if err != nil {
		t.Fatal(err)
	}
	h := personalRoleFolder(cfg, d, "claude", "work", false).settings()
	before, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	after := map[string]personalFile{"settings.json": {Data: []byte(`{"theme":"dark"}`)}}
	for range 2 {
		if err := h.saveChanges(t.Context(), before, after); err != nil {
			t.Fatal(err)
		}
	}
	r, err := ReviewApprovalFiles(cfg, repo)
	if err != nil || len(r.Applicable()) != 1 {
		t.Fatalf("review %+v %v", r, err)
	}
	if _, err := r.Publish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := h.saveChanges(t.Context(), before, after); err != nil {
		t.Fatal(err)
	}
	if groups, err := ReviewApprovalGroups(cfg, repo); err != nil || len(groups) != 0 {
		t.Fatalf("asked again: %+v %v", groups, err)
	}
}

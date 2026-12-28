package box

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Run the editor and reference classifiers on the same files, including
// changes with no directory notification and edits outside the saved path.
func TestEditorInventoryDecisions(t *testing.T) {
	host, _, _, git := sourcePair(t)
	profile := ignoredProfile(host)
	var cache directoryListings
	scope := snapshotScope{sourceOnly: true}
	if useDirectoryListings(host) {
		scope.listings = &cache
	}
	compare := func(step string) sourcePolicy {
		t.Helper()
		got, err := scope.capture(host, profile, nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		want, err := (snapshotScope{sourceOnly: true}).capture(host, profile, nil, nil)
		if err != nil || !maps.Equal(got.objects, want.objects) || !maps.Equal(got.origins, want.origins) ||
			!slices.Equal(got.sorted, want.sorted) || want.checkRecapture(got) != nil {
			t.Fatalf("%s: inventory or sharing changed vs full scan (%v)", step, err)
		}
		a, err := sourceRules(got, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := sourceRules(want, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"source", "src/draft", "src/check.sh", "src/alias", "src/missing", ".vscode/open.json", ".vscode/tasks.json", ".private/log", "hooks/pre-commit"} {
			if a.allows(name) != b.allows(name) || a.eligible(name, true) != b.eligible(name, true) {
				t.Fatalf("%s: different sharing decision for %s", step, name)
			}
		}
		return a
	}
	putHostFile(t, host, ".coopignore", "src/gone\n", 0600)
	putHostFile(t, host, ".private/log", "private", 0600)
	if !compare("initial").allows("src/draft") {
		t.Fatal("draft unavailable")
	}
	before := cache.paths
	putHostFile(t, host, "src/draft", "in place", 0644)
	compare("in place")
	replaceDraft := func() {
		t.Helper()
		if err := os.Rename(filepath.Join(host, "src/tmp"), filepath.Join(host, "src/draft")); err != nil {
			t.Fatal(err)
		}
	}
	putHostFile(t, host, "src/tmp", "replacement", 0644)
	replaceDraft()
	compare("atomic save")
	// Replacing a public file with a hidden file can leave the same names and types.
	if err := os.Link(filepath.Join(host, ".private/log"), filepath.Join(host, "src/tmp")); err != nil {
		t.Fatal(err)
	}
	replaceDraft()
	if compare("same-name hidden alias").allows("src/draft") {
		t.Fatal("shared a replaced hidden file")
	}
	putHostFile(t, host, "src/tmp", "visible again", 0644)
	replaceDraft()
	if !compare("same-name regular replacement").allows("src/draft") {
		t.Fatal("kept a stale alias")
	}
	if len(before) > 0 && (len(cache.paths) == 0 || &before[0] != &cache.paths[0]) {
		t.Fatal("ordinary saves did not reuse the validated inventory")
	}
	putHostFile(t, host, ".coopignore", "src/draft\n", 0600)
	if compare("sharing rule in place").allows("src/draft") {
		t.Fatal("continued sharing after withdrawal")
	}
	putHostFile(t, host, ".claude/settings.json", `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"bash source"}]}]}}`, 0644)
	if compare("activation input in place").allows("source") {
		t.Fatal("ignored a new startup target")
	}
	if err := os.Link(filepath.Join(host, ".private/log"), filepath.Join(host, "src/alias")); err != nil {
		t.Fatal(err)
	}
	if compare("hidden alias").allows("src/alias") {
		t.Fatal("shared a hidden alias")
	}
	git("add", "-f", ".vscode/tasks.json")
	compare("changed index")
	if err := os.Rename(filepath.Join(host, "src/alias"), filepath.Join(host, "src/missing")); err != nil {
		t.Fatal(err)
	}
	compare("same size rename")
	if err := os.Symlink("../src/draft", filepath.Join(host, ".private/link")); err != nil {
		t.Fatal(err)
	}
	compare("hidden link to private target")
	putHostFile(t, host, ".coopignore", "src/gone\n", 0600)
	for _, check := range []snapshotScope{scope, {sourceOnly: true}} {
		if _, err := check.capture(host, profile, nil, nil); err == nil {
			t.Fatal("accepted newly exposed hidden link")
		}
	}
}

func TestEditorInventoryPermissionChange(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read permission-restricted folders")
	}
	host := hostFilesProject(t.TempDir())
	putHostFile(t, host, "dir/file", "first", 0600)
	var cache directoryListings
	if _, err := inventoryFilesystem(host, true, &cache); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(host, "dir")
	if useDirectoryListings(host) && len(cache.paths) == 0 {
		t.Skip("directory generations unavailable or permissions require full scans")
	}
	if err := os.Chmod(dir, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	for _, cache := range []*directoryListings{&cache, nil} {
		if _, err := inventoryFilesystem(host, true, cache); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("unreadable directory returned %v", err)
		}
	}
}

func TestEditorInventoryLayoutChanges(t *testing.T) {
	host := hostFilesProject(t.TempDir())
	putHostFile(t, host, "unchanged/leaf", "original", 0600)
	putHostFile(t, host, "changing/leaf", "original", 0600)
	var cache directoryListings
	compare := func() {
		t.Helper()
		got, err := inventoryFilesystem(host, true, &cache)
		if err != nil {
			t.Fatal(err)
		}
		want, err := filesystemObjects(host)
		if err != nil || !maps.Equal(got.objects, want.objects) || !slices.Equal(got.paths, want.paths) {
			t.Fatalf("different inventory after tree change: %v", err)
		}
	}
	compare()
	for i := range 4 {
		// An atomic save and a layout change can arrive together. The next
		// refresh must not pair the new stamp with the old identity.
		putHostFile(t, host, "changing/new", "updated", 0600)
		if err := os.Rename(filepath.Join(host, "changing/new"), filepath.Join(host, "changing/leaf")); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			putHostFile(t, host, "archive/item/log", "added", 0600)
		} else if err := os.RemoveAll(filepath.Join(host, "archive")); err != nil {
			t.Fatal(err)
		}
		compare()
		compare()
	}
}

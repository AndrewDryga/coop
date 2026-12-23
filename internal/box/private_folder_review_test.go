package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/project"
)

func TestPrivateFoldersStayCoveredUntilReviewed(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := realTempDir(t)
	var notes strings.Builder
	spec := RunSpec{Repo: repo, Cache: true, Stderr: &notes}
	start := func(paths, want []string) {
		t.Helper()
		mounts, err := privateFolderMounts(spec, paths, "/work")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range mounts {
			got = append(got, strings.TrimPrefix(m.Target, "/work/"))
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("requested %v, mounted %v, want %v", paths, got, want)
		}
	}
	start(nil, nil)
	if HasPrivateFolderRecord(repo) {
		t.Fatal("created a record when no folder was ever private")
	}
	start([]string{"build/cache"}, []string{"build/cache"})
	start([]string{"pkg", "build"}, []string{"build", "pkg"})
	start([]string{"build", "pkg"}, []string{"build", "pkg"})
	if notes.Len() > 0 {
		t.Fatalf("stronger protection asked for approval: %s", notes.String())
	}
	start([]string{"build/cache", "other"}, []string{"build", "other", "pkg"})
	if !strings.Contains(notes.String(), "coop approve") {
		t.Fatal(notes.String())
	}
	start(nil, []string{"build", "other", "pkg"})
	before, err := ReviewPrivateFolders(repo, nil)
	if err != nil || !slices.Equal(before.Shared, []string{"build", "other", "pkg"}) {
		t.Fatalf("%+v, %v", before, err)
	}
	if err := before.Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
	start(nil, nil)
	if !HasPrivateFolderRecord(repo) {
		t.Fatal("forgot old volumes need retiring")
	}
}

func TestPrivateFoldersRejectAStaleLaunchOrApproval(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := realTempDir(t)
	review := func(folders ...string) PrivateFolderReview {
		t.Helper()
		r, err := ReviewPrivateFolders(repo, folders)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	empty := review()
	r := review("build")
	if err := r.save(t.Context(), r.effective()); err != nil {
		t.Fatal(err)
	}
	if err := empty.save(t.Context(), nil); err == nil {
		t.Fatal("accepted old launch after first cover")
	}
	remove := review()
	r = review("build", "assets")
	if err := r.save(t.Context(), r.effective()); err != nil {
		t.Fatal(err)
	}
	if err := remove.Approve(t.Context()); err == nil {
		t.Fatal("removed a cover added since review")
	}
	remove = review()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte("box:\n  private: [build]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := remove.Approve(t.Context()); err == nil {
		t.Fatal("accepted a different project setting")
	}
	if got := review("build"); !slices.Equal(got.Shared, []string{"assets"}) {
		t.Fatalf("review changed: %+v", got)
	}
}

func TestPrivateFolderRecordMustBeValid(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := realTempDir(t)
	file, err := privateFolderRecord(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"null", "[", `["../outside"]`, `["./build"]`, `["a","a/nested"]`, strings.Repeat(" ", 129<<10) + "[]"} {
		if err := os.WriteFile(file, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := privateFolderMounts(RunSpec{Repo: repo, Cache: true}, nil, "/work"); err == nil {
			t.Fatal("accepted invalid host record")
		}
	}
}

func TestPrivateFolderForkSnapshotAndRetirement(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	parent, fork := realTempDir(t), realTempDir(t)
	if _, err := privateFolderMounts(RunSpec{Repo: parent, Cache: true}, []string{"build"}, "/work"); err != nil {
		t.Fatal(err)
	}
	if err := snapshotPrivateFolders(parent, fork); err != nil {
		t.Fatal(err)
	}
	r, err := ReviewPrivateFolders(fork, nil)
	if err != nil || !slices.Equal(r.Shared, []string{"build"}) {
		t.Fatalf("fork: %+v, %v", r, err)
	}
	if err := r.Approve(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := RetirePrivateFolders(fork); err != nil {
		t.Fatal(err)
	}
	if HasPrivateFolderRecord(fork) {
		t.Fatal("kept a retired fork's private folders")
	}
	if r, err := ReviewPrivateFolders(parent, nil); err != nil || len(r.Shared) != 1 {
		t.Fatalf("parent: %+v, %v", r, err)
	}
}

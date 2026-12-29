package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/testutil/threadtext"
)

func TestSyncNotices(t *testing.T) {
	var n syncNotices
	all := func(files []box.HeldFile) []box.HeldFile { return files }
	conflict := box.HeldFile{Path: "src/*a*.go", Reason: "changed on both sides"}
	big := box.HeldFile{Path: "data.bin", Reason: "is larger than 128 MiB"}
	if text := n.next([]box.HeldFile{conflict}, nil, all); text != "" {
		t.Fatalf("announced a save that may still settle: %s", text)
	}
	text := n.next([]box.HeldFile{conflict, big}, nil, all)
	threadtext.Check(t, text)
	if !strings.Contains(text, `“src/\*a\*\.go” changed on both sides`) || !strings.Contains(text, "undo your change") || strings.Contains(text, "data") {
		t.Fatal(text)
	}
	text = n.next([]box.HeldFile{conflict, big}, nil, all)
	threadtext.Check(t, text)
	if !strings.Contains(text, "128 MiB") || strings.Contains(text, "both sides") {
		t.Fatal(text)
	}
	if text = n.next([]box.HeldFile{conflict, big}, nil, all); text != "" {
		t.Fatalf("told twice: %s", text)
	}
	// It syncs, then stops again: that is news.
	n.next(nil, nil, all)
	n.next([]box.HeldFile{big}, nil, all)
	if text = n.next([]box.HeldFile{big}, nil, all); !strings.Contains(text, "data") {
		t.Fatal("missed a file that stopped again")
	}
	var many []box.HeldFile
	for i := range 9 {
		many = append(many, box.HeldFile{Path: fmt.Sprintf("f%d", i), Reason: "is a symbolic link"})
	}
	n = syncNotices{}
	n.next(many, nil, all)
	text = n.next(many, nil, func(files []box.HeldFile) []box.HeldFile { return slices.Delete(files, 0, 1) })
	threadtext.Check(t, text)
	if strings.Contains(text, "f0") || !strings.Contains(text, "and 3 more") {
		t.Fatal(text)
	}
	failed := errors.New("open data: permission denied")
	text = n.next(nil, failed, all)
	threadtext.Check(t, text)
	if !strings.Contains(text, "permission denied") || n.next(nil, failed, all) != "" {
		t.Fatal("a stopped sync is announced once", text)
	}
	text = n.next(nil, nil, all)
	threadtext.Check(t, text)
	if !strings.Contains(text, "sync with this agent again") || n.next(nil, nil, all) != "" {
		t.Fatal("a recovered sync is announced once", text)
	}
}

func TestSkippedFolderNotice(t *testing.T) {
	var n syncNotices
	tracked := func(files []box.HeldFile) []box.HeldFile {
		return slices.DeleteFunc(slices.Clone(files), func(f box.HeldFile) bool { return strings.HasPrefix(f.Path, "out/") })
	}
	var holders []box.LinkHolder
	in := func([]string) []box.LinkHolder { return holders }
	if text := n.without(nil, nil, tracked, in); text != "" {
		t.Fatal(text)
	}
	files := []string{"out/1", "out/2", "out/3", "out/4", "out/5", "src/*notes*"}
	text := n.without([]string{"pg_data"}, files, tracked, in)
	threadtext.Check(t, text)
	if !strings.Contains(text, `“pg\_data”`) || !strings.Contains(text, `“src/\*notes\*”`) || !strings.Contains(text, "and 1 more") || !strings.Contains(text, "did not get: 6") || strings.Contains(text, "private") {
		t.Fatal(text)
	}
	if text = n.without([]string{"pg_data"}, files, tracked, in); text != "" {
		t.Fatalf("told twice: %s", text)
	}
	text = n.without([]string{"late", "pg_data"}, files, tracked, in)
	threadtext.Check(t, text)
	if !strings.Contains(text, "“late”") || strings.Contains(text, "data") || strings.Contains(text, "src") {
		t.Fatal(text)
	}
	// A package manager that links its files fills one folder with them.
	holders = []box.LinkHolder{{Folder: "node_modules", Files: 7}, {Folder: "web/node_modules", Files: 2}}
	files = nil
	for i := range 9 {
		files = append(files, fmt.Sprintf("node_modules/file%d", i))
	}
	text = n.without(nil, files, tracked, in)
	threadtext.Check(t, text)
	for _, want := range []string{"did not get: 9", "and 4 more", `“node\_modules” holds 7 of them`, `“web/node\_modules” holds 2 of them`, `box\.private`, `\.agent/project\.yaml`, "Installing the packages in the box"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in:\n%s", want, text)
		}
	}
}

func TestSyncNoticesRecoveredSaves(t *testing.T) {
	saves := []error{errors.New("kept displaced file at /first"), errors.New("kept displaced file at /second")}
	for _, name := range []string{"/first", "/second"} {
		if text := recoveredSavesNotice(saves); !strings.Contains(text, name) {
			t.Fatalf("missing %s: %q", name, text)
		}
	}
	if text := recoveredSavesNotice(nil); text != "" {
		t.Fatalf("repeated recovery notice: %q", text)
	}
}

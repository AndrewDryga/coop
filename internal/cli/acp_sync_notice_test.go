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

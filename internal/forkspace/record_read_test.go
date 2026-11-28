package forkspace

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Every box-writable record goes through one reader. Whatever a box puts at a record's name is
// refused at once, named for what it is, by path and inside a root alike; only a regular file
// with one name, within its limit, is read.
func TestRecordReaderRefusesWhatABoxCanPlant(t *testing.T) {
	// A short folder: a socket's path must fit in 104 bytes on macOS, which the test's own temporary
	// folder there does not leave room for.
	dir, err := os.MkdirTemp("/tmp", "coop-record-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"record": "{}", "large": strings.Repeat("x", 65), "linked": "{}"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(dir, "linked"), filepath.Join(dir, "linked-twin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	reads := map[string]func(string) ([]byte, error){
		"by path":     func(name string) ([]byte, error) { return ReadRecord(filepath.Join(dir, name), "the record", 64) },
		"inside root": func(name string) ([]byte, error) { return ReadRecordIn(root, name, "the record", 64) },
	}
	for how, read := range reads {
		t.Run(how, func(t *testing.T) {
			if got, err := read("record"); err != nil || string(got) != "{}" {
				t.Fatalf("a record = %q, %v", got, err)
			}
			if _, err := read("missing"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a missing record = %v, want absent", err)
			}
			for name, want := range map[string]string{
				"link": "the record is a link", "folder": "the record is a folder", "fifo": "the record is a named pipe",
				"s": "the record is a socket", "large": "the record is larger than 64 bytes", "linked": "the record has another name",
			} {
				done := make(chan error, 1)
				go func() { _, err := read(name); done <- err }()
				select {
				case err := <-done:
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("%s = %v, want %q", name, err, want)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("reading %s waited", name)
				}
			}
		})
	}
	// A git pointer may have other names; everything else is refused as for a record.
	if data, err := readRecord(ByPath{}, filepath.Join(dir, "linked"), "git pointer", 64, false); err != nil || string(data) != "{}" {
		t.Fatalf("a git pointer with another name = %q, %v", data, err)
	}
}

// changingFolder is a record folder whose name changes under the read. Each lookup takes the next
// of lookups: nil answers with a file that has no link left, as macOS does for a lookup that races
// a removal or a rename over the name; anything else is returned as it is. Each open takes the
// next of opens, a path to open instead of the record, until they run out.
type changingFolder struct {
	path    string
	lookups []error
	opens   []string
	looked  int
}

func (f *changingFolder) Lstat(string) (fs.FileInfo, error) {
	f.looked++
	info, err := os.Lstat(f.path)
	if err != nil || len(f.lookups) == 0 {
		return info, err
	}
	next := f.lookups[0]
	f.lookups = f.lookups[1:]
	if next != nil {
		return nil, next
	}
	info.Sys().(*syscall.Stat_t).Nlink = 0 // still the file's own status, so it compares as the same file
	return info, nil
}

func (f *changingFolder) OpenFile(_ string, flag int, perm fs.FileMode) (*os.File, error) {
	path := f.path
	if len(f.opens) > 0 {
		path, f.opens = f.opens[0], f.opens[1:]
	}
	return os.OpenFile(path, flag, perm)
}

// A record replaced or removed while it is read is looked up again. A lookup that raced the change
// answers with a file that has no link left, for a removal and for a rename over the name alike,
// so that answer cannot mean "gone": a live record replaced by its role update would vanish from
// a scan.
func TestRecordReaderLooksAgainWhenTheNameChangedUnderIt(t *testing.T) {
	dir := t.TempDir()
	path, other := filepath.Join(dir, "record"), filepath.Join(dir, "other")
	for file, body := range map[string]string{path: "{}", other: "old"} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(folder *changingFolder) ([]byte, error) {
		return readRecord(folder, "record", "the record", 64, true)
	}

	replaced := &changingFolder{path: path, lookups: []error{nil}}
	if data, err := read(replaced); err != nil || string(data) != "{}" || replaced.looked != 2 {
		t.Fatalf("a record replaced during the lookup = %q, %v after %d lookups; want it read on the second", data, err, replaced.looked)
	}
	removed := &changingFolder{path: path, lookups: []error{nil, fs.ErrNotExist}}
	if _, err := read(removed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a record removed during the lookup = %v, want absent", err)
	}
	swapped := &changingFolder{path: path, opens: []string{other}}
	if data, err := read(swapped); err != nil || string(data) != "{}" || swapped.looked != 2 {
		t.Fatalf("a record replaced between the lookup and the open = %q, %v after %d lookups; want the record itself", data, err, swapped.looked)
	}
	// The second look runs every check again: a record that then has two names is refused.
	if err := os.Link(other, filepath.Join(dir, "twin")); err != nil {
		t.Fatal(err)
	}
	linked := &changingFolder{path: other, lookups: []error{nil}}
	if _, err := read(linked); err == nil || !strings.Contains(err.Error(), "has another name") || linked.looked != 2 {
		t.Fatalf("a hard-linked record met on the second look = %v after %d lookups; want it refused", err, linked.looked)
	}
	// A git pointer may have any link count, so its read never asks again over one.
	pointer := &changingFolder{path: path, lookups: []error{nil}}
	if data, err := readRecord(pointer, "record", "git pointer", 64, false); err != nil || string(data) != "{}" || pointer.looked != 1 {
		t.Fatalf("a git pointer whose lookup shows no link = %q, %v after %d lookups; want it read at once", data, err, pointer.looked)
	}
	looks := recordLookups + recordWaits
	restless := &changingFolder{path: path, lookups: make([]error, looks+1)}
	started := time.Now()
	_, err := read(restless)
	if err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "kept changing") || restless.looked != looks {
		t.Fatalf("a record that never settles = %v after %d lookups; want a refusal that is not absence after %d", err, restless.looked, looks)
	}
	// The waits are what outlasts a btrfs removal, which answers with no link for milliseconds.
	if waited := time.Since(started); waited < recordWaitFirst*(1<<recordWaits-1) {
		t.Fatalf("a record that never settles was refused after %v, before its waits ran", waited)
	}
	// A record that settles during the waits is read: here the name keeps answering with no link
	// past every instant look, then shows the record.
	slow := &changingFolder{path: path, lookups: make([]error, recordLookups+2)}
	if data, err := read(slow); err != nil || string(data) != "{}" || slow.looked != recordLookups+3 {
		t.Fatalf("a record that settles after the instant looks = %q, %v after %d lookups; want it read", data, err, slow.looked)
	}
}

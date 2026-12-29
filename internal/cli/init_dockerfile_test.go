package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
)

// The record of declined offers is read like the others in its folder: not through a link, never waiting
// on a FIFO, and no more of it than a record can hold.
func TestReadDeclinedDockerfilesReadsOnlyItsOwnRecord(t *testing.T) {
	const record = `{"version":1,"declined":{"/work/app":"abc"}}`
	for name, tc := range map[string]struct {
		put  func(path string) error
		kept bool
	}{
		"a record": {func(path string) error { return os.WriteFile(path, []byte(record), 0o600) }, true},
		"a link": {func(path string) error {
			if err := os.WriteFile(path+".other", []byte(record), 0o600); err != nil {
				return err
			}
			return os.Symlink(path+".other", path)
		}, false},
		"a FIFO": {func(path string) error { return syscall.Mkfifo(path, 0o600) }, false},
		"too large": {func(path string) error {
			return os.WriteFile(path, []byte(record+strings.Repeat(" ", declinedDockerfilesBytes)), 0o600)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{BoxHome: t.TempDir()}
			path := declinedDockerfilesPath(cfg)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := tc.put(path); err != nil {
				t.Fatal(err)
			}
			read := make(chan map[string]string, 1)
			go func() { read <- readDeclinedDockerfiles(cfg) }()
			select {
			case got := <-read:
				if (got["/work/app"] == "abc") != tc.kept {
					t.Errorf("declined = %v, want it kept: %v", got, tc.kept)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the read waits on a FIFO")
			}
		})
	}
}

func TestDeclinedDockerfilesPreserveUnknownRecords(t *testing.T) {
	cfg := &config.Config{BoxHome: t.TempDir()}
	file := declinedDockerfilesPath(cfg)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if readDeclinedDockerfiles(cfg) == nil {
		t.Fatal("cannot create the initial record")
	}
	for _, data := range []string{`{"version":2,"declined":{"/work/app":"abc"}}`, `{"version":1`} {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if readDeclinedDockerfiles(cfg) != nil {
			t.Error("allowed replacing an unknown record")
		}
	}
}

package box

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"golang.org/x/sys/unix"
)

func TestSessionStorage(t *testing.T) {
	for _, mode := range []string{"unused", "stopped mid-write", "young", "live", "missing", "changed", "saved", "empty", "extra", "displaced", "marker contents", "active stage"} {
		t.Run(mode, func(t *testing.T) {
			repo, _, _, _ := sourcePair(t)
			key := strings.Repeat("a", 32)
			state, err := forkspace.OpenStateRoot(repo, filepath.Join("local-sessions", key), true)
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			dir := state.Name()
			lock, err := state.Open(".")
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if mode != "empty" {
				const work = "checkout-1234efab"
				putHostFile(t, dir, work+"/src/file", "keep", 0600)
				f, err := state.Open(work)
				if err != nil {
					t.Fatal(err)
				}
				id, err := draftIdentity(f)
				f.Close()
				if err != nil {
					t.Fatal(err)
				}
				if mode == "changed" {
					id[1]++
				}
				if mode != "missing" {
					if err := state.Mkdir(preparingMarker(work, id), 0700); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "live" {
					if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "saved" {
					putHostFile(t, dir, workerDraftFile, "saved", 0600)
				}
				switch mode {
				case "displaced":
					putHostFile(t, dir, work+"-edits/displaced", "work", 0600)
				case "marker contents":
					putHostFile(t, dir, preparingMarker(work, id)+"/unknown", "work", 0600)
				case "stopped mid-write":
					// config.WriteFileAtomicMode was filling its temporary file.
					putHostFile(t, dir, work+"-edits/.common.json-123456", "base", 0600)
				case "active stage", "unused":
					putHostFile(t, dir, work+"-edits/common.json", "baseline", 0600)
					if mode == "active stage" {
						f, err := state.Open(work + "-edits")
						if err != nil {
							t.Fatal(err)
						}
						defer f.Close()
						if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
							t.Fatal(err)
						}
					}
				}
				if mode == "extra" {
					putHostFile(t, dir, "keep", "work", 0600)
				}
			}
			old := time.Now().Add(-48 * time.Hour)
			if mode != "young" {
				if err := os.Chtimes(dir, old, old); err != nil {
					t.Fatal(err)
				}
			}
			unused := mode == "unused" || mode == "stopped mid-write"
			report := ScanSessionStorage(t.Context(), []string{repo}, false)
			if (report.Reclaimable > 0) != unused {
				t.Fatalf("storage %+v", report)
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatal(err)
			}
			ScanSessionStorage(t.Context(), []string{repo}, true)
			_, err = os.Stat(dir)
			if (unused || mode == "empty") != os.IsNotExist(err) {
				t.Fatalf("unexpected cleanup %v", err)
			}
		})
	}
}

// A stop at any point of the first launch leaves a copy that is reclaimed
// later, and one that is opened again is never taken for abandoned.
func TestSessionStorageStopAfterFirstRecord(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprintf("reopened=%v", reopen), func(t *testing.T) {
			cfg, rt, spec := editorFixture(t)
			stopped := errors.New("stopped")
			hostFilePublishStep = func(step string, _ *os.File, _ string) error {
				if step == "session-record" {
					return stopped
				}
				return nil
			}
			defer func() { hostFilePublishStep = nil }()
			if _, err := OpenEditorCheckout(cfg, rt, spec, ""); !errors.Is(err, stopped) {
				t.Fatal(err)
			}
			hostFilePublishStep = nil
			sessions, err := forkspace.OpenStateRoot(spec.Repo, "local-sessions", false)
			if err != nil {
				t.Fatal(err)
			}
			defer sessions.Close()
			keys, err := fs.ReadDir(sessions.FS(), ".")
			if err != nil || len(keys) != 1 {
				t.Fatal(keys, err)
			}
			dir := filepath.Join(sessions.Name(), keys[0].Name())
			names, err := filepath.Glob(filepath.Join(dir, ".preparing-*"))
			if err != nil || len(names) != 1 {
				t.Fatalf("a stop after the record left no marker: %v %v", names, err)
			}
			putHostFile(t, dir, workerRecordTemp+"123", "partial", 0600)
			if reopen {
				e, err := OpenEditorCheckout(cfg, rt, spec, keys[0].Name())
				if err != nil {
					t.Fatal(err)
				}
				g, err := e.Stop(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
			}
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(dir, old, old); err != nil {
				t.Fatal(err)
			}
			if report := ScanSessionStorage(t.Context(), []string{spec.Repo}, false); (report.Reclaimable > 0) == reopen {
				t.Fatalf("storage %+v", report)
			}
			ScanSessionStorage(t.Context(), []string{spec.Repo}, true)
			if _, err := os.Stat(dir); os.IsNotExist(err) == reopen {
				t.Fatalf("unexpected cleanup %v", err)
			}
		})
	}
}

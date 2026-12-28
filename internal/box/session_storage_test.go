package box

import (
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

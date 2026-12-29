package box

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/safefile"
	"golang.org/x/sys/unix"
)

const (
	savedGrace  = 24 * time.Hour
	savedAge    = 7 * savedGrace
	savedBudget = 1 << 30
)

// PruneSavedCheckouts keeps a week of stopped copies per project, newest
// first. Pressure shortens that to a day. Neither limit authorizes dropping
// unpublished work. The scan takes no lease during storage measurement.
func PruneSavedCheckouts(ctx context.Context, repo string, refs map[string]bool) {
	pruneSaved(ctx, repo, refs, time.Now(), savedBudget)
}

func pruneSaved(ctx context.Context, repo string, refs map[string]bool, now time.Time, budget int64) {
	rows, err := savedCheckouts(repo)
	if err != nil || !slices.ContainsFunc(rows, func(row SavedCheckout) bool { return now.Sub(row.Updated) >= savedGrace }) {
		return
	}
	base, err := sessionBase(ctx, repo)
	if err != nil {
		return
	}
	scan := forkspace.NewUsageScan()
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if row.CheckRuntime || len(row.Offers) > 0 || refs[row.Key] || refs[filepath.Base(row.Directory)] {
			continue
		}
		age := now.Sub(row.Updated)
		var size int64
		if age < savedAge && budget > 0 {
			usage, err := scan.Measure(row.Directory)
			if err != nil || usage.Unknown {
				continue
			}
			size = usage.ExclusiveBytes()
			if size <= budget || age < savedGrace {
				budget -= size
				continue
			}
		}
		if age < savedGrace {
			continue
		}
		check := func(r workerDraftRecord, p localPublication, lock, work, stage *os.File, names []string) bool {
			if p.Base.Checkout != base.Checkout || !r.Session.validRevision(r.InitialIndex) || refs[r.Session.Session] || !r.firstRecord() || r.Held != nil || r.Retired || len(r.Unfinished) != 0 ||
				r.Task != (forkspace.ExecutionTaskRef{}) || r.Session.Fork.Project != "" || len(names) != 3 ||
				!slices.Contains(names, workerDraftFile) || !slices.Contains(names, r.Name) || !slices.Contains(names, r.editsName()) {
				return false
			}
			for _, root := range r.Session.Queues {
				if !refs[root] {
					return false
				}
			}
			record, err := os.Lstat(filepath.Join(lock.Name(), workerDraftFile))
			if err != nil || !record.ModTime().Equal(row.Updated) || !os.SameFile(record, row.record) {
				return false
			}
			return p.OriginalBase == r.Base && p.Base.Head == r.Base && idlePublication(p, r.InitialIndex) &&
				untouchedSession(ctx, work, stage, r.Private, row.Updated) && ctx.Err() == nil
		}
		if _, err := discardCheckout(repo, row.Key, nil, check); err != nil {
			budget -= size
		}
	}
}

// The original edit stage is created after the checkout copy and before
// the first writer. Missing birth time, a later stage, or a change to even
// an ignored file or private Git object means keep the checkout.
func untouchedSession(ctx context.Context, work, stage *os.File, private []string, updated time.Time) bool {
	start := forkspace.Created(stage.Name())
	if start.IsZero() || start.After(updated) {
		return false
	}
	files := inventoryCommand(ctx, work)
	if len(files) == 0 {
		return false
	}
	for name, item := range files {
		if ctx.Err() != nil {
			return false
		}
		if time.Unix(item.changed.Unix()).Before(start) {
			continue
		}
		// Empty mount points for project-private volumes can appear after
		// the copy. Files under them must still pass the same check.
		if item.mode&unix.S_IFMT == unix.S_IFDIR && slices.ContainsFunc(private, func(dir string) bool {
			return name == "." || dir == name || strings.HasPrefix(dir, name+"/")
		}) {
			continue
		}
		if !objectFile(name) || !unchangedObject(work, name, item) {
			return false
		}
	}
	return ctx.Err() == nil
}

// Git write-tree can refresh timestamps without changing an object.
// The parent directory must predate the writer, and the original name
// must still match the contents. Never invoke Git on a saved checkout.
func unchangedObject(work *os.File, name string, item commandEntry) bool {
	rel := strings.TrimPrefix(name, ".git/objects/")
	id, pack := strings.CutPrefix(rel, "pack/pack-")
	if pack {
		id = strings.TrimSuffix(id, ".pack")
	} else {
		id = strings.Replace(rel, "/", "", 1)
	}
	want, err := hex.DecodeString(id)
	if err != nil || item.mode&unix.S_IFMT != unix.S_IFREG {
		return false
	}
	h := sha256.New()
	if len(want) == sha1.Size {
		h = sha1.New()
	}
	f, err := safefile.OpenRegular(work, name)
	if err != nil {
		return false
	}
	defer f.Close()
	if pack {
		if item.size < int64(len(want)) {
			return false
		}
		if _, err = io.CopyN(h, f, item.size-int64(len(want))); err != nil {
			return false
		}
		trailer, err := io.ReadAll(io.LimitReader(f, int64(len(want)+1)))
		if err != nil || !bytes.Equal(trailer, want) {
			return false
		}
	} else {
		in := bufio.NewReader(f)
		z, err := zlib.NewReader(in)
		if err != nil {
			return false
		}
		n, err := io.Copy(h, io.LimitReader(z, 512<<20))
		_, eof := in.ReadByte()
		if z.Close() != nil || err != nil || n >= 512<<20 || eof != io.EOF {
			return false
		}
	}
	var end unix.Stat_t
	return bytes.Equal(h.Sum(nil), want) && unix.Fstat(int(f.Fd()), &end) == nil && end.Ctim == item.changed
}

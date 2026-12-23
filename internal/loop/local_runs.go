package loop

import (
	"bytes"
	"context"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/gitdiff"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Another session may be editing this checkout. Keep a baseline for the
// closing report once per run, separate from the audit and the commit list.
type localRunFiles struct {
	surfaces             hostsurface.Configured
	files                map[string]localRunFile
	truncated, uncertain bool
}

type localGitCopy struct {
	id, mode string // exact object ID and mode from the same Git status
}

type localRunFile struct {
	head, index   localGitCopy
	mode          os.FileMode
	data          []byte
	present, read bool
}

const (
	localStatusLimit = 4 << 20
	localFilesLimit  = 128
	localBytesLimit  = 16 << 20
)

// Git lists individually ignored paths but leaves ignored directories folded.
// Walking every installed dependency at launch would drown the useful rows.
func readLocalRunFiles(repo string, surfaces hostsurface.Configured) localRunFiles {
	s := localRunFiles{surfaces: surfaces, files: map[string]localRunFile{}, truncated: true}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd, err := forkspace.GitCommand(ctx, repo, "status", "--porcelain=v2", "-z", "--no-renames", "--untracked-files=all", "--ignored=matching")
	if err != nil {
		return s
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return s
	}
	out, err := io.ReadAll(io.LimitReader(pipe, localStatusLimit+1))
	if err != nil || len(out) > localStatusLimit {
		cancel()
		_ = cmd.Wait()
		return s
	}
	if cmd.Wait() != nil {
		return s
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return s
	}
	defer root.Close()
	budget := int64(localBytesLimit)
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if ctx.Err() != nil {
			return s
		}
		if len(entry) < 3 || strings.HasSuffix(entry, "/") {
			continue
		}
		var f localRunFile
		path := entry[2:]
		switch entry[0] {
		case '1':
			// 1 XY sub mH mI mW hH hI path. Keep spaces and newlines in the path.
			fields := strings.SplitN(entry, " ", 9)
			if len(fields) != 9 {
				return s
			}
			f.head = localGitCopy{fields[6], fields[3]}
			f.index = localGitCopy{fields[7], fields[4]}
			path = fields[8]
		case '?', '!':
		default: // Unmerged paths have no single staged copy.
			s.uncertain = true
			continue
		}
		c := gitdiff.Change{Status: "M", Path: path}
		if len(surfaces.Runs([]gitdiff.Change{c}, unreadLocalFile)) == 0 {
			continue
		}
		if len(s.files) == localFilesLimit || budget <= 0 {
			return s
		}
		info, err := root.Lstat(path)
		f.present = !os.IsNotExist(err)
		switch {
		case os.IsNotExist(err):
			f.read = true
		case err != nil:
			// An unreadable entry leaves the comparison incomplete.
		case info.Mode()&os.ModeSymlink != 0:
			dest, err := root.Readlink(path)
			f.mode, f.data, f.read = os.ModeSymlink, []byte(dest), err == nil
		case info.Mode().IsRegular():
			f.mode = info.Mode().Perm() & 0100
			f.data, err = safefile.ReadRegularIn(root, path, min(budget, runsReadLimit))
			f.read = err == nil
		}
		budget -= int64(len(f.data))
		s.uncertain = s.uncertain || !f.read
		s.files[path] = f
	}
	s.truncated = false
	return s
}

func unreadLocalFile(gitdiff.Change) ([]byte, []byte, bool) { return nil, nil, false }

func (start localRunFiles) report(repo string) {
	if start.files == nil {
		return
	}
	now := readLocalRunFiles(repo, start.surfaces)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Only files classified by content need Git blobs. Share a process and a
	// byte budget across both sides of the comparison, including staged edits.
	var blobs *forkspace.BlobReader
	defer func() {
		if blobs != nil {
			_ = blobs.Close()
		}
	}()
	budget := int64(localBytesLimit)
	read := func(file localGitCopy) ([]byte, bool) {
		if file.mode == "120000" {
			// A changed link is worth listing. Its target name is not the file's contents.
			return nil, false
		}
		if file.id == "" || file.mode == "000000" {
			return nil, true
		}
		var err error
		if blobs == nil {
			blobs, err = forkspace.GitBlobs(ctx, repo)
		}
		if err == nil {
			var data []byte
			data, err = blobs.Read(file.id, min(budget, runsReadLimit))
			if err == nil {
				budget -= int64(len(data))
				return data, true
			}
		}
		now.uncertain = true
		return nil, false
	}
	var changes []gitdiff.Change
	// Use the same comparison order when the byte budget runs out.
	for _, name := range slices.Sorted(maps.Keys(now.files)) {
		f := now.files[name]
		prev, known := start.files[name]
		if !known && start.truncated {
			continue
		}
		staged := f.index != f.head && f.index.mode != "000000" && (!known || f.index != prev.index)
		edited := f.present && (!known || prev.read && f.read && (!prev.present || prev.mode != f.mode || !bytes.Equal(prev.data, f.data)))

		// Runs deduplicates the two copies if both have something to show.
		if staged {
			changes = append(changes, gitdiff.Change{Status: "S", Path: name})
		}
		if edited {
			changes = append(changes, gitdiff.Change{Status: "M", Path: name})
		}
	}
	rows := start.surfaces.Runs(changes, func(c gitdiff.Change) ([]byte, []byte, bool) {
		f := now.files[c.Path]
		prev, known := start.files[c.Path]
		if c.Status == "S" {
			base := f.head
			if known {
				base = prev.index
			}
			old, ok := read(base)
			next, readOK := read(f.index)
			return old, next, ok && readOK
		}
		if f.mode == os.ModeSymlink || prev.mode == os.ModeSymlink {
			return nil, nil, false
		}
		if known {
			return prev.data, f.data, prev.read && f.read
		}
		old, ok := read(f.head)
		return old, f.data, ok && f.read
	})
	if len(rows) > 0 {
		ui.Note("")
		ui.Note("Uncommitted files that run on this computer")
		for _, row := range rows {
			ui.Note("  %s", row.Row(ui.SafeInline))
		}
	}
	if start.truncated || now.truncated || start.uncertain || now.uncertain {
		ui.Note("The list of uncommitted files may be incomplete. Review the working folder before running its commands.")
	}
}

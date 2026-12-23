package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/safefile"
)

// UncommittedGate finds the gate-defining files a work attempt left changed with no commit: the
// half ProtectedGateChanges cannot see, since it reads a commit range. It is host memory of one
// loop run, never worker-supplied.
//
// A file is charged when its bytes on disk differ from what they were when the attempt started
// and from what HEAD holds. The start of the attempt is the yardstick, not HEAD, because several
// sessions edit one checkout: an edit that was already there when the box started is not the
// box's. A charged file stays owed until the protected audit passes, the file returns to what it
// was, or a commit holds it, so an attempt that fails and a later one that closes the task are
// audited together.
type UncommittedGate struct {
	repo    string
	sources []string
	// boxCannotWrite names a file no work box of the attempt could have changed, so a change to
	// it was made on the host.
	boxCannotWrite func(path string) bool
	start          map[string]string // digest by path when the open attempt started; nil between attempts
	owed           map[string]string // digest before the attempt that first changed the path
}

// NewUncommittedGate watches repo's gate-defining files: the built-in guards and the project's
// exact sources, the same set ProtectedGateFiles keeps. boxCannotWrite is asked when an attempt
// ends, so it can answer from what the attempt's boxes reported.
func NewUncommittedGate(repo string, projectSources []string, boxCannotWrite func(path string) bool) *UncommittedGate {
	return &UncommittedGate{repo: repo, sources: projectSources, boxCannotWrite: boxCannotWrite, owed: map[string]string{}}
}

// gateFileHashLimit bounds the bytes read from one file. A larger file is told apart by its size
// and modification time, so a box cannot turn the comparison into unbounded host work.
const gateFileHashLimit = 8 << 20

// Begin records the gate-defining files as they are before a work box starts. An error means Git
// could not list them: the attempt then has nothing to be compared with, and End charges nothing
// for it.
func (g *UncommittedGate) Begin() error {
	if g.start != nil {
		// The last attempt left the loop's body before End ran. Count what it changed now, or
		// this record would take its changes for the starting point.
		_, _ = g.End()
	}
	names, err := g.list()
	if err != nil {
		return err
	}
	g.start = g.digests(names)
	return nil
}

// End returns the files still owed an audit, sorted: those the attempt Begin opened changed, and
// those earlier attempts changed that no audit has passed since. An error means Git could not list
// the files after the attempt; the files Begin saw are still compared, and only a file made during
// the attempt is missed.
func (g *UncommittedGate) End() ([]string, error) {
	var listErr error
	if g.start != nil {
		names, err := g.list()
		if err != nil {
			listErr, names = err, nil
		}
		names = append(names, slices.Collect(maps.Keys(g.start))...)
		now := g.digests(names)
		for name, is := range now {
			if _, owed := g.owed[name]; !owed && is != g.start[name] && !g.boxCannotWrite(name) {
				g.owed[name] = g.start[name]
			}
		}
		g.start = nil
	}
	if len(g.owed) == 0 {
		return nil, listErr // the usual case reads nothing more
	}
	root, err := os.OpenRoot(g.repo)
	if err != nil {
		return slices.Sorted(maps.Keys(g.owed)), errors.Join(listErr, err)
	}
	defer root.Close()
	for name, was := range g.owed {
		// Put back as it was, or held by a commit: the range audit reads commits.
		if gateFileDigest(root, name) == was || gateFileCommitted(g.repo, root, name) {
			delete(g.owed, name)
		}
	}
	return slices.Sorted(maps.Keys(g.owed)), listErr
}

// Passed forgets what is owed: a protected audit read these files and reopened nothing.
func (g *UncommittedGate) Passed() { clear(g.owed) }

// list names the gate-defining files Git tracks or would add, plus every declared project source.
// One listing with the ignore rules applied keeps the cost at one Git call that skips ignored
// trees; the names are then filtered exactly as a commit range's are.
func (g *UncommittedGate) list() ([]string, error) {
	out, err := forkspace.GitOutput(g.repo, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	names := ProtectedGateFiles(strings.Split(out, "\x00"), g.sources)
	// A declared source is watched whatever the ignore rules say: the project named it.
	return append(names, g.sources...), nil
}

func (g *UncommittedGate) digests(names []string) map[string]string {
	out := make(map[string]string, len(names))
	root, err := os.OpenRoot(g.repo)
	if err != nil {
		return out
	}
	defer root.Close()
	for _, name := range names {
		if _, done := out[name]; !done && !strings.HasSuffix(name, "/") { // "dir/" is a nested repository
			out[name] = gateFileDigest(root, name)
		}
	}
	return out
}

// gateFileDigest names what one path holds on disk: its bytes and whether it can be executed, or
// a link's target. A link is compared as a link, as a commit holds it; the file it leads to is
// watched when that file is itself gate-defining. A missing path is "", and a path that cannot be
// read is a fixed word, so neither is an error: an unreadable file that stays unreadable has not
// changed.
func gateFileDigest(root *os.Root, name string) string {
	info, err := root.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		return "unreadable"
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := root.Readlink(name)
		if err != nil {
			return "unreadable"
		}
		return "link " + target
	case info.IsDir():
		return "folder"
	case !info.Mode().IsRegular():
		return "special " + info.Mode().Type().String()
	case info.Size() > gateFileHashLimit:
		return fmt.Sprintf("large %d %d", info.Size(), info.ModTime().UnixNano())
	}
	data, err := safefile.ReadRegularIn(root, name, gateFileHashLimit)
	if err != nil {
		return "unreadable"
	}
	return fmt.Sprintf("file %t %x", info.Mode()&0o100 != 0, sha256.Sum256(data))
}

// gateFileCommitted reports whether the path on disk is what HEAD holds for it: the same bytes and
// executable bit, the same link, or absent from both. Anything that cannot be read counts as not
// committed, so a repository a box damaged is audited rather than trusted.
func gateFileCommitted(repo string, root *os.Root, name string) bool {
	entry, err := forkspace.GitOutput(repo, "ls-tree", "-l", "-z", "HEAD", "--", ":(literal)"+name)
	if err != nil {
		return false
	}
	info, statErr := root.Lstat(name)
	if entry == "" {
		return errors.Is(statErr, fs.ErrNotExist)
	}
	header, _, _ := strings.Cut(entry, "\t")
	fields := strings.Fields(header) // mode, type, object, size
	if statErr != nil || len(fields) != 4 {
		return false
	}
	size, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || size < 0 || size > gateFileHashLimit {
		return false
	}
	blob, err := forkspace.GitOutput(repo, "cat-file", "blob", fields[2])
	if err != nil {
		return false
	}
	switch fields[0] {
	case "120000":
		target, err := root.Readlink(name)
		return err == nil && target == blob
	case "100644", "100755":
		if !info.Mode().IsRegular() || (info.Mode()&0o100 != 0) != (fields[0] == "100755") || info.Size() != int64(len(blob)) {
			return false
		}
		disk, err := safefile.ReadRegularIn(root, name, gateFileHashLimit)
		return err == nil && bytes.Equal(disk, []byte(blob))
	}
	return false
}

// UncommittedGateDiff is what the named files hold on disk against HEAD, for the reviewer of a
// protected audit, cut to limit bytes. A file Git shows no difference for (it is not tracked, or
// an index flag hides it) is given as its bytes on disk.
func UncommittedGateDiff(repo string, paths []string, limit int) string {
	root, rootErr := os.OpenRoot(repo)
	if rootErr == nil {
		defer root.Close()
	}
	var b strings.Builder
	for _, name := range paths {
		if b.Len() >= limit {
			break
		}
		// No external diff or text conversion: both are commands the repository's settings name.
		cmd, err := forkspace.GitCommand(context.Background(), repo, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "HEAD", "--", ":(literal)"+name)
		if err == nil {
			diff := &cappedBuffer{limit: limit - b.Len() + 1}
			// Expose only Write. bytes.Buffer.ReadFrom would bypass the cap.
			cmd.Stdout = struct{ io.Writer }{diff}
			if err := forkspace.GitStalled(cmd, cmd.Run()); err == nil && diff.Len() > 0 {
				b.Write(diff.Bytes())
				continue
			}
		}
		fmt.Fprintf(&b, "%q: Git shows no difference from HEAD. On disk it holds:\n", name)
		var disk []byte
		err = rootErr
		if err == nil {
			disk, err = safefile.ReadRegularIn(root, name, int64(limit))
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			b.WriteString("(the file was removed)\n")
		case err != nil || bytes.IndexByte(disk, 0) >= 0 || !utf8.Valid(disk):
			b.WriteString("(not readable as text)\n")
		default:
			b.Write(disk)
			b.WriteString("\n")
		}
	}
	// The prompt must fit into one valid program argument, including Git's output.
	out := strings.ToValidUTF8(strings.ReplaceAll(b.String(), "\x00", "\uFFFD"), "\uFFFD")
	if len(out) > limit {
		out = strings.ToValidUTF8(out[:limit], "") + "\n(cut for length)\n"
	}
	return out
}

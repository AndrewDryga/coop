package forkspace

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// RunLFSStatus filters verified hydrated files before applying the caller's output
// bound. The output receives one complete NUL-terminated record per Write.
// command must emit porcelain-v2 --no-renames -z, and read must use its same
// trusted index. No repository-defined clean filter runs on the host.
func RunLFSStatus(ctx context.Context, workspace string, command *exec.Cmd, output io.Writer, read func(int, ...string) ([]byte, error)) error {
	return runLFSStatus(ctx, workspace, command, output, read, nil)
}

// runLFSStatus is RunLFSStatus that also hands each verified hydrated file to hydrated.
func runLFSStatus(ctx context.Context, workspace string, command *exec.Cmd, output io.Writer, read func(int, ...string) ([]byte, error), hydrated func(LFSPointer)) error {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	pipe, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	defer pipe.Close()
	if err := command.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 8192), 16<<10)
	scanner.Split(splitGitRecord)
	for scanner.Scan() {
		record := scanner.Bytes()
		if pointer, ok := verifiedLFSStatus(ctx, root, record, read); ok {
			if hydrated != nil {
				hydrated(pointer)
			}
			if record[2] == '.' {
				continue
			}
			record[3] = '.' // Preserve a staged edit, but remove the false worktree edit.
		}
		if _, err = output.Write(append(record, 0)); err != nil {
			break
		}
	}
	err = errors.Join(err, scanner.Err(), ctx.Err())
	if err != nil {
		if command.Cancel != nil {
			_ = command.Cancel()
		} else {
			_ = command.Process.Kill()
		}
	}
	return errors.Join(err, command.Wait())
}

// VisitStatus hands visit each entry of `git status --porcelain=v2 -z <args>` in repository. A Git LFS
// file that holds the payload its staged pointer names is no change, also where only the project's own
// config sets up Git LFS: the trusted view leaves that filter out, since a box can write it, so Git
// there compares the payload with the pointer. The first error of visit stops Git and comes back.
func VisitStatus(ctx context.Context, repository string, visit func(entry string) error, args ...string) error {
	return visitStatus(ctx, repository, visit, nil, args...)
}

func visitStatus(ctx context.Context, repository string, visit func(string) error, hydrated func(LFSPointer), args ...string) error {
	args = append([]string{"status", "--porcelain=v2", "-z", "--no-renames"}, args...)
	command, err := GitCommand(ctx, repository, args...)
	if err != nil {
		return err
	}
	stderr := &cappedOutput{left: 32 << 10}
	command.Stderr = stderr
	entries := &statusEntries{visit: visit}
	blobs := &lfsStatusReader{ctx: ctx, repository: repository}
	defer blobs.close()
	err = runLFSStatus(ctx, repository, command, entries, blobs.read, hydrated)
	if entries.err != nil {
		return entries.err
	}
	if err = GitStalled(command, err); err != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return fmt.Errorf("git status: %w: %s", err, detail)
		}
		return fmt.Errorf("git status: %w", err)
	}
	return nil
}

// PayloadTimeLimit bounds one pass over a checkout's Git LFS payloads. A box can put a file of any size,
// also a sparse one, where a payload belongs, and co:op must read all of it to know what it is.
const PayloadTimeLimit = 10 * time.Minute

// StatusPath is the state of the index and of the file, as Git's two letters with "." for unchanged, and
// the path of an entry VisitStatus hands over. unmerged marks a conflict. ok is false for a header.
func StatusPath(entry string) (state, path string, unmerged, ok bool) {
	kind, rest, _ := strings.Cut(entry, " ")
	fields := 0 // before the path, after the state
	switch kind {
	case "?":
		return "??", rest, false, rest != ""
	case "1":
		fields = 6
	case "u":
		fields = 8
	default:
		return "", "", false, false
	}
	parts := strings.SplitN(rest, " ", fields+2)
	if len(parts) != fields+2 || len(parts[0]) != 2 {
		return "", "", false, false
	}
	return parts[0], parts[fields+1], kind == "u", true
}

var errStatusChange = errors.New("the checkout has changes")

// HasChanges reports whether `git status <args>` lists any change, as VisitStatus counts them.
// A status that PayloadTimeLimit stopped counts as a change: a caller that drops the error must not
// take a fork it could not read for a clean one.
func HasChanges(repository string, args ...string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), PayloadTimeLimit)
	defer cancel()
	err := VisitStatus(ctx, repository, func(entry string) error {
		if strings.HasPrefix(entry, "# ") { // status.showStash adds a header of its own
			return nil
		}
		return errStatusChange
	}, args...)
	if errors.Is(err, errStatusChange) {
		return true, nil
	}
	return ctx.Err() != nil, errors.Join(err, ctx.Err())
}

type statusEntries struct {
	visit func(string) error
	err   error
}

func (s *statusEntries) Write(record []byte) (int, error) {
	if s.err = s.visit(strings.TrimSuffix(string(record), "\x00")); s.err != nil {
		return 0, s.err
	}
	return len(record), nil
}

// cappedOutput keeps the start of what a command writes.
type cappedOutput struct {
	bytes.Buffer
	left int
}

func (o *cappedOutput) Write(data []byte) (int, error) {
	kept := min(len(data), o.left)
	o.left -= kept
	o.Buffer.Write(data[:kept])
	return len(data), nil
}

// lfsStatusReader answers the reads of verifiedLFSStatus from two running Git processes, started at the
// first: a checkout can hold thousands of LFS files, and two new processes for each took seconds.
type lfsStatusReader struct {
	ctx               context.Context
	repository        string
	attributes, blobs *lfsReader
}

func (r *lfsStatusReader) read(limit int, args ...string) ([]byte, error) {
	subject := args[len(args)-1]
	if args[0] == "check-attr" {
		if r.attributes == nil {
			var err error
			if r.attributes, err = startLFSReader(r.ctx, r.repository, "check-attr", "--cached", "-z", "--stdin", "filter"); err != nil {
				return nil, err
			}
		}
		filter, err := r.attributes.filterAttribute(subject)
		return []byte(subject + "\x00filter\x00" + filter + "\x00"), err
	}
	if r.blobs == nil {
		var err error
		if r.blobs, err = startLFSReader(r.ctx, r.repository, "cat-file", "--batch"); err != nil {
			return nil, err
		}
	}
	data, size, err := r.blobs.pointerCandidate(subject)
	if err == nil && size > limit {
		err = errors.New("LFS status read exceeds its bound")
	}
	return data, err
}

func (r *lfsStatusReader) close() {
	for _, reader := range []*lfsReader{r.attributes, r.blobs} {
		if reader != nil {
			reader.close()
		}
	}
}

func verifiedLFSStatus(ctx context.Context, root *os.Root, record []byte, read func(int, ...string) ([]byte, error)) (pointer LFSPointer, ok bool) {
	fields := bytes.SplitN(record, []byte(" "), 9)
	if len(fields) != 9 || string(fields[0]) != "1" || len(fields[1]) != 2 || fields[1][1] != 'M' ||
		string(fields[2]) != "N..." ||
		!bytes.Equal(fields[4], fields[5]) {
		return pointer, false
	}
	blobID := string(fields[7])
	if !ValidObjectID(blobID) {
		return pointer, false
	}
	path := string(fields[8])
	if !filepath.IsLocal(path) || path == "." {
		return pointer, false
	}
	attribute, err := read(len(path)+32, "check-attr", "-z", "--cached", "filter", "--", path)
	if err != nil || string(attribute) != path+"\x00filter\x00lfs\x00" {
		return pointer, false
	}
	data, err := read(1024, "cat-file", "blob", blobID)
	if err != nil {
		return pointer, false
	}
	oid, size, ok := ParseLFSPointer(data)
	if !ok {
		return pointer, false
	}
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return pointer, false
	}
	file, err := root.Open(path)
	if err != nil {
		return pointer, false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Size() != size || !os.SameFile(info, opened) {
		return pointer, false
	}
	if err := copyLFS(ctx, io.Discard, file, size, oid); err != nil {
		return pointer, false
	}
	finalPath, err := root.Lstat(path)
	finalFile, finalErr := file.Stat()
	pointer = LFSPointer{Path: path, OID: oid, Size: size, Mode: info.Mode().Perm(), blob: blobID, data: data}
	return pointer, err == nil && finalErr == nil && finalPath.Mode().IsRegular() && finalFile.Mode().IsRegular() &&
		os.SameFile(info, finalPath) && os.SameFile(opened, finalFile) &&
		finalPath.Size() == size && finalFile.Size() == size && finalPath.Mode() == info.Mode() &&
		finalFile.Mode() == opened.Mode() && finalPath.ModTime() == info.ModTime() && finalFile.ModTime() == opened.ModTime()
}

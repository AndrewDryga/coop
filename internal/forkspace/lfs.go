package forkspace

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type LFSPointer struct {
	Path string
	OID  string
	Size int64
	Mode os.FileMode
	data []byte
}

// VisitLFSPointers streams a pinned checkout's tree, attributes and small blobs.
// Neither worktree attributes nor executable Git filters determine its result.
func VisitLFSPointers(ctx context.Context, repository, commit string, visit func(LFSPointer) error) error {
	if !ValidObjectID(commit) {
		return errors.New("invalid LFS source commit")
	}
	_, err := ObserveGit(ctx, repository,
		"diff-index", "--cached", "--quiet", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", commit, "--")
	if err != nil {
		return errors.New("LFS checkout index does not match the pinned tree")
	}
	return visitTreeLFSPointers(ctx, repository, commit, visit)
}

// CopyRebaseTargetLFS populates the private resolver's object cache before
// switching trees. Its real index must still describe the original fork.
// Attribute lookup uses a separate index populated from the target commit.
func CopyRebaseTargetLFS(ctx context.Context, repository, commit string, sources ...string) error {
	if !ValidObjectID(commit) {
		return errors.New("invalid LFS rebase target")
	}
	root, err := openLFSMetadata(repository)
	if err != nil {
		return err
	}
	defer root.Close()
	return visitTreeLFSPointers(ctx, repository, commit, func(pointer LFSPointer) error {
		return ensureLFSObject(ctx, root, pointer, sources)
	})
}

// PublishChangedLFS transfers only payloads referenced by the changed
// paths in this particular tree. Other paths can be deliberately unhydrated.
// The real index can have different staged data on both sides.
func PublishChangedLFS(ctx context.Context, source, repository, tree string, names map[string]bool) error {
	if !ValidObjectID(tree) {
		return errors.New("invalid LFS publication tree")
	}
	if len(names) == 0 {
		return nil
	}
	root, err := openLFSMetadata(repository)
	if err != nil {
		return err
	}
	defer root.Close()
	return visitSelectedLFSPointers(ctx, source, tree, names, func(p LFSPointer) error {
		return ensureLFSObject(ctx, root, p, []string{source})
	})
}

// CopyLandedLFS gives repository its own copy of each Git LFS payload that the commits from..to add
// and source holds, for a land that brings those commits by Git's object transfer alone: Git moves
// the pointers, and the payloads would go with the fork. It covers every version the commits add,
// since a later push sends them all. A payload neither store has is left to Git LFS, whose server
// may have it. Blobs are read as pointers whatever the attributes say, and each payload is checked
// against its pointer's hash and size. A source with no LFS store costs one look at its folder.
// elsewhere is the storage the project's Git LFS reads when payloads could not go there (landedLFS).
func CopyLandedLFS(ctx context.Context, source, repository, from, to string) (elsewhere string, err error) {
	if !ValidObjectID(from) || !ValidObjectID(to) {
		return "", errors.New("invalid LFS landing range")
	}
	payloads, err := openLFSMetadata(source)
	if err != nil {
		return "", err
	}
	defer payloads.Close()
	if _, err := payloads.Lstat(filepath.Join("lfs", "objects")); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	store, err := openLandedLFS(ctx, repository)
	if err != nil {
		return "", err
	}
	defer store.root.Close()
	blobs, err := startLFSReader(ctx, repository, "cat-file", "--batch")
	if err != nil {
		return "", err
	}
	defer blobs.close()
	log, err := GitCommand(ctx, repository, "log", "-m", "--raw", "-z", "--no-abbrev", "--no-renames", "--format=", from+".."+to, "--")
	if err != nil {
		return "", err
	}
	seen := map[string]bool{}
	header := ""
	err = VisitGitRecords(log, func(record string) error {
		if header == "" {
			header = record // or nothing: an empty format still ends a commit's entry
			return nil
		}
		fields := strings.Fields(header)
		header = ""
		if len(fields) != 5 || !strings.HasPrefix(fields[0], ":") {
			return errors.New("malformed LFS landing change")
		}
		mode, blob := fields[1], fields[3]
		if mode != "100644" && mode != "100755" || seen[blob] {
			return nil
		}
		seen[blob] = true
		data, _, err := blobs.pointerCandidate(blob)
		if err != nil {
			return err
		}
		oid, size, ok := ParseLFSPointer(data)
		if !ok {
			return nil
		}
		if _, err := payloads.Lstat(lfsMetadataObjectPath(oid)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		elsewhere = store.elsewhere
		return ensureLFSObjectAt(ctx, store.root, store.object(oid), LFSPointer{OID: oid, Size: size}, []string{source})
	})
	return elsewhere, errors.Join(err, ctx.Err())
}

// HydrateLandedLFS replaces the pointers that a checkout from one commit to the other wrote into
// repository's files with their payloads from its own store, and returns the paths that stay
// pointers because the store lacks theirs. Host Git runs under a view, where Git LFS finds no store
// and its filter fails, so the caller runs that checkout with GIT_LFS_SKIP_SMUDGE=1. Only a file that
// still is exactly its committed pointer is written: anything else in its place stays.
func HydrateLandedLFS(ctx context.Context, repository, from, to string) (missing []string, err error) {
	names, entries := map[string]bool{}, map[string]string{}
	if err := VisitTreeDelta(ctx, repository, from, to, func(header, name string) error {
		if fields := strings.Fields(header); len(fields) == 5 {
			names[name], entries[name] = true, fields[1]+" "+fields[3]
		}
		return nil
	}); err != nil || len(names) == 0 {
		return nil, err
	}
	files, err := os.OpenRoot(repository)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	var store landedLFS // opened at the first pointer: storage on a disk that is away matters to no other merge
	defer func() {
		if store.root != nil {
			_ = store.root.Close()
		}
	}()
	var written strings.Builder
	err = visitSelectedLFSPointers(ctx, repository, to, names, func(pointer LFSPointer) error {
		info, err := files.Lstat(pointer.Path)
		if err != nil || requireLFSPointer(files, pointer, info) != nil {
			return nil
		}
		if store.root == nil {
			if store, err = openLandedLFS(ctx, repository); err != nil {
				return err
			}
		}
		object := store.object(pointer.OID)
		if !lfsFileMatches(ctx, store.root, object, pointer) {
			missing = append(missing, pointer.Path)
			return nil
		}
		if err := copyLFSFile(ctx, store.root, object, files, pointer.Path, pointer.Mode, pointer,
			func() error { return requireLFSPointer(files, pointer, info) }); err != nil {
			return err
		}
		written.WriteString(entries[pointer.Path] + "\t" + pointer.Path + "\x00")
		return nil
	})
	if written.Len() == 0 {
		return missing, err
	}
	// The index recorded each pointer's file size, and git calls a file of another size changed without
	// reading it. The same entry without a size makes git read the file, and stages no edit made since.
	index, indexErr := GitCommand(ctx, repository, "update-index", "-z", "--index-info")
	if indexErr == nil {
		index.Stdin = strings.NewReader(written.String())
		indexErr = index.Run()
	}
	return missing, errors.Join(err, indexErr)
}

// DropViewLFSPayloads removes the payloads Git LFS stored in repository's view. Its clean filter,
// which a git status runs on any file it must read, keeps a copy of the file in its store, and under
// a view that store is the view's own folder, which nothing else empties. The repository's store
// has the payloads. Only the objects themselves go: a filter at work in another process keeps the
// folders it is about to write to.
func DropViewLFSPayloads(repository string) error {
	gitDir, commonDir, err := gitDirsOf(repository)
	if err != nil {
		return err
	}
	view, err := cachedGitView(gitDir, commonDir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(view.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), "lfs/objects", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			err = root.Remove(path)
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

func visitTreeLFSPointers(ctx context.Context, repository, commit string, visit func(LFSPointer) error) error {
	return visitSelectedLFSPointers(ctx, repository, commit, nil, visit)
}

func visitSelectedLFSPointers(ctx context.Context, repository, commit string, names map[string]bool, visit func(LFSPointer) error) error {
	blobs, err := startLFSReader(ctx, repository, "cat-file", "--batch")
	if err != nil {
		return err
	}
	defer blobs.close()
	attributes, err := startLFSReaderAt(ctx, repository, commit, "check-attr", "--cached", "-z", "--stdin", "filter")
	if err != nil {
		return err
	}
	defer attributes.close()
	listing, err := startLFSReader(ctx, repository, "ls-tree", "-r", "-l", "-z", commit)
	if err != nil {
		return err
	}
	defer listing.close()
	for {
		record, err := listing.output.ReadSlice(0)
		if errors.Is(err, io.EOF) && len(record) == 0 {
			return errors.Join(listing.command.Wait(), ctx.Err())
		}
		if err != nil {
			return err
		}
		header, path, ok := strings.Cut(strings.TrimSuffix(string(record), "\x00"), "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 4 {
			return errors.New("malformed LFS source tree entry")
		}
		if names != nil && !names[path] {
			continue
		}
		if fields[0] != "100644" && fields[0] != "100755" {
			continue
		}
		size, err := strconv.Atoi(fields[3])
		if err != nil || size < 0 {
			return errors.New("invalid LFS source blob size")
		}
		if _, err := io.WriteString(attributes.input, path+"\x00"); err != nil {
			return err
		}
		for _, expected := range []string{path + "\x00", "filter\x00"} {
			got, err := attributes.output.ReadString(0)
			if err != nil || got != expected {
				return errors.New("LFS source attribute identity changed")
			}
		}
		attribute, err := attributes.output.ReadString(0)
		if err != nil {
			return err
		}
		if attribute != "lfs\x00" {
			continue
		}
		data, length, err := blobs.pointerCandidate(fields[2])
		if err != nil {
			return err
		}
		if length != size {
			return errors.New("LFS source blob identity changed")
		}
		if !looksLikeLFSPointer(data) {
			continue
		}
		oid, payload, ok := ParseLFSPointer(data)
		if !ok || size > 1024 {
			return fmt.Errorf("unsupported LFS pointer at %q", path)
		}
		mode := os.FileMode(0644)
		if fields[0] == "100755" {
			mode = 0755
		}
		if err := visit(LFSPointer{Path: path, OID: oid, Size: payload, Mode: mode, data: data}); err != nil {
			return err
		}
	}
}

func looksLikeLFSPointer(data []byte) bool {
	for _, version := range []string{"https://git-lfs.github.com/spec/v1", "https://hawser.github.com/spec/v1", "http://git-media.io/v/2"} {
		if bytes.HasPrefix(bytes.TrimSpace(data), []byte("version "+version)) {
			return true
		}
	}
	return false
}

type lfsReader struct {
	command *exec.Cmd
	input   io.WriteCloser
	output  *bufio.Reader
	cleanup func()
}

func startLFSReader(ctx context.Context, repository string, args ...string) (*lfsReader, error) {
	return startLFSReaderAt(ctx, repository, "", args...)
}

func startLFSReaderAt(ctx context.Context, repository, commit string, args ...string) (*lfsReader, error) {
	command, cleanup, err := observationGitCommand(ctx, repository, args...)
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			cleanup()
		}
	}()
	command.Env = append(command.Env, "GIT_FLUSH=1", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.attributesFile", "GIT_CONFIG_VALUE_0="+os.DevNull)
	if commit != "" {
		// Cached attributes must use the exact tree, not a later source-index snapshot.
		// This read-tree writes only the observation's private disposable index.
		index := TrustedGitCommand(ctx, repository, command.Env, "read-tree", commit)
		if err := index.Run(); err != nil {
			return nil, err
		}
	}
	input, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := command.StdoutPipe()
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	if err := command.Start(); err != nil {
		_ = input.Close()
		_ = output.Close()
		return nil, err
	}
	started = true
	return &lfsReader{command: command, input: input, output: bufio.NewReaderSize(output, 16<<10), cleanup: cleanup}, nil
}

// pointerCandidate reads the start of a blob from a `cat-file --batch`, with the blob's whole size.
// It inspects a bounded prefix even outside canonical pointer sizes. Otherwise truncated or
// extended pointers silently become the supposed file payload.
func (reader *lfsReader) pointerCandidate(blob string) (data []byte, size int, err error) {
	if _, err := fmt.Fprintln(reader.input, blob); err != nil {
		return nil, 0, err
	}
	header, err := reader.output.ReadString('\n')
	if err != nil {
		return nil, 0, err
	}
	number, ok := strings.CutPrefix(strings.TrimSuffix(header, "\n"), blob+" blob ")
	size, err = strconv.Atoi(number)
	if !ok || err != nil || size < 0 {
		return nil, 0, errors.New("LFS source blob identity changed")
	}
	data = make([]byte, min(size, 1025))
	if _, err := io.ReadFull(reader.output, data); err != nil {
		return nil, 0, err
	}
	if _, err := io.CopyN(io.Discard, reader.output, int64(size-len(data))); err != nil {
		return nil, 0, err
	}
	if end, err := reader.output.ReadByte(); err != nil || end != '\n' {
		return nil, 0, errors.New("incomplete LFS source blob")
	}
	return data, size, nil
}

func (reader *lfsReader) close() {
	_ = reader.input.Close()
	_ = reader.command.Process.Kill()
	_ = reader.command.Wait()
	reader.cleanup()
}

// HydrateLFS copies only the pinned tree's required objects into an unpublished
// checkout's own storage. Existing non-pointer work is never overwritten.
func HydrateLFS(ctx context.Context, repository, commit string, sources ...string) error {
	return hydrateLFS(ctx, repository, commit, false, sources...)
}

func hydrateLFS(ctx context.Context, repository, commit string, publication bool, sources ...string) error {
	root, err := os.OpenRoot(repository)
	if err != nil {
		return err
	}
	defer root.Close()
	objects, err := openLFSMetadata(repository)
	if err != nil {
		return err
	}
	defer objects.Close()
	return VisitLFSPointers(ctx, repository, commit, func(pointer LFSPointer) error {
		object := lfsMetadataObjectPath(pointer.OID)
		if err := ensureLFSObject(ctx, objects, pointer, sources); err != nil {
			return err
		}
		info, err := root.Lstat(pointer.Path)
		if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm()&0111 != 0) != (pointer.Mode&0111 != 0) {
			return fmt.Errorf("refusing redirected or changed LFS file mode at %q", pointer.Path)
		}
		if lfsFileMatches(ctx, root, pointer.Path, pointer) {
			return nil
		}
		file, err := openLFSFile(root, pointer.Path)
		if err != nil {
			return err
		}
		data, readErr := io.ReadAll(io.LimitReader(file, 1025))
		info, statErr := file.Stat()
		_ = file.Close()
		if readErr != nil || statErr != nil || !info.Mode().IsRegular() || !bytes.Equal(data, pointer.data) {
			return fmt.Errorf("refusing to overwrite changed LFS file %q", pointer.Path)
		}
		var beforeRename func() error
		if publication {
			beforeRename = func() error { return requireLFSPointer(root, pointer, info) }
		}
		return copyLFSFile(ctx, objects, object, root, pointer.Path, pointer.Mode, pointer, beforeRename)
	})
}

// CopyLFSObjects retains the pinned index's payloads without a second worktree.
// It also verifies existing objects when called without sources.
func CopyLFSObjects(ctx context.Context, repository, commit string, sources ...string) error {
	root, err := openLFSMetadata(repository)
	if err != nil {
		return err
	}
	defer root.Close()
	return VisitLFSPointers(ctx, repository, commit, func(pointer LFSPointer) error {
		return ensureLFSObject(ctx, root, pointer, sources)
	})
}

func ensureLFSObject(ctx context.Context, root *os.Root, pointer LFSPointer, sources []string) error {
	return ensureLFSObjectAt(ctx, root, lfsMetadataObjectPath(pointer.OID), pointer, sources)
}

// ensureLFSObjectAt is ensureLFSObject for a payload kept at object in root; the sources use Git
// LFS's own layout.
func ensureLFSObjectAt(ctx context.Context, root *os.Root, object string, pointer LFSPointer, sources []string) error {
	if lfsFileMatches(ctx, root, object, pointer) {
		return nil
	}
	// Git LFS does not transfer the empty object. Its identity is locally provable.
	if pointer.Size == 0 && pointer.OID == fmt.Sprintf("%x", sha256.Sum256(nil)) {
		return writeLFSFile(ctx, root, object, 0600, bytes.NewReader(nil), pointer, nil)
	}
	for _, source := range sources {
		sourceRoot, err := openLFSMetadata(source)
		if err != nil {
			return err
		}
		err = copyLFSFile(ctx, sourceRoot, lfsMetadataObjectPath(pointer.OID), root, object, 0600, pointer, nil)
		_ = sourceRoot.Close()
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return fmt.Errorf("missing verified LFS object %s", pointer.OID)
}

func VerifyLFS(ctx context.Context, repository, commit string) error {
	root, err := os.OpenRoot(repository)
	if err != nil {
		return err
	}
	defer root.Close()
	objects, err := openLFSMetadata(repository)
	if err != nil {
		return err
	}
	defer objects.Close()
	return VisitLFSPointers(ctx, repository, commit, func(pointer LFSPointer) error {
		info, err := root.Lstat(pointer.Path)
		if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm()&0111 != 0) != (pointer.Mode&0111 != 0) ||
			!lfsFileMatches(ctx, root, pointer.Path, pointer) || !lfsFileMatches(ctx, objects, lfsMetadataObjectPath(pointer.OID), pointer) {
			return fmt.Errorf("incomplete or modified LFS file %q", pointer.Path)
		}
		return nil
	})
}

func lfsMetadataObjectPath(oid string) string { return lfsStoredObject("lfs", oid) }

func lfsStoredObject(storage, oid string) string {
	return filepath.Join(storage, "objects", oid[:2], oid[2:4], oid)
}

// Native gitfiles and linked worktrees keep LFS in the common metadata store.
// Resolve that directory as data; never let a repository command choose a host path.
func openLFSMetadata(repository string) (*os.Root, error) {
	roots, err := GitMetadataDirectories(repository)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(roots[len(roots)-1])
}

// PublishIsolatedLFS follows the journaled tree checkout, before its ref CAS. No
// reset or filter runs: only exact committed pointers can become verified payloads.
// A failure may leave partial publication and must retain the caller's journal.
func PublishIsolatedLFS(ctx context.Context, source, repository, commit string) error {
	if err := hydrateLFS(ctx, repository, commit, true, source); err != nil {
		return err
	}
	return VerifyLFS(ctx, repository, commit)
}

func requireLFSPointer(root *os.Root, pointer LFSPointer, original os.FileInfo) error {
	info, err := root.Lstat(pointer.Path)
	if err != nil || !os.SameFile(info, original) || info.Mode() != original.Mode() {
		return errors.Join(fmt.Errorf("LFS publication target %q changed while staging", pointer.Path), err)
	}
	file, err := openLFSFile(root, pointer.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(original, opened) || opened.Mode() != original.Mode() {
		return errors.Join(fmt.Errorf("LFS publication target %q changed while opening", pointer.Path), err)
	}
	data, err := io.ReadAll(io.LimitReader(file, 1025))
	if err != nil || !bytes.Equal(data, pointer.data) {
		return errors.Join(fmt.Errorf("LFS publication target %q changed while staging", pointer.Path), err)
	}
	finalFile, statErr := file.Stat()
	finalPath, pathErr := root.Lstat(pointer.Path)
	if statErr != nil || pathErr != nil || !sameLFSFile(original, finalFile) || !sameLFSFile(original, finalPath) {
		return errors.Join(fmt.Errorf("LFS publication target %q changed while checking", pointer.Path), statErr, pathErr)
	}
	return nil
}

// Native hydrated files differ from their index blobs when filters are disabled.
// Before the journaled read-tree, replace only changed, verified old LFS payloads
// with their exact pointers. No filter or reset runs; a later failure is partial
// publication and the journal must stay. Unchanged LFS files remain hydrated.
func PrepareIsolatedLFSCheckout(ctx context.Context, repository, before, publication string) error {
	root, err := os.OpenRoot(repository)
	if err != nil {
		return err
	}
	defer root.Close()
	// One diff names every path the publication changes; each observation is a fresh snapshot of
	// the repository's metadata, so looking up every LFS file one by one cost seconds on a large tree.
	diff, err := ObserveGit(ctx, repository, "diff-tree", "-r", "-z", "--no-renames", "--name-only", before, publication, "--")
	if err != nil {
		return err
	}
	changed := map[string]bool{}
	for _, path := range bytes.Split(diff, []byte{0}) {
		changed[string(path)] = true
	}
	return VisitLFSPointers(ctx, repository, before, func(pointer LFSPointer) error {
		if !changed[pointer.Path] {
			return nil
		}
		old, err := ObserveGit(ctx, repository, "ls-tree", "-z", before, "--", pointer.Path)
		if err != nil {
			return err
		}
		next, err := ObserveGit(ctx, repository, "ls-tree", "-z", publication, "--", pointer.Path)
		if err != nil || bytes.Equal(old, next) {
			return err
		}
		info, err := root.Lstat(pointer.Path)
		if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm()&0111 != 0) != (pointer.Mode&0111 != 0) {
			return errors.Join(errors.New("changed LFS checkout mode before publication"), err)
		}
		if requireLFSPointer(root, pointer, info) == nil {
			return nil
		}
		if !lfsFileMatches(ctx, root, pointer.Path, pointer) {
			return fmt.Errorf("LFS checkout %q changed before publication", pointer.Path)
		}
		guard := func() error {
			current, err := root.Lstat(pointer.Path)
			if err != nil || !os.SameFile(info, current) || info.Mode() != current.Mode() || !lfsFileMatches(ctx, root, pointer.Path, pointer) {
				return errors.Join(fmt.Errorf("LFS checkout %q changed while staging", pointer.Path), err)
			}
			return nil
		}
		digest := sha256.Sum256(pointer.data)
		content := LFSPointer{OID: fmt.Sprintf("%x", digest), Size: int64(len(pointer.data))}
		return writeLFSFile(ctx, root, pointer.Path, pointer.Mode, bytes.NewReader(pointer.data), content, guard)
	})
}

func lfsFileMatches(ctx context.Context, root *os.Root, name string, pointer LFSPointer) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := openLFSFile(root, name)
	if err != nil {
		return false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !sameLFSFile(info, opened) || opened.Size() != pointer.Size || copyLFS(ctx, io.Discard, file, pointer.Size, pointer.OID) != nil {
		return false
	}
	finalFile, statErr := file.Stat()
	finalPath, pathErr := root.Lstat(name)
	return statErr == nil && pathErr == nil && sameLFSFile(info, finalFile) && sameLFSFile(info, finalPath)
}

func sameLFSFile(before, after os.FileInfo) bool {
	return before != nil && after != nil && after.Mode().IsRegular() && os.SameFile(before, after) &&
		before.Mode() == after.Mode() && before.Size() == after.Size() && before.ModTime() == after.ModTime()
}

// openLFSFile opens a regular file for reading. A box can leave a FIFO or a device at any name in
// its store, now or between the two checks, and a plain open of a FIFO waits for a writer.
func openLFSFile(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("the Git LFS file %q is not a regular file", name)
	}
	file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if info, err = file.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.Join(fmt.Errorf("the Git LFS file %q is not a regular file", name), err)
	}
	return file, nil
}

func copyLFSFile(ctx context.Context, source *os.Root, from string, destination *os.Root, to string, mode os.FileMode, pointer LFSPointer, beforeRename func() error) error {
	file, err := openLFSFile(source, from)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() != pointer.Size {
		return errors.New("LFS object does not have the expected size")
	}
	return writeLFSFile(ctx, destination, to, mode, file, pointer, beforeRename)
}

func writeLFSFile(ctx context.Context, destination *os.Root, to string, mode os.FileMode, reader io.Reader, pointer LFSPointer, beforeRename func() error) error {
	if err := destination.MkdirAll(filepath.Dir(to), 0700); err != nil {
		return err
	}
	stage := filepath.Join(filepath.Dir(to), ".coop-lfs-"+rand.Text())
	output, err := destination.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer destination.Remove(stage)
	writeErr := copyLFS(ctx, output, reader, pointer.Size, pointer.OID)
	err = errors.Join(writeErr, output.Sync(), output.Close())
	if err != nil {
		return err
	}
	if beforeRename != nil {
		if err := beforeRename(); err != nil {
			return err
		}
	}
	return destination.Rename(stage, to)
}

func copyLFS(ctx context.Context, writer io.Writer, reader io.Reader, size int64, oid string) error {
	digest := sha256.New()
	buffer := make([]byte, 64<<10)
	written := int64(0)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := reader.Read(buffer)
		written += int64(n)
		if written > size {
			return errors.New("LFS object exceeds its declared size")
		}
		if n > 0 {
			_, _ = digest.Write(buffer[:n])
			if count, err := writer.Write(buffer[:n]); err != nil || count != n {
				return errors.Join(err, io.ErrShortWrite)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil || n == 0 {
			return errors.Join(readErr, io.ErrNoProgress)
		}
	}
	if written != size || fmt.Sprintf("%x", digest.Sum(nil)) != oid {
		return errors.New("LFS object does not match its SHA-256 and size")
	}
	return nil
}

func ParseLFSPointer(pointer []byte) (string, int64, bool) {
	lines := strings.Split(string(pointer), "\n")
	if len(lines) != 4 || lines[3] != "" || lines[0] != "version https://git-lfs.github.com/spec/v1" ||
		!strings.HasPrefix(lines[1], "oid sha256:") || !strings.HasPrefix(lines[2], "size ") {
		return "", 0, false
	}
	oid := strings.TrimPrefix(lines[1], "oid sha256:")
	if len(oid) != 64 || !ValidObjectID(oid) {
		return "", 0, false
	}
	text := strings.TrimPrefix(lines[2], "size ")
	if text == "" || len(text) > 1 && text[0] == '0' {
		return "", 0, false
	}
	for _, digit := range text {
		if digit < '0' || digit > '9' {
			return "", 0, false
		}
	}
	size, err := strconv.ParseInt(text, 10, 64)
	return oid, size, err == nil && size >= 0
}

// MatchesHydratedLFS checks an original file's content hash against an
// actual LFS entry at the base, without consulting working attributes.
func MatchesHydratedLFS(ctx context.Context, repo, base, name, sum string) bool {
	if !ValidObjectID(base) || len(sum) != 64 {
		return false
	}
	match := false
	err := visitSelectedLFSPointers(ctx, repo, base, map[string]bool{name: true}, func(p LFSPointer) error {
		match = p.OID == sum
		return nil
	})
	return err == nil && match
}

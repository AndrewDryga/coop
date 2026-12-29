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
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type LFSPointer struct {
	Path string
	OID  string
	Size int64
	Mode os.FileMode
	blob string // the pointer's own object ID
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
func CopyRebaseTargetLFS(ctx context.Context, repository, commit string, sources ...LFSSource) error {
	if !ValidObjectID(commit) {
		return errors.New("invalid LFS rebase target")
	}
	root, err := openLFSMetadata(repository)
	if err != nil {
		return err
	}
	defer root.Close()
	from := newLFSSources(sources)
	defer from.close()
	return visitTreeLFSPointers(ctx, repository, commit, func(pointer LFSPointer) error {
		_, err := ensureLFSObject(ctx, root, pointer, from)
		return err
	})
}

// PublishChangedLFS transfers only payloads referenced by the changed
// paths in this particular tree. Other paths can be deliberately unhydrated.
// The real index can have different staged data on both sides. pointers reports whether any of those paths may
// be a pointer, whatever the attributes say.
func PublishChangedLFS(ctx context.Context, source, repository, tree string, names map[string]bool) (pointers bool, err error) {
	if !ValidObjectID(tree) {
		return false, errors.New("invalid LFS publication tree")
	}
	if len(names) == 0 {
		return false, nil
	}
	root, err := openLFSMetadata(repository)
	if err != nil {
		return false, err
	}
	defer root.Close()
	from := newLFSSources([]LFSSource{OwnLFS(source)})
	defer from.close()
	sizes := lfsSizes{project: repository}
	err = visitSelectedLFSPointers(ctx, source, tree, names, &pointers, func(p LFSPointer) error {
		if err := sizes.check(ctx, p.Path, p.OID, p.Size); err != nil {
			return err
		}
		_, err := ensureLFSObject(ctx, root, p, from)
		return err
	})
	return pointers, err
}

// CopyLandedLFS gives repository its own copy of each Git LFS payload that the commits from..to add
// and the fork at source holds, for a land that brings those commits by Git's object transfer alone: Git
// moves the pointers, and the payloads would go with the fork. It covers every version the commits add,
// since a later push sends them all. The commits are read in history, blobs are read as pointers whatever
// the attributes say, and each payload is checked against its pointer's hash and size. elsewhere is the
// storage the project's Git LFS reads when payloads could not go there (landedLFS).
//
// A pointer whose payload the fork does not have can name another branch's or another project's file. Its
// hash goes on record before the land, unless from names it, and co:op then takes no such payload from the
// project's stores (LFSSource). Git LFS may still have it on its server. A hash leaves the record when a
// fork brings its payload.
func CopyLandedLFS(ctx context.Context, source, repository, history, from, to string) (elsewhere string, err error) {
	payloads, err := openForkLFSStores(source)
	if err != nil {
		return "", err
	}
	defer closeLFSStores(payloads)
	var store landedLFS
	defer func() {
		if store.root != nil {
			_ = store.root.Close()
		}
	}()
	sizes := lfsSizes{project: repository}
	brought, absent := map[string]bool{}, map[string]int64{}
	if err := visitLandedLFSPointers(ctx, history, from, to, func(pointer LFSPointer) error {
		if err := sizes.check(ctx, pointer.Path, pointer.OID, pointer.Size); err != nil {
			return err
		}
		held := heldLFSStore(payloads, pointer)
		if held < 0 {
			absent[pointer.OID] = pointer.Size
			return nil
		}
		if store.root == nil {
			if store, err = openLandedLFS(ctx, repository); err != nil {
				return err
			}
		}
		brought[pointer.OID] = true
		elsewhere = store.elsewhere
		return bringLFSObject(ctx, payloads[held], store, pointer)
	}); err != nil {
		return elsewhere, err
	}
	return elsewhere, withholdLFS(ctx, repository, history, from, to, brought, absent)
}

// WithholdAbsentLFS is the record CopyLandedLFS makes, for commits from..to that a box made in the private
// copy at source and that go to the project's branch without a land.
func WithholdAbsentLFS(ctx context.Context, source, project, from, to string) error {
	payloads, err := openForkLFSStores(source)
	if err != nil {
		return err
	}
	defer closeLFSStores(payloads)
	sizes := lfsSizes{project: project}
	whole, absent := map[string]bool{}, map[string]int64{}
	if err := visitLandedLFSPointers(ctx, source, from, to, func(pointer LFSPointer) error {
		if err := sizes.check(ctx, pointer.Path, pointer.OID, pointer.Size); err != nil {
			return err
		}
		if !whole[pointer.OID] {
			if _, whole[pointer.OID] = lfsStoreWith(ctx, payloads, pointer); !whole[pointer.OID] {
				absent[pointer.OID] = pointer.Size
			}
		}
		return ctx.Err()
	}); err != nil {
		return err
	}
	maps.DeleteFunc(whole, func(_ string, whole bool) bool { return !whole })
	return withholdLFS(ctx, project, source, from, to, whole, absent)
}

// heldLFSStore is the first of a box's stores with anything in the payload's place, or -1.
func heldLFSStore(stores []landedLFS, pointer LFSPointer) int {
	return slices.IndexFunc(stores, func(own landedLFS) bool {
		_, err := own.root.Lstat(own.object(pointer.OID))
		return !errors.Is(err, os.ErrNotExist)
	})
}

// visitLandedLFSPointers visits the pointer in each blob that the commits from..to add, except one to the
// empty payload, which is no secret. A pointer that only Git LFS understands, such as one with CRLF line
// ends, is refused: Git LFS would fill the file it is in, and co:op would not know which hash it named.
func visitLandedLFSPointers(ctx context.Context, repository, from, to string, visit func(LFSPointer) error) error {
	if !ValidObjectID(from) || !ValidObjectID(to) {
		return errors.New("invalid LFS landing range")
	}
	return visitAddedLFSBlobs(ctx, repository, "", []string{to, "--not", from}, func(path string, data []byte) error {
		oid, size, ok := ParseLFSPointer(data)
		if !ok || len(data) > LFSPointerLimit {
			return fmt.Errorf("%q is a Git LFS pointer in a form that co:op does not support. Write it again with git lfs pointer, and leave the old form out of the commits", path)
		}
		if oid == emptyLFSPayload {
			return nil
		}
		return visit(LFSPointer{Path: path, OID: oid, Size: size})
	})
}

// visitAddedLFSBlobs visits the start of each blob that Git LFS may take for a pointer in what the commits
// that revisions selects add, once. input is for revisions that has --stdin.
func visitAddedLFSBlobs(ctx context.Context, repository, input string, revisions []string, visit func(path string, data []byte) error) error {
	var blobs *lfsReader // most commits have no candidate
	defer func() {
		if blobs != nil {
			blobs.close()
		}
	}()
	// The root commit's files count whatever log.showRoot says.
	stderr := &cappedOutput{left: 4 << 10}
	log, err := GitCommand(ctx, repository, slices.Concat([]string{"log", "--root", "-m", "--raw", "-z", "--no-abbrev", "--no-renames", "--format="}, revisions, []string{"--"})...)
	if err != nil {
		return err
	}
	log.Stderr = stderr
	if input != "" {
		log.Stdin = strings.NewReader(input)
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
		if blobs == nil {
			if blobs, err = startLFSReader(ctx, repository, "cat-file", "--batch"); err != nil {
				return err
			}
		}
		data, _, err := blobs.pointerCandidate(blob)
		if err != nil || !looksLikeLFSPointer(data) {
			return err
		}
		return visit(record, data)
	})
	if said := strings.TrimSpace(stderr.String()); err != nil && said != "" {
		err = fmt.Errorf("%w: %s", err, said)
	}
	return errors.Join(err, ctx.Err())
}

// emptyLFSPayload is the hash of the payload with no bytes, which Git LFS keeps no object for.
var emptyLFSPayload = fmt.Sprintf("%x", sha256.Sum256(nil))

// bringLFSObject copies a payload the fork holds. The fork's file is read even where the project has the
// payload: a box that knows only the hash can put any file there, and has not brought the payload.
func bringLFSObject(ctx context.Context, own, store landedLFS, pointer LFSPointer) error {
	object := store.object(pointer.OID)
	if !lfsFileMatches(ctx, store.root, object, pointer) {
		return copyLFSFile(ctx, own.root, own.object(pointer.OID), store.root, object, 0o600, pointer, nil)
	}
	if !lfsFileMatches(ctx, own.root, own.object(pointer.OID), pointer) {
		return fmt.Errorf("the fork's copy of Git LFS object %s is damaged", pointer.OID)
	}
	return nil
}

// withholdLFS updates the project's record for the commits from..to that brought some payloads and name
// others, by hash and size, that are absent from the box's copy. history holds both.
func withholdLFS(ctx context.Context, project, history, from, to string, brought map[string]bool, absent map[string]int64) error {
	if len(brought) == 0 && len(absent) == 0 {
		return nil
	}
	unread, err := recordForkPointers(ctx, project)
	if err != nil {
		return err
	}
	trusted, err := provenBefore(ctx, project, unread)
	if err != nil {
		return err
	}
	return changeLFSRecord(ctx, project, func(record lfsRecord) error {
		withheld, landed := record.withheld, map[string]bool{}
		if len(absent) > 0 {
			log, err := GitCommand(ctx, history, "log", "-z", "--format=%H", to, "--not", from, "--")
			if err != nil {
				return err
			}
			if err := VisitGitRecords(log, func(commit string) error {
				landed[commit] = true
				return nil
			}); err != nil {
				return err
			}
			if err := visitTreeLFSPointers(ctx, history, from, func(pointer LFSPointer) error {
				// One already on record stays, although from may name it: an earlier land put it there.
				if _, listed := withheld[pointer.OID]; !listed {
					delete(absent, pointer.OID)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		for oid := range absent {
			delete(record.unlanded, oid)
		}
		return listAbsentLFS(ctx, project, withheld, brought, absent, landed, trusted)
	})
}

// ChangedFiles names the files that differ between two commits.
func ChangedFiles(ctx context.Context, repository, from, to string) (map[string]bool, error) {
	names := map[string]bool{}
	err := VisitTreeDelta(ctx, repository, from, to, func(_, name string) error {
		names[name] = true
		return nil
	})
	return names, err
}

// RebasedFiles names the files that a rebase in repository writes on its way from the branch at tip
// to onto and back up through the branch's own commits, whether it finishes or is aborted: a file can
// be the same at both ends and written in between.
func RebasedFiles(ctx context.Context, repository, tip, onto string) (map[string]bool, error) {
	names, err := ChangedFiles(ctx, repository, tip, onto)
	if err != nil {
		return nil, err
	}
	log, err := GitCommand(ctx, repository, "log", "-m", "--name-only", "-z", "--no-renames", "--format=", onto+".."+tip, "--")
	if err != nil {
		return nil, err
	}
	err = VisitGitRecords(log, func(name string) error {
		names[name] = true
		return nil
	})
	return names, err
}

// HydrateLFSFiles writes the payloads of the named files of commit (all with nil names), which the
// project at repository has checked out, over their pointers, and returns the paths that stay pointers.
// Host Git runs under a view, where Git LFS finds no store and its filter fails, so the caller runs the
// checkout itself with CheckoutEnv. It looks in every store the person's Git LFS uses there, withheld
// payloads too, so only for files whose payloads DehydrateLFSFiles just replaced: see HydrateLandedLFSFiles
// and HydrateForkLFSFiles. Only a file
// that still is exactly its committed pointer is written: anything else in its place stays.
func HydrateLFSFiles(ctx context.Context, repository, commit string, names map[string]bool) (missing []string, err error) {
	return hydrateLFSFiles(ctx, repository, commit, names, LFSSource{repository: repository, kind: restoredLFS})
}

// HydrateLandedLFSFiles is HydrateLFSFiles for the files a land of a fork's commits changed: a payload
// that the fork named and did not have stays out (CopyLandedLFS).
func HydrateLandedLFSFiles(ctx context.Context, repository, commit string, names map[string]bool) (missing []string, err error) {
	return hydrateLFSFiles(ctx, repository, commit, names, LFSSource{repository: repository, kind: landedPaths})
}

// ForkLFS names the two sides whose payloads HydrateForkLFSFiles may use.
type ForkLFS struct {
	Fork, Project string
	Onto          string // the project's commit that the fork is rebased onto
}

// HydrateForkLFSFiles is HydrateLFSFiles for a checkout of a fork's commit: the fork itself, or a copy
// of it. The project gives the payloads that its own commits name: from.Onto, and the commits co:op put the
// fork on before, for a fork put back as it was before a rebase. The fork cannot say where its work starts:
// its box could reset it to any older commit of the project and read that commit's files.
func HydrateForkLFSFiles(ctx context.Context, checkout, commit string, names map[string]bool, from ForkLFS) (missing []string, err error) {
	var commits []string
	if ValidObjectID(from.Onto) && GitRun(from.Project, "merge-base", "--is-ancestor", from.Onto, "HEAD") == nil {
		commits = append(commits, from.Onto)
		bases, _ := readForkBases(from.Project, filepath.Base(from.Fork)) // without a record only Onto counts
		for _, base := range bases {
			// A base can be gone after the project's history was rewritten.
			if GitRun(from.Project, "cat-file", "-e", base+"^{commit}") == nil {
				commits = append(commits, base)
			}
		}
	}
	return hydrateLFSFiles(ctx, checkout, commit, names, OwnLFS(from.Fork), LFSSource{repository: from.Project, kind: forkLFS, commits: commits})
}

// fillNewFork does for the new fork at ws what Git LFS does in a clone, except for withheld payloads: it
// copies the payloads its checkout names from the project into the fork's own store and files.
func fillNewFork(ctx context.Context, project, ws string) error {
	head, err := gitOutputContext(ctx, ws, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, PayloadTimeLimit)
	defer cancel()
	own, err := openForkLFSStores(ws)
	if err != nil {
		return err
	}
	defer closeLFSStores(own)
	from := newLFSSources([]LFSSource{{repository: project, kind: forkLFS, commits: []string{head}}})
	defer from.close()
	if err := visitTreeLFSPointers(ctx, ws, head, func(pointer LFSPointer) error {
		// The box's own Git LFS may still fetch one that is not there.
		_, _, err := from.copyTo(ctx, pointer, own[0].root, own[0].object(pointer.OID))
		return err
	}); err != nil {
		return err
	}
	_, err = hydrateLFSFiles(ctx, ws, head, nil, OwnLFS(ws))
	return err
}

func hydrateLFSFiles(ctx context.Context, repository, commit string, names map[string]bool, sources ...LFSSource) (missing []string, err error) {
	files, err := os.OpenRoot(repository)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	payloads := newLFSSources(sources)
	defer payloads.close()
	var written strings.Builder
	err = visitUnhydratedLFS(ctx, repository, commit, names, files, func(pointer LFSPointer, info os.FileInfo) error {
		store, ok, err := payloads.find(ctx, pointer)
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if !ok {
			missing = append(missing, pointer.Path)
			return nil
		}
		if err := copyLFSFile(ctx, store.root, store.object(pointer.OID), files, pointer.Path, pointer.Mode, pointer,
			func() error { return requireLFSPointer(files, pointer, info) }); err != nil {
			return err
		}
		mode := "100644"
		if pointer.Mode&0111 != 0 {
			mode = "100755"
		}
		written.WriteString(mode + " " + pointer.blob + "\t" + pointer.Path + "\x00")
		return nil
	})
	if written.Len() == 0 {
		return missing, err
	}
	// The index recorded each pointer's file size, and git calls a file of another size changed without
	// reading it. The same entry without a size makes git read the file, and stages no edit made since.
	index, indexErr := GitCommand(context.WithoutCancel(ctx), repository, "update-index", "-z", "--index-info")
	if indexErr == nil {
		index.Stdin = strings.NewReader(written.String())
		indexErr = index.Run()
	}
	return missing, errors.Join(err, indexErr)
}

// visitUnhydratedLFS visits the named files of commit that still are exactly their committed pointers.
func visitUnhydratedLFS(ctx context.Context, repository, commit string, names map[string]bool, files *os.Root, visit func(LFSPointer, os.FileInfo) error) error {
	if names != nil && len(names) == 0 {
		return nil
	}
	return visitSelectedLFSPointers(ctx, repository, commit, names, nil, func(pointer LFSPointer) error {
		info, err := files.Lstat(pointer.Path)
		if err != nil || requireLFSPointer(files, pointer, info) != nil {
			return nil
		}
		return visit(pointer, info)
	})
}

// UnhydratedLFSFiles lists the named files of the project at repository that hold their pointers although
// its stores have the payloads. One whose payload is withheld is not among them: it landed as a pointer.
func UnhydratedLFSFiles(ctx context.Context, repository, commit string, names map[string]bool) (paths []string, err error) {
	files, err := os.OpenRoot(repository)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	payloads := newLFSSources([]LFSSource{{repository: repository, kind: landedPaths}})
	defer payloads.close()
	err = visitUnhydratedLFS(ctx, repository, commit, names, files, func(pointer LFSPointer, _ os.FileInfo) error {
		_, ok, err := payloads.find(ctx, pointer)
		if ok {
			paths = append(paths, pointer.Path)
		}
		return errors.Join(err, ctx.Err())
	})
	return paths, err
}

// DehydrateLFSFiles puts the pointer back in place of each hydrated Git LFS file of the project at
// repository that the trusted view would call changed, among names: with Git LFS set up only in the
// project's config, a fast-forward refuses to replace such files. Each payload is in a store of the
// project before its file is replaced. It returns the paths, for HydrateLFSFiles.
func DehydrateLFSFiles(ctx context.Context, repository string, names map[string]bool) (map[string]bool, error) {
	return dehydrateLFSFiles(ctx, repository, names, func() ([]landedLFS, error) { return openLFSStores(ctx, repository) })
}

// DehydrateForkLFSFiles is DehydrateLFSFiles for every file of a fork, which a rebase would refuse. The
// payloads go to the fork's own store, where HydrateForkLFSFiles finds them again.
func DehydrateForkLFSFiles(ctx context.Context, fork string) (map[string]bool, error) {
	return dehydrateLFSFiles(ctx, fork, nil, func() ([]landedLFS, error) { return openForkLFSStores(fork) })
}

func dehydrateLFSFiles(ctx context.Context, repository string, names map[string]bool, open func() ([]landedLFS, error)) (map[string]bool, error) {
	var hydrated []LFSPointer
	err := visitStatus(ctx, repository, func(string) error { return nil }, func(pointer LFSPointer) {
		if names == nil || names[pointer.Path] {
			hydrated = append(hydrated, pointer)
		}
	}, "--untracked-files=no", "--ignore-submodules=all")
	if err != nil || len(hydrated) == 0 {
		return nil, err
	}
	files, err := os.OpenRoot(repository)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	stores, err := open()
	if err != nil {
		return nil, err
	}
	defer closeLFSStores(stores)
	replaced := map[string]bool{}
	for _, pointer := range hydrated {
		if err := storeLFSFile(ctx, stores, files, pointer); err != nil {
			return replaced, fmt.Errorf("keep the payload of the Git LFS file %q: %w", pointer.Path, err)
		}
		content := LFSPointer{OID: fmt.Sprintf("%x", sha256.Sum256(pointer.data)), Size: int64(len(pointer.data))}
		if err := writeLFSFile(ctx, files, pointer.Path, pointer.Mode, bytes.NewReader(pointer.data), content, func() error {
			if !lfsFileMatches(ctx, files, pointer.Path, pointer) {
				return fmt.Errorf("the Git LFS file %q changed", pointer.Path)
			}
			return nil
		}); err != nil {
			return replaced, err
		}
		replaced[pointer.Path] = true
	}
	return replaced, nil
}

// storeLFSFile makes sure one of stores holds the payload that the file at pointer.Path holds.
func storeLFSFile(ctx context.Context, stores []landedLFS, files *os.Root, pointer LFSPointer) error {
	if _, ok := lfsStoreWith(ctx, stores, pointer); ok {
		return nil
	}
	return copyLFSFile(ctx, files, pointer.Path, stores[0].root, stores[0].object(pointer.OID), 0o600, pointer, nil)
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
	return visitSelectedLFSPointers(ctx, repository, commit, nil, nil, visit)
}

func visitSelectedLFSPointers(ctx context.Context, repository, commit string, names map[string]bool, any *bool, visit func(LFSPointer) error) error {
	return visitLFSBlobs(ctx, repository, commit, names, any, func(pointer LFSPointer) error {
		if pointer.OID == "" {
			return fmt.Errorf("unsupported LFS pointer at %q", pointer.Path)
		}
		return visit(pointer)
	})
}

// visitLFSBlobs also visits each pointer in a form that only Git LFS reads, without its hash and size.
// any, if it is not nil, becomes true for a pointer in a file that is no Git LFS file too.
func visitLFSBlobs(ctx context.Context, repository, commit string, names map[string]bool, any *bool, visit func(LFSPointer) error) error {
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
		attribute, err := attributes.filterAttribute(path)
		if err != nil {
			return err
		}
		filled := attribute == "lfs"
		if !filled && (any == nil || *any) {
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
		if any != nil {
			*any = true
		}
		if !filled {
			continue
		}
		oid, payload, ok := ParseLFSPointer(data)
		if !ok || size > LFSPointerLimit {
			oid, payload = "", 0
		}
		mode := os.FileMode(0644)
		if fields[0] == "100755" {
			mode = 0755
		}
		if err := visit(LFSPointer{Path: path, OID: oid, Size: payload, Mode: mode, blob: fields[2], data: data}); err != nil {
			return err
		}
	}
}

// lfsPayloads is each hash that Git LFS may take from the pointer data, with the payload's size, or -1 where
// only Git LFS reads the form, such as one with CRLF line ends or blank lines. data that is no pointer has none.
func lfsPayloads(data []byte) map[string]int64 {
	if !looksLikeLFSPointer(data) {
		return nil
	}
	if oid, size, exact := ParseLFSPointer(data); exact {
		return map[string]int64{oid: size}
	}
	payloads := map[string]int64{}
	for _, found := range lfsHashes.FindAllSubmatch(data, -1) {
		payloads[strings.ToLower(string(found[1]))] = -1
	}
	return payloads
}

func looksLikeLFSPointer(data []byte) bool {
	for _, version := range []string{"https://git-lfs.github.com/spec/v1", "https://hawser.github.com/spec/v1", "http://git-media.io/v/2"} {
		if bytes.HasPrefix(bytes.TrimSpace(data), []byte("version "+version)) {
			return true
		}
	}
	// Git LFS also reads a pointer with the lines of its extensions, ext-<digit>-<name>, before the version.
	// Like Git LFS, take it for one only when it names the program too.
	text := bytes.TrimSpace(data)
	return len(text) > 6 && bytes.HasPrefix(text, []byte("ext-")) && text[4] >= '0' && text[4] <= '9' && text[5] == '-' &&
		slices.ContainsFunc([]string{"git-media", "hawser", "git-lfs"}, func(name string) bool { return bytes.Contains(text, []byte(name)) })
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

// filterAttribute is path's filter attribute from a `check-attr -z --stdin filter`.
func (reader *lfsReader) filterAttribute(path string) (string, error) {
	if _, err := io.WriteString(reader.input, path+"\x00"); err != nil {
		return "", err
	}
	for _, expected := range []string{path + "\x00", "filter\x00"} {
		got, err := reader.output.ReadString(0)
		if err != nil || got != expected {
			return "", errors.New("LFS source attribute identity changed")
		}
	}
	value, err := reader.output.ReadString(0)
	return strings.TrimSuffix(value, "\x00"), err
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
// A payload that a ProjectLFS source withholds stays a pointer.
func HydrateLFS(ctx context.Context, repository, commit string, sources ...LFSSource) error {
	return hydrateLFS(ctx, repository, commit, false, sources)
}

func hydrateLFS(ctx context.Context, repository, commit string, publication bool, sources []LFSSource) error {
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
	from := newLFSSources(sources)
	defer from.close()
	return VisitLFSPointers(ctx, repository, commit, func(pointer LFSPointer) error {
		object := lfsMetadataObjectPath(pointer.OID)
		if publication {
			// The store there may hold a payload that the published commits only name.
			if held, withheld, err := from.holds(ctx, pointer); err != nil || !held && withheld {
				return err
			} else if !held && pointer.OID != emptyLFSPayload {
				return fmt.Errorf("missing verified LFS object %s", pointer.OID)
			}
		}
		if present, err := ensureLFSObject(ctx, objects, pointer, from); err != nil || !present {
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
func CopyLFSObjects(ctx context.Context, repository, commit string, sources ...LFSSource) error {
	root, err := openLFSMetadata(repository)
	if err != nil {
		return err
	}
	defer root.Close()
	from := newLFSSources(sources)
	defer from.close()
	return VisitLFSPointers(ctx, repository, commit, func(pointer LFSPointer) error {
		_, err := ensureLFSObject(ctx, root, pointer, from)
		return err
	})
}

// ensureLFSObject makes sure root's store has the pointer's payload. present is false, with no error, only
// for one that a project source withholds and no other source has.
func ensureLFSObject(ctx context.Context, root *os.Root, pointer LFSPointer, sources *lfsSources) (present bool, err error) {
	object := lfsMetadataObjectPath(pointer.OID)
	if lfsFileMatches(ctx, root, object, pointer) {
		return true, nil
	}
	// Git LFS does not transfer the empty object. Its identity is locally provable.
	if pointer.Size == 0 && pointer.OID == emptyLFSPayload {
		return true, writeLFSFile(ctx, root, object, 0600, bytes.NewReader(nil), pointer, nil)
	}
	found, withheld, err := sources.copyTo(ctx, pointer, root, object)
	if err != nil || found || withheld {
		return found, err
	}
	return false, fmt.Errorf("missing verified LFS object %s", pointer.OID)
}

// VerifyLFS checks that every Git LFS file of commit holds its payload and that the store does too. A file
// may be its pointer where a ProjectLFS source withholds the payload.
func VerifyLFS(ctx context.Context, repository, commit string, sources ...LFSSource) error {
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
	from := newLFSSources(sources)
	defer from.close()
	return VisitLFSPointers(ctx, repository, commit, func(pointer LFSPointer) error {
		info, err := root.Lstat(pointer.Path)
		if err == nil && info.Mode().IsRegular() && (info.Mode().Perm()&0111 != 0) == (pointer.Mode&0111 != 0) {
			if lfsFileMatches(ctx, root, pointer.Path, pointer) && lfsFileMatches(ctx, objects, lfsMetadataObjectPath(pointer.OID), pointer) {
				return nil
			}
			if requireLFSPointer(root, pointer, info) == nil {
				if _, withheld, err := from.holds(ctx, pointer); err != nil || withheld {
					return err
				}
			}
		}
		return fmt.Errorf("incomplete or modified LFS file %q", pointer.Path)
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
func PublishIsolatedLFS(ctx context.Context, repository, commit string, sources ...LFSSource) error {
	if err := hydrateLFS(ctx, repository, commit, true, sources); err != nil {
		return err
	}
	return VerifyLFS(ctx, repository, commit, sources...)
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
	err := visitSelectedLFSPointers(ctx, repo, base, map[string]bool{name: true}, nil, func(p LFSPointer) error {
		match = p.OID == sum
		return nil
	})
	return err == nil && match
}

package forkspace

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// LFSSource is where a copy of Git LFS payloads may take them from. Every payload that co:op reads from a
// project's stores comes through here (TestProjectLFSStoresAreReadInOnePlace): those stores also hold the
// files of other branches and, with an lfs.storage in the person's config, of other projects, while a box
// can commit a pointer to any hash it learned.
type LFSSource struct {
	repository string
	kind       lfsSourceKind
	commits    []string
}

type lfsSourceKind uint8

const (
	ownLFS      lfsSourceKind = iota // a fork's or a private copy's own .git folder
	projectLFS                       // the store in the project's Git folder, for what its commits name
	forkLFS                          // projectLFS with the lfs.storage that the person's Git LFS uses there
	landedPaths                      // the project's stores, for the project's own files after a land
	restoredLFS                      // the project's stores, for the files co:op itself just emptied
)

// OwnLFS gives what the .git folder of a fork or a private copy holds, and nothing it points at.
func OwnLFS(repository string) LFSSource { return LFSSource{repository: repository, kind: ownLFS} }

// ProjectLFS gives a payload in the project's Git folder that one of its commits names, and never one on record as
// withheld (withheldLFS). The caller must know from the host's side, not from a box, that the commits are
// the project's. A copy that finds a withheld payload nowhere else leaves the pointer instead of failing,
// so with no commits this source gives nothing and only allows those pointers.
func ProjectLFS(project string, commits ...string) LFSSource {
	return LFSSource{repository: project, kind: projectLFS, commits: commits}
}

// lfsSources opens each source at the first pointer that needs it: storage on a disk that is away matters
// to no copy that finds its payloads before.
type lfsSources struct {
	sources []LFSSource
	open    []openLFSSource
}

type openLFSSource struct {
	stores          []landedLFS
	withheld, named map[string]bool
}

func newLFSSources(sources []LFSSource) *lfsSources {
	return &lfsSources{sources: sources, open: make([]openLFSSource, len(sources))}
}

func (s *lfsSources) close() {
	for _, open := range s.open {
		closeLFSStores(open.stores)
	}
}

// each hands use the stores that may give the pointer's payload, until it takes one. withheld says that a
// project has the hash on record. A record that cannot be read is an error: nothing is given.
func (s *lfsSources) each(ctx context.Context, pointer LFSPointer, use func(landedLFS) (bool, error)) (found, withheld bool, err error) {
	for i, source := range s.sources {
		open := &s.open[i]
		if source.kind != ownLFS && source.kind != restoredLFS {
			if open.withheld == nil {
				if open.withheld, err = readWithheldLFS(source.repository); err != nil {
					return false, withheld, err
				}
			}
			if open.withheld[pointer.OID] {
				withheld = true
				continue
			}
		}
		if source.kind == projectLFS || source.kind == forkLFS {
			if open.named == nil {
				if open.named, err = namedLFSPayloads(ctx, source.repository, source.commits); err != nil {
					return false, withheld, err
				}
			}
			if !open.named[pointer.OID] {
				continue
			}
		}
		if open.stores == nil {
			switch source.kind {
			case ownLFS:
				open.stores, err = openForkLFSStores(source.repository)
			case projectLFS:
				open.stores, err = openDefaultLFSStore(source.repository)
			default:
				open.stores, err = openLFSStores(ctx, source.repository)
			}
			if err != nil {
				return false, withheld, err
			}
		}
		for _, store := range open.stores {
			if found, err := use(store); err != nil || found {
				return found, withheld, err
			}
		}
	}
	return false, withheld, ctx.Err()
}

// find is the store that holds the pointer's payload, whole.
func (s *lfsSources) find(ctx context.Context, pointer LFSPointer) (store landedLFS, ok bool, err error) {
	ok, _, err = s.each(ctx, pointer, func(candidate landedLFS) (bool, error) {
		store = candidate
		return lfsFileMatches(ctx, candidate.root, candidate.object(pointer.OID), pointer), nil
	})
	return store, ok, err
}

// holds reports whether a source can give the pointer's payload, or a project withholds it.
func (s *lfsSources) holds(ctx context.Context, pointer LFSPointer) (held, withheld bool, err error) {
	return s.each(ctx, pointer, func(store landedLFS) (bool, error) {
		return lfsFileMatches(ctx, store.root, store.object(pointer.OID), pointer), nil
	})
}

// copyTo writes the pointer's payload to object in root. A damaged one is an error.
func (s *lfsSources) copyTo(ctx context.Context, pointer LFSPointer, root *os.Root, object string) (found, withheld bool, err error) {
	return s.each(ctx, pointer, func(store landedLFS) (bool, error) {
		err := copyLFSFile(ctx, store.root, store.object(pointer.OID), root, object, 0o600, pointer, nil)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	})
}

// lfsStoreWith is the first of stores that holds the pointer's payload, whole.
func lfsStoreWith(ctx context.Context, stores []landedLFS, pointer LFSPointer) (landedLFS, bool) {
	for _, store := range stores {
		if lfsFileMatches(ctx, store.root, store.object(pointer.OID), pointer) {
			return store, true
		}
	}
	return landedLFS{}, false
}

func namedLFSPayloads(ctx context.Context, project string, commits []string) (map[string]bool, error) {
	named := map[string]bool{}
	for i, commit := range commits {
		if slices.Contains(commits[:i], commit) {
			continue
		}
		if err := visitTreeLFSPointers(ctx, project, commit, func(pointer LFSPointer) error {
			named[pointer.OID] = true
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return named, nil
}

// WithheldLFS finds the project's working files that hold a payload on its record. The person's own
// git lfs checkout or git lfs pull fills one, as its pointer landed. A copy for a box gets the pointer.
type WithheldLFS struct {
	repository, record string

	mu       sync.Mutex
	read     os.FileInfo // the record that payloads comes from, nil for none
	payloads map[string]bool
}

func OpenWithheldLFS(repository string) (*WithheldLFS, error) {
	project, err := withheldLFSProject(repository)
	if err != nil {
		return nil, err
	}
	w := &WithheldLFS{repository: repository, record: filepath.Join(StateDir(project), withheldLFSName)}
	_, err = w.Any()
	return w, err
}

// Any reports whether the project withholds a payload now. A land can add one while a session is open, so
// each question looks at the record again. The nil WithheldLFS is a project without Git.
func (w *WithheldLFS) Any() (bool, error) {
	payloads, err := w.current()
	return len(payloads) != 0, err
}

// Withholds reports whether the payload with this hash is on record now.
func (w *WithheldLFS) Withholds(oid string) (bool, error) {
	payloads, err := w.current()
	return payloads[oid], err
}

func (w *WithheldLFS) current() (map[string]bool, error) {
	if w == nil {
		return nil, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	info, err := os.Lstat(w.record)
	if errors.Is(err, os.ErrNotExist) {
		w.read, w.payloads = nil, nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if w.read == nil || !os.SameFile(w.read, info) || !w.read.ModTime().Equal(info.ModTime()) || w.read.Size() != info.Size() {
		payloads, err := readWithheldLFS(w.repository)
		if err != nil {
			return nil, err
		}
		w.read, w.payloads = info, payloads
	}
	return w.payloads, nil
}

// Pointer is what the project's HEAD or index has at name, when the file there holds a withheld payload with
// the hash sum. It is nil for every other file: a box can name the hash of any file it read, so a match
// with the record alone must not replace one.
func (w *WithheldLFS) Pointer(ctx context.Context, name, sum string) ([]byte, error) {
	payloads, err := w.current()
	if err != nil || !payloads[sum] {
		return nil, err
	}
	for _, list := range [][]string{{"ls-files", "-s", "-z", "--"}, {"ls-tree", "-z", "HEAD", "--"}} {
		out, err := ObserveGit(ctx, w.repository, append(list, ":(literal)"+name)...)
		if err != nil {
			return nil, err
		}
		for entry := range strings.SplitSeq(string(out), "\x00") {
			header, path, _ := strings.Cut(entry, "\t")
			fields := strings.Fields(header)
			if path != name || len(fields) != 3 {
				continue
			}
			object := fields[1] // git ls-files: mode, object, stage
			if list[0] == "ls-tree" {
				object = fields[2] // mode, type, object
			}
			size, err := ObserveGit(ctx, w.repository, "cat-file", "-s", object)
			if err != nil {
				return nil, err
			}
			if n, err := strconv.Atoi(strings.TrimSpace(string(size))); err != nil || n > 1024 {
				continue // no pointer
			}
			var data bytes.Buffer
			if err := ObserveBlob(ctx, w.repository, object, &data); err != nil {
				return nil, err
			}
			if oid, _, ok := ParseLFSPointer(data.Bytes()); ok && oid == sum {
				return data.Bytes(), nil
			}
		}
	}
	return nil, nil
}

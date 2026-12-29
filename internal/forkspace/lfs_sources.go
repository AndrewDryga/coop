package forkspace

import (
	"context"
	"errors"
	"os"
	"slices"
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
	stores   []landedLFS
	read     bool // withheld and missing are there
	withheld withheldPayloads
	named    map[string]bool
	missing  func(oid string) bool // a withheld payload that the project's own commits do not name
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
// project has the hash on record, unless only a fork named it so far: then its payload is missing, and the fork
// must not land without anybody seeing that. A record that cannot be read is an error: nothing is given.
func (s *lfsSources) each(ctx context.Context, pointer LFSPointer, use func(landedLFS) (bool, error)) (found, withheld bool, err error) {
	for i, source := range s.sources {
		open := &s.open[i]
		if source.kind != ownLFS && source.kind != restoredLFS {
			if !open.read {
				if open.withheld, err = readWithheldLFS(ctx, source.repository); err != nil {
					return false, withheld, err
				}
				if source.kind == landedPaths {
					// The project's own files go to no box. An unread fork keeps none of them empty.
					open.withheld.unread = nil
				}
				if open.missing, err = missingLFS(ctx, source, open.withheld); err != nil {
					return false, withheld, err
				}
				open.read = true
			}
			if open.withheld.has(pointer.OID) {
				withheld = withheld || !open.missing(pointer.OID)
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

// missingLFS tells the withheld payloads that only a fork's commits name, or that nothing on record names while
// a fork is unread. Those the project's own commit names came with a pull, or are its own.
func missingLFS(ctx context.Context, source LFSSource, withheld withheldPayloads) (func(oid string) bool, error) {
	unlanded, err := unlandedLFS(source.repository)
	if err != nil || len(unlanded) == 0 && len(withheld.unread) == 0 {
		return func(string) bool { return false }, err
	}
	commits := source.commits
	if head, err := gitOutputContext(ctx, source.repository, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		commits = append([]string{head}, commits...)
	}
	named, err := namedLFSPayloads(ctx, source.repository, commits)
	return func(oid string) bool { return !named[oid] && (unlanded[oid] || !withheld.listed[oid]) }, err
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

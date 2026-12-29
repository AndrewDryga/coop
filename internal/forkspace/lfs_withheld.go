package forkspace

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// WithheldLFS asks the project's record while a copy for a box is made or kept in sync, and updates it for
// what the box saves.
type WithheldLFS struct {
	repository string
	project    string // whose record it is, "" for a repository that has none

	mu     sync.Mutex
	read   os.FileInfo // the record that listed comes from, nil for none
	listed map[string][]string
	head   string          // the commit that now is for
	now    map[string]bool // listed, without what the project's history proves (withheldNow)
}

func OpenWithheldLFS(repository string) (*WithheldLFS, error) {
	project, err := withheldLFSProject(repository)
	if err != nil {
		return nil, err
	}
	w := &WithheldLFS{repository: repository, project: project}
	_, err = w.current()
	return w, err
}

// Readable is the error of a record that cannot be read now. The nil WithheldLFS is a project without Git.
func (w *WithheldLFS) Readable() error {
	_, err := w.current()
	return err
}

// Withholds reports whether boxes must not get the payload with this hash now. A land can change the record
// while a session is open, and so can a checkout of another branch, so each question looks again.
func (w *WithheldLFS) Withholds(ctx context.Context, oid string) (bool, error) {
	listed, err := w.current()
	if err != nil {
		return false, err
	}
	if _, found := listed[oid]; !found {
		return false, nil
	}
	head, _ := gitOutputContext(ctx, w.repository, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.now == nil || w.head != head {
		now, err := withheldNow(ctx, w.repository, w.listed)
		if err != nil {
			return false, err
		}
		w.now, w.head = now, head
	}
	return w.now[oid], nil
}

func (w *WithheldLFS) current() (map[string][]string, error) {
	if w == nil || w.project == "" {
		return nil, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	info, err := os.Lstat(filepath.Join(StateDir(w.project), withheldLFSName))
	if errors.Is(err, os.ErrNotExist) {
		w.read, w.listed, w.now = nil, nil, nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if w.read == nil || !os.SameFile(w.read, info) || !w.read.ModTime().Equal(info.ModTime()) || w.read.Size() != info.Size() {
		listed, err := listWithheldLFS(w.project)
		if err != nil {
			return nil, err
		}
		w.read, w.listed, w.now = info, listed, nil
	}
	return w.listed, nil
}

// Pointer is what the project's HEAD or index has at name, when the file there holds a withheld payload with
// the hash sum: the person's own git lfs checkout or git lfs pull fills one. It is nil for every other file. A
// box can name the hash of any file it read, so a match with the record alone must not replace one. With a
// record that cannot be read, it is an error for each file that Git LFS filled.
func (w *WithheldLFS) Pointer(ctx context.Context, name, sum string) ([]byte, error) {
	withheld, unread := w.Withholds(ctx, sum)
	if unread == nil && !withheld {
		return nil, nil
	}
	pointer, err := committedLFSPointer(ctx, w.repository, name, func(p LFSPointer) bool { return p.OID == sum })
	if err != nil || pointer == nil {
		return nil, err
	}
	return pointer, unread
}

// WithholdsAt reports whether the project commits or stages at name the pointer to a withheld payload of this
// size.
func (w *WithheldLFS) WithholdsAt(ctx context.Context, name string, size int64) (bool, error) {
	listed, err := w.current()
	if err != nil || len(listed) == 0 {
		return false, err
	}
	var failed error
	pointer, err := committedLFSPointer(ctx, w.repository, name, func(p LFSPointer) bool {
		if p.Size != size {
			return false
		}
		withheld, err := w.Withholds(ctx, p.OID)
		failed = errors.Join(failed, err)
		return withheld
	})
	return pointer != nil, errors.Join(failed, err)
}

// committedLFSPointer is the first pointer that match accepts at name in the repository's index or HEAD.
func committedLFSPointer(ctx context.Context, repository, name string, match func(LFSPointer) bool) ([]byte, error) {
	for _, list := range [][]string{{"ls-files", "-s", "-z", "--"}, {"ls-tree", "-z", "HEAD", "--"}} {
		out, err := ObserveGit(ctx, repository, append(list, ":(literal)"+name)...)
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
			size, err := ObserveGit(ctx, repository, "cat-file", "-s", object)
			if err != nil {
				return nil, err
			}
			if n, err := strconv.Atoi(strings.TrimSpace(string(size))); err != nil || n > 1024 {
				continue // no pointer
			}
			var data bytes.Buffer
			if err := ObserveBlob(ctx, repository, object, &data); err != nil {
				return nil, err
			}
			if oid, size, ok := ParseLFSPointer(data.Bytes()); ok && match(LFSPointer{Path: name, OID: oid, Size: size}) {
				return data.Bytes(), nil
			}
		}
	}
	return nil, nil
}

// WithheldFiles finds the withheld payloads among the files that a copy for a box takes from a folder. A
// repository inside it, such as a submodule, names its files in its own commits and has its own record. The
// folder's record counts for them too.
type WithheldFiles struct {
	folder string
	own    *WithheldLFS // nil for a folder without Git

	mu     sync.Mutex
	nested map[string]*WithheldLFS // by folder, "." for own
	at     map[string]string       // the folder in nested that a folder belongs to
}

func OpenWithheldFiles(folder string, git bool) (*WithheldFiles, error) {
	files := &WithheldFiles{folder: folder, nested: map[string]*WithheldLFS{}, at: map[string]string{".": "."}}
	if git {
		var err error
		if files.own, err = OpenWithheldLFS(folder); err != nil {
			return nil, err
		}
	}
	files.nested["."] = files.own
	return files, nil
}

// owner is the repository that name belongs to, as a folder and its record.
func (f *WithheldFiles) owner(name string) (string, *WithheldLFS, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ownerOf(filepath.Dir(name))
}

func (f *WithheldFiles) ownerOf(dir string) (string, *WithheldLFS, error) {
	if at, known := f.at[dir]; known {
		return at, f.nested[at], nil
	}
	at, withheld := dir, (*WithheldLFS)(nil)
	if _, err := os.Lstat(filepath.Join(f.folder, dir, ".git")); err == nil {
		repository := filepath.Join(f.folder, dir)
		withheld, err = OpenWithheldLFS(repository)
		if errors.Is(err, ErrWithheldLFSUnreadable) {
			return "", nil, err
		}
		if err != nil {
			// co:op runs no Git here, for example where the parent module's config is a link, so it never made
			// a record either. Pointer still fails for a file that the folder's record names.
			withheld = &WithheldLFS{repository: repository}
		}
		f.nested[dir] = withheld
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	} else if at, withheld, err = f.ownerOf(filepath.Dir(dir)); err != nil {
		return "", nil, err
	}
	f.at[dir] = at
	return at, withheld, nil
}

// Any reports whether a record that counts for name lists anything.
func (f *WithheldFiles) Any(name string) (bool, error) {
	_, owner, err := f.owner(name)
	if err != nil {
		return false, err
	}
	own, err := f.own.current()
	if err != nil || len(own) != 0 {
		return len(own) != 0, err
	}
	nested, err := owner.current()
	return len(nested) != 0, err
}

// Pointer is WithheldLFS.Pointer for a file of the folder.
func (f *WithheldFiles) Pointer(ctx context.Context, name, sum string) ([]byte, error) {
	dir, owner, err := f.owner(name)
	if err != nil || owner == nil {
		return nil, err
	}
	withheld, err := f.own.Withholds(ctx, sum)
	if err == nil && !withheld {
		withheld, err = owner.Withholds(ctx, sum)
	}
	if err != nil || !withheld {
		return nil, err
	}
	rel, err := filepath.Rel(dir, name)
	if err != nil {
		return nil, err
	}
	return committedLFSPointer(ctx, owner.repository, rel, func(p LFSPointer) bool { return p.OID == sum })
}

// SettleIndex makes Git read the named files again in the copy at dst, which has pointers where the folder has
// payloads. The copy's index came with the size of each payload, and git calls a file of another size changed
// without reading it.
func (f *WithheldFiles) SettleIndex(ctx context.Context, dst string, names []string) error {
	byRepository := map[string][]string{}
	for _, name := range names {
		dir, _, err := f.owner(name)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		byRepository[dir] = append(byRepository[dir], ":(literal)"+rel)
	}
	for dir, names := range byRepository {
		repository := filepath.Join(dst, dir)
		var entries []byte
		for some := range slices.Chunk(names, 500) { // an argument list has a limit
			out, err := ObserveGit(ctx, repository, append([]string{"ls-files", "-s", "-z", "--"}, some...)...)
			if err != nil {
				return err
			}
			entries = append(entries, out...)
		}
		index, err := GitCommand(ctx, repository, "update-index", "-z", "--index-info")
		if err != nil {
			return err
		}
		index.Stdin = bytes.NewReader(entries) // the same entries, without a size
		if err := index.Run(); err != nil {
			return fmt.Errorf("record Git LFS pointers in the copy: %w", errors.Join(err, ctx.Err()))
		}
	}
	return nil
}

// LFSSave is a file that a box saved: its first bytes, at most LFSPointerLimit, and the hash of it all.
type LFSSave struct {
	Start []byte
	Sum   string
}

// LFSPointerLimit is how much of a file Git LFS reads to find out whether it is a pointer.
const LFSPointerLimit = 1024

var lfsHashes = regexp.MustCompile(`(?i)sha256:([0-9a-f]{64})`)

// Names reports whether Git LFS may take the saved file for a pointer.
func (s LFSSave) Names() bool { return looksLikeLFSPointer(s.Start) }

// Save puts on record what a box saved as plain files, before they reach the project. The person can commit
// such a pointer, and no land would see that the box named a payload it did not have. The box's private copy
// is at source. A file that is itself a listed payload shows that the box has it.
func (w *WithheldLFS) Save(ctx context.Context, source string, saves ...LFSSave) error {
	listed, unread := w.current()
	brought, absent := map[string]bool{}, map[string]int64{}
	var stores []landedLFS
	defer func() { closeLFSStores(stores) }()
	for _, save := range saves {
		if w == nil {
			return nil
		}
		if !save.Names() {
			if _, found := listed[save.Sum]; found {
				brought[save.Sum] = true
			}
			continue
		}
		if unread != nil {
			return unread
		}
		oid, size, exact := ParseLFSPointer(save.Start)
		if !exact {
			// Git LFS reads more forms than co:op, such as one with CRLF line ends.
			for _, found := range lfsHashes.FindAllSubmatch(save.Start, -1) {
				absent[strings.ToLower(string(found[1]))] = -1
			}
			continue
		}
		if oid == emptyLFSPayload {
			continue
		}
		if stores == nil {
			// A service's copy has no store, and a box can break its own. Then it shows no payload.
			if stores, _ = openForkLFSStores(source); stores == nil {
				stores = []landedLFS{}
			}
		}
		if _, held := lfsStoreWith(ctx, stores, LFSPointer{OID: oid, Size: size}); held {
			brought[oid] = true
		} else {
			absent[oid] = size
		}
	}
	// Most saves change nothing. The lock and the search are for the others.
	maps.DeleteFunc(brought, func(oid string, _ bool) bool { _, found := listed[oid]; return !found })
	maps.DeleteFunc(absent, func(oid string, _ int64) bool { _, found := listed[oid]; return found })
	if len(brought) == 0 && len(absent) == 0 {
		return ctx.Err()
	}
	return changeWithheldLFS(ctx, w.repository, func(withheld map[string][]string) error {
		return listAbsentLFS(ctx, w.repository, withheld, brought, absent, nil)
	})
}

// SaveStaged is Save for what the box's index at source changes from the tree before to the tree after. A box
// can stage a pointer without ever saving it as a file.
func (w *WithheldLFS) SaveStaged(ctx context.Context, source, before, after string) error {
	if before == after {
		return nil
	}
	blobs, err := startLFSReader(ctx, source, "cat-file", "--batch")
	if err != nil {
		return err
	}
	defer blobs.close()
	var saves []LFSSave
	if err := VisitTreeDelta(ctx, source, before, after, func(header, _ string) error {
		fields := strings.Fields(header)
		if len(fields) != 5 || fields[1] != "100644" && fields[1] != "100755" {
			return nil
		}
		data, _, err := blobs.pointerCandidate(fields[3])
		if save := (LFSSave{Start: data[:min(len(data), LFSPointerLimit)]}); err == nil && save.Names() {
			saves = append(saves, save)
		}
		return err
	}); err != nil {
		return err
	}
	return w.Save(ctx, source, saves...)
}

// listAbsentLFS takes the brought payloads off the list and puts the absent ones on it, by hash and size. One
// that is on it already stays as it is: the person may have committed the box's pointer since, and that commit
// proves nothing. landed is the commits that are about to come from a box. They prove nothing either, also
// where a branch of the project has them.
func listAbsentLFS(ctx context.Context, project string, withheld map[string][]string, brought map[string]bool, absent map[string]int64, landed map[string]bool) error {
	added := map[string]int64{}
	for oid := range brought {
		delete(withheld, oid)
	}
	for oid, size := range absent {
		if brought[oid] {
			continue
		}
		if earlier, found := withheld[oid]; found {
			withheld[oid] = slices.DeleteFunc(slices.Clone(earlier), func(commit string) bool { return landed[commit] })
		} else {
			added[oid] = size
		}
	}
	earlier, err := earlierLFSCommits(ctx, project, added, landed)
	if err != nil {
		return err
	}
	for oid := range added {
		withheld[oid] = earlier[oid]
	}
	return nil
}

// earlierLFSKept bounds the branches' commits that the record keeps for one payload.
const earlierLFSKept = 8

// earlierLFSCommits finds, for each payload, commits of the project that have its pointer as a Git LFS file
// already, before a box's own pointer to it can get into one: a commit of the current branch, or else the last
// ones of the other local branches. Remote-tracking branches and co:op's own review branches do not count,
// since a box's commits get there without a land.
func earlierLFSCommits(ctx context.Context, project string, payloads map[string]int64, landed map[string]bool) (map[string][]string, error) {
	found := map[string][]string{}
	head, err := gitOutputContext(ctx, project, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || len(payloads) == 0 {
		return found, ctx.Err()
	}
	blobs := map[string]string{}
	var ids strings.Builder
	for oid, size := range payloads {
		if size >= 0 {
			id := lfsPointerBlob(oid, size, len(head))
			blobs[id] = oid
			ids.WriteString(id + "\n")
		}
	}
	// Git refuses to search for an object that it does not have, and a new pointer has none.
	check, cleanup, err := observationGitCommand(ctx, project, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	check.Stdin = strings.NewReader(ids.String())
	out, err := check.Output()
	if err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	var search []string
	for line := range strings.Lines(string(out)) {
		if id, kind, _ := strings.Cut(strings.TrimSpace(line), " "); kind == "blob" && blobs[id] != "" {
			search = append(search, "--find-object="+id)
		}
	}
	for _, branches := range [][]string{{head}, {"--exclude=review/*", "--branches", "--not", head}} {
		if len(search) == 0 {
			break
		}
		type use struct{ commit, path, oid string }
		var uses []use
		log, cleanup, err := observationGitCommand(ctx, project, slices.Concat([]string{"log", "--root", "--raw", "-z", "--no-abbrev",
			"--no-renames", "--format=%H"}, search, branches, []string{"--"})...)
		if err != nil {
			return nil, err
		}
		commit, blob := "", ""
		err = VisitGitRecords(log, func(record string) error {
			record = strings.TrimPrefix(record, "\n")
			fields := strings.Fields(record)
			switch {
			case blob != "":
				if oid := blobs[blob]; oid != "" && !landed[commit] {
					uses = append(uses, use{commit, record, oid})
				}
				blob = ""
			case strings.HasPrefix(record, ":") && len(fields) == 5:
				blob = fields[3]
			case ValidObjectID(record):
				commit = record
			default:
				return errors.New("malformed Git LFS history")
			}
			return nil
		})
		cleanup()
		if err != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		kept := 1
		if branches[0] != head {
			kept = earlierLFSKept
		}
		had := maps.Clone(found)
		for _, use := range uses {
			if had[use.oid] != nil || len(found[use.oid]) == kept {
				continue
			}
			if err := visitSelectedLFSPointers(ctx, project, use.commit, map[string]bool{use.path: true}, func(p LFSPointer) error {
				if !slices.Contains(found[p.OID], use.commit) {
					found[p.OID] = append(found[p.OID], use.commit)
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
	}
	return found, nil
}

// lfsPointerBlob is the ID of the blob that Git LFS commits for a payload, in a repository whose IDs have
// length characters.
func lfsPointerBlob(oid string, size int64, length int) string {
	data := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, size)
	var id hash.Hash = sha1.New()
	if length == 64 {
		id = sha256.New()
	}
	_, _ = fmt.Fprintf(id, "blob %d\x00%s", len(data), data)
	return fmt.Sprintf("%x", id.Sum(nil))
}

// withheldNow is the listed payloads without those that the checked-out branch proves to be the project's: it
// has a commit with the pointer that is older than the box's. Another branch's commit counts once it is merged.
func withheldNow(ctx context.Context, repository string, listed map[string][]string) (map[string]bool, error) {
	withheld, wanted := map[string]bool{}, map[string]bool{}
	for oid, earlier := range listed {
		withheld[oid] = true
		for _, commit := range earlier {
			wanted[commit] = true
		}
	}
	if len(wanted) == 0 {
		return withheld, nil
	}
	if _, err := gitOutputContext(ctx, repository, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return withheld, ctx.Err() // no commit yet
	}
	log, cleanup, err := observationGitCommand(ctx, repository, "log", "-z", "--format=%H", "HEAD", "--")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	merged, done := map[string]bool{}, errors.New("found every commit")
	if err := VisitGitRecords(log, func(commit string) error {
		if wanted[commit] {
			merged[commit] = true
			if len(merged) == len(wanted) {
				return done
			}
		}
		return nil
	}); err != nil && !errors.Is(err, done) {
		return nil, errors.Join(err, ctx.Err())
	}
	for oid, earlier := range listed {
		if slices.ContainsFunc(earlier, func(commit string) bool { return merged[commit] }) {
			delete(withheld, oid)
		}
	}
	return withheld, nil
}

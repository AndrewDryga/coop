package networkstate

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Builds up to v11.3.0 filed a project's approval (versions 1 to 3) and withdrawal (version 1) under
// an id keyed with owner.key, and wrote execution records at version 1. This build reads none of
// them. A withdrawal is a barrier, so a store that still holds one must never let a launch through
// that the withdrawal would have refused: oldRecordsFor finds every such file that could belong to a
// project, and projectIdentity, the start of every network operation on a project, refuses by name.
//
// The refusal is per project, the narrowest that stays closed. An approval or withdrawal is filed
// under a hash of its project's path, so with owner.key a file whose name is neither this project's
// plain id nor its keyed one provably belongs to some other project and is left alone. Without the
// key nothing can be proved, so any old-format approval or withdrawal refuses. An execution names
// its project, so it refuses only that project.

var oldFileRE = regexp.MustCompile(`^(approval|withdrawn)-([0-9a-f]{64})\.json$|^(execution)-[0-9a-f]{32}\.json$`)

// OldRecordsError refuses a project whose network records an older coop wrote.
type OldRecordsError struct {
	Project string
	Dir     string
	// Files are approvals and withdrawals; Runs are execution records.
	Files []string
	Runs  []string
	// anchors are the private links an old approval left; Forget removes them with it.
	anchors []string
}

func (e *OldRecordsError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "co:op will not start network work for %s: %s holds records an older co:op wrote, which this co:op no longer reads", e.Project, e.Dir)
	if len(e.Files) > 0 {
		fmt.Fprintf(&b, "\n  approval or withdrawal: %s", strings.Join(e.Files, ", "))
		fmt.Fprintf(&b, "\n  fix: run 'coop net forget --project %s', which removes them and keeps this project's launches refused until you run 'coop approve' there; if the project no longer exists, delete those files from %s instead", e.Project, e.Dir)
	}
	if len(e.Runs) > 0 {
		fmt.Fprintf(&b, "\n  run record: %s", strings.Join(e.Runs, ", "))
		fmt.Fprintf(&b, "\n  fix: open this project once with co:op v12.1.0, which cleans that run up; if the run is long gone, delete the file from %s", e.Dir)
	}
	return b.String()
}

// keyedProjectID is the id builds up to v11.3.0 filed a project's records under. It is only compared
// with a file's name to tell whose the file is, never used to read one; "" without the key.
func (s *Store) keyedProjectID(canonical string) string {
	if len(s.key) != 32 {
		return ""
	}
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte("project-v1\x00" + canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

// oldRecordsFor lists the old-format records that could belong to the project at canonical, nil when
// there are none. Records it cannot read are not listed: the readers of the current format fail on
// those.
func (s *Store) oldRecordsFor(canonical string) (*OldRecordsError, error) {
	dir, err := s.root.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	slices.Sort(names)
	id, keyed := s.projectKey(canonical), s.keyedProjectID(canonical)
	// Every run record and the approvals and withdrawals that could be this project's are checked by
	// their head. Read those heads first, together: opening thousands of small files one by one is
	// most of a scan's cost.
	var wanted []string
	for _, name := range names {
		if match := oldFileRE.FindStringSubmatch(name); match != nil && (match[3] == "execution" || match[2] == id || keyed == "") {
			wanted = append(wanted, name)
		}
	}
	heads := s.fileHeads(wanted)
	found := &OldRecordsError{Project: canonical, Dir: s.path}
	for _, name := range names {
		if keyed != "" && strings.HasPrefix(name, "project-"+keyed+"-") {
			found.anchors = append(found.anchors, name)
		}
		match := oldFileRE.FindStringSubmatch(name)
		head, ok := heads[name]
		switch {
		case match == nil:
		case match[3] == "execution":
			if ok && runIsOld(head, canonical) {
				found.Runs = append(found.Runs, name)
			}
		case keyed != "" && match[2] == keyed:
			found.Files = append(found.Files, name)
		case match[2] == id || keyed == "":
			// Its own name, or no key to prove whose it is: old when its version says so.
			current := withdrawalVersion
			if match[1] == "approval" {
				current = networkApprovalVersion
			}
			if ok && head.Version < current {
				found.Files = append(found.Files, name)
			}
		}
	}
	if len(found.Files) == 0 && len(found.Runs) == 0 {
		return nil, nil
	}
	return found, nil
}

type recordHead struct {
	Version int    `json:"version"`
	Project string `json:"project"`
}

type cachedHead struct {
	info os.FileInfo
	head recordHead
	ok   bool
}

// recordHeads keeps the heads this process has read, by record path. A head is kept while the file
// stays the same file (same inode, size and modification time): every project lookup scans each run
// record, one command looks its project up several times through several Stores, and a host keeps
// thousands of runs. A record replaced or rewritten since is read again, so an old record that
// appears later is still found.
var recordHeads struct {
	sync.Mutex
	m map[string]cachedHead
}

// headReaders bounds how many records fileHeads opens at once.
const headReaders = 8

// fileHeads reads the version and project of each named record, several at a time, and forgets the
// kept heads of this store's records it was not asked for, so a long-lived process does not keep
// the heads of runs long removed. A record it cannot read or parse is left out.
func (s *Store) fileHeads(names []string) map[string]recordHead {
	listed := make(map[string]bool, len(names))
	for _, name := range names {
		listed[filepath.Join(s.path, name)] = true
	}
	recordHeads.Lock()
	for key := range recordHeads.m {
		if filepath.Dir(key) == s.path && !listed[key] {
			delete(recordHeads.m, key)
		}
	}
	recordHeads.Unlock()

	heads := make([]cachedHead, len(names))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(headReaders, len(names)) {
		wg.Go(func() {
			for i := range next {
				heads[i] = s.fileHead(names[i])
			}
		})
	}
	for i := range names {
		next <- i
	}
	close(next)
	wg.Wait()
	out := make(map[string]recordHead, len(names))
	for i, name := range names {
		if heads[i].ok {
			out[name] = heads[i].head
		}
	}
	return out
}

// fileHead is one record's head, from recordHeads while the file is unchanged.
func (s *Store) fileHead(name string) cachedHead {
	key := filepath.Join(s.path, name)
	recordHeads.Lock()
	cached, hit := recordHeads.m[key]
	recordHeads.Unlock()
	if hit {
		info, err := s.root.Lstat(name)
		if err != nil {
			return cachedHead{}
		}
		if os.SameFile(cached.info, info) && cached.info.Size() == info.Size() && cached.info.ModTime().Equal(info.ModTime()) {
			return cached
		}
	}
	cached, err := s.readHead(name)
	if err != nil {
		return cachedHead{}
	}
	recordHeads.Lock()
	if recordHeads.m == nil {
		recordHeads.m = map[string]cachedHead{}
	}
	recordHeads.m[key] = cached
	recordHeads.Unlock()
	return cached
}

// readHead decodes a record's version and project and stops there. Coop writes both among a
// record's first fields, so the rest of a run record, most of its bytes, is neither read nor parsed.
// A record that is not a JSON object, or whose version or project has the wrong type, is not ok.
// The error is a record it could not open or stat, which is not kept.
func (s *Store) readHead(name string) (cachedHead, error) {
	if s.onRead != nil {
		s.onRead(name)
	}
	f, err := s.root.Open(name)
	if err != nil {
		return cachedHead{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return cachedHead{}, err
	}
	head, ok := decodeHead(json.NewDecoder(bufio.NewReaderSize(io.LimitReader(f, maxPrivateRecordBytes), 1024)))
	return cachedHead{info: info, head: head, ok: ok}, nil
}

// decodeHead reads one JSON object up to its version and project fields.
func decodeHead(dec *json.Decoder) (recordHead, bool) {
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return recordHead{}, false
	}
	var head recordHead
	var version, project bool
	for !version || !project {
		if !dec.More() {
			// The whole object was read: a field it lacks is zero, as json.Unmarshal leaves it.
			tok, err := dec.Token()
			return head, err == nil && tok == json.Delim('}')
		}
		tok, err := dec.Token()
		key, isKey := tok.(string)
		if err != nil || !isKey {
			return recordHead{}, false
		}
		switch {
		case !version && strings.EqualFold(key, "version"):
			err, version = dec.Decode(&head.Version), true
		case !project && strings.EqualFold(key, "project"):
			err, project = dec.Decode(&head.Project), true
		default:
			var skip json.RawMessage
			err = dec.Decode(&skip)
		}
		if err != nil {
			return recordHead{}, false
		}
	}
	return head, true
}

// runIsOld reports whether an execution record is below the current version and could be this
// project's: it names its project, so one that provably names another is left alone.
func runIsOld(head recordHead, canonical string) bool {
	if head.Version >= ExecutionVersion {
		return false
	}
	if head.Project == canonical {
		return true
	}
	other, err := canonicalPath(head.Project)
	return err != nil || other == canonical
}

// refuseOldRecords is the refusal projectIdentity makes before any network operation on a project.
func (s *Store) refuseOldRecords(canonical string) error {
	found, err := s.oldRecordsFor(canonical)
	if err != nil {
		return err
	}
	if found != nil {
		return found
	}
	return nil
}

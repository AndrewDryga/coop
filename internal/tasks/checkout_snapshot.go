package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
)

// CheckoutSnapshot keeps the first attempt's content evidence. Unlike a single digest, its
// paths can distinguish accepted committed changes from edits left behind while a task waited.
// It is host memory, never worker-supplied or refreshed on an automatic retry.
type CheckoutSnapshot struct {
	head, fingerprint string
	paths             map[string]checkoutSnapshotPath
	tree              map[string]checkoutTreeEntry
}

type checkoutSnapshotPath struct {
	index, status, digest string
	mode                  os.FileMode
}

type checkoutTreeEntry struct{ mode, object string }

func CaptureCheckoutSnapshot(repo string) (*CheckoutSnapshot, error) {
	return captureCheckoutSnapshot(repo, nil)
}

func captureCheckoutSnapshot(repo string, baseline *CheckoutSnapshot) (*CheckoutSnapshot, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	snapshot := &CheckoutSnapshot{paths: map[string]checkoutSnapshotPath{}}
	snapshot.fingerprint, err = checkoutFingerprint(repo, root, nil, snapshot)
	if err != nil {
		return nil, err
	}
	listing, err := forkspace.GitOutput(repo, "ls-tree", "-r", "-z", "--full-tree", snapshot.head)
	if err != nil {
		return nil, err
	}
	snapshot.tree = map[string]checkoutTreeEntry{}
	for _, record := range strings.Split(listing, "\x00") {
		if record == "" {
			continue
		}
		header, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("invalid checkout tree entry %q", record)
		}
		snapshot.tree[name] = checkoutTreeEntry{fields[0], fields[2]}
	}
	// A staged deletion, or an accepted deletion of a tracked-but-ignored file, can leave bytes
	// that neither the current index nor ls-files --others lists. Inspect those paths directly.
	extra := map[string]bool{}
	for name := range snapshot.tree {
		extra[name] = true
	}
	if baseline != nil {
		for name := range baseline.paths {
			extra[name] = true
		}
	}
	for name := range extra {
		if snapshot.paths[name].digest != "" {
			continue
		}
		var mode os.FileMode
		digest, err := checkoutPathFingerprint(repo, root, name, true, snapshot.tree[name].mode == "160000", nil, &mode)
		if err != nil {
			return nil, err
		}
		snapshot.recordPath(name, digest, mode)
	}
	return snapshot, nil
}

func (s *CheckoutSnapshot) recordMetadata(head, status string) error {
	s.head = head
	records := strings.Split(status, "\x00")
	for i := 0; i < len(records); i++ {
		record := records[i]
		if record == "" {
			continue
		}
		if len(record) < 4 || record[2] != ' ' {
			return fmt.Errorf("invalid checkout status %q", record)
		}
		name := strings.TrimSuffix(record[3:], "/")
		entry := s.paths[name]
		entry.status += record + "\x00"
		if strings.ContainsAny(record[:2], "RC") {
			i++
			if i >= len(records) || records[i] == "" {
				return errors.New("incomplete checkout rename status")
			}
			entry.status += records[i] + "\x00"
		}
		s.paths[name] = entry
	}
	return nil
}

func (s *CheckoutSnapshot) recordPath(name, digest string, mode os.FileMode) {
	entry := s.paths[name]
	entry.digest, entry.mode = digest, mode
	s.paths[name] = entry
}

func (s *CheckoutSnapshot) unchangedExceptCommitted(repo string, current *CheckoutSnapshot) (retErr error) {
	if s.head == current.head {
		// Another session can edit the checkout while the attempt runs, so the refusal names what
		// changed: a person can tell an unrelated edit from the worker's own.
		if changed := changedSnapshotPaths(s.paths, current.paths); len(changed) > 0 {
			return fmt.Errorf("no-change completion found changes in the working tree or index at %s", quotedPaths(changed))
		}
		if s.fingerprint != current.fingerprint {
			return errors.New("no-change completion found changes in the working tree or index")
		}
		return nil
	}
	batch, err := openAuditCommitBatch(repo)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, batch.close()) }()
	names := map[string]bool{}
	for name := range s.paths {
		names[name] = true
	}
	for name := range current.paths {
		names[name] = true
	}
	// Sorted, so a refusal names the same paths every time. The first refusal decides, and a
	// refusal for changes names every changed path, as on an unmoved HEAD.
	var changed []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		dirty, err := s.movedPathRefusal(name, current, batch)
		if err != nil && len(changed) == 0 {
			return err
		}
		if dirty {
			changed = append(changed, name)
		}
	}
	if len(changed) > 0 {
		return fmt.Errorf("no-change completion found changes in the working tree or index at %s", quotedPaths(changed))
	}
	return nil
}

// movedPathRefusal judges one path of a checkout whose HEAD moved by other tasks' accepted commits:
// changed reports changes in the working tree or index that those commits do not explain, and err
// any other refusal.
func (s *CheckoutSnapshot) movedPathRefusal(name string, current *CheckoutSnapshot, batch *auditCommitBatch) (changed bool, err error) {
	before, after := s.paths[name], current.paths[name]
	oldTree, newTree := s.tree[name], current.tree[name]
	// New ignore rules can make a worker's untracked edits disappear from enumeration.
	// Changed submodules need their own commit authority, not the parent's receipt.
	if oldTree != newTree && (strings.EqualFold(path.Base(name), ".gitignore") || oldTree.mode == "160000" || newTree.mode == "160000") {
		return false, fmt.Errorf("no-change completion cannot attribute changed ignore rules or submodule %q", name)
	}
	if oldTree == newTree && before == after {
		return false, nil
	}
	// An accepted commit may consume inherited dirt. What remains must be clean, or
	// exactly the inherited path above; overlapping dirty edits cannot be attributed.
	if oldTree == newTree || !after.cleanAt(name, newTree, batch) {
		return true, nil
	}
	if before.index != "" && after.index != "" && before.hiddenFlags() != after.hiddenFlags() {
		return false, fmt.Errorf("no-change completion changed hidden index flags at %q", name)
	}
	const special = os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	if after.digest != "missing" && before.mode&special != after.mode&special {
		return false, fmt.Errorf("no-change completion changed special permissions at %q", name)
	}
	if after.mode.IsRegular() && (before.digest == "" || before.digest == "missing" || !before.mode.IsRegular()) {
		// Git cannot attest a new path's exact creation mode. Allow ordinary checkout
		// permissions reduced by umask, never extra write or executable permissions.
		allowed := os.FileMode(0o644)
		if newTree.mode == "100755" {
			allowed = 0o755
		}
		if after.mode.Perm() & ^allowed != 0 {
			return false, fmt.Errorf("no-change completion has uncommitted permissions on new file %q", name)
		}
	}
	permissionMask := os.FileMode(0o777)
	if oldTree.mode != newTree.mode {
		permissionMask &^= 0o111 // Git records the executable bit, but no other permissions.
	}
	if before.digest != "" && before.digest != "missing" && after.digest != "missing" &&
		before.mode.Type() == after.mode.Type() && before.mode.Perm()&permissionMask != after.mode.Perm()&permissionMask {
		return false, fmt.Errorf("no-change completion changed uncommitted permissions at %q", name)
	}
	return false, nil
}

// changedSnapshotPaths lists, sorted, every path whose recorded state differs between two snapshots
// of the same HEAD, a path only one of them has included.
func changedSnapshotPaths(before, after map[string]checkoutSnapshotPath) []string {
	var changed []string
	for name, entry := range before {
		if other, ok := after[name]; !ok || other != entry {
			changed = append(changed, name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	return changed
}

// quotedPaths names the first three paths and counts the rest, so a refusal stays one line.
func quotedPaths(names []string) string {
	const shown = 3
	quoted := make([]string, 0, shown)
	for _, name := range names[:min(shown, len(names))] {
		quoted = append(quoted, strconv.Quote(name))
	}
	list := strings.Join(quoted, ", ")
	if rest := len(names) - shown; rest > 0 {
		list += fmt.Sprintf(" and %d more", rest)
	}
	return list
}

func (p checkoutSnapshotPath) hiddenFlags() byte {
	var flags byte
	for _, record := range strings.Split(p.index, "\x00") {
		if record == "" {
			continue
		}
		if record[0] >= 'a' && record[0] <= 'z' {
			flags |= 1 // assume-unchanged
		}
		if record[0] == 'S' || record[0] == 's' {
			flags |= 2 // skip-worktree
		}
	}
	return flags
}

func (p checkoutSnapshotPath) cleanAt(name string, tree checkoutTreeEntry, batch *auditCommitBatch) bool {
	if tree.object == "" {
		return p.index == "" && p.status == "" && p.digest == "missing"
	}
	if p.status != "" || p.index != "H "+tree.mode+" "+tree.object+" 0\t"+name+"\x00" {
		return false
	}
	switch tree.mode {
	case "100644", "100755":
		if !p.mode.IsRegular() || (p.mode&0o100 != 0) != (tree.mode == "100755") {
			return false
		}
	case "120000":
		if p.mode.Type() != os.ModeSymlink {
			return false
		}
	default:
		return false
	}
	body, err := batch.object(tree.object, "", "blob", auditReachableByteLimit)
	if err != nil {
		return false
	}
	sum := sha256.New()
	fingerprintFields(sum, fmt.Sprint(p.mode))
	if tree.mode == "120000" {
		fingerprintFields(sum, string(body))
	} else {
		sum.Write(body)
	}
	want := fmt.Sprintf("entry:%d:%s", strings.Count(name, "/"), hex.EncodeToString(sum.Sum(nil)))
	return p.digest == want
}

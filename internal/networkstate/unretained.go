package networkstate

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// UnretainedKind is one kind of file in the network store that no retention rule removes: Kind
// names its files' pattern, and Files and Bytes are how many there are and their sizes.
type UnretainedKind struct {
	Kind  string
	Files int
	Bytes int64
}

// retainedName matches the files a rule removes or that stay on purpose: run records and their
// artifact folders (run retention, the session service), marked snapshots and their marks, setup
// records and their use marks, the memos of an image's files, a project's approval, withdrawal and anchors (`coop net forget`),
// build locks (RemoveGoneProjectBuilds), refused builds (RemoveOldBuildRefusals), the run index (rewritten from the run records), the fixed lock files and the owner key.
var retainedName = regexp.MustCompile(`^(execution-[0-9a-f]{32}\.json|artifacts-[0-9a-f]{32}|admitted-[0-9a-f]{64}\.json|` +
	`(qualification-(held-)?|imagefiles-|imagetree-)[0-9a-f]{64}\.json|(approval|withdrawn)-[0-9a-f]{64}\.json|project-[0-9a-f]{64}-[0-9a-f]{32}\.anchor|` +
	`projectbuild-lock-[0-9a-f]{32}|projectrefusal-[0-9a-f]{64}\.json|(execution|approval)-lock-[0-9a-f]{2}|(snapshot|setup|qualification|approval-generation|run-index)-lock|approval-generation\.json|run-index\.json|owner\.key)$`)

var (
	snapshotName = regexp.MustCompile(`^snapshot-([0-9a-f]{64})\.json$`)
	// hexRun is the id in a file name, so files that differ only by id count as one kind.
	hexRun = regexp.MustCompile(`[0-9a-f]{16,}`)
)

// UnretainedFiles counts, by kind, the files in the store that no retention rule removes. It only
// looks: it reads the run records and the other files' names and sizes, and removes nothing. A
// snapshot without an admitted mark is counted unless a worker session's run names it, since that
// session's service removes it with the session's runs; the snapshot of a worker session that has
// started no box is counted too, though its service removes it. So is a build record that names no
// project and matches none a person approved a build for. imageOf is what
// RemoveGoneProjectBuilds takes. It needs every run record read,
// and reports an error when one cannot be.
func (e *Evidence) UnretainedFiles(imageOf func(project string) string) ([]UnretainedKind, error) {
	page, err := e.ExecutionInventory()
	if err != nil {
		return nil, err
	}
	if page.Incomplete {
		return nil, fmt.Errorf("%d network run records could not be read", page.Unreadable)
	}
	sessions := map[string]bool{}
	for _, run := range page.Executions {
		if run.SessionID != "" && !editorSession(run.SessionID) {
			sessions[run.PolicyFingerprint] = true
		}
	}
	names, err := e.files.recordNames()
	if err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(names))
	for _, name := range names {
		present[name] = true
	}
	builds := map[string]bool{}
	for _, files := range e.files.projectBuildFiles(names, imageOf) {
		for _, name := range files {
			builds[name] = true
		}
	}
	byKind := map[string]*UnretainedKind{}
	for _, name := range names {
		if retainedName.MatchString(name) || builds[name] {
			continue
		}
		if _, ok := e.files.appleRecordBase(name); ok {
			continue // RemoveOldAppleRecords
		}
		kind := hexRun.ReplaceAllString(name, "*")
		if match := snapshotName.FindStringSubmatch(name); match != nil {
			if present[admittedRecord(match[1])] || sessions[match[1]] {
				continue
			}
			kind = "snapshot-*.json with no admitted mark"
		}
		info, err := e.files.root.Lstat(name)
		if err != nil {
			continue // gone since the listing
		}
		if byKind[kind] == nil {
			byKind[kind] = &UnretainedKind{Kind: kind}
		}
		byKind[kind].Files++
		byKind[kind].Bytes += info.Size()
	}
	kinds := make([]UnretainedKind, 0, len(byKind))
	for _, kind := range byKind {
		kinds = append(kinds, *kind)
	}
	slices.SortFunc(kinds, func(a, b UnretainedKind) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), strings.Compare(a.Kind, b.Kind)) // largest first
	})
	return kinds, nil
}

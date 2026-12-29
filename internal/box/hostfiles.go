package box

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A box cannot write the files Claude Code on the host runs (hostfiles_policy.go). It proposes a
// change instead: each box gets a folder of its own at HostFilesPath, seeded with a copy of every
// protected file at its project-relative path. The agent edits, adds or removes files there, and a
// person applies the difference with coop approve.
//
// Everything is under co:op's state, per project, outside the checkout:
//
//	lock                    held for every read-and-write below, never while a person is asked
//	dismissed.json          the changes a person said no to, or was shown and cannot apply
//	boxes/<id>/files/       the folder mounted in the box
//	boxes/<id>/manifest.json  the version of each file the box started from; no box reaches it
//	boxes/<id>/live         locked while the box runs
//	review-*/manifest.json  host-only map of saved files for interrupted publications
//	kept/<id>-<time>/       a box that ended with a proposal nobody applied; removed after 30 days

// HostFilesPath is where a box finds its proposal folder.
const HostFilesPath = "/coop/host-files"

const (
	maxHostFileCount     = 512  // entries read in one box's folder
	maxHostFileDepth     = 16   // folders deep
	maxHostFileDiffLines = 1000 // lines a side; a change with more is not shown, so not applied
	maxHostFileLineBytes = 4096
	maxDismissedChanges  = 512
	hostFilesVersion     = 2 // v1 recorded the destination and role but not the Git store using it
	hostFilesKeptFor     = 30 * 24 * time.Hour
	hostFileDiffContext  = 3
)

// hostFilesProject is repo as proposals are filed under it: its real path, so a launch and a
// review that spell the project differently meet in one folder.
func hostFilesProject(repo string) string {
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		return real
	}
	return filepath.Clean(repo)
}

// hostFilesRoot is the folder that holds every project's proposals, or "" when co:op has no state
// folder, in which case no box has one either.
func hostFilesRoot() string {
	state, err := config.StateHome()
	if err != nil {
		return ""
	}
	return filepath.Join(state, "coop", "host-files")
}

// hostFilesHome is the folder that holds every box's proposals for repo.
func hostFilesHome(repo string) (string, error) {
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(repo))
	return filepath.Join(state, "coop", "host-files", hex.EncodeToString(sum[:])), nil
}

// hostFileBase records the starting version. Only the status scan may use
// the seeded copy's metadata to avoid reading unchanged files.
type hostFileBase struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Mode       uint32 `json:"mode"`
	Size       int64  `json:"size"`
	ModTime    int64  `json:"mod_time"`
	ChangeTime int64  `json:"change_time,omitempty"`
	Inode      uint64 `json:"inode,omitempty"`
}

// hostFilesManifest is what the host recorded when it seeded a box's folder. A candidate is judged
// against it, never against what the box says.
type hostFilesManifest struct {
	Version int    `json:"version"`
	Project string `json:"project"`
	// RootIno is the project folder itself. Another checkout made later at the same path is
	// another project, and a proposal made for the earlier one is not shown for it. The device
	// is left out: a reboot renumbers it.
	RootIno uint64    `json:"root_ino"`
	Box     string    `json:"box"`
	Agent   string    `json:"agent,omitempty"`
	Task    string    `json:"task,omitempty"`
	Started time.Time `json:"started"`
	// Files are the seeded copies. Protected adds the paths outside .claude that were protected at
	// the launch, such as a script a hook names. Hidden are the protected paths the box may not
	// read: it gets no copy, and a change it proposes for one is refused.
	Files     []hostFileBase   `json:"files"`
	Profile   fsfilter.Profile `json:"profile"`
	Guarded   []string         `json:"guarded,omitempty"`
	Protected []string         `json:"protected,omitempty"`
	Hidden    []string         `json:"hidden,omitempty"`
	// Git are the paths Git's settings on the host led to at the launch: a settings file an include
	// names, an attributes file, the folder a linked .git/hooks leads to, for which the box may
	// also propose a new file.
	// Which paths those are is the project's own choice, so a review asks the host's settings
	// again before it shows or applies a change to one.
	Git []hostGitPath `json:"git,omitempty"`
}

func (m hostFilesManifest) base(rel string) (hostFileBase, bool) {
	for _, file := range m.Files {
		if file.Path == rel {
			return file, true
		}
	}
	return hostFileBase{}, false
}

func (m *hostFilesManifest) setBase(base hostFileBase) {
	m.dropBase(base.Path)
	m.Files = append(m.Files, base)
	slices.SortFunc(m.Files, func(a, b hostFileBase) int { return strings.Compare(a.Path, b.Path) })
}

func (m *hostFilesManifest) dropBase(rel string) {
	m.Files = slices.DeleteFunc(m.Files, func(file hostFileBase) bool { return file.Path == rel })
}

func projectIdentity(repo string) (ino uint64, err error) {
	var stat unix.Stat_t
	if err := unix.Lstat(repo, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Ino), nil
}

// hostFilesBox is one running box's proposal folder.
type hostFilesBox struct {
	repo, home, id string
	live           *os.File
}

// Source is the host folder mounted at HostFilesPath.
func (b *hostFilesBox) Source() string { return filepath.Join(b.home, "boxes", b.id, "files") }

// prepareHostFiles seeds a new proposal folder for a box of repo from the files a launch protected.
// It returns nil when the launch protected none, as in a fork.
func prepareHostFiles(ctx context.Context, repo string, snapshot *filesystemSnapshot, agent, task string) (*hostFilesBox, error) {
	if snapshot == nil || !snapshot.claude {
		return nil, nil
	}
	repo = hostFilesProject(repo)
	home, err := hostFilesHome(repo)
	if err != nil {
		return nil, err
	}
	box := &hostFilesBox{repo: repo, home: home, id: randid.Hex(8)}
	err = withHostFilesLock(ctx, home, func() error {
		sweepHostFiles(repo, home)
		dir := filepath.Join(home, "boxes", box.id)
		files := filepath.Join(dir, "files")
		if err := os.MkdirAll(files, 0700); err != nil {
			return err
		}
		// Held before anything else is written, so a launch killed from here on leaves a folder
		// the next sweep can tell from a running box's.
		if box.live, err = os.OpenFile(filepath.Join(dir, "live"), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0600); err != nil {
			return err
		}
		if err := unix.Flock(int(box.live.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return err
		}
		root, err := safefile.OpenRoot(repo)
		if err != nil {
			return err
		}
		defer root.Close()
		manifest := hostFilesManifest{Profile: snapshot.policy.Profile, Version: hostFilesVersion, Project: repo, Box: box.id, Agent: agent, Task: task, Started: time.Now().UTC().Truncate(time.Second), Files: []hostFileBase{}, Git: snapshot.gitPaths}
		if manifest.RootIno, err = projectIdentity(repo); err != nil {
			return err
		}
		secret := map[string]bool{}
		for _, entry := range snapshot.policy.Entries {
			secret[entry.Path] = entry.Flags&fsfilter.Secret != 0
		}
		filesRoot, err := safefile.OpenRoot(files)
		if err != nil {
			return err
		}
		defer filesRoot.Close()
		for _, entry := range snapshot.policy.Reserved {
			if entry.Flags&fsfilter.ReadOnly != 0 {
				manifest.Guarded = append(manifest.Guarded, entry.Path)
			}
		}
		for _, rel := range snapshot.claudePaths {
			if snapshot.objects[rel].mode&os.ModeSymlink != 0 {
				manifest.Guarded = append(manifest.Guarded, rel)
			}
			if !snapshot.objects[rel].mode.IsRegular() {
				continue
			}
			// A file the box may not read is not copied into a folder it can read.
			if secret[rel] {
				manifest.Hidden = append(manifest.Hidden, rel)
				continue
			}
			if _, fixed := hostsurface.HostFile(rel); !fixed {
				manifest.Protected = append(manifest.Protected, rel)
			}
			state := readHostFile(root, rel)
			if !state.exists || state.problem != "" || len(manifest.Files) >= maxHostFileCount {
				continue // protected all the same; a proposal for it is judged against the host's file
			}
			base, err := seedHostFile(filesRoot, rel, state)
			if err != nil {
				return err
			}
			manifest.Files = append(manifest.Files, base)
		}
		// A proposal can be accepted between the launch census and
		// registration. Never admit a writer with stale helper rules.
		profile := snapshot.policy.Profile
		if !maps.Equal(gitUses(snapshot.gitPaths, profile, ""), gitUses(currentGitPaths(repo), profile, "")) {
			return errors.New("project Git settings changed during admission, retry the launch")
		}
		protected := protectedHelpers(snapshot.policy)
		tree := hostFileTree{root: repo}
		for _, target := range currentHookTargets(repo, root) {
			at := tree.resolve(target)
			if !at.ok || len(at.missing) == 0 && tree.mode(at.final).IsDir() {
				continue
			}
			name := path.Join(append([]string{at.final}, at.missing...)...)
			if !protected.coversName(name) || slices.ContainsFunc(at.links, func(link string) bool { return !protected.coversName(link) }) {
				return errors.New("project startup files changed during admission, retry the launch")
			}
		}
		return writeHostFilesManifest(dir, manifest)
	})
	if err != nil {
		box.close()
		return nil, fmt.Errorf("prepare the box's folder for host file proposals: %w", err)
	}
	return box, nil
}

// seedHostFile writes the host's version of rel into a box's folder and returns its record.
func seedHostFile(files *os.File, rel string, state hostFileState) (hostFileBase, error) {
	// A whole second, so the time reads back the same from every filesystem.
	stamp := time.Now().Truncate(time.Second)
	if err := replaceFileAt(files, files, nil, rel, state.data, state.mode, hostFileInstall{modTime: &stamp}); err != nil {
		return hostFileBase{}, err
	}
	base := hostFileBase{Path: rel, SHA256: state.sha256, Mode: uint32(state.mode), Size: int64(len(state.data)), ModTime: stamp.UnixNano()}
	if stat, ok := base.copyStat(files); ok {
		base.ChangeTime, base.Inode = stat.Ctim.Nano(), stat.Ino
	}
	return base, nil
}

// close ends the box's hold on its folder and removes the folder when it proposes nothing. A folder
// with a proposal stays for coop approve.
func (b *hostFilesBox) close() {
	if b == nil {
		return
	}
	_ = withHostFilesLock(context.Background(), b.home, func() error {
		if b.live != nil {
			_ = b.live.Close()
			b.live = nil
		}
		removeIdleHostFileBox(b.repo, b.home, b.id)
		return nil
	})
}

func removeIdleHostFileBox(repo, home, id string) {
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return
	}
	defer root.Close()
	if scan, err := scanHostFileBox(root, home, id, hostFilesJudged); err == nil && len(scan.changes) == 0 {
		_ = os.RemoveAll(filepath.Join(home, "boxes", id))
	}
}

// hostFileBoxRunning reports whether the box that owns a folder still holds it.
func hostFileBoxRunning(home, id string) bool {
	live, err := os.OpenFile(filepath.Join(home, "boxes", id, "live"), os.O_RDWR|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer live.Close()
	if unix.Flock(int(live.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return true
	}
	_ = unix.Flock(int(live.Fd()), unix.LOCK_UN)
	return false
}

// sweepHostFiles removes, at a launch, what nobody will ask about: the folder of a box that is
// gone and proposed nothing, one whose launch was killed before its record was written, and a kept
// proposal older than hostFilesKeptFor. The caller holds the project's lock.
func sweepHostFiles(repo, home string) {
	for _, id := range hostFileBoxIDs(home) {
		if hostFileBoxRunning(home, id) {
			continue
		}
		dir := filepath.Join(home, "boxes", id)
		body, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if errors.Is(err, os.ErrNotExist) {
			_ = os.RemoveAll(dir) // a launch killed before it wrote its record
			continue
		}
		var written struct {
			Version int `json:"version"`
		}
		if json.Unmarshal(body, &written) == nil && written.Version > hostFilesVersion {
			continue // a newer co:op's folder, for that co:op to read
		}
		if _, err := readHostFilesManifest(repo, home, id); err != nil {
			// Made for another checkout that was at this path, or damaged: never shown for this
			// project, and kept for a while in case the person looks for it.
			if os.MkdirAll(filepath.Join(home, "kept"), 0700) == nil {
				_ = os.Rename(dir, filepath.Join(home, "kept", id+"-"+time.Now().UTC().Format("20060102T150405")))
			}
			continue
		}
		removeIdleHostFileBox(repo, home, id)
	}
	kept, _ := os.ReadDir(filepath.Join(home, "kept"))
	for _, entry := range kept {
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > hostFilesKeptFor {
			_ = os.RemoveAll(filepath.Join(home, "kept", entry.Name()))
		}
	}
}

func hostFileBoxIDs(home string) []string {
	entries, err := os.ReadDir(filepath.Join(home, "boxes"))
	if err != nil {
		return nil
	}
	var ids []string
	for _, entry := range entries {
		if entry.IsDir() {
			ids = append(ids, entry.Name())
		}
	}
	return ids // ReadDir sorts
}

func writeHostFilesManifest(dir string, manifest hostFilesManifest) error {
	body, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(filepath.Join(dir, "manifest.json"), append(body, '\n'), 0600)
}

// errHostFilesNotThisProject is a box folder to pass over: its record is missing, damaged, written
// by a newer co:op, or made for another checkout that was at this path.
var errHostFilesNotThisProject = errors.New("no record of this project's proposals")

func readHostFilesManifest(repo, home, id string) (hostFilesManifest, error) {
	var manifest hostFilesManifest
	body, err := os.ReadFile(filepath.Join(home, "boxes", id, "manifest.json"))
	if err != nil {
		return manifest, errHostFilesNotThisProject
	}
	ino, err := projectIdentity(repo)
	if err != nil || json.Unmarshal(body, &manifest) != nil || (manifest.Version != 1 && manifest.Version != hostFilesVersion) || manifest.Project != repo ||
		manifest.Box != id || manifest.RootIno != ino {
		return manifest, errHostFilesNotThisProject
	}
	return manifest, nil
}

// withHostFilesLock runs apply while holding the project's proposal lock. Nothing that waits on a
// person runs under it.
func withHostFilesLock(ctx context.Context, home string, apply func() error) error {
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(home, "lock"), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := flockWait(ctx, lock, unix.LOCK_EX); err != nil {
		return fmt.Errorf("another co:op holds this project's host file proposals: %w", err)
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	return apply()
}

// hostFileState is one file as it is on disk now, read without following a link.
type hostFileState struct {
	stamp   sourceStamp // only for scheduling a live save after a verified source read
	exists  bool
	data    []byte
	sha256  string
	mode    fs.FileMode
	filled  string // the hash of the file itself, where data and sha256 are its pointer (sharedView)
	problem string // why it cannot be read as a small regular file
	link    string // the first part of its path that is a link, when that is the problem
}

func (host hostFileState) matches(sum string, mode fs.FileMode) bool {
	if sum == "" {
		return !host.exists
	}
	return host.exists && host.problem == "" && host.sha256 == sum && host.mode == mode
}

// onDisk is the hash of the file's own bytes.
func (host hostFileState) onDisk() string { return cmp.Or(host.filled, host.sha256) }

// hostLinkConflict says why a change below a link is not applied: a link can lead out of the
// project, so co:op writes a file only where none is in the way.
func hostLinkConflict(link string) string {
	return link + " is a link on this computer and co:op does not write through a link, so copy this change from the proposal by hand"
}

// linkInPath is the first part of rel below root that is a link, or "".
func linkInPath(root *os.File, rel string) string {
	parts := strings.Split(path.Clean(rel), "/")
	for i := range parts {
		var stat unix.Stat_t
		at := path.Join(parts[:i+1]...)
		if unix.Fstatat(int(root.Fd()), at, &stat, unix.AT_SYMLINK_NOFOLLOW) != nil {
			return ""
		}
		if stat.Mode&unix.S_IFMT == unix.S_IFLNK {
			return at
		}
	}
	return ""
}

func readHostFile(root *os.File, rel string) hostFileState {
	file, err := safefile.OpenRegular(root, filepath.FromSlash(rel))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return hostFileState{}
	case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EMLINK):
		return hostFileState{exists: true, problem: "is a link or has a link in its path", link: linkInPath(root, rel)}
	case err != nil:
		return hostFileState{exists: true, problem: "is not a regular file"}
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return hostFileState{exists: true, problem: "is not a regular file"}
	}
	if info.Size() > maxHostFileBytes {
		return hostFileState{exists: true, problem: fmt.Sprintf("is larger than %d bytes", maxHostFileBytes)}
	}
	data, err := io.ReadAll(io.LimitReader(file, maxHostFileBytes+1))
	if err != nil || len(data) > maxHostFileBytes {
		return hostFileState{exists: true, problem: "could not be read"}
	}
	sum := sha256.Sum256(data)
	return hostFileState{exists: true, data: data, sha256: hex.EncodeToString(sum[:]), mode: info.Mode().Perm()}
}

// HostFileDiffRow is one row of a change as a person reads it.
type HostFileDiffRow struct {
	// Kind is context (a line both versions hold), remove, add, gap (lines both hold, left out) or
	// note (a fact about the change that is no line of the file).
	Kind string `json:"kind"`
	// Text is the line without its line break, exactly as in the file.
	Text string `json:"text,omitempty"`
}

// HostFileChange is one file a box proposes to change on the host.
type HostFileChange struct {
	gitUses    map[hostGitPath]struct{}
	gitProfile fsfilter.Profile
	helpers    []hostHelper
	heldReason bool
	held       bool
	Path       string
	// Operation is create, modify, delete or mode (the bytes are the same and the permissions differ).
	Operation string
	// Trigger says what runs the file on the host, and when.
	Trigger string
	// Box is the proposing box's id, Origin that box as a person reads it, and Running whether it
	// is still there to change the proposal.
	Box, Origin string
	Running     bool
	// The host's version the box started from and the proposed one. An absent side has no hash.
	BaseSHA256, CandidateSHA256 string
	BaseMode, Mode              fs.FileMode
	// Diff is the whole change. A change that cannot be shown whole is Refused.
	Diff []HostFileDiffRow
	// Location is where a person can read a personal settings file or plugin folder, whose values
	// the review itself never shows.
	Location string
	// Names are the project files the proposed settings run that this box's launch did not
	// protect, and Unread the commands in them that co:op could not read to the end.
	Names, Unread []string
	// Refused is why co:op will not apply the candidate, and Conflict why it cannot apply it to
	// the file as it is now. Either leaves the other changes of the review as they are.
	Refused, Conflict string
	// Applied is set when the host's file already equals the candidate, as after an interrupted
	// approval; approving again only records it.
	Applied bool
}

// Applicable reports whether a yes applies the change.
func (c HostFileChange) Applicable() bool { return c.Refused == "" && c.Conflict == "" }

// key names exactly this change in this state. A person's no to it, or having been shown that it
// cannot be applied, is remembered by it; anything that differs is a new change to show. Whether
// co:op refuses a change follows from the two versions, which the key holds, so the reason is left
// out and the list of waiting paths needs no diff to know an answered change.
func (c HostFileChange) key() string {
	conflict := c.Conflict
	if c.held && c.heldReason {
		conflict = ""
	}
	body, _ := json.Marshal([]any{c.Box, c.Path, c.Operation, c.BaseSHA256, c.CandidateSHA256, uint32(c.BaseMode), uint32(c.Mode), conflict})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// hostFilesDetail is how much of each change a reader of the proposals needs.
type hostFilesDetail int

const (
	// hostFilesNamed is the paths that wait: no change is compared line by line.
	hostFilesNamed hostFilesDetail = iota
	// hostFilesJudged also knows which changes can be shown whole, and so applied.
	hostFilesJudged
	// hostFilesShown also holds the rows a person reads.
	hostFilesShown
)

// HostFilesReview is the host file changes the boxes of a project propose and a person has not
// answered.
type HostFilesReview struct {
	parents  hostFileParents
	checkout string
	personal *personalReview
	rebase   *rebaseReview
	setup    *setupReview
	session  *sessionReview
	Repo     string
	Changes  []HostFileChange
}

// ReviewHostFiles reads the pending host file changes for repo. Before it does, a copy a box has
// not touched is brought up to the host's version of the file, so that a box started long ago does
// not propose from a version the person has since changed.
func ReviewHostFiles(repo string) (HostFilesReview, error) {
	repo = hostFilesProject(repo)
	home, err := hostFilesHome(repo)
	if err != nil {
		return HostFilesReview{Repo: repo}, err
	}
	if len(hostFileBoxIDs(home)) == 0 {
		return HostFilesReview{Repo: repo}, nil
	}
	var review HostFilesReview
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = withHostFilesLock(ctx, home, func() error {
		if err := refreshHostFileCopies(repo, home); err != nil {
			return err
		}
		var err error
		review, err = reviewHostFiles(repo, home, hostFilesShown)
		return err
	})
	return review, err
}

// PendingHostFilePaths lists the files with a change waiting for an answer. It reads only the
// copies without a matching seed stamp, builds no diff and writes nothing.
func PendingHostFilePaths(repo string) ([]string, error) {
	repo = hostFilesProject(repo)
	home, err := hostFilesHome(repo)
	if err != nil || len(hostFileBoxIDs(home)) == 0 {
		return nil, err
	}
	review, err := reviewHostFiles(repo, home, hostFilesNamed)
	var paths []string
	for _, change := range review.Changes {
		if !slices.Contains(paths, change.Path) {
			paths = append(paths, change.Path)
		}
	}
	return paths, err
}

// reviewHostFiles gathers every box's changes, drops the answered ones and marks the paths two
// boxes disagree on.
func reviewHostFiles(repo, home string, detail hostFilesDetail) (HostFilesReview, error) {
	review := HostFilesReview{Repo: repo}
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return review, err
	}
	defer root.Close()
	dismissed := readDismissedHostFiles(home)
	var active []hostFilesManifest
	for _, id := range hostFileBoxIDs(home) {
		scan, err := scanHostFileBox(root, home, id, detail)
		if errors.Is(err, errHostFilesNotThisProject) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return review, err
		}
		if scan.running {
			active = append(active, scan.manifest)
		}
		for _, change := range scan.changes {
			if !slices.Contains(dismissed, change.key()) {
				review.Changes = append(review.Changes, change)
			}
		}
	}
	// Every write, including rollback of a deletion, needs a safe staging directory.
	if link := linkInPath(root, publishDir); link != "" {
		for i, change := range review.Changes {
			if change.Applicable() {
				review.Changes[i].Conflict, review.Changes[i].Diff = hostLinkConflict(link), nil
			}
		}
	}
	markCompetingHostFiles(review.Changes)
	holdWritableHelpers(repo, home, review.Changes, active)
	orderHostHelpers(review.Changes)
	review.Changes = slices.DeleteFunc(review.Changes, func(change HostFileChange) bool { return slices.Contains(dismissed, change.key()) })
	slices.SortStableFunc(review.Changes, func(a, b HostFileChange) int {
		return strings.Compare(a.Path, b.Path)
	})
	if detail >= hostFilesJudged {
		if err := review.reviewParents(root); err != nil {
			return review, err
		}
		checkout, err := review.checkoutBase()
		if err != nil {
			for i, c := range review.Changes {
				if c.Applicable() {
					review.Changes[i].hold("could not verify the current Git checkout. Check the repository and review again")
				}
			}
		} else {
			review.checkout = checkout
		}
	}
	return review, nil
}

// sameHostFile reports whether two project paths are one file on a disk that ignores case:
// .Claude/hooks/x.sh and .claude/hooks/x.sh are one file on a Mac.
func sameHostFile(a, b string) bool { return hostsurface.Key(a) == hostsurface.Key(b) }

// markCompetingHostFiles marks the proposals of different versions of one file, which cannot both
// be applied, whether two boxes spell the file or one box holds it under two spellings.
func markCompetingHostFiles(changes []HostFileChange) {
	proposed := slices.Clone(changes)
	for i, change := range proposed {
		if !change.Applicable() {
			continue
		}
		for k, other := range proposed {
			if k == i || !other.Applicable() || !sameHostFile(other.Path, change.Path) ||
				other.Operation == change.Operation && other.CandidateSHA256 == change.CandidateSHA256 && other.Mode == change.Mode {
				continue
			}
			changes[i].Diff = nil
			if other.Box != change.Box {
				changes[i].Conflict = "another box proposes a different change to it"
			} else {
				changes[i].Conflict = "the box proposes another version of it as " + other.Path + ", a name that differs only in how it is spelled"
			}
			break
		}
	}
}

// refreshHostFileCopies brings each copy a box has not touched up to the host's version: the file
// changed on the host after the box started, and the box's next edit should start from it. A file
// the host no longer has is taken from the folder. The caller holds the project's lock.
func refreshHostFileCopies(repo, home string) error {
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return nil
	}
	var recovery error
	defer root.Close()
	for _, id := range hostFileBoxIDs(home) {
		manifest, err := readHostFilesManifest(repo, home, id)
		if err != nil {
			continue
		}
		dir := filepath.Join(home, "boxes", id)
		files, err := safefile.OpenRoot(filepath.Join(dir, "files"))
		if err != nil {
			continue
		}
		changed := false
		for _, base := range slices.Clone(manifest.Files) {
			host := readHostFile(root, base.Path)
			if host.problem != "" || host.matches(base.SHA256, fs.FileMode(base.Mode)) {
				continue
			}
			updated, err := refreshHostFile(home, id, files, base, host)
			if !updated {
				recovery = errors.Join(recovery, err)
				continue
			}
			if host.exists {
				manifest.setBase(hostFileBase{Path: base.Path, SHA256: host.sha256, Mode: uint32(host.mode)})
			} else {
				manifest.dropBase(base.Path)
			}
			changed = true
		}
		_ = files.Close()
		if changed {
			_ = writeHostFilesManifest(dir, manifest)
		}
	}
	return recovery
}

// Refresh through the pinned parent. A copy may change while the host
// stages a replacement, including a save that preserves its timestamp.
func refreshHostFile(home, id string, files *os.File, base hostFileBase, host hostFileState) (updated bool, recovery error) {
	parent, name, err := openParentAt(files, base.Path, false)
	if err != nil {
		return false, nil
	}
	defer parent.Close()
	matches := func() bool {
		return readHostFile(parent, name).matches(base.SHA256, fs.FileMode(base.Mode))
	}
	if !matches() {
		return false, nil
	}
	// Only files/ is mounted into the box. Keep displaced versions
	// outside that directory and outside disposable per-box state.
	tmp, err := os.MkdirTemp(home, "refresh-")
	if err != nil {
		return false, nil
	}
	defer os.Remove(tmp) // only an empty directory
	held := filepath.Join(tmp, "files")
	if os.Mkdir(held, 0700) != nil {
		return false, nil
	}
	manifest := filepath.Join(tmp, "manifest.json")
	defer func() {
		if os.Remove(held) == nil {
			_ = os.Remove(manifest)
			return
		}
		updated = false
		recovery = fmt.Errorf("another edit arrived while refreshing %s for box %s. Check the saved files in %s before retrying", ui.SafeInline(base.Path), id, tmp)
	}()
	record, err := json.Marshal(hostFileBackup{Box: id, Path: base.Path, Operation: "refresh", HeldPrefix: filepath.Join("files", hostFileSlotPrefix(name))})
	if err != nil || os.WriteFile(manifest, record, 0600) != nil {
		return false, nil
	}
	stage, err := safefile.OpenRoot(held)
	if err != nil {
		return false, nil
	}
	defer stage.Close()
	if !host.exists {
		return removeReviewed(stage, parent, name, base.SHA256, fs.FileMode(base.Mode)) == nil, nil
	}
	verify := func(step string, _ *os.File, _ string) error {
		if step != "staged" {
			return nil
		}
		if err := publishStep("refresh", parent, name); err != nil {
			return err
		}
		current, _, err := openParentAt(files, base.Path, false)
		if err != nil {
			return err
		}
		defer current.Close()
		if !sameOpenDir(parent, current) || !matches() {
			return ErrHostFilesChanged
		}
		return nil
	}
	return replaceFileAt(parent, stage, nil, name, host.data, host.mode, hostFileInstall{create: base.SHA256 == "", expected: base.SHA256, expectedMode: fs.FileMode(base.Mode), step: verify}) == nil, nil
}

func (base hostFileBase) copyStat(files *os.File) (unix.Stat_t, bool) {
	var st unix.Stat_t
	parent, name, err := openParentAt(files, base.Path, false)
	if err != nil {
		return st, false
	}
	defer parent.Close()
	err = unix.Fstatat(int(parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	return st, err == nil && st.Mode&unix.S_IFMT == unix.S_IFREG
}

func (base hostFileBase) looksUnchanged(files *os.File) bool {
	if base.ChangeTime == 0 || base.Inode == 0 {
		return false
	}
	st, ok := base.copyStat(files)
	return ok && st.Ino == base.Inode && st.Size == base.Size && uint32(st.Mode&0777) == base.Mode &&
		st.Mtim.Nano() == base.ModTime && st.Ctim.Nano() == base.ChangeTime
}

type hostFileScan struct {
	manifest hostFilesManifest
	running  bool
	changes  []HostFileChange
}

// scanHostFileBox compares one box's folder with its manifest. Only paths co:op protects count;
// anything else the box keeps there is ignored. With full it also reads what a person is shown:
// the changed lines and what proposed settings run.
func scanHostFileBox(root *os.File, home, id string, detail hostFilesDetail) (hostFileScan, error) {
	repo := root.Name()
	scan := hostFileScan{running: hostFileBoxRunning(home, id)}
	manifest, err := readHostFilesManifest(repo, home, id)
	if err != nil {
		return scan, err
	}
	scan.manifest = manifest
	origin := "box " + id
	if manifest.Agent != "" {
		origin = manifest.Agent + " " + origin
	}
	if manifest.Task != "" {
		origin += ", task " + manifest.Task
	}
	origin += ", started " + manifest.Started.Local().Format("2006-01-02 15:04")
	targets := currentHookTargets(repo, root)
	trigger := func(rel string) (string, bool) {
		if text, ok := hostsurface.HostFile(rel); ok {
			return text, true
		}
		if kind, ok := gitPathKind(manifest.Git, rel); ok {
			return hostsurface.GitTrigger(kind), true
		}
		if _, seeded := manifest.base(rel); seeded || slices.Contains(manifest.Protected, rel) || slices.Contains(manifest.Hidden, rel) || slices.Contains(targets, rel) {
			return hostsurface.HookTargetTrigger, true
		}
		return "", false
	}
	files, err := safefile.OpenRoot(filepath.Join(home, "boxes", id, "files"))
	if err != nil {
		return scan, err
	}
	defer files.Close()
	change := func(rel string) HostFileChange {
		text, _ := trigger(rel)
		c := HostFileChange{Path: rel, Trigger: text, Box: id, Origin: origin, Running: scan.running}
		if base, seeded := manifest.base(rel); seeded {
			c.BaseSHA256, c.BaseMode = base.SHA256, fs.FileMode(base.Mode)
		}
		return c
	}
	// Check every use, even for a file that only the agent's settings
	// named at launch. A Git include could have been added since then.
	// Judge first so the conflict key stays the same in the status scan.
	var gitNow []hostGitPath
	gitRead := false
	checkGit := func(c *HostFileChange) {
		if detail == hostFilesNamed || c.Refused != "" {
			return
		}
		if named, ok := gitPathNamed(manifest.Git, c.Path); ok && !gitPathSpelledAsHost(root, named, c.Path) {
			c.Refused, c.Applied, c.Diff = "the project spells it "+named.Path+", and under another spelling it would be an ordinary new file: propose it under that name", false, nil
			return
		}
		if !gitRead {
			gitNow, gitRead = currentGitPaths(repo), true
		}
		c.gitProfile = manifest.Profile
		c.gitUses = gitUses(manifest.Git, manifest.Profile, c.Path)
		// An old proposal for a module and a new request from the main
		// checkout can otherwise have exactly the same destination and role.
		if manifest.Version == 1 && len(c.gitUses) != 0 {
			c.Refused, c.Applied, c.Diff = "This draft predates Git worktree checks. The draft is saved. Propose the change from a new box.", false, nil
			return
		}
		now := gitUses(gitNow, manifest.Profile, c.Path)
		if !maps.Equal(c.gitUses, now) {
			c.Refused, c.Applied, c.Diff = "The Git checkout, path or purpose of this file changed. Propose the change from a new box.", false, nil
			if len(now) == 0 {
				c.Refused = hostFileUnnamed
			}
		}
	}
	seen := map[string]bool{}
	budget := maxHostFileCount
	over := false
	var walk func(dir *os.File, rel string, depth int)
	walk = func(dir *os.File, rel string, depth int) {
		// One more than is left to read, so a folder with too many entries is known without
		// reading all of them.
		entries, _ := dir.ReadDir(budget + 1)
		if len(entries) > budget {
			over = true
			return
		}
		budget -= len(entries)
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, entry := range entries {
			name := path.Join(rel, entry.Name())
			if entry.IsDir() {
				if depth >= maxHostFileDepth {
					continue
				}
				child, err := safefile.OpenDir(dir, entry.Name())
				if err != nil {
					continue // replaced while it was read; a link is never entered
				}
				walk(child, name, depth+1)
				_ = child.Close()
				if over {
					return
				}
				continue
			}
			if _, counts := trigger(name); !counts {
				continue
			}
			seen[name] = true
			base, seeded := manifest.base(name)
			if seeded && detail == hostFilesNamed && base.looksUnchanged(files) {
				continue
			}
			candidate := readHostFile(files, name)
			if !candidate.exists {
				delete(seen, name) // removed while the folder was read
				continue
			}
			c := change(name)
			switch {
			case !seeded:
				c.Operation = "create"
			case candidate.problem != "" || candidate.sha256 != base.SHA256:
				c.Operation = "modify"
			case candidate.mode != fs.FileMode(base.Mode):
				c.Operation = "mode"
			default:
				continue // touched and put back as it was
			}
			c.CandidateSHA256, c.Mode = candidate.sha256, candidate.mode
			switch {
			case !utf8.ValidString(name):
				c.Refused = "its name is not valid UTF-8"
			case slices.Contains(manifest.Hidden, name):
				c.Refused = "the file is hidden from boxes, so a change to it is not shown or applied"
			case candidate.problem != "":
				c.Refused = "the proposed file " + candidate.problem
			default:
				judgeHostFile(&c, readHostFile(root, name), candidate, detail)
				checkGit(&c)
				if commands, holds := hostsurface.FileCommands(name, candidate.data); holds && detail >= hostFilesJudged {
					c.readHelpers(root, commands, manifest)
					if detail == hostFilesShown && c.Applicable() {
						c.Unread, c.Names = commands.Notes(func(rel string) bool {
							var info unix.Stat_t
							return unix.Fstatat(int(root.Fd()), filepath.FromSlash(rel), &info, unix.AT_SYMLINK_NOFOLLOW) == nil && info.Mode&unix.S_IFMT != unix.S_IFDIR
						}), unprotectedTargets(repo, commands.Targets, manifest)
					}
				}
			}
			scan.changes = append(scan.changes, c)
		}
	}
	walk(files, "", 0)
	if over {
		// What was read is incomplete, so nothing in the folder is taken as a proposal: a seeded
		// file not reached would read as removed.
		refused := change(".")
		refused.Operation, refused.Trigger = "modify", ""
		refused.Refused = fmt.Sprintf("the box's folder holds more than %d files, so none of it was read", maxHostFileCount)
		scan.changes = []HostFileChange{refused}
		return scan, nil
	}
	for _, base := range manifest.Files {
		if seen[base.Path] {
			continue
		}
		// Present under another type, such as a folder, is a removal of the file too.
		c := change(base.Path)
		c.Operation = "delete"
		judgeHostFile(&c, readHostFile(root, base.Path), hostFileState{}, detail)
		checkGit(&c)
		scan.changes = append(scan.changes, c)
	}
	return scan, nil
}

// hostFileUnnamed is why a change to a path Git's settings led to when its box started is not
// applied once they lead to it no more.
const hostFileUnnamed = "Git's settings on this computer no longer lead to it, so Git there does not read it: it is an ordinary project file now, which a new box changes in the project"

// hostSettingsFiles are the project's settings that name programs an agent on the host runs.
func hostSettingsFiles() []string {
	files := []string{hostsurface.ClaudeMCPFile, hostsurface.CodexDir + "/" + hostsurface.CodexConfigFile, hostsurface.CodexDir + "/" + hostsurface.CodexHooksFile}
	for _, name := range hostsurface.ClaudeSettingsFiles {
		files = append(files, hostsurface.ClaudeDir+"/"+name)
	}
	return files
}

// currentHookTargets is the files the host's settings name now, so a script a newly approved hook
// calls can be proposed before a box restarts.
func currentHookTargets(repo string, root *os.File) []string {
	var targets []string
	for _, name := range hostSettingsFiles() {
		commands, _ := hostsurface.FileCommands(name, readHostFile(root, name).data)
		for _, target := range commands.Targets {
			if rel, ok := projectRelative(repo, target); ok {
				targets = append(targets, rel)
			}
		}
	}
	return targets
}

// judgeHostFile compares the host's file with the version the box started from and the one it
// proposes. Above hostFilesNamed it also decides whether the change can be shown whole, and with
// hostFilesShown it fills in the change as a person reads it.
func judgeHostFile(change *HostFileChange, host, candidate hostFileState, detail hostFilesDetail) {
	matches := host.matches
	switch {
	case host.link != "":
		// co:op writes a file only where no link leads: a link can point out of the project.
		change.Conflict = hostLinkConflict(host.link)
	case host.problem != "":
		change.Conflict = "the file on this computer " + host.problem
	case matches(change.BaseSHA256, change.BaseMode):
	case matches(change.CandidateSHA256, change.Mode):
		change.Applied = true
	case change.BaseSHA256 == "":
		change.Conflict = "a file with this name was made on this computer after the box started"
	case !host.exists:
		change.Conflict = "the file was removed on this computer after the box started"
	default:
		change.Conflict = "the file changed on this computer after the box started"
	}
	if change.Conflict != "" || change.Operation == "delete" || detail == hostFilesNamed {
		return
	}
	// The person is shown the change against the file as it is now, which is the version the box
	// started from; when the file already holds the proposal there is nothing left to show.
	before := host.data
	if change.Applied {
		before = candidate.data
	}
	rows, refused := hostFileDiff(before, candidate.data, change)
	if refused != "" {
		change.Refused, change.Applied = refused, false
		return
	}
	if detail == hostFilesShown {
		change.Diff = rows
	}
}

// unprotectedTargets is the project files proposed settings run that this box does not protect: a
// running box can still write them until it restarts. A file in the hooks folder is always protected.
func unprotectedTargets(repo string, targets []string, manifest hostFilesManifest) []string {
	var names []string
	for _, target := range targets {
		rel, ok := projectRelative(repo, target)
		if !ok {
			continue
		}
		if _, fixed := hostsurface.HostFile(rel); fixed || slices.Contains(manifest.Protected, rel) || slices.Contains(manifest.Hidden, rel) {
			continue
		}
		if _, seeded := manifest.base(rel); !seeded {
			names = append(names, rel)
		}
	}
	return names
}

// hostFileDiff is the whole change from before to after: every removed and added line, with a few
// lines around them. A yes applies the file, so a change that cannot be shown whole and exactly is
// refused, with the reason: bytes that are no text, too many lines, a line too long.
func hostFileDiff(before, after []byte, change *HostFileChange) (rows []HostFileDiffRow, refused string) {
	mode := func() {
		if change.BaseSHA256 != "" && change.Mode != change.BaseMode {
			rows = append(rows, HostFileDiffRow{Kind: "note", Text: fmt.Sprintf("mode %04o -> %04o", change.BaseMode, change.Mode)})
		}
	}
	if change.Operation == "mode" {
		mode()
		return rows, ""
	}
	if bytes.IndexByte(after, 0) >= 0 || !utf8.Valid(after) || bytes.IndexByte(before, 0) >= 0 || !utf8.Valid(before) {
		return nil, "the file is not text, so its change cannot be shown"
	}
	if line, r, found := hiddenCharacter(after); found {
		return nil, fmt.Sprintf("line %d of the proposed file holds the hidden character U+%04X, so the file cannot be shown as it is", line, r)
	}
	lines := func(data []byte) []string {
		if len(data) == 0 {
			return nil
		}
		return strings.SplitAfter(strings.TrimSuffix(string(data), "\n"), "\n")
	}
	// A line is compared with its line break, so a file that gains or loses its last one shows.
	a, b := lines(before), lines(after)
	if len(before) > 0 && before[len(before)-1] == '\n' {
		a[len(a)-1] += "\n"
	}
	if len(after) > 0 && after[len(after)-1] == '\n' {
		b[len(b)-1] += "\n"
	}
	if len(a) > maxHostFileDiffLines || len(b) > maxHostFileDiffLines {
		return nil, fmt.Sprintf("the file has more than %d lines, so its change cannot be shown whole", maxHostFileDiffLines)
	}
	all, _, _ := ui.LineDiff(a, b)
	keep := make([]bool, len(all))
	for i, line := range all {
		if !strings.HasPrefix(line, "  ") {
			for k := max(0, i-hostFileDiffContext); k <= min(len(all)-1, i+hostFileDiffContext); k++ {
				keep[k] = true
			}
		}
	}
	kinds := map[string]string{"  ": "context", "- ": "remove", "+ ": "add"}
	for i, line := range all {
		if !keep[i] {
			if i == 0 || keep[i-1] {
				rows = append(rows, HostFileDiffRow{Kind: "gap"})
			}
			continue
		}
		kind, text := kinds[line[:2]], line[2:]
		if len(text) > maxHostFileLineBytes && kind != "context" {
			return nil, fmt.Sprintf("a changed line is longer than %d bytes, so the change cannot be shown whole", maxHostFileLineBytes)
		}
		if len(text) > maxHostFileLineBytes {
			text = strings.ToValidUTF8(text[:maxHostFileLineBytes], "")
		}
		ended := strings.HasSuffix(text, "\n")
		rows = append(rows, HostFileDiffRow{Kind: kind, Text: strings.TrimSuffix(text, "\n")})
		if !ended && kind != "context" {
			rows = append(rows, HostFileDiffRow{Kind: "note", Text: "no line break at the end of the file"})
		}
	}
	mode()
	return rows, ""
}

// hiddenCharacter finds the first character of a text that a line cannot show as it is: one that
// changes the direction of the text around it, draws as nothing or acts on a terminal, which is
// what ui.SafeInline writes as a code. A line break, a tab and the carriage return before a line
// break are part of ordinary text.
func hiddenCharacter(text []byte) (line int, found rune, ok bool) {
	for i, row := range strings.Split(string(text), "\n") {
		row = strings.ReplaceAll(strings.TrimSuffix(row, "\r"), "\t", " ")
		shown := ui.SafeInline(row)
		if shown == row {
			continue
		}
		at := 0
		for at < len(row) && at < len(shown) && row[at] == shown[at] {
			at++
		}
		// The two differ where a code begins, which is at the start of a character.
		for at > 0 && (at >= len(row) || !utf8.RuneStart(row[at])) {
			at--
		}
		found, _ = utf8.DecodeRuneInString(row[at:])
		return i + 1, found, true
	}
	return 0, 0, false
}

// Digest names exactly the changes a yes applies: each with its path, operation, proposing box and
// both versions. A candidate that changes, a host file that changes and a new proposal all give
// another digest; a change that cannot be applied is not part of it.
func (r HostFilesReview) Digest() string {
	if r.session != nil {
		return r.session.Digest
	}
	if r.setup != nil {
		return r.setupDigest()
	}
	if r.rebase != nil {
		return r.rebase.digest(r)
	}
	// A personal file answer also retires conflicting and refused definitions. Bind
	// all entries the owner saw, even when none can be applied.
	if r.PersonalKind() != "" {
		body, _ := json.Marshal([]any{"coop-personal-files-v1", r.Repo, r.Changes})
		return personalHash(body, true)
	}
	keys := []string{}
	if len(r.parents) > 0 {
		body, _ := json.Marshal(r.parents)
		keys = append(keys, "parents:"+string(body))
	}
	if r.checkout != "" {
		keys = append(keys, "checkout:"+r.checkout)
	}
	for _, change := range r.Applicable() {
		keys = append(keys, change.approvalKey())
	}
	body, _ := json.Marshal(struct {
		Repo    string   `json:"repo"`
		Changes []string `json:"changes"`
	}{r.Repo, keys})
	sum := sha256.Sum256(append([]byte("coop-host-files-v2\x00"), body...))
	return hex.EncodeToString(sum[:])
}

// Waiting reports whether the host must keep a dependent change for a
// future review, even when an unrelated proposal is answered now.
func (r HostFilesReview) Waiting() bool {
	return slices.ContainsFunc(r.Changes, func(c HostFileChange) bool { return c.held })
}

// Pending is whether a person has changes to look at.
func (r HostFilesReview) Pending() bool { return len(r.Changes) != 0 }

// Applicable are the changes a yes applies.
func (r HostFilesReview) Applicable() []HostFileChange {
	return slices.DeleteFunc(slices.Clone(r.Changes), func(c HostFileChange) bool { return !c.Applicable() })
}

// CandidateFolder is where box id keeps its proposed files on this computer.
func (r HostFilesReview) CandidateFolder(id string) string {
	if r.personal != nil {
		return r.personal.home.dir
	}
	home, _ := hostFilesHome(r.Repo)
	return filepath.Join(home, "boxes", id, "files")
}

// HostFilesResult is what answering a review did.
type HostFilesResult struct {
	Session SessionCommits
	// Published are the project files written, and Kept the folders that now hold the proposals of
	// boxes that have ended and that nobody applied.
	Published, Kept []string
	// When a file could not be written as reviewed, none of the group stays: Restored are the
	// files written before it and put back to the version they had, Unchanged the ones never
	// written, and NotRestored the ones that could not be put back.
	Restored, Unchanged []string
	NotRestored         []HostFileNotRestored
}

// HostFileNotRestored is a project file a failed publication changed and could not put back.
type HostFileNotRestored struct {
	Path string
	// Previous is the file that holds the version it had, or "" when it did not exist before.
	Previous string
	Reason   string
}

// previousHostFile is where a publication keeps the version the i-th file had before it.
func previousHostFile(stage string, i int) string {
	return filepath.Join(stage, fmt.Sprintf("previous-%d", i))
}

// restoreHostFile puts a project file back to the version it had before a publication: its bytes
// and mode through the staging folder, or gone when it did not exist.
func restoreHostFile(root *os.File, staging *hostFileStaging, rel string, previous, now hostFileState) error {
	missing := !now.exists
	if !previous.exists {
		if missing {
			return nil // Cleanup already removed our failed creation.
		}
		dir, err := staging.parents.walk(root, path.Dir(rel), checkParent)
		if err != nil || dir == nil {
			return ErrHostFilesChanged
		}
		defer dir.Close()
		if err := staging.verify(dir, rel); err != nil {
			return err
		}
		if err := staging.removeReviewed(dir, rel, now.sha256, now.mode); err != nil {
			return err
		}
		return staging.verify(dir, rel)
	}
	stage, err := staging.open()
	if err != nil {
		return err
	}
	return replaceFileAt(root, stage, staging, rel, previous.data, previous.mode, hostFileInstall{create: missing, expected: now.sha256, expectedMode: now.mode})
}

// ErrHostFilesChanged is a review that is no longer what the person saw.
var ErrHostFilesChanged = errors.New("the proposed host files changed after the review")

// ErrHostFilesConflict is a file that could not be written as reviewed.
var ErrHostFilesConflict = errors.New("a proposed host file could not be applied as reviewed")

func readDismissedHostFiles(home string) []string {
	var record struct {
		Dismissed []string `json:"dismissed"`
	}
	if body, err := os.ReadFile(filepath.Join(home, "dismissed.json")); err == nil {
		_ = json.Unmarshal(body, &record)
	}
	return record.Dismissed
}

// dismissHostFiles remembers that the person has answered, or has been shown, these changes.
func dismissHostFiles(home string, changes []HostFileChange) error {
	if len(changes) == 0 {
		return nil
	}
	dismissed := readDismissedHostFiles(home)
	for _, change := range changes {
		if key := change.key(); !slices.Contains(dismissed, key) {
			dismissed = append(dismissed, key)
		}
	}
	if len(dismissed) > maxDismissedChanges {
		dismissed = dismissed[len(dismissed)-maxDismissedChanges:]
	}
	body, err := json.Marshal(struct {
		Dismissed []string `json:"dismissed"`
	}{dismissed})
	if err != nil {
		return err
	}
	return config.WriteFileAtomicMode(filepath.Join(home, "dismissed.json"), append(body, '\n'), 0600)
}

// keepEndedHostFiles moves the folder of each box that has ended and whose every change was
// answered or shown out of the review, into kept/, where the proposal stays for the person to read. It
// returns the folders. The caller holds the project's lock.
func keepEndedHostFiles(repo, home string) []string {
	root, err := safefile.OpenRoot(repo)
	if err != nil {
		return nil
	}
	defer root.Close()
	dismissed := readDismissedHostFiles(home)
	var kept []string
	for _, id := range hostFileBoxIDs(home) {
		if hostFileBoxRunning(home, id) {
			continue
		}
		scan, err := scanHostFileBox(root, home, id, hostFilesJudged)
		if err != nil || scan.running {
			continue
		}
		// A change nobody answered or was shown keeps the folder in the review, applicable or not.
		open := slices.ContainsFunc(scan.changes, func(c HostFileChange) bool { return !slices.Contains(dismissed, c.key()) })
		if open {
			continue
		}
		from := filepath.Join(home, "boxes", id)
		if len(scan.changes) == 0 {
			_ = os.RemoveAll(from)
			continue
		}
		to := filepath.Join(home, "kept", id+"-"+time.Now().UTC().Format("20060102T150405"))
		if os.MkdirAll(filepath.Dir(to), 0700) != nil || os.Rename(from, to) != nil {
			continue
		}
		now := time.Now()
		_ = os.Chtimes(to, now, now)
		kept = append(kept, filepath.Join(to, "files"))
	}
	return kept
}

// shown is the changes of current that this review showed. The digest covers only what a yes
// applies, so a change that cannot be applied may have appeared since the person read the review:
// it is not answered with it, and stays for the next one.
func (r HostFilesReview) shown(current HostFilesReview) []HostFileChange {
	var keys []string
	for _, change := range r.Changes {
		keys = append(keys, change.key())
	}
	return slices.DeleteFunc(slices.Clone(current.Changes), func(change HostFileChange) bool { return !slices.Contains(keys, change.key()) })
}

// Dismiss remembers that a person said no to exactly these changes, or was shown the ones that
// cannot be applied. A running box keeps its proposal; one that has ended has it moved to kept/.
func (r HostFilesReview) Dismiss(ctx context.Context) (HostFilesResult, error) {
	if r.session != nil {
		return r.answerSession(ctx, false)
	}
	if r.setup != nil {
		return r.answerSetup(ctx, false)
	}
	if r.rebase != nil {
		return r.answerRebase(ctx, false)
	}
	if r.personal != nil {
		return r.answerPersonalFiles(ctx, false)
	}
	var result HostFilesResult
	home, err := hostFilesHome(r.Repo)
	if err != nil {
		return result, err
	}
	err = withHostFilesLock(ctx, home, func() error {
		current, err := reviewHostFiles(r.Repo, home, hostFilesJudged)
		if err != nil {
			return err
		}
		if current.Digest() != r.Digest() {
			return ErrHostFilesChanged
		}
		if err := dismissHostFiles(home, r.shown(current)); err != nil {
			return err
		}
		result.Kept = keepEndedHostFiles(r.Repo, home)
		return nil
	})
	return result, err
}

// hostFilePublishStep is a test-only point in a publication: "prepared" before rechecking
// the checkout, "staged" before a file is renamed
// into place, "installing" at exclusive creation, "renamed" after, "restoring" before a file is put back, "recorded" after its record
// is written; dir is the open folder that holds name, and nil for the last two. Production leaves
// it nil.
var hostFilePublishStep func(step string, dir *os.File, name string) error

func publishStep(step string, dir *os.File, name string) error {
	if hostFilePublishStep == nil {
		return nil
	}
	return hostFilePublishStep(step, dir, name)
}

// Publish applies the changes of the review that can be applied. Under the project's lock it reads
// the proposals again and requires them to be the ones reviewed; copies each candidate to a folder
// no box reaches and checks the copy's hash; requires each host file to still be the version its
// box started from (or already the candidate, after an interrupted run); and only then writes. A
// change that cannot be applied stays out and stops no other.
func (r HostFilesReview) Publish(ctx context.Context) (HostFilesResult, error) {
	if r.session != nil {
		return r.answerSession(ctx, true)
	}
	if r.setup != nil {
		return r.answerSetup(ctx, true)
	}
	if r.rebase != nil {
		return r.answerRebase(ctx, true)
	}
	if r.personal != nil {
		return r.answerPersonalFiles(ctx, true)
	}
	var result HostFilesResult
	home, err := hostFilesHome(r.Repo)
	if err != nil {
		return result, err
	}
	err = withHostFilesLock(ctx, home, func() error {
		current, err := reviewHostFiles(r.Repo, home, hostFilesJudged)
		if err != nil {
			return err
		}
		if current.Digest() != r.Digest() {
			return ErrHostFilesChanged
		}
		stage, err := os.MkdirTemp(home, "review-")
		if err != nil {
			return err
		}
		// The folder also holds the version each file had before; it stays when one could not be put back.
		defer func() {
			if len(result.NotRestored) == 0 {
				_ = os.RemoveAll(stage)
			}
		}()
		changes := current.Applicable()
		staged := make([][]byte, len(changes))
		for i, change := range changes {
			if change.Operation == "delete" {
				continue
			}
			files, err := safefile.OpenRoot(current.CandidateFolder(change.Box))
			if err != nil {
				return err
			}
			candidate := readHostFile(files, change.Path)
			_ = files.Close()
			copyPath := filepath.Join(stage, fmt.Sprintf("%d", i))
			if candidate.problem != "" || !candidate.exists {
				return fmt.Errorf("%w: %s", ErrHostFilesChanged, change.Path)
			}
			if err := os.WriteFile(copyPath, candidate.data, 0600); err != nil {
				return err
			}
			// The copy is what gets written: hash it, not the box's file, which may change again.
			copied, err := os.ReadFile(copyPath)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(copied)
			if hex.EncodeToString(sum[:]) != change.CandidateSHA256 || candidate.mode != change.Mode {
				return fmt.Errorf("%w: %s", ErrHostFilesChanged, change.Path)
			}
			staged[i] = copied
		}
		root, err := safefile.OpenRoot(r.Repo)
		if err != nil {
			return err
		}
		defer root.Close()
		// Each file as it is now: the version to compare with the one its box started from, and
		// the one to put back should a later write of this group fail.
		done := make([]bool, len(changes))
		previous := make([]hostFileState, len(changes))
		for i, change := range changes {
			previous[i] = readHostFile(root, change.Path)
			check := change
			check.Conflict, check.Applied, check.Operation = "", false, "delete" // compare only
			judgeHostFile(&check, previous[i], hostFileState{}, hostFilesJudged)
			if check.Conflict != "" {
				return fmt.Errorf("%w: %s: %s", ErrHostFilesChanged, change.Path, check.Conflict)
			}
			done[i] = check.Applied
			if previous[i].exists && !done[i] {
				if err := os.WriteFile(previousHostFile(stage, i), previous[i].data, 0600); err != nil {
					return err
				}
			}
		}
		if err := current.saveBackups(stage, changes, done); err != nil {
			return err
		}
		for i, change := range changes {
			save := forkspace.LFSSave{Path: change.Path, Start: staged[i][:min(len(staged[i]), forkspace.LFSPointerLimit)], Sum: change.CandidateSHA256}
			if err := forkspace.SaveReviewed(ctx, r.Repo, current.CandidateFolder(change.Box), save); err != nil {
				return err
			}
		}
		if err := publishStep("prepared", nil, ""); err != nil {
			return err
		}
		verify := func(change HostFileChange, before bool) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := current.parents.visit(root, change, checkParent); err != nil {
				return err
			}
			if !before {
				// The approved write itself may have changed Git configuration.
				return change.checkHelpers(root, changes)
			}
			if base, err := current.checkoutBase(); err != nil || base != current.checkout {
				return ErrHostFilesChanged
			}
			// An outside editor can change a Git link without touching the
			// candidate, the index or the reviewed branch.
			if !maps.Equal(change.gitUses, gitUses(currentGitPaths(r.Repo), change.gitProfile, change.Path)) {
				return ErrHostFilesChanged
			}
			if err := change.checkHelpers(root, changes); err != nil {
				return err
			}
			if !readHostFile(root, change.Path).matches(change.BaseSHA256, change.BaseMode) {
				return ErrHostFilesChanged
			}
			return ctx.Err()
		}
		staging := &hostFileStaging{root: root, parents: current.parents}
		defer staging.close()
		// All of the files or none: a file that fails to go in as reviewed takes the ones written
		// before it back to the version they had.
		var written []int
		abort := func(i int, err error) error {
			for k, other := range changes {
				touched := slices.ContainsFunc(written, func(w int) bool { return sameHostFile(changes[w].Path, other.Path) })
				if !done[k] && !touched && !slices.Contains(result.Unchanged, other.Path) {
					result.Unchanged = append(result.Unchanged, other.Path)
				}
			}
			for _, k := range slices.Backward(written) {
				rel := changes[k].Path
				restore := publishStep("restoring", nil, rel)
				if restore == nil {
					restore = current.parents.visit(root, HostFileChange{Path: rel}, checkParent)
				}
				if restore == nil {
					now := readHostFile(root, rel)
					if now.matches(changes[k].CandidateSHA256, changes[k].Mode) || k == i && errors.Is(err, errHostFileRemoved) && !now.exists {
						restore = restoreHostFile(root, staging, rel, previous[k], now)
					} else {
						restore = ErrHostFilesChanged
					}
				}
				if restore != nil {
					left := HostFileNotRestored{Path: rel, Reason: restore.Error()}
					if previous[k].exists {
						left.Previous = previousHostFile(stage, k)
					}
					result.NotRestored = append(result.NotRestored, left)
					continue
				}
				result.Restored = append(result.Restored, rel)
			}
			slices.Sort(result.Restored)
			return fmt.Errorf("%w: %s: %w", ErrHostFilesConflict, changes[i].Path, err)
		}
		for _, i := range orderHostHelpers(changes) {
			change := changes[i]
			// Two boxes that proposed the same version of a file are one write.
			if done[i] || slices.ContainsFunc(written, func(k int) bool { return sameHostFile(changes[k].Path, change.Path) }) {
				continue
			}
			if renamed, err := writeHostFile(root, staging, change, staged[i], verify); err != nil {
				// Before rename a different version belongs to an outside editor.
				if renamed {
					written = append(written, i)
				}
				return abort(i, err)
			}
			written = append(written, i)
		}
		// A later write can race an outside save of an earlier member.
		// Check the whole group, including deletions and completed retries,
		// before recording even one file as the new baseline.
		var uses []hostGitPath
		if len(changes) > 0 {
			uses = currentGitPaths(r.Repo)
		}
		for i, change := range changes {
			if !maps.Equal(change.gitUses, gitUses(uses, change.gitProfile, change.Path)) {
				return abort(i, ErrHostFilesChanged)
			}
			if err := verify(change, false); err != nil {
				return abort(i, err)
			}
			now := readHostFile(root, change.Path)
			if now.matches(change.CandidateSHA256, change.Mode) {
				continue
			}
			// Equal proposals under two spellings result in one write. On
			// case-sensitive disks the other name must still be unchanged.
			if !done[i] && !slices.Contains(written, i) && now.matches(change.BaseSHA256, change.BaseMode) {
				continue
			}
			return abort(i, ErrHostFilesChanged)
		}
		if base, err := current.checkoutBase(); len(changes) > 0 && (err != nil || base != current.checkout) {
			return abort(0, ErrHostFilesChanged)
		}
		for _, k := range written {
			result.Published = append(result.Published, changes[k].Path)
		}
		slices.Sort(result.Published)
		// The files are in place. What follows is co:op's own record of it; should it stop, the
		// next review finds each file already holding its proposal and only records it.
		for _, change := range changes {
			if err := recordPublishedHostFile(r.Repo, home, change); err != nil {
				return err
			}
			if err := publishStep("recorded", nil, change.Path); err != nil {
				return err
			}
		}
		// What cannot be applied was shown with this review and is not shown again as it is.
		if err := dismissHostFiles(home, slices.DeleteFunc(r.shown(current), func(c HostFileChange) bool { return c.Applicable() || c.held })); err != nil {
			return err
		}
		result.Kept = keepEndedHostFiles(r.Repo, home)
		return nil
	})
	return result, err
}

// recordPublishedHostFile makes the published version the one its box started from.
func recordPublishedHostFile(repo, home string, change HostFileChange) error {
	manifest, err := readHostFilesManifest(repo, home, change.Box)
	if err != nil {
		return err
	}
	dir := filepath.Join(home, "boxes", change.Box)
	if change.Operation == "delete" {
		manifest.dropBase(change.Path)
	} else {
		// A box may have saved its next edit while the approved copy was
		// staged. Never attach that edit's timestamp to the approved hash.
		manifest.setBase(hostFileBase{Path: change.Path, SHA256: change.CandidateSHA256, Mode: uint32(change.Mode)})
	}
	return writeHostFilesManifest(dir, manifest)
}

// hostFileStaging is the folder in the project where an approved file is written before it is
// renamed into place: .claude/.coop-publish, which every box's rules keep it from writing, creating
// or linking from. A file written beside its target would be in a folder the box can write, where
// the box could link it under another name, or put its own file under the temporary name, before
// the rename. The folder is made for one publication and removed after it.
type hostFileStaging struct {
	parents    hostFileParents
	root       *os.File
	dir        *os.File
	madeClaude bool
}

func (s *hostFileStaging) open() (*os.File, error) {
	if s.dir != nil {
		return s.dir, nil
	}
	missing := s.parents[hostsurface.ClaudeDir] == [2]uint64{}
	dir, err := s.parents.walk(s.root, publishDir, createParent)
	if err != nil {
		return nil, err
	}
	s.madeClaude = missing
	s.dir = dir
	// A killed publisher may have displaced an editor save. Never
	// sweep another publication's files when starting a new review.
	return dir, nil
}

func (s *hostFileStaging) close() {
	if s.dir == nil {
		return
	}
	defer s.dir.Close()
	claude, err := s.parents.walk(s.root, hostsurface.ClaudeDir, checkParent)
	if err != nil || claude == nil {
		return
	}
	defer claude.Close()
	if s.parents.verifyDir(s.root, publishDir, s.dir) != nil {
		return
	}
	_ = unix.Unlinkat(int(claude.Fd()), hostFilesStaging, unix.AT_REMOVEDIR)
	if s.madeClaude && s.parents.verifyDir(s.root, hostsurface.ClaudeDir, claude) == nil {
		_ = unix.Unlinkat(int(s.root.Fd()), hostsurface.ClaudeDir, unix.AT_REMOVEDIR)
	}
}

func (s *hostFileStaging) verify(dir *os.File, rel string) error {
	if err := s.parents.verifyDir(s.root, path.Dir(rel), dir); err != nil {
		return err
	}
	if s.dir != nil {
		return s.parents.verifyDir(s.root, publishDir, s.dir)
	}
	return nil
}

// writeHostFile applies one change below root without following a link in any part of the path.
func writeHostFile(root *os.File, staging *hostFileStaging, change HostFileChange, data []byte, verify func(HostFileChange, bool) error) (bool, error) {
	if change.Operation == "delete" {
		dir, err := staging.parents.walk(root, path.Dir(change.Path), checkParent)
		name := path.Base(change.Path)
		if err == nil && dir == nil {
			return false, ErrHostFilesChanged
		}
		if err != nil {
			return false, err
		}
		defer dir.Close()
		if err := verify(change, true); err != nil {
			return false, err
		}
		if err := staging.verify(dir, change.Path); err != nil {
			return false, err
		}
		if err := staging.removeReviewed(dir, change.Path, change.BaseSHA256, change.BaseMode); err != nil {
			return false, err
		}
		if err := publishStep("deleted", dir, name); err != nil {
			return true, err
		}
		return true, staging.verify(dir, change.Path)
	}
	// Replace mode-only edits too. Chmod would also change any other
	// name for the same inode, outside this approval.
	stage, err := staging.open()
	if err != nil {
		return false, err
	}
	renamed := false
	check := func(step string, dir *os.File, name string) error {
		renamed = step == "renamed"
		if err := publishStep(step, dir, name); err != nil {
			return err
		}
		return verify(change, !renamed)
	}
	install := hostFileInstall{create: change.BaseSHA256 == "", expected: change.BaseSHA256, expectedMode: change.BaseMode, step: check}
	err = replaceFileAt(root, stage, staging, change.Path, data, change.Mode, install)
	return renamed, err
}

// Only a successful unlink of our own staged write permits restoring into
// an empty slot. A deletion by an editor must survive a failed publication.
var errHostFileRemoved = errors.New("removed the failed write")

var errHostFileSuperseded = errors.New("the file was saved again immediately after replacement")
var errHostFileAliased = errors.New("the new file got a second name while it was written, so it was removed")

type hostFileInstall struct {
	writeSource  func(*os.File) error
	sourceHash   string
	expected     string
	expectedMode fs.FileMode
	create       bool
	modTime      *time.Time
	step         func(step string, dir *os.File, name string) error
}

// replaceFileAt writes data to a temporary file in stage and renames it to rel below root, making
// rel's folders when they are missing. stage and rel are on one filesystem. The temporary file's
// descriptor stays open across the rename: before it and after it the file must have one name, and
// after it that name must be rel, or the file is removed and the write fails. modTime, when given,
// is the time the file gets.
func replaceFileAt(root, stage *os.File, staging *hostFileStaging, rel string, data []byte, mode fs.FileMode, install hostFileInstall) error {
	modTime, step := install.modTime, install.step
	var dir *os.File
	var err error
	if staging == nil {
		dir, _, err = openParentAt(root, rel, true)
	} else {
		dir, err = staging.parents.walk(root, path.Dir(rel), createParent)
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	name := path.Base(rel)
	temporary := hostFileSlot(rel)
	fd, err := unix.Openat(int(stage.Fd()), temporary, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), temporary)
	defer file.Close()
	if install.writeSource != nil {
		err = install.writeSource(file)
	} else {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Chmod(mode.Perm())
	}
	if err == nil && modTime != nil {
		err = unix.Futimes(fd, []unix.Timeval{unix.NsecToTimeval(modTime.UnixNano()), unix.NsecToTimeval(modTime.UnixNano())})
	}
	if err == nil {
		err = file.Sync()
	}
	if err == nil && step != nil {
		err = step("staged", stage, temporary)
	}
	var installed unix.Stat_t
	if err == nil {
		if err = unix.Fstat(fd, &installed); err == nil && installed.Nlink != 1 {
			err = errHostFileAliased
		}
	}
	if err == nil && staging != nil {
		err = staging.verify(dir, rel)
	}
	if err == nil && !sameNamedFile(stage, temporary, fd) {
		err = ErrHostFilesChanged
	}
	if err != nil {
		if sameNamedFile(stage, temporary, fd) {
			_ = unix.Unlinkat(int(stage.Fd()), temporary, 0)
		}
		return err
	}
	rename := unix.Renameat
	if install.expected != "" {
		rename = safefile.Exchange
		err = publishStep("exchanging", dir, name)
	} else if install.create {
		// The host can save a new file after the last review check.
		rename = safefile.RenameNew
		err = publishStep("installing", dir, name)
	}
	if !sameNamedFile(stage, temporary, fd) {
		return ErrHostFilesChanged
	}
	if err == nil {
		err = rename(int(stage.Fd()), temporary, int(dir.Fd()), name)
	}
	held := temporary
	unsupported := errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS)
	if install.expected != "" && unsupported {
		// Some filesystems support exclusive moves but not swaps. A
		// competing creation during the gap wins and keeps both versions.
		held = hostFileSlot(rel)
		err = safefile.RenameNew(int(dir.Fd()), name, int(stage.Fd()), held)
		if err == nil {
			err = safefile.RenameNew(int(stage.Fd()), temporary, int(dir.Fd()), name)
			if err != nil {
				err = errors.Join(ErrHostFilesChanged, err, putBack(stage, held, dir, name))
			}
		}
	}
	if install.create && unsupported {
		// Link never replaces an entry. Only the staged regular file is
		// eligible. A failed unlink trips the one-name check below.
		err = unix.Linkat(int(stage.Fd()), temporary, int(dir.Fd()), name, 0)
		if err == nil && sameNamedFile(stage, temporary, fd) {
			_ = unix.Unlinkat(int(stage.Fd()), temporary, 0)
		}
	}
	if err != nil {
		if errors.Is(err, unix.EEXIST) && !errors.Is(err, ErrHostFilesChanged) {
			err = ErrHostFilesChanged
		}
		if sameNamedFile(stage, temporary, fd) {
			_ = unix.Unlinkat(int(stage.Fd()), temporary, 0)
		}
		return err
	}
	// A check immediately before rename cannot see a last-instant
	// editor save. Inspect the entry actually displaced by the swap.
	ours := func(held string) bool {
		if !sameNamedFile(stage, held, fd) {
			return false
		}
		if install.writeSource != nil {
			got, ok := readSourceInto(stage, held, io.Discard)
			return ok && got.matches(install.sourceHash, mode) && sameNamedFile(stage, held, fd)
		}
		info, err := file.Stat()
		if err != nil || info.Mode() != mode.Perm() || info.Size() != int64(len(data)) {
			return false
		}
		saved := make([]byte, len(data))
		_, err = file.ReadAt(saved, 0)
		return err == nil && bytes.Equal(data, saved) && sameNamedFile(stage, held, fd)
	}
	if install.expected != "" {
		if err := checkDisplaced(stage, held, dir, name, install.expected, install.expectedMode); err != nil {
			if sameNamedFile(dir, name, fd) {
				removed, cleanup := holdAndRemove(stage, dir, rel, ours)
				err = errors.Join(err, cleanup)
				if removed {
					return errors.Join(err, putBack(stage, held, dir, name))
				}
			}
			// A second editor might have deleted our replacement.
			return keptHostFile(stage, held, err)
		}
	}
	if step != nil {
		err = step("renamed", dir, name)
	}
	if err == nil {
		err = unix.Fstat(fd, &installed)
	}
	if err == nil && staging != nil {
		err = staging.verify(dir, rel)
	}
	if !sameNamedFile(dir, name, fd) {
		// The exchange succeeded and we checked the displaced version.
		// An editor can already have replaced our file again. A moved or
		// hard-linked inode still has a name and must fail closed.
		var current unix.Stat_t
		if err == nil && staging != nil && installed.Nlink <= 1 &&
			unix.Fstat(fd, &installed) == nil && installed.Nlink == 0 &&
			unix.Fstatat(int(dir.Fd()), name, &current, unix.AT_SYMLINK_NOFOLLOW) == nil &&
			current.Nlink == 1 && current.Mode&unix.S_IFMT == unix.S_IFREG && current.Mode&07000 == 0 {
			return errHostFileSuperseded
		}
		return errHostFileAliased
	}
	if err == nil && installed.Nlink != 1 {
		err = errHostFileAliased
	}
	if err != nil {
		// An editor may also have replaced or edited our file in place.
		removed, cleanup := holdAndRemove(stage, dir, rel, ours)
		if removed {
			err = errors.Join(err, errHostFileRemoved)
		}
		return errors.Join(err, cleanup)
	}
	return err
}

func sameNamedFile(dir *os.File, name string, fd int) bool {
	var written unix.Stat_t
	return unix.Fstat(fd, &written) == nil && matchesNamedFile(dir, name, &written)
}

func matchesNamedFile(dir *os.File, name string, written *unix.Stat_t) bool {
	var named unix.Stat_t
	return unix.Fstatat(int(dir.Fd()), name, &named, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		written.Dev == named.Dev && written.Ino == named.Ino
}

// openParentAt opens the folder that holds rel, each part without following a link, and returns
// rel's last name. With create it makes the folders that are missing.
func openParentAt(root *os.File, rel string, create bool) (*os.File, string, error) {
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return nil, "", fmt.Errorf("%q is not a path in the project", rel)
	}
	clean := path.Clean(rel)
	if !create && path.Dir(clean) != "." {
		dir, err := safefile.OpenDir(root, path.Dir(clean))
		return dir, path.Base(clean), err
	}
	parts := strings.Split(clean, "/")
	dir, err := safefile.CloneDir(root)
	if err != nil {
		return nil, "", err
	}
	for _, part := range parts[:len(parts)-1] {
		if create {
			if err := unix.Mkdirat(int(dir.Fd()), part, 0755); err != nil && !errors.Is(err, unix.EEXIST) {
				_ = dir.Close()
				return nil, "", err
			}
		}
		next, err := safefile.OpenDir(dir, part)
		_ = dir.Close()
		if err != nil {
			return nil, "", err
		}
		dir = next
	}
	return dir, parts[len(parts)-1], nil
}

// hostFilesNote tells the agents in a box which files they cannot write and how to change them.
var hostFilesNote = hostFilesNoteFor(nil)

// hostFilesNoteFor is the note for a box of a project where Git's settings on the host lead to
// git: which files those are is the project's own choice, so the note names them.
func hostFilesNoteFor(git []hostGitPath) string {
	gitRuns := ""
	if len(git) > 0 {
		names := make([]string, 0, 3)
		for _, named := range git {
			if !slices.Contains(names, named.Path) {
				names = append(names, named.Path)
			}
			if len(names) == 3 {
				break
			}
		}
		gitRuns = ", and Git there reads " + strings.Join(names, ", ") + " because its settings name them"
	}
	return `
# Files that run on the owner's computer
Claude Code on the owner's computer runs what .claude/settings.json, .claude/settings.local.json, .claude/hooks/, .mcp.json and the scripts those settings name contain, Codex there runs what .codex/config.toml, .codex/hooks.json, .codex/hooks/, .codex/rules/ and the scripts those settings name contain` + gitRuns + `, so these files are read-only in this box: a write is refused with "Permission denied".
To change one, write the changed version under ` + HostFilesPath + `/ at the same path (` + HostFilesPath + `/.claude/settings.json; a current copy of each file is already there), and say in your report which files you proposed: the owner reviews the change in co:op and applies it. Put a new hook script in ` + HostFilesPath + `/.claude/hooks/. A commit made in this box cannot include these files.
`
}

// Personal settings and the inexpensive list of pending paths need no Git
// read. A dismissal keeps its original proposal key across checkouts.
func (r HostFilesReview) checkoutBase() (string, error) {
	var paths []string
	for _, change := range r.Applicable() {
		paths = append(paths, change.Path)
		for _, helper := range change.helpers {
			paths = append(paths, helper.Name)
			links := strings.Split(helper.Links, "\x00")
			for i := 0; i+1 < len(links); i += 2 {
				paths = append(paths, links[i])
			}
			if helper.Resolved != "" {
				paths = append(paths, helper.Resolved)
			}
		}
	}
	if len(paths) == 0 {
		return "", nil
	}
	marker := filepath.Join(r.Repo, ".git")
	info, err := os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		// A directory with only settings is not yet a Git repository.
		initialized := false
		for _, entry := range []string{"HEAD", "refs", "objects", "index"} {
			if _, err := os.Lstat(filepath.Join(marker, entry)); !errors.Is(err, os.ErrNotExist) {
				initialized = true
				break
			}
		}
		if !initialized {
			return "", nil
		}
	} else if !info.Mode().IsRegular() {
		return "", os.ErrInvalid
	}
	slices.Sort(paths)
	var linked []byte
	if cfg, err := os.Lstat(filepath.Join(marker, "config")); info.IsDir() && err == nil && cfg.Mode()&os.ModeSymlink != 0 {
		linked = readGitTargets(&hostFileTree{root: r.Repo}).linkedConfig
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return forkspace.ObserveReviewBase(ctx, r.Repo, slices.Compact(paths), linked, foldsCase(marker))
}

package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
)

// MountKind distinguishes the ways a path enters (or is blocked from) the box.
type MountKind int

const (
	// Bind binds a host path to a box path (the repo at the workdir).
	Bind MountKind = iota
	// DirDecoy overlays an empty read-only directory, shadowing a secret directory.
	DirDecoy
	// Decoy overlays an empty read-only file, shadowing a secret file.
	Decoy
	// Policy overlays a readable .coopignore or root Git file as read-only, or the copy of a hidden
	// file whose exact content a person approved (Sum).
	Policy
	// Private mounts a box.private folder's volume, named by Source, over a folder of the checkout
	// (privateFolderMounts).
	Private
)

// Mount is one entry in the container's filesystem plan.
type Mount struct {
	Kind   MountKind
	Source string // host path (Bind and Policy only)
	Target string // path inside the box
	RO     bool   // read-only bind
	// Spellings are the other letter-case spellings of Target's last name, each covered the same
	// way. A disk that ignores letter case (a Mac's) opens the file under any of them, and a cover
	// hides only the spelling it sits on.
	Spellings []string
	// Sum is the SHA-256 of the content a person approved for this Policy mount (tracked_share.go).
	Sum string
}

// ComputeMounts is the security core: it returns the mounts that bind the repo
// into the box at workdir and shadow every secret path beneath it. The first
// mount is always the repo bind; later mounts shadow a secret (DirDecoy for a
// directory, Decoy for a file) or protect a .coopignore policy file. Secret directories
// are not descended into, so a shadowed dir hides all of its contents at once. The repo's
// .git is skipped. The repo itself must be a folder: a link or a file is refused, because
// the walk would bind it without looking inside.
//
// A path is shadowed when its basename matches SecretGlobs (unless AllowGlobs whitelists
// it — templates and public CA bundles stay visible by default), OR a .coopignore — in the
// repo root, any ancestor directory of the path, or a folder above the repo short of the home
// folder — matches it (its basename patterns apply anywhere in that directory's subtree; its
// path patterns are relative to that directory). An explicit .coopignore match is
// authoritative: it re-hides even an AllowGlobs-whitelisted name. A .coopignore it cannot read
// stops the launch (UnreadableCoopignore) at the first path under it that the other rules leave
// visible, rather than leave what it names visible.
//
// Its only inputs are the repo tree, the .coopignore files in it and in the folders above it
// (shadowpath.enclosingPolicies), and $HOME, which bounds that walk (no container runtime, no
// temp files), so it can be exhaustively unit-tested; the tests pin HOME so a stray .coopignore
// above the machine's temp folder can't change their answers. This is the function that must
// never let a secret leak.
//
// On a disk that ignores letter case (a Mac's), each hidden or policy file's mount also covers
// every other spelling of its name (Spellings), since the box opens the file under any of them. A
// name too long to cover that way comes back in an UncoveredSpellings error together with the
// mounts, for the launch to refuse unless its owner accepted the risk.
func ComputeMounts(repo, workdir string) ([]Mount, error) {
	return computeMounts(repo, workdir, true)
}

// computeMounts keeps one visibility decision for both protection backends.
// Kernel admission consumes the decisions before generating spelling mounts.
func computeMounts(repo, workdir string, expandSpellings bool) ([]Mount, error) {
	return walkMounts(repo, workdir, expandSpellings, nil)
}

// onMountWalk is called as each walk of a repository for its mounts starts; a test counts them.
var onMountWalk = func() {}

// visibleEntry is a path a walk left visible, with its identity, at the place in the mount list its
// cover would go.
type visibleEntry struct {
	at        int
	id        fileIdentity
	path, rel string
	dir       bool
}

// walkMounts is computeMounts. With remember set it also persists what the walk hid before any
// spelling refusal, and hides a visible path the resulting record names at another path: a hard
// link to a file this very walk hid, which the next launch's decider would hide too. It then
// refuses a hidden link that leads to a path that is not hidden, as eBPF protection does
// (refuseExposedLinks): the host saves through the link into a file the box reads.
func walkMounts(repo, workdir string, expandSpellings bool, remember rememberMounts, taskViews ...string) ([]Mount, error) {
	return (*mountAdmission)(nil).walk(repo, workdir, expandSpellings, remember, taskViews...)
}

// rememberMounts gets the covers of hidden paths, the approved shares and the
// folders co:op cannot read.
type rememberMounts func(hidden []Mount, shared, unreadable []string) (rememberedHidden, error)

type worktreeMount struct {
	digest [sha256.Size]byte
	id     fileIdentity
	mode   fs.FileMode
}

// Only the root of a registered linked checkout is stationary. Covering
// a descendant's pointer would break submodule deinit and worktree remove.
// Nothing in the external Git directory is mounted.
func rootWorktreePointer(repo, rel string) (worktreeMount, bool) {
	if rel != ".git" && !(strings.EqualFold(rel, ".git") && foldsCase(filepath.Join(repo, rel))) {
		return worktreeMount{}, false
	}
	fi, err := os.Lstat(filepath.Join(repo, rel))
	if err != nil || !fi.Mode().IsRegular() {
		return worktreeMount{}, false
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || forkspace.WorktreeParent(repo) == "" {
		return worktreeMount{}, false
	}
	body, err := forkspace.ReadRecord(filepath.Join(repo, rel), "worktree pointer", coopIgnoreSnapshotLimit)
	if err != nil {
		return worktreeMount{}, false
	}
	id, ok := identityOf(fi)
	return worktreeMount{digest: sha256.Sum256(body), id: id, mode: fi.Mode().Perm() & 0444}, ok
}

// Keep the original covers separate from the generated mounts. Setup can
// take minutes while services start. A new ignored file, a changed rule or
// a revoked share must be reflected before the workload gets the bind.
type mountAdmission struct {
	shares                   *checkShares
	pointer                  worktreeMount
	config                   gitConfigMount
	spellings                spellingBudget
	git                      gitLeaves
	hookSeed                 *[sha256.Size]byte
	root                     serviceCheckout
	repo, workdir            string
	approved                 []approvedFile
	views, shared, uncovered []string
	rules                    []fsfilter.IgnoreStep
	covers                   []Mount
	unreadable, unlinked     []string // what the box goes without (unreadable_folders.go)
	private                  []string // the folders a volume of the box's own covers whole
	policies                 []string
}

// The second walk of a project with an unreadable folder relies on one full
// listing. A folder that listing has not found unreadable refuses the launch.
func (a *mountAdmission) walk(repo, workdir string, expandSpellings bool, remember rememberMounts, taskViews ...string) ([]Mount, error) {
	mounts, err := a.walkAround(nil, repo, workdir, expandSpellings, remember, taskViews...)
	if !maybeFolderGap(err) {
		return mounts, err
	}
	gap, err := findFolderGap(repo, err)
	if err != nil {
		return nil, err
	}
	return a.walkAround(gap, repo, workdir, expandSpellings, remember, taskViews...)
}

func (a *mountAdmission) walkAround(gap *folderGap, repo, workdir string, expandSpellings bool, remember rememberMounts, taskViews ...string) ([]Mount, error) {
	onMountWalk()
	root, err := os.Lstat(repo)
	if err != nil {
		return nil, err
	}
	if !root.IsDir() {
		return nil, invalidMountRoot(repo)
	}
	profile := ignoredProfile(repo)
	var source *checkShares
	if a != nil {
		source = a.shares
	}
	shared := source.forRoot(repo)
	var inventory *filesystemInventory
	if gap != nil {
		inventory = gap.inventory
	}
	ignored, ignoreErr := ignoredHidden(repo, inventory, profile, shared, taskViews...)
	if ignoreErr != nil {
		return nil, ignoreErr
	}
	if a != nil {
		a.repo, a.workdir, a.views, a.shared, a.rules = repo, workdir, taskViews, shared, ignored.steps
	}
	shadowed := NewShadowDecider(repo)
	var visible []visibleEntry
	mounts := []Mount{{Kind: Bind, Source: repo, Target: workdir}}
	var links, hiddenDirs []string
	var pointer string
	unread := map[string]bool{} // covers that are no identity to remember
	var empty []string          // the folders under them
	err = filepath.WalkDir(repo, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == repo {
			// The walk never follows a link, so a linked root would be bound whole with not one
			// secret in it hidden. ResolveRepo follows a linked override; one still a link here
			// is one it could not follow.
			if !d.IsDir() {
				return invalidMountRoot(repo)
			}
			return nil // never shadow the repo root itself
		}
		if d.IsDir() && (d.Name() == ".git" || strings.EqualFold(d.Name(), ".git") && foldsCase(p)) {
			return fs.SkipDir
		}
		rel, err := filepath.Rel(repo, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		target := workdir + "/" + relSlash
		if d.Type().IsRegular() && isCoopignore(p) {
			mounts = append(mounts, Mount{Kind: Policy, Source: p, Target: target, RO: true})
			return nil
		}
		hidden, err := shadowed(relSlash)
		if err != nil {
			return err
		}
		if !hidden && !ignored.private(relSlash, d.IsDir(), profile) {
			if d.IsDir() && slices.Contains(gap.names(), relSlash) {
				unread[target], empty = true, append(empty, relSlash)
				mounts = append(mounts, Mount{Kind: DirDecoy, Target: target, RO: true})
				return fs.SkipDir
			}
			if d.Type().IsRegular() && strings.EqualFold(relSlash, ".git") && (relSlash == ".git" || foldsCase(p)) {
				pointer = relSlash
			}
			if remember != nil {
				// An entry gone here is no alias, as the decider's own check reads it.
				// A folder can list a name and still refuse to say what it is.
				info, err := d.Info()
				if errors.Is(err, fs.ErrPermission) {
					return err
				}
				if err == nil {
					if id, ok := identityOf(info); ok {
						visible = append(visible, visibleEntry{at: len(mounts), id: id, path: p, rel: relSlash, dir: d.IsDir()})
					}
				}
			}
			return nil
		}
		if d.IsDir() {
			hiddenDirs = append(hiddenDirs, p)
			mounts = append(mounts, Mount{Kind: DirDecoy, Target: target, RO: true})
			return fs.SkipDir // prune: a shadowed dir hides everything within it
		}
		if d.Type()&fs.ModeSymlink != 0 {
			links = append(links, relSlash)
		}
		mounts = append(mounts, Mount{Kind: Decoy, Target: target, RO: true})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if a != nil {
		a.git = checkoutGitLeaves(repo)
		// Include hidden Git files in the identity inventory, even in a
		// read-only box. Otherwise an ordinary alias can expose the bytes.
		if a.git.config.hidden {
			mounts = append(mounts, Mount{Kind: Decoy, Target: workdir + "/.git/config", RO: true})
		}
		if a.git.hooks.hidden {
			mounts = append(mounts, Mount{Kind: DirDecoy, Target: workdir + "/.git/hooks", RO: true})
			hiddenDirs = append(hiddenDirs, filepath.Join(repo, ".git/hooks"))
		}
	}
	if remember != nil {
		known := slices.DeleteFunc(slices.Clone(mounts), func(m Mount) bool { return unread[m.Target] })
		record, err := remember(known, shared, gap.names())
		if err != nil {
			return nil, err
		}
		var aliases []visibleEntry
		for _, v := range visible {
			if at, ok := record.originAt(v.id, v.path); ok && at != v.rel {
				aliases = append(aliases, v)
			}
		}
		mounts = withHiddenAliases(mounts, aliases, func(v visibleEntry) Mount {
			if v.dir {
				return Mount{Kind: DirDecoy, Target: workdir + "/" + v.rel, RO: true}
			}
			return Mount{Kind: Decoy, Target: workdir + "/" + v.rel, RO: true}
		})
		decoys := mountHiddenPaths(mounts, workdir)
		hiddenAt := func(rel string) (bool, error) {
			if covers(decoys, rel) || slices.ContainsFunc(aliases, func(v visibleEntry) bool { return v.rel == rel }) {
				return true, nil
			}
			return shadowed(rel)
		}
		links = append(links, linksInside(repo, hiddenDirs)...)
		links = ignored.linksToCheck(repo, links, profile, func(parent string) bool { return covers(decoys, parent) }, nil)
		if err := refuseExposedLinks(repo, links, mountedLinkObject(repo, hiddenAt)); err != nil {
			return nil, err
		}
	}
	if gap != nil {
		unlinked, err := gap.unlinked(repo, mountHiddenPaths(mounts, workdir))
		if err != nil {
			return nil, err
		}
		var private []string
		if a != nil {
			private = a.private
		} else if private, err = approvalPrivateFolders(repo); err != nil {
			return nil, err
		}
		// The box has a volume of its own over a private folder.
		unlinked = outsideFolders(unlinked, private)
		if err := gap.covered(empty, unlinked, "Make the folder readable, or add the folder with the links to box.private in .agent/project.yaml."); err != nil {
			return nil, err
		}
		if a != nil {
			a.unreadable, a.unlinked = gap.folders, unlinked
		}
		mounts = coverUnlinked(mounts, workdir, unlinked)
	}
	// An existing secret cover, including a remembered alias, always wins.
	if pointer != "" && !covers(mountHiddenPaths(mounts, workdir), pointer) {
		if id, ok := rootWorktreePointer(repo, pointer); ok {
			if a != nil {
				a.pointer = id
			}
			mounts = append(mounts, Mount{Kind: Policy, Source: filepath.Join(repo, pointer), Target: workdir + "/" + pointer, RO: true})
		}
	}
	// Last, so the launch still remembers the file's identity and covers its aliases as hidden ones.
	if a != nil {
		var rules string
		rules, a.approved = source.approvedFor(repo)
		showApproved(mounts, repo, workdir, visibleShares(repo, rules, a.approved))
	}
	// Allocate the spelling budget in final walk order. The first walk
	// discovers hard links last, the next one already knows their names.
	if !expandSpellings {
		return mounts, nil
	}
	var budget spellingBudget
	var uncovered []string
	for i, m := range mounts {
		if a != nil && (m.Target == workdir+"/.git/config" || m.Target == workdir+"/.git/hooks") {
			continue // expand both components below
		}
		if m.Kind != Decoy && m.Kind != Policy {
			continue
		}
		rel := strings.TrimPrefix(m.Target, workdir+"/")
		spellings, ok := budget.covers(filepath.Join(repo, filepath.FromSlash(rel)), m.Target)
		if !ok {
			uncovered = append(uncovered, rel)
		}
		mounts[i].Spellings = spellings
	}
	if a != nil {
		a.spellings = budget
		for _, m := range mounts {
			if m.Target != workdir+"/.git/config" && m.Target != workdir+"/.git/hooks" {
				continue
			}
			targets, err := a.gitTargets(repo, path.Base(m.Target))
			if err != nil {
				return nil, err
			}
			for _, rel := range targets[1:] {
				mounts = append(mounts, Mount{Kind: m.Kind, Target: workdir + "/" + rel, RO: true})
			}
		}
	}
	if len(uncovered) > 0 {
		return mounts, &UncoveredSpellings{Paths: uncovered}
	}
	return mounts, nil
}

func invalidMountRoot(repo string) error {
	return fmt.Errorf("the repository %s is a link or a file, not a folder, so co:op cannot hide the secrets in it: "+
		"run coop in the project folder itself", repo)
}

// linksInside lists the links in the hidden folders dirs, which the box sees empty but the host
// still saves through. A folder it cannot read holds none the host could save through either.
func linksInside(repo string, dirs []string) []string {
	var links []string
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return nil
			case d.IsDir() && d.Name() == ".git":
				return fs.SkipDir
			case d.Type()&fs.ModeSymlink != 0:
				if rel, err := filepath.Rel(repo, p); err == nil {
					links = append(links, filepath.ToSlash(rel))
				}
			}
			return nil
		})
	}
	return links
}

// mountedLinkObject looks a path up on the disk for refuseExposedLinks: under mount protection a
// path is hidden when hiddenAt hides it or a folder above it.
func mountedLinkObject(repo string, hiddenAt func(string) (bool, error)) func(string) (linkObject, error) {
	return func(rel string) (linkObject, error) {
		info, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(rel)))
		if err != nil {
			return linkObject{}, nil
		}
		object := linkObject{exists: true, dir: info.IsDir()}
		for at := rel; at != "." && !object.hidden; at = path.Dir(at) {
			if object.hidden, err = hiddenAt(at); err != nil {
				return linkObject{}, err
			}
		}
		return object, nil
	}
}

// withHiddenAliases puts a cover over each alias at the place the walk would have, in walk order.
// A folder's cover hides all of it, so a mount or alias inside it goes, as the walk prunes it.
func withHiddenAliases(mounts []Mount, aliases []visibleEntry, cover func(visibleEntry) Mount) []Mount {
	if len(aliases) == 0 {
		return mounts
	}
	merged := make([]Mount, 0, len(mounts)+len(aliases))
	var hiddenDirs []string
	add := func(m Mount) {
		for _, dir := range hiddenDirs {
			if strings.HasPrefix(m.Target, dir+"/") {
				return
			}
		}
		merged = append(merged, m)
		if m.Kind == DirDecoy {
			hiddenDirs = append(hiddenDirs, m.Target)
		}
	}
	next := 0
	for _, alias := range aliases {
		for ; next < alias.at; next++ {
			add(mounts[next])
		}
		add(cover(alias))
	}
	for ; next < len(mounts); next++ {
		add(mounts[next])
	}
	return merged
}

// prepare is ComputeMounts for a launch. Hidden files a box could read under another letter
// case refuse it, unless its owner approved the paths or accepted the one-run override; then
// they come back to be named at launch.
//
// It walks the repository once and remembers what it hid (RememberHiddenFiles) before spelling
// expansion can refuse the launch, so a refused attempt still keeps identities already hidden.
func (a *mountAdmission) prepare(cfg *config.Config, repo, workdir string, shares *sessionShares, taskViews ...string) ([]Mount, []string, error) {
	root, err := identifyServiceCheckout(repo)
	if err != nil {
		return nil, nil, err
	}
	a.root = root
	defer func() { shares.recordApproved(repo, a.approved) }()
	mounts, err := a.walk(repo, workdir, true, func(hidden []Mount, shared, unreadable []string) (rememberedHidden, error) {
		shares.record(repo, shared)
		if err := RememberHiddenFiles(repo, workdir, hidden, unreadable...); err != nil {
			return nil, err
		}
		return loadHiddenFiles(repo), nil
	}, taskViews...)
	a.covers = slices.Clone(mounts)
	var uncovered *UncoveredSpellings
	if errors.As(err, &uncovered) {
		pending := UnapprovedCaseExposures(repo, uncovered.Paths)
		if cfg.AllowCaseExposedSecrets || len(pending) == 0 {
			a.uncovered = uncovered.Paths
			return mounts, uncovered.Paths, nil
		}
		return mounts, nil, &UncoveredSpellings{Paths: pending}
	}
	return mounts, nil, err
}

// Compare the frozen policy copies too. A change to an absent name
// need not change today's list of covers.
func (a *mountAdmission) samePolicies() bool {
	if len(a.policies) == 0 {
		return true
	}
	src, err := openRepositorySources(a.repo)
	if err != nil {
		return false
	}
	defer src.Close()
	i := 0
	for _, m := range a.covers {
		if m.Kind != Policy {
			continue
		}
		rel, err := filepath.Rel(a.repo, m.Source)
		if err != nil || i >= len(a.policies) {
			return false
		}
		data, executable, err := src.policySnapshot(rel)
		if err != nil {
			return false
		}
		info, err := os.Lstat(a.policies[i])
		if err != nil || !info.Mode().IsRegular() || (info.Mode()&0100 != 0) != executable {
			return false
		}
		snapshot, err := os.ReadFile(a.policies[i])
		if err != nil || !bytes.Equal(snapshot, data) {
			return false
		}
		i++
	}
	return i == len(a.policies)
}

func (a *mountAdmission) revalidate(ctx context.Context, cfg *config.Config) error {
	if a == nil {
		return nil
	}
	if err := a.root.check(a.repo); err != nil {
		return err
	}
	current := mountAdmission{shares: a.shares, private: a.private}
	var before rememberedHidden
	var record hiddenFilesRecord
	covers, err := current.walk(a.repo, a.workdir, true, func(hidden []Mount, _, unreadable []string) (rememberedHidden, error) {
		before = loadHiddenFiles(a.repo)
		var err error
		record, err = plannedHiddenFiles(a.repo, a.workdir, hidden, before, unreadable)
		return record.origins(a.repo), err
	}, a.views...)
	var uncovered *UncoveredSpellings
	if errors.As(err, &uncovered) {
		current.uncovered = uncovered.Paths
		if cfg.AllowCaseExposedSecrets || len(UnapprovedCaseExposures(a.repo, uncovered.Paths)) == 0 {
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("recheck checkout file protection: %w", err)
	}
	changed := errors.New("checkout file protection changed during setup. Start the box again")
	same := slices.EqualFunc(a.covers, covers, func(x, y Mount) bool {
		return x.Kind == y.Kind && x.Target == y.Target && x.Source == y.Source && x.RO == y.RO && x.Sum == y.Sum && slices.Equal(x.Spellings, y.Spellings)
	})
	if a.git != current.git || !a.sameHooks() {
		return changed
	}
	if !same || !a.config.current(a.repo) || a.pointer != current.pointer || !slices.Equal(a.shared, current.shared) || !slices.Equal(a.rules, current.rules) ||
		!slices.Equal(a.uncovered, current.uncovered) || !a.samePolicies() {
		return changed
	}
	return withHiddenFilesLock(ctx, a.repo, func() error {
		if err := a.root.check(a.repo); err != nil {
			return err
		}
		if !slices.Equal(a.shared, a.shares.forRoot(a.repo)) || !maps.Equal(before, loadHiddenFiles(a.repo)) {
			return changed
		}
		if maps.Equal(before, record.origins(a.repo)) {
			return nil
		}
		return writeHiddenFiles(a.repo, record)
	})
}

// isCoopignore reports whether path is its folder's .coopignore as the secret decider reads it: that
// exact name, or another spelling that names the same file, such as .COOPIGNORE on a case-insensitive
// Mac disk. Matching the spelling alone left such a file writable in the box, where a box could
// weaken the rules the next launch reads.
func isCoopignore(path string) bool {
	name := filepath.Base(path)
	if name == CoopIgnoreFile {
		return true
	}
	if !IsCoopignoreName(name) {
		return false
	}
	spelled, err := os.Lstat(path)
	if err != nil {
		return false
	}
	read, err := os.Lstat(filepath.Join(filepath.Dir(path), CoopIgnoreFile))
	return err == nil && os.SameFile(spelled, read)
}

// ShadowCount is the number of secret paths shadowed.
func ShadowCount(mounts []Mount) int {
	n := 0
	for _, m := range mounts {
		if m.Kind == Decoy || m.Kind == DirDecoy {
			n++
		}
	}
	return n
}

// RenderMounts turns a mount plan into container-runtime arguments. decoyFile and decoyDir
// are the shared empty read-only file and directory used to shadow secret files and dirs.
func RenderMounts(mounts []Mount, decoyFile, decoyDir string) []string {
	var args []string
	for _, m := range mounts {
		switch m.Kind {
		case Bind, Private: // a host path, or a private folder's volume by name
			spec := m.Source + ":" + m.Target
			if m.RO {
				spec += ":ro"
			}
			args = append(args, "-v", spec)
		case DirDecoy:
			// A read-only empty-dir bind, not --tmpfs: as a -v mount it sorts with the
			// repo bind by destination, so the repo bind can't re-cover it.
			args = append(args, "-v", decoyDir+":"+m.Target+":ro")
		case Decoy:
			for _, target := range m.targets() {
				args = append(args, "-v", decoyFile+":"+target+":ro")
			}
		case Policy:
			for _, target := range m.targets() {
				args = append(args, "-v", m.Source+":"+target+":ro")
			}
		}
	}
	return args
}

// targets is m's Target followed by the paths of its other spellings.
func (m Mount) targets() []string {
	targets := []string{m.Target}
	dir := path.Dir(m.Target)
	for _, spelling := range m.Spellings {
		targets = append(targets, path.Join(dir, spelling))
	}
	return targets
}

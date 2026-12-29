package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/secretname"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A private copy omits hidden objects before populating the workspace.
// Its host source is never the tree mounted into the box.
func captureSourceSnapshot(ctx context.Context, root string, profile fsfilter.Profile, taskViews ...string) (*filesystemSnapshot, error) {
	return snapshotScope{sourceOnly: true}.remembered(ctx, root, profile, nil, taskViews...)
}

func (scope snapshotScope) remembered(ctx context.Context, root string, profile fsfilter.Profile, grants []string, taskViews ...string) (snapshot *filesystemSnapshot, err error) {
	return scope.rememberChecked(ctx, root, profile, grants, nil, taskViews...)
}

func (scope snapshotScope) rememberChecked(ctx context.Context, root string, profile fsfilter.Profile, grants []string, prior *filesystemSnapshot, taskViews ...string) (snapshot *filesystemSnapshot, err error) {
	// Compare the actual new policy before saving it. Carrying over
	// old inode flags here could mask a withdrawal during the copy.
	if prior != nil {
		if prior.root != root || prior.policy.Profile != profile || !slices.Equal(prior.taskViews, taskViews) || !prior.sourceOnly || !scope.sourceOnly {
			return nil, admissionChange("")
		}
	}
	err = withHiddenFilesLock(ctx, root, func() error {
		var captureErr error
		scope.gateCheckout = gateCheckoutForRoot(ctx, root)
		parent, _ := ctx.Value(isolatedServiceParentKey{}).(gateMountScope)
		scope.shares = parent.shares
		if scope.gateCheckout != nil {
			scope.shares = scope.gateCheckout.shares
		} else if plans := shadowPlansFrom(ctx); plans != nil && plans.view != nil && plans.view.workspace() == root {
			scope.shares = &plans.view.shares
		}
		snapshot, captureErr = scope.capture(root, profile, grants, nil, taskViews...)
		if captureErr != nil {
			return captureErr
		}
		if prior != nil {
			if err := prior.checkRecapture(snapshot); err != nil {
				return err
			}
		}
		return snapshot.remember()
	})
	return snapshot, err
}

func (s *filesystemSnapshot) protectedPaths() []string {
	return protectedPathsOf(s.policy)
}

// protectedPathsOf is every path a policy pins: its entries, its grants and their folders.
func protectedPathsOf(policy fsfilter.Policy) []string {
	wanted := map[string]bool{".": true}
	paths := slices.Clone(policy.Grants)
	for _, entry := range policy.Entries {
		paths = append(paths, entry.Path)
	}
	for _, name := range paths {
		for p := name; p != "."; p = path.Dir(p) {
			wanted[p] = true
		}
	}
	return sortedKeys(wanted)
}

// protectionDigestVersion names what digest covers. A change of it makes every kept service start
// again once, with the rules of the co:op that reuses it.
const protectionDigestVersion = 2

func (s *filesystemSnapshot) digest() (string, error) {
	type object struct {
		Path     string
		Dev, Ino uint64
		Mode     fs.FileMode
	}
	// The digest decides whether a kept service still has this launch's protection. The paths the
	// host runs things from, Git's own folder, the files its settings include, and Claude Code's
	// settings and hooks, count by their
	// names and rules and not by which file is behind a name: Git replaces .git/config on every
	// saved setting and an editor replaces settings.json on every save, and a database must not
	// restart each time. The service's rules deny those paths by name. A new name, such as a
	// script the settings name for the first time, is a rule a kept service lacks, so it restarts.
	//
	// What lies in a frozen folder is covered by the folder's rule and left out, so a new hook
	// file changes nothing.
	policy := s.policy
	var host []fsfilter.Entry
	frozen := map[string]bool{}
	policy.Entries = slices.DeleteFunc(slices.Clone(policy.Entries), func(entry fsfilter.Entry) bool {
		if !gitMetadataEntry(entry) && (entry.Flags&fsfilter.Secret != 0 || !s.hostFiles[s.objects[entry.Path].id]) {
			return false
		}
		host = append(host, entry)
		if entry.Flags&fsfilter.Frozen != 0 {
			frozen[entry.Path] = true
		}
		return true
	})
	// A name that is reserved and one that exists under the same rule are one rule to a service.
	host = append(host, policy.Reserved...)
	// Scratch worktrees come and go. Count frozen per-worktree state
	// and initialized modules, so reuse cannot miss a new outside checkout.
	host = slices.DeleteFunc(host, func(entry fsfilter.Entry) bool {
		for dir := path.Dir(entry.Path); dir != "."; dir = path.Dir(dir) {
			if frozen[dir] {
				return true
			}
		}
		return strings.HasPrefix(entry.Path, ".git/worktrees/") && !strings.Contains(entry.Path, "/modules/") && entry.Flags&fsfilter.Frozen == 0
	})
	slices.SortStableFunc(host, func(a, b fsfilter.Entry) int { return strings.Compare(a.Path, b.Path) })
	policy.Reserved = nil
	var objects []object
	for _, name := range protectedPathsOf(policy) {
		value := s.objects[name]
		objects = append(objects, object{name, value.id.dev, value.id.ino, value.mode})
	}
	data, err := json.Marshal(struct {
		Version int
		Root    string
		Policy  fsfilter.Policy
		Objects []object
		Host    []fsfilter.Entry
	}{protectionDigestVersion, s.root, policy, objects, host})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// The host inventory only groups aliases on the host. Guest inode keys are
// obtained separately from the loader's held descriptors, never translated.
type filesystemObject struct {
	id   fileIdentity
	mode fs.FileMode
}

type snapshotScope struct {
	shares       *checkShares
	gateCheckout *GateCheckout
	listings     *directoryListings
	sourceOnly   bool
	// live is one exchange of a running session. It checks every file again
	// before it moves, and the next one finds what its listing missed, so the
	// walk may catch up with a tree that moves. A copy, a baseline and a
	// publication are decided by one listing, and refuse such a tree.
	live             bool
	service          bool
	unmountedService bool
	// opened are the unreadable folders the owner approved for this service.
	opened []string
}

type filesystemSnapshot struct {
	snapshotScope
	linkTargets map[string]bool
	taskViews   []string
	shared      []string
	approved    []approvedFile // the standing approvals of tracked hidden files, which change no rule here
	root        string
	policy      fsfilter.Policy
	objects     map[string]filesystemObject
	protected   map[fileIdentity]uint32
	origins     rememberedHidden
	sorted      []string // lexical order for this source inventory only
	// hostFiles are the objects Claude Code protection labelled (claudeHostFiles), under any name,
	// claudePaths the names it labelled them by, and claudeUnread the settings commands it could
	// not read. claude is set when that protection applies to
	// this root at all, so also when every protected path is absent.
	hostFiles    map[fileIdentity]bool
	claudePaths  []string
	claudeUnread []string
	claude       bool
	// codexUnread are the commands in the Codex settings that could not be read.
	codexUnread []string
	// gitPaths are the paths among them that Git's settings on the host name, with what Git does
	// with each, and gitUnread what of those settings could not be read (hostfiles_git.go).
	gitPaths  []hostGitPath
	gitUnread []string
	// hookFolders are the hooks folders Git tracks nothing in. They are frozen here, and the box
	// gets a copy of each mounted over it (hookfolder.go).
	hookFolders []string
	// unreadable are the Git-ignored folders the box goes without because
	// co:op cannot read them, and unlinked the visible files with a hard link
	// that may be in one (unreadable_folders.go). apart are those the rules
	// deny for no other reason. No later launch remembers them.
	unreadable, unlinked []string
	apart                map[string]bool
}

// Count a hidden directory once, as the mount backend does, while including
// protected aliases outside it. Entries are sorted with parents before children.
func (s *filesystemSnapshot) secretCount() int {
	secret := map[string]bool{}
	count := 0
	for _, entry := range s.policy.Entries {
		if entry.Flags&fsfilter.Secret != 0 {
			secret[entry.Path] = true
			if !secret[path.Dir(entry.Path)] {
				count++
			}
		}
	}
	return count
}

// secretPaths are the paths the snapshot hides from the box, each hidden folder with all it holds.
func (s *filesystemSnapshot) secretPaths() map[string]bool {
	secret := map[string]bool{}
	for _, entry := range s.policy.Entries {
		if entry.Flags&fsfilter.Secret != 0 {
			secret[entry.Path] = true
		}
	}
	return secret
}

// capture uses the existing decider and walks even hidden
// directories: an already-existing hardlink outside a hidden directory must
// inherit its protection. A later trusted-host reclassification needs admission.
func (scope snapshotScope) capture(root string, profile fsfilter.Profile, grants []string, retained map[fileIdentity]uint32, taskViews ...string) (*filesystemSnapshot, error) {
	if gate := scope.gateCheckout; gate != nil {
		if root != gate.dir {
			return nil, errors.New("wrong root for the private checkout")
		}
		if err := gate.checkRoots(); err != nil {
			return nil, err
		}
	}
	s := &filesystemSnapshot{snapshotScope: scope, root: root, taskViews: slices.Clone(taskViews), policy: fsfilter.Policy{Profile: profile, Grants: slices.Clone(grants)}, objects: map[string]filesystemObject{}, protected: maps.Clone(retained), origins: rememberedHidden{}}
	before := loadHiddenFiles(root)
	if s.protected == nil {
		s.protected = map[fileIdentity]uint32{}
	}
	// Only a service can have made a folder unreadable in its private copy, so
	// it keeps the folder: an empty one would hide its own data. The copy never
	// had a hidden file of the project, so no link can lead to one either. The
	// service can write the copy's ignore rules, so the project's decide.
	own, rules := scope.service && scope.shares != nil && scope.shares.dir == root, root
	if own {
		rules = scope.shares.source
	}
	walk := inventoryCheckout
	if scope.live {
		walk = inventorySource
	}
	inventory, err := walk(root, scope.listings)
	if err != nil {
		return nil, err
	}
	inventory.gateCheckout, inventory.shares = scope.gateCheckout, scope.shares
	s.objects = inventory.objects
	if s.unreadable, err = skippedFolders(rules, inventory.unreadable); err != nil {
		return nil, err
	}
	flags, err := filesystemNamedFlags(root, inventory, before, profile, taskViews...)
	if err != nil {
		return nil, err
	}
	s.policy.Ignored = inventory.ignored.steps
	s.shared = inventory.shared
	if scope.sourceOnly {
		_, s.approved = scope.shares.approvedFor(root)
	}
	for _, rel := range inventory.paths {
		// Folder governs a path only. Retaining it by inode would carry
		// the old name's constraint to a different directory on a rescan.
		if f := flags[rel] &^ fsfilter.Folder; f != 0 {
			id := s.objects[rel].id
			s.protected[id] |= f
			if f&fsfilter.Secret != 0 && s.origins[id].path == "" {
				path := filepath.Join(root, rel)
				origin := hiddenOrigin{path: rel, proof: proofAt(id, path)}
				if prior, ok := before[id]; ok && (prior.proof == "" || prior.proof == origin.proof) {
					origin.path = prior.path
				}
				s.origins[id] = origin
			}
		}
	}
	for rel, object := range s.objects {
		if f := s.protected[object.id]; f != 0 {
			flags[rel] |= f
		}
	}
	if len(s.unreadable) != 0 && !scope.live { // a live save moves no file with a second name
		if !own {
			if s.unlinked, err = unaccountedLinks(root, inventory, flags); err != nil {
				return nil, err
			}
		}
		if !own && !scope.sourceOnly {
			s.apart = map[string]bool{}
			for _, rel := range s.unreadable {
				if slices.Contains(scope.opened, rel) {
					continue
				}
				if flags[rel]&fsfilter.Secret == 0 {
					// The runtime mounts an empty folder over it.
					flags[rel], s.apart[rel] = fsfilter.Secret|fsfilter.LocalFolder, true
				}
			}
			for _, rel := range s.unlinked {
				flags[rel] |= fsfilter.Secret
				s.apart[rel] = true
			}
		}
		// A folder may hold a file an earlier launch hid. A box can make the
		// folder readable again, so that file must not be forgotten now.
		found := map[fileIdentity]bool{}
		for _, object := range s.objects {
			found[object.id] = true
		}
		for id, origin := range before {
			if !found[id] {
				s.origins[id] = origin
			}
		}
	}
	if err := s.hiddenLinksStayHidden(inventory, flags); err != nil {
		return nil, err
	}
	// Grants are object authority. Policy files and directories cannot acquire it,
	// including when a requested grant aliases a protected policy file.
	for _, grant := range grants {
		object, ok := s.objects[grant]
		if !ok || object.mode != 0 || flags[grant]&fsfilter.ReadOnly != 0 {
			return nil, fmt.Errorf("ineligible filesystem read grant %q", grant)
		}
	}
	for rel, f := range flags {
		f = effectivePathFlags(f)
		if f != 0 && rel != "." {
			s.policy.Entries = append(s.policy.Entries, fsfilter.Entry{Path: rel, Flags: f})
		}
	}
	claude := claudeHostFiles(root, inventory, profile)
	s.policy.Reserved = claude.reservedEntries()
	s.hostFiles, s.claude, s.claudeUnread = map[fileIdentity]bool{}, claude.applies, claude.unread
	s.gitPaths, s.gitUnread, s.codexUnread = claude.git, claude.gitUnread, claude.codexUnread
	for rel := range claude.flags {
		s.hostFiles[s.objects[rel].id] = true
	}
	// Neither an app refresh nor a host Husky install should restart a service.
	for rel := range claude.privateFlags {
		s.hostFiles[s.objects[rel].id] = true
	}
	s.hookFolders = claude.hooks
	s.claudePaths = slices.Sorted(maps.Keys(claude.flags))
	slices.SortFunc(s.policy.Entries, func(a, b fsfilter.Entry) int { return strings.Compare(a.Path, b.Path) })
	slices.Sort(s.policy.Grants)
	if scope.sourceOnly {
		s.sorted = inventory.sorted
		err = s.policy.ValidateSource()
	} else {
		_, err = s.policy.Compile(1)
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Folder is a fallback when the path has no stronger rule. Use the same
// precedence during capture, alias reconciliation and fast revalidation.
func effectivePathFlags(flags uint32) uint32 {
	if flags == fsfilter.Folder {
		return flags
	}
	return flags &^ fsfilter.Folder
}

// Classify names in the same order as mount discovery. Identity collection is
// separate so final validation can reuse the already-pinned object authority.
func filesystemNamedFlags(root string, inventory *filesystemInventory, before rememberedHidden, profile fsfilter.Profile, taskViews ...string) (map[string]uint32, error) {
	flags := map[string]uint32{}
	suppressed := map[string]bool{}
	decide := shadowpath.NewInventoryDecider(root, slices.Values(inventory.paths), inventory.names)
	inventory.shared = inventory.shares.forRoot(root)
	ignored, err := ignoredHidden(root, inventory, profile, inventory.shared, taskViews...)
	if err != nil {
		return nil, err
	}
	inventory.ignored = ignored
	gitFlags := hostMetadata(root, inventory, profile)
	inventory.symlinks = inventory.symlinks[:0]
	for _, rel := range inventory.paths {
		object := inventory.objects[rel]
		if object.mode&fs.ModeSymlink != 0 {
			inventory.symlinks = append(inventory.symlinks, rel)
		}
		id := object.id
		directory := object.mode.IsDir()
		var f uint32
		if rel != "." {
			// Lexical order visits parents first; inherited directory protection therefore
			// includes every descendant without reinterpreting an allow pattern.
			parent, name := ".", rel
			if i := strings.LastIndexByte(rel, '/'); i >= 0 {
				parent, name = rel[:i], rel[i+1:]
			}
			f = flags[parent] & fsfilter.Secret
			skip := suppressed[parent] || directory && name == ".git"
			prior, remembered := before[id]
			moved := remembered && prior.path != rel && (prior.proof == "" || prior.proof == proofAt(id, filepath.Join(root, rel)))
			if !skip {
				switch {
				case object.mode.IsRegular() && IsCoopignoreName(name) && isCoopignore(filepath.Join(root, rel)):
					f |= fsfilter.ReadOnly
				default:
					hidden, err := decide(rel)
					if err != nil {
						return nil, err
					}
					// ignoredHidden exempts the task tree unconditionally. Its
					// own policy, secret names, user rules and aliases still apply.
					if hidden || foldedSecretName(name, profile) {
						f |= fsfilter.Secret
					} else if !strings.HasPrefix(rel, ".agent/tasks/") && ignored.private(rel, directory, profile) {
						if directory && !moved && f&fsfilter.Secret == 0 {
							f |= fsfilter.LocalFolder
						}
						f |= fsfilter.Secret
					}
				}
			}
			// Mount discovery skips .git and hidden descendants, but a remembered
			// object remains secret at an existing alias in either location.
			if moved {
				f |= fsfilter.Secret
			}
			if directory {
				suppressed[rel] = skip || f&fsfilter.Secret != 0
			}
			f = effectivePathFlags(f | gitFlags[rel])
		}
		if f != 0 {
			flags[rel] = f
		}
	}
	return flags, nil
}

// foldedSecretName reports a name the built-in list matches only as the volume spells it: APFS opens
// x.tfvarſ for x.tfvars and .htpaßwd for .htpasswd, and the filter folds names the same way
// (name_key in filter.c). The decider lowercases, which gives the same answer for an ASCII name.
func foldedSecretName(name string, profile fsfilter.Profile) bool {
	return (profile.Fold || profile.Normalize) && strings.ContainsFunc(name, func(r rune) bool { return r >= 0x80 }) &&
		secretname.Hidden(fsfilter.NormalizeName(name, profile))
}

// The host follows a link when it saves a file under the link's name, so a hidden link to a file the
// box reads would hand the box what the host saves. The filter refuses such a link when the box makes
// one (secret_target in filter.c). A link made before the launch, by hand or by a box under mount
// protection, is refused here: a hidden link must lead to what this launch hides,
// or to a name the filter would let the box link to.
func (s *filesystemSnapshot) hiddenLinksStayHidden(inventory *filesystemInventory, flags map[string]uint32) error {
	root, profile := s.root, s.policy.Profile
	objects := inventory.objects
	var links []string
	for _, rel := range inventory.symlinks {
		if flags[rel]&fsfilter.Secret != 0 {
			links = append(links, rel)
		}
	}
	var source *sourceLinks
	if (s.sourceOnly || s.service) && len(links) > 0 {
		source = &sourceLinks{hostFileTree: hostFileTree{root: root, inventory: inventory, profile: profile, children: map[string]map[string]string{}}}
		if s.service {
			source.folders = flags
		} else {
			s.linkTargets = map[string]bool{}
			source.targets = s.linkTargets
		}
	}
	links = inventory.ignored.linksToCheck(root, links, profile, func(name string) bool { return flags[name]&fsfilter.Secret != 0 }, source)
	return refuseExposedLinks(root, links, func(rel string) (linkObject, error) {
		object, ok := objects[rel]
		return linkObject{exists: ok, dir: object.mode.IsDir(), hidden: flags[rel]&fsfilter.Secret != 0}, nil
	})
}

// linkObject is what the link judgement needs to know about a path inside the root: whether it
// exists, whether it is a real folder rather than a link to one, and whether this launch hides it.
type linkObject struct{ exists, dir, hidden bool }

// refuseExposedLinks refuses the launch when a hidden link among links leads to a path that is not
// hidden. Both protections share it: eBPF looks paths up in its capture, mounts on the disk.
func refuseExposedLinks(root string, links []string, lookup func(rel string) (linkObject, error)) error {
	var exposed []string
	var example string
	for _, rel := range links {
		target, err := os.Readlink(filepath.Join(root, rel))
		if err != nil {
			return err
		}
		if secretLinkTarget(target) {
			continue
		}
		hidden, err := hiddenLinkTarget(rel, target, lookup)
		if err != nil {
			return err
		}
		if !hidden {
			name, to := ui.SafeInline(rel), ui.SafeInline(target)
			exposed = append(exposed, name+" is a link to "+to+".")
			if example == "" {
				example = "A file the host saves as " + name + " would be written to " + to + "."
			}
		}
	}
	if len(exposed) == 0 {
		return nil
	}
	if more := len(exposed) - maxExposedLinks; more > 0 {
		exposed = append(exposed[:maxExposedLinks], fmt.Sprintf("And %d more.", more))
	}
	return ui.CommandFailed("A hidden link leads to a path that is not hidden", strings.Join(append(exposed, example), "\n"),
		[2]string{"", "Replace each link with the file it leads to."},
		[2]string{"", "To share a file between Git worktrees, keep it in the folder above them and link to it there, such as ../.env."},
		[2]string{"", "If the target is a secret, list it in .coopignore."})
}

// maxExposedLinks bounds the refusal: a tree an earlier box filled with links still gets a readable message.
const maxExposedLinks = 20

// secretLinkTarget is secret_target in filter.c: a target of fewer than 255 ASCII bytes, with only .
// and .. folders before its last name, and that name on the built-in list.
func secretLinkTarget(target string) bool {
	if target == "" || len(target) >= 255 || strings.ContainsFunc(target, func(r rune) bool { return r >= 0x80 }) {
		return false
	}
	parts := strings.Split(target, "/")
	for _, folder := range parts[:len(parts)-1] {
		if folder != "." && folder != ".." {
			return false
		}
	}
	return secretname.Hidden(parts[len(parts)-1])
}

// hiddenLinkTarget reports whether a relative link leads, through real folders inside the root, to a
// file or folder this launch hides, or to a missing name in a hidden folder. A host save through it
// lands on a hidden object or in a hidden folder, and the box can neither move nor remove the
// folders above a hidden object.
func hiddenLinkTarget(rel, target string, lookup func(rel string) (linkObject, error)) (bool, error) {
	parts := strings.Split(target, "/")
	dir := path.Dir(rel)
	for len(parts) > 1 && (parts[0] == "." || parts[0] == "..") {
		if parts[0] == ".." {
			if dir == "." {
				return false, nil
			}
			dir = path.Dir(dir)
		}
		parts = parts[1:]
	}
	for i, name := range parts {
		if name == "" || name == "." || name == ".." {
			return false, nil
		}
		if i == len(parts)-1 {
			break
		}
		dir = path.Join(dir, name)
		if object, err := lookup(dir); err != nil || !object.dir {
			return false, err
		}
	}
	object, err := lookup(path.Join(dir, parts[len(parts)-1]))
	if err != nil || object.exists {
		return object.hidden, err
	}
	object, err = lookup(dir)
	return object.hidden, err
}

// A different protected path set or object requires a completely new capture.
// An empty name means the set of paths changed.
type admissionChange string

func (name admissionChange) Error() string {
	if name == "" {
		return "protected filesystem paths changed during admission; retry the launch"
	}
	return fmt.Sprintf("protected filesystem object %q changed during admission; retry the launch", string(name))
}

// Revalidate before the first workload instruction. Public content edits are
// irrelevant, but root/ancestor replacement, policy changes, new secrets and
// changing alias or grant identities require a new admission.
func (s *filesystemSnapshot) revalidate() error {
	if s.gateCheckout != nil {
		if err := s.gateCheckout.checkRoots(); err != nil {
			return err
		}
	}
	// Only the qualified APFS backend permits this optimization. In particular,
	// Linux leaf bind mounts need a device check on every leaf.
	// Neither does a folder nobody can list: its links need a full count.
	if s.sourceOnly || len(s.unreadable) != 0 || !filesystemProfileCandidate(s.root) || !maps.Equal(loadHiddenFiles(s.root), s.origins) {
		return s.revalidateFull()
	}
	inventory, err := inventoryFilesystem(s.root, false, nil)
	if err != nil {
		return err
	}
	for _, rel := range s.protectedPaths() {
		info, err := os.Lstat(filepath.Join(s.root, rel))
		if err != nil {
			return err
		}
		id, ok := identityOf(info)
		object := filesystemObject{id: id, mode: info.Mode().Type()}
		listed, present := inventory.objects[rel]
		if !ok || !present || object != s.objects[rel] || listed.mode != object.mode {
			return admissionChange(rel)
		}
		inventory.objects[rel] = object
	}
	inventory.gateCheckout, inventory.shares = s.gateCheckout, s.shares
	flags, err := filesystemNamedFlags(s.root, inventory, s.origins, s.policy.Profile, s.taskViews...)
	if err != nil {
		return err
	}
	expected := make(map[string]uint32, len(s.policy.Entries))
	for _, entry := range s.policy.Entries {
		expected[entry.Path] = entry.Flags
	}
	for rel, flag := range flags {
		if effectivePathFlags(flag|expected[rel]) != expected[rel] {
			return admissionChange("")
		}
	}
	// A Git folder made since the capture, such as a new linked worktree, has paths to reserve, and
	// so does a .claude folder made or removed since.
	if reserved := claudeHostFiles(s.root, inventory, s.policy.Profile).reservedEntries(); !slices.Equal(reserved, s.policy.Reserved) || !slices.Equal(inventory.ignored.steps, s.policy.Ignored) {
		return admissionChange("")
	}
	// A private tool link can resolve somewhere else without changing
	// the link's own identity or the hidden folder's rules.
	if err := s.hiddenLinksStayHidden(inventory, expected); err != nil {
		return err
	}
	// Another admission can remember a newly classified inode while this walk
	// runs. Only a full identity census can find its ordinary-looking aliases.
	if !maps.Equal(loadHiddenFiles(s.root), s.origins) {
		return s.revalidateFull()
	}
	return nil
}

func (s *filesystemSnapshot) revalidateFull() error {
	next, err := s.capture(s.root, s.policy.Profile, s.policy.Grants, s.protected, s.taskViews...)
	if err != nil {
		return err
	}
	return s.checkRecapture(next)
}

func (s *filesystemSnapshot) checkRecapture(next *filesystemSnapshot) error {
	if !maps.Equal(s.linkTargets, next.linkTargets) || !slices.Equal(s.policy.Entries, next.policy.Entries) || !slices.Equal(s.policy.Reserved, next.policy.Reserved) || !slices.Equal(s.policy.Ignored, next.policy.Ignored) {
		return admissionChange("")
	}
	for _, p := range s.protectedPaths() {
		if s.objects[p] != next.objects[p] {
			if strings.HasPrefix(p, desktopBrief+"/") && s.objects[p].mode.IsRegular() && next.objects[p].mode.IsRegular() && s.objects[p].id != next.objects[p].id {
				return ErrDesktopBriefChanged
			}
			return admissionChange(p)
		}
	}
	return nil
}

func (s *filesystemSnapshot) remember() error {
	record := hiddenFilesRecord{Version: hiddenFilesVersion}
	seen := map[fileIdentity]bool{}
	for _, entry := range s.policy.Entries {
		if entry.Flags&fsfilter.Secret == 0 || s.apart[entry.Path] {
			continue
		}
		id := s.objects[entry.Path].id
		if seen[id] {
			continue
		}
		origin := s.origins[id]
		if origin.path == "" {
			return errors.New("protected filesystem object lost its policy origin")
		}
		seen[id] = true
		record.Files = append(record.Files, hiddenFile{Dev: id.dev, Ino: id.ino, Path: origin.path, Proof: origin.proof})
	}
	if len(s.unreadable) != 0 {
		for id, origin := range s.origins {
			if !seen[id] {
				record.Files = append(record.Files, hiddenFile{Dev: id.dev, Ino: id.ino, Path: origin.path, Proof: origin.proof})
			}
		}
	}
	// Persist captured identities, not a fresh stat of paths the host may have
	// atomically replaced. An alias must retain its original policy-hidden path.
	return writeHiddenFiles(s.root, record)
}

// maxHiddenFileCovers bounds the empty files one eBPF launch adds: about 0.2 s of start time, measured
// on a Mac. Past it, or past the command line's budget, a hidden file is still denied by eBPF, which is
// the protection. A cover only lets a tool that opens the file see it empty.
const maxHiddenFileCovers = 1000

// withHiddenFileCovers adds an empty read-only file over each hidden file an admission captured, to the
// binds it was given. eBPF stays the boundary, so one mount per real name is enough: it already denies
// other spellings, hidden directories and files created later. Each root is mounted at the bind whose
// source it is; a root with no bind has nothing to cover. In a repository only a file Git ignores gets
// one: under a cover a tracked or new file would read as empty, and an agent's git add -A would commit
// that.
//
// A folder co:op cannot read gets an empty folder too, before any limit: a box whose user may read
// it must find nothing there.
func (a *filesystemAdmission) withHiddenFileCovers(mounts []Mount) []Mount {
	targets := map[string]string{}
	for _, m := range mounts {
		if m.Kind == Bind {
			targets[m.Source] = m.Target
		}
	}
	covers, bytes := 0, 0
	for _, snapshot := range a.snapshots {
		target, bound := targets[snapshot.root]
		if !bound {
			continue
		}
		for _, folder := range snapshot.emptyFolders() {
			mounts = append(mounts, Mount{Kind: DirDecoy, Target: path.Join(target, folder), RO: true})
		}
		var candidates []string
		secret := map[string]bool{}
		for _, entry := range snapshot.policy.Entries { // sorted with parents first
			if entry.Flags&fsfilter.Secret == 0 {
				continue
			}
			secret[entry.Path] = true
			object, known := snapshot.objects[entry.Path]
			if !known || !object.mode.IsRegular() || secret[path.Dir(entry.Path)] || strings.Contains(entry.Path, ":") {
				continue // a hidden directory stays denied, with everything inside it; -v cannot name a ":"
			}
			cover := path.Join(target, entry.Path)
			bytes += len(cover) + coverOverhead
			if covers+len(candidates) >= maxHiddenFileCovers || bytes > maxCoverBytes {
				break
			}
			candidates = append(candidates, entry.Path)
		}
		for _, name := range coverableFiles(snapshot.root, candidates) {
			mounts = append(mounts, Mount{Kind: Decoy, Target: path.Join(target, name), RO: true})
			covers++
		}
	}
	return mounts
}

// emptyFolders are the unreadable folders to mount an empty one over. The kernel rules deny all of a
// folder hidden for another reason, also the look the runtime needs to mount there.
func (s *filesystemSnapshot) emptyFolders() []string {
	return slices.DeleteFunc(slices.Clone(s.unreadable), func(folder string) bool {
		return !s.apart[folder] || strings.Contains(folder, ":") // as for a file
	})
}

// coverableFiles is the part of names a cover can sit on: all of them in a folder without Git, and in
// a repository those Git ignores. A list that cannot be read covers nothing: eBPF denies them anyway.
func coverableFiles(root string, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(root, ".git")); errors.Is(err, os.ErrNotExist) {
		return names
	}
	args := []string{"ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--"}
	for _, name := range names {
		args = append(args, ":(literal)"+name)
	}
	out, err := forkspace.GitOutput(root, args...)
	if err != nil {
		return nil
	}
	ignored := map[string]bool{}
	for _, name := range strings.Split(out, "\x00") {
		ignored[name] = true
	}
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !ignored[name] })
}

// Git on the host runs commands that the repository's own Git folder names: core.fsmonitor,
// core.pager, core.sshCommand, an alias, a filter, a merge driver or a credential helper in config,
// and every file in hooks. None of it shows in git diff or git status, so a box that could write
// there would run a command on the host the next time anyone ran plain Git in the project. The box
// therefore reads these paths and never changes them. Its own Git needs none of them: commits,
// rebases, fetches and pushes write objects, refs, the index and logs, and co:op gives the box its
// hooks and settings in the box's home.
//
// config.worktree overrides config once extensions.worktreeConfig is set, and commondir sends Git to
// another folder for config and hooks; Git honors a commondir in any Git folder, the main one
// included. info holds attributes, which name the filters and merge drivers that run, and exclude,
// which hides a file from git status. remotes and branches are where Git before 1.5 kept a remote's
// address, and fetch still reads them for a remote that config does not have.
var (
	gitMetadataFiles   = []string{"config", "config.worktree", "commondir"}
	gitMetadataFolders = []string{"hooks", "info", "remotes", "branches"}
	// What makes a folder under modules a submodule's Git folder. The box cannot rename or remove
	// either one there, so it cannot hide that folder from the next launch.
	gitFolderMarks = []string{"objects", "refs"}
	// Keep the registration and unfinished work together. Git gc takes
	// HEAD.lock and expires reflogs across *all* worktrees, even when
	// run in the main checkout, so the whole directory cannot be frozen.
	outsideWorktreeState = []string{
		"gitdir", "HEAD", "index", "ORIG_HEAD", "AUTO_MERGE", "SQUASH_MSG",
		"rebase-merge", "rebase-apply", "REBASE_HEAD", "sequencer",
		"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "MERGE_AUTOSTASH",
		"CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_START", "BISECT_LOG",
		"BISECT_EXPECTED_REV", "BISECT_NAMES", "BISECT_TERMS", "BISECT_ANCESTORS_OK",
	}
)

// gitMetadata classifies the project's own Git folder and the Git folders in it: one per submodule
// under modules, and one per linked worktree under worktrees, which shares the main folder's hooks
// and info. It records existing and reserved names outside the host-file proposals. A
// repository nested elsewhere in the project is left alone: host Git reads one only from inside it
// or through an index entry, and a box makes and removes such repositories as scratch work.
//
// A path that is a link is protected as the link. What it points at, and the files that config
// itself includes (include.path), are protected in hostfiles_git.go. The folder core.hooksPath
// names is frozen when Git tracks nothing in it, and the box gets a copy (hookfolder.go).
func (r *claudeRules) gitMetadata(t *hostFileTree) {
	inventory := t.inventory
	flags := r.privateFlags
	root, exists := inventory.objects[".git"]
	if !exists {
		return
	}
	// A project that is a linked worktree or a submodule names its Git folder in a .git file, which
	// the box could point at a folder of its own.
	if !root.mode.IsDir() {
		flags[".git"] = fsfilter.ReadOnly
		return
	}
	// A disposable gate has its own index, refs and settings. Git must
	// be able to rewrite config.worktree and info/sparse-checkout together,
	// and refresh core.worktree on an already initialized submodule.
	files, dirs := gitMetadataFiles, gitMetadataFolders
	if inventory.gateCheckout != nil {
		files = []string{"commondir"}
		dirs = []string{"hooks", "remotes", "branches"}
	}
	const main, worktree, outside = 1, 2, 3
	folders := map[string]int{".git": main}
	order := []string{".git"}
	frozen := map[string]bool{}
	modules := map[string]bool{}
	isDir := func(rel string) bool {
		// The zero mode is a regular file, so a missing path has to be asked for by presence.
		object, exists := inventory.objects[rel]
		return exists && object.mode.IsDir()
	}
	for _, rel := range inventory.paths {
		if !strings.HasPrefix(rel, ".git/") {
			continue
		}
		parent, name := path.Dir(rel), path.Base(rel)
		kind := folders[parent]
		switch {
		case frozen[parent]:
			// Each file in a frozen folder is labelled too, so a hard link to it that already
			// exists elsewhere in the project is no way to write it.
			flags[rel] = fsfilter.Frozen
		case kind == outside && slices.Contains(outsideWorktreeState, name):
			flags[rel] = fsfilter.Frozen
		// A private linked checkout has no host registration. Native
		// worktree removal unlinks its commondir along with the index.
		case kind == worktree && inventory.gateCheckout != nil && name == "commondir":
			continue
		case kind != 0 && slices.Contains(files, name):
			flags[rel] = fsfilter.ReadOnly
		case kind == main && slices.Contains(dirs, name):
			flags[rel] = fsfilter.Frozen
		case kind == main && parent != ".git" && slices.Contains(gitFolderMarks, name):
			flags[rel] = fsfilter.ReadOnly
		}
		if !isDir(rel) {
			continue
		}
		frozen[rel] = flags[rel] == fsfilter.Frozen
		if modules[parent] || name == "modules" && kind != 0 {
			modules[rel] = true
		}
		switch {
		case path.Base(parent) == "worktrees" && folders[path.Dir(parent)] == main:
			folders[rel] = worktree
			if inventory.gateCheckout == nil && t.outsideWorktree(rel) {
				folders[rel] = outside
			}
			order = append(order, rel)
		case modules[parent] && !frozen[rel] && isDir(rel+"/objects") && isDir(rel+"/refs"):
			folders[rel] = main
			order = append(order, rel)
		}
	}

	reserve := func(folder string, names []string, flag uint32) {
		for _, name := range names {
			if _, exists := inventory.objects[folder+"/"+name]; !exists {
				r.reserveName(folder+"/"+name, flag)
			}
		}
	}
	for _, folder := range order {
		if folders[folder] == worktree && inventory.gateCheckout != nil {
			continue
		}
		reserve(folder, files, fsfilter.ReadOnly)
		if rel := folder + "/commondir"; inventory.objects[rel].mode&os.ModeSymlink != 0 {
			r.privateGitFile(t, rel)
		}
		if folders[folder] == outside {
			reserve(folder, outsideWorktreeState, fsfilter.Frozen)
		}
		if folders[folder] == main {
			reserve(folder, dirs, fsfilter.Frozen)
			if inventory.gateCheckout != nil {
				for _, name := range []string{"attributes", "exclude", "grafts"} {
					r.privateGitFile(t, folder+"/info/"+name)
				}
			}
			// Keep Git's object sources stable without freezing pack lists
			// and commit graphs, which ordinary maintenance updates in info.
			for _, name := range []string{"alternates", "http-alternates"} {
				r.privateGitFile(t, folder+"/objects/info/"+name)
			}
		}
	}
}

// An outside worktree shares the object database, but its HEAD,
// index and pending operations belong to a checkout the box cannot
// use. Read only the registration, never the external checkout.
func (t *hostFileTree) outsideWorktree(dir string) bool {
	name, exists := t.child(dir, "gitdir")
	if !exists {
		return false
	}
	file, ok := t.worktreePointer(name, "")
	if !ok || path.Base(file) != ".git" {
		return true
	}
	back, ok := t.worktreePointer(file, "gitdir: ")
	return !ok || back != dir
}

func (t *hostFileTree) worktreePointer(name, prefix string) (string, bool) {
	data, err := readSmallFile(t.root, name)
	if err != nil {
		return "", false
	}
	target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), prefix)
	if !ok || target == "" {
		return "", false
	}
	rel := path.Dir(name) + "/" + target
	if filepath.IsAbs(target) {
		rel, ok = checkoutSuffix(t.root, target)
		if !ok && strings.HasPrefix(t.root, "/private/") {
			// Git on macOS may have recorded /tmp for /private/tmp.
			// Only accept the alias if it really names this project.
			if suffix, inside := checkoutSuffix(strings.TrimPrefix(t.root, "/private"), target); inside {
				real, err := filepath.EvalSymlinks(strings.TrimPrefix(t.root, "/private"))
				rel, ok = suffix, err == nil && real == t.root
			}
		}
		if !ok {
			return "", false
		}
	}
	at := t.resolve(rel)
	return at.final, at.ok && len(at.links) == 0 && len(at.missing) == 0
}

// The contents of a store pointer are never settings proposals.
func (r *claudeRules) privateGitFile(t *hostFileTree, rel string) {
	flags := r.privateFlags
	at := t.resolve(rel)
	for _, link := range at.links {
		flags[link] |= fsfilter.ReadOnly
	}
	r.protectParents(at)
	switch {
	case at.blocked != "":
		flags[at.blocked] |= fsfilter.ReadOnly
	case !at.ok || at.final == "." && len(at.missing) == 0:
		return
	case len(at.missing) > 0:
		r.reserve(at, fsfilter.ReadOnly)
	default:
		flags[at.final] |= fsfilter.ReadOnly
	}
}

// gitMetadataEntry reports an entry that only Git metadata protection made. Nothing in a Git folder
// is hidden by its name, so what is left there without the secret flag is that metadata.
func gitMetadataEntry(entry fsfilter.Entry) bool {
	return entry.Flags&fsfilter.Secret == 0 && (entry.Path == ".git" || strings.HasPrefix(entry.Path, ".git/"))
}

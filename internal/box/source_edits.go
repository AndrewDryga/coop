package box

import (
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
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/hostsurface"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/safefile"
	"github.com/AndrewDryga/coop/internal/shadowpath"
	"golang.org/x/sys/unix"
)

// Ordinary saves travel between two real checkouts. Neither Git directory
// is a source of file bytes or permissions for the other side. Only the
// host's rules can qualify a path. The draft cannot grant access by adding
// an ignored file to its index or removing a policy file.
type sourcePolicy struct {
	profile         fsfilter.Profile
	hidden          ignoreMachine
	flags           map[string]uint32
	review, private map[string]bool
	linkTargets     map[string]bool
	defaults        map[string]uint32
	inputs          map[string][32]byte
	excludes        func(string) (bool, error)
	git             []hostGitPath
	// apart holds the folders co:op cannot read and the files that may be
	// linked into one. The digest leaves them out: neither changes a rule.
	apart map[string]bool
}

func sourceHooks(tree *hostFileTree, named gitTargets) gitTargets {
	var hooks gitTargets
	for _, dir := range append(named.hooks, hookFolderNames(tree.root)...) {
		if dir != "" {
			hooks.targets = append(hooks.targets, hostGitPath{Path: dir, Kind: hostsurface.GitHooksFolder})
		}
	}
	return hooks
}

func (s *filesystemSnapshot) orderedPaths() []string {
	if len(s.sorted) == len(s.objects) {
		return s.sorted
	}
	return slices.Sorted(maps.Keys(s.objects))
}

func sourceRules(s *filesystemSnapshot, private []string) (sourcePolicy, error) {
	p := sourcePolicy{linkTargets: s.linkTargets, profile: s.policy.Profile, git: s.gitPaths, flags: map[string]uint32{}, excludes: shadowpath.NewDecider(s.root)}
	p.review, p.private = map[string]bool{}, map[string]bool{}
	// Tracked hook folders are editable inside the private checkout.
	// Include them here even when mount policy needs no generated copy.
	paths := s.orderedPaths()
	inventory := &filesystemInventory{objects: s.objects, paths: paths, sorted: paths}
	tree := &hostFileTree{root: s.root, inventory: inventory, profile: p.profile, children: map[string]map[string]string{}}
	var inputs activationInputs
	named := readGitTargets(tree)
	rules := activationRules(tree, named, &inputs)
	if inputs.err != nil {
		return p, inputs.err
	}
	p.inputs = map[string][32]byte{}
	for at, data := range inputs.files {
		p.inputs[at] = sha256.Sum256(data)
	}
	for _, flags := range []map[string]uint32{rules.flags, rules.reserved} {
		for name, f := range flags {
			key := fsfilter.NormalizeName(name, p.profile)
			p.flags[key] |= f
			if f&(fsfilter.Frozen|fsfilter.ReadOnly) != 0 {
				p.review[key] = true
			}
		}
	}
	// The first skill in a directory adds implicit reservations for
	// other settings there. Only omit a default if nothing actually
	// occupies that name and no startup command already names it.
	p.defaults = map[string]uint32{}
	for name, flag := range rules.reserved {
		key := hostsurface.Key(name)
		if len(inputs.using[key]) != 0 {
			continue
		}
		dir, base := path.Split(key)
		switch path.Base(path.Clean(dir)) {
		case hostsurface.ClaudeDir:
			if slices.Contains(hostsurface.ClaudeSettingsFiles, base) || base == hostsurface.ClaudeHooksDir || base == hostFilesStaging {
				p.defaults[fsfilter.NormalizeName(name, p.profile)] = flag
			}
		case hostsurface.CodexDir:
			switch base {
			case hostsurface.CodexConfigFile, hostsurface.CodexHooksFile, hostsurface.CodexHooksDir, hostsurface.CodexRulesDir:
				p.defaults[fsfilter.NormalizeName(name, p.profile)] = flag
			}
		}
		if base == hostsurface.ClaudeMCPFile {
			p.defaults[fsfilter.NormalizeName(name, p.profile)] = flag
		}
	}
	for name := range rules.flags {
		delete(p.defaults, fsfilter.NormalizeName(name, p.profile))
	}
	hooks := sourceHooks(tree, named)
	for _, hook := range hooks.targets {
		key := fsfilter.NormalizeName(hook.Path, p.profile)
		p.flags[key] |= fsfilter.Frozen
		p.review[key] = true
	}
	p.git = append(slices.Clone(p.git), hooks.resolve(tree)...)
	p.hidden = ignoreMachine{steps: s.policy.Ignored, edges: map[[2]uint32]uint32{}}
	for _, step := range p.hidden.steps {
		p.hidden.edges[[2]uint32{step.From, step.Char}] = step.To
	}
	// Runtime reservations already enforce the same policy when a
	// previously absent root setting appears. Only skip defaults added
	// solely by discovering a new nested settings scope.
	for _, list := range [][]fsfilter.Entry{s.policy.Entries, s.policy.Reserved} {
		for _, e := range list {
			key := fsfilter.NormalizeName(e.Path, p.profile)
			delete(p.defaults, key)
			p.flags[key] |= e.Flags
		}
	}
	p.apart = map[string]bool{}
	for _, name := range slices.Concat(s.unreadable, s.unlinked) {
		p.apart[fsfilter.NormalizeName(name, p.profile)] = true
	}
	excluded := slices.Concat(private, identityMarkers)
	for _, name := range excluded {
		p.private[fsfilter.NormalizeName(name, p.profile)] = true
	}
	if cfg, _ := project.Load(s.root); cfg != nil {
		excluded = append(excluded, cfg.Box.Dockerfile, cfg.Box.Compose)
	}
	if review, err := project.LoadReview(s.root); err == nil {
		excluded = append(excluded, review.Compose)
	}
	for _, view := range s.taskViews {
		rel, err := filepath.Rel(s.root, view)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			return p, errors.New("invalid shared source task view")
		}
		excluded = append(excluded, rel)
		p.private[fsfilter.NormalizeName(rel, p.profile)] = true
	}
	for _, name := range excluded {
		if name != "" {
			key := fsfilter.NormalizeName(filepath.Clean(name), p.profile)
			p.flags[key] |= fsfilter.Frozen
			if !p.private[key] {
				p.review[key] = true
			}
		}
	}
	return p, nil
}

func (p sourcePolicy) allows(name string) bool { return p.eligible(name, false) }

// Review can authorize an identified startup input, never a hidden file,
// task, private mount or repository store.
func (p sourcePolicy) eligible(name string, review bool) bool {
	if !fs.ValidPath(name) || name == "." || !utf8.ValidString(name) || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	key := hostsurface.Key(name)
	input := false
	for rel := key; rel != "."; rel = path.Dir(rel) {
		if rel == "" || rel == "/" || rel == ".." {
			return false
		}
		switch path.Base(rel) {
		case ".git", ".coop":
			return false
		case ".coopignore", ".gitignore", ".gitmodules", ".gitattributes", ".mcp.json":
			input = true
		}
	}
	if strings.Contains("/"+key+"/", "/.agent/runs/") || strings.Contains("/"+key+"/", "/.agent/tmp/") || strings.Contains("/"+key+"/", "/.agent/tasks/") {
		return false
	}
	normalized := fsfilter.NormalizeName(name, p.profile)
	if normalized == "" || !fs.ValidPath(normalized) || p.linkTargets[normalized] {
		return false
	}
	for rel := normalized; rel != "."; rel = path.Dir(rel) {
		flags := p.flags[rel]
		if p.private[rel] || p.apart[rel] || flags&fsfilter.Secret != 0 {
			return false
		}
		input = input || p.review[rel]
		if !review && (flags&(fsfilter.Frozen|fsfilter.ReadOnly) != 0 || rel == normalized && flags != 0) {
			return false
		}
		if foldedSecretName(path.Base(rel), p.profile) {
			return false
		}
	}
	if p.hidden.private(name, false, p.profile) {
		return false
	}
	_, named := gitPathNamed(p.git, name)
	if review != (input || named || hostsurface.AutomaticOnSave(name)) {
		return false
	}
	hidden, err := p.excludes(name)
	return err == nil && !hidden
}

type sourceVersion struct {
	Sum  string
	Mode fs.FileMode
}

type saveRecord struct {
	Roots  [2][2]uint64
	Policy string
	Git    [2]string
	Index  [2]forkspace.SourceIndex
	Common map[string]sourceVersion
	// Never infer ownership from Common. An edit from the host can also
	// advance the last shared version.
	Original map[string]sourceVersion
	// The private copies of files that sync cannot read in the project, such
	// as one with another hard link, as they were made. See untouched.
	Unshared map[string]sourceVersion `json:",omitempty"`
	Outside  map[string]bool
	// The last version of a file received from the project folder, then the
	// ones the session's own saves made of it there. See ownersPart.
	Received map[string][]sourceVersion `json:",omitempty"`
	// Files the person committed without a part of their edit, while the
	// session's own commit has all of it.
	LeftOut  map[string]bool `json:",omitempty"`
	Replayed string          `json:",omitempty"` // see GateCheckout.ReplayedCommit
	Marked   []string        `json:",omitempty"` // see GateCheckout.MarkedFiles
	// The last name both checkouts list for a file or folder whose spelling
	// is no longer the one in Common. See sharedName.
	Respelled map[string]string `json:",omitempty"`
	// Folders a failed rename back left with a new name. See strand.
	Stranded map[string]strandedEntry `json:",omitempty"`
	Host     localGitBase
	Incoming *localPublication
	Follow   *sessionFollow `json:",omitempty"`
}

type sourceEdits struct {
	service *serviceSources
	editor  bool
	// Set on the previous baseline when the next one starts behind the
	// project: a protected file the project changed may differ too.
	following   bool
	replayedNow bool // this process undid the Replayed commit
	listings    directoryListings
	bases       editorBases
	nested      atomic.Bool
	saveRecord
	roots          [2]*os.File
	stage          *os.File
	authority      sourcePolicy
	openPolicy     string // Current identity even while a pre-upgrade journal holds Policy.
	first          sourceCensus
	conflicts      map[string]bool
	pending        map[string]bool
	folded         map[string]string // sharedName's index of Common, built on demand
	foldedTwice    bool              // two shared names have one key in folded
	respelled      bool              // Respelled has a change to save
	keptFolders    map[string]keptFolder
	held           heldFiles
	skipped        skippedSource
	kept           skippedSource // folders a service closed in its own copy
	views, private []string
	withheld       *forkspace.WithheldLFS // nil for a folder without Git
	waiting        waitingFiles
}

func (e *sourceEdits) close() {
	e.listings = directoryListings{}
	for _, r := range e.roots {
		if r != nil {
			r.Close()
		}
	}
	if e.stage != nil {
		e.stage.Close()
	}
}

func (e *sourceEdits) save() error {
	e.folded = nil // every change to Common ends here
	maps.DeleteFunc(e.Unshared, func(name string, _ sourceVersion) bool { return e.Common[name].Sum != "" })
	e.skipped.mu.Lock()
	e.Stranded = maps.Clone(e.skipped.stranded)
	e.skipped.mu.Unlock()
	stored := storedSaves{saveRecord: e.saveRecord, Version: savesVersion, Changed: map[string]sourceVersion{}}
	for name, original := range e.Original {
		if common, found := e.Common[name]; !found || common != original {
			stored.Changed[name] = original
		}
	}
	for name := range e.Common {
		if _, found := e.Original[name]; !found {
			stored.Added = append(stored.Added, name)
		}
	}
	slices.Sort(stored.Added)
	body, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if len(body) > sourceRecordLimit {
		// Never write a record that a later resume would refuse.
		return fmt.Errorf("the project's file list is over %d MiB, too large for a private checkout; list generated folders under box.private in .agent/project.yaml", sourceRecordLimit>>20)
	}
	return config.WriteFileAtomicMode(filepath.Join(e.stage.Name(), "common.json"), body, 0600)
}

var errSharingChanged = errors.New("the project or sharing rules changed, keeping both working copies")

// sourceRecordLimit holds a record of the million files one inventory may
// list, with room for long paths. Only the host writes this file.
const sourceRecordLimit = 512 << 20

const savesVersion = 2

// storedSaves is common.json. Nearly every file keeps the content its session
// began with, so Changed lists only the originals that differ from Common.
// Records from before Version list them all in Original, and those with
// Compact list the changed ones there. A co:op that knows no Version refuses
// a record without Original. It must never take a part of the list for all.
type storedSaves struct {
	saveRecord
	Version  int                      `json:",omitempty"`
	Original map[string]sourceVersion `json:",omitempty"`
	Changed  map[string]sourceVersion `json:",omitempty"`
	Compact  bool                     `json:",omitempty"`
	Added    []string                 `json:",omitempty"` // in Common, with no original
}

func readSaveRecord(stage string) (saveRecord, error) {
	var stored storedSaves
	at := filepath.Join(stage, "common.json")
	body, err := forkspace.ReadRecord(at, "shared source history", sourceRecordLimit)
	if err != nil {
		return stored.saveRecord, err
	}
	if json.Unmarshal(body, &stored) != nil {
		return stored.saveRecord, errSharingChanged
	}
	if stored.Version != 0 && stored.Version != savesVersion {
		return stored.saveRecord, fmt.Errorf("the session's file list %s has version %d, and this co:op reads version %d", at, stored.Version, savesVersion)
	}
	saved := stored.saveRecord
	saved.Original = stored.Original
	if stored.Compact || stored.Version != 0 {
		saved.Original = maps.Clone(saved.Common)
		for _, name := range stored.Added {
			delete(saved.Original, name)
		}
		maps.Copy(saved.Original, stored.Original)
		maps.Copy(saved.Original, stored.Changed)
	}
	return saved, nil
}

type sourceDigestFormat int

const (
	withBriefFiles sourceDigestFormat = iota
	withHiddenChildren
	withGitUpkeep
	currentSourceDigest
)

func sourceAuthority(s *filesystemSnapshot, p sourcePolicy) string {
	return sourceDigest(s, p, currentSourceDigest)
}

func sourceDigest(s *filesystemSnapshot, p sourcePolicy, format sourceDigestFormat) string {
	// Starting a loop creates private telemetry between attempts.
	// This subtree is always excluded, including before it exists.
	flags := maps.Clone(p.flags)
	for name, flag := range flags {
		key := hostsurface.Key(name)
		folder := flag == fsfilter.Folder && (key == ".agent" || path.Base(key) == ".claude" || path.Base(key) == ".codex")
		// The GUI writes status and conversation files after connecting.
		// The entire brief stays frozen and excluded from source edits.
		// Keep the root, aliases and any additional restrictions in the digest.
		brief := format != withBriefFiles && (name == ".agent/tmp" && flag == fsfilter.Folder ||
			strings.HasPrefix(name, desktopBrief+"/") && flag == fsfilter.Frozen)
		// A log created under a hidden folder inherits its parent's rule.
		// Keep the boundary, stronger rules and aliases outside that tree.
		inherited := format >= withGitUpkeep && flag == fsfilter.Secret && p.flags[path.Dir(name)]&fsfilter.Secret != 0
		upkeep := format == currentSourceDigest && gitUpkeep(name) && flag&^(fsfilter.Frozen|fsfilter.ReadOnly) == 0
		if !p.private[name] && (folder || brief || inherited || upkeep || p.defaults[name] == flag) {
			delete(flags, name)
			continue
		}
		if strings.Contains("/"+key+"/", "/.agent/runs/") {
			delete(flags, name)
		}
	}
	inputs := []any{s.root, s.policy.Profile, s.policy.Ignored, flags, s.shared, p.git, s.taskViews}
	// Unaffected drafts must keep their original identity.
	if len(p.linkTargets) > 0 {
		inputs = append(inputs, p.linkTargets)
	}
	if len(s.approved) > 0 {
		inputs = append(inputs, s.approved)
	}
	body, _ := json.Marshal(inputs)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// gitUpkeep names what Git itself adds and removes in its folder: git gc writes info/refs and drops
// the registration of a deleted worktree, and git worktree adds one. No file in a Git folder is ever
// shared, so these say nothing about what the box may see.
func gitUpkeep(name string) bool {
	return strings.HasPrefix(name, ".git/worktrees/") || strings.HasPrefix(name, ".git/") && strings.HasSuffix(name, "/info/refs")
}

// The stage is a new host-only folder next to the draft, outside all box
// mounts. A crash before recording a successful exchange leaves equal
// files. Unequal changes on both sides always require reconciliation.
func openSourceBaseline(ctx context.Context, host, work, stage string, views, private []string, resume bool, previous *sourceEdits, folder bool, service *serviceSources, copied *filesystemSnapshot) (out *sourceEdits, err error) {
	e := &sourceEdits{service: service, views: slices.Clone(views), private: slices.Clone(private)}
	defer func() {
		if err != nil {
			e.close()
		}
	}()
	for i, dir := range []string{host, work} {
		e.roots[i], err = safefile.OpenRoot(dir)
		if err != nil {
			return nil, err
		}
		e.Roots[i], err = draftIdentity(e.roots[i])
		if err != nil {
			return nil, err
		}
	}
	if e.Roots[0] == e.Roots[1] {
		return nil, errors.New("working copy is the host checkout")
	}
	e.stage, err = safefile.OpenRoot(stage)
	if err != nil {
		return nil, err
	}
	if !folder {
		e.withheld, err = forkspace.OpenWithheldLFS(ctx, host)
		if err != nil {
			return nil, err
		}
	}
	// While the host is scanned, read the private copy or its saved baseline.
	var s *filesystemSnapshot
	var draft *filesystemInventory
	var saved saveRecord
	err = together(ctx, func() error {
		var err error
		scope := snapshotScope{sourceOnly: true}
		if copied != nil && copied.listings != nil {
			e.listings = *copied.listings
			scope.listings = &e.listings
		}
		s, err = scope.rememberChecked(ctx, host, ignoredProfile(host), nil, copied, views...)
		return err
	}, func() error {
		if !resume {
			var err error
			draft, err = filesystemObjects(work)
			return err
		}
		var err error
		saved, err = readSaveRecord(stage)
		if err != nil {
			return err
		}
		if saved.Roots != e.Roots || saved.Common == nil {
			return errSharingChanged
		}
		for at, s := range saved.Stranded {
			if !filepath.IsLocal(at) || s.Side < 0 || s.Side >= len(e.roots) || s.Was != filepath.Base(s.Was) || s.To != filepath.Base(s.To) {
				return errSharingChanged
			}
		}
		if saved.Host.Folder != folder || saved.Original == nil || saved.Outside == nil || saved.Host.Checkout == "" {
			return errors.New("worker draft has no publication baseline")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.authority, err = sourceRules(s, private)
	if err != nil {
		return nil, err
	}
	e.Policy = sourceAuthority(s, e.authority)
	e.openPolicy = e.Policy
	for _, folder := range s.unreadable {
		e.skipped.add(folder)
	}
	// The box has a volume of its own over a private folder.
	e.skipped.unlinked = outsideFolders(s.unlinked, private)
	if resume {
		// Match old journals exactly until any pending approval is resolved.
		if saved.Policy != e.Policy && !slices.ContainsFunc([]sourceDigestFormat{withGitUpkeep, withHiddenChildren, withBriefFiles}, func(format sourceDigestFormat) bool {
			return saved.Policy == sourceDigest(s, e.authority, format)
		}) {
			// Only a verified pending installation may change its own rules.
			// It must finish before the checkout can run another command.
			p, err := e.readPublication()
			if err != nil || !p.Authorized || p.Attempted == 0 || p.Policy != saved.Policy || p.OriginalBase != saved.Host.Head || p.Base.Checkout != saved.Host.Checkout || p.Base.Branch != saved.Host.Branch || p.verifyFiles(e, false) != nil || !p.sameInputs(e.authority) {
				return nil, errSharingChanged
			}
		}
		e.saveRecord = saved
		e.keepStranded(saved.Stranded)
		return e, nil
	}
	if previous != nil && previous.Roots == e.Roots {
		previous.skipped.mu.Lock()
		stranded := maps.Clone(previous.skipped.stranded)
		previous.skipped.mu.Unlock()
		e.keepStranded(stranded)
	}
	// An editor may save unrelated files while a proposal awaits
	// review. Preserve the shared ancestor through rotation so the
	// first scan imports host saves and retains any conflicts.
	e.Common = map[string]sourceVersion{}
	e.first = sourceCensus{}
	carry := func(name string) bool {
		if previous == nil || previous.Roots != e.Roots {
			return false
		}
		if (!previous.authority.allows(name) || !e.authority.allows(name)) &&
			!(previous.following && previous.authority.eligible(name, true) && e.authority.eligible(name, true)) {
			return false
		}
		e.Common[name] = previous.Common[previous.sharedName(name)]
		return true
	}
	// Match sourceCensus.walk. A populated child keeps its own index and
	// working files. Never enqueue them for the parent's publication.
	nested := func(name string) bool {
		for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
			if _, hostStore := s.objects[dir+"/.git"]; hostStore {
				if _, privateStore := draft.objects[dir+"/.git"]; privateStore {
					return true
				}
			}
		}
		return false
	}
	for name, item := range draft.objects {
		if _, found := s.objects[name]; !found && item.mode.IsRegular() && !nested(name) && e.authority.allows(name) && !carry(name) {
			return nil, fmt.Errorf("source removed while preparing the working copy: %q", name)
		}
	}
	if folder {
		e.Host, err = observeFolder(host)
		if err != nil {
			return nil, err
		}
		e.Outside = map[string]bool{}
	} else {
		e.Git, e.Index, err = e.observeIndexes(ctx)
		if err != nil {
			return nil, err
		}
		e.Host, err = observeLocalBase(ctx, host)
		if err != nil {
			return nil, err
		}
		if e.Index[0].Checkout != "" {
			e.Outside = map[string]bool{}
			for _, name := range e.Index[0].Staged {
				e.Outside[hostsurface.Key(name)] = true
			}
		} else {
			e.Outside, err = localStaged(ctx, host, e.Host.Head)
			if err != nil {
				return nil, err
			}
		}
	}
	// Policy evaluation memoizes names. Finish it before reading the file pairs.
	var names []string
	reviews := map[string]bool{}
	for name, obj := range s.objects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// These trees have no exchangeable files, even with review.
		if !obj.mode.IsRegular() || strings.HasPrefix(name, ".agent/tasks/") || strings.HasPrefix(name, ".git/") || nested(name) {
			continue
		}
		if !e.authority.allows(name) {
			if !e.authority.eligible(name, true) {
				continue
			}
			reviews[name] = true
		}
		names = append(names, name)
	}
	var mu sync.Mutex
	err = visitCheckoutFiles(ctx, names, func(name string) error {
		read := e.checkEdit
		if e.service == nil && reviews[name] {
			read = e.readReviewed
		}
		a, ok := read(e.roots[0], name)
		if !ok {
			var made sourceVersion
			if previous == nil {
				// The copy is as it was made only while it is still the project's file.
				if b, ok := read(e.roots[1], name); ok && b.exists {
					if was := linkedSource(e.roots[0], name); b.matches(was.Sum, was.Mode) {
						made = was
					}
				}
			} else if previous.Roots == e.Roots {
				mu.Lock() // sharedName builds its index on first use
				made = previous.Common[previous.sharedName(name)]
				mu.Unlock()
				if made.Sum == "" {
					made = previous.Unshared[name]
				}
			}
			if made.Sum != "" {
				mu.Lock()
				defer mu.Unlock()
				if e.Unshared == nil {
					e.Unshared = map[string]sourceVersion{}
				}
				e.Unshared[name] = made
			}
			return nil
		}
		b, ok := read(e.roots[1], name)
		mu.Lock()
		defer mu.Unlock()
		if !ok || !b.matches(a.sha256, a.mode) {
			if ok && carry(name) {
				return nil
			}
			return fmt.Errorf("source changed while preparing the working copy: %q", name)
		}
		e.Common[name] = sourceVersion{a.sha256, a.mode}
		e.first[name] = [2]sourceStamp{a.stamp, b.stamp}
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.Original = maps.Clone(e.Common)
	if err := e.save(); err != nil {
		return nil, err
	}
	return e, nil
}

// untouched reports whether the session left its copy of a file as it was
// last shared, or as it was made when sync cannot read the project's file.
func (e *sourceEdits) untouched(name string, file hostFileState) bool {
	common, made := e.Common[e.sharedName(name)], e.Unshared[name]
	return file.matches(common.Sum, common.Mode) || common.Sum == "" && file.exists && file.matches(made.Sum, made.Mode)
}

// linkedSource is the version of a file that has more than one name, which
// every other reader here refuses. It is for comparison only.
func linkedSource(root *os.File, name string) sourceVersion {
	file, err := safefile.OpenRegular(root, name)
	if err != nil {
		return sourceVersion{}
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() > sourceFileBudget {
		return sourceVersion{}
	}
	hash := sha256.New()
	if n, err := io.Copy(hash, io.LimitReader(file, info.Size()+1)); err != nil || n != info.Size() {
		return sourceVersion{}
	}
	return sourceVersion{hex.EncodeToString(hash.Sum(nil)), info.Mode().Perm()}
}

// Approval reviews need the actual bytes. Never accept an oversized
// proposal as an empty diff just because its digest can be streamed.
func readSource(root *os.File, name string) (hostFileState, bool) {
	return readSourceInto(root, name, nil)
}

// Match the existing Git comparison budget. Keep small files in memory
// for atomic replacement. For larger ordinary files, stream the digest
// and verify it again when filling the temporary file.
const sourceFileBudget = 128 << 20

func readWorkingSource(root *os.File, name string, review bool) (hostFileState, bool) {
	if review {
		return readSource(root, name)
	}
	state, err := copySourceLimited(root, name, nil, sourceFileBudget)
	return state, err == nil
}

// sharedView is what the sync and the box may see of the project's file. The person's own Git LFS can fill
// a file whose payload the project withholds from boxes. The box has the pointer, so both sides are equal,
// and an edit of either still travels. Every read of the project's file for its content goes through here.
func (e *sourceEdits) sharedView(root *os.File, name string, state hostFileState, ok bool) (hostFileState, bool) {
	if root != e.roots[0] {
		return state, ok
	}
	e.waiting.drop(name)
	if ok && !state.exists {
		return state, ok
	}
	if !ok {
		if state, ok = e.largeWithheld(name); !ok {
			return state, false
		}
	}
	pointer, err := e.withheld.Pointer(context.Background(), name, state.sha256)
	if err != nil {
		return hostFileState{}, false
	}
	if pointer != nil && e.withheld.OnlyWaits(context.Background(), state.sha256) {
		// The box keeps contents that it has. Original is nil while the first comparison fills Common.
		if e.Original != nil && e.Common[e.sharedName(name)].Sum == state.sha256 {
			return state, true
		}
		e.waiting.add(name)
	}
	if pointer != nil {
		sum := sha256.Sum256(pointer)
		state.filled, state.data, state.sha256 = state.sha256, pointer, hex.EncodeToString(sum[:])
	}
	return state, true
}

// largeWithheld reads a project's file over the size that sync reads. Only the pointer of a withheld payload
// travels, so its size does not matter, and without it neither side of the file could ever be compared.
func (e *sourceEdits) largeWithheld(name string) (hostFileState, bool) {
	st, found, err := lstatSource(e.roots[0], name)
	if err != nil || !found || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size <= maxHostFileBytes {
		return hostFileState{}, false
	}
	if withheld, err := e.withheld.WithholdsAt(context.Background(), name, st.Size); err != nil || !withheld {
		return hostFileState{}, false
	}
	state, err := copySourceLimited(e.roots[0], name, io.Discard, -1)
	return state, err == nil && state.exists
}

// readProject is readWorkingSource for the project's file.
func (e *sourceEdits) readProject(name string, review bool) (hostFileState, bool) {
	state, ok := readWorkingSource(e.roots[0], name, review)
	return e.sharedView(e.roots[0], name, state, ok)
}

func (e *sourceEdits) readReviewed(root *os.File, name string) (hostFileState, bool) {
	state, ok := readSource(root, name)
	return e.sharedView(root, name, state, ok)
}

// Ordinary service output is not an approval proposal. Stream it and
// compare the bytes actually copied without buffering bundles in memory.
func (e *sourceEdits) readEdit(root *os.File, name string) (hostFileState, bool) {
	var state hostFileState
	var ok bool
	if e.service != nil {
		state, ok = readSourceInto(root, name, io.Discard)
	} else {
		state, ok = readWorkingSource(root, name, false)
	}
	return e.sharedView(root, name, state, ok)
}

// Baselines and transfer checks only consume the digest and stamp.
func (e *sourceEdits) checkEdit(root *os.File, name string) (hostFileState, bool) {
	if e.service != nil {
		return e.readEdit(root, name)
	}
	state, err := copySourceLimited(root, name, io.Discard, sourceFileBudget)
	return e.sharedView(root, name, state, err == nil)
}

func readSourceInto(root *os.File, name string, out io.Writer) (hostFileState, bool) {
	state, err := copySourceInto(root, name, out)
	return state, err == nil
}

func copySourceInto(root *os.File, name string, out io.Writer) (hostFileState, error) {
	limit := int64(-1)
	if out == nil {
		limit = maxHostFileBytes
	}
	return copySourceLimited(root, name, out, limit)
}

func copySourceLimited(root *os.File, name string, out io.Writer, limit int64) (hostFileState, error) {
	var st unix.Stat_t
	dir, leaf, err := openParentAt(root, name, false)
	if errors.Is(err, os.ErrNotExist) || err != nil && belowFile(root, name) {
		return hostFileState{}, nil
	}
	if err != nil {
		return hostFileState{}, ErrHostFilesChanged
	}
	defer dir.Close()
	err = unix.Fstatat(int(dir.Fd()), leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
	// A folder at this name holds no file here. Creating one still fails on
	// the folder, and what the folder contains has its own names.
	if errors.Is(err, os.ErrNotExist) || err == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return hostFileState{}, nil
	}
	if err != nil || st.Nlink != 1 || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07000 != 0 || st.Size < 0 || limit >= 0 && st.Size > limit {
		return hostFileState{}, ErrHostFilesChanged
	}
	file, err := safefile.OpenRegular(dir, leaf)
	if err != nil {
		return hostFileState{}, ErrHostFilesChanged
	}
	defer file.Close()
	if out == nil && st.Size > maxHostFileBytes {
		out = io.Discard
	}
	verify := func() bool {
		var opened unix.Stat_t
		return unix.Fstat(int(file.Fd()), &opened) == nil && opened.Ino == st.Ino && opened.Dev == st.Dev && opened.Mode == st.Mode && opened.Nlink == 1 && opened.Size == st.Size && opened.Ctim == st.Ctim && (out != nil || opened.Size <= maxHostFileBytes) && matchesNamedFile(dir, leaf, &opened)
	}
	if !verify() {
		return hostFileState{}, ErrHostFilesChanged
	}
	stamp := stampOf(&st)
	if out != nil {
		hash := sha256.New()
		var dst io.Writer = hash
		size := st.Size
		if out == io.Discard {
			size++ // detect growth without writing extra bytes into a staged file
		} else {
			dst = io.MultiWriter(hash, out)
		}
		n, err := io.Copy(dst, io.LimitReader(file, size))
		if err != nil {
			return hostFileState{}, err
		}
		if n != st.Size || !verify() {
			return hostFileState{}, ErrHostFilesChanged
		}
		return hostFileState{stamp: stamp, exists: true, mode: fs.FileMode(st.Mode).Perm(), sha256: hex.EncodeToString(hash.Sum(nil))}, nil
	}
	// The size is already bounded. Read one byte past it to detect growth.
	data := make([]byte, st.Size+1)
	n, err := io.ReadFull(file, data)
	if int64(n) != st.Size || (err != io.ErrUnexpectedEOF && err != io.EOF) || !verify() {
		return hostFileState{}, ErrHostFilesChanged
	}
	data = data[:n]
	sum := sha256.Sum256(data)
	return hostFileState{stamp: stamp, exists: true, data: data, mode: fs.FileMode(st.Mode).Perm(), sha256: hex.EncodeToString(sum[:])}, nil
}

type sourceChanges struct {
	Sent, Received, Conflicts, Private, Unsupported []string
	// Unlisted are unsupported while the record of withheld Git LFS files cannot be read, so they get
	// another try without a change.
	Unlisted []string
	// Refused is why a file that is also unsupported must not reach the project, by name.
	Refused map[string]string
}

// Reconcile a set of independent editor saves. A checkout or staging
// transition is handled separately, as one operation. Names are hints,
// never authority to publish a protected input.
func (e *sourceEdits) reconcileAt(ctx context.Context, names []string, observed [2]string) (result sourceChanges, err error) {
	if len(names) == 0 {
		return result, nil
	}
	for _, root := range e.roots {
		if !gateDirectoryMatches(root.Name(), root) {
			return result, ErrHostFilesChanged
		}
	}
	// Without the record only the Git LFS files wait.
	unlisted := e.withheld.Readable(ctx) != nil
	e.saveBoxPointers(ctx, names)
	host := e.roots[0].Name()
	scope := snapshotScope{sourceOnly: true, live: true}
	if e.service == nil && useDirectoryListings(host) {
		scope.listings = &e.listings
	}
	s, err := scope.remembered(ctx, host, e.authority.profile, nil, e.views...)
	if err != nil {
		return result, err
	}
	now, err := sourceRules(s, e.private)
	if err != nil {
		return result, err
	}
	var guest *guestReplacements
	if runtime.GOOS == "darwin" {
		guest = &guestReplacements{}
		defer func() {
			guest.finish(e.stage)
			if guest.err != nil {
				e.held.mu.Lock()
				e.held.recovered = append(e.held.recovered, guest.err)
				e.held.mu.Unlock()
				err = errors.Join(err, guest.err)
			}
		}()
	}
	next := maps.Clone(e.Common)
	outside, received := maps.Clone(e.Outside), cloneReceived(e.Received)
	allowed := func(name string) bool {
		return (e.service == nil || e.service.covers(name)) && e.authority.allows(name) && now.allows(name) && !e.isStranded(name)
	}
	names = slices.Clone(names)
	spellings, folders := map[string][]string{}, map[string]bool{}
	valid := func() bool { return e.matchesGit(ctx, observed) }
	carried := func(name string) bool {
		return allowed(name) && !slices.ContainsFunc(spellings[name], func(at string) bool { return !allowed(at) }) &&
			!hasNestedStore(e.roots[0], name) && !hasNestedStore(e.roots[1], name)
	}
	// Folders first: a file that is new in a renamed folder would otherwise
	// arrive under the old spelling and stand in the way of the new one.
	for _, name := range names {
		if shared := e.sharedName(name); e.Common[shared].Sum != "" && (shared != name || e.Respelled[name] != "") {
			spellings[shared] = append(spellings[shared], name)
		}
	}
	// A service's mounted single file keeps the name its mount has.
	if e.service == nil {
		for _, name := range slices.Sorted(maps.Keys(spellings)) {
			listed := path.Dir(e.listedName(name))
			if slices.ContainsFunc(spellings[name], func(at string) bool { return path.Dir(at) != listed }) && carried(name) {
				e.mirrorFolders(name, folders, allowed, valid)
			}
		}
	}
	clear(spellings)
	for i, name := range names {
		if shared := e.sharedName(name); shared != name || e.Respelled[name] != "" {
			spellings[shared], names[i] = append(spellings[shared], name), shared
		}
	}
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	// Keep the files a stopped batch already moved. A later save to one of
	// them would otherwise look like a change on both sides.
	keep := func(err error) error { return errors.Join(err, e.saveVersions(next, outside, received, names)) }
	last := len(names)
	for i := 0; i < len(names); i++ {
		name := names[i]
		if err := ctx.Err(); err != nil {
			return result, keep(err)
		}
		if !carried(name) {
			result.Private = append(result.Private, name)
			continue
		}
		if others := spellings[name]; len(others) != 0 && e.service == nil {
			if listed := path.Base(e.listedName(name)); slices.ContainsFunc(others, func(at string) bool { return path.Base(at) != listed }) {
				e.respell(name, e.mirrorSpelling(name, allowed, valid))
			}
		}
		a, ok := e.readEdit(e.roots[0], name)
		if !ok {
			result.Private = append(result.Private, name)
			result.Unsupported = append(result.Unsupported, name)
			if unlisted {
				result.Unlisted = append(result.Unlisted, name)
			}
			continue
		}
		b, ok := e.readEdit(e.roots[1], name)
		if !ok {
			result.Private = append(result.Private, name)
			result.Unsupported = append(result.Unsupported, name)
			continue
		}
		base := e.Common[name]
		dst := 0
		combined := false
		from, to := b, a
		switch {
		case a.matches(b.sha256, b.mode):
			// Also completes a transfer interrupted after rename.
			if !a.matches(base.Sum, base.Mode) {
				e.rememberText(a)
				outside[name] = true
				received[name] = []sourceVersion{workingVersion(a)}
			}
			next[name] = sourceVersion{a.sha256, a.mode}
			if !a.exists {
				e.removed(name)
			}
			continue
		case a.matches(base.Sum, base.Mode):
		case b.matches(base.Sum, base.Mode):
			dst, from, to = 1, a, b
		default:
			merged, ok := e.mergeSaves(ctx, name, a, b)
			if !ok {
				result.Conflicts = append(result.Conflicts, name)
				continue
			}
			combined = true
			if merged.matches(a.sha256, a.mode) {
				dst, from, to = 1, a, b
				break
			}
			// Keep the old common version until both exchanges finish.
			// A second save can still come from either original buffer.
			if !merged.matches(b.sha256, b.mode) {
				err := e.transferContent(ctx, 1, name, a, b, merged, nil, guest, func(ctx context.Context) bool { return e.matchesGit(ctx, observed) })
				if err == errHostFileSuperseded || errors.Is(err, ErrHostFilesChanged) {
					result.Conflicts = append(result.Conflicts, name)
					continue
				}
				if err != nil {
					return result, keep(err)
				}
				result.Received = append(result.Received, name)
			}
			// The editor already carries this project version even if
			// either side saves again before the return transfer.
			outside[name] = true
			received[name] = []sourceVersion{workingVersion(a)}
			from = merged
		}
		if i < last && from.exists && !to.exists && holdsFolder(e.roots[dst], name) {
			// The files of the folder it replaces leave first.
			names = append(names, name)
			continue
		}
		err := e.transferContent(ctx, dst, name, from, to, from, nil, guest, func(ctx context.Context) bool { return e.matchesGit(ctx, observed) })
		if errors.Is(err, ErrHostFilesChanged) || combined && err == errHostFileSuperseded {
			// The project may save again before or just after the return
			// swap. Only advance to its earlier edit if the editor still
			// holds the exact merge that incorporated that edit.
			if combined && dst == 0 {
				if file, ok := e.checkEdit(e.roots[1], name); ok && file.matches(from.sha256, from.mode) {
					e.rememberText(a)
					next[name] = workingVersion(a)
				}
			}
			result.Conflicts = append(result.Conflicts, name)
			continue
		}
		var wrongSize *forkspace.LFSSizeError
		if errors.As(err, &wrongSize) {
			result.Private = append(result.Private, name)
			result.Unsupported = append(result.Unsupported, name)
			if result.Refused == nil {
				result.Refused = map[string]string{}
			}
			result.Refused[name] = wrongSize.Reason()
			continue
		}
		if errors.Is(err, forkspace.ErrWithheldLFSUnreadable) {
			result.Private = append(result.Private, name)
			result.Unsupported = append(result.Unsupported, name)
			result.Unlisted = append(result.Unlisted, name)
			continue
		}
		// Only live sync can accept an immediate reply. Keep the bytes
		// we actually transferred as the base for the next comparison.
		if err != nil && err != errHostFileSuperseded {
			return result, keep(err)
		}
		e.rememberText(from)
		next[name] = sourceVersion{from.sha256, from.mode}
		if !from.exists {
			e.removed(name)
		}
		if dst == 0 {
			result.Sent = append(result.Sent, name)
			if outside[name] || outside[hostsurface.Key(name)] {
				received[name] = e.builtOn(name, received[name], next[name])
			}
		} else {
			outside[name] = true
			received[name] = []sourceVersion{next[name]}
			result.Received = append(result.Received, name)
		}
		if err == errHostFileSuperseded {
			// The endpoints already differ again. A later interruption
			// cannot recover this base by looking for identical files.
			if err := e.saveVersions(next, outside, received, names); err != nil {
				return result, err
			}
			next, outside, received = maps.Clone(next), maps.Clone(outside), cloneReceived(received)
		}
	}
	return result, e.saveVersions(next, outside, received, names)
}

// saveBoxPointers puts the Git LFS pointers among a set of saves on record with one search. An agent can
// restore many pictures at once. The transfer of each file does it again for what it really installs, so an
// error here can wait for that.
func (e *sourceEdits) saveBoxPointers(ctx context.Context, names []string) {
	var saves []forkspace.LFSSave
	for _, name := range names {
		st, found, err := lstatSource(e.roots[1], name)
		if err != nil || !found || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size > forkspace.LFSPointerLimit {
			continue
		}
		file, ok := readSource(e.roots[1], name)
		if save := (forkspace.LFSSave{Path: name, Start: file.data, Sum: file.sha256}); ok && file.exists && e.Common[e.sharedName(name)].Sum != file.sha256 && save.Names() {
			saves = append(saves, save)
		}
	}
	if len(saves) > 1 {
		_ = e.withheld.Save(ctx, e.roots[1].Name(), saves...)
	}
}

func cloneReceived(received map[string][]sourceVersion) map[string][]sourceVersion {
	if received == nil {
		return map[string][]sourceVersion{}
	}
	return maps.Clone(received)
}

// builtOn adds a version the session saved over the owner's. An agent can
// save one file for hours, so only the owner's and the latest ones stay.
func (e *sourceEdits) builtOn(name string, versions []sourceVersion, saved sourceVersion) []sourceVersion {
	if len(versions) == 0 {
		versions = []sourceVersion{e.Original[name]}
	}
	recent := versions[1:]
	if len(recent) == 32 {
		recent = recent[1:]
	}
	return slices.Concat(versions[:1], recent, []sourceVersion{saved})
}

// Common and next may differ only at names.
func (e *sourceEdits) saveVersions(next map[string]sourceVersion, outside map[string]bool, received map[string][]sourceVersion, names []string) error {
	if e.respelled || !maps.Equal(next, e.Common) {
		old, prior, last, folded := e.Common, e.Outside, e.Received, e.folded
		e.Common, e.Outside, e.Received = next, outside, received
		if err := e.save(); err != nil {
			e.Common, e.Outside, e.Received = old, prior, last
			return err
		}
		e.folded = folded
		e.refold(names)
		e.respelled = false
	}
	return nil
}

var errSourceTransition = errors.New("the checkout changed during a live edit")

func (e *sourceEdits) transfer(ctx context.Context, dst int, name string, from, to hostFileState, parents hostFileParents, valid func(context.Context) bool) error {
	return e.transferContent(ctx, dst, name, from, to, from, parents, nil, valid)
}

// The source and destination must still be the files we read, even when
// a clean editor merge supplies new bytes for the private copy.
func (e *sourceEdits) transferContent(ctx context.Context, dst int, name string, from, to, content hostFileState, parents hostFileParents, guest *guestReplacements, valid func(context.Context) bool) error {
	root := e.roots[dst]
	op := checkParent
	if parents == nil {
		parents = hostFileParents{}
		op = recordParent
	}
	dir, err := parents.walk(root, path.Dir(name), op)
	if err != nil {
		return err
	}
	if dir != nil {
		defer dir.Close()
	}
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !valid(ctx) {
			return errSourceTransition
		}
		if hasNestedStore(e.roots[0], name) || hasNestedStore(e.roots[1], name) {
			return ErrHostFilesChanged
		}
		// The editor can restore local policy while a save is staged.
		if hidden, err := shadowpath.NewDecider(e.roots[0].Name())(name); hidden || err != nil {
			return ErrHostFilesChanged
		}
		a, ok := e.checkEdit(e.roots[1-dst], name)
		if !ok || !a.matches(from.sha256, from.mode) {
			return ErrHostFilesChanged
		}
		b, ok := e.checkEdit(root, name)
		if !ok || !b.matches(to.sha256, to.mode) {
			return ErrHostFilesChanged
		}
		return nil
	}
	if dst == 1 && e.service != nil && e.service.singleFile(name) && to.exists {
		if dir == nil || !from.exists {
			return ErrHostFilesChanged
		}
		if err := check(); err != nil {
			return err
		}
		if err := parents.verifyDir(root, path.Dir(name), dir); err != nil {
			return err
		}
		return e.refreshMountedFile(dir, name, from, to, check)
	}
	stage := &hostFileStaging{root: root, parents: parents}
	temporary := e.stage
	if dst == 0 {
		id, err := draftIdentity(temporary)
		if err != nil {
			return err
		}
		if id[0] != e.Roots[dst][0] {
			// Exchange requires a common device. Use the same protected,
			// descriptor-checked staging area as host approvals.
			held, err := parents.walk(root, publishDir, recordParent)
			if err != nil {
				return err
			}
			if held != nil {
				held.Close()
			}
			// The approval journal remembers the original parent identities.
			// Bind the temporary directory only while this transfer owns it.
			oldDir, oldParent := parents[publishDir], parents[hostsurface.ClaudeDir]
			temporary, err = stage.open()
			if err != nil {
				return err
			}
			defer func() {
				if held != nil {
					temporary.Close()
				} else {
					stage.close()
				}
				parents[publishDir], parents[hostsurface.ClaudeDir] = oldDir, oldParent
			}()
		}
	}
	if !from.exists {
		if dir == nil {
			return ErrHostFilesChanged
		}
		if err := check(); err != nil {
			return err
		}
		if err := stage.verify(dir, name); err != nil {
			return err
		}
		return removeReviewed(temporary, dir, name, to.onDisk(), to.mode)
	}
	putBack := func() {}
	install := hostFileInstall{create: !to.exists, expected: to.onDisk(), expectedMode: to.mode,
		step: func(step string, staged *os.File, temporary string) error {
			if step != "staged" {
				return nil
			}
			if dst == 0 {
				if err := e.saveFromBox(ctx, staged, temporary, name, from.sha256); err != nil {
					return err
				}
			}
			err := check()
			if err == nil && !to.exists {
				putBack, err = e.takeFolder(root, name)
			}
			return err
		}}
	if dst == 1 {
		install.guest = guest
	}
	if from.filled == "" && (e.service != nil || from.stamp.size > maxHostFileBytes) {
		install.sourceHash = from.sha256
		install.writeSource = func(file *os.File) error {
			got, err := copySourceLimited(e.roots[1-dst], name, file, from.stamp.size)
			if err != nil {
				return err
			}
			if !got.matches(from.sha256, from.mode) {
				return ErrHostFilesChanged
			}
			return nil
		}
	}
	err = replaceFileAt(root, temporary, stage, name, content.data, content.mode, install)
	if err != nil && err != errHostFileSuperseded {
		putBack()
	}
	return err
}

// saveFromBox tells the record what the box puts into the project, before it is there.
func (e *sourceEdits) saveFromBox(ctx context.Context, dir *os.File, staged, name, sum string) error {
	file, err := safefile.OpenRegular(dir, staged)
	if err != nil {
		return err
	}
	defer file.Close()
	start, err := io.ReadAll(io.LimitReader(file, forkspace.LFSPointerLimit))
	if err != nil {
		return err
	}
	return e.withheld.Save(ctx, e.roots[1].Name(), forkspace.LFSSave{Path: name, Start: start, Sum: sum})
}

func holdsFolder(root *os.File, name string) bool {
	st, found, err := lstatSource(root, name)
	return err == nil && found && st.Mode&unix.S_IFMT == unix.S_IFDIR
}

// emptyFolders lists a folder and those in it, or fails when one holds a
// file not in gone, or a name the box may not see.
func (e *sourceEdits) emptyFolders(root *os.File, name string, gone map[string]bool) (folders []string, err error) {
	var list func(string) error
	list = func(at string) error {
		if gone[at] {
			return nil
		}
		if len(folders) == 256 || !e.authority.allows(at) {
			return ErrHostFilesChanged
		}
		folders = append(folders, at)
		dir, err := safefile.OpenDir(root, at)
		if err != nil {
			return ErrHostFilesChanged
		}
		defer dir.Close()
		entries, err := dir.Readdirnames(-1)
		if err != nil {
			return ErrHostFilesChanged
		}
		for _, leaf := range entries {
			if err := list(path.Join(at, leaf)); err != nil {
				return err
			}
		}
		return nil
	}
	return folders, list(name)
}

// clearFolder removes the empty folder a new file takes the place of.
func (e *sourceEdits) clearFolder(root *os.File, name string) error {
	_, err := e.takeFolder(root, name)
	return err
}

// folderState describes the folder that stands where a held file belongs, by
// what decides whether takeFolder can remove it. Times and inodes stay out:
// putBack changes both. An immutable flag or an access list shows only in
// what the system permits.
func (e *sourceEdits) folderState(name string) string {
	var state strings.Builder
	for i, root := range e.roots {
		if !holdsFolder(root, name) {
			continue
		}
		folders, err := e.emptyFolders(root, name, nil)
		if err != nil {
			fmt.Fprintf(&state, "%d in use\n", i)
			continue
		}
		if parent := path.Dir(name); parent != "." {
			folders = append(folders, parent)
		} else if st, err := root.Stat(); err == nil {
			fmt.Fprintf(&state, "%d %v %t\n", i, st.Mode(), unix.Faccessat(int(root.Fd()), ".", unix.W_OK|unix.X_OK, 0) == nil)
		}
		for _, at := range folders {
			st, _, err := lstatSource(root, at)
			fmt.Fprintf(&state, "%d %q %o %d %t %t\n", i, at, st.Mode, st.Uid, err == nil, changeable(root, at))
		}
	}
	return state.String()
}

// changeable reports whether the system lets co:op change the entries of the
// folder at name and, on a Mac, remove the folder itself.
func changeable(root *os.File, name string) bool {
	dir, leaf, err := openParentAt(root, name, false)
	if err != nil {
		return false
	}
	defer dir.Close()
	if unix.Faccessat(int(dir.Fd()), leaf, unix.W_OK|unix.X_OK, 0) != nil {
		return false
	}
	const deleteOK = 1 << 12 // _DELETE_OK in <sys/unistd.h>
	return runtime.GOOS != "darwin" || unix.Faccessat(int(dir.Fd()), leaf, deleteOK, 0) == nil
}

// takeFolder removes the empty folder at name with the empty ones in it, or
// none of them. putBack makes them again when no file took their place.
func (e *sourceEdits) takeFolder(root *os.File, name string) (putBack func(), err error) {
	type folder struct {
		name string
		mode fs.FileMode
	}
	var taken []folder
	putBack = func() {
		for _, at := range slices.Backward(taken) {
			dir, leaf, err := openParentAt(root, at.name, false)
			if err != nil {
				return
			}
			err = unix.Mkdirat(int(dir.Fd()), leaf, 0700)
			if err == nil {
				var made *os.File
				if made, err = safefile.OpenDir(dir, leaf); err == nil {
					// A read-only folder must first take back its own.
					defer made.Close()
					defer func() { _ = made.Chmod(at.mode) }()
				}
			}
			dir.Close()
			if err != nil {
				return
			}
		}
	}
	if !holdsFolder(root, name) {
		return putBack, nil
	}
	folders, err := e.emptyFolders(root, name, nil)
	if err != nil {
		return putBack, err
	}
	for _, at := range slices.Backward(folders) {
		dir, leaf, err := openParentAt(root, at, false)
		if err != nil {
			putBack()
			return func() {}, ErrHostFilesChanged
		}
		var st unix.Stat_t
		if err = unix.Fstatat(int(dir.Fd()), leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			err = unix.Unlinkat(int(dir.Fd()), leaf, unix.AT_REMOVEDIR)
		}
		dir.Close()
		if err != nil {
			putBack()
			return func() {}, ErrHostFilesChanged
		}
		taken = append(taken, folder{at, fs.FileMode(st.Mode).Perm()})
	}
	return putBack, nil
}

// removalsFirst orders a set of changes so that a folder's files are gone
// before a file takes its name, and a file before a folder does.
func removalsFirst(a, b sourceVersion) int {
	switch {
	case (a.Sum == "") == (b.Sum == ""):
		return 0
	case a.Sum == "":
		return -1
	}
	return 1
}

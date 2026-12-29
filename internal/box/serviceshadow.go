package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"go.yaml.in/yaml/v3"
)

// serviceDecoy is one read-only override mount. Most entries are empty decoys; bindSource marks
// a readable policy or worktree overlay that secret approval must not remove.
type serviceDecoy struct {
	target     string
	dir        bool
	source     string
	pointer    worktreeMount
	bindSource string // non-empty for a readable, read-only policy bind
	private    bool   // An ignored local file is not a request for service secret access.
	writable   bool   // the original bind or its ancestor lets the service modify this source
	named      bool   // an unreadable folder this service's own volume names (unreadable_folders.go)
	folder     folderIdentity
}

// serviceCoverLimit bounds the spelling covers one service gets: each is a bind mount, and 8,192
// of them start a container in about 2.3 s on OrbStack (spellings.go).
const serviceCoverLimit = 8192

// serviceShadowPlan decides, per service, which bind targets get a decoy, and lists the
// repo-relative sources being hidden (sorted, unique) — what a human must see before approving
// the file (ReviewServiceSecrets) and what the auto-up warning names. On a disk that ignores
// letter case, a hidden file or .coopignore inside a folder bind also gets a cover for every other
// spelling of its name, as a box's does (ComputeMounts); uncovered lists those it could not cover.
func serviceShadowPlan(repo, composeFile string, data []byte) (decoys map[string][]serviceDecoy, hiddenPaths, uncovered []string, err error) {
	return (*shadowPlans)(nil).plan(repo, composeFile, data)
}

// shadowPlans is the service shadow plans one start or one review computed, so its image, approval,
// start and filesystem steps share one walk of the bound folders instead of each walking them
// again. It lives exactly as long as that start or review: the plan must follow the bytes and the
// files on disk at that moment, so it is never kept across operations. A nil one computes afresh.
type shadowPlans struct {
	view      *serviceView
	gitBase   string
	gitNames  []string
	shares    *checkShares
	mu        sync.Mutex
	plans     map[string]shadowPlan
	approvals map[string]ServiceApproval
	policies  map[string]string
}

type shadowPlan struct {
	gitMounts         map[string][]serviceGitBind
	shares            *checkShares
	rules             [sha256.Size]byte
	gitBinds          map[string]bool
	decoys            map[string][]serviceDecoy
	hidden, uncovered []string
	// What the services go without (unreadable_folders.go).
	unreadable, unlinked []string
	err                  error
}

type shadowPlansKey struct{}

// withShadowPlans gives one start a new, empty plan cache: a start reads the disk as it is now,
// never a plan an earlier step of the launch made.
func withShadowPlans(ctx context.Context) context.Context {
	scope, _ := ctx.Value(isolatedServiceParentKey{}).(gateMountScope)
	return context.WithValue(ctx, shadowPlansKey{}, &shadowPlans{shares: scope.shares})
}

func shadowPlansFrom(ctx context.Context) *shadowPlans {
	plans, _ := ctx.Value(shadowPlansKey{}).(*shadowPlans)
	return plans
}

// plan is serviceShadowPlan for this start or review: the first call for a repository, file and
// content walks, later ones get a copy of its answer.
func (p *shadowPlans) plan(repo, composeFile string, data []byte) (map[string][]serviceDecoy, []string, []string, error) {
	found := p.lookup(repo, composeFile, data)
	if found.err != nil {
		return nil, nil, nil, found.err
	}
	decoys := make(map[string][]serviceDecoy, len(found.decoys))
	for name, list := range found.decoys {
		decoys[name] = slices.Clone(list)
	}
	return decoys, slices.Clone(found.hidden), slices.Clone(found.uncovered), nil
}

func shadowKey(repo, file string, data []byte) string {
	if real, err := resolveExisting(repo); err == nil {
		repo = real
	}
	if real, err := resolveExisting(file); err == nil {
		file = real
	}
	sum := sha256.Sum256(data)
	return repo + "\x00" + file + "\x00" + hex.EncodeToString(sum[:])
}

// The cached slices stay immutable. Call plan for a copy before sorting or filtering.
func (p *shadowPlans) lookup(repo, file string, data []byte) shadowPlan {
	var key string
	if p != nil {
		key = shadowKey(repo, file, data)
		p.mu.Lock()
		defer p.mu.Unlock()
		if found, ok := p.plans[key]; ok {
			return found
		}
	}
	if shadowPlanWalked != nil {
		shadowPlanWalked()
	}
	var found shadowPlan
	if p != nil {
		found.shares = p.shares
	}
	found.decoys, found.hidden, found.uncovered, found.err = found.walk(repo, file, data)
	if p != nil {
		if p.plans == nil {
			p.plans = map[string]shadowPlan{}
		}
		p.plans[key] = found
	}
	return found
}

// Read approval once for both the definition label and the actual mounts.
// A review may have recorded a new approval since it first walked the tree.
func (p *shadowPlans) approval(repo, file string, data []byte) ServiceApproval {
	if p == nil {
		approval, _ := ApprovedServiceSecrets(repo, file, data)
		return approval
	}
	key := shadowKey(repo, file, data)
	p.mu.Lock()
	defer p.mu.Unlock()
	if approval, ok := p.approvals[key]; ok {
		return approval
	}
	approval, _ := ApprovedServiceSecrets(repo, file, data)
	if p.approvals == nil {
		p.approvals = map[string]ServiceApproval{}
	}
	p.approvals[key] = approval
	return approval
}

// shadowPlanWalked counts computed plans; tests set it.
var shadowPlanWalked func()

func (plan *shadowPlan) walk(repo, composeFile string, data []byte) (map[string][]serviceDecoy, []string, []string, error) {
	decoys, hidden, uncovered, err := plan.walkAround(nil, repo, composeFile, data)
	if !maybeFolderGap(err) {
		return decoys, hidden, uncovered, err
	}
	root, e := resolveExisting(repo)
	if e != nil {
		return nil, nil, nil, e
	}
	gap, err := findFolderGap(root, err)
	if err != nil {
		return nil, nil, nil, err
	}
	*plan = shadowPlan{shares: plan.shares}
	return plan.walkAround(gap, repo, composeFile, data)
}

func (plan *shadowPlan) walkAround(gap *folderGap, repo, composeFile string, data []byte) (decoys map[string][]serviceDecoy, hiddenPaths, uncovered []string, err error) {
	var doc composeDoc
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&doc); err != nil {
		return nil, nil, nil, err
	}
	realRepo, err := resolveExisting(repo)
	if err != nil {
		return nil, nil, nil, err
	}
	composeDir := filepath.Dir(composeFile)
	shadowed := NewShadowDecider(realRepo)
	profile := ignoredProfile(realRepo)
	var ignored ignoreMachine
	loaded := false
	// The files include ones the rules hide anyway, so name only those that
	// get a cover for no other reason.
	skipped, named := map[string]bool{}, map[string]bool{}
	if gap != nil {
		var unlinked []string
		if unlinked, err = gap.unlinked(realRepo, nil); err != nil {
			return nil, nil, nil, err
		}
		for _, name := range slices.Concat(gap.folders, unlinked) {
			skipped[name] = true
		}
		defer func() {
			if err == nil {
				err = gap.covered(plan.unreadable, plan.unlinked, "Make the folder readable.")
			}
		}()
	}
	classify := func(rel string, dir bool) (secret, private bool, err error) {
		if !loaded {
			var inventory *filesystemInventory
			if gap != nil {
				inventory = gap.inventory
			}
			ignored, err = ignoredHidden(realRepo, inventory, profile, plan.shares.forRoot(realRepo))
			if err != nil {
				return false, false, err
			}
			h := sha256.New()
			if err := binary.Write(h, binary.LittleEndian, ignored.steps); err != nil {
				return false, false, err
			}
			copy(plan.rules[:], h.Sum(nil))
			loaded = true
		}
		secret, err = shadowed(rel)
		if err != nil || secret || ignored.private(rel, dir, profile) {
			return secret, !secret, err
		}
		if skipped[rel] && !named[rel] {
			named[rel] = true
			if dir {
				plan.unreadable = append(plan.unreadable, rel)
			} else {
				plan.unlinked = append(plan.unlinked, rel)
			}
		}
		return false, skipped[rel], nil
	}
	decoys = map[string][]serviceDecoy{}
	hidden := map[string]bool{}
	missed := map[string]bool{}
	names := make([]string, 0, len(doc.Services))
	for name := range doc.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		covers := 0
		var pointers []serviceDecoy
		// spelled adds decoy and a copy of it at every other spelling of its name. A folder needs
		// none: Linux keeps one entry per folder, so CONFIG/ lands on config/'s cover.
		spelled := func(decoy serviceDecoy, p string) {
			decoys[name] = append(decoys[name], decoy)
			if !foldsCase(p) {
				return
			}
			spellings, ok := otherSpellings(filepath.Base(p))
			if !ok || covers+len(spellings) > serviceCoverLimit {
				missed[decoy.source] = true
				return
			}
			covers += len(spellings)
			for _, spelling := range spellings {
				cover := decoy
				cover.target = path.Join(path.Dir(decoy.target), spelling)
				decoys[name] = append(decoys[name], cover)
			}
		}
		for _, entry := range doc.Services[name].Volumes {
			source, target := bindSourceTarget(entry)
			if target == "" || !serviceVolumeIsBind(entry, source) {
				continue
			}
			abs := source
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(composeDir, source)
			}
			real, err := resolveExisting(abs)
			if err != nil {
				return nil, nil, nil, err
			}
			rel, err := filepath.Rel(realRepo, real)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue // validated binds never leave the repo; a stray one is not ours to project
			}
			info, err := os.Stat(real)
			if denied := errors.Is(err, fs.ErrPermission); gap != nil && (denied || gap.misses(realRepo, filepath.ToSlash(rel), info) || gap.below(realRepo, real)) {
				return nil, nil, nil, fmt.Errorf("service %q mounts %q, but co:op cannot read its folder", name, filepath.ToSlash(rel))
			} else if denied {
				return nil, nil, nil, err
			}
			if err != nil {
				continue // a source that does not exist yet has nothing to hide
			}
			_, writable := serviceVolumeTargetAccess(entry)
			plan.gitTargets(name, rel, target, writable, profile)
			if rel == "." || rel == ".git" || strings.HasPrefix(filepath.ToSlash(rel), ".git/") {
				if plan.gitBinds == nil {
					plan.gitBinds = map[string]bool{}
				}
				plan.gitBinds[name] = true
			}
			// Even an empty bind can receive a new name under the launch rules.
			if rel == "." && !loaded {
				if _, _, err := classify(".", true); err != nil {
					return nil, nil, nil, err
				}
			}
			pointer, linked := rootWorktreePointer(realRepo, rel)
			if rel != "." {
				secret, private, err := classify(filepath.ToSlash(rel), info.IsDir())
				if err == nil && linked && foldsCase(real) {
					// A direct bind can spell .git differently from the
					// directory entry protected by an ignore rule.
					names, _ := otherSpellings(rel)
					for _, alias := range names {
						var hidden, local bool
						hidden, local, err = classify(alias, false)
						if err != nil {
							break
						}
						secret, private = secret || hidden, private || local
					}
				}
				if err != nil {
					return nil, nil, nil, err
				}
				if secret || private {
					// Only the folder itself, by its own name: a link in the
					// project can lead to another folder later.
					spelledRel, ok := workspaceSubpath(abs, repo, realRepo)
					own := !secret && ok && spelledRel == rel && slices.Contains(plan.unreadable, filepath.ToSlash(rel))
					var folder folderIdentity
					if own {
						if folder, err = identifyFolder(realRepo, filepath.ToSlash(rel)); err != nil {
							return nil, nil, nil, err
						}
					}
					decoys[name] = append(decoys[name], serviceDecoy{target: target, dir: info.IsDir(), source: filepath.ToSlash(rel), writable: writable, private: private, named: own, folder: folder})
					if secret || own {
						hidden[filepath.ToSlash(rel)] = true
					}
					continue
				}
			}
			if !info.IsDir() {
				if info.Mode().IsRegular() && (isCoopignore(real) || linked) {
					decoys[name] = append(decoys[name], serviceDecoy{target: target, source: filepath.ToSlash(rel), bindSource: real, pointer: pointer})
				}
				continue
			}
			err = filepath.WalkDir(real, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if p == real {
					return nil
				}
				if d.IsDir() && d.Name() == ".git" {
					return fs.SkipDir
				}
				relRepo, err := filepath.Rel(realRepo, p)
				if err != nil {
					return err
				}
				under, err := filepath.Rel(real, p)
				if err != nil {
					return err
				}
				if d.Type().IsRegular() && isCoopignore(p) && !skipped[filepath.ToSlash(relRepo)] {
					spelled(serviceDecoy{target: target + "/" + filepath.ToSlash(under), source: filepath.ToSlash(relRepo), bindSource: p}, p)
					return nil
				}
				secret, private, err := classify(filepath.ToSlash(relRepo), d.IsDir())
				if err != nil {
					return err
				}
				if !secret && !private {
					// A folder can list a name and still refuse to say what it is.
					if _, err := d.Info(); errors.Is(err, fs.ErrPermission) {
						return err
					}
					if pointer, ok := rootWorktreePointer(realRepo, relRepo); ok {
						pointers = append(pointers, serviceDecoy{target: target + "/" + filepath.ToSlash(under), source: filepath.ToSlash(relRepo), bindSource: p, pointer: pointer})
					}
					return nil
				}
				if secret {
					hidden[filepath.ToSlash(relRepo)] = true
				}
				decoy := serviceDecoy{target: target + "/" + filepath.ToSlash(under), dir: d.IsDir(), source: filepath.ToSlash(relRepo), writable: writable, private: private}
				if d.IsDir() {
					decoys[name] = append(decoys[name], decoy)
					return fs.SkipDir
				}
				spelled(decoy, p)
				return nil
			})
			if err != nil {
				return nil, nil, nil, err
			}
		}
		// Spend the spelling budget on existing secret covers first.
		for _, d := range pointers {
			spelled(d, d.bindSource)
		}
	}
	return decoys, sortedKeys(hidden), sortedKeys(missed), nil
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// keepDecoysOutside drops the decoys whose source a human approved, and reports the sources still
// hidden. An approval names exact files, so a secret that appears LATER under an approved
// directory bind keeps its decoy — the human never saw it.
func keepDecoysOutside(decoys map[string][]serviceDecoy, approval ServiceApproval) (map[string][]serviceDecoy, []string) {
	unsafe := make(map[string]bool)
	for _, list := range decoys {
		for _, d := range list {
			if !d.named && (d.dir || d.writable || d.private) {
				unsafe[d.source] = true
			}
		}
	}
	kept := map[string][]serviceDecoy{}
	hidden := map[string]bool{}
	for name, list := range decoys {
		for _, d := range list {
			if d.bindSource == "" && approval.allows(d) && (d.named || !unsafe[d.source]) {
				continue
			}
			kept[name] = append(kept[name], d)
			if d.bindSource == "" && (!d.private || d.named) {
				hidden[d.source] = true
			}
		}
	}
	return kept, sortedKeys(hidden)
}

// serviceDecoyPaths returns the shared empty file and empty directory sidecars mount in place of a
// hidden path, creating them if this host has none yet. Anything unexpected at either path (a
// non-empty file, a file where the directory belongs) is replaced rather than trusted.
func serviceDecoyPaths() (file, dir string, err error) {
	root, err := serviceStateRoot("decoys")
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", "", err
	}
	file, dir = filepath.Join(root, "file"), filepath.Join(root, "dir")
	if info, statErr := os.Stat(file); statErr != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		if err := os.RemoveAll(file); err != nil {
			return "", "", err
		}
		handle, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
		if err != nil && !errors.Is(err, fs.ErrExist) { // another coop created it in the meantime
			return "", "", err
		}
		if err == nil {
			if err := handle.Close(); err != nil {
				return "", "", err
			}
		}
	}
	if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
		if err := os.RemoveAll(dir); err != nil {
			return "", "", err
		}
		if err := os.Mkdir(dir, 0o500); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", "", err
		}
	}
	return file, dir, nil
}

func readServicePolicy(repo string, d serviceDecoy) ([]byte, error) {
	sources, err := openRepositorySources(repo)
	if err != nil {
		return nil, err
	}
	defer sources.Close()
	data, err := sources.readRegularFileNoFollow(filepath.FromSlash(d.source), coopIgnoreSnapshotLimit)
	if err == nil && d.pointer != (worktreeMount{}) {
		if now, ok := rootWorktreePointer(repo, d.source); !ok || now != d.pointer || sha256.Sum256(data) != now.digest {
			return nil, errors.New("linked worktree pointer changed during service setup")
		}
	}
	return data, err
}

// The snapshot filename contains the hash of the bounded, no-follow read.
// Every spelling and the launch label refer to that same immutable copy.
func (p *shadowPlans) policySnapshot(repo string, d serviceDecoy) (string, error) {
	name := d.source
	key := filepath.Join(repo, filepath.FromSlash(name))
	p.mu.Lock()
	defer p.mu.Unlock()
	if src := p.policies[key]; src != "" {
		return src, nil
	}
	policy, err := readServicePolicy(repo, d)
	if err != nil {
		return "", fmt.Errorf("snapshot service policy %s: %w", name, err)
	}
	src, err := d.policyFile(policy)
	if err != nil {
		return "", err
	}
	if p.policies == nil {
		p.policies = map[string]string{}
	}
	p.policies[key] = src
	return src, nil
}

// writeServiceShadowOverride writes the override that mounts an empty decoy over every planned
// target. The override itself is per-start (dir is the private snapshot dir, gone when the command
// returns), but its decoy SOURCES are not: `compose up -d` leaves the sidecars running long after
// coop exits, and a bind whose source coop deleted is a mount the container can no longer trust —
// on a restart the runtime resolves it to whatever it invents. So the decoys live in coop's own
// state directory, created once and shared: they are empty and read-only, so sharing them costs
// nothing. (The primary box's decoy stays a temp file: that container dies inside the same Run.)
func writeServiceShadowOverride(plans *shadowPlans, repo string, decoys map[string][]serviceDecoy, dir string) (string, bool, error) {
	if len(decoys) == 0 {
		return "", false, nil
	}
	names := make([]string, 0, len(decoys))
	for name := range decoys {
		names = append(names, name)
	}
	sort.Strings(names)
	decoyFile, decoyDir, err := serviceDecoyPaths()
	if err != nil {
		return "", false, err
	}
	if plans == nil {
		plans = &shadowPlans{}
	}
	var b strings.Builder
	b.WriteString("services:\n")
	for _, name := range names {
		list := decoys[name]
		if len(list) == 0 {
			continue
		}
		sort.Slice(list, func(i, j int) bool { return list[i].target < list[j].target })
		fmt.Fprintf(&b, "  %s:\n    volumes:\n", strconv.Quote(name))
		for _, d := range list {
			source := decoyFile
			if d.bindSource != "" {
				source, err = plans.policySnapshot(repo, d)
				if err != nil {
					return "", false, err
				}
			} else if d.dir {
				source = decoyDir
			}
			fmt.Fprintf(&b, "      - type: bind\n        source: %q\n        target: %q\n        read_only: true\n        bind: {create_host_path: false}\n", source, d.target)
		}
	}
	path := filepath.Join(dir, "coop-compose-override-shadow.yml")
	if err := os.WriteFile(path, []byte(b.String()), 0o400); err != nil {
		return "", false, err
	}
	return path, true, nil
}

// A sidecar may restart long after the per-command Compose snapshot is removed. Its .coopignore
// bind therefore needs an immutable, host-private source that survives the command lifetime.
func (d serviceDecoy) policyFile(data []byte) (string, error) {
	root, err := serviceStateRoot("policies")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	mode, suffix := fs.FileMode(0400), ".coopignore"
	if d.pointer != (worktreeMount{}) {
		// Services can run under a different UID. Preserve read
		// access without loosening the private .coopignore copies.
		mode |= d.pointer.mode
		suffix = fmt.Sprintf(".%o.git", mode)
	}
	path := filepath.Join(root, hex.EncodeToString(sum[:])+suffix)
	if existing, err := os.ReadFile(path); err == nil {
		if bytes.Equal(existing, data) {
			return path, nil
		}
		return "", errors.New("stored service policy snapshot changed")
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	f, temporary, err := forkspace.CreateTempIn(dir, ".policy-")
	if err != nil {
		return "", err
	}
	defer dir.Remove(temporary)
	defer f.Close()
	if err := f.Chmod(mode); err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := forkspace.PublishNoReplace(dir, temporary, filepath.Base(path)); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		existing, err := dir.ReadFile(filepath.Base(path))
		if err != nil {
			return "", err
		}
		if !bytes.Equal(existing, data) {
			return "", errors.New("stored service policy snapshot changed")
		}
	}
	return path, nil
}

// bindSourceTarget reads a volume entry's host source and container target in both the short
// "source:target[:mode]" form and the long {type, source, target} form; "" when the entry has no
// host source (an anonymous or named volume, a tmpfs).
func bindSourceTarget(entry any) (source, target string) {
	switch v := entry.(type) {
	case string:
		parts := strings.SplitN(v, ":", 3)
		if len(parts) < 2 {
			return "", ""
		}
		return parts[0], parts[1]
	case map[string]any:
		if t, _ := v["type"].(string); t != "" && t != "bind" {
			return "", ""
		}
		source, _ = v["source"].(string)
		target, _ = v["target"].(string)
		return source, target
	}
	return "", ""
}

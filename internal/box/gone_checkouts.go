package box

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"golang.org/x/sys/unix"
)

// The labels that name the checkout a Docker object belongs to, so the daily pass can remove it once
// that checkout is gone (ReapGoneCheckouts). A box.private volume carries LabelPrivateCheckout.
const (
	LabelCache         = "cache"               // the LabelKey value of a project's ~/.cache volume
	LabelCacheCheckout = "coop.cache.checkout" // the checkout whose boxes share a cache volume
	LabelImageCheckout = "coop.checkout"       // the checkout a project image was built from
)

const (
	// goneCheckoutKept is how long the daily pass must have seen a checkout missing before its
	// volumes and images go: a disk that is not attached today is back tomorrow.
	goneCheckoutKept = KnownProjectKept
	// goneCheckoutsPerPass bounds the checkouts one pass removes, so the pass stays in its budget.
	goneCheckoutsPerPass = 16
	goneCheckoutVersion  = 1
)

// ensureCacheVolume makes the project's cache volume, labelled with its checkout, when it does not
// exist yet. Docker makes a volume a box mounts with no labels at all, and nothing could ever tell
// whose it was. Best effort: a volume it could not make is made by the box's mount, as before.
func ensureCacheVolume(ctx context.Context, rt runtime.Runtime, name, checkout string, isolated bool) {
	if name == "" || checkout == "" || rt.SilentContext(ctx, "volume", "inspect", name) {
		return
	}
	args := []string{"volume", "create", "--label", LabelKey + "=" + LabelCache, "--label", LabelCacheCheckout + "=" + canonicalWorkspace(checkout)}
	if isolated {
		// The fork lifecycle already removes labelled private volumes when the
		// user removes the fork, after checking that no container uses them.
		args = append(args, "--label", LabelPrivateCheckout+"="+canonicalWorkspace(checkout))
	}
	_ = rt.SilentContext(ctx, append(args, name)...)
}

// goneCheckout is the daily pass's record of when it first saw a checkout missing.
type goneCheckout struct {
	Version      int       `json:"version"`
	Path         string    `json:"path"`
	MissingSince time.Time `json:"missing_since"`
}

func goneCheckoutsDir() (string, error) {
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "coop", "gone-checkouts"), nil
}

func readGoneCheckout(file string) (goneCheckout, bool) {
	var record goneCheckout
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4<<10 {
		return record, false
	}
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &record) != nil || record.Version != goneCheckoutVersion || record.MissingSince.IsZero() {
		return record, false
	}
	return record, true
}

// checkoutMissingFor reports how long the daily pass has seen checkout missing: it records the first
// time it does, and forgets once the checkout is back. Only "no such file" counts as missing.
func checkoutMissingFor(dir, checkout string, now time.Time) time.Duration {
	file := KnownProjectFile(dir, checkout)
	if !filesystemWorkspaceGone(checkout) {
		_ = os.Remove(file)
		return 0
	}
	if record, ok := readGoneCheckout(file); ok && record.Path == checkout {
		return now.Sub(record.MissingSince)
	}
	body, err := json.Marshal(goneCheckout{Version: goneCheckoutVersion, Path: checkout, MissingSince: now.UTC()})
	if err == nil && os.MkdirAll(dir, 0o700) == nil {
		_ = config.WriteCacheFile(file, append(body, '\n'))
	}
	return 0
}

// checkoutPath reports whether a label value is a checkout's path as Coop writes it: absolute and clean.
func checkoutPath(value string) bool {
	return filepath.IsAbs(value) && filepath.Clean(value) == value
}

// ReapGoneCheckouts removes the cache and box.private volumes, the project images and the empty
// uses: networks of every checkout the daily pass has seen missing for goneCheckoutKept, and reports
// how many objects went.
// Each is found by the checkout label Coop gave it, never by its name, so an unlabelled one stays. A
// volume a container mounts stays, since the runtime refuses it, and so does an image a container,
// running or stopped, was created from, one with a tag Coop did not give it, and an open-mode image
// whose name a checkout that is still there also builds under. A project's Compose data volumes are
// never removed here: doctor lists them (GoneCheckoutDataVolumes).
func ReapGoneCheckouts(ctx context.Context, rt runtime.Runtime) (int, error) {
	dir, err := goneCheckoutsDir()
	if err != nil {
		return 0, err
	}
	cache, err := rt.VolumeLabels(ctx, LabelCacheCheckout, "", LabelCacheCheckout)
	if err != nil {
		return 0, err
	}
	private, err := rt.VolumeLabels(ctx, LabelPrivateCheckout, "", LabelPrivateCheckout)
	if err != nil {
		return 0, err
	}
	images, err := rt.ImagesLabeled(ctx, LabelImageCheckout)
	if err != nil {
		return 0, err
	}
	labelled := map[string]bool{}
	for _, v := range cache {
		labelled[v.Labels[LabelCacheCheckout]] = true
	}
	for _, v := range private {
		labelled[v.Labels[LabelPrivateCheckout]] = true
	}
	for _, image := range images {
		labelled[image.Value] = true
	}
	var checkouts []string
	for path := range labelled {
		if checkoutPath(path) {
			checkouts = append(checkouts, path)
		}
	}
	// A checkout that is back forgets its record, whether or not anything of it is left.
	for _, record := range goneCheckoutRecords(dir) {
		if !labelled[record.Path] {
			checkouts = append(checkouts, record.Path)
		}
	}
	slices.Sort(checkouts)
	now := time.Now()
	var gone []string
	present := map[string]bool{} // the open-mode image names a checkout that is there builds under
	for _, path := range slices.Concat(checkouts, KnownProjectPaths()) {
		if !filesystemWorkspaceGone(path) {
			present[boxAgentIdentity().projectImage(ServicesProject(path))+":latest"] = true
		}
	}
	var goneNetworks []string // a checkout whose volumes and images went on an earlier pass keeps its record
	for _, path := range checkouts {
		if checkoutMissingFor(dir, path, now) < goneCheckoutKept {
			continue
		}
		if labelled[path] && len(gone) < goneCheckoutsPerPass {
			gone = append(gone, path)
		}
		if len(goneNetworks) < goneCheckoutsPerPass {
			goneNetworks = append(goneNetworks, path)
		}
	}
	removed := reapGoneUsesNetworks(ctx, rt, goneNetworks)
	var failures []error
	for _, path := range gone {
		for _, label := range []string{LabelCacheCheckout, LabelPrivateCheckout} {
			n, err := rt.RemoveVolumesByLabel(ctx, label, path)
			removed += n
			if err != nil {
				failures = append(failures, err)
			}
		}
		for _, image := range images {
			if image.Value != path {
				continue
			}
			n, err := removeGoneCheckoutImage(ctx, rt, path, image, present)
			removed += n
			if err != nil {
				failures = append(failures, err)
			}
		}
	}
	return removed, errors.Join(failures...)
}

// ReapGoneAppleCaches is ReapGoneCheckouts for the folders Apple Container keeps in place of volumes:
// the shared cache of a project and the private folders of a checkout (apple.go), below co:op's own
// state folder at local. Each is found by the record co:op keeps beside it, so one from before that
// record stays until a box uses it again. One that a box still has stays too.
func ReapGoneAppleCaches(ctx context.Context, rt runtime.Runtime, local string, now time.Time) (int, error) {
	records, err := goneCheckoutsDir()
	if err != nil || local == "" {
		return 0, err
	}
	base := filepath.Join(local, "apple-cache")
	if info, err := os.Lstat(base); err != nil || !info.IsDir() {
		return 0, nil // a link is not co:op's folder
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, err
	}
	removed, tried := 0, 0
	var failures []error
	for _, entry := range entries {
		name, ok := strings.CutSuffix(strings.TrimPrefix(entry.Name(), "."), appleOwnerFile)
		if !ok || !entry.Type().IsRegular() || tried == goneCheckoutsPerPass || ctx.Err() != nil {
			continue
		}
		data, err := root.ReadFile(entry.Name())
		checkout := strings.TrimSuffix(string(data), "\n")
		// A record is trusted only under the name its own path gives it.
		if err != nil || !checkoutPath(checkout) || name != applePrivateName(checkout) && name != projectCacheName(checkout) {
			continue
		}
		if checkoutMissingFor(records, checkout, now) < goneCheckoutKept {
			continue
		}
		tried++
		gone, err := removeGoneAppleCache(ctx, rt, root, name)
		if gone {
			removed++
		}
		failures = append(failures, err)
	}
	return removed, errors.Join(failures...)
}

// removeGoneAppleCache removes one folder of the Apple cache, with co:op's own files beside it, unless
// a box has it or a launch is about to. The checkout's record goes last, so a removal that stopped
// halfway is tried again.
func removeGoneAppleCache(ctx context.Context, rt runtime.Runtime, root *os.Root, name string) (bool, error) {
	lease, err := filesystemControllerLock(ctx, filepath.Join(root.Name(), "."+name+".downloads"), true, false)
	if err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			err = nil
		}
		return false, err
	}
	defer lease.Close()
	for _, label := range []string{appleCacheLabel, LabelPrivateCheckout} {
		if boxes, err := rt.ContainerLabels(ctx, label, name); err != nil || len(boxes) > 0 {
			return false, err
		}
	}
	if err := removeReadOnlyTree(root, name); err != nil {
		return false, err
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "."+name+".") && entry.Name() != "."+name+appleOwnerFile {
			if err := root.RemoveAll(entry.Name()); err != nil {
				return false, err
			}
		}
	}
	return true, root.Remove("." + name + appleOwnerFile)
}

// goneUsesDocker binds the Docker the daily pass removes uses: networks through; tests replace it.
var goneUsesDocker = func(ctx context.Context, rt runtime.Runtime) (usesDocker, func(), error) {
	if !rt.IsDocker() {
		return nil, nil, errors.New("not Docker")
	}
	endpoint, daemon := rt.ComposeBinding()
	d, err := runtime.BindDockerForSetup(ctx, rt, endpoint, daemon)
	if err != nil {
		return nil, nil, err
	}
	return d, func() { _ = d.Close() }, nil
}

// reapGoneUsesNetworks removes the uses: and own-serve networks of gone checkouts, as consumer or
// producer, that no box is on and no launch holds, and reports how many went. Their labels carry a
// checkout's digest, never its path, so they are found from the paths the pass already knows. Every
// project with serve ports makes them, and only coop down in that checkout removed them before, so
// a deleted checkout or fork held its networks, and their subnets, for good. A runtime that is not
// Docker, or a Docker the pass can't bind, has none to remove.
func reapGoneUsesNetworks(ctx context.Context, rt runtime.Runtime, checkouts []string) int {
	if len(checkouts) == 0 {
		return 0
	}
	d, closeDocker, err := goneUsesDocker(ctx, rt)
	if err != nil {
		return 0
	}
	defer closeDocker()
	removed := 0
	for _, checkout := range checkouts {
		removed += removeUsesNetworks(ctx, d, checkout)
	}
	return removed
}

// removeGoneCheckoutImage removes one image built from a gone checkout, by the tags Coop gave it: the
// checkout's own `<project>-filtered` tags and its open-mode `coop-<folder>` name, unless a checkout
// that is there builds under that name (present). Any other tag means someone else named it, and it
// stays. So does one a container was created from, or that the runtime cannot say.
func removeGoneCheckoutImage(ctx context.Context, rt runtime.Runtime, checkout string, image runtime.LabeledImage, present map[string]bool) (int, error) {
	open := boxAgentIdentity().projectImage(ServicesProject(checkout)) + ":latest"
	for _, tag := range image.Tags {
		if derivedImageProject(tag) != ComposeProject(checkout) && (tag != open || present[open]) {
			return 0, nil
		}
	}
	if used, err := rt.ImageInUse(ctx, image.ID); err != nil || used {
		return 0, err
	}
	names := image.Tags
	if len(names) == 0 {
		names = []string{image.ID}
	}
	for _, name := range names {
		// Never forced: the runtime refuses an image a container references.
		if err := rt.RemoveImage(ctx, name); err != nil {
			return 0, err
		}
	}
	return 1, nil
}

// goneCheckoutRecords lists the daily pass's records of missing checkouts.
func goneCheckoutRecords(dir string) []goneCheckout {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var records []goneCheckout
	for _, entry := range entries {
		file := filepath.Join(dir, entry.Name())
		// A record is trusted only under the name its own path gives it.
		if record, ok := readGoneCheckout(file); ok && checkoutPath(record.Path) && KnownProjectFile(dir, record.Path) == file {
			records = append(records, record)
		}
	}
	return records
}

// GoneCheckoutVolumes is a checkout that has been missing for goneCheckoutKept, with the volumes of
// its development Compose project: its databases, which only a person may remove.
type GoneCheckoutVolumes struct {
	Checkout string
	Volumes  []string
}

// GoneCheckoutDataVolumes lists, for doctor, the Compose data volumes of the checkouts the daily pass
// has seen missing for goneCheckoutKept. It reads the pass's records and writes nothing, and asks the
// runtime only when there is such a checkout.
func GoneCheckoutDataVolumes(ctx context.Context, rt runtime.Runtime) ([]GoneCheckoutVolumes, error) {
	dir, err := goneCheckoutsDir()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	projects := map[string]string{} // development Compose project → its checkout
	for _, record := range goneCheckoutRecords(dir) {
		if now.Sub(record.MissingSince) >= goneCheckoutKept && filesystemWorkspaceGone(record.Path) {
			projects[ComposeProject(record.Path)] = record.Path
		}
	}
	if len(projects) == 0 {
		return nil, nil
	}
	volumes, err := rt.VolumeLabels(ctx, composeProjectLabel, "", composeProjectLabel)
	if err != nil {
		return nil, err
	}
	found := map[string][]string{}
	for _, v := range volumes {
		if checkout, ok := projects[v.Labels[composeProjectLabel]]; ok {
			found[checkout] = append(found[checkout], v.Name)
		}
	}
	var out []GoneCheckoutVolumes
	for checkout, names := range found {
		slices.Sort(names)
		out = append(out, GoneCheckoutVolumes{Checkout: checkout, Volumes: names})
	}
	slices.SortFunc(out, func(a, b GoneCheckoutVolumes) int { return strings.Compare(a.Checkout, b.Checkout) })
	return out, nil
}

// coopRunProjectName is a per-run Compose project name (ComposeProjectFor with an owner), capturing
// the workspace digest ComposeProject puts in it.
var coopRunProjectName = regexp.MustCompile(`^coop-[a-z0-9_-]*-([0-9a-f]{8})-run-[0-9a-f]{8}$`)

// runProjectOfScope reports whether project is a per-run project of the workspace whose supervisor
// scope is scope, without knowing that workspace: ComposeProject names it by the first 8 hex digits
// of the same digest its scope starts with (workspaceScope).
func runProjectOfScope(scope, project string) bool {
	m := coopRunProjectName.FindStringSubmatch(project)
	return m != nil && len(scope) >= 8 && m[1] == scope[:8]
}

// ReapDeadRunServices is ReapOrphanServices for every workspace, for the daily pass: a run's own
// services in a workspace nobody launches in again, such as a fork removed while they ran, were never
// removed. It takes the same proof, a supervisor of this host that is provably gone and a per-run
// project of the workspace that label names, and keeps a project any of whose containers still runs.
func ReapDeadRunServices(ctx context.Context, rt runtime.Runtime) (int, error) {
	host, err := thisHost()
	if err != nil {
		return 0, err
	}
	running, err := rt.RunningContainersLabeled(ctx, []string{composeProjectLabel}, composeProjectLabel)
	if err != nil {
		return 0, err
	}
	busy := map[string]bool{}
	for _, c := range running {
		busy[c.Labels[composeProjectLabel]] = true
	}
	return reapRunServices(ctx, rt, host, "", func(ref supervisorRef, project string) bool {
		return !busy[project] && runProjectOfScope(ref.scope, project)
	})
}

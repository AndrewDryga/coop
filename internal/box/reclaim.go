package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsimage"
	"github.com/AndrewDryga/coop/internal/gatewayimage"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Coop tags each image it builds by the definition it was built from, so an upgrade that changes
// that definition leaves the previous one TAGGED — `docker image prune` reclaims only dangling
// images, so those ~3 GB stay forever. Removing every other definition's image is not the answer
// either: a second installed Coop (another checkout, an older deployment) runs its own, and taking
// it would make the two rebuild each other's images in turn, which the per-definition tag prevents.
//
// So the rule is one boring sentence: after a successful build, remove the images of that same
// family which nothing has used for reclaimAfter and no container references. A Coop still in use
// touches its own image's record on every launch (markImageUsed), which is what keeps it. A rebuild
// of the SAME tag is the other case: it leaves the image it replaced untagged, out of that rule's
// sight, so removeReplacedImages takes that one when nothing uses it right after the build.
const (
	reclaimAfter   = 14 * 24 * time.Hour
	reclaimTimeout = 2 * time.Minute
	// leftoverTimeout bounds the removal of what a build no longer needs, which runs even after the
	// build itself was interrupted.
	leftoverTimeout = time.Minute
	imageUseDirName = "image-use"
)

// interruptedLeftoverTimeout is what is left of leftoverTimeout once the build is interrupted: enough
// for a daemon that answers, while one that does not cannot hold the command after Ctrl-C. A variable
// so a test need not wait it out.
var interruptedLeftoverTimeout = 15 * time.Second

// reclaimFamilies are the image repositories Coop builds and may therefore remove. An operator's
// own COOP_BASE_IMAGE is never one of them, whatever it is tagged.
const retiredClientRepository = "coop-clients"

var reclaimFamilies = []string{ManagedBaseRepository, retiredClientRepository, gatewayimage.Repository, toolchainRepository, filesystemImageRepository}

// filesystemImageRepository is where the filesystem protection helper is built, tagged by its sources.
var filesystemImageRepository, _, _ = strings.Cut(fsimage.Tag(), ":")

// derivedImageLabel marks an image Coop built from a project's own box Dockerfile, with the project
// it was built for as the value. Those images are tagged per definition like the shared families
// (`<project>-filtered:<16 hex>`), so they accumulate the same way — but their repository is the
// PROJECT's name, which says nothing about who built it. The label is what makes one Coop's to
// remove: a `my-app-filtered` image an operator built by hand carries none and is never a candidate.
// An open-mode project build (`coop-<folder>`) carries it too, with that repository as the value, so
// its rebuild can tell the image it untagged was Coop's.
const derivedImageLabel = "coop.derived"

// derivedImageTagSuffix is what `filteredProjectTag` appends to a project's name.
const derivedImageTagSuffix = "-filtered"

// derivedImageProject names the project a derived image was built for, or "" when img is not one.
func derivedImageProject(img string) string {
	repository, tag, ok := strings.Cut(img, ":")
	if !ok || len(tag) != 16 || strings.Trim(tag, "0123456789abcdef") != "" {
		return ""
	}
	if strings.Contains(repository, "/") {
		return "" // a registry path is somebody else's; Coop's own names never have one
	}
	project, ok := strings.CutSuffix(repository, derivedImageTagSuffix)
	if !ok || project == "" {
		return ""
	}
	return project
}

func imageUsePath(cfg *config.Config, img string) string {
	return filepath.Join(cfg.LocalHome(), imageUseDirName, safeImageFileName(img))
}

// markImageUsed records that this launch used img, so a later build keeps it. Only an image Coop
// itself builds is recorded: an operator's own image is not Coop's to reclaim, so its use is not
// Coop's to track. Best-effort — a run must never fail over bookkeeping.
func markImageUsed(cfg *config.Config, img string) {
	if cfg == nil || cfg.LocalHome() == "" || !reclaimable(img) {
		return
	}
	path := imageUsePath(cfg, img)
	if os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err == nil {
		return
	}
	_ = os.WriteFile(path, []byte(img+"\n"), 0o644)
}

// reclaimable reports whether img is one Coop built and tagged by its definition — the only kind
// this file ever removes. A `:latest` or any other tag of those repositories is left alone: Coop
// does not create one, and an operator may be pinning it.
func reclaimable(img string) bool {
	if derivedImageProject(img) != "" {
		// Shape only. Whether this one is COOP's is a question for the runtime (the label), asked
		// before anything is removed; recording the use of an image that turns out to be an
		// operator's costs nothing.
		return true
	}
	repository, tag, ok := strings.Cut(img, ":")
	if !ok || len(tag) != 32 || strings.Trim(tag, "0123456789abcdef") != "" {
		return false
	}
	for _, family := range reclaimFamilies {
		if repository == family {
			return true
		}
	}
	return false
}

// reclaimCandidates lists the images this rule may weigh against keep: every tag of keep's shared
// family, or — for a project's derived image — only the ones carrying Coop's own label, since that
// repository is the project's name and anyone may have built into it.
func reclaimCandidates(ctx context.Context, rt runtime.Runtime, keep string) ([]string, error) {
	family, _, _ := strings.Cut(keep, ":")
	if project := derivedImageProject(keep); project != "" {
		return rt.ImageTagsLabeled(ctx, family, derivedImageLabel+"="+project)
	}
	tags, err := rt.ImageTags(ctx, family)
	if err == nil && family == ManagedBaseRepository && rt.IsDocker() {
		// Older binaries still update use records for this retired family.
		old, listErr := rt.ImageTags(ctx, retiredClientRepository)
		if listErr == nil {
			tags = append(tags, old...)
			sort.Strings(tags)
			tags = slices.Compact(tags)
		}
	}
	return tags, err
}

// reclaimSupersededImages removes the images of keep's family that nothing has used for
// reclaimAfter and no container references, and returns what it removed, in tag order. keep itself
// always stays, as does any image whose last use this Coop — or another one on this host — recorded
// recently. A runtime that cannot be asked what exists or what is running removes nothing: not
// knowing is never permission to delete.
func reclaimSupersededImages(ctx context.Context, rt runtime.Runtime, cfg *config.Config, keep string) ([]string, error) {
	if cfg == nil || cfg.LocalHome() == "" || !reclaimable(keep) {
		return nil, nil
	}
	markImageUsed(cfg, keep)
	tags, err := reclaimCandidates(ctx, rt, keep)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	cutoff := now.Add(-reclaimAfter)
	var removed []string
	var failures []error
	family, _, _ := strings.Cut(keep, ":")
	for _, tag := range tags {
		// A candidate is one of KEEP's own family. The queries above already narrow to it; this is
		// the same rule stated where the removal happens, so a looser query can never widen it.
		legacy := family == ManagedBaseRepository && strings.HasPrefix(tag, retiredClientRepository+":")
		if tag == keep || tag == cfg.BaseImage || tag == cfg.ImageOverride || !legacy && !strings.HasPrefix(tag, family+":") || !reclaimable(tag) {
			continue
		}
		info, err := os.Stat(imageUsePath(cfg, tag))
		switch {
		case err != nil:
			// Never recorded: an earlier Coop's image, an operator's own
			// `docker build --build-arg COOP_BASE_IMAGE=…`, or one that has not run yet.
			// An absent record is not evidence of disuse, so it is SEEDED here and judged by the
			// next build: this rule may only remove what it watched go unused.
			markImageUsed(cfg, tag)
			continue
		case info.ModTime().After(now):
			// A record dated in the future (a clock that jumped, a restored backup) would otherwise
			// read as fresh until that date arrives. Re-seed it to now and judge it from here.
			markImageUsed(cfg, tag)
			continue
		case info.ModTime().After(cutoff):
			continue // in use by a Coop on this host, however recently installed
		}
		used, err := rt.ImageInUse(ctx, tag)
		if err != nil {
			failures = append(failures, err)
			continue // unknown reads as in use
		}
		if used {
			continue
		}
		if err := rt.RemoveImage(ctx, tag); err != nil {
			// One image that cannot go — a child image still derived from it, a race with another
			// build — must not stop the rest of the scan.
			failures = append(failures, err)
			continue
		}
		_ = os.Remove(imageUsePath(cfg, tag))
		removed = append(removed, tag)
	}
	sort.Strings(removed)
	return removed, errors.Join(failures...)
}

// markLaunchImages records every image Coop built that this launch depends on: the box image it
// runs, the managed base a project image was built on, and — for a filtered run — the qualified
// client and gateway images that run was set up with. Recording the box image alone would miss
// exactly the ones a filtered host cannot rebuild cheaply.
func markLaunchImages(cfg *config.Config, images ...string) {
	for _, image := range images {
		markImageUsed(cfg, image)
	}
}

// clientImageTag and gatewayImageTag name the images a qualified filtered host was set up with,
// from the definition hashes its candidate recorded.
func clientImageTag(definition string) string { return familyTag(ManagedBaseRepository, definition) }

// gatewayImageTag is clientImageTag for the network helper.
func gatewayImageTag(source string) string { return familyTag(gatewayimage.Repository, source) }

func familyTag(family, definition string) string {
	if len(definition) < 32 {
		return ""
	}
	return family + ":" + definition[:32]
}

// leftoverContext is the context for removing what a build no longer needs. It outlives the build's
// own, by interruptedLeftoverTimeout at most.
func leftoverContext(build context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(build), leftoverTimeout)
	// Read here: the function below can still start after the removal is done.
	wait := interruptedLeftoverTimeout
	stop := context.AfterFunc(build, func() {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
			cancel()
		}
	})
	return ctx, func() { stop(); cancel() }
}

// removeReplacedImages removes images Coop built that no tag names any more: one a rebuild took its tag
// from, read only where Coop's ownership of that tag is proven, and one a failed project build never
// named. No tag-based reclaim will ever weigh either. Each goes once it really has no tag left (a cache
// hit keeps the tag on it, and anyone who tagged it since wants it) and no container, running or
// stopped, was created from it. An interrupted build removes its image too. It is best-effort: left
// holds the images that may still be there without a name, and timedOut says the runtime did not
// answer in time. Nothing finds those later, so the caller names them where they are news
// (imageLeftBehind).
func removeReplacedImages(ctx context.Context, rt runtime.Runtime, ids ...string) (left []string, timedOut bool) {
	ctx, cancel := leftoverContext(ctx)
	defer cancel()
	for _, id := range ids {
		if id == "" {
			continue
		}
		if untagged, err := rt.ImageUntagged(ctx, id); err != nil || !untagged {
			if ctx.Err() != nil {
				left = append(left, id)
			}
			continue
		}
		if used, err := rt.ImageInUse(ctx, id); err != nil || used || rt.RemoveImage(ctx, id) != nil {
			left = append(left, id)
		}
	}
	return left, ctx.Err() != nil
}

// imageLeftBehind tells the person about an image removeReplacedImages left. That call may not have
// learned whether a tag names the image, and removing a tagged one by its ID takes the tag too, so the
// line has the person look first.
func imageLeftBehind(rt runtime.Runtime, id string) string {
	cli := filepath.Base(rt.Name)
	return fmt.Sprintf("co:op could not finish removing an image it no longer needs: %s. If \"%s image ls --all\" lists it without a name, remove it with: %s image rm %s", id, cli, cli, id)
}

// ReclaimFilesystemImages is the reclaim for the filesystem protection helper's images. A launch
// builds that image inside its admission, where no build step runs the reclaim afterwards, so the
// daily pass runs it instead.
func ReclaimFilesystemImages(ctx context.Context, rt runtime.Runtime, cfg *config.Config) ([]string, error) {
	return reclaimSupersededImages(ctx, rt, cfg, fsimage.Tag())
}

// DropImageRecordsWithoutImages removes the image-use, image-meta and image-inputs records of
// images the runtime no longer has: one removed by hand, or with a deleted project. Only Coop's own
// reclaim removed a record before, so these outlived their images. A record is bookkeeping, and a
// missing one is never permission to remove an image (reclaimSupersededImages seeds it), so a
// record dropped for an image another daemon holds costs at most a fresh 14-day wait. A runtime that
// cannot list its images drops nothing.
func DropImageRecordsWithoutImages(ctx context.Context, rt runtime.Runtime, cfg *config.Config) (int, error) {
	if cfg == nil || cfg.LocalHome() == "" {
		return 0, nil
	}
	tags, err := rt.LocalImageTags(ctx)
	if err != nil {
		return 0, err
	}
	present := map[string]bool{}
	for _, tag := range tags {
		present[safeImageFileName(tag)] = true
		// A record names an image as Coop spelled it, and a project image has no tag of its own.
		if image, ok := strings.CutSuffix(tag, ":latest"); ok {
			present[safeImageFileName(image)] = true
		}
	}
	dropped := 0
	var failures []error
	for _, kind := range []string{imageUseDirName, "image-meta", "image-inputs"} {
		dir := filepath.Join(cfg.LocalHome(), kind)
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !os.IsNotExist(err) {
				failures = append(failures, err)
			}
			continue
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || present[entry.Name()] {
				continue
			}
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				failures = append(failures, err)
				continue
			}
			dropped++
		}
	}
	return dropped, errors.Join(failures...)
}

// reclaimAfterBuild is the reclaim a successful build runs, with its own bounded deadline. previous
// is the image keep named before the build, when Coop built that one under it ("" otherwise), and
// goes as removeReplacedImages says. It speaks only when it actually reclaimed a tagged image, or when
// the runtime did not answer in time about previous, which no later build asks about again. A build is
// not the place to report the rest of Coop's own housekeeping.
func reclaimAfterBuild(ctx context.Context, rt runtime.Runtime, cfg *config.Config, keep, previous string, out io.Writer, say func(string)) {
	ctx, cancel := context.WithTimeout(ctx, reclaimTimeout)
	defer cancel()
	tell := func(line string) {
		switch {
		case say != nil:
			say(line)
		case out != nil:
			fmt.Fprintln(out, line)
		}
	}
	if left, timedOut := removeReplacedImages(ctx, rt, previous); timedOut {
		for _, id := range left {
			tell(imageLeftBehind(rt, id))
		}
	}
	removed, _ := reclaimSupersededImages(ctx, rt, cfg, keep)
	if len(removed) == 0 {
		return
	}
	tell(fmt.Sprintf("Reclaimed %s no run has used in %d days: %s",
		ui.Count(len(removed), "superseded image"), int(reclaimAfter.Hours()/24), strings.Join(removed, ", ")))
}

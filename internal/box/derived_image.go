package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/randid"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A filtered box may run a project's OWN box image — but only one this host can
// prove is the locked client image plus the project's own layers. The project's
// Dockerfile is built with COOP_BASE_IMAGE pointing at the locked image, through
// the ordinary project build path, and then two proofs stand between that image
// and the launch. NEITHER reads the Dockerfile: a `FROM` line is a claim about
// what was built, and this file only accepts evidence from the built image.
//
//  1. Derivation — the locked image's rootfs layer chain must be a PREFIX of the
//     built image's (`proveDerivedImage`). Layers are content addresses, so this
//     is what "built on top of exactly that image" means.
//  2. Pinned clients — every locked client's launcher, its exec entry points and
//     its required native executables must be byte-identical in both images
//     (`provePinnedClients`), read out of a container that is created and never
//     started. Adding tools passes; replacing, wrapping or deleting a pinned
//     client is refused by name.
//
// The host qualification keeps naming the LOCKED image. The derived image is
// never recorded as qualified: it inherits nothing except through these proofs,
// re-run on every launch.

// maxPinnedClientBytes bounds one pinned entry point. The native client binaries
// are a few hundred megabytes; anything past this is not one of them.
const maxPinnedClientBytes = 512 << 20

// The installed npm tree is much larger than one launcher, but still finite.
// Hash the stream instead of retaining it in memory.
const maxPinnedClientTreeBytes = 4 << 30

// filteredProjectDockerfile returns the repo-relative box Dockerfile a filtered
// launch needs an explicit build of, or "" when the project has none and the locked client image
// runs as-is. A `box.dockerfile` naming a file that is not there is "none", the
// same answer the ordinary build path gives it.
func filteredProjectDockerfile(repo string) string {
	if repo == "" {
		return ""
	}
	rel := project.DockerfilePath(repo)
	if !fileExists(filepath.Join(repo, rel)) {
		return ""
	}
	return rel
}

// filteredProjectTag names what a filtered build produces: this checkout's own name, marked filtered,
// plus the identity of the locked client image it was built on. Ordinary and filtered builds never
// write the same tag, a new locked image (new clients, new base) gets its own build, and two checkouts
// with one folder name never share a tag and take turns rebuilding over each other.
func filteredProjectTag(repo, lockedImage string) string {
	sum := sha256.Sum256([]byte(lockedImage))
	return FilteredProjectImageName(repo) + ":" + hex.EncodeToString(sum[:])[:16]
}

// FilteredProjectImageName is the image name every filtered build of repo is tagged under.
func FilteredProjectImageName(repo string) string { return ComposeProject(repo) + "-filtered" }

// filteredProjectImage consumes an approved build, never executing repository build instructions:
// admission does any automatic rebuild, before the launch gets here. Both results are empty without
// a project Dockerfile: the locked image runs as-is.
func filteredProjectImage(ctx context.Context, cfg *config.Config, docker filteredDocker, store *networkstate.Store, spec RunSpec, candidate networkstate.CandidateSpec, sections *launchSections) (image, imageTag string, err error) {
	if spec.Login || spec.ControllerJob {
		return "", "", nil // sign-in uses the locked client, never the project's build instructions
	}
	repo := projectPolicyRepo(spec)
	// The PROJECT's Dockerfile, not the workspace's: a remote session's box
	// mounts a fork of this project, and what defines the box belongs to the
	// directory a human approved, not to the copy an agent has been writing in.
	dfRel := filteredProjectDockerfile(repo)
	if dfRel == "" {
		return "", "", nil
	}
	definition, _, closure, err := lockedImageDefinition(agents.ClientPlatform{
		OS: candidate.Runtime.OS, Architecture: candidate.Runtime.Architecture, Libc: candidate.Libc})
	if err != nil {
		return "", "", err
	}
	// Docker cannot build FROM an image ID, so the build gets the locked image's
	// pinned tag — and this resolves that tag to the qualified ID first, so a
	// replaced tag is caught here rather than deep inside a build. The layer
	// proof below is the backstop either way.
	if id, _, err := docker.Image(ctx, definition.Tag); err != nil || id != candidate.ClientImage {
		return "", "", errors.New("the images this host was set up with disappeared while the box was starting — run it again")
	}
	tag := filteredProjectTag(repo, candidate.ClientImage)
	entries, err := buildContextSelection(ctx, repo)
	if err != nil {
		return "", "", fmt.Errorf("reading the build context of this project's %s: %w", dfRel, err)
	}
	// Approval binds all staged inputs, including copied scripts, not just the Dockerfile.
	if store != nil {
		tree, err := contextDigest(ctx, repo, entries, nil)
		if err != nil {
			return "", "", fmt.Errorf("reading the build context of this project's %s: %w", dfRel, err)
		}
		if image := store.ApprovedProjectBuild(tag, projectBuildInputs(tree, candidate, closure, definition.Tag, tag, dfRel)); image != "" {
			if id, _, err := docker.Image(ctx, image); err == nil && id == image {
				if err := proveDerivedImage(ctx, docker, store, candidate.ClientImage, image, closure, dfRel); err != nil {
					return "", "", err
				}
				if !spec.Quiet && (spec.CapturedEgress == nil || spec.CapturedEgress.reportedBuild != image) {
					sections.setupHeading("Project box")
					ui.Note("  Using %s", ui.SafeInline(dfRel))
					ui.Pass("Unchanged since it was built")
				}
				return image, tag, nil
			}
		}
	}
	return "", "", fmt.Errorf("this project's %s has no explicit build for its current inputs and client image — review the Dockerfile and copied build files, then run '%s' on the host; project builds use ordinary networking, not the run's network restrictions", dfRel, projectBuildCommand(cfg, repo))
}

// BuildFilteredProject is the host-only construction path behind `coop build --egress filtered`, and
// the only path that can approve new files. Network setup builds only embedded Coop sources. A build
// approval is separate from project network permissions and cannot grant access.
// The change it reports is to the project's own filtered image: without a project Dockerfile there
// is none, since the locked client image is tagged by its definition and never replaced in place.
func BuildFilteredProject(ctx context.Context, rt runtime.Runtime, cfg *config.Config, repo string, out, errOut io.Writer) (ImageChange, error) {
	return buildFilteredProjectWith(ctx, rt, cfg, repo, out, errOut, func(rt runtime.Runtime, docker filteredDocker, store *networkstate.Store, repo string, candidate networkstate.CandidateSpec) (ImageChange, error) {
		if filteredProjectDockerfile(repo) == "" {
			return ImageChange{}, nil // setup prepared the locked image; there are no project instructions
		}
		return buildFilteredProject(ctx, rt, cfg, docker, store, repo, candidate, errOut)
	})
}

// lockedProjectBuild is one build's own work, given the project's lock and a current host proof.
type lockedProjectBuild func(rt runtime.Runtime, docker filteredDocker, store *networkstate.Store, repo string, candidate networkstate.CandidateSpec) (ImageChange, error)

func buildFilteredProjectWith(ctx context.Context, rt runtime.Runtime, cfg *config.Config, repo string, out, errOut io.Writer, build lockedProjectBuild) (ImageChange, error) {
	if errOut == nil {
		errOut = io.Discard
	}
	if err := checkFilteredRuntime(rt); err != nil {
		return ImageChange{}, err
	}
	// No setup record can match COOP_IMAGE, so without this refusal the build would run the whole
	// host setup and then ask to run it again.
	if err := checkFilteredSupport(cfg); err != nil {
		return ImageChange{}, err
	}
	rt, err := rt.FreezeCompose(ctx)
	if err != nil {
		return ImageChange{}, err
	}
	canonical, _, root, exposed, _, err := networkProjectInputs(cfg, repo)
	if err != nil {
		return ImageChange{}, err
	}
	store, err := networkstate.Open(root, exposed)
	if err != nil {
		return ImageChange{}, err
	}
	defer store.Close()
	endpoint, daemon := rt.ComposeBinding()
	docker, err := runtime.BindDockerForSetup(ctx, rt, endpoint, daemon)
	if err != nil {
		return ImageChange{}, err
	}
	defer docker.Close()
	var change ImageChange
	err = store.LockProjectBuild(ctx, canonical, func() {
		fmt.Fprintln(errOut, "Waiting for another build of this project to finish…")
	}, func() error {
		qualification, err := ensureNetworkQualification(ctx, func() (*networkstate.Qualification, error) {
			return projectBuildQualification(ctx, docker, store, egress.Snapshot{Mode: egress.Filtered})
		}, func(ctx context.Context) error {
			_, err := SetupNetwork(ctx, cfg, rt, out, errOut)
			return err
		})
		if err != nil {
			return err
		}
		change, err = build(rt, docker, store, canonical, qualification.Candidate)
		return err
	})
	return change, err
}

// A build uses FROM by tag. An older image can still exist by ID after the
// tag moves, so only a qualification for the current tag can skip setup.
func projectBuildQualification(ctx context.Context, docker *runtime.Docker, store *networkstate.Store, policy egress.Snapshot) (*networkstate.Qualification, error) {
	binding := networkRuntimeBinding(docker.Info(), docker.Endpoint())
	definition, _, _, err := lockedImageDefinition(agents.ClientPlatform{OS: binding.OS, Architecture: binding.Architecture, Libc: "glibc"})
	if err != nil {
		return nil, err
	}
	id, _, err := docker.Image(ctx, definition.Tag)
	if errors.Is(err, runtime.ErrDockerImageMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return currentQualification(ctx, docker, store, policy, id)
}

func buildFilteredProject(ctx context.Context, rt runtime.Runtime, cfg *config.Config, docker filteredDocker, store *networkstate.Store, repo string, candidate networkstate.CandidateSpec, errOut io.Writer) (ImageChange, error) {
	dfRel := filteredProjectDockerfile(repo)
	entries, err := buildContextSelection(ctx, repo)
	if err != nil {
		return ImageChange{}, &StageError{Err: err}
	}
	dir, digest, cleanup, err := stageContextEntries(ctx, repo, entries)
	if err != nil {
		return ImageChange{}, &StageError{Err: err}
	}
	defer cleanup()
	prepared := &PreparedProjectBuild{repo: repo, dockerfile: dfRel, dir: dir, digest: digest, entries: entries, settings: projectBuildSettings()}
	return buildPreparedFilteredProject(ctx, rt, cfg, docker, store, prepared, candidate, errOut)
}

func buildPreparedFilteredProject(ctx context.Context, rt runtime.Runtime, cfg *config.Config, docker filteredDocker, store *networkstate.Store, prepared *PreparedProjectBuild, candidate networkstate.CandidateSpec, errOut io.Writer) (ImageChange, error) {
	if err := prepared.verifySnapshot(ctx); err != nil {
		return ImageChange{}, err
	}
	if errOut == nil {
		errOut = io.Discard
	}
	if prepared.settings != projectBuildSettings() {
		return ImageChange{}, errors.New("project build settings changed after review — run it again")
	}
	dfRel := prepared.dockerfile
	definition, _, closure, err := lockedImageDefinition(agents.ClientPlatform{
		OS: candidate.Runtime.OS, Architecture: candidate.Runtime.Architecture, Libc: candidate.Libc})
	if err != nil {
		return ImageChange{}, err
	}
	id, _, err := docker.Image(ctx, definition.Tag)
	if err != nil && !errors.Is(err, runtime.ErrDockerImageMissing) {
		return ImageChange{}, fmt.Errorf("check the client image before building: %w", err)
	}
	if err != nil || id != candidate.ClientImage {
		return ImageChange{}, errors.New("the client image changed during the build check — retry the build")
	}
	tag := filteredProjectTag(prepared.repo, candidate.ClientImage)
	inputs := projectBuildInputs(prepared.digest, candidate, closure, definition.Tag, tag, dfRel)
	project, err := canonicalProjectDir(prepared.repo)
	if err != nil {
		return ImageChange{}, err
	}
	review := projectBuildReview(prepared.digest, candidate.Runtime.DaemonID, dfRel)
	if prepared.automatic {
		// The last word on running instructions with no person present, on the very bytes about to
		// build: snapshot verified above, kept outside every mount.
		if !store.ProjectBuildReviewed(project, review) {
			reason := withProjectBuildChange("project build inputs or settings changed since the explicit build", store, project, prepared.files, false)
			return ImageChange{}, &ProjectBuildRequired{Dockerfile: dfRel, Reason: reason}
		}
	} else if dockerfile, err := readRepositoryRegularFileNoFollow(prepared.dir, dfRel, imageInputFileLimit); err == nil {
		// A person's build is the moment to say the approval it records covers more than the image reads.
		if n := uncopiedContextFiles(dockerfile, prepared.entries, filepath.ToSlash(dfRel)); n >= broadContextFiles {
			fmt.Fprintf(errOut, "The build context holds %s that %s never copies, and a change to any of them asks for another build. List only what it copies in %s.\n",
				ui.Count(n, "file"), dfRel, dfRel+".dockerignore")
		}
	}
	if prepared.starting != nil {
		prepared.starting()
	}
	// What the tag names now, which this build untags when the project's Dockerfile changed. The tag
	// is the project's own name, which anyone may build into, so only an image carrying Coop's mark
	// for this project counts as Coop's.
	previous := ""
	if project := derivedImageProject(tag); project != "" {
		if id, labels, err := docker.Image(ctx, tag); err == nil && labels[derivedImageLabel] == project {
			previous = id
		}
	}
	// The build leaves its image unnamed, and only an image that passes every check below takes the
	// project's tag. Until then the image is this build's alone, so any failure removes it unless a tag
	// or a container holds it: a refused build leaves neither a tag nor an image behind.
	built, err := buildStagedProjectOnBase(ctx, rt, prepared.dir, prepared.entries, dfRel, prepared.repo, tag, definition.Tag, prepared.automatic, prepared.lease, errOut)
	if err != nil {
		// A staged file Coop refuses to build from is refused before the builder runs, and again on the
		// same files, so it is remembered like a refusal of the image.
		rememberRefusal(store, project, tag, inputs, err)
		if ctx.Err() == nil {
			err = withMissingCopy(err, prepared.repo, prepared.dir, dfRel)
		}
		return ImageChange{}, fmt.Errorf("this project's %s did not build on coop's client image: %w", dfRel, err)
	}
	named := false
	defer func() {
		if !named {
			// Whatever keeps it, such as a proof container that could not be removed either, no later
			// pass finds this image.
			left, _ := removeReplacedImages(ctx, rt, built)
			for _, id := range left {
				fmt.Fprintln(errOut, imageLeftBehind(rt, id))
			}
		}
	}()
	if id, _, err := docker.Image(ctx, built); err != nil || id != built {
		return ImageChange{}, fmt.Errorf("the image %s built from this project's %s cannot be read back — run it again", tag, dfRel)
	}
	// The check copies the clients out of the image, which can take over a minute on a busy computer.
	fmt.Fprintln(errOut, "Checking that the new image still has co:op's agent clients...")
	if err := proveDerivedImage(ctx, docker, store, candidate.ClientImage, built, closure, dfRel); err != nil {
		rememberRefusal(store, project, tag, inputs, err)
		return ImageChange{}, err
	}
	if prepared.settings != projectBuildSettings() {
		return ImageChange{}, errors.New("project build settings changed during the build — run it again")
	}
	shown, err := prepared.reviewFiles(ctx)
	if err != nil {
		return ImageChange{}, err
	}
	if err := docker.TagImage(ctx, built, tag); err != nil {
		return ImageChange{}, fmt.Errorf("the image built from this project's %s could not be tagged %s — run it again", dfRel, tag)
	}
	named = true
	// Bind what was actually staged, not a later read of a concurrently edited checkout. Only a
	// person's build can change what counts as approved: an automatic one matched it above, so writing
	// it again only tells a waiting editor session that a build finished (EditorBoxStamp).
	err = store.ApproveBuildOf(networkstate.BuildOwner{Project: project, Daemon: candidate.Runtime.DaemonID}, tag, inputs, built)
	if err == nil {
		err = store.RecordProjectBuildReview(project, review, prepared.files)
		if err == nil {
			_ = store.RememberBuildText(project, false, networkstate.BuildComparison{Approval: review, Dockerfile: prepared.dockerfile, Files: shown})
		}
	}
	if err != nil {
		return ImageChange{}, fmt.Errorf("project image built, but its approval could not be saved: %w; fix host state permissions and run 'coop build --egress filtered' again", err)
	}
	// This project's own images are tagged by the client image they were built on, so a Coop
	// upgrade leaves the last one tagged behind. Only an explicit build reclaims predecessors.
	reclaimAfterBuild(ctx, rt, cfg, tag, previous, nil, func(line string) {
		fmt.Fprintln(errOut, line)
	})
	// A filtered box runs only an approved build, which carries Coop's mark, so the unmarked image
	// `previous` leaves out is not one a filtered box could be running.
	return ImageChange{Before: previous, After: built}, nil
}

// FilteredImageIdentity identifies the prepared image for an editor warm pool. It grants no
// launch authority: each cold box still proves its layers and clients. A parked box may be reused
// only while both its immutable image and the host-approved project inputs remain current.
func FilteredImageIdentity(ctx context.Context, rt runtime.Runtime, capture *CapturedEgress) (string, error) {
	_, id, err := FilteredImage(ctx, rt, capture)
	return id, err
}

// FilteredImageNotBuilt is FilteredImage's refusal when the image a filtered launch needs is not
// built for the project's current files and client image. Its text names the build.
type FilteredImageNotBuilt struct{ Reason string }

func (e *FilteredImageNotBuilt) Error() string { return e.Reason }

// FilteredImage is the image a filtered launch under capture runs: the name it goes by (the locked
// client image's tag, or the project build's) and its ID, both from the capture's qualification.
func FilteredImage(ctx context.Context, rt runtime.Runtime, capture *CapturedEgress) (name, id string, err error) {
	if capture == nil || capture.Store == nil {
		return "", "", errors.New("filtered image identity requires a host capture")
	}
	if rt.AppleReady() {
		base := appleStockID(ctx, rt, capture.Store)
		if base == "" || capture.QualificationID != appleQualification+base || !appleQualified(capture.Store, capture.QualificationID) {
			return "", "", errors.New("the Apple Container setup changed")
		}
		if filteredProjectDockerfile(capture.Project) != "" {
			return appleProjectID(ctx, rt, capture.Store, capture.Project, base)
		}
		return appleBase(), base, nil
	}
	q, err := capture.Store.HoldQualification(ctx, capture.QualificationID)
	if err != nil {
		return "", "", err
	}
	docker, err := runtime.BindDocker(ctx, rt, q.Candidate.Runtime.Endpoint, q.Candidate.Runtime.DaemonID)
	if err != nil {
		return "", "", err
	}
	defer docker.Close()
	if capture.SessionID != "" {
		policy, err := capture.Policy()
		if err != nil {
			return "", "", err
		}
		q.Candidate, _, err = sessionLaunchQualification(ctx, docker, capture, policy, q.Candidate, "")
		if err != nil {
			return "", "", err
		}
	}
	definition, _, closure, err := lockedImageDefinition(agents.ClientPlatform{
		OS: q.Candidate.Runtime.OS, Architecture: q.Candidate.Runtime.Architecture, Libc: q.Candidate.Libc})
	if err != nil {
		return "", "", err
	}
	name, image := definition.Tag, q.Candidate.ClientImage
	if dfRel := filteredProjectDockerfile(capture.Project); dfRel != "" {
		entries, err := buildContextSelection(ctx, capture.Project)
		if err != nil {
			return "", "", err
		}
		tree, err := contextDigest(ctx, capture.Project, entries, nil)
		if err != nil {
			return "", "", err
		}
		name = filteredProjectTag(capture.Project, image)
		image = capture.Store.ApprovedProjectBuild(name, projectBuildInputs(tree, q.Candidate, closure, definition.Tag, name, dfRel))
		if image == "" {
			return "", "", &FilteredImageNotBuilt{fmt.Sprintf("review %s and its copied build files, then run 'coop build --egress filtered' on the host", dfRel)}
		}
	}
	if id, _, err = docker.Image(ctx, image); err != nil || id != image {
		return "", "", &FilteredImageNotBuilt{"the prepared filtered image is missing — run 'coop build --egress filtered' on the host"}
	}
	return name, image, nil
}

// FilteredImageName is the name of the image a filtered launch of repo runs: the tag of the project's
// own build when it has a box Dockerfile, else Coop's locked client image. It only reads the runtime,
// so a saved result can ask whether that name still stands for the image it was made on.
func FilteredImageName(ctx context.Context, rt runtime.Runtime, repo string) (string, error) {
	if rt.AppleReady() {
		if filteredProjectDockerfile(repo) == "" {
			return appleBase(), nil
		}
		return ImageForRepo(repo, appleBase(), ""), nil
	}
	docker, err := runtime.InspectDocker(ctx, rt)
	if err != nil {
		return "", err
	}
	defer docker.Close()
	binding := networkRuntimeBinding(docker.Info(), docker.Endpoint())
	definition, _, _, err := lockedImageDefinition(agents.ClientPlatform{OS: binding.OS, Architecture: binding.Architecture, Libc: "glibc"})
	if err != nil {
		return "", err
	}
	if filteredProjectDockerfile(repo) == "" {
		return definition.Tag, nil
	}
	client, _, err := docker.Image(ctx, definition.Tag)
	if err != nil {
		return "", err
	}
	return filteredProjectTag(repo, client), nil
}

// proveDerivedImage refuses everything the built image cannot show it inherited.
func proveDerivedImage(ctx context.Context, docker filteredDocker, store *networkstate.Store, locked, built string, closure agents.ClientClosure, dfRel string) error {
	if locked == "" || built == "" || locked == built {
		// The same image means the Dockerfile added nothing at all — and an image
		// that adds nothing was not built on anything either.
		return notDerived(dfRel)
	}
	if err := proveDerivedLayers(ctx, docker, locked, built, dfRel); err != nil {
		return err
	}
	return provePinnedClients(ctx, docker, store, locked, built, closure, dfRel)
}

// proveDerivedLayers reads both layer chains from the runtime. A derived image
// carries its base's layers, in order, before its own.
func proveDerivedLayers(ctx context.Context, docker filteredDocker, locked, built, dfRel string) error {
	unreadable := ui.CommandFailed("Cannot check this project's image",
		fmt.Sprintf("co:op could not compare the image this project's %s built with its own client image.", dfRel),
		[2]string{"", "Run it again, or run with --egress open."})
	lockedID, base, err := docker.ImageLayers(ctx, locked)
	if err != nil || lockedID != locked {
		return unreadable
	}
	builtID, layers, err := docker.ImageLayers(ctx, built)
	if err != nil || builtID != built {
		return unreadable
	}
	if len(layers) < len(base) {
		return notDerived(dfRel)
	}
	for i, layer := range base {
		if layers[i] != layer {
			return notDerived(dfRel)
		}
	}
	return nil
}

func notDerived(dfRel string) error {
	return refusedImage("this project's %s did not build on coop's client image — start it with `ARG COOP_BASE_IMAGE=coop-box` and `FROM ${COOP_BASE_IMAGE}`, or run with --egress open", dfRel)
}

// projectImageRefusal is a refusal the project's own files cause, which the same files would cause
// again: a proof that failed on what they built, or a file Coop will not build from, which it finds
// before any build runs. A proof that could not run, or Coop's own image failing, is not one.
type projectImageRefusal struct{ err error }

func (r *projectImageRefusal) Error() string { return r.err.Error() }
func (r *projectImageRefusal) Unwrap() error { return r.err }

func refusedImage(format string, a ...any) error {
	return &projectImageRefusal{err: fmt.Errorf(format, a...)}
}

// rememberRefusal saves why Coop refused these inputs when the project's own files caused it, so a
// launch on the same files says why, with the fix, instead of asking for a build that is refused
// again. It is only an explanation: failing to save it leaves the plain miss.
func rememberRefusal(store *networkstate.Store, project, tag, inputs string, err error) {
	var refusal *projectImageRefusal
	if errors.As(err, &refusal) {
		_ = store.RecordProjectBuildRefusal(project, tag, inputs, refusal.Error())
	}
}

// pinnedFile is one path a filtered launch will not accept a change to, and the
// client it belongs to — so a refusal names what was replaced, not just a path.
type pinnedFile struct{ path, owner string }

// pinnedClientFiles lists every entry point the qualification's clients run
// through: the absolute launcher coop installed, each element of its exec argv
// (the interpreter included — swapping node swaps the client), and the native
// executables the client requires. Paths are deduplicated in a stable order, so
// the codex CLI and its ACP adapter share one read of the binary they share.
func pinnedClientFiles(closure agents.ClientClosure) []pinnedFile {
	var files []pinnedFile
	seen := make(map[string]bool)
	add := func(path, owner string) {
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		files = append(files, pinnedFile{path: path, owner: owner})
	}
	for _, client := range closure.Clients {
		owner := fmt.Sprintf("%s's %s client", client.Provider, client.Client)
		add(client.Launcher(), owner)
		for _, arg := range client.Exec {
			add(arg, owner)
		}
		for _, executable := range client.RequiredExecutables {
			add(executable.Path, owner)
		}
	}
	return files
}

// provePinnedClients compares each pinned entry point in the built image against
// the same path in the locked one. A project that ADDS tools leaves every one of
// them untouched; one that replaces, wraps or deletes a client changes exactly
// these files.
func provePinnedClients(ctx context.Context, docker filteredDocker, store *networkstate.Store, locked, built string, closure agents.ClientClosure, dfRel string) error {
	files := pinnedClientFiles(closure)
	if len(files) == 0 {
		return errors.New("this host has no clients recorded by coop net setup — run 'coop net setup'")
	}
	pinned, err := imageFileDigests(ctx, docker, store, locked, files)
	if err != nil {
		return fmt.Errorf("co:op's own client image cannot be checked: %w — run 'coop net setup' again", err)
	}
	// A pinned entry point that cannot be read is a changed client, not a missing
	// answer: deleting one, or replacing it with a symlink or a directory, lands
	// here rather than on a digest that differs.
	observed, err := imageFileDigests(ctx, docker, store, built, files)
	if err != nil {
		return refusedImage("the image this project's %s built cannot be checked: %w — a filtered box runs only the clients that coop net setup checked on this host, so add your tools instead of changing them", dfRel, err)
	}
	for _, file := range files {
		if observed[file.path] != pinned[file.path] {
			return refusedImage("this project's %s changes %s at %s — a filtered box runs only the clients that coop net setup checked on this host, so add your tools instead of replacing them", dfRel, file.owner, file.path)
		}
	}
	pinnedTree, err := imageTreeDigest(ctx, docker, store, locked, closure.ClientRoot)
	if err != nil {
		return fmt.Errorf("coop's locked JavaScript clients cannot be checked: %w — run 'coop net setup' again", err)
	}
	observedTree, err := imageTreeDigest(ctx, docker, store, built, closure.ClientRoot)
	if err != nil {
		return refusedImage("the image this project's %s built cannot check the locked JavaScript clients: %w — add tools outside %s", dfRel, err, closure.ClientRoot)
	}
	if observedTree != pinnedTree {
		return refusedImage("this project's %s changes the locked JavaScript clients below %s — add tools outside co:op's client installation", dfRel, closure.ClientRoot)
	}
	return nil
}

// maxPinnedDigestImages bounds the memo below. A host has one locked image and a
// launch has one built image; more than a handful means something is churning,
// and dropping the memo is always safe.
const maxPinnedDigestImages = 4

// pinnedDigests remembers what a proof already read out of an image ID. An image
// ID is a content address, so the same ID is the same bytes — without this the
// loop would re-read the same few hundred megabytes for every box it starts.
var pinnedDigests struct {
	sync.Mutex
	images map[string]map[string]runtime.DockerFile
}

var pinnedTreeDigests struct {
	sync.Mutex
	trees map[string]runtime.DockerTree
}

// imageFileDigests identifies each pinned file inside one image, reading them
// out of a container that is created and NEVER started. Running anything from
// the image to describe itself would let a tampered image write its own proof.
func imageFileDigests(ctx context.Context, docker filteredDocker, store *networkstate.Store, image string, files []pinnedFile) (map[string]runtime.DockerFile, error) {
	if cached := cachedFileDigests(image, files); cached != nil {
		return cached, nil
	}
	// This host may have read this exact image id before, in another process.
	// Keep it in the process memo too, so a loop reads neither the image nor the
	// store again for the boxes that follow.
	if remembered := rememberedFileDigests(store, image, files); remembered != nil {
		storeFileDigests(image, remembered)
		return remembered, nil
	}
	ref, err := createImageProofContainer(ctx, docker, image)
	if ref.ID != "" {
		// Removed on every path, including a create that failed after submitting.
		// A removal that itself fails leaves one never-started container behind and
		// is not worth failing an otherwise complete proof over: the next proof's
		// prune takes it within the hour, though until then it keeps its image alive.
		defer removeImageProofContainer(ctx, docker, ref)
	}
	if err != nil {
		return nil, err
	}
	digests := make(map[string]runtime.DockerFile, len(files))
	for _, file := range files {
		digest, err := docker.FileDigest(ctx, ref, file.path, maxPinnedClientBytes)
		if err != nil {
			return nil, fmt.Errorf("%s at %s could not be read (%w)", file.owner, file.path, err)
		}
		digests[file.path] = digest
	}
	storeFileDigests(image, digests)
	rememberFileDigests(store, image, files, digests)
	return digests, nil
}

// imageProofLabel marks the never-started container a proof reads an image's files from; its value
// is that image.
const imageProofLabel = "coop.image.proof"

// staleImageProofAge is when a proof container is a leftover. A proof removes its container as it
// ends, but a killed proof leaves the container behind, and the container keeps its image alive past
// any rebuild that took the image's tag. A
// proof reads its files within minutes; none is still reading an hour on.
const staleImageProofAge = time.Hour

func createImageProofContainer(ctx context.Context, docker filteredDocker, image string) (runtime.DockerRef, error) {
	// Housekeeping on the way in: a daemon that cannot prune leaves the leftovers for the next proof.
	_ = docker.PruneContainers(ctx, imageProofLabel, staleImageProofAge)
	ref := runtime.DockerRef{Name: "coop-image-proof-" + randid.Hex(8),
		Labels: map[string]string{imageProofLabel: image}}
	id, err := docker.CreateContainer(ctx, runtime.DockerCreate{Ref: ref, Image: image, Command: []string{"true"}})
	ref.ID = id
	return ref, err
}

// removeImageProofContainer runs after an interrupt too: a proof container left behind would keep the
// image that the interrupted build then tries to remove.
func removeImageProofContainer(ctx context.Context, docker filteredDocker, ref runtime.DockerRef) {
	ctx, cancel := leftoverContext(ctx)
	defer cancel()
	_ = docker.RemoveContainer(ctx, ref)
}

func imageTreeDigest(ctx context.Context, docker filteredDocker, store *networkstate.Store, image, root string) (runtime.DockerTree, error) {
	key := image + "\x00" + root
	pinnedTreeDigests.Lock()
	tree, ok := pinnedTreeDigests.trees[key]
	pinnedTreeDigests.Unlock()
	if ok {
		return tree, nil
	}
	if store != nil {
		if remembered, ok := store.ImageTreeDigest(image, root); ok {
			tree = runtime.DockerTree{Size: remembered.Size, SHA256: remembered.SHA256}
			storeTreeDigest(key, tree)
			return tree, nil
		}
	}
	ref, err := createImageProofContainer(ctx, docker, image)
	if ref.ID != "" {
		defer removeImageProofContainer(ctx, docker, ref)
	}
	if err != nil {
		return runtime.DockerTree{}, err
	}
	tree, err = docker.TreeDigest(ctx, ref, root, maxPinnedClientTreeBytes)
	if err != nil {
		return runtime.DockerTree{}, err
	}
	storeTreeDigest(key, tree)
	if store != nil {
		_ = store.RememberImageTree(image, root, networkstate.ImageTree{Size: tree.Size, SHA256: tree.SHA256})
	}
	return tree, nil
}

func storeTreeDigest(key string, tree runtime.DockerTree) {
	pinnedTreeDigests.Lock()
	defer pinnedTreeDigests.Unlock()
	if len(pinnedTreeDigests.trees) >= maxPinnedDigestImages*2 {
		pinnedTreeDigests.trees = nil
	}
	if pinnedTreeDigests.trees == nil {
		pinnedTreeDigests.trees = make(map[string]runtime.DockerTree, maxPinnedDigestImages*2)
	}
	pinnedTreeDigests.trees[key] = tree
}

func cachedFileDigests(image string, files []pinnedFile) map[string]runtime.DockerFile {
	pinnedDigests.Lock()
	defer pinnedDigests.Unlock()
	digests, ok := pinnedDigests.images[image]
	if !ok {
		return nil
	}
	for _, file := range files {
		if _, ok := digests[file.path]; !ok {
			return nil // a different closure asks for paths this read never covered
		}
	}
	return digests
}

func storeFileDigests(image string, digests map[string]runtime.DockerFile) {
	pinnedDigests.Lock()
	defer pinnedDigests.Unlock()
	if len(pinnedDigests.images) >= maxPinnedDigestImages {
		pinnedDigests.images = nil
	}
	if pinnedDigests.images == nil {
		pinnedDigests.images = make(map[string]map[string]runtime.DockerFile, maxPinnedDigestImages)
	}
	pinnedDigests.images[image] = digests
}

// rememberedFileDigests is the DURABLE half of the memo: what this host already
// read out of this exact image id, kept in the owner-private store so the next
// process does not copy the same few hundred megabytes back out. Nothing here
// can make a changed file pass — a record is keyed by the image id and the exact
// path set, so anything missing, unreadable or foreign is a miss, and a miss
// reads the image.
func rememberedFileDigests(store *networkstate.Store, image string, files []pinnedFile) map[string]runtime.DockerFile {
	if store == nil {
		return nil
	}
	remembered := store.ImageFileDigests(image, pinnedPaths(files))
	if len(remembered) == 0 {
		return nil
	}
	digests := make(map[string]runtime.DockerFile, len(remembered))
	for path, file := range remembered {
		digests[path] = runtime.DockerFile{Mode: file.Mode, Size: file.Size, SHA256: file.SHA256}
	}
	return digests
}

// rememberFileDigests keeps what a read cost, for the next process. A memo that
// could not be written costs a re-read and nothing else: every store operation
// this launch actually depends on would fail on the same fault, and each of
// those is authority — this one is not.
func rememberFileDigests(store *networkstate.Store, image string, files []pinnedFile, digests map[string]runtime.DockerFile) {
	if store == nil {
		return
	}
	record := make(map[string]networkstate.ImageFile, len(digests))
	for path, file := range digests {
		record[path] = networkstate.ImageFile{Mode: file.Mode, Size: file.Size, SHA256: file.SHA256}
	}
	_ = store.RememberImageFiles(image, pinnedPaths(files), record)
}

func pinnedPaths(files []pinnedFile) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.path)
	}
	return paths
}

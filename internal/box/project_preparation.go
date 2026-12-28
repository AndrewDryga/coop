package box

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// ProjectBuildRequired is a preparation miss, not permission to run repository instructions. Approved
// says these exact files already have a person's approval, so rebuilding them runs nothing new; a
// final check on the staged snapshot still decides (buildPreparedFilteredProject). For any other miss
// only an explicitly eligible host caller may offer a build; other callers return the remedy.
type ProjectBuildRequired struct {
	Dockerfile string
	Reason     string
	Approved   bool
	// Refused says Coop refused these exact files, after a build or before one, and Reason is why, with
	// its fix. The same files would be refused again, so a launch at a terminal does not offer to build
	// them.
	Refused bool
	// Command builds these files for the person this process serves (BuildCommand), set where the
	// miss leaves this package. Empty is the plain coop build --egress filtered.
	Command string
	// Name is who cannot start (networkLaunchName), set with Command. Empty is "This box".
	Name string
}

// Error is the launch's refusal block: who cannot start and why, then the command that builds the
// files. The loop's status board reads the first line (tasks.forkStopNext), so it keeps the
// "<who> cannot start because this project's <Dockerfile> is not ready: " shape.
func (e *ProjectBuildRequired) Error() string {
	name := e.Name
	if name == "" {
		name = "This box"
	}
	reason := strings.TrimSuffix(e.Reason, ".")
	if e.Refused {
		return fmt.Sprintf("%s cannot start because co:op refused the last build of this project's box: %s\n\n  After you fix it, build it: %s", name, reason, e.BuildCommand())
	}
	return fmt.Sprintf("%s cannot start because this project's %s is not ready: %s\n\n  Review the Dockerfile and the files it copies, then build it: %s\n  The build uses ordinary networking, not the run's network restrictions.", name, e.Dockerfile, reason, e.BuildCommand())
}

// BuildCommand is the command a person runs on the host to build these files.
func (e *ProjectBuildRequired) BuildCommand() string {
	if e.Command == "" {
		return projectBuildCommandLine
	}
	return e.Command
}

// BrokenProjectFile is a project file that does not load. Nothing in it applies, and only a person can
// settle it, so to an editor session it is an answer about the box and not a failure to look.
type BrokenProjectFile struct{ Err error }

func (e *BrokenProjectFile) Error() string { return e.Err.Error() }
func (e *BrokenProjectFile) Unwrap() error { return e.Err }

// ErrProjectNotAdmitted is a session held on a broken file whose file loads again, while no admission of
// it has replaced the capture that only holds. A refusal of that admission went to the agent log.
var ErrProjectNotAdmitted = errors.New("the fixed project file has not been admitted")

func projectDockerfileForRun(spec RunSpec) string {
	if spec.Login || spec.ControllerJob {
		return ""
	}
	return filteredProjectDockerfile(projectPolicyRepo(spec))
}

// Readiness precedes host qualification and mount scanning. It grants nothing: the final launch
// still rereads inputs and proves the immutable image's derivation and pinned client bytes.
func checkFilteredProjectReadiness(ctx context.Context, docker filteredDocker, store *networkstate.Store, spec RunSpec, binding networkstate.RuntimeBinding) error {
	dfRel := projectDockerfileForRun(spec)
	if dfRel == "" {
		return nil
	}
	repo := projectPolicyRepo(spec)
	entries, err := buildContextSelection(ctx, repo)
	if err != nil {
		var refusal *projectImageRefusal
		if errors.As(err, &refusal) {
			// Files no build may start from, such as a linked ignore file. There is no tree to digest, so
			// nothing could be filed for them (rememberUnbuiltRefusal), and nothing needs to be: this
			// finds the same at every launch.
			return &ProjectBuildRequired{Dockerfile: dfRel, Reason: refusal.Error(), Refused: true}
		}
		return err
	}
	tree, files, err := contextDigestFiles(ctx, repo, entries, nil)
	if err != nil {
		return err
	}
	canonical, err := canonicalProjectDir(repo)
	if err != nil {
		return err
	}
	approved := store.ProjectBuildReviewed(canonical, projectBuildReview(tree, binding.DaemonID, dfRel))
	required := func(reason string) error {
		return &ProjectBuildRequired{Dockerfile: dfRel, Reason: reason, Approved: approved}
	}
	definition, _, closure, err := lockedImageDefinition(agents.ClientPlatform{OS: binding.OS, Architecture: binding.Architecture, Libc: "glibc"})
	if err != nil {
		return err
	}
	client, _, err := docker.Image(ctx, definition.Tag)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, runtime.ErrDockerImageMissing) {
			return required("co:op's current client image has not been prepared")
		}
		return err
	}
	tag := filteredProjectTag(repo, client)
	candidate := networkstate.CandidateSpec{Runtime: binding, ClientImage: client}
	inputs := projectBuildInputs(tree, candidate, closure, definition.Tag, tag, dfRel)
	image, reason := store.ProjectBuildStatus(tag, inputs)
	if image == "" {
		if refusal := store.ProjectBuildRefusal(tag, inputs); refusal != "" {
			// Not Approved even when a person approved these files: rebuilding them is no way forward.
			return &ProjectBuildRequired{Dockerfile: dfRel, Reason: refusal, Refused: true}
		}
		return required(withProjectBuildChange(reason, store, canonical, files, approved))
	}
	if id, _, err := docker.Image(ctx, image); err != nil || id != image {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, runtime.ErrDockerImageMissing) {
			return err
		}
		return required("the explicitly built project image is missing")
	}
	return nil
}

// rememberRefusalTimeout bounds RememberRefusedProjectBuild: it only explains a refusal the person is
// already reading, so a slow daemon must not hold that refusal back.
const rememberRefusalTimeout = 15 * time.Second

// RememberRefusedProjectBuild saves why a build of the project's files was refused before it ran
// anything, such as a Dockerfile that is a link (`coop build --egress filtered` in PlanBuild, or a
// thread's /build saving the files for review), as it saves a refusal made after the image was built
// (buildPreparedFilteredProject): a launch on the same files then says why, with the fix, instead of
// asking for this build again. An error the project's files did not cause is ignored. It returns the
// reason, saved or not, for a caller with a person to tell, and "" for an error it ignored.
func RememberRefusedProjectBuild(ctx context.Context, rt runtime.Runtime, cfg *config.Config, spec RunSpec, refusal error) string {
	var refused *projectImageRefusal
	if projectPolicyRepo(spec) == "" || !errors.As(refusal, &refused) {
		return ""
	}
	saveRefusedProjectBuild(ctx, rt, cfg, spec, refused)
	return refused.Error()
}

// saveRefusedProjectBuild only explains, so a step it cannot take, such as a daemon that is gone or a
// client image not prepared yet, leaves the plain miss and no word of its own.
func saveRefusedProjectBuild(ctx context.Context, rt runtime.Runtime, cfg *config.Config, spec RunSpec, refused *projectImageRefusal) {
	ctx, cancel := context.WithTimeout(ctx, rememberRefusalTimeout)
	defer cancel()
	canonical, err := canonicalProjectDir(projectPolicyRepo(spec))
	if err != nil {
		return
	}
	root, err := NetworkStatePath()
	if err != nil {
		return
	}
	exposed, err := networkExposureRoots(cfg, spec)
	if err != nil {
		return
	}
	store, err := networkstate.Open(root, exposed)
	if err != nil {
		return
	}
	defer store.Close()
	docker, err := runtime.InspectDocker(ctx, rt)
	if err != nil {
		return
	}
	defer docker.Close()
	rememberUnbuiltRefusal(ctx, docker, store, canonical, networkRuntimeBinding(docker.Info(), docker.Endpoint()), refused)
}

// rememberUnbuiltRefusal files refusal under the tag and inputs checkFilteredProjectReadiness looks up
// for repo, found the way it finds them, so the next launch on these files reads it.
func rememberUnbuiltRefusal(ctx context.Context, docker filteredDocker, store *networkstate.Store, repo string, binding networkstate.RuntimeBinding, refusal error) {
	dfRel := filteredProjectDockerfile(repo)
	if dfRel == "" {
		return // a launch with no box Dockerfile never asks for a project build
	}
	entries, err := buildContextSelection(ctx, repo)
	if err != nil {
		return // a refusal here, a linked ignore file, is one readiness finds again by itself
	}
	tree, err := contextDigest(ctx, repo, entries, nil)
	if err != nil {
		return
	}
	definition, _, closure, err := lockedImageDefinition(agents.ClientPlatform{OS: binding.OS, Architecture: binding.Architecture, Libc: "glibc"})
	if err != nil {
		return
	}
	client, _, err := docker.Image(ctx, definition.Tag)
	if err != nil {
		return
	}
	tag := filteredProjectTag(repo, client)
	candidate := networkstate.CandidateSpec{Runtime: binding, ClientImage: client}
	rememberRefusal(store, repo, tag, projectBuildInputs(tree, candidate, closure, definition.Tag, tag, dfRel), refusal)
}

// PreparedProjectBuild owns one inert, sanitized snapshot under the owner-private network root,
// outside every mount. It is short-lived, non-concurrent and consumed at most once after consent, or
// after its digest proves a person already approved these files (automatic).
type PreparedProjectBuild struct {
	repo, dockerfile, dir, digest, settings string
	entries                                 []contextEntry
	files                                   map[string]string // each staged entry's digest, as last verified
	consumed                                bool
	automatic                               bool   // no person started this build, so it builds only approved files
	starting                                func() // called once it has decided to run the builder
	lease                                   *os.File
	cleanupDir                              string
}

func (b *PreparedProjectBuild) Dockerfile() string { return b.dockerfile }
func (b *PreparedProjectBuild) Directory() string  { return b.dir }

func (b *PreparedProjectBuild) verifySnapshot(ctx context.Context) error {
	return b.verifyFiles(ctx, nil)
}

func (b *PreparedProjectBuild) verifyFiles(ctx context.Context, read func(contextEntry, io.Reader) error) error {
	// Include every saved entry, not a second sanitized selection that could hide new files.
	var entries []contextEntry
	err := filepath.WalkDir(b.dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(b.dir, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() && info.Mode().Perm() != 0o755 {
			return errors.New("saved build snapshot directory permissions changed — run it again")
		}
		if info.Mode().IsRegular() && info.Mode().Perm() != contextFileMode(info.Mode()) {
			return errors.New("saved build snapshot file permissions changed — run it again")
		}
		e := contextEntry{rel: rel, mode: info.Mode(), file: info}
		if info.Mode()&fs.ModeSymlink != 0 {
			e.target, err = os.Readlink(path)
			if err != nil {
				return err
			}
		} else if !info.IsDir() && !info.Mode().IsRegular() {
			return errors.New("saved build snapshot contains an unsupported file")
		}
		entries = append(entries, e)
		return nil
	})
	if err != nil {
		return err
	}
	digest, files, err := contextDigestFiles(ctx, b.dir, entries, read)
	if err != nil {
		return err
	}
	if digest != b.digest {
		return errors.New("the saved build snapshot changed after preparation — run it again")
	}
	b.files = files
	return nil
}

// SetupBuildDigest binds the preview's generated toolchain to this checkout
// and build settings. Only the three files shown by setup can enter the build.
func SetupBuildDigest(ctx context.Context, repo, mirror, runtimeName string) string {
	entries, err := buildContextSelection(ctx, mirror)
	if err != nil || len(entries) != 4 || filteredProjectDockerfile(mirror) != project.DefaultDockerfile {
		return ""
	}
	for _, entry := range entries {
		switch filepath.ToSlash(entry.rel) {
		case ".agent", project.DefaultDockerfile, project.DefaultDockerfile + ".dockerignore", ".tool-versions":
		default:
			return ""
		}
	}
	digest, err := contextDigest(ctx, mirror, entries, nil)
	if err != nil {
		return ""
	}
	return setupBuildDigest(repo, project.DefaultDockerfile, digest, projectBuildSettings(), runtimeName)
}

func setupBuildDigest(repo, dockerfile, digest, settings, runtimeName string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{repo, dockerfile, digest, settings, runtimeName}, "\x00"))))
}

// MatchesSetup checks the captured, private copy. Build verifies that same copy
// again and never reselects inputs from the working tree.
func (b *PreparedProjectBuild) MatchesSetup(digest, runtimeName string) bool {
	return digest != "" && digest == setupBuildDigest(b.repo, b.dockerfile, b.digest, b.settings, runtimeName)
}

func PrepareFilteredProjectBuild(ctx context.Context, cfg *config.Config, spec RunSpec) (*PreparedProjectBuild, error) {
	repo, err := canonicalProjectDir(projectPolicyRepo(spec))
	if err != nil {
		return nil, err
	}
	root, err := NetworkStatePath()
	if err != nil {
		return nil, err
	}
	exposed, err := networkExposureRoots(cfg, spec)
	if err != nil {
		return nil, err
	}
	store, err := networkstate.Open(root, exposed)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	return snapshotProjectBuild(ctx, store.Path(), repo)
}

// snapshotProjectBuild stages what repo's build would read under parent, the owner-private network
// root, and hashes exactly what it wrote.
func snapshotProjectBuild(ctx context.Context, parent, repo string) (*PreparedProjectBuild, error) {
	dfRel := filteredProjectDockerfile(repo)
	if dfRel == "" {
		return nil, errors.New("this project no longer has a box Dockerfile — run it again")
	}
	private, lease, err := newProjectReviewSnapshot(ctx, parent)
	if err != nil {
		return nil, err
	}
	prepared := &PreparedProjectBuild{cleanupDir: private, lease: lease}
	ready := false
	defer func() {
		if !ready {
			_ = prepared.Close()
		}
	}()
	entries, err := buildContextSelection(ctx, repo)
	if err != nil {
		return nil, &StageError{Err: err}
	}
	dir, digest, _, err := stageContextEntriesUnder(ctx, repo, entries, private)
	if err != nil {
		return nil, &StageError{Err: err}
	}
	if err := validateProjectBuildFiles(dir, entries, dfRel); err != nil {
		return nil, &StageError{Err: err}
	}
	dockerfile, err := readRepositoryRegularFileNoFollow(dir, dfRel, imageInputFileLimit)
	if err != nil {
		return nil, &StageError{Err: err}
	}
	if err := refuseCopiedProjectFile(dockerfile, dfRel); err != nil {
		return nil, err
	}
	prepared.repo, prepared.dockerfile, prepared.dir = repo, dfRel, dir
	prepared.digest, prepared.entries, prepared.settings = digest, entries, projectBuildSettings()
	ready = true
	return prepared, nil
}

func (b *PreparedProjectBuild) Close() error {
	if b == nil || b.dir == "" && b.cleanupDir == "" {
		return nil
	}
	if b.lease != nil {
		// Closing our copy preserves an inherited child's lock; explicit LOCK_UN would not.
		if err := b.lease.Close(); err != nil {
			return err
		}
		b.lease = nil
	}
	if b.cleanupDir != "" {
		root, custody, err := projectReviewCustody(context.Background(), filepath.Dir(b.cleanupDir))
		if err != nil {
			return err
		}
		defer root.Close()
		defer custody.Close()
		_, err = reapProjectReviewSnapshot(root, filepath.Base(b.cleanupDir))
		if err == nil {
			b.dir, b.cleanupDir = "", ""
		}
		return err
	}
	err := os.RemoveAll(b.dir)
	if err == nil {
		b.dir = ""
	}
	return err
}

func (b *PreparedProjectBuild) Build(ctx context.Context, rt runtime.Runtime, cfg *config.Config, out, errOut io.Writer) error {
	_, err := b.BuildImage(ctx, rt, cfg, out, errOut)
	return err
}

// BuildImage also reports image replacement to the explicit host build,
// which reconnects supervised editors using the old image.
func (b *PreparedProjectBuild) BuildImage(ctx context.Context, rt runtime.Runtime, cfg *config.Config, out, errOut io.Writer) (ImageChange, error) {
	if b == nil || b.dir == "" || b.consumed {
		return ImageChange{}, errors.New("the reviewed project build is no longer available")
	}
	b.consumed = true
	if b.settings != projectBuildSettings() {
		return ImageChange{}, errors.New("project build settings changed while awaiting confirmation — run it again")
	}
	if rt.AppleReady() {
		return b.buildApple(ctx, rt, cfg, "", errOut)
	}
	return buildFilteredProjectWith(ctx, rt, cfg, b.repo, out, errOut, func(rt runtime.Runtime, docker filteredDocker, store *networkstate.Store, repo string, candidate networkstate.CandidateSpec) (ImageChange, error) {
		if b.repo != repo {
			return ImageChange{}, errors.New("the reviewed build belongs to a different project")
		}
		return buildPreparedFilteredProject(ctx, rt, cfg, docker, store, b, candidate, errOut)
	})
}

// EditorBoxReadiness says whether a filtered editor session's next box can start: nil, or the
// *BrokenProjectFile, *ProjectBuildRequired, *ServicesNeedRules, *ServiceFilesMissing,
// *networkstate.PendingApproval, ErrProjectNotAdmitted or *ServiceLaunchBusy a person or a rebuild has
// to settle first. Any other error is a failure to look, and proves nothing either way. It runs the
// checks the launch itself will, and grants nothing: the launch still makes them.
func EditorBoxReadiness(ctx context.Context, cfg *config.Config, rt runtime.Runtime, capture *CapturedEgress, spec RunSpec) error {
	if capture == nil || capture.Store == nil {
		return errors.New("editor box readiness requires a host capture")
	}
	// First, since every launch refuses a file that does not load, and the checks below would read it as
	// a file that asks for nothing.
	p, err := project.Load(projectPolicyRepo(spec))
	if err != nil {
		return &BrokenProjectFile{Err: err}
	}
	switch {
	case capture.Pending != nil:
		return capture.Pending
	case capture.BrokenFile:
		return ErrProjectNotAdmitted
	}
	if rt.AppleReady() {
		if _, err := FilteredImageIdentity(ctx, rt, capture); err != nil {
			return withBuildCommand(cfg, spec, err)
		}
		policy, err := capture.Policy()
		if err != nil {
			return err
		}
		if err := checkApplePolicy(policy); err != nil {
			return err
		}
		return editorServicesReadiness(cfg, spec, p, policy)
	}
	q, err := capture.Store.HoldQualification(ctx, capture.QualificationID)
	if err != nil {
		return err
	}
	docker, err := runtime.BindDocker(ctx, rt, q.Candidate.Runtime.Endpoint, q.Candidate.Runtime.DaemonID)
	if err != nil {
		return err
	}
	defer docker.Close()
	if err := checkFilteredProjectReadiness(ctx, docker, capture.Store, spec, q.Candidate.Runtime); err != nil {
		return withBuildCommand(cfg, spec, err)
	}
	policy, err := capture.Store.LoadSnapshot(capture.Project, capture.Fingerprint)
	if err != nil {
		return err
	}
	if err := editorServicesReadiness(cfg, spec, p, policy); err != nil {
		return err
	}
	grants := serviceGrants(policy)
	if len(grants) == 0 {
		return nil // it starts no services, so nothing running keeps it out
	}
	approval, err := capture.Store.ServiceApproval(capture.Project, grants)
	if err != nil {
		return err
	}
	file := ComposeFileAt(spec.Repo, p.ComposeRel())
	joins := func() bool {
		child := spec
		child.ActivitySource = spec.SupervisorID
		return sessionServicesRunning(ctx, docker, rt, child, file, approval, grants) != nil
	}
	if err := editorServiceFilesReadiness(spec, file, grants, joins); err != nil {
		return err
	}
	return editorFilteredLaunchBusy(ctx, docker, rt, spec, file, approval, grants)
}

// editorServiceFilesReadiness is prepareFilteredExecution's missing-files refusal, asked early. A box
// that would join the session's running services opens no bind source, so a file removed since they
// started does not keep it out. joins is asked only when a file is missing: it costs daemon calls.
func editorServiceFilesReadiness(spec RunSpec, file string, grants []egress.Grant, joins func() bool) error {
	err := checkServiceFilesExist(spec, file, grants)
	if err != nil && joins() {
		return nil
	}
	return err
}

// CheckProjectBuild asks, ahead of a launch and only reading, whether its project build is ready: nil
// when the launch is not filtered or has no build files, or when the image they make is built or a
// person approved them, since the launch rebuilds approved files itself; otherwise the
// *ProjectBuildRequired the launch would refuse with, naming the command that builds them. Like
// CheckNetworkApproval it builds nothing, sets the host up for nothing and grants nothing.
func CheckProjectBuild(cfg *config.Config, rt runtime.Runtime, spec RunSpec, options NetworkAdmission) error {
	err := ProjectBuildStatus(cfg, rt, spec, options)
	var required *ProjectBuildRequired
	if errors.As(err, &required) && required.Approved {
		return nil
	}
	return err
}

// ProjectBuildStatus also reports a missing image whose exact inputs a person
// approved. A launch handles that case itself. The desktop can prepare it ahead
// of time, with the same check of the staged files under the build lock.
func ProjectBuildStatus(cfg *config.Config, rt runtime.Runtime, spec RunSpec, options NetworkAdmission) error {
	dfRel := projectDockerfileForRun(spec)
	if dfRel == "" {
		return nil
	}
	if mode, err := previewNetworkMode(cfg, spec, options); err != nil || mode != egress.Filtered {
		return err
	}
	root, err := NetworkStatePath()
	if err != nil {
		return err
	}
	store, err := networkstate.OpenExisting(root, nil)
	if errors.Is(err, fs.ErrNotExist) { // no filtered box ever started here, so nobody approved these files
		return withBuildCommand(cfg, spec, &ProjectBuildRequired{Dockerfile: dfRel, Reason: "no explicit project build is recorded for this client image"})
	}
	if err != nil {
		return err
	}
	defer store.Close()
	ctx := networkAdmissionContext(spec)
	if rt.AppleReady() {
		_, _, err := appleProjectID(ctx, rt, store, projectPolicyRepo(spec), appleStockID(ctx, rt, store))
		return err
	}
	docker, err := runtime.InspectDocker(ctx, rt)
	if err != nil {
		return err
	}
	defer docker.Close()
	err = checkFilteredProjectReadiness(ctx, docker, store, spec, networkRuntimeBinding(docker.Info(), docker.Endpoint()))
	return withBuildCommand(cfg, spec, err)
}

// editorFilteredLaunchBusy asks about the lock for a filtered box, which may only have to join.
func editorFilteredLaunchBusy(ctx context.Context, docker filteredDocker, rt runtime.Runtime, spec RunSpec, file string, approval *networkstate.Approval, grants []egress.Grant) error {
	return editorServiceLaunchBusy(rt, spec, func() bool {
		child := spec
		child.ActivitySource = spec.SupervisorID
		return sessionServicesRunning(ctx, docker, rt, child, file, approval, grants) != nil
	})
}

// editorServicesReadiness is prepareFilteredExecution's services refusal, asked early.
func editorServicesReadiness(cfg *config.Config, spec RunSpec, p *project.Project, policy egress.Snapshot) error {
	cfg = applyProjectPolicy(cfg, p, &spec)
	return checkServicesHaveRules(cfg, spec, ComposeFileAt(spec.Repo, p.ComposeRel()), serviceGrants(policy))
}

// ProjectServicesRefusal asks editorServicesReadiness for a person with no session: the refusal a filtered
// box of this project would get under what is approved now, or nil when it would get none. It only reads,
// and the mode is the one a launch would resolve, so `coop approve` can ask it when it has nothing to approve.
func ProjectServicesRefusal(ctx context.Context, cfg *config.Config, repo string) (*ServicesNeedRules, error) {
	access, err := ProjectNetworkAccess(ctx, cfg, repo)
	if err != nil {
		return nil, err
	}
	return ServicesRefusalUnder(cfg, repo, access)
}

// ServicesRefusalUnder is ProjectServicesRefusal under access, the project's network access the
// caller just read. Reading that again checks every run record on the host a second time.
func ServicesRefusalUnder(cfg *config.Config, repo string, access NetworkAccess) (*ServicesNeedRules, error) {
	if access.Mode != egress.Filtered {
		return nil, nil
	}
	var approved egress.Snapshot
	if access.Approval != nil {
		for _, rule := range access.Approval.Envelope {
			approved.Grants = append(approved.Grants, egress.Grant{Rule: rule})
		}
	}
	p, err := project.Load(repo)
	if err != nil {
		return nil, err
	}
	err = editorServicesReadiness(cfg, RunSpec{Repo: repo, Network: cfg.Network}, p, approved)
	var refused *ServicesNeedRules
	if errors.As(err, &refused) {
		refused.name = "This project's box"
		return refused, nil
	}
	return nil, err
}

// ServiceFilesMissingUnder is every file the services approved under access need and the host does not
// have, for a view that shows a project's readiness before a first run. A filtered start of the project
// refuses with the same list (checkServiceFilesExist). It only stats the sources: no source is opened
// and Docker is not asked. A project it cannot read, and one with no approved service, has none.
func ServiceFilesMissingUnder(cfg *config.Config, repo string, access NetworkAccess) []MissingServiceFile {
	if access.Mode != egress.Filtered || access.Approval == nil {
		return nil
	}
	var approved egress.Snapshot
	for _, rule := range access.Approval.Envelope {
		approved.Grants = append(approved.Grants, egress.Grant{Rule: rule})
	}
	p, err := project.Load(repo)
	if err != nil {
		return nil
	}
	spec := RunSpec{Repo: repo, Network: cfg.Network}
	applyProjectPolicy(cfg, p, &spec)
	var missing *ServiceFilesMissing
	if errors.As(checkServiceFilesExist(spec, ComposeFileAt(spec.Repo, p.ComposeRel()), serviceGrants(approved)), &missing) {
		return missing.Missing
	}
	return nil
}

// EditorBoxStamp changes when a person may have settled what EditorBoxReadiness reported: a project
// build or an approval finished, the project's configuration or Dockerfile changed, or the service
// launch lock came free or changed hands. Reading the build's files on every poll would cost a large project about a
// second; this costs a few stats and one small read. It proves nothing: a waiting session reads it to
// know when to ask EditorBoxReadiness again. An open or offline session has only the lock to watch.
func EditorBoxStamp(rt runtime.Runtime, capture *CapturedEgress, spec RunSpec) string {
	repo := projectPolicyRepo(spec)
	authority, _, err := forkspace.ResolveProjectBinding(repo)
	if err != nil {
		authority = repo
	}
	lock := spec.serviceLaunchStamp(rt, serviceStartRepo(spec, authority), spec.SupervisorID)
	if capture == nil {
		return lock
	}
	stamp := func(path string) string {
		info, err := os.Stat(path)
		if err != nil {
			return "-"
		}
		return fmt.Sprintf("%d/%d", info.ModTime().UnixNano(), info.Size())
	}
	generation, _ := capture.Store.ApprovalGeneration() // unreadable reads as zero: only a hint, and the recheck remains
	return strings.Join([]string{capture.Fingerprint, capture.Store.ProjectBuildReviewStamp(capture.Project), fmt.Sprint(generation),
		stamp(filepath.Join(repo, project.File)), stamp(filepath.Join(repo, project.DockerfilePath(repo))), lock}, " ")
}

// RebuildApprovedProject rebuilds files a person already approved, with no prompt. It decides on the
// snapshot, not on the check that sent it here: buildPreparedFilteredProject compares the snapshot's
// digest with the approval, so an edit that lands in between builds nothing and returns
// *ProjectBuildRequired. Builds run in their own process group, so a launch that is interrupted has to
// cancel its build explicitly.
func RebuildApprovedProject(cfg *config.Config, rt runtime.Runtime, spec RunSpec, dfRel string) error {
	_, err := rebuildForLaunch(cfg, rt, spec, dfRel)
	return err
}

// rebuildForLaunch returns the image whose build we announced, if any. Another
// launch may have finished the build while we waited for the project lock.
func rebuildForLaunch(cfg *config.Config, rt runtime.Runtime, spec RunSpec, dfRel string) (string, error) {
	ctx, stop := signal.NotifyContext(networkAdmissionContext(spec), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var starting func()
	if !spec.Quiet {
		starting = func() {
			ui.Heading("Project box")
			ui.Note("  Rebuilding %s from the files you approved: co:op's image changed or the last one is gone.", ui.SafeInline(dfRel))
		}
	}
	stderr := networkLaunchStderr(spec)
	change, err := rebuildApprovedProject(ctx, rt, cfg, projectPolicyRepo(spec), starting, stderr, stderr)
	if err != nil || spec.Quiet || change.After == "" {
		return "", err
	}
	ui.Pass("Project box built")
	ui.Note("")
	return change.After, nil
}

// UpdateApprovedProject is what `coop update` does for a filtered project. An update is not a review:
// the person asked for a new Coop, and may not know an agent edited the Dockerfile. So it prepares the
// host and rebuilds approved files, and any other files return *ProjectBuildRequired for `coop build`.
func UpdateApprovedProject(ctx context.Context, rt runtime.Runtime, cfg *config.Config, repo string, out, errOut io.Writer) (ImageChange, error) {
	if filteredProjectDockerfile(repo) == "" {
		return BuildFilteredProject(ctx, rt, cfg, repo, out, errOut) // Coop's own images only
	}
	return rebuildApprovedProject(ctx, rt, cfg, repo, nil, out, errOut)
}

// rebuildApprovedProject takes the project's lock for a build no person started, and does all of its
// reading under it: several editor windows finding one image missing wait with no copies of the
// checkout on disk. starting, if set, is called once it has decided to run the builder.
func rebuildApprovedProject(ctx context.Context, rt runtime.Runtime, cfg *config.Config, repo string, starting func(), out, errOut io.Writer) (ImageChange, error) {
	canonical, err := canonicalProjectDir(repo)
	if err != nil {
		return ImageChange{}, err
	}
	return buildFilteredProjectWith(ctx, rt, cfg, canonical, out, errOut, func(rt runtime.Runtime, docker filteredDocker, store *networkstate.Store, repo string, candidate networkstate.CandidateSpec) (ImageChange, error) {
		return rebuildApprovedLocked(ctx, rt, cfg, docker, store, repo, candidate, starting, errOut)
	})
}

// rebuildApprovedLocked runs under the project's build lock. A launch that waited for it usually finds
// the image built, and a read of the checkout can say so, since that runs nothing and the launch reads
// these inputs again. Only a snapshot can say to build: this is the one place a build is marked
// automatic, which makes it refuse unless the snapshot is what a person approved.
func rebuildApprovedLocked(ctx context.Context, rt runtime.Runtime, cfg *config.Config, docker filteredDocker, store *networkstate.Store, repo string, candidate networkstate.CandidateSpec, starting func(), errOut io.Writer) (ImageChange, error) {
	if checkFilteredProjectReadiness(ctx, docker, store, RunSpec{Repo: repo}, candidate.Runtime) == nil {
		return ImageChange{}, nil
	}
	prepared, err := snapshotProjectBuild(ctx, store.Path(), repo)
	if err != nil {
		return ImageChange{}, err
	}
	defer prepared.Close()
	prepared.automatic, prepared.starting = true, starting
	return buildPreparedFilteredProject(ctx, rt, cfg, docker, store, prepared, candidate, errOut)
}

func projectBuildSettings() string {
	var values []string
	for _, key := range []string{"DOCKER_DEFAULT_PLATFORM", "DOCKER_BUILDKIT", "BUILDX_BUILDER", "SOURCE_DATE_EPOCH", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
		values = append(values, key+"="+os.Getenv(key))
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(values, "\x00"))))
}

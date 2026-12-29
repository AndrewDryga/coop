package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop up` / `coop down`: this project's Compose services, the one pair of commands that runs a
// file an in-box agent may have written on the HOST daemon. Every refusal below therefore names
// the file and the exact violation rather than retrying around it.

// upSyntax is coop up's usage line, and upOptions the options a mistyped one is measured against.
const upSyntax = "coop up [--serve [--watch]] [--json | --digest <digest> --yes [--allow-secret-files] [--restart-uses]]"

var upOptions = []string{"--serve", "--watch", "--json", "--digest", "--yes", "--allow-secret-files", "--restart-uses"}

func (a *app) cmdUp(args []string) (int, error) {
	var serve, watch, asJSON, yes, secretFiles, restartUses bool
	var digest *string
	for i := 0; i < len(args); i++ {
		if value, n, ok, err := ui.FlagValue(args, i, "--digest"); ok {
			switch {
			case err != nil:
				return 2, ui.MissingOptionValue("--digest", "coop up", "coop up --digest <digest> --yes")
			case digest != nil:
				return 2, ui.RepeatedOption("--digest", "coop up")
			case !validApproveDigest(value):
				return 2, ui.InvalidOptionValue(value, "--digest", "coop up",
					"Use the digest coop up --json printed: 64 lowercase hexadecimal characters.", "coop up --digest <digest> --yes")
			}
			digest = &value
			i += n - 1
			continue
		}
		switch args[i] {
		case "--serve":
			serve = true
		case "--watch":
			watch = true
		case "--json":
			asJSON = true
		case "--yes":
			yes = true
		case "--allow-secret-files":
			secretFiles = true
		case "--restart-uses":
			restartUses = true
		default:
			return 2, extraArgErr(args[i], "coop up", upSyntax, upOptions)
		}
	}
	reviewed := ""
	switch {
	case asJSON:
		reviewed = "--json"
	case digest != nil:
		reviewed = "--digest"
	case yes:
		reviewed = "--yes"
	case secretFiles:
		reviewed = "--allow-secret-files"
	case restartUses:
		reviewed = "--restart-uses"
	}
	switch {
	case watch && !serve:
		return 2, ui.OptionNeedsAnother("--watch", "--serve", "coop up")
	case asJSON && (digest != nil || yes || secretFiles || restartUses):
		other := "--restart-uses"
		switch {
		case digest != nil:
			other = "--digest"
		case yes:
			other = "--yes"
		case secretFiles:
			other = "--allow-secret-files"
		}
		return 2, ui.ConflictingOptions("--json", other, "coop up")
	case digest != nil && !yes:
		return 2, ui.OptionNeedsAnother("--digest", "--yes", "coop up")
	case (yes || secretFiles || restartUses) && digest == nil:
		return 2, ui.OptionNeedsAnother(reviewed, "--digest", "coop up")
	}
	repo, p, err := loadProject(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	// What the dev server needs is checked before anything starts, and its networking read once: the
	// review states it and the start follows it.
	var server *serveStart
	if serve {
		var code int
		if server, code, err = a.prepareServe(repo, p, watch); err != nil {
			return code, err
		}
	}
	if a.desktop != nil && !asJSON {
		if err := a.registerDesktopStart(repo); err != nil {
			return 1, err
		}
	}
	var answers *upAnswers
	if digest != nil {
		answers = &upAnswers{digest: *digest, secretFiles: secretFiles, restartUses: restartUses}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Check the digest before starting a dependency, even if a Compose file has
	// appeared or disappeared since the review. Start only the producers we checked.
	if asJSON || (answers != nil && (len(p.Uses) > 0 || serve)) {
		var uses box.UsesReview
		var scope upReviewScope
		var restarts map[string]box.StartedProducer
		if len(p.Uses) > 0 {
			uses, err = box.ReviewUses(ctx, repo, p)
			if err != nil {
				return 1, err
			}
			if uses.Pending() {
				return 1, box.UsesNotApproved()
			}
			scope.usesSHA256 = upUsesDigest(uses.Approved)
			if scope.restartUses, restarts, err = usesRestarts(repo, uses); err != nil {
				return 1, err
			}
			scope.startUses = usesStarts(uses)
		}
		if server != nil {
			scope.serve = &server.review
		}
		doc, code, err := a.reviewUp(repo, p, len(uses.Uses) > 0, scope)
		if err != nil {
			return code, err
		}
		if asJSON {
			if err := printUpReview(doc); err != nil {
				return 1, err
			}
			return 0, nil
		}
		answers.scope = scope
		if err := upAnswerable(doc, answers); err != nil {
			return 1, err
		}
		if len(p.Uses) > 0 {
			// A restart stops a running process the review only listed, so the yes restarts it only
			// with --restart-uses: a plain yes does not show that the person saw restart_uses.
			answer := &reviewedRestarts{producers: restarts, restart: answers.restartUses,
				next: scope.command("--json") + ", then " + scope.command("--digest <digest> --yes --restart-uses")}
			if err := a.startApprovedUses(ctx, repo, p, uses, answer); err != nil {
				return 1, err
			}
		}
		if doc.Compose == "" && !serve {
			return 0, nil
		}
	} else if err := a.startUses(ctx, repo, p); err != nil {
		return 1, err
	}
	stop()
	if serve {
		return a.upServe(repo, p, server, answers)
	}
	return a.upServices(repo, p, false, answers)
}

// reviewUp starts nothing. A start that runs no Compose file of its own, a consumer whose only
// setup is its dependencies or a dev server whose services the box starts, needs no daemon or volume
// review.
func (a *app) reviewUp(repo string, p *project.Project, hasUses bool, scope upReviewScope) (upReviewJSON, int, error) {
	noCompose := box.ComposeFileAt(repo, p.ComposeRel()) == ""
	if scope.serve != nil && (!scope.serve.Services || noCompose) || hasUses && noCompose {
		return upScopeDocument(repo, scope), 0, nil
	}
	file, rel, start, code, err := a.lockServicesStart(context.Background(), repo, p, scope)
	if err != nil {
		return upReviewJSON{}, code, err
	}
	defer start.Release()
	review, err := start.Review(file, true)
	if err != nil {
		return upReviewJSON{}, 1, composeRefusal("Could not review services from "+rel, rel, err, scope.command("--json"))
	}
	return upReviewDocument(repo, rel, review, scope), 0, nil
}

// upServices starts this project's Compose services and prints their URLs. For coop up --serve, or a
// project whose uses: dependencies coop up just started, a project without a Compose file has no
// services to start, which is no refusal. answers are a reviewed start's (coop up --digest <digest>
// --yes), which take the place of a terminal's.
func (a *app) upServices(repo string, p *project.Project, serving bool, answers *upAnswers) (int, error) {
	if (serving || (answers == nil && len(p.Uses) > 0)) && box.ComposeFileAt(repo, p.ComposeRel()) == "" {
		return 0, nil
	}
	// Take the host lease before the project service lock, in the same
	// order as box.Run. Dependencies and the dev server get their own.
	launch, cancelLaunch := context.WithCancel(context.Background())
	defer cancelLaunch()
	release, err := a.desktopBudget().start(launch, nil)
	if err != nil {
		return 1, err
	}
	defer release()
	var scope upReviewScope
	if answers != nil {
		scope = answers.scope
	}
	file, rel, start, code, err := a.lockServicesStart(launch, repo, p, scope)
	if err != nil {
		return code, err
	}
	defer start.Release()
	ask, atTerminal := askTerminal()
	if answers != nil {
		ask, atTerminal = nil, false
	}
	// The start reads the Compose file again and checks it against this review (ComposeStart.Up), so a
	// box that edits it while the host waits for an answer gets a refusal, not a start of other bytes.
	review, err := start.Review(file, atTerminal || answers != nil)
	if err != nil {
		return 1, composeRefusal("Could not start services from "+rel, rel, err, "coop up")
	}
	if answers != nil {
		if err := upAnswerable(upReviewDocument(repo, rel, review, answers.scope), answers); err != nil {
			return 1, err
		}
	}
	review.AllowCaseExposedSecrets = a.cfg.AllowCaseExposedSecrets
	renewal := review.Renewal()
	volumePending := review.VolumeApprovalNeeded
	secretPending := review.Secrets != nil && len(review.Secrets.Files) > 0
	if code, err := askServiceVolumes(review, rel, ask, atTerminal, !renewal, serving, answers); err != nil {
		return code, err
	}
	if code, err := askServiceSecrets(review.Secrets, rel, ask, atTerminal, !renewal, answers); err != nil {
		return code, err
	}
	if renewal {
		if err := review.ApproveRenewal(); err != nil {
			return 1, reported("Could not save service-image approval", sentence(osCause(err)),
				"Fix the cause, then run coop up again.", "Services were not started.")
		}
		if volumePending {
			ui.OK("%s-volume access approved", volumeRuntime(review))
		}
		if secretPending {
			ui.OK("Secret-file access approved")
		}
		ui.Note("")
	}
	ui.Note("Starting services from %s", rel)
	ui.Note("  Waiting for services to be ready.")
	ui.Note("")
	out, errOut := &seenWriter{w: os.Stdout}, &seenWriter{w: os.Stderr}
	progress := &distinctLines{w: errOut}
	for _, volume := range review.Volumes {
		progress.volumes = append(progress.volumes, volume.Name)
	}
	// Keep normal interrupt handling at approval prompts. Compose runs in a
	// separate process group, so forward cancellation only during startup. A
	// second signal takes its default action, should the cleanup hang.
	interrupt, stop := signal.NotifyContext(launch, os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer context.AfterFunc(interrupt, func() { stop(); cancelLaunch() })()
	started, err := start.Up(file, review, out, progress, box.ConfigExposureRoots(a.cfg)...)
	progress.flush()
	if launch.Err() != nil {
		if a.desktop == nil {
			ui.Note("")
			ui.Note("Stopped before the services were ready. Some may already be running: coop down stops them.")
		}
		return 130, nil
	}
	if out.seen || errOut.seen {
		ui.Note("")
	}
	if err != nil {
		return 1, upFailed(rel, err)
	}
	ui.OK("Services ready: %s", strings.Join(started.Names, ", "))
	// Only an actually published port earns a URL: a db or cache the box reaches by name has no
	// address a browser could use, and inventing one would send the reader nowhere. Each URL names
	// its service and container port: two services of one scheme would otherwise print look-alikes.
	for _, port := range started.Ports {
		ui.Note("    %s://localhost:%d → %s port %d", port.Scheme, port.HostPort, ui.SafeInline(port.Service), port.ContainerPort)
	}
	if serving {
		ui.Note("")
	}
	return 0, nil
}

// lockServicesStart checks what a start of the project's services needs and takes the start's lock.
// A reviewed start's scope binds the approved dependencies. The caller releases the lock.
func (a *app) lockServicesStart(ctx context.Context, repo string, p *project.Project, scope upReviewScope) (file, rel string, start *box.ComposeStart, code int, err error) {
	if err := a.rt.EnsureDaemon(); err != nil {
		return "", "", nil, 1, reported("Could not start services",
			runtimeUnavailableReason(a.rt.Name, err),
			runtimeUnavailableAction(a.rt.Name, err, "run coop up again"))
	}
	if !a.rt.SupportsCompose() {
		return "", "", nil, 1, reported("Could not start services",
			servicesUnsupportedReason(a.rt),
			servicesUnsupportedAction(a.rt, "run coop up again"))
	}
	file = box.ComposeFileAt(repo, p.ComposeRel())
	if file == "" {
		return "", "", nil, 1, reported("No services are configured",
			fmt.Sprintf("%s does not exist.", p.ComposeRel()),
			"Add services with coop init --services.")
	}
	rel, _ = filepath.Rel(repo, file)
	// Resolve the private snapshot area before saying a start is under way: a TMPDIR an agent can
	// see is a refusal, and a refusal printed under "Starting services…" claims work that never began.
	if err := box.CheckServiceTempDir(repo, box.ConfigExposureRoots(a.cfg)...); err != nil {
		return "", "", nil, 1, composeRefusal("Could not start services from "+rel, rel, err, "coop up")
	}
	// A start waits only for another start of this checkout's services, except on a host without
	// kernel filesystem protection, where it still waits for the boxes working here (LockComposeStart).
	env := box.ResolveUsesEnvironment(ctx, repo, p, "")
	if scope.usesSHA256 != "" && upUsesDigest(env.Approved) != scope.usesSHA256 {
		return "", "", nil, 1, reported("Services were not started", "The project dependencies changed since the review.", "Review them again: "+scope.command("--json"))
	}
	usesCtx := box.WithUsesEnvironment(ctx, env)
	if a.desktop != nil {
		usesCtx = box.TrackServiceStarts(usesCtx, a.registerDesktopService)
	}
	start, err = box.LockComposeStart(usesCtx, a.rt, repo)
	if err != nil {
		return "", "", nil, 1, reported("Could not start services", sentence(firstLine(err)), "Run coop up again.")
	}
	return file, rel, start, 0, nil
}

// upFailed is what coop up says when its services did not start. A refusal drawn as a block, such as
// a hidden link that leads to a readable file, keeps every line of its cause and its fixes: the first
// line alone named one link and no fix. Joined with another failure, the whole text of both is kept.
func upFailed(rel string, err error) error {
	var refused *box.ComposeRefused
	var detail *ui.UsageError
	var notStarted *box.ServicesNotStarted
	switch {
	case errors.Is(err, box.ErrNoComposeServices):
		return reported("Could not start services",
			fmt.Sprintf("%s defines no services.", rel),
			"Add services with coop init --services.")
	case errors.As(err, &refused) && !errors.As(err, &detail):
		return composeRefusal("Could not start services from "+rel, rel, refused.Err, "coop up")
	case errors.As(err, &notStarted) && len(notStarted.Failed) > 0:
		return reported("Could not start services", failedServicesReason(notStarted.Failed),
			fmt.Sprintf("Fix the service in %s, then run coop up again.", rel),
			"Some services may already be running.")
	case singleErrorChain(err) && asUsage(err) != nil:
		return err
	case asUsage(err) != nil:
		return reported("Could not start services", safeErrorText(err), "Some services may already be running.")
	default:
		return reported("Could not start services", sentence(firstLine(err)),
			"Check the service output, fix the cause, then run coop up again.",
			"Some services may already be running.")
	}
}

// failedServicesReason names each failed service as the Compose file does, never by the container
// Coop ran it in, and shows the end of its output: a protected service's container is removed with
// the failed start, so this is the only place that output survives. The output is the service's
// own text, so every line is made safe for the terminal.
func failedServicesReason(failed []runtime.FailedService) string {
	var b strings.Builder
	for _, f := range failed {
		name := strconv.Quote(ui.SafeInline(f.Service))
		switch {
		case f.ExitCode < 0 && !f.Unhealthy:
			fmt.Fprintf(&b, "Service %s failed to start.", name)
		case f.Unhealthy:
			fmt.Fprintf(&b, "Service %s failed its healthcheck.", name)
		default:
			fmt.Fprintf(&b, "Service %s exited with status %d.", name, f.ExitCode)
		}
		output := strings.TrimRight(strings.ReplaceAll(string(f.Output), "\r", ""), "\n")
		if strings.TrimSpace(output) == "" {
			b.WriteString(" It printed nothing.\n")
			continue
		}
		b.WriteString(" Its last output:\n")
		for _, line := range strings.Split(output, "\n") {
			b.WriteString("  " + ui.SafeInline(line) + "\n")
		}
	}
	return b.String()
}

// Apple binds the review to its runtime identity without a Docker socket.
func volumeRuntime(review *box.ServiceStartReview) string {
	if review.Endpoint() == "" && review.DaemonID() != "" {
		return "Apple Container"
	}
	return "Docker"
}

// askServiceVolumes asks a person at the terminal whether the services may attach Docker volumes
// outside the project, or takes the yes of a reviewed start (answers), whose digest covers them. With
// neither, nobody approved this start, so it is refused even for volumes approved before.
func askServiceVolumes(review *box.ServiceStartReview, rel string, ask *bufio.Scanner, atTerminal, save, serving bool, answers *upAnswers) (int, error) {
	if review == nil || len(review.Volumes) == 0 {
		return 0, nil
	}
	kind := serviceVolumeKind(review)
	if !atTerminal && answers == nil {
		action := "Run coop up at a terminal."
		if review.VolumeApprovalNeeded {
			action = "Run coop up at a terminal to review the volumes."
		}
		from := "from a terminal or with coop up --digest"
		if serving {
			from = "from a terminal or with coop up --serve --digest"
		}
		return 1, reported("Services were not started",
			fmt.Sprintf("Services that use %s %s volumes start only %s, even after approval.", kind, volumeRuntime(review), from), action)
	}
	if !review.VolumeApprovalNeeded {
		return 0, nil
	}
	if answers == nil {
		if code, err := askVolumesAtTerminal(review, rel, ask, kind); err != nil {
			return code, err
		}
	}
	if !save {
		return 0, nil
	}
	if err := review.ApproveVolumes(); err != nil {
		return 1, reported("Could not save "+volumeRuntime(review)+"-volume approval", sentence(osCause(err)),
			"Fix the cause, then run coop up again.", "Services were not started.")
	}
	ui.OK("%s-volume access approved", volumeRuntime(review))
	ui.Note("")
	return 0, nil
}

// askVolumesAtTerminal shows the volumes and asks. A no is a refusal: nothing starts.
func askVolumesAtTerminal(review *box.ServiceStartReview, rel string, ask *bufio.Scanner, kind string) (int, error) {
	engine := volumeRuntime(review)
	ui.Note("Services in %s ask to attach %s volumes outside this project's storage:", ui.SafeInline(rel), engine)
	if review.Endpoint() == "" {
		ui.Note("  %s: %s", engine, ui.SafeInline(review.DaemonID()))
	} else {
		ui.Note("  Docker daemon: %s (%s)", ui.SafeInline(review.DaemonID()), ui.SafeInline(review.Endpoint()))
	}
	for _, volume := range review.Volumes {
		access := "read-only"
		if volume.Writable {
			access = "read/write"
		}
		ui.Note("  %s — %s (%s)", ui.SafeInline(volume.Name), access, ui.SafeInline(strings.Join(volume.Consumers, ", ")))
		if slices.Contains(review.NewVolumes, volume.Name) {
			ui.Note("    A new plain local volume will be created after approval.")
		} else if identity, ok := review.VolumeIdentity(volume.Name); ok {
			ui.Note("    Existing volume: %s", ui.SafeInline(identity.Mountpoint))
		}
	}
	noteServiceImagePins(review.Images(), review.ImageRefs(), review.PreviousImages())
	ui.Note("")
	ui.Warn("These services can read or change data outside this project; read/write access can delete it.")
	ui.Note("Approval is for this repository, exact Compose file, and image IDs above; changes require another review.")
	ui.Note("")
	answer, _ := askOneOK(ask, "Allow these "+engine+" volumes? [y/N]: ")
	ui.Note("")
	if !ui.ConfirmationResponse(answer, false) {
		return 1, reported("Services were not started", sentence(kind+" "+engine+" volume access was not approved"))
	}
	return 0, nil
}

// serviceVolumeKind names the reviewed volumes the way the Compose file declares them.
func serviceVolumeKind(review *box.ServiceStartReview) string {
	switch external, custom := review.VolumeKinds(); {
	case external && custom:
		return "external and custom-named"
	case external:
		return "external"
	default:
		return "custom-named"
	}
}

// composeRefusal renders the refusals that happen before anything runs: coop will not run this
// Compose file (the violation names itself), or TMPDIR resolves somewhere an agent can see. Both
// name the file that did not run and the command to repeat once it is fixed.
func composeRefusal(headline, rel string, err error, retry string) error {
	var uncovered *box.UncoveredSpellings
	if errors.As(err, &uncovered) {
		headline, reason, fix := uncoveredSpellingsBlock(uncovered.Paths, "your services", "a service")
		return reported(headline, reason, fix)
	}
	// The .coopignore is what to fix, not the Compose file, and a box can name its folder.
	if refused := reportUnreadableCoopignore(err, retry, ""); refused != nil {
		return refused
	}
	if exposed := (*box.ExposedTempDirError)(nil); errors.As(err, &exposed) {
		if exposed.FromTMPDIR {
			return reported(headline, fmt.Sprintf("The temporary directory %s is inside a folder exposed to an agent.", ui.SafeInline(exposed.Dir)),
				"Set TMPDIR to a directory outside those folders, then run "+retry+" again.")
		}
		return reported(headline, fmt.Sprintf("co:op's private folder %s is inside a folder exposed to an agent.", ui.SafeInline(exposed.Dir)),
			"Move it out of the agent's view, then run "+retry+" again.")
	}
	// The Compose file is right and the host lacks what it binds: every missing source gets its own line.
	if missing := (*box.ServiceFilesMissing)(nil); errors.As(err, &missing) {
		return reported(headline, strings.Join(missing.Rows(), "\n"), missing.Create()+", then run "+retry+" again.")
	}
	reason := sentence(firstLine(err))
	// Every refused setting gets its own line, so one edit can fix them all.
	if rejected := (*box.RejectedComposeSettings)(nil); errors.As(err, &rejected) {
		lines := make([]string, len(rejected.Problems))
		for i, problem := range rejected.Problems {
			lines[i] = sentence(ui.SafeInline(problem))
		}
		reason = strings.Join(lines, "\n")
	}
	return reported(headline, reason, fmt.Sprintf("Fix %s, then run %s again.", rel, retry))
}

// askServiceSecrets puts the secret-looking files a Compose file binds in front of a human and
// records their answer, or takes a reviewed start's (answers). Declining is not cancellation: the files
// stay hidden, as they would had nobody asked. Without a terminal or answers nobody can answer, so it
// says which files stay hidden and how to approve them, then starts anyway — the same decision the box
// auto-start makes. A non-nil error means the caller must stop.
func askServiceSecrets(review *box.ServiceSecretReview, rel string, ask *bufio.Scanner, atTerminal, save bool, answers *upAnswers) (int, error) {
	if review == nil {
		return 0, nil
	}
	for _, file := range review.Blocked {
		ui.Warn("%s stays hidden: %s.", ui.SafeInline(file.Path), file.BlockReason)
	}
	if len(review.Files) == 0 {
		return 0, nil
	}
	if !atTerminal && answers == nil {
		if review.Renewal() {
			return 1, reported("Services were not started", "A service image changed since its secret-file approval.",
				"Run coop up at a terminal to review the new image; the previous approval is unchanged.")
		}
		hiddenServiceFilesNotice(review.Paths(), "  To approve access, run coop up at a terminal.")
		return 0, nil
	}
	allowed := answers != nil && answers.secretFiles
	if answers == nil {
		allowed = askSecretsAtTerminal(review, rel, ask)
	}
	if !allowed {
		if review.Renewal() {
			return 1, reported("Services were not started", "The new service image was not approved for secret-file access.",
				"The previous approval is unchanged; run coop up to review the new image.")
		}
		hiddenServiceFilesNotice(review.Paths(), "")
		return 0, nil
	}
	if !save {
		return 0, nil
	}
	if err := review.Approve(); err != nil {
		return 1, reportServiceSecretApprovalFailure(err)
	}
	ui.OK("Secret-file access approved")
	ui.Note("")
	return 0, nil
}

// askSecretsAtTerminal shows the secret files and asks whether the services may read them.
func askSecretsAtTerminal(review *box.ServiceSecretReview, rel string, ask *bufio.Scanner) bool {
	folders := 0
	for _, f := range review.Files {
		if len(f.Folder) != 0 {
			folders++
		}
	}
	var asked []string
	if files := len(review.Files) - folders; files != 0 {
		asked = append(asked, "read "+ui.Count(files, "secret file"))
	}
	if folders != 0 {
		asked = append(asked, "use "+ui.Count(folders, "folder")+" co:op cannot read")
	}
	ui.Note("Services in %s ask to %s.", ui.SafeInline(rel), strings.Join(asked, " and "))
	for _, f := range review.Files {
		ui.Note("")
		ui.Note("  %s", ui.SafeInline(f.Path))
		for _, use := range f.Folder {
			access := "read-only"
			if use.Writable {
				access = "read/write"
			}
			ui.Note("    Folder co:op cannot read. Service %s gets it %s.", ui.SafeInline(use.Service), access)
		}
		if len(f.Folder) != 0 {
			// Only files are listed in the project's settings.
			ui.Note("    co:op does not hide secret files in it.")
			if f.Changed {
				ui.Note("    You approved another folder with this name.")
			}
		} else if f.Requested {
			ui.Note("    Requested in %s.", project.File)
		} else {
			ui.Note("    Not requested in %s.", project.File)
		}
		// Only when it IS new: "not new" is the ordinary case and saying so every time buries the
		// one file the reader has not seen before.
		if f.New {
			ui.Note("    Added since your last approval.")
		}
	}
	noteServiceImagePins(review.Images(), review.ImageRefs(), review.PreviousImages())
	ui.Note("")
	what, question := "files", "Allow services to read these files? [y/N]: "
	if folders != 0 {
		what = "files and folders"
		if folders == len(review.Files) {
			what = "folders"
		}
		question = "Allow services to use these " + what + "? [y/N]: "
	}
	ui.Note("These %s stay hidden unless you approve access.", what)
	ui.Note("Approval applies to this Compose file and the image IDs above; changing either requires review.")
	ui.Note("")
	answer, _ := askOneOK(ask, question)
	ui.Note("")
	return ui.ConfirmationResponse(answer, false)
}

func reportServiceSecretApprovalFailure(err error) error {
	if errors.Is(err, syscall.EXDEV) {
		return reported("Could not save secret-file approval",
			"The project and co:op's host state are on different filesystems.",
			"Move the project to that filesystem, then run coop up again.",
			"Services were not started.")
	}
	return reported("Could not save secret-file approval",
		sentence(osCause(err)+" while writing the host approval record"),
		"Fix the permissions, then run coop up again.",
		"Services were not started.")
}

func noteServiceImagePins(images, refs, previous map[string]string) {
	if len(images) == 0 {
		return
	}
	names := make([]string, 0, len(images))
	for name := range images {
		names = append(names, name)
	}
	slices.Sort(names)
	ui.Note("")
	ui.Note("  Exact local service images:")
	for _, name := range names {
		if old := previous[name]; old != "" && old != images[name] {
			ui.Note("    %s (%s): %s → %s", ui.SafeInline(name), ui.SafeInline(refs[name]), ui.SafeInline(old), ui.SafeInline(images[name]))
		} else {
			ui.Note("    %s (%s): %s", ui.SafeInline(name), ui.SafeInline(refs[name]), ui.SafeInline(images[name]))
		}
	}
}

// hiddenServiceFilesNotice names the files the services will not be able to read, and — when nobody could
// be asked — how to approve them.
func hiddenServiceFilesNotice(paths []string, action string) {
	ui.Warn("Secret files stay hidden from services")
	for _, p := range paths {
		ui.Note("  %s", ui.SafeInline(p))
	}
	if action != "" {
		ui.Note("")
		ui.Note("%s", action)
	}
	ui.Note("")
}

// seenWriter records whether anything reached the runtime's own output, so the result below it is
// separated by exactly one blank line whether or not Compose had something to say.
type seenWriter struct {
	w    io.Writer
	seen bool
}

func (s *seenWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		s.seen = true
	}
	return s.w.Write(p)
}

// hashedContainer is the name Coop gives a service's protected wrapper: nobody can tell which service
// it is, so its progress lines stay out of coop up. The start and result lines say what happened, and
// a failure keeps its line.
var hashedContainer = regexp.MustCompile(`^\s*Container coop-fs-[0-9a-f]+-\w+ `)

func composeHashedProgress(line string) bool {
	return hashedContainer.MatchString(line) && !strings.Contains(strings.ToLower(line), "error")
}

// composeReviewedVolumeWarning is Compose's warning that a volume exists but Compose did not create
// it, about a volume the review covered. Coop attaches only volumes a person approved by name and
// creates a missing custom-named one itself, so Compose always finds it there, and its advice to
// add `external: true` would send the reader to change a file that is right.
func composeReviewedVolumeWarning(line string, volumes []string) bool {
	line = strings.ReplaceAll(line, `\"`, `"`) // Compose quotes its message when stderr is a pipe
	for _, name := range volumes {
		if strings.Contains(line, `volume "`+name+`" already exists but was not created by Docker Compose`) {
			return true
		}
	}
	return false
}

// distinctLines passes Compose's progress through a whole line at a time and drops any line it has
// already passed. Compose 5 prints every network and volume event twice when its output is not a
// terminal, sometimes with other events between the two copies, and Coop always reads it through a
// pipe. A repeat carries nothing the first line did not.
type distinctLines struct {
	w       io.Writer
	volumes []string // reviewed volume names, whose composeReviewedVolumeWarning is dropped
	partial []byte
	seen    map[string]bool
}

func (d *distinctLines) Write(p []byte) (int, error) {
	d.partial = append(d.partial, p...)
	for {
		end := bytes.IndexByte(d.partial, '\n')
		if end < 0 {
			return len(p), nil
		}
		line := string(d.partial[:end+1])
		d.partial = d.partial[end+1:]
		if d.seen[line] || composeHashedProgress(line) || composeReviewedVolumeWarning(line, d.volumes) {
			continue
		}
		if d.seen == nil {
			d.seen = map[string]bool{}
		}
		d.seen[line] = true
		if _, err := io.WriteString(d.w, line); err != nil {
			return len(p), err
		}
	}
}

// flush writes out a last line that never got its newline. Like the rest of the terminal output,
// a failed write is not a reason to fail the command.
func (d *distinctLines) flush() {
	if len(d.partial) > 0 {
		_, _ = d.w.Write(d.partial)
		d.partial = nil
	}
}

// downOptions is `coop down`'s whole grammar, and the list a correction is drawn from. Compose's
// -v/--volumes is not in it: deleting stored data takes the spelled-out --delete-volumes.
var downOptions = []string{"--delete-volumes", "--with-deps", "--yes"}

// servicesLeft reports whether this project's development stack still has something only its
// Compose file can stop: a running container, or with --delete-volumes a stored volume. A runtime
// that cannot answer counts as yes, so a failed question never reads as nothing to do.
func (a *app) servicesLeft(repo string, volumes bool) bool {
	running, err := box.DevelopmentServicesRunning(context.Background(), a.rt, repo)
	if err != nil || running {
		return true
	}
	if !volumes {
		return false
	}
	left, err := box.ServiceVolumes(a.rt, repo, io.Discard)
	return err != nil || len(left) > 0
}

// removeKilledRunServices removes what killed sessions and loops left running in repo. Each runs as a
// Compose project of its own, so no Compose file can stop it, and a start refused over one of them
// names this command. A running session's services stay: only a provably gone supervisor selects them.
func (a *app) removeKilledRunServices(repo string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	removed, err := box.ReapOrphanServices(ctx, a.rt, repo)
	if removed > 0 {
		// Their filesystem helpers go under this budget, not the shorter one for stopping this file's.
		_, recoverErr := box.RecoverFilesystemAdmissions(ctx, a.rt, repo)
		err = errors.Join(err, recoverErr)
		ui.Note("Removed %s whose co:op processes had stopped", ui.Count(removed, "project service container"))
		ui.Note("")
	}
	if err != nil {
		ui.Warn("Could not remove everything stopped co:op runs left behind: %s", sentence(firstLine(err)))
		ui.Note("")
	}
}

func (a *app) cmdDown(args []string) (int, error) {
	withDeps := slices.Contains(args, "--with-deps")
	code, err := a.downServices(slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return arg == "--with-deps" }))
	if code == 2 {
		return code, err
	}
	repo, rerr := box.ResolveRepo(a.cfg.RepoOverride)
	switch {
	case rerr == nil && withDeps:
		rerr = errors.Join(a.stopServesStartedForUses(repo), a.stopStartedProducers(repo))
	case rerr == nil:
		rerr = a.stopServesStartedForUses(repo)
	default:
		rerr = nil // downServices already reported the folder it could not use
	}
	if repo != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		box.RemoveUsesNetworks(ctx, a.rt, repo)
		cancel()
	}
	if rerr != nil && code == 0 {
		code = 1
	}
	if err != nil && rerr != nil && (errors.Is(err, ui.ErrReported) || asUsage(err) != nil) {
		// The dispatcher draws nothing for a joined error whose one part is on screen already, and only
		// the usage block for one that holds a refusal.
		ui.Error("%s", safeErrorText(rerr))
		return code, err
	}
	return code, errors.Join(err, rerr)
}

func (a *app) downServices(args []string) (int, error) {
	// Validate flags before any runtime/compose work, so a typo fails clearly here instead of
	// later as an unrelated "no .agent/compose.yml".
	deleteVolumes, yes := false, false
	for _, x := range args {
		switch x {
		case "--delete-volumes":
			deleteVolumes = true
		case "-y", "--yes":
			yes = true
		default:
			return 2, extraArgErr(x, "coop down", "coop down [--delete-volumes] [--with-deps] [--yes]", downOptions)
		}
	}
	repo, p, err := loadProject(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	if err := a.rt.EnsureDaemon(); err != nil {
		return 1, reported("Could not stop services",
			runtimeUnavailableReason(a.rt.Name, err),
			runtimeUnavailableAction(a.rt.Name, err, "run coop down again"))
	}
	if !a.rt.SupportsCompose() {
		return 1, reported("Could not stop services",
			servicesUnsupportedReason(a.rt),
			servicesUnsupportedAction(a.rt, "run coop down again"))
	}
	a.removeKilledRunServices(repo)
	file := box.ComposeFileAt(repo, p.ComposeRel())
	if file == "" {
		// A project that never added services has no default Compose file, and stopping nothing
		// succeeds. Services still running from a file that is gone stop by their project label.
		// A box.compose path that is missing with nothing left is a broken setting.
		left := a.servicesLeft(repo, deleteVolumes)
		switch {
		case !left && p.Box.Compose == "":
			ui.Note("No services to stop: %s does not exist.", p.ComposeRel())
			return 0, nil
		case !left:
			return 1, reported("Could not stop services",
				fmt.Sprintf("%s does not exist.", p.ComposeRel()),
				"Restore the Compose file, then run coop down again.")
		}
		ui.Warn("%s does not exist.", p.ComposeRel())
		return a.downByLabel(repo, deleteVolumes, yes)
	}
	rel, _ := filepath.Rel(repo, file)
	targets, code, err := a.volumeTargets(repo, deleteVolumes, yes)
	if err != nil {
		return code, err
	}
	ui.Note("Stopping services from %s", rel)
	ui.Note("")
	out, errOut := &seenWriter{w: os.Stdout}, &seenWriter{w: os.Stderr}
	if deleteVolumes && len(targets) > 0 {
		err = box.DownServicesFileVolumes(a.rt, repo, file, targets, out, errOut, box.ConfigExposureRoots(a.cfg)...)
	} else {
		err = box.DownServicesFile(a.rt, repo, file, false, out, errOut, box.ConfigExposureRoots(a.cfg)...)
	}
	if out.seen || errOut.seen {
		ui.Note("")
	}
	// Validation protects starting services, not stopping them: a file an agent broke still
	// leaves the project's containers to stop, by the label coop gave them, running nothing from it.
	if refused := (*box.ComposeRefused)(nil); errors.As(err, &refused) {
		ui.Warn("Could not use %s: %s", rel, sentence(ui.SafeInline(firstLine(refused.Err))))
		return a.stopByLabel(repo, deleteVolumes, targets)
	}
	return a.downResult(err, deleteVolumes, targets)
}

// volumeTargets resolves and shows every volume --delete-volumes would remove BEFORE anything is
// removed: the person confirming a permanent deletion is confirming this list, so an unanswerable
// runtime stops the command rather than deleting against a guess. A non-nil error means stop.
func (a *app) volumeTargets(repo string, deleteVolumes, yes bool) ([]box.ServiceVolume, int, error) {
	if !deleteVolumes {
		return nil, 0, nil
	}
	targets, err := box.ServiceVolumes(a.rt, repo, os.Stderr)
	if err != nil {
		return nil, 1, reported("Could not determine which service volumes would be deleted",
			fmt.Sprintf("%s did not return the project's volume information.", runtimeTitle(a.rt.Name)),
			fmt.Sprintf("Check %s, then run coop down --delete-volumes again.", runtimeTitle(a.rt.Name)))
	}
	if code, err := confirmVolumeDeletion(targets, yes); err != nil {
		return nil, code, err
	}
	return targets, 0, nil
}

// downByLabel stops a development stack whose Compose file is gone, after the same volume review.
func (a *app) downByLabel(repo string, deleteVolumes, yes bool) (int, error) {
	targets, code, err := a.volumeTargets(repo, deleteVolumes, yes)
	if err != nil {
		return code, err
	}
	return a.stopByLabel(repo, deleteVolumes, targets)
}

// stopByLabel removes the development stack by the Compose project label coop derives from the
// workspace path, never by the Compose file, then exactly the reviewed volumes.
func (a *app) stopByLabel(repo string, deleteVolumes bool, targets []box.ServiceVolume) (int, error) {
	ui.Note("Stopping this project's service containers by their Compose project label")
	ui.Note("")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, errOut := &seenWriter{w: os.Stdout}, &seenWriter{w: os.Stderr}
	err := box.StopDevelopmentServices(ctx, a.rt, repo, targets, out, errOut)
	if out.seen || errOut.seen {
		ui.Note("")
	}
	return a.downResult(err, deleteVolumes, targets)
}

// downResult reports how a stop ended, the same way whichever path did it.
func (a *app) downResult(err error, deleteVolumes bool, targets []box.ServiceVolume) (int, error) {
	deleting := deleteVolumes && len(targets) > 0
	switch {
	case err != nil && deleting:
		code := 1
		if errors.Is(err, context.Canceled) {
			code = interruptedStatus // Ctrl-C while the volumes were being deleted
		}
		return code, reported("Could not finish stopping services and deleting their data",
			sentence(firstLine(err)),
			fmt.Sprintf("Check %s before retrying coop down --delete-volumes.", runtimeTitle(a.rt.Name)),
			"Some services or volumes may already have been removed.")
	case err != nil:
		return 1, reported("Could not stop all services", sentence(firstLine(err)),
			fmt.Sprintf("Check %s, then run coop down again.", runtimeTitle(a.rt.Name)),
			"Some services may already be stopped.")
	case deleting:
		ui.OK("Services stopped; %s deleted", ui.Count(len(targets), "volume"))
	case deleteVolumes:
		ui.OK("Services stopped")
	default:
		ui.OK("Services stopped")
		ui.Note("  Stored data was kept.")
	}
	return 0, nil
}

// confirmVolumeDeletion names every volume the deletion would destroy, then routes the decision
// through the shared destructive gate — the same default-No, the same --yes, the same refusal
// without a terminal as every other unrecoverable delete in coop. A non-nil error means the caller
// must stop; the stop itself keeps data, so an empty target list says so and continues.
func confirmVolumeDeletion(targets []box.ServiceVolume, yes bool) (int, error) {
	if len(targets) == 0 {
		ui.Note("No service volumes to delete.")
		ui.Note("")
		return 0, nil
	}
	ui.Note("Stop this project's services and permanently delete these volumes and their data?")
	ui.Note("")
	for _, v := range targets {
		if v.Holds != "" {
			ui.Note("  - %s — %s", v.Name, v.Holds)
			continue
		}
		ui.Note("  - %s", v.Name)
	}
	ui.Note("")
	// The gate's own no-terminal refusal is a one-liner about --yes; this command can say which
	// invocation to repeat, so it answers that case here and hands the gate the decidable ones.
	ask, atTerminal := askTerminal()
	if !yes && !atTerminal {
		failBlock("Volume deletion needs confirmation", "",
			"Run coop down --delete-volumes at a terminal, or add --yes to confirm deletion.")
		return 2, ui.ErrReported
	}
	// The gate still owns the decision — default No, --yes to skip it — and reads the answer back
	// through this command's own reader, which is what its ask callback exists for.
	if err := ui.DestroyGate("Continue", yes, func(string) bool {
		answer, _ := askOneOK(ask, "Continue? [y/N] ")
		return ui.ConfirmationResponse(answer, false)
	}); err != nil {
		ui.Note("")
		ui.Note("Cancelled. Nothing was stopped or deleted.")
		return ui.DeclineExit(err), ui.ErrReported
	}
	// --yes asked nothing, so there is no answered question to separate from what follows.
	if !yes {
		ui.Note("")
	}
	return 0, nil
}

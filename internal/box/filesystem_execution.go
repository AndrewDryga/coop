package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func filesystemControlOverlap(target string) bool {
	target = path.Clean(target)
	return target == "/" || target == fsfilter.ControlPath || strings.HasPrefix(target, fsfilter.ControlPath+"/")
}

// An image's healthcheck is a command the image owns: Docker's --health-cmd is CMD-SHELL, and even
// /bin/sh belongs to the image, so Docker would run it outside the guard (after a VM reboot, before
// the guard ran at all). Nothing in co:op reads an agent box's health, so its box starts without
// the healthcheck and keeps kernel protection. The box image is built from a file the box can
// write: falling back to mount protection here let a box choose the weaker backend for every later
// box of its project. Services keep their healthchecks, run through the guard (filesystem_services.go).
func filesystemImageHealthcheck(image runtime.DockerImageExecution) bool {
	return image.Healthcheck != nil && len(image.Healthcheck.Test) > 0 && image.Healthcheck.Test[0] != "NONE"
}

// filesystemControlVolume is the image volume that would cover the guard's control path, or "".
func filesystemControlVolume(image runtime.DockerImageExecution) string {
	found := ""
	for target := range image.Volumes {
		if filesystemControlOverlap(target) && (found == "" || target < found) {
			found = target
		}
	}
	return found
}

func filesystemImageVolumesSupported(image runtime.DockerImageExecution) error {
	if filesystemControlVolume(image) != "" {
		return errors.New("image volume overlaps filesystem guard control")
	}
	return nil
}

// A box image with a volume over the guard's control path cannot run under kernel protection, and
// no ordinary image declares one. The launch is refused rather than moved to mount protection, for
// the same reason a healthcheck no longer moves it: the box can write the image's Dockerfile.
func filesystemControlVolumeError(repo, target string) error {
	// COOP_IMAGE, or a project with no Dockerfile, runs an image co:op did not build from that file.
	source := "its Dockerfile"
	if rel := project.DockerfilePath(repo); repo != "" {
		if info, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(rel))); err == nil && info.Mode().IsRegular() {
			source = rel
		}
	}
	return fmt.Errorf("the box image declares a volume at %s, which covers %s where co:op's file protection runs: remove that VOLUME from %s, then run 'coop build'", target, fsfilter.ControlPath, source)
}

// filesystemWorkloadOptions checks an agent box's image and runtime options against the guard, and
// adds --no-healthcheck when the image defines a healthcheck.
func filesystemWorkloadOptions(image runtime.DockerImageExecution, options []string) ([]string, error) {
	if err := filesystemImageVolumesSupported(image); err != nil {
		return nil, err
	}
	for i := 0; i < len(options); i++ {
		switch options[i] {
		case "--entrypoint", "--cgroup-parent", "--privileged", "--cap-add", "--pid", "--userns", "--cgroupns":
			return nil, fmt.Errorf("runtime option %s conflicts with filesystem protection", options[i])
		case "-v", "--mount":
			kind := options[i]
			i++
			if i >= len(options) {
				return nil, errors.New("incomplete filesystem mount")
			}
			mount := options[i]
			if kind == "--mount" {
				var err error
				mount, err = bindMountShorthand(mount)
				if err != nil {
					return nil, err
				}
			}
			parts := strings.SplitN(mount, ":", 3)
			if len(parts) < 2 || filesystemControlOverlap(parts[1]) {
				return nil, errors.New("workload mount overlaps filesystem guard control")
			}
		}
	}
	options = slices.Clone(options)
	if filesystemImageHealthcheck(image) {
		options = append(options, "--no-healthcheck")
	}
	return options, nil
}

// FilesystemReport describes backend selection, not an isolation check result.
type FilesystemReport struct {
	Backend, Reason string
	kernelCandidate bool
}

// FilesystemFallbackError retains why kernel protection was not selected when
// the mount backend also refuses. Successful fallback needs no extra warning.
type FilesystemFallbackError struct {
	Reason string
	Err    error
}

func (e *FilesystemFallbackError) Unwrap() error { return e.Err }

func (e *FilesystemFallbackError) Explanation() string {
	return "Filesystem protection: " + filesystemReason(e.Reason)
}

func filesystemReason(reason string) string {
	reason = cleanLaunchText(reason)
	if len(reason) > 4096 {
		reason = strings.ToValidUTF8(reason[:4096], "") + "…"
	}
	return reason
}

func (e *FilesystemFallbackError) Error() string {
	return e.Explanation() + "\n" + e.Err.Error()
}

func (r FilesystemReport) fallbackError(err error) error {
	if !r.kernelCandidate || r.Reason == "" {
		return err
	}
	return &FilesystemFallbackError{Reason: r.Reason, Err: err}
}

// A filtered relay uses its qualified client. Other helpers need the
// same image the workload will run, even if the tag moves during setup.
func (spec RunSpec) helperImage(client string) string {
	if client != "" {
		return client
	}
	if spec.filesystem != nil {
		return spec.filesystem.workloadImage
	}
	return spec.Image
}

// Recheck a missing tag once on this daemon before selecting mount protection
// for a pull. Filtered and preflighted launches already have an immutable ID.
// Never turn loss of that ID into permission to pull a replacement.
func filesystemLaunchImage(ctx context.Context, docker *runtime.Docker, spec RunSpec) (*runtime.DockerImageExecution, error) {
	image := spec.Image
	pinned := spec.CapturedEgress != nil || spec.ExpectedImageID != ""
	if !pinned {
		var err error
		image, _, err = docker.Image(ctx, spec.Image)
		if errors.Is(err, runtime.ErrDockerImageMissing) {
			image, _, err = docker.Image(ctx, spec.Image)
			if errors.Is(err, runtime.ErrDockerImageMissing) {
				return nil, nil
			}
		}
		if err != nil {
			return nil, err
		}
	}
	execution, err := docker.ImageExecution(ctx, image)
	if pinned && errors.Is(err, runtime.ErrDockerImageMissing) {
		execution, err = docker.ImageExecution(ctx, image)
		if errors.Is(err, runtime.ErrDockerImageMissing) {
			return nil, fmt.Errorf("%w: the verified box image %s disappeared during startup — run 'coop build' again", err, image)
		}
	}
	if err != nil {
		return nil, err
	}
	return &execution, nil
}

func selectFilesystemAdmission(ctx context.Context, rt runtime.Runtime, cfg *config.Config, spec RunSpec, mounts []Mount, binding *runtime.Docker, progress func(string)) (admission *filesystemAdmission, result error) {
	// Every mount fallback names its own cause: the doctor line above it already says "mounts".
	var reason string
	kernelCandidate := false
	defer func() {
		if result != nil {
			return
		}
		report := FilesystemReport{Backend: "mounts", Reason: filesystemReason(reason), kernelCandidate: kernelCandidate}
		if admission != nil {
			// Kernel protection's Reason is a note, such as how to confine its helper with AppArmor.
			var note string
			if admission.controller != nil {
				note = filesystemAppArmorNote(admission.controller.record)
			}
			report = FilesystemReport{Backend: "bpf", Reason: note}
		}
		if spec.OnFilesystemReport != nil {
			spec.OnFilesystemReport(report)
		}
	}()
	switch {
	case spec.Login:
		reason = "Sign-in boxes don't use kernel protection"
	case spec.GradeSnapshot:
		reason = "Grading boxes don't use kernel protection"
	case spec.FormatCorrection:
		reason = "Format-correction boxes don't use kernel protection"
	case !cfg.NoNewPrivileges && spec.CapturedEgress == nil:
		reason = "Kernel protection needs no-new-privileges, which COOP_NO_NEW_PRIVILEGES turned off"
	case !rt.IsDocker():
		reason = "Kernel protection needs Docker or a ready Apple Container runtime"
	case !filesystemProfileCandidate(spec.Repo):
		reason = "Kernel protection needs the project on APFS (macOS) or ext4 or XFS (Linux)"
	}
	if reason != "" {
		return nil, nil
	}
	kernelCandidate = true
	// Filtered runs already folded the checked operator options into
	// ExtraArgs. A second pass would count the layer quota twice.
	configured, extra := cfg.ExtraRunArgs, spec.ExtraArgs
	if spec.CapturedEgress != nil {
		configured, extra = spec.ExtraArgs, nil
	}
	if _, err := filteredExtraArgs(configured, extra); err != nil {
		reason = "Runtime options require mount-based filesystem protection"
		return nil, nil
	}
	endpoint, daemon := rt.ComposeBinding()
	if binding != nil {
		endpoint, daemon = binding.Endpoint(), binding.Info().ID
	}
	docker, err := runtime.BindDockerForSetup(ctx, rt, endpoint, daemon)
	if err != nil {
		reason = "Could not check Docker for kernel filesystem protection: " + cleanLaunchText(err.Error())
		return nil, nil
	}
	transferred := false
	defer func() {
		if !transferred {
			docker.Close()
		}
	}()
	if _, err := filesystemCgroups(docker.Info()); err != nil {
		reason = err.Error()
		return nil, nil
	}
	execution, err := filesystemLaunchImage(ctx, docker, spec)
	if err != nil {
		return nil, err
	}
	if execution == nil {
		reason = "The box image is not on this Docker yet, so this launch uses mount-based filesystem protection"
		return nil, nil
	}
	if target := filesystemControlVolume(*execution); target != "" {
		return nil, filesystemControlVolumeError(spec.Repo, target)
	}
	var roots []string
	for _, m := range mounts {
		if m.Kind == Bind {
			roots = append(roots, m.Source)
		}
	}
	transferred = true
	a, err := prepareBoundFilesystemAdmission(ctx, roots, make([][]string, len(roots)), docker, snapshotScope{}, progress, assignedTaskViews(spec)...)
	if errors.Is(err, errFilesystemUnsupported) && !errors.Is(err, errFilesystemCustodyPending) {
		reason = err.Error()
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.workloadImage = execution.ID
	a.workloadExecution = execution
	return a, nil
}

func (a *filesystemAdmission) guarded(ctx context.Context, image string, command, options []string) ([]string, []string, error) {
	var execution runtime.DockerImageExecution
	var err error
	if a.workloadExecution != nil && a.workloadExecution.ID == image {
		execution = *a.workloadExecution
	} else {
		execution, err = a.docker.ImageExecution(ctx, image)
		if err != nil {
			return nil, nil, err
		}
	}
	options, err = filesystemWorkloadOptions(execution, options)
	if err != nil {
		return nil, nil, err
	}
	if len(command) == 0 {
		command = execution.Cmd
	}
	manifest := fsfilter.ExecutionManifest{Command: append(slices.Clone(execution.Entrypoint), command...)}
	dir, err := a.writeGuard(ctx, manifest)
	if err != nil {
		return nil, nil, err
	}
	options = append(options, "--cgroup-parent", a.record.cgroupParent(), "--entrypoint", fsfilter.ControlPath+"/guard", "--mount", networkMount("bind", dir, fsfilter.ControlPath, true))
	return options, []string{"guard", fsfilter.ControlPath + "/manifest.json"}, nil
}

func (a *filesystemAdmission) verify(ctx context.Context, ref runtime.DockerRef, image string, options []string) error {
	value, present, err := a.docker.InspectContainer(ctx, ref)
	if err != nil || !present {
		return errors.Join(errors.New("filesystem workload observation unavailable"), err)
	}
	if a.record.Service != "" {
		if err := verifyControllerServiceLimits(ctx, value); err != nil {
			return err
		}
	} else if err := value.CheckLimits(options); err != nil {
		return err
	}
	nnp := slices.Contains(value.SecurityOpt, "no-new-privileges") || slices.Contains(value.SecurityOpt, "no-new-privileges=true") || slices.Contains(value.SecurityOpt, "no-new-privileges:true")
	if value.Image != image || value.CgroupParent != a.record.cgroupParent() || !slices.Equal(value.Entrypoint, []string{fsfilter.ControlPath + "/guard"}) || !slices.Equal(value.Cmd, []string{"guard", fsfilter.ControlPath + "/manifest.json"}) || value.Privileged || len(value.CapAdd) != 0 || a.record.Service == "" && !slices.Contains(value.CapDrop, "ALL") || !nnp || value.PidMode != "" || value.UsernsMode != "" || value.CgroupnsMode != "" && value.CgroupnsMode != "private" {
		return errors.New("filesystem workload does not match its protection contract")
	}
	var health []string
	if value.Healthcheck != nil {
		health = value.Healthcheck.Test
	}
	if len(a.record.HealthTest) > 0 && !slices.Equal(health, a.record.HealthTest) || len(a.record.HealthTest) == 0 && len(health) > 0 && health[0] != "NONE" {
		return errors.New("filesystem workload healthcheck bypasses its guard")
	}
	found := false
	for _, mount := range value.Mounts {
		if !filesystemControlOverlap(mount.Destination) {
			if len(a.snapshots) > 0 && a.snapshots[0].unmountedService && mount.Type != "tmpfs" {
				if mount.Type != "volume" {
					return errors.New("unexpected host mount on service without project files")
				}
				if _, present, err := a.docker.InspectNamedVolume(ctx, mount.Name); err != nil || !present {
					return errors.Join(errors.New("cannot confirm plain service storage"), err)
				}
			}
			continue
		}
		if found || mount.Type != "bind" || mount.Source != filepath.Join(a.dir, "control") || mount.Destination != fsfilter.ControlPath || mount.RW {
			return fmt.Errorf("filesystem control mount changed: got %s %q at %q (writable=%t), expected read-only %q", mount.Type, mount.Source, mount.Destination, mount.RW, filepath.Join(a.dir, "control"))
		}
		found = true
	}
	if !found {
		return errors.New("filesystem control mount is absent")
	}
	return a.revalidate()
}

func (a *filesystemAdmission) run(ctx context.Context, image string, command, options []string, stdin io.Reader, stdout, stderr io.Writer, started func() error) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	options, command, err := a.guarded(ctx, image, command, options)
	if err != nil {
		return -1, err
	}
	ref := runtime.DockerRef{Name: a.record.Parent + "-agent", Labels: map[string]string{LabelKey: LabelBox, filesystemLabel: a.record.Parent}}
	if err := a.consumer(ref); err != nil {
		return -1, err
	}
	id, err := a.create(ctx, runtime.DockerCreate{Ref: ref, Image: image, Options: options, Command: command})
	ref.ID = id
	if err != nil {
		return -1, refusedBoxCreate(err, options)
	}
	if err := a.verify(ctx, ref, image, options); err != nil {
		return -1, err
	}
	a.uses.join(ctx, a.docker, ref)
	return a.docker.StartAttached(ctx, ref, stdin, stdout, stderr, started)
}

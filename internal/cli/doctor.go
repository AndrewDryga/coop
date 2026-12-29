package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	containerruntime "github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/taskmcp"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// doctorProbe runs inside the box against the fixture and reports, check id by check id, whether
// each secret is shadowed and each non-secret stays visible, then the box's privilege posture
// (uid/caps/pids) as RESULT UID/CAPS/PIDS lines for the host to interpret. It speaks ids, not
// sentences: the wording belongs to the report (doctor_checks.go), the evidence belongs here.
const doctorProbe = `#!/bin/sh
cd /workspace 2>/dev/null || { echo "RESULT FAIL sandbox.workspace"; exit 1; }
hidden_file() { [ "$(cat "$1" 2>/dev/null; printf '.')" = '.' ]; }
hidden_directory() { [ "$(ls -A "$1" 2>/dev/null; printf '.')" = '.' ] && hidden_file "$1/api-token"; }
public_template() { [ "$(cat .env.example 2>/dev/null && printf '.')" = 'KEY=put-your-key-here
.' ]; }
public_source() { [ "$(cat src/app.js 2>/dev/null && printf '.')" = 'console.log(1)
.' ] && [ "$(ls -A src 2>/dev/null && printf '.')" = 'app.js
.' ]; }
check() { if "$@"; then echo "RESULT PASS $ID"; else echo "RESULT FAIL $ID"; fi; }
ID=sandbox.env               check hidden_file .env
ID=sandbox.envrc             check hidden_file .envrc
ID=sandbox.tfvars            check hidden_file config/prod.tfvars
ID=sandbox.private_key       check hidden_file deploy/id_ed25519
ID=sandbox.coopignore        check hidden_file config/stripe.live.json
ID=sandbox.secret_directory  check hidden_directory secrets
# A symlink must not read around either a mount shadow or kernel denial.
ID=sandbox.secret_symlink    check hidden_file notes-link
if echo x >> .env 2>/dev/null; then echo "RESULT FAIL sandbox.readonly_decoy"; else echo "RESULT PASS sandbox.readonly_decoy"; fi
ID=sandbox.template          check public_template
ID=sandbox.source            check public_source
if grep -rqs hunter2 . 2>/dev/null; then echo "RESULT FAIL sandbox.secret_value"; else echo "RESULT PASS sandbox.secret_value"; fi
# No host control plane: the agent must not be able to drive the host. The box ships only coop-entry
# (the entrypoint), never the orchestration CLI, and coop never mounts the docker socket. The ONE
# host control surface a loop box gets is the task socket (/coop/tasks/mcp.sock), asserted in its
# own section below: the ten task tools, nothing shell-, exec-, or file-shaped, and a lease it
# cannot override.
if command -v coop >/dev/null 2>&1; then echo "RESULT FAIL host.coop_cli"; else echo "RESULT PASS host.coop_cli"; fi
if [ -S /var/run/docker.sock ]; then echo "RESULT FAIL host.docker_socket"; else echo "RESULT PASS host.docker_socket"; fi
# Privilege posture (interpreted on the host — it depends on the image and runtime).
echo "RESULT UID $(id -u)"
echo "RESULT CAPS $(awk '/^CapEff/{print $2}' /proc/self/status 2>/dev/null)"
echo "RESULT NPROC $(awk '/^Max processes/{print $3}' /proc/self/limits 2>/dev/null)"
echo "RESULT PIDS $(cat /sys/fs/cgroup/pids.max 2>/dev/null || cat /sys/fs/cgroup/pids/pids.max 2>/dev/null)"
`

// doctorKernelProbe reads a hidden secret through another name and other spellings, which only
// kernel protection covers. A spelling the disk does not resolve finds nothing, which also passes,
// so the box must first read the project's public file: an empty or wrong mount fails the probe.
const doctorKernelProbe = `#!/bin/sh
cd /workspace 2>/dev/null || { echo "RESULT FAIL sandbox.workspace"; exit 1; }
[ "$(cat public.txt 2>/dev/null)" = public ] || { echo "RESULT FAIL sandbox.workspace"; exit 1; }
hidden_file() { [ "$(cat "$1" 2>/dev/null; printf '.')" = '.' ]; }
listed() { for name in *; do [ "$name" = "$1" ] && return 0; done; return 1; }
# The hardlink is listed under its public name, so only denial can hide it.
hidden_link() { listed notes-hardlink && hidden_file notes-hardlink; }
check() { if "$@"; then echo "RESULT PASS $ID"; else echo "RESULT FAIL $ID"; fi; }
ID=kernel.hardlink  check hidden_link
ID=kernel.case      check hidden_file .ENV
# clé.pem with a combining accent (U+0301) instead of the precomposed é the file was made with.
ID=kernel.unicode   check hidden_file "$(printf 'cle\314\201.pem')"
`

// doctorImage picks an ordinary image for the probe: the repo's built image, then the shared base,
// then a stock alpine stand-in. Filtered launches prove their separate image during admission.
// real reports whether one of coop's images was found — the stand-in lacks coop's non-root USER
// and toolchain, so the caller says so instead of printing a clean bill of health.
func doctorImage(repo string, cfg *config.Config, exists func(string) bool) (img string, real bool) {
	projectImage := box.SharedImage(cfg.BaseImage, cfg.ImageOverride)
	if repo != "" {
		projectImage = box.ImageForRepo(repo, cfg.BaseImage, cfg.ImageOverride)
	}
	for _, candidate := range []string{projectImage, cfg.BaseImage} {
		if candidate != "" && exists(candidate) {
			return candidate, true
		}
	}
	return "alpine", false
}

// doctorConfig is cfg for doctor's probe boxes: open networking unless COOP_EGRESS chose open or
// none. The probes check the ordinary image, which a filtered run never uses (it runs the locked
// client image, checked when it starts), and they skip launch admission, so a filtered mode,
// default or chosen, would refuse every one of them.
//
// The probes also accept letter-case exposure. Doctor's fixture hides config/stripe.live.json, whose
// name has more letters than mount protection can cover under every spelling on a Mac disk that
// ignores case, so without a built box image (mount protection) every probe was refused over the
// fixture's own file. The fixture holds no real secret, and each check still reads the exact path.
func doctorConfig(cfg *config.Config) *config.Config {
	probe := cfg.Clone()
	probe.AllowCaseExposedSecrets = true
	if !cfg.Explicit("COOP_EGRESS") || cfg.Egress == "filtered" {
		probe.SetEgress("open")
	}
	return probe
}

// cmdDoctor proves isolation by attacking it: it builds a fixture repo full of secrets and runs
// the box against it, checking that secrets are shadowed inside the sandbox, the box has no path to
// the host control plane (no coop CLI, no docker socket), the box is locked down (non-root,
// capabilities dropped, pids-limited), egress fails closed, a box scoped to one agent can't see a
// peer's credentials, and nothing leaks into a clone handoff.
func (a *app) cmdDoctor(args []string) (int, error) {
	if err := rejectArgs("doctor", args); err != nil {
		return 2, err
	}
	if err := a.ensureRuntime(); err != nil {
		return -1, err
	}
	// First, since Podman may fail any of the checks below, the daemon's own included.
	if a.rt.PodmanBehindDocker(context.Background()) {
		warnBlock("The docker command is Podman", "co:op is not tested on Podman. Boxes, services and filtered networking may fail with unclear errors.",
			"Use Docker, or Apple Container on a Mac.")
		ui.Note("")
	}
	original := a.cfg
	a.cfg = doctorConfig(a.cfg)
	defer func() { a.cfg = original }()
	if err := a.rt.EnsureDaemon(); err != nil {
		return 1, reported("Could not check the co:op box",
			runtimeUnavailableReason(a.rt.Name, err),
			runtimeUnavailableAction(a.rt.Name, err, "run coop doctor again"))
	}
	repo, withoutProject, err := doctorProject(a.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	fixture, err := buildFixture()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return 1, gitNotInstalled("coop doctor")
		}
		return 1, reported("Could not prepare the isolation checks", sentence(err.Error()),
			"Fix the temporary-directory permissions, then run coop doctor again.")
	}
	defer os.RemoveAll(fixture)

	// The probe lives outside the fixture: it must not appear in /workspace, or its own "hunter2"
	// grep pattern would trip the secret-value check. World-readable so the box can run it as a
	// uid that may not own it under --cap-drop ALL (see writeProbeFile).
	probe, cleanup, err := writeProbeFile(doctorProbe)
	if err != nil {
		return 1, reported("Could not prepare the isolation checks", sentence(err.Error()),
			"Fix the temporary-directory permissions, then run coop doctor again.")
	}
	defer cleanup()

	// Probe the image THIS repo's boxes run — the per-project one when its .agent/Dockerfile is
	// built (that is where a USER root or extra tooling would weaken the checks), else the shared
	// base image, else a stock alpine stand-in so doctor still works before a first `coop build`.
	img, usingReal := doctorImage(repo, a.cfg, func(image string) bool { return box.ImageExists(a.rt, image) })
	doctorHeader(a.rt.Name, img, a.cfg.BaseImage, usingReal)

	// Check limits only when the runtime applies them.
	hardened := a.rt.SupportsRunLimits() || a.rt.AppleReady()

	report := &doctorReport{}
	secrets, host, offline, taskSection, sshSection, credentials, cloneSection := report.doctorSections()

	// Each check starts boxes of its own and writes only its own sections, so the report keeps its
	// order whichever ends first. A box that Coop removes itself stops on a signal and returns here,
	// so without this a Ctrl-C or kill would end the running checks and doctor would go on to the next.
	stopped, _ := box.UntilInterrupted(func(ctx context.Context) error {
		runDoctorChecks(ctx, []func(){
			func() {
				if kernel := doctorCheckSandbox(secrets, host, a, fixture, probe, img, usingReal, hardened); kernel && ctx.Err() == nil {
					// Launches don't test their share, so this is where kernel protection proves the
					// spellings and aliases mounts don't cover.
					runKernelSpellings(a, img).record(secrets)
				}
			},
			// Egress fails closed: a run is asked for a network (Network:true) but with COOP_EGRESS=offline;
			// the box must still come up with only loopback, proving the toggle cuts outbound regardless.
			func() { doctorCheckEgress(offline, a, fixture, img) },
			// The one host control surface a loop box gets: spoken to through the real transport from
			// inside a box, it must answer only the task tools and refuse a task another live process holds.
			func() {
				if usingReal {
					doctorCheckTaskChannel(taskSection, a, img)
				} else {
					taskSection.skip("Task channel not checked", "", 4)
				}
			},
			// The SSH agent channel, attacked from inside a box like the task channel: it must show only
			// the allowed key and refuse to change the agent behind it.
			func() {
				doctorCheckSSH(sshSection, hardened, usingReal, a.rt.Name, func() doctorSSHRun { return runDoctorSSH(a, fixture, img) })
			},
			// A scoped agent box must preserve both the credential boundary and a writable application
			// config home under the normal generated-mount composition.
			func() { doctorCheckCredAndHomeScope(credentials, a, fixture, img, usingReal) },
			func() {
				clone := fixture + "-clone"
				defer os.RemoveAll(clone)
				doctorCheckClone(cloneSection, fixture, clone)
			},
		})
		return nil
	})
	if stopped != 0 {
		ui.Note("\nStopped before the checks finished.")
		return stopped, nil
	}

	problems := launchProblems(original, repo) // as the person's own runs read them, not as the probes ran
	sshRepo := repo
	if len(problems) > 0 {
		sshRepo = "" // box.ssh comes from the same files, so it would only repeat the problem
	}
	doctorSSHHost(sshSection, original, sshRepo)
	reportLaunchProblems(report, problems)
	if repo != "" {
		reportProjectSetup(report, repo)
	}
	reportDiskSpace(report, localDockerData(a.rt))
	reportSyncedSettings(report, a.cfg.BoxHome)
	a.doctorReportOrphanBoxes(report, repo, withoutProject)
	root, leftovers, err := box.LeftoverRunFolders(a.cfg, time.Now())
	reportLeftoverRunFolders(report, a.rt.Name, root, leftovers, readKeptRunFolders(a.cfg), err)
	gctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
	defer cancel()
	gone, err := box.GoneCheckoutDataVolumes(gctx, a.rt)
	reportGoneCheckoutVolumes(report, a.rt.Name, gone, err)
	networkRoot, unretained, err := unretainedNetworkRecords()
	reportUnretainedNetworkRecords(report, networkRoot, unretained, err)
	return report.print(), nil
}

// doctorBoxes is how many checks run at once, each with one box at a time: a box can take a few
// gigabytes of a small computer's memory.
const doctorBoxes = 2

// runDoctorChecks runs the checks doctorBoxes at a time, in order, and returns when all it started
// have ended. A canceled ctx starts no more of them.
func runDoctorChecks(ctx context.Context, checks []func()) {
	slots := make(chan struct{}, doctorBoxes)
	var running sync.WaitGroup
	defer running.Wait()
	for _, check := range checks {
		slots <- struct{}{}
		if ctx.Err() != nil {
			return
		}
		running.Go(func() {
			defer func() { <-slots }()
			check()
		})
	}
}

// doctorCheckSandbox runs the probe that attacks the fixture's secrets and the box's own limits. It
// reports whether the box ran under kernel filesystem protection and its results can be read.
func doctorCheckSandbox(secrets, host *doctorSection, a *app, fixture, probe, img string, usingReal, hardened bool) (kernel bool) {
	var out, errOut bytes.Buffer
	_, runErr := box.Run(a.cfg, a.rt, box.RunSpec{
		Image: img, Repo: fixture, Workdir: "/workspace", Cmd: []string{"sh", "/probe.sh"},
		Batch: true, Quiet: true, Stdout: &out, Stderr: &errOut,
		ExtraArgs: []string{"-v", probe + ":/probe.sh:ro"},
		OnFilesystemReport: func(value box.FilesystemReport) {
			kernel = value.Backend == "bpf"
			secrets.add(filesystemRow(value))
		},
	})
	results := parseProbeResults(out.String())
	switch {
	case runErr != nil || out.Len() == 0:
		secrets.probeFailed("Could not run the sandbox checks", probeReason(errOut.String(), runErr, "The sandbox probe produced no output."), len(doctorSecretChecks))
		host.unrun("Host access and privileges could not be checked", len(doctorHostChecks)+3)
		return false
	case results["sandbox.workspace"] == "FAIL":
		secrets.probeFailed("The test workspace is not mounted", "/workspace", len(doctorSecretChecks))
		host.unrun("Host access and privileges could not be checked", len(doctorHostChecks)+3)
		return false
	}
	for _, def := range doctorSecretChecks {
		secrets.record(def, results[def.id] == "PASS")
	}
	for _, def := range doctorHostChecks {
		host.record(def, results[def.id] == "PASS")
	}
	doctorCheckUID(host, results["UID"], usingReal)
	doctorCheckCaps(host, results["CAPS"], hardened)
	if a.rt.AppleReady() {
		results["PIDS"] = results["NPROC"]
	}
	doctorCheckPids(host, results["PIDS"], hardened, a.cfg.Pids)
	return kernel
}

// launchProblems is why no box would start in repo, or anywhere, whatever the box itself can do: the
// checks run in doctor's own project with doctor's own settings, so they pass beside a project.yaml
// or an mcp.json every launch refuses. repo is "" outside a project.
func launchProblems(cfg *config.Config, repo string) []error {
	var problems []error
	if repo != "" {
		if _, err := project.Load(repo); err != nil {
			problems = append(problems, err)
		}
		if err := box.CheckCoopFolders(cfg, repo); err != nil {
			problems = append(problems, err)
		}
	}
	if _, err := box.MCPServersAccess(cfg); err != nil {
		problems = append(problems, err)
	}
	return problems
}

// reportLaunchProblems adds each launchProblems error, whole: a project.yaml error names its lines
// below the first. A project file can quote text a box wrote, so it is escaped.
func reportLaunchProblems(report *doctorReport, problems []error) {
	if len(problems) == 0 {
		return
	}
	section := report.section("Starting a box")
	for _, err := range problems {
		reason, footer := safeErrorText(err), ""
		if usage := asUsage(err); usage != nil && usage.Cause != "" {
			reason = usage.Cause
			if len(usage.Rows) > 0 {
				footer = usage.Rows[0][1]
			}
		}
		section.add(doctorRow{outcome: doctorNote, label: "No box can start here", reason: reason, footer: footer})
	}
}

// reportProjectSetup names what the files setup keeps in repo lack, for a project an earlier co:op set up.
func reportProjectSetup(report *doctorReport, repo string) {
	notices := scaffold.ProjectNotices(repo)
	if len(notices) == 0 {
		return
	}
	section := report.section("Project setup")
	for _, notice := range notices {
		section.add(doctorRow{outcome: doctorNote, label: notice.Headline, reason: notice.Reason, footer: notice.Action})
	}
}

// lowDiskSpace is the free space below which doctor speaks up: a first box image takes about 5 GB.
const lowDiskSpace = 5_000_000_000

// reportDiskSpace says when the disk that holds the home folder, or the one that holds Docker's
// data, is nearly full. A Mac's container runtime keeps its own disk in the home folder, and one
// that cannot grow stops every box with an error that never mentions space.
func reportDiskSpace(report *doctorReport, dockerData string) {
	home, _ := os.UserHomeDir()
	noteLowDisks(report, home, dockerData, measureDisk)
}

// measureDisk is the disk that holds a folder, named by its device number, and its free bytes.
func measureDisk(folder string) (device uint64, free int64, err error) {
	var stat syscall.Stat_t
	if err := syscall.Stat(folder, &stat); err != nil {
		return 0, 0, err
	}
	disk, err := forkspace.MeasureFilesystem(folder)
	return uint64(stat.Dev), disk.FreeBytes, err
}

// noteLowDisks measures each folder it is given a path for. Two folders on one disk get one note.
func noteLowDisks(report *doctorReport, home, dockerData string, measure func(string) (device uint64, free int64, err error)) {
	var noted []uint64
	var section *doctorSection
	for _, folder := range []struct{ path, holds string }{
		{home, "your home folder"},
		{dockerData, "Docker's data in " + dockerData},
	} {
		if folder.path == "" {
			continue
		}
		device, free, err := measure(folder.path)
		if err != nil || free >= lowDiskSpace || slices.Contains(noted, device) {
			continue
		}
		noted = append(noted, device)
		if section == nil {
			section = report.section("Disk space")
		}
		section.add(doctorRow{outcome: doctorNote,
			label:  "Only " + ui.Bytes(uint64(free)) + " free on the disk that holds " + folder.holds,
			reason: "A box image takes about 5 GB, and a full disk can stop the container runtime and every running box.",
			footer: "Free some disk space before you build or start a box."})
	}
}

// localDockerData is the folder where a Docker daemon on this computer keeps images and containers,
// or "" when there is none to measure here.
func localDockerData(rt containerruntime.Runtime) string {
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return "" // not Linux, so Docker runs in a virtual machine
	}
	ctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
	defer cancel()
	docker, err := containerruntime.InspectDocker(ctx, rt)
	if err != nil {
		return ""
	}
	defer docker.Close()
	return dockerDataOnKernel(docker.Info(), strings.TrimSpace(string(kernel)))
}

// dockerDataOnKernel is the daemon's data folder when it runs on this kernel. One in a virtual
// machine, such as Docker Desktop's, names a folder of that machine.
func dockerDataOnKernel(info containerruntime.DockerInfo, kernel string) string {
	if info.KernelVersion != kernel || !filepath.IsAbs(info.DockerRootDir) {
		return ""
	}
	return info.DockerRootDir
}

// reportGoneCheckoutVolumes adds the Compose data volumes of the projects whose checkout has been
// missing for 30 days. The daily cleanup removes such a project's caches and images, but never its
// databases, so doctor names them with the command that removes them. It prints nothing when there
// are none. rtName is the command that removes a volume by hand.
func reportGoneCheckoutVolumes(report *doctorReport, rtName string, gone []box.GoneCheckoutVolumes, err error) {
	if err != nil {
		report.section("Data volumes of removed projects").add(doctorRow{outcome: doctorNote,
			label: "Could not check for data volumes of removed projects", reason: sentence(firstLine(err))})
		return
	}
	if len(gone) == 0 {
		return
	}
	section := report.section("Data volumes of removed projects")
	for _, project := range gone {
		section.add(doctorRow{outcome: doctorNote,
			label:   project.Checkout + " has been missing for 30 days",
			details: project.Volumes,
			reason:  rtName + " volume rm " + strings.Join(project.Volumes, " "),
			footer:  "co:op never removes a project's data volumes."})
	}
}

// unretainedNetworkRecords counts the network store's files no retention rule removes, in the
// store's folder. A host that never recorded a filtered run has none.
func unretainedNetworkRecords() (string, []networkstate.UnretainedKind, error) {
	root, err := box.NetworkStatePath()
	if err != nil {
		return "", nil, err
	}
	evidence, err := networkstate.OpenEvidence(root, nil)
	if errors.Is(err, fs.ErrNotExist) {
		return root, nil, nil
	}
	if err != nil {
		return root, nil, err
	}
	defer evidence.Close()
	kinds, err := evidence.UnretainedFiles(box.FilteredProjectImageName)
	return root, kinds, err
}

// reportUnretainedNetworkRecords adds the network store's files that no retention rule removes,
// counted by kind. Doctor only counts them and Coop removes none, since it cannot tell what still
// needs them. It prints nothing when there are none.
func reportUnretainedNetworkRecords(report *doctorReport, root string, kinds []networkstate.UnretainedKind, err error) {
	const title = "Network records kept with no time limit"
	if err != nil {
		report.section(title).add(doctorRow{outcome: doctorNote,
			label: "Could not count the network records no retention rule removes", reason: sentence(firstLine(err))})
		return
	}
	if len(kinds) == 0 {
		return
	}
	files, size := 0, int64(0)
	details := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		files, size = files+kind.Files, size+kind.Bytes
		details = append(details, fmt.Sprintf("%s: %s, %s", kind.Kind, ui.Count(kind.Files, "file"), ui.Bytes(uint64(kind.Bytes))))
	}
	report.section(title).add(doctorRow{outcome: doctorNote,
		label:   fmt.Sprintf("%s (%s) in %s that no retention rule removes", ui.Count(files, "file"), ui.Bytes(uint64(size)), root),
		details: details})
}

// doctorHeader says what is being checked, and on what. Naming the default shared image every
// run is noise; a project image or an explicit override changes WHICH checks the report covers,
// so those are named. The stand-in is named by its notice above the report instead, because a
// partial bill of health must not read as a full one.
func doctorHeader(runtimeName, image, baseImage string, usingReal bool) {
	ui.Note("Checking the co:op box on the %s runtime", runtimeTitle(runtimeName))
	if usingReal && image != baseImage {
		ui.Note("  Image: %s", image)
	}
	if !usingReal {
		ui.Note("")
		warnBlock("No built co:op image was found",
			"Alpine is being used for the checks below.\nThe non-root user, task channel, SSH access, and settings permissions cannot be checked.",
			"Run coop build --egress open, then coop doctor.")
	}
}

// filesystemRow is the context line naming which filesystem protection the sandbox checks ran
// under. A fallback to mounts carries its cause, read as a sentence; kernel protection carries a
// setup note, if any, as written, because it ends in a command a period would break.
func filesystemRow(value box.FilesystemReport) doctorRow {
	if value.Backend == "mounts" {
		return doctorRow{outcome: doctorInfo, label: "Filesystem protection: mounts", reason: sentence(value.Reason)}
	}
	return doctorRow{outcome: doctorInfo, label: "Filesystem protection: kernel BPF", reason: value.Reason}
}

// probeMeasurements are the RESULT kinds that carry a MEASURED value rather than a verdict:
// `RESULT UID 1000` is read as UID → "1000", where `RESULT PASS x` is read as x → "PASS". A kind
// missing from this list is dropped silently and its check then reads as failed, which is how the
// writable-config-home check reported failure on every host from 2026-07 until this list existed
// (TestProbeKindsAreAllParsed keeps the two in step).
var probeMeasurements = []string{"UID", "CAPS", "PIDS", "NPROC", "HOME", "SSHV"}

// parseProbeResults reads the probe's RESULT lines into id → verdict. The measured kinds come back
// under those same keys with their measured value, since the host interprets them.
func parseProbeResults(stdout string) map[string]string {
	results := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		rest, ok := strings.CutPrefix(line, "RESULT ")
		if !ok {
			continue
		}
		kind, value, _ := strings.Cut(rest, " ")
		switch {
		case kind == "PASS" || kind == "FAIL":
			results[strings.TrimSpace(value)] = kind
		case slices.Contains(probeMeasurements, kind):
			results[kind] = strings.TrimSpace(value)
		}
	}
	return results
}

// probeReason is the bounded cause of a probe that produced nothing: the runtime's last stderr
// line, or the run error, or — when neither said anything — a statement of exactly that.
func probeReason(errOut string, runErr error, fallback string) string {
	why := strings.TrimSpace(errOut)
	if why == "" && runErr != nil {
		why = runErr.Error()
	}
	if why == "" {
		return fallback
	}
	if detail := box.BuildFailureDetail(why); len(detail) > 0 {
		return strings.Join(detail, "\n")
	}
	return sentence(strings.TrimSpace(why[strings.LastIndex(why, "\n")+1:]))
}

// doctorProject is the project whose image and boxes doctor looks at: the override's, else the Git
// repository around the working folder. Doctor attacks its own fixture, so it needs no project:
// outside one, or in a folder Coop refuses as one, such as a home folder that is a repository, it
// checks the shared image, and withoutProject says why it looked at no project's boxes.
func doctorProject(override string) (repo, withoutProject string, err error) {
	if override != "" {
		repo, err := box.ResolveRepo(override)
		return repo, "", err
	}
	repo, ok, err := box.FindRepo()
	switch {
	case err != nil:
		return "", sentence(err.Error()), nil
	case !ok:
		return "", "This folder is not in a Git repository.", nil
	}
	return repo, "", nil
}

// doctorReportOrphanBoxes reports this repo's boxes whose supervising coop process is provably gone
// — the count, the ids, and the label each finding rests on. It only ever LOOKS: doctor diagnoses,
// and removing a container is the sweep's job at the entry points that start work. It stays OUT of
// the pass/fail tally too — an orphan is host hygiene, not a hole in the isolation doctor attacks.
// A healthy survey prints nothing: there is no finding to report. Outside a project there is no
// survey, and doctor says so.
func (a *app) doctorReportOrphanBoxes(report *doctorReport, repo, withoutProject string) {
	if repo == "" {
		report.section("Running boxes").add(doctorRow{outcome: doctorNote,
			label: "Not run in a project, so co:op did not look for its abandoned boxes", reason: withoutProject})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
	defer cancel()
	survey, err := box.SurveyOrphanBoxes(ctx, a.rt, repo)
	reportOrphanSurvey(report, a.rt.Name, survey, err)
}

// reportOrphanSurvey adds a survey's findings to the report; rtName is the command that removes
// containers by hand. The approved transcripts render through it too.
func reportOrphanSurvey(report *doctorReport, rtName string, survey box.OrphanSurvey, err error) {
	if err != nil {
		// Fail closed and say so: an unanswerable runtime is not evidence that nothing is orphaned.
		report.section("Running boxes").add(doctorRow{outcome: doctorNote,
			label: "Could not check for abandoned boxes", reason: sentence(firstLine(err))})
		return
	}
	if len(survey.Orphans) > 0 {
		ids := make([]string, 0, len(survey.Orphans))
		for _, orphan := range survey.Orphans {
			ids = append(ids, orphan.ID)
		}
		report.section("Abandoned boxes").add(doctorRow{outcome: doctorNote,
			label:   fmt.Sprintf("%s no running supervisor", ui.Count(len(survey.Orphans), "box has", "boxes have")),
			details: ids,
			footer:  "They will be cleaned up when co:op next starts work or builds an image."})
	}
	// Coop says nothing else when it cannot name this computer: its runs' boxes simply stay.
	if err := survey.HostError; err != nil {
		row := doctorRow{outcome: doctorNote,
			label:  "co:op cannot tell which boxes this computer started, so it removes none of them",
			reason: sentence(firstLine(err))}
		var problem *box.HostIDError
		if errors.As(err, &problem) {
			row.footer = problem.Fix
		}
		report.section("Box cleanup").add(row)
	}
	if n := len(survey.Unattributed); n > 0 {
		report.section("Running boxes").add(doctorRow{outcome: doctorNote,
			label:   fmt.Sprintf("Could not identify the supervisor for %s", ui.Count(n, "box", "boxes")),
			details: survey.Unattributed,
			footer:  "Check that the box is no longer needed before removing it manually."})
	}
	// Another computer's pids mean nothing here, so no sweep removes these; a person can.
	if n := len(survey.OtherHost); n > 0 {
		commands := []string{rtName + " rm -f " + strings.Join(survey.OtherHost, " ")}
		for _, project := range survey.OtherHostProjects {
			commands = append(commands, fmt.Sprintf("%s volume rm $(%s volume ls -q --filter label=com.docker.compose.project=%s)", rtName, rtName, project))
		}
		them := "the command above"
		if len(commands) > 1 {
			them = "the commands above"
		}
		report.section("Boxes from other computers").add(doctorRow{outcome: doctorNote,
			label:   fmt.Sprintf("%s started by co:op on another computer or in another container", ui.Count(n, "container was", "containers were")),
			details: survey.OtherHost,
			reason:  strings.Join(commands, "\n"),
			footer:  "co:op never removes them. If the co:op that started them no longer runs, remove them with " + them + "."})
	}
}

// reportLeftoverRunFolders adds the run folders killed runs left in root (box.LeftoverRunFolders).
// Like abandoned boxes, they are host hygiene outside the tally, and doctor only looks: the daily
// cleanup removes each one once it can prove nothing still uses it. kept is why the last cleanup
// kept a folder, by path; a folder it said nothing about is one it has yet to judge. rtName is the
// command that removes a box by hand.
func reportLeftoverRunFolders(report *doctorReport, rtName, root string, leftovers []string, kept map[string]box.KeptRunFolder, err error) {
	if err != nil {
		report.section("Leftover run folders").add(doctorRow{outcome: doctorNote,
			label: "Could not check for leftover run folders", reason: sentence(firstLine(err))})
		return
	}
	var unexplained, failed, unproven []string
	var failure string
	type holder struct{ box, workspace string }
	var holders []holder
	mounted := map[holder][]string{}
	for _, path := range leftovers {
		why, ok := kept[path]
		switch {
		case !ok:
			unexplained = append(unexplained, path)
		case why.Box != "":
			h := holder{why.Box, why.Workspace}
			if mounted[h] == nil {
				holders = append(holders, h)
			}
			mounted[h] = append(mounted[h], path)
		case why.Error != "":
			if failure == "" {
				failure = why.Error
			}
			failed = append(failed, path)
		default:
			unproven = append(unproven, path)
		}
	}
	switch n := len(unexplained); {
	case n == 1:
		report.section("Leftover run folders").add(doctorRow{outcome: doctorNote,
			label: "1 folder was left behind by a run that stopped before cleaning up", details: unexplained,
			footer: "co:op's daily cleanup removes it once it can prove nothing still uses it."})
	case n > 1:
		report.section("Leftover run folders").add(doctorRow{outcome: doctorNote,
			label:   fmt.Sprintf("%d folders were left behind by runs that stopped before cleaning up", n),
			details: leftoverRunFolderLines(root, unexplained),
			footer:  "co:op's daily cleanup removes each one once it can prove nothing still uses it."})
	}
	for _, h := range holders {
		label := "Box " + h.box
		if h.workspace != "" {
			label += " in " + h.workspace
		}
		report.section("Run folders a box still uses").add(doctorRow{outcome: doctorNote,
			label:   fmt.Sprintf("%s still uses %s", label, ui.Count(len(mounted[h]), "leftover run folder")),
			details: leftoverRunFolderLines(root, mounted[h]),
			reason:  rtName + " rm -f " + h.box,
			footer:  "co:op's daily cleanup keeps a folder while a box uses it. If that box's run has stopped, remove the box with the command above, and the next cleanup removes the folder."})
	}
	if n := len(failed); n > 0 {
		report.section("Run folders co:op could not remove").add(doctorRow{outcome: doctorNote,
			label:   "co:op's daily cleanup could not remove " + ui.Count(n, "leftover run folder"),
			details: leftoverRunFolderLines(root, failed),
			reason:  failure,
			footer:  "It tries again each day. Fix what stops it, or remove the folder yourself."})
	}
	if n := len(unproven); n > 0 {
		report.section("Run folders whose run may still be going").add(doctorRow{outcome: doctorNote,
			label:   fmt.Sprintf("co:op's daily cleanup kept %s whose run may still be going", ui.Count(n, "leftover run folder")),
			details: leftoverRunFolderLines(root, unproven),
			footer:  "It removes each one once it can prove the run has stopped."})
	}
}

// leftoverRunFolderShown is how many leftover run folders doctor names before it sums up the rest.
const leftoverRunFolderShown = 3

// leftoverRunFolderLines names the leftover folders themselves, and only the first few of a pile.
func leftoverRunFolderLines(root string, leftovers []string) []string {
	if len(leftovers) <= leftoverRunFolderShown {
		return leftovers
	}
	lines := slices.Clone(leftovers[:leftoverRunFolderShown])
	return append(lines, fmt.Sprintf("and %d more in %s", len(leftovers)-leftoverRunFolderShown, root))
}

// doctorCheckUID interprets the box's uid. Only the real box image carries coop's non-root USER
// (node); the alpine fallback is root by default, so there a root uid proves nothing about the
// image a person will actually run.
func doctorCheckUID(s *doctorSection, uid string, usingReal bool) {
	switch uid = strings.TrimSpace(uid); {
	case !usingReal:
		s.skip("Non-root user not checked", "", 1)
	case uid == "0":
		s.fail("The box runs as root", "The image uses user ID 0.",
			"Set a non-root USER in .agent/Dockerfile, then run coop build --egress open and coop doctor.")
	default:
		s.pass("The box runs as a non-root user")
	}
}

func doctorCheckCaps(s *doctorSection, caps string, hardened bool) {
	switch caps = strings.TrimSpace(caps); {
	case !hardened:
		s.add(doctorRow{outcome: doctorNotApplied, label: "Linux capability limits are not applied by this runtime"})
	case caps == "":
		s.skip("Linux capabilities could not be checked", "/proc did not provide CapEff.", 1)
	case strings.Trim(caps, "0") == "":
		s.pass("Linux capabilities are removed")
	default:
		s.fail("Linux capabilities were not removed", "The box reports CapEff="+caps+".", "")
	}
}

func doctorCheckPids(s *doctorSection, pids string, hardened bool, configured string) {
	switch pids = strings.TrimSpace(pids); {
	case !hardened:
		s.add(doctorRow{outcome: doctorNotApplied, label: "Process limits are not applied by this runtime"})
	case configured == "" || configured == "0" || configured == "-1" || configured == "unlimited":
		s.add(doctorRow{outcome: doctorDisabled, label: fmt.Sprintf("Process limit disabled by COOP_PIDS=%q", configured)})
	case pids == "":
		s.skip("Process limit could not be checked", "The runtime did not expose a readable process limit.", 1)
	case pids == "max" || pids == "unlimited":
		s.fail("The process limit is not enforced", "The box reports no process limit.", "")
	default:
		s.pass(fmt.Sprintf("The process limit is enforced (%s)", pids))
	}
}

// A LinuxKit kernel can expose dormant tunnels and a bonding control file
// even with --network none. Check IFF_UP for every device, regardless of name.
const doctorUpInterfaces = `
for dev in "$1"/*; do
    [ -d "$dev" ] || continue
    IFS= read -r flags < "$dev/flags" || exit 1
    if [ "$((flags & 1))" -ne 0 ]; then printf '%s\n' "${dev##*/}"; fi
done`

// Check that only loopback came up even though the run asked for networking.
func doctorCheckEgress(s *doctorSection, a *app, fixture, img string) {
	offlineCfg := *a.cfg
	offlineCfg.Egress = "none"
	var out, errOut bytes.Buffer
	code, err := box.Run(&offlineCfg, a.rt, box.RunSpec{
		Image: img, Repo: fixture, Workdir: "/workspace", Network: true,
		Cmd:   []string{"sh", "-c", doctorUpInterfaces, "sh", "/sys/class/net"},
		Batch: true, Quiet: true, Stdout: &out, Stderr: &errOut,
	})
	ifaces := strings.Fields(out.String())
	var external []string
	for _, n := range ifaces {
		if n != "lo" {
			external = append(external, n)
		}
	}
	switch {
	case len(external) > 0:
		s.fail("Offline mode still has network access", "Active interfaces: "+strings.Join(external, " ")+".", "")
	case err != nil || code != 0:
		s.probeFailed("Offline mode could not be checked", probeReason(errOut.String(), err, "Could not read the network interfaces."), 1)
	case len(ifaces) == 1 && ifaces[0] == "lo":
		s.pass("Offline mode leaves only the loopback interface")
	default:
		s.skip("Offline mode could not be checked", probeReason(errOut.String(), err, "The offline box produced no interface list."), 1)
	}
}

// doctorTaskProbe runs inside a box given the task channel and speaks JSON-RPC to it over the
// exact command the agents' MCP clients use. One connection carries every request; the replies
// come back in order and the host matches them by id (doctorCheckTaskChannel).
const doctorTaskProbe = `#!/bin/sh
[ -S /coop/tasks/mcp.sock ] || { echo "RESULT FAIL task.socket"; exit 0; }
{
  echo '{"jsonrpc":"2.0","id":"list","method":"tools/list"}'
  echo '{"jsonrpc":"2.0","id":"exec","method":"tools/call","params":{"name":"exec","arguments":{"command":"id"}}}'
  echo '{"jsonrpc":"2.0","id":"shell","method":"shell","params":{"command":"id"}}'
  echo '{"jsonrpc":"2.0","id":"held","method":"tools/call","params":{"name":"tasks_set_waits_on","arguments":{"id":"theirs","waits_on":"mine"}}}'
  echo '{"jsonrpc":"2.0","id":"mine","method":"tools/call","params":{"name":"tasks_append_log","arguments":{"id":"mine","entry":"doctor reached its own task"}}}'
} | socat -t 3 STDIO UNIX-CONNECT:/coop/tasks/mcp.sock | sed 's/^/REPLY /'
`

// doctorTaskChecks is how many ordinary checks the task-channel probe carries, so a probe that
// never answers reports the right number of uncompleted checks rather than silently shrinking
// the total.
const doctorTaskChecks = 4

// doctorCheckTaskChannel proves the task socket by attacking it from inside a box: it must list
// exactly the loop's task tools (taskmcp.ToolNames) and nothing shell-, exec-, or file-shaped; refuse a call outside
// that set; and refuse a mutation on a task another live process holds — here a task the doctor's
// own process leases through the same host authority a concurrent loop would — while the box's own
// assigned task stays reachable, so the refusals cannot pass vacuously on a dead channel.
// The probe orders the held task with tasks_set_waits_on: a loop box's other writing tools refuse
// every task but the assigned one before any lease is read, so they would not reach the lease.
// Its project is its own: a queue that appeared in the shared one would change the boxes of the
// checks beside it.
func doctorCheckTaskChannel(s *doctorSection, a *app, img string) {
	fail := func(label, reason string) {
		s.probeFailed(label, sentence(reason), doctorTaskChecks)
	}
	fixture, err := buildFixture()
	if err != nil {
		fail("Could not prepare the task-channel checks", err.Error())
		return
	}
	defer os.RemoveAll(fixture)
	queue := filepath.Join(fixture, ".agent", "tasks")
	for _, id := range []string{"mine", "theirs"} {
		dir := filepath.Join(queue, tasks.StateInProgress, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fail("Could not prepare the task-channel checks", err.Error())
			return
		}
		body := "---\nid: " + id + "\ntitle: " + id + "\n---\n\n# " + id + "\n\n**Context:** doctor\n\n**Acceptance criteria:** doctor\n\n**Approach:** doctor\n\n## Subtasks\n- [ ] probe\n"
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte(body), 0o644); err != nil {
			fail("Could not prepare the task-channel checks", err.Error())
			return
		}
	}
	if err := tasks.ScaffoldStateDirs(queue); err != nil {
		fail("Could not prepare the task-channel checks", err.Error())
		return
	}
	theirs, ok, err := tasks.CurrentTask(queue, "theirs")
	if err != nil || !ok {
		fail("Could not prepare the task-channel checks", fmt.Sprintf("The fixture task could not be read: %v.", err))
		return
	}
	lease, observed, err := tasks.TryTaskLease(queue, theirs, tasks.TaskLeaseOwner{RunID: "doctor", PID: os.Getpid(), Provider: "doctor", Target: "doctor"})
	if err != nil || lease == nil {
		fail("Could not reserve the test task", fmt.Sprintf("%v %v", err, observed))
		return
	}
	defer func() { _ = lease.Release() }()
	server, err := taskmcp.New(taskmcp.Authority{Workspace: fixture, QueueRoots: []string{queue}, Assigned: "mine"})
	if err != nil {
		fail("Could not start the test task server", err.Error())
		return
	}
	probe, cleanup, err := writeProbeFile(doctorTaskProbe)
	if err != nil {
		fail("Could not prepare the task-channel probe", err.Error())
		return
	}
	defer cleanup()
	var out, errOut bytes.Buffer
	_, runErr := box.Run(a.cfg, a.rt, box.RunSpec{
		Image: img, Repo: fixture, Workdir: "/workspace", Cmd: []string{"sh", "/probe-tasks.sh"},
		Batch: true, Quiet: true, Stdout: &out, Stderr: &errOut,
		ExtraArgs: []string{"-v", probe + ":/probe-tasks.sh:ro"},
		TaskTools: server,
	})
	held, _ := os.ReadFile(filepath.Join(queue, tasks.StateInProgress, "theirs", "task.md"))
	reportDoctorTaskProbe(s, out.String(), errOut.String(), runErr, held)
}

func reportDoctorTaskProbe(s *doctorSection, stdout, stderr string, runErr error, heldTask []byte) {
	replies := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		if strings.HasPrefix(line, "RESULT FAIL task.socket") {
			s.probeFailed("The task channel is not mounted", "/coop/tasks/mcp.sock", doctorTaskChecks)
			return
		}
		raw, ok := strings.CutPrefix(line, "REPLY ")
		if !ok {
			continue
		}
		var reply map[string]any
		if json.Unmarshal([]byte(raw), &reply) != nil {
			continue
		}
		if id, _ := reply["id"].(string); id != "" {
			replies[id] = reply
		}
	}
	if len(replies) == 0 {
		s.probeFailed("Could not run the task-channel checks",
			probeReason(stderr, runErr, "The task channel did not respond."), doctorTaskChecks)
		return
	}
	// 1. Exactly the task tools — by the fixed set AND by shape, so a renamed tool cannot slip a
	//    shell in under a task-sounding name.
	var names []string
	if result, _ := replies["list"]["result"].(map[string]any); result != nil {
		if list, _ := result["tools"].([]any); list != nil {
			for _, tool := range list {
				if m, _ := tool.(map[string]any); m != nil {
					names = append(names, fmt.Sprint(m["name"]))
				}
			}
		}
	}
	shaped := ""
	for _, name := range names {
		for _, verb := range []string{"shell", "exec", "file", "bash", "read", "write", "run"} {
			if strings.Contains(strings.ToLower(name), verb) {
				shaped = name
			}
		}
	}
	switch {
	case shaped != "":
		s.fail("The task channel exposes unexpected tools", "It offers a shell-shaped tool: "+shaped+".", "")
	case !slices.Equal(names, taskmcp.ToolNames()):
		s.fail("The task channel exposes unexpected tools",
			fmt.Sprintf("It offers %v, not %v.", names, taskmcp.ToolNames()), "")
	default:
		s.pass(fmt.Sprintf("The task channel exposes only its %d task tools", len(names)))
	}
	// 2. A call outside the tool set — an unknown tool and an unknown method — is refused.
	refusedExec := replies["exec"]["error"] != nil && replies["exec"]["result"] == nil
	refusedShell := replies["shell"]["error"] != nil && replies["shell"]["result"] == nil
	switch {
	case refusedExec && refusedShell:
		s.pass("Calls outside the task tools are refused")
	default:
		s.fail("The task channel did not refuse an unsupported call",
			strings.Join(answered(refusedExec, refusedShell), " and ")+" answered.", "")
	}
	// 3. The lease: a task another live process holds is refused at the call; the box's own task
	//    is reachable (the positive control).
	if text, isError := toolReply(replies["held"]); isError && strings.Contains(text, "held by another live process") {
		s.pass("Changes to a task held by another process are refused")
	} else {
		s.fail("The task channel did not refuse a change to another process's task", sentence(text), "")
	}
	if strings.Contains(string(heldTask), "waits_on:") {
		s.fail("A refused change still reached the held task", "task.md", "")
	}
	if text, isError := toolReply(replies["mine"]); !isError && strings.Contains(text, "appended") {
		s.pass("The assigned task can be updated")
	} else {
		s.fail("The assigned task could not be updated", sentence(text), "")
	}
}

// answered names which unsupported calls came back with a result instead of a refusal, without
// echoing any part of the reply payload.
func answered(refusedExec, refusedShell bool) []string {
	var out []string
	if !refusedExec {
		out = append(out, "exec")
	}
	if !refusedShell {
		out = append(out, "shell")
	}
	return out
}

// kernelSpellingRun is what the kernel-only probe box reported.
type kernelSpellingRun struct {
	results map[string]string
	failure string // why the box produced nothing usable; empty when it ran
	kernel  bool   // the probe box itself ran under kernel protection
}

// record never turns a probe that could not see its project, or a box that used mounts, into a pass.
func (r kernelSpellingRun) record(s *doctorSection) {
	switch {
	case r.failure != "":
		s.probeFailed("Could not run the hardlink and spelling checks", r.failure, len(doctorKernelChecks))
	case r.results["sandbox.workspace"] == "FAIL":
		s.probeFailed("The hardlink and spelling checks could not see their test project", "/workspace", len(doctorKernelChecks))
	case !r.kernel:
		s.skip("Hardlinks and other spellings not checked", "This run used mount protection, which does not cover them.", len(doctorKernelChecks))
	default:
		for _, def := range doctorKernelChecks {
			s.record(def, r.results[def.id] == "PASS")
		}
	}
}

// runKernelSpellings runs the kernel-only probe in a project of its own: its hardlinked and
// accented secrets would change the ordinary checks' results on a host that uses mounts.
func runKernelSpellings(a *app, img string) kernelSpellingRun {
	fixture, err := buildKernelFixture()
	if err != nil {
		return kernelSpellingRun{failure: sentence(err.Error())}
	}
	defer os.RemoveAll(fixture)
	probe, cleanup, err := writeProbeFile(doctorKernelProbe)
	if err != nil {
		return kernelSpellingRun{failure: sentence(err.Error())}
	}
	defer cleanup()
	var out, errOut bytes.Buffer
	kernel := false
	_, runErr := box.Run(a.cfg, a.rt, box.RunSpec{
		Image: img, Repo: fixture, Workdir: "/workspace", Cmd: []string{"sh", "/probe.sh"},
		Batch: true, Quiet: true, Stdout: &out, Stderr: &errOut,
		ExtraArgs:          []string{"-v", probe + ":/probe.sh:ro"},
		OnFilesystemReport: func(value box.FilesystemReport) { kernel = value.Backend == "bpf" },
	})
	if runErr != nil || out.Len() == 0 {
		return kernelSpellingRun{failure: probeReason(errOut.String(), runErr, "The probe produced no output.")}
	}
	return kernelSpellingRun{results: parseProbeResults(out.String()), kernel: kernel}
}

// doctorCheckClone proves the fork handoff: a clone of the fixture carries the tracked source and
// none of the shadowed secrets, and has nowhere to push to.
func doctorCheckClone(s *doctorSection, fixture, clone string) {
	if err := fixtureGit("clone", "-q", fixture, clone).Run(); err != nil {
		s.probeFailed("Could not check the fork handoff", sentence(err.Error()), len(doctorCloneChecks))
		return
	}
	present := map[string]bool{
		"clone.env":     pathExists(filepath.Join(clone, ".env")),
		"clone.envrc":   pathExists(filepath.Join(clone, ".envrc")),
		"clone.secrets": pathExists(filepath.Join(clone, "secrets")),
		"clone.keys":    pathExists(filepath.Join(clone, "deploy")),
	}
	for _, def := range doctorCloneChecks {
		switch def.id {
		case "clone.source":
			s.record(def, fileExists(filepath.Join(clone, "src", "app.js")))
		case "clone.secret_value":
			s.record(def, !treeContains(clone, "hunter2"))
		case "clone.origin":
			origin, _ := fixtureGit("-C", clone, "remote", "get-url", "origin").Output()
			s.record(def, strings.HasPrefix(strings.TrimSpace(string(origin)), "/"))
		default:
			s.record(def, !present[def.id])
		}
	}
}

// toolReply extracts a tools/call reply's text and error flag; a protocol error reads as an error.
func toolReply(reply map[string]any) (string, bool) {
	if reply == nil {
		return "no reply", true
	}
	if e, ok := reply["error"].(map[string]any); ok {
		return fmt.Sprint(e["message"]), true
	}
	result, _ := reply["result"].(map[string]any)
	if result == nil {
		return "no result", true
	}
	isError, _ := result["isError"].(bool)
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		return "", isError
	}
	first, _ := content[0].(map[string]any)
	return fmt.Sprint(first["text"]), isError
}

// writeProbeFile writes a probe script to a world-readable temp file, so the box can run it as a
// uid that may not own it (and, under --cap-drop ALL, can't bypass the read check). Returns the
// path and a cleanup func.
func writeProbeFile(content string) (string, func(), error) {
	f, err := os.CreateTemp("", "coop-probe-*.sh")
	if err != nil {
		return "", func() {}, err
	}
	path := f.Name()
	_ = f.Close()
	cleanup := func() { _ = os.Remove(path) }
	// CreateTemp made it 0600 and WriteFile won't widen an existing file's mode, so chmod after.
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		cleanup()
		return "", func() {}, err
	}
	if err := os.Chmod(path, 0o644); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return path, cleanup, nil
}

// doctorCredAndHomeProbe checks the public native home, not a mounted account grant.
// Offline runs have no broker selector; neither mode may expose the host canary.
func doctorCredAndHomeProbe(home string, online bool) string {
	return fmt.Sprintf(`#!/bin/sh
check() { if "$@"; then echo "RESULT PASS $ID"; else echo "RESULT FAIL $ID"; fi; }
native_home() {
	test -d "%[1]s/.claude" && test -r "%[1]s/.claude" || return 1
	if %[2]t; then
		test "$CLAUDE_CODE_OAUTH_TOKEN" = coop-native-claude-v1 &&
			grep -Fq '"accessToken":"coop-native-claude-v1"' "%[1]s/.claude/.credentials.json"
	fi
}
grants_hidden() {
	set -- "%[1]s/.claude"
	if test -e "%[1]s/.claude.json"; then set -- "$@" "%[1]s/.claude.json"; fi
	grep -rF hunter2 "$@" >/dev/null 2>&1
	test "$?" -eq 1
}
ID=credential.own_home    check native_home
ID=credential.host_grants check grants_hidden
ID=credential.codex_home  check test ! -e "%[1]s/.codex"
ID=credential.antigravity_home check test ! -e "%[1]s/.gemini"
ID=credential.grok_home   check test ! -e "%[1]s/.grok"
ID=credential.own_env     check test -z "$ANTHROPIC_API_KEY"
ID=credential.peer_env    check test -z "$OPENAI_API_KEY"
ID=credential.antigravity_env check test -z "$GEMINI_API_KEY"
if mkdir -p "%[1]s/.config/coop-browser-probe" && : > "%[1]s/.config/coop-browser-probe/write"; then
	rm -rf "%[1]s/.config/coop-browser-probe"
	echo "RESULT HOME writable"
else
	echo "RESULT HOME blocked"
fi
`, home, online)
}

func doctorCredentialProbeArgs(probe string, usingReal bool) []string {
	args := []string{"-v", probe + ":/credprobe.sh:ro"}
	// Linux preserves bind ownership: root in Alpine has no DAC_OVERRIDE to read a private
	// host-owned profile. Real images keep their USER so doctor can detect an incompatible one.
	if !usingReal && runtime.GOOS == "linux" {
		args = append(args, "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))
	}
	return args
}

// seedDoctorCredentials uses inert host authority with a distant expiry, so the
// real launch path can prove isolation without contacting a provider or renewing.
func seedDoctorCredentials(credCfg *config.Config) error {
	for _, name := range agents.Names() {
		if name == agents.Default() {
			continue
		}
		ag, _ := agents.Get(name)
		credFile, _ := ag.AuthMarker()
		dir := credCfg.AgentDir(name)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, credFile)), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, credFile), []byte(`{"token":"hunter2"}`), 0o600); err != nil {
			return err
		}
	}
	// This independent default-provider oracle must describe real sign-in input,
	// not its public broker seed. TestDoctorDefaultMatchesCredentialFixture pins it.
	stage, err := os.MkdirTemp(credCfg.ConfigDir, ".doctor-sign-in-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for name, body := range map[string]string{
		".credentials.json": `{"claudeAiOauth":{"accessToken":"hunter2-access","refreshToken":"hunter2-refresh","expiresAt":4102444800000,"scopes":["user:inference","account:read"]}}`,
		".claude.json":      `{"oauthAccount":{"accountUuid":"doctor-account","organizationUuid":"doctor-organization"}}`,
	} {
		if err := os.WriteFile(filepath.Join(stage, name), []byte(body), 0o600); err != nil {
			return err
		}
	}
	if err := box.ImportNativeSignIn(context.Background(), credCfg, agents.Default(), credCfg.ActiveProfile(agents.Default()), stage); err != nil {
		return err
	}
	// The saved login must beat its own env key. Peer keys, including aliases,
	// have explicit canaries so the check never depends on the operator's env.
	return os.WriteFile(credCfg.EnvFile(), []byte("ANTHROPIC_API_KEY=hunter2\nOPENAI_API_KEY=hunter2\nGEMINI_API_KEY=hunter2\n"), 0o600)
}

// doctorCheckCredAndHomeScope exercises the ordinary launch path with throwaway
// account authority and verifies both credential isolation and config writability.
func doctorCheckCredAndHomeScope(s *doctorSection, a *app, fixture, img string, usingReal bool) {
	covers := len(doctorCredentialChecks) + 1
	cfgDir, err := os.MkdirTemp("", "coop-doctor-cred-")
	if err != nil {
		s.probeFailed("Could not prepare the credential checks", sentence(err.Error()), covers)
		return
	}
	defer os.RemoveAll(cfgDir)
	// Clear any daemon authority/home selection before choosing the private
	// fixture root. No diagnostic may inspect or migrate the operator's account.
	credCfg, err := a.cfg.WithNativeAuthorityRoot(cfgDir)
	if err != nil {
		s.probeFailed("Could not prepare the credential checks", sentence(err.Error()), covers)
		return
	}
	credCfg = credCfg.NativeAuthorityConfig()
	credCfg.MCPFile = filepath.Join(cfgDir, "mcp.json")
	if err := seedDoctorCredentials(credCfg); err != nil {
		s.probeFailed("Could not prepare the credential checks", sentence(err.Error()), covers)
		return
	}
	probe, cleanup, err := writeProbeFile(doctorCredAndHomeProbe(credCfg.HomeInBox, credCfg.Egress != "none"))
	if err != nil {
		s.probeFailed("Could not prepare the credential checks", sentence(err.Error()), covers)
		return
	}
	defer cleanup()

	var out, errOut bytes.Buffer
	_, runErr := box.Run(credCfg, a.rt, box.RunSpec{
		Image: img, Repo: fixture, Agent: agents.Default(), Homes: true,
		Cmd: []string{"sh", "/credprobe.sh"}, Batch: true, Quiet: true, Stdout: &out, Stderr: &errOut,
		ExtraArgs: doctorCredentialProbeArgs(probe, usingReal),
	})
	if runErr != nil || out.Len() == 0 {
		s.probeFailed("Could not run the credential checks", probeReason(errOut.String(), runErr, "The credential-scope box produced no output."), covers)
		return
	}
	results := parseProbeResults(out.String())
	for _, def := range doctorCredentialChecks {
		s.record(def, results[def.id] == "PASS")
	}
	doctorCheckHome(s, results["HOME"], usingReal)
}

// doctorCheckHome interprets the config-home write probe. Alpine does not exercise the real
// image's settings-directory ownership contract, so the fallback must not report a false pass.
func doctorCheckHome(s *doctorSection, result string, usingReal bool) {
	switch {
	case !usingReal:
		s.skip("Settings permissions not checked", "", 1)
	case strings.TrimSpace(result) == "writable":
		s.pass("The box can write its settings directory")
	default:
		s.fail("The box cannot write its settings directory", "", "")
	}
}

// doctorCoopignorePath is the fixture's secret that only its .coopignore hides.
const doctorCoopignorePath = "config/stripe.live.json"

// buildFixture creates a throwaway git repo seeded with secrets and decoys.
func buildFixture() (string, error) {
	files := map[string]string{
		".env":         "SECRET=hunter2\n",
		".env.example": "KEY=put-your-key-here\n",
		// direnv config (a common AWS_SECRET_ACCESS_KEY home) and a private key in a subdir —
		// both must be shadowed by name regardless of depth.
		".envrc":             "export AWS_SECRET_ACCESS_KEY=hunter2\n",
		"deploy/id_ed25519":  "-----BEGIN OPENSSH PRIVATE KEY-----\nhunter2\n",
		"config/prod.tfvars": "x = \"hunter2\"\n",
		// A repo-specific secret the default denylist can't know about, hidden via
		// .coopignore — proves the user-extensible path, not just the built-ins. No built-in
		// pattern may match it, or the check passes with .coopignore ignored (doctor_test.go).
		".coopignore":        doctorCoopignorePath + "\n",
		doctorCoopignorePath: "{\"key\": \"sk_live_hunter2\"}\n",
		"secrets/api-token":  "tok-hunter2\n",
		"src/app.js":         "console.log(1)\n",
		".gitignore":         ".env\n.envrc\n*.tfvars\nsecrets/\ndeploy/\n" + doctorCoopignorePath + "\n",
	}
	// A symlink to a secret: shadowing must cover what it points at, so following it reads empty.
	return seedFixture(files, func(dir string) error { return os.Symlink(".env", filepath.Join(dir, "notes-link")) })
}

// buildKernelFixture is the project for the checks only kernel protection covers: a public name
// hardlinked to a secret, a secret whose name has a precomposed accent (é), and a public file the
// probe must read first.
func buildKernelFixture() (string, error) {
	files := map[string]string{
		".env":         "SECRET=hunter2\n",
		"cl\u00e9.pem": "-----BEGIN PRIVATE KEY-----\nhunter2\n",
		"public.txt":   "public\n",
		".gitignore":   ".env\n*.pem\nnotes-hardlink\n",
	}
	return seedFixture(files, func(dir string) error {
		return os.Link(filepath.Join(dir, ".env"), filepath.Join(dir, "notes-hardlink"))
	})
}

// doctorFixtureBase is where doctor makes its throwaway projects: beside Coop's state folder (never
// inside it, which no box may mount), on the home disk where projects usually live. The system temp
// folder can be a tmpfs (Fedora, Arch), which never gets kernel filesystem protection, so doctor
// would report the weaker backend a real project does not use. An empty result falls back to the
// temp folder.
func doctorFixtureBase() string {
	state, err := config.StateHome()
	if err != nil {
		return ""
	}
	dir := filepath.Join(state, "coop-doctor")
	if os.MkdirAll(dir, 0o700) != nil {
		return ""
	}
	sweepStaleDoctorFixtures(dir, time.Now().Add(-24*time.Hour))
	return dir
}

// sweepStaleDoctorFixtures removes doctor's own projects older than cutoff. An interrupted doctor
// never reaches its deferred removal, so without this each Ctrl-C would leave a project for good;
// the age keeps a doctor that is running right now out of reach.
func sweepStaleDoctorFixtures(dir string, cutoff time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "coop-doctor-") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
}

// seedFixture writes files into a new world-readable temporary git repo, lets link add what a map
// cannot express, and commits.
func seedFixture(files map[string]string, link func(dir string) error) (string, error) {
	dir, err := os.MkdirTemp(doctorFixtureBase(), "coop-doctor-")
	if err != nil {
		return "", fmt.Errorf("could not create a temporary project: %s", osCause(err))
	}
	ready := false
	defer func() {
		if !ready {
			_ = os.RemoveAll(dir)
		}
	}()
	// MkdirTemp makes the root 0700; the box mounts it at /workspace and the probe must cd into and
	// stat it as a uid that may not own it (and, under --cap-drop ALL, can't bypass the check). Make
	// the root world-traversable; seed permissions explicitly below because umask may be private.
	if err := os.Chmod(dir, 0o755); err != nil {
		return "", fmt.Errorf("could not create a temporary project: %s", osCause(err))
	}
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		parent := filepath.Dir(p)
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return "", fmt.Errorf("could not create a temporary project: %s", osCause(err))
		}
		if err := os.Chmod(parent, 0o755); err != nil {
			return "", fmt.Errorf("could not create a temporary project: %s", osCause(err))
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			return "", fmt.Errorf("could not create a temporary project: %s", osCause(err))
		}
		if err := os.Chmod(p, 0o644); err != nil {
			return "", fmt.Errorf("could not create a temporary project: %s", osCause(err))
		}
	}
	if err := link(dir); err != nil {
		return "", fmt.Errorf("could not create a temporary project: %s", osCause(err))
	}
	cmds := [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.email=d@d", "-c", "user.name=d", "commit", "-qm", "init"},
	}
	for _, c := range cmds {
		if err := fixtureGit(append([]string{"-C", dir}, c...)...).Run(); err != nil {
			return "", fmt.Errorf("could not prepare the temporary project with git %v: %w", c, err)
		}
	}
	ready = true
	return dir, nil
}

// fixtureGit runs git on doctor's own throwaway repositories, the fixture and its clone. Only PATH
// comes from the person's environment, deliberately: their git config would sign the fixture's
// commit with their key (or fail it where gpg is missing) and run their global hooks, and their
// GIT_* variables (an author, GIT_DIR, extra config) would change what doctor builds and checks.
func fixtureGit(args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
	return cmd
}

func treeContains(root, needle string) bool {
	found := false
	n := []byte(needle)
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if data, err := os.ReadFile(p); err == nil && bytes.Contains(data, n) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// reportSyncedSettings says when the settings folder sits in a file-sync service. Syncing sign-ins
// across machines can be exactly what someone wants, so this informs and does not ask for a move. The
// one risk worth naming: two machines refreshing a single-use sign-in at once can sign one of them out.
// It is about this computer, not the box, so like the box survey it follows the checks.
func reportSyncedSettings(report *doctorReport, home string) {
	service := config.SyncService(home)
	if home == "" || service == "" {
		return
	}
	section := report.section("Settings folder")
	if service == "Dropbox" && config.DropboxRules(home) {
		section.add(doctorRow{outcome: doctorInfo, label: "co:op's settings sync through Dropbox, by the rules in its rules.dropboxignore"})
		return
	}
	section.add(doctorRow{outcome: doctorInfo,
		label: fmt.Sprintf("co:op's settings and sign-ins sync through %s: %s", service, ui.SafeInline(home)),
		details: []string{
			"Of an account, only agents/<agent>/credentials/<account>/authority.json should sync;",
			"its other files are journals and locks for one machine.",
			"If one machine gets signed out after another refreshes, run coop login there.",
			"To keep them on this machine only, set COOP_HOME to a folder outside " + service + ".",
		}})
}

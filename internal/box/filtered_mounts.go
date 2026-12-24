package box

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/boxlimit"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// filteredExtraArgs reduces COOP_RUN_ARGS and a run's own extra arguments to
// bind mounts, explicit environment assignments, labels and the operator's
// writable layer quota on Docker. A mount becomes an ordinary extra mount —
// the same exposure, parent and inode checks apply. An environment variable is
// not a network decision at all: the GATEWAY is the boundary, so a review run's
// `-e COOP_REVIEW=1` changes what the workload knows, never what it can reach;
// a label changes neither. Anything else is refused BY NAME: a runtime argument this release has not
// qualified could hand the workload another network, another user or another
// capability, and a filtered run that quietly dropped it would enforce a policy
// the operator never chose.
func filteredExtraArgs(configured, spec []string) ([]string, error) {
	return limitedExtraArgs(configured, spec, false)
}

func appleExtraArgs(configured, spec []string) ([]string, error) {
	options, err := filteredExtraArgs(configured, spec)
	if err != nil {
		return nil, err
	}
	if err := checkAppleOptions(options); err != nil {
		return nil, err
	}
	return options, nil
}

// Only flag positions in normalized pairs are options. A label value
// can start with the same text as a Docker flag.
func checkAppleOptions(options []string) error {
	for i := 0; i < len(options); i += 2 {
		if options[i] == "--storage-opt" {
			return errors.New("the --storage-opt writable layer limit requires Docker")
		}
	}
	return nil
}

func limitedExtraArgs(configured, spec []string, isolated bool) ([]string, error) {
	all := append(append([]string{}, configured...), spec...)
	var out []string
	var layer bool
	for i := 0; i < len(all); i++ {
		name, inline, hasInline := strings.Cut(all[i], "=")
		// Recognize the argument BEFORE consuming anything after it: a bare
		// boolean flag has no value, and reporting it as "needs a value" would
		// name the wrong problem.
		want := "a bind mount"
		switch name {
		case "--storage-opt":
			if layer || i >= len(configured) || !hasInline && i+1 >= len(configured) {
				return nil, errors.New("set --storage-opt size=<size> only once, in COOP_RUN_ARGS")
			}
			layer = true
		case "-v", "--volume", "--mount":
		case "-e", "--env":
			want = "a KEY=VALUE assignment"
		case "-l", "--label":
			// Metadata on the agent container — fleet accounting, a test supervisor's reaping
			// key. It changes neither what the box knows nor what it can reach, and the container
			// allowlist (validateMountsContext) already admits it; only this filter refused it.
			want = "a KEY=VALUE label"
		default:
			if isolated {
				return nil, fmt.Errorf("an isolated fork takes only mounts, KEY=VALUE environment, labels and a Docker layer size in runtime extras; %q is not supported — drop it, or use an ordinary fork", name)
			}
			return nil, fmt.Errorf("a filtered box takes only bind mounts, KEY=VALUE environment, labels and a Docker layer size in COOP_RUN_ARGS; %q is none of those — drop it, or run with --egress open", name)
		}
		value := inline
		if !hasInline {
			if i+1 >= len(all) {
				return nil, fmt.Errorf("%s needs %s after it", name, want)
			}
			i++
			value = all[i]
		}
		switch name {
		case "--storage-opt":
			n, ok := boxlimit.LayerSize(value)
			if !ok {
				return nil, errors.New("--storage-opt accepts only size=<size> in whole 4 KiB blocks, for example size=8G")
			}
			out = append(out, "--storage-opt", "size="+strconv.FormatInt(n, 10))
		case "--mount":
			mount, err := bindMountShorthand(value)
			if err != nil {
				return nil, err
			}
			out = append(out, "-v", mount)
		case "-e", "--env":
			kind := "a filtered box"
			if isolated {
				kind = "an isolated fork"
			}
			if err := checkEnvAssignment(value, kind); err != nil {
				return nil, err
			}
			out = append(out, "-e", value)
		case "-l", "--label":
			if err := checkLabelAssignment(value); err != nil {
				return nil, err
			}
			out = append(out, "--label", value)
		default:
			out = append(out, "-v", value)
		}
	}
	return out, nil
}

// checkEnvAssignment refuses the pass-through spelling (`-e KEY`), which imports
// whatever the operator's shell happens to be holding into a box built to be
// reproducible, and any value the argument list could not carry intact. kind names the box.
func checkEnvAssignment(value, kind string) error {
	key, _, ok := strings.Cut(value, "=")
	if !ok {
		return fmt.Errorf("-e %s needs a value: write -e %s=<value>, since %s does not pass your shell's environment through", value, value, kind)
	}
	if key == "" || strings.ContainsAny(value, "\x00\r\n") {
		return errors.New("-e needs a plain KEY=VALUE assignment, on one line")
	}
	return nil
}

// checkLabelAssignment holds a label to the same one-line KEY=VALUE shape as an environment
// assignment. Docker would accept a bare KEY as an empty label; a filtered run refuses the
// ambiguity the same way it refuses `-e HOME`.
func checkLabelAssignment(value string) error {
	key, _, ok := strings.Cut(value, "=")
	if !ok || key == "" || strings.ContainsAny(value, "\x00\r\n") {
		return fmt.Errorf("--label needs a plain KEY=VALUE assignment, on one line; %q is not", value)
	}
	return nil
}

// bindMountShorthand rewrites one --mount descriptor into the -v form the
// filtered mount plan already validates, so there is one mount grammar here and
// not two. Only type=bind is accepted: every other mount type is a different
// qualification question.
func bindMountShorthand(value string) (string, error) {
	reader := csv.NewReader(strings.NewReader(value))
	fields, err := reader.Read()
	if err != nil {
		return "", errors.New("--mount could not be read; it takes source=…,target=… fields separated by commas")
	}
	if _, err := reader.Read(); err != io.EOF {
		return "", errors.New("--mount must contain one descriptor")
	}
	var source, target string
	readonly := false
	seen := map[string]bool{}
	for _, field := range fields {
		key, field, _ := strings.Cut(field, "=")
		switch key {
		case "src":
			key = "source"
		case "destination", "dst":
			key = "target"
		case "ro":
			key = "readonly"
		}
		if seen[key] {
			return "", errors.New("--mount repeats a descriptor field")
		}
		seen[key] = true
		switch key {
		case "type":
			if field != "bind" {
				return "", fmt.Errorf("--mount type=%s is refused: only bind mounts are accepted here", field)
			}
		case "source":
			source = field
		case "target":
			target = field
		case "readonly":
			if field != "" && field != "true" && field != "false" {
				return "", errors.New("--mount readonly must be true or false")
			}
			readonly = field == "" || field == "true"
		default:
			return "", fmt.Errorf("--mount does not take the field %q here; use source=, target= and readonly=", key)
		}
	}
	if !seen["type"] {
		return "", errors.New("--mount requires type=bind")
	}
	if source == "" || target == "" {
		return "", errors.New("--mount needs both source= and target=")
	}
	if strings.ContainsAny(source+target, ":\x00\r\n") {
		return "", errors.New("--mount paths cannot contain shorthand delimiters or control bytes")
	}
	if readonly {
		return source + ":" + target + ":ro", nil
	}
	return source + ":" + target, nil
}

func (f *filteredExecution) validateMountsContext(ctx context.Context, options, files, directories []string) error {
	root, err := f.store.RunFilesPath(f.record.ID)
	if err != nil || root != f.runfiles {
		return errors.New("network workload files changed during composition")
	}
	generated := make(map[string]os.FileInfo, len(files)+len(directories))
	for _, list := range [][]string{files, directories} {
		for _, name := range list {
			canonical, err := filepath.EvalSymlinks(name)
			info, statErr := os.Lstat(name)
			rel, relErr := filepath.Rel(root, name)
			if err != nil || statErr != nil || relErr != nil || canonical != name || rel == "." || !filepath.IsLocal(rel) ||
				!info.IsDir() && !info.Mode().IsRegular() {
				return errors.New("generated network workload mount is not an owned descendant")
			}
			generated[name] = info
		}
	}
	var exposed, volumes []string
	bindings := map[string]os.FileInfo{}
	directoryRoots := append([]string{}, f.unsafeRoots...)
	directoryRoots = append(directoryRoots, f.record.Project)
	observations, err := LiveBoxes(f.record.Project, "")
	if err != nil {
		return err
	}
	for _, observation := range observations {
		directoryRoots = append(directoryRoots, observation.Record.Workspace)
	}
	var memory, shm string
	var layer bool
	var tmpfs []string // every --tmpfs in these options
	for i := 0; i < len(options); i++ {
		switch options[i] {
		case "--init", "-i", "-t", "-it":
			continue
		case "--label", "-e", "-w", "--pids-limit", "--cpus":
			i++
			if i >= len(options) {
				return errors.New("incomplete restricted workload option")
			}
			continue
		case "--cap-drop", "--security-opt":
			key := options[i]
			i++
			if i >= len(options) || key == "--cap-drop" && options[i] != "ALL" || key == "--security-opt" && options[i] != "no-new-privileges" {
				return errors.New("restricted workload security options cannot be overridden")
			}
			continue
		case "--storage-opt":
			i++
			if layer || i >= len(options) {
				return errors.New("invalid or repeated restricted workload storage limit")
			}
			if _, ok := boxlimit.LayerSize(options[i]); !ok {
				return errors.New("invalid restricted workload storage limit")
			}
			layer = true
			continue
		case "--memory", "--shm-size", "--tmpfs":
			// Both private mounts are sized for the effective memory limit, in either order.
			key := options[i]
			i++
			if i >= len(options) {
				return errors.New("incomplete restricted workload option")
			}
			switch key {
			case "--memory":
				if memory != "" || options[i] == "" {
					return errors.New("invalid or repeated restricted workload memory limit")
				}
				memory = options[i]
			case "--shm-size":
				if shm != "" || options[i] == "" {
					return errors.New("invalid or repeated restricted workload shared memory size")
				}
				shm = options[i]
			default:
				tmpfs = append(tmpfs, options[i])
			}
			continue
		case "-v", "--mount", "--env-file":
		default:
			return errors.New("restricted workload option is not supported")
		}
		kind := options[i]
		i++
		if i >= len(options) {
			return errors.New("incomplete network workload mount")
		}
		source := options[i]
		descriptor := kind == "--mount"
		if descriptor {
			var err error
			source, err = bindMountShorthand(source)
			if err != nil {
				return err
			}
			kind = "-v"
		}
		if kind == "-v" {
			parts := strings.Split(source, ":")
			if len(parts) != 2 && len(parts) != 3 || len(parts) == 3 && parts[2] != "ro" || len(parts) > 1 && !filepath.IsAbs(parts[1]) {
				return errors.New("ambiguous network workload mount")
			}
			if descriptor {
				if !filepath.IsAbs(parts[0]) {
					return errors.New("network bind descriptor source must be absolute")
				}
				// Retain --mount's refusal to create missing sources; normalize only its spelling.
				options[i] = networkMount("bind", parts[0], parts[1], len(parts) == 3)
			}
			source = parts[0]
			// A named volume has no host path here. Its backing source is a
			// daemon fact, inspected below, never guessed from this string.
			if !looksLikePath(source) {
				// The task-channel volume coop created this run is owned and run-private (it holds
				// only coop's socket, mounted read-only); its backing mountpoint is inside the
				// daemon VM, so it is exempt from host-path exposure like this run's generated files.
				// This run's SSH channel volume likewise.
				if f.taskVolume != "" && source == f.taskVolume || f.sshVolume != "" && source == f.sshVolume {
					continue
				}
				volumes = append(volumes, source)
				continue
			}
		}
		if !filepath.IsAbs(source) || strings.ContainsAny(source, "\x00\r\n") {
			return errors.New("network workload source must be an absolute host path")
		}
		if prior, ok := generated[source]; ok {
			info, err := os.Lstat(source)
			if err != nil || !os.SameFile(prior, info) || kind == "--env-file" && !info.Mode().IsRegular() {
				return errors.New("generated network workload source was replaced")
			}
			if kind == "-v" {
				bindings[source] = info
			}
			continue
		}
		if kind == "--env-file" {
			return errors.New("restricted workload environment must be an owned immutable snapshot")
		}
		canonical, err := filepath.EvalSymlinks(source)
		if err != nil {
			return unresolvedBindSource(source, f.record.Endpoint, err)
		}
		if strings.ContainsAny(canonical, ":\x00\r\n") {
			return errors.New("network workload source cannot be frozen unambiguously")
		}
		if err := checkRuntimeControlReach(canonical, f.record.Endpoint); err != nil {
			return err
		}
		info, err := os.Lstat(canonical)
		if err != nil || !info.IsDir() && !info.Mode().IsRegular() {
			return errors.New("network workload mount source is not a regular file or directory")
		}
		parts := strings.Split(options[i], ":")
		if descriptor {
			shorthand, err := bindMountShorthand(options[i])
			if err != nil {
				return err
			}
			parts = strings.Split(shorthand, ":")
			options[i] = networkMount("bind", canonical, parts[1], len(parts) == 3)
		} else {
			parts[0] = canonical
			options[i] = strings.Join(parts, ":")
		}
		bindings[canonical] = info
		exposed = append(exposed, canonical)
		if info.IsDir() {
			directoryRoots = append(directoryRoots, canonical)
		}
	}
	if shm != "" && shm != strconv.FormatInt(sharedMemoryBytes(memory, f.daemonMemory), 10) {
		return errors.New("restricted workload shared memory size differs from the plan")
	}
	// One tmpfs at most, and exactly the one coop plans for this box, size included.
	if len(tmpfs) > 1 || len(tmpfs) == 1 && tmpfs[0] != gateTmpfsOption(gateTmpfsBytes(memory, f.daemonMemory)) {
		return errors.New("restricted workload tmpfs is not the gate's temp folder")
	}
	if err := f.store.CheckExposure(exposed); err != nil {
		return err
	}
	if err := f.store.CheckExposure(directoryRoots); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, filteredControlTimeout)
	defer cancel()
	if err := f.checkNamedVolumeExposure(ctx, volumes); err != nil {
		return err
	}
	for _, source := range exposed {
		for _, root := range directoryRoots {
			if err := safeBindParent(source, root); err != nil {
				return err
			}
		}
	}
	authoritySpec := f.authoritySpec
	if authoritySpec.Repo == "" {
		authoritySpec.Repo, authoritySpec.PolicyRepo = f.record.Project, f.record.Project
	}
	allowedSources := make(map[string]bool, len(generated))
	allowedEnvFiles := make(map[string]bool, len(generated))
	for source, info := range generated {
		allowedSources[source] = true
		if info.Mode().IsRegular() {
			allowedEnvFiles[source] = true
		}
	}
	allowedVolumes := map[string]bool{}
	if f.taskVolume != "" {
		allowedVolumes[f.taskVolume] = true
	}
	if f.sshVolume != "" {
		allowedVolumes[f.sshVolume] = true
	}
	allow, err := protectRunPrivateState(f.authorityConfig, authoritySpec,
		authorityMountAllowlist{sources: allowedSources, envFiles: allowedEnvFiles, sourceTrees: directories, volumes: allowedVolumes, privateRoots: []string{f.runfiles}})
	if err != nil {
		return err
	}
	if err := validateAuthorityMounts(ctx, authoritySpec, options, f.store.Path(), f.docker.ExistingNamedVolumeExposure, allow); err != nil {
		return err
	}
	f.bindSources = bindings
	return f.checkBindings()
}

// Docker accepts bind paths, not directory capabilities. A nested source whose
// parent an agent can rename cannot be qualified by restatting it before start.
// Keep live root binds; refuse nested overlays rather than silently copy them
// into a stale snapshot or remove their read-only protection.
func safeBindParent(source, root string) error {
	if root == "" {
		return nil
	}
	rootInfo, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("the parent directory of a mount could not be checked")
	}
	if !rootInfo.IsDir() {
		return nil
	}
	for parent := filepath.Dir(source); ; parent = filepath.Dir(parent) {
		info, err := os.Stat(parent)
		if err != nil {
			return errors.New("network mount parent identity is unavailable")
		}
		if os.SameFile(rootInfo, info) {
			return errors.New("a filtered box cannot mount a directory whose parent the agent can write; mount an independent repository or credential root instead")
		}
		if parent == filepath.Dir(parent) {
			return nil
		}
	}
}

func (f *filteredExecution) checkBindings() error {
	observations, err := LiveBoxes(f.record.Project, "")
	if err != nil {
		return err
	}
	var roots []string
	for _, observation := range observations {
		roots = append(roots, observation.Record.Workspace)
	}
	if err := f.store.CheckExposure(roots); err != nil {
		return err
	}
	for source, prior := range f.bindSources {
		info, err := os.Lstat(source)
		if err != nil || !os.SameFile(info, prior) || info.Mode().Type() != prior.Mode().Type() {
			return errors.New("restricted bind source changed after capture")
		}
		for _, root := range roots {
			if err := safeBindParent(source, root); err != nil {
				return err
			}
		}
	}
	return nil
}

// Verify the daemon's configured topology before start; Docker installs binds
// during start. Frozen, independent source roots above close the agent's path
// replacement opportunity. Inspection strings alone are not inode custody.
func verifyNetworkMounts(actual []runtime.DockerMount, tmpfs map[string]string, options []string) error {
	expected, err := networkMountPlan(options)
	if err != nil {
		return err
	}
	// Docker reports --tmpfs in HostConfig.Tmpfs, not in Mounts. Verify its
	// options too: a writable private directory without UID/mode/noexec is
	// not interchangeable with the requested guard IPC boundary.
	remainingTmpfs := len(tmpfs)
	for i := 0; i < len(options); i++ {
		if options[i] == "--tmpfs" {
			i++
			destination, constraints, ok := strings.Cut(options[i], ":")
			if !ok || tmpfs[destination] != constraints {
				return errors.New("restricted container tmpfs differs from the plan")
			}
			delete(expected, destination)
			remainingTmpfs--
		}
	}
	if remainingTmpfs != 0 || len(actual) != len(expected) {
		return errors.New("restricted container has unexpected mount topology")
	}
	seen := map[string]bool{}
	for _, mount := range actual {
		want, ok := expected[mount.Destination]
		if !ok || seen[mount.Destination] || want.Type != mount.Type || want.RW != mount.RW {
			return errors.New("restricted container mount identity differs from the plan")
		}
		seen[mount.Destination] = true
		switch want.Type {
		case "bind":
			if want.Source != mount.Source {
				return errors.New("restricted container bind source differs from the plan")
			}
		case "volume":
			if mount.Name != want.Name {
				return errors.New("restricted container volume differs from the plan")
			}
		case "tmpfs":
		default:
			return errors.New("restricted container mount type is not supported")
		}
	}
	return nil
}

func networkMountPlan(options []string) (map[string]runtime.DockerMount, error) {
	result := map[string]runtime.DockerMount{}
	for i := 0; i < len(options); i++ {
		kind := options[i]
		if kind != "-v" && kind != "--mount" && kind != "--tmpfs" {
			continue
		}
		i++
		if i == len(options) {
			return nil, errors.New("incomplete restricted mount plan")
		}
		mount := runtime.DockerMount{RW: true}
		switch kind {
		case "-v":
			parts := strings.Split(options[i], ":")
			if len(parts) != 2 && len(parts) != 3 || len(parts) == 3 && parts[2] != "ro" {
				return nil, errors.New("ambiguous restricted mount plan")
			}
			mount.Source, mount.Destination, mount.Type = parts[0], parts[1], "bind"
			mount.RW = len(parts) == 2
			if !filepath.IsAbs(mount.Source) {
				mount.Type, mount.Name = "volume", mount.Source
				mount.Source = ""
			}
		case "--mount":
			fields, err := csv.NewReader(strings.NewReader(options[i])).Read()
			if err != nil {
				return nil, errors.New("invalid restricted mount descriptor")
			}
			for _, field := range fields {
				key, value, _ := strings.Cut(field, "=")
				switch key {
				case "type":
					mount.Type = value
				case "source":
					mount.Source = value
				case "target":
					mount.Destination = value
				case "readonly":
					mount.RW = false
				default:
					return nil, errors.New("unknown restricted mount field")
				}
			}
			if mount.Type == "volume" {
				mount.Name, mount.Source = mount.Source, ""
			}
		case "--tmpfs":
			mount.Type = "tmpfs"
			mount.Destination, _, _ = strings.Cut(options[i], ":")
		}
		if !filepath.IsAbs(mount.Destination) {
			return nil, errors.New("restricted mount destination is not absolute")
		}
		if _, duplicate := result[mount.Destination]; duplicate {
			return nil, errors.New("restricted mount destination occurs twice")
		}
		result[mount.Destination] = mount
	}
	return result, nil
}

// runtimeControlPaths are the host directories a filtered box may never bind. A
// gateway is the boundary for PACKETS; a bind of /var/run hands the agent the
// Docker socket, and one curl over it starts a privileged, host-networked
// sibling that never meets the gateway at all. The same reasoning covers the
// kernel interfaces (/proc, /sys, /dev) and the root of the filesystem.
var runtimeControlPaths = []string{"/var/run", "/run", "/proc", "/sys", "/dev", "/"}

// checkRuntimeControlReach refuses a bind source that IS, or CONTAINS, the
// runtime's own control surfaces. endpoint is the exact Docker endpoint this
// run is bound to, so a daemon socket outside the usual places is covered too.
func checkRuntimeControlReach(canonical, endpoint string) error {
	protected := append([]string{}, runtimeControlPaths...)
	if socket, ok := strings.CutPrefix(endpoint, "unix://"); ok && filepath.IsAbs(socket) {
		protected = append(protected, socket)
	}
	for _, path := range protected {
		real, err := resolveExisting(path)
		if err != nil {
			return errors.New("this mount could not be checked against Docker's own paths, so a filtered box will not take it")
		}
		if canonical == real || strings.HasPrefix(real, canonical+string(filepath.Separator)) {
			return fmt.Errorf("a filtered box cannot mount %s: it is or holds %s, which reaches Docker or the kernel — a container started that way would never meet the gateway", canonical, path)
		}
	}
	return nil
}

// checkBindSources checks the host bind sources among a filtered run's extra arguments, already
// reduced to -v, -e, --storage-opt and --label pairs (filteredExtraArgs), before Docker does any work for the
// run. A named volume has no host path to check here, and a relative source or a mount without a
// target is refused with the rest of the mount plan (validateMountsContext), which repeats these
// checks on the paths it freezes.
func checkBindSources(extra []string, endpoint string) error {
	for i := 0; i+1 < len(extra); i += 2 {
		source, _, bind := strings.Cut(extra[i+1], ":")
		if extra[i] != "-v" || !bind || !filepath.IsAbs(source) {
			continue
		}
		canonical, err := filepath.EvalSymlinks(source)
		if err != nil {
			return unresolvedBindSource(source, endpoint, err)
		}
		if err := checkRuntimeControlReach(canonical, endpoint); err != nil {
			return err
		}
	}
	return nil
}

// unresolvedBindSource names a bind source that does not resolve on this machine. On a Mac, /proc,
// /run and /sys exist only in Docker's VM, where the bind would reach them, so a missing path that
// is or holds a control path is refused as one. Any other missing path is named as missing: Docker
// would create an empty folder there, and a filtered box mounts only what exists.
func unresolvedBindSource(source, endpoint string, err error) error {
	if nearest, resolveErr := resolveExisting(source); resolveErr == nil {
		if reach := checkRuntimeControlReach(nearest, endpoint); reach != nil {
			return reach
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("a filtered box cannot mount %s: it does not exist on this machine — create it, or remove it from COOP_RUN_ARGS", source)
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return fmt.Errorf("a filtered box cannot mount %s: %v", source, err)
}

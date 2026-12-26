//go:build boxruntimee2e || filesystemruntimee2e || networkruntimee2e || providerlivee2e || acpe2e

package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// A killed child cannot close its admissions. Recover only this test binary's
// private registry before stopping any controller. A leased admission can be
// skipped without an error, so require its references to be gone too.
//
// It works on the state root the environment names now, and fails when a controller recorded there
// still has its container or its pin folder afterwards.
func cleanupRecordedTestControllers() error {
	names, err := recordedTestFilesystemControllers()
	if err != nil {
		return err
	}
	return errors.Join(retireTestFilesystemControllers(), filesystemControllersLeft(names))
}

func retireTestFilesystemControllers() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := recoverFilesystemAdmissions(ctx, runtime.Runtime{Name: "docker"}, ""); err != nil {
		return err
	}
	used, err := referencedControllers()
	if err != nil {
		return err
	}
	if len(used) != 0 {
		return errors.New("test admissions still reference filesystem controllers")
	}
	return retireTestControllerImage("")
}

// recordedTestFilesystemControllers names the controllers with a folder under the current state root.
func recordedTestFilesystemControllers() ([]string, error) {
	state, err := serviceStateRoot("filesystem-controllers")
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(state)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if name := controllerOfDirectory(entry.Name()); entry.IsDir() && name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// filesystemControllerContainers maps each controller that has a container, running or stopped, to
// the state folder the container binds.
func filesystemControllerContainers(ctx context.Context) (map[string]string, error) {
	out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--no-trunc", "--filter", "label=coop.filesystem.role=controller", "--format", "{{.Names}}\t{{.Mounts}}").Output()
	if err != nil {
		return nil, fmt.Errorf("list filesystem controller containers: %w", err)
	}
	containers := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, mounts, _ := strings.Cut(line, "\t")
		name = strings.TrimSuffix(name, "-controller")
		if !fsfilter.ValidController(name) {
			continue
		}
		containers[name] = ""
		for _, mount := range strings.Split(mounts, ",") {
			if strings.Contains(mount, controllerStateFolder) {
				containers[name] = runtime.DockerHostPath(mount)
			}
		}
	}
	return containers, nil
}

// filesystemControllerPins names the controllers with a pin folder in the Docker VM. Only a container
// sees /sys/fs/bpf there, so it asks one made from the client image the run names, which is local:
// nothing is pulled. Without that image the answer is nil and pin folders go unchecked.
func filesystemControllerPins(ctx context.Context) (map[string]bool, error) {
	image := os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE")
	if image == "" {
		return nil, nil
	}
	out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull", "never", "--network", "none", "--user", "0", "--entrypoint", "sh",
		"--mount", "type=bind,source=/sys/fs/bpf,target=/pins,readonly", image, "-c", "ls /pins").Output()
	if err != nil {
		return nil, fmt.Errorf("list filesystem controller pin folders: %w", err)
	}
	pins := map[string]bool{}
	for _, name := range strings.Fields(string(out)) {
		if fsfilter.ValidController(name) {
			pins[name] = true
		}
	}
	return pins, nil
}

// filesystemControllersLeft is the count check: it fails when one of the named controllers still has
// a container or a pin folder, and names each one left.
func filesystemControllersLeft(names []string) error {
	if len(names) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	containers, err := filesystemControllerContainers(ctx)
	if err != nil {
		return err
	}
	pins, err := filesystemControllerPins(ctx)
	if err != nil {
		return err
	}
	var left []string
	for _, name := range names {
		if _, ok := containers[name]; ok {
			left = append(left, "container "+name+"-controller")
		}
		if pins[name] {
			left = append(left, "pin folder /sys/fs/bpf/"+name)
		}
	}
	if len(left) == 0 {
		return nil
	}
	sort.Strings(left)
	return fmt.Errorf("the live filesystem tests left %d of their controller containers and pin folders behind: %s", len(left), strings.Join(left, ", "))
}

func retireTestControllerImage(image string) error {
	state, err := serviceStateRoot("filesystem-controllers")
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(state)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var problems []error
	rt := runtime.Runtime{Name: "docker"}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "coop-fs-controller-") {
			continue
		}
		r, err := readFilesystemController(filepath.Join(state, entry.Name()))
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if image != "" && r.Image != image {
			continue
		}
		docker, err := runtime.BindDockerForSetup(ctx, rt, r.Endpoint, r.DaemonID)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		err = docker.RemoveContainer(ctx, r.Container)
		docker.Close()
		if err != nil {
			problems = append(problems, err)
		}
	}
	_, err = recoverFilesystemControllers(ctx, rt, nil)
	return errors.Join(append(problems, err)...)
}

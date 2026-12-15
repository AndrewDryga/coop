//go:build boxruntimee2e || filesystemruntimee2e || networkruntimee2e

package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/runtime"
)

var composeDockerTest bool

func init() { cleanupFilesystemRuntime = cleanupTestFilesystemControllers }

// A killed child cannot close its admissions. Recover only this test binary's
// private registry before stopping any controller. A leased admission can be
// skipped without an error, so require its references to be gone too.
func cleanupTestFilesystemControllers() error {
	if !composeDockerTest && os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" && os.Getenv("COOP_NETWORK_TRIAL_STATE") == "" {
		return nil
	}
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
	return cleanupTestFilesystemControllerImage("")
}

func cleanupTestFilesystemControllerImage(image string) error {
	if !composeDockerTest && os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" && os.Getenv("COOP_NETWORK_TRIAL_STATE") == "" {
		return nil
	}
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

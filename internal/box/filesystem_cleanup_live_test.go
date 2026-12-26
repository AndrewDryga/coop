//go:build boxruntimee2e || filesystemruntimee2e || networkruntimee2e

package box

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

var composeDockerTest bool

func init() {
	beginFilesystemRuntime = noteFilesystemControllersBeforeRun
	cleanupFilesystemRuntime = finishTestFilesystemRuntime
}

// PrepareTaskFilesystemState gives the external task channel tests the same
// controller cleanup as the filesystem suite, including direct go test runs.
func PrepareTaskFilesystemState(t *testing.T) {
	t.Helper()
	t.Setenv("COOP_FILESYSTEM_RUNTIME_TEST", "1")
	liveServiceState(t)
}

// liveServiceState gives a live test a state root of its own, and retires the filesystem controller
// the test started under it before the folder goes. A controller outlives its launch on purpose (it
// stays warm for the next one), so a test that only removes its state leaves the container running
// and its BPF links pinned in the Docker VM with no record that could ever retire them: 38 programs
// fit on one LSM hook, and about 12 such runs filled it on 2026-12-23. Registered after the folder
// and the variable, so it runs before the folder is removed and while the variable still names it.
func liveServiceState(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv(ServiceStateRootEnv, root)
	t.Cleanup(func() {
		if err := cleanupTestFilesystemControllers(); err != nil {
			t.Errorf("filesystem controllers under %s: %v", root, err)
		}
	})
	return root
}

func cleanupTestFilesystemControllers() error {
	if !composeDockerTest && os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" && os.Getenv("COOP_NETWORK_TRIAL_STATE") == "" {
		return nil
	}
	return cleanupRecordedTestControllers()
}

// controllersBeforeRun names the controller containers that existed when the test binary started;
// nil when the run does not check for the ones it orphaned.
var controllersBeforeRun map[string]string

func noteFilesystemControllersBeforeRun() error {
	if os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var err error
	controllersBeforeRun, err = filesystemControllerContainers(ctx)
	return err
}

// finishTestFilesystemRuntime retires what the run left under the test binary's shared state root,
// then fails on a controller that appeared during the run and whose state folder is gone: a test
// gave itself a state root and removed it with the controller still warm (liveServiceState retires
// it first). A controller whose folder exists belongs to a launch or a test run still in progress.
func finishTestFilesystemRuntime() error {
	err := cleanupTestFilesystemControllers()
	if controllersBeforeRun == nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	after, listErr := filesystemControllerContainers(ctx)
	var orphans []string
	for name, state := range after {
		if _, before := controllersBeforeRun[name]; before || state == "" {
			continue
		}
		if _, statErr := os.Lstat(state); errors.Is(statErr, os.ErrNotExist) {
			orphans = append(orphans, name)
		}
	}
	return errors.Join(err, listErr, filesystemControllersLeft(orphans))
}

func cleanupTestFilesystemControllerImage(image string) error {
	if !composeDockerTest && os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" && os.Getenv("COOP_NETWORK_TRIAL_STATE") == "" {
		return nil
	}
	return retireTestControllerImage(image)
}

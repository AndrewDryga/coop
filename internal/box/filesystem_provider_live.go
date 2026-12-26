//go:build providerlivee2e || acpe2e

package box

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// UseProviderServiceState gives the child test the same service registry as
// a real Coop process in its disposable home. The parent can then recover it
// even when the child is killed or a resume spans two child processes.
func UseProviderServiceState(t *testing.T) {
	t.Helper()
	home := filepath.Join(filepath.Dir(os.TempDir()), "home")
	if os.Getenv("HOME") != home || filepath.Base(os.TempDir()) != "tmp" {
		t.Fatal("expected the provider harness home and temporary folder")
	}
	t.Setenv(ServiceStateRootEnv, providerServiceState(home))
}

func providerServiceState(home string) string {
	return filepath.Join(home, ".local", "state", "coop")
}

// CleanupProviderFilesystem runs after supervisor shutdown but before the
// harness removes its layout. Never use the daemon-wide orphan sweep here.
func CleanupProviderFilesystem(t *testing.T, home string) {
	t.Helper()
	root := providerServiceState(home)
	t.Cleanup(func() {
		dir, err := filepath.EvalSymlinks(root)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil || dir != root || filepath.Base(home) != "home" {
			t.Error("unexpected provider service state folder")
			return
		}
		t.Setenv(ServiceStateRootEnv, root)
		// A renamed test binary can ignore the test override. Never clean its own home.
		state, err := serviceStateRoot("filesystem-controllers")
		if err != nil || state != filepath.Join(root, "filesystem-controllers") {
			t.Error("provider cleanup could not select its private registry")
			return
		}
		if err := cleanupRecordedTestControllers(); err != nil {
			t.Errorf("provider filesystem cleanup: %v", err)
		}
	})
}

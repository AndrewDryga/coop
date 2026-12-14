//go:build boxruntimee2e || filesystemruntimee2e || reviewwritee2e || networkruntimee2e

package box

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func fixtureRuntime(t *testing.T, cfg *config.Config) runtime.Runtime {
	t.Helper()
	if os.Getenv("COOP_RUNTIME") != "container" {
		return runtime.Runtime{Name: "docker"}
	}
	rt, err := runtime.Detect("container")
	if err != nil {
		t.Fatal(err)
	}
	PrepareRuntimeState(t, rt, cfg)
	return rt
}

// PrepareRuntimeState keeps test writes inside the test's local state. A
// prebuilt kernel can be reused, subject to the ordinary digest checks.
func PrepareRuntimeState(t *testing.T, rt runtime.Runtime, cfg *config.Config) {
	t.Helper()
	if !rt.AppleReady() {
		return
	}
	cfg.LocalDir = config.LocalRoot()
	seed := os.Getenv("COOP_TEST_APPLE_BOOT")
	if seed == "" {
		return
	}
	dst := filepath.Join(cfg.LocalDir, "apple-vm")
	if _, err := os.Stat(dst); err == nil {
		return
	}
	if err := os.MkdirAll(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(dst, os.DirFS(filepath.Join(seed, "apple-vm"))); err != nil {
		t.Fatal(err)
	}
}

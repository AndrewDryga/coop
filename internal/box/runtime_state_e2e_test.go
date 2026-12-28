//go:build boxruntimee2e || filesystemruntimee2e || reviewwritee2e || networkruntimee2e

package box

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/applevm"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// Docker Desktop can keep a temporary deny-delete ACL on nested bind
// targets for several seconds after --rm. Retry only on the test's own
// disposable directories. Never edit permissions or suppress cleanup errors.
func CleanupMountedTempDir(t *testing.T, dir string) {
	t.Helper()
	if goruntime.GOOS != "darwin" || os.Getenv("COOP_RUNTIME") == "container" {
		return
	}
	t.Cleanup(func() {
		deadline := time.Now().Add(time.Minute)
		for {
			err := os.RemoveAll(dir)
			if err == nil {
				return
			}
			if !errors.Is(err, os.ErrPermission) || time.Now().After(deadline) {
				t.Error(err)
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
	})
}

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
	if err := applevm.SeedTestBoot(os.Getenv("COOP_TEST_APPLE_BOOT"), cfg.LocalDir); err != nil {
		t.Fatal(err)
	}
}

func composeExec(t *testing.T, rt runtime.Runtime, repo, source, owner, command string) string {
	t.Helper()
	if rt.AppleReady() {
		var stdout, stderr bytes.Buffer
		code, err := rt.Run(nil, &stdout, &stderr, "exec", ComposeProjectFor(repo, owner)+"-probe", "sh", "-c", command)
		if err != nil || code != 0 {
			t.Fatalf("Apple service exec: %v (%d) %s", err, code, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	args := []string{
		"compose", "-p", ComposeProjectFor(repo, owner),
		"--project-directory", filepath.Dir(source), "--env-file", os.DevNull, "-f", source,
		"exec", "-T", "probe", "sh", "-c", command,
	}
	var stdout, stderr bytes.Buffer
	if err := runCompose(t.Context(), rt, &stdout, &stderr, "exec", args); err != nil {
		t.Fatalf("compose exec for owner %q: %v: %s", owner, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

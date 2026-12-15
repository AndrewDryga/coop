//go:build boxruntimee2e

package box

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/runtime"
)

type appleProbe struct {
	runtime.Runtime
	tag, id string
}

// The Apple CLI needs a reference. Pin it to the inspected client ID for
// the entire offline probe, including cancellation and child cleanup.
func (p appleProbe) RunWorkloadInterruptible(ctx context.Context, in io.Reader, out, stderr io.Writer, args ...string) (int, error) {
	index := slices.Index(args, p.id)
	if index < 0 {
		return -1, errors.New("expected locked client image")
	}
	alias := "coop-apple-probe:" + newAppleLaunchID()
	release, err := pinAppleTag(ctx, p.Runtime, p.tag, alias, p.id)
	if err != nil {
		return -1, err
	}
	args[index] = alias
	code, err := p.RunInterruptible(ctx, in, out, stderr, args...)
	return code, errors.Join(err, release())
}

func lockedFixture(t *testing.T) (lockedRunner, string, agents.ClientPlatform) {
	t.Helper()
	ctx := t.Context()
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatal(err)
	}
	platform := agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"}
	var docker *runtime.Docker
	if !rt.IsApple() {
		docker, err = runtime.BindDocker(ctx, rt, "", "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = docker.Close() })
		binding := networkRuntimeBinding(docker.Info(), docker.Endpoint())
		platform.OS, platform.Architecture = binding.OS, binding.Architecture
	} else if !rt.AppleReady() {
		t.Fatal("Apple Container is unavailable")
	}
	definition, _, _, err := lockedImageDefinition(platform)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	var runner lockedRunner
	if docker != nil {
		id, _, err = docker.Image(ctx, definition.Tag)
		runner = docker
	} else {
		// Apple setup packages the pinned clients into the managed base.
		definition.Tag = appleBase()
		id = rt.ImageIDContext(ctx, definition.Tag)
		runner = appleProbe{rt, definition.Tag, id}
	}
	if err != nil || id == "" {
		t.Fatalf("the locked client image %s is unavailable. Run coop net setup first: %v", definition.Tag, err)
	}
	t.Logf("offline clients: %s (%s), %s/%s", definition.Tag, id, platform.OS, platform.Architecture)
	return runner, id, platform
}

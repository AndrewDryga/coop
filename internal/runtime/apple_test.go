package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
)

func TestAppleBindingReportsCancelledInventory(t *testing.T) {
	rt := Runtime{Name: "container", composeDaemon: "pinned"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := rt.checkAppleBinding(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled identity check = %v", err)
	}
}

// Another installation can never download the image this operation needs, so that is a refusal. One
// that does not answer may be restarting, so the caller can try again.
func TestAppleServiceImageRefusesOnlyAnotherInstallation(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		refused      bool
	}{
		{"another installation", `echo '{"paths":{"appRoot":"/data","installRoot":"/usr/local"},"server":{"version":"1.7.1","commit":"abc"}}'`, true},
		{"stopped", "exit 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exe := filepath.Join(t.TempDir(), "container")
			if err := os.WriteFile(exe, []byte("#!/bin/sh\n"+tc.status+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			err := Runtime{Name: exe, appleReady: true, composeDaemon: "pinned"}.PullComposeImage(t.Context(), "postgres:17")
			if err == nil || errors.As(err, new(*ServiceImageRefused)) != tc.refused || errors.Is(err, errAppleChanged) != tc.refused {
				t.Fatalf("pull = %T %v, want refused: %v", err, err, tc.refused)
			}
		})
	}
}

func TestAppleRuntimeRequiresSupportedPair(t *testing.T) {
	const status = `{"status":"%s","host":{"architecture":"%s"},"client":{"version":"%s"},"server":{"version":"%s"}}`
	for _, tc := range []struct {
		state, arch, client, server string
		want                        bool
	}{
		{"running", "arm64", "1.7.1", "1.7.1", true},
		{"running", "arm64", "1.8.0", "1.7.2", true},
		{"stopped", "arm64", "1.7.1", "1.7.1", false},
		{"running", "amd64", "1.7.1", "1.7.1", false},
		{"running", "arm64", "1.7.0", "1.7.1", false},
		{"running", "arm64", "1.7.1", "1.6.9", false},
		{"running", "arm64", "1.7.1", "1.7.1-dev", false},
		{"running", "arm64", "2.0.0", "1.7.1", false},
	} {
		data := fmt.Sprintf(status, tc.state, tc.arch, tc.client, tc.server)
		if appleSupported([]byte(data)) != tc.want {
			t.Errorf("unexpected support for %s", data)
		}
	}
}

func TestAppleUnregisteredIsStopped(t *testing.T) {
	if goruntime.GOOS != "darwin" {
		t.Skip("Apple status is probed on macOS")
	}
	exe := filepath.Join(t.TempDir(), "container")
	script := `#!/bin/sh
echo '{"status":"unregistered"}'
exit 1
`
	if err := os.WriteFile(exe, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	rt := detectApple(t.Context(), exe)
	if rt.SupportsFilteredNetwork() || rt.EnsureDaemonContext(t.Context()) == nil {
		t.Fatal("reported a stopped API as ready")
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if detectApple(t.Context(), exe).EnsureDaemonContext(t.Context()) == nil {
		t.Fatal("reported a failed status probe as ready")
	}
}

// A container release whose status command has no JSON output is not a stopped one. The error keeps
// what the command said and names the release to install.
func TestAppleWithoutAStatusIsNotCalledStopped(t *testing.T) {
	if goruntime.GOOS != "darwin" {
		t.Skip("Apple status is probed on macOS")
	}
	exe := filepath.Join(t.TempDir(), "container")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho \"Error: Unknown option '--format'\" >&2\nexit 64\n"), 0755); err != nil {
		t.Fatal(err)
	}
	err := detectApple(t.Context(), exe).EnsureDaemonContext(t.Context())
	if !errors.Is(err, ErrAppleStatus) || !strings.Contains(err.Error(), "Unknown option '--format'") || !strings.Contains(err.Error(), "1.7.1") {
		t.Fatalf("EnsureDaemon = %v, want the refusal and the supported release", err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho '{\"status\":\"unregistered\"}'\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := detectApple(t.Context(), exe).EnsureDaemonContext(t.Context()); err == nil || errors.Is(err, ErrAppleStatus) {
		t.Fatalf("EnsureDaemon of a stopped system = %v, want only its start command", err)
	}
}

// A running release co:op does not support still passes the daemon check, since an open box may work
// on it. What needs a supported one says which release runs and which to install.
func TestAnUnsupportedAppleReleaseNamesTheOneToInstall(t *testing.T) {
	if goruntime.GOOS != "darwin" {
		t.Skip("Apple status is probed on macOS")
	}
	exe := filepath.Join(t.TempDir(), "container")
	for _, tc := range []struct {
		arch, client, server string
		want                 []string // none: supported
	}{
		{"arm64", "1.7.0", "1.7.0", []string{"client 1.7.0, system 1.7.0", "1.x release from 1.7.1"}},
		{"arm64", "2.0.0", "2.0.0", []string{"client 2.0.0", "1.x release from 1.7.1"}},
		{"arm64", "1.7.1", "1.6.9", []string{"system 1.6.9", "container system stop"}},
		{"arm64", "1 $(x)", "", []string{"client unknown, system unknown", "1.x release from 1.7.1"}},
		{"amd64", "1.7.1", "1.7.1", []string{"Apple silicon", "amd64"}},
		{"arm64", "1.7.1", "1.8.0", nil},
	} {
		script := fmt.Sprintf("#!/bin/sh\necho '{\"status\":\"running\",\"host\":{\"architecture\":\"%s\"},\"client\":{\"version\":\"%s\"},\"server\":{\"version\":\"%s\"}}'\n", tc.arch, tc.client, tc.server)
		if err := os.WriteFile(exe, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		rt := detectApple(t.Context(), exe)
		if err := rt.EnsureDaemonContext(t.Context()); err != nil {
			t.Fatalf("%+v: the daemon check refused a running system: %v", tc, err)
		}
		if tc.want == nil {
			if err := rt.AppleUnsupported(); err != nil || !rt.AppleReady() {
				t.Fatalf("%+v: a supported release reads as %v", tc, err)
			}
			continue
		}
		_, err := rt.AppleResources(t.Context(), "container", true, nil)
		if !errors.Is(err, ErrAppleUnsupported) {
			t.Fatalf("%+v: list error = %v, want ErrAppleUnsupported", tc, err)
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%+v: %q does not say %q", tc, err, want)
			}
		}
	}
}

func TestAppleRuntimeLabelsAndImage(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "container")
	if err := os.WriteFile(exe, []byte(`#!/bin/sh
case "$*" in
"list --format json"*) echo '[{"id":"first","configuration":{"labels":{"tag":"alpha","key":"1"}}},{"id":"second","configuration":{"labels":{"tag":"alpha2"}}}]';;
"stats --no-stream --format json") echo '[{"id":"first","memoryUsageBytes":456,"cpuUtilization":0.5},{"id":"other"}]';;
"image inspect box") echo '[{"id":"aaaabbbbccccddddaaaabbbbccccddddaaaabbbbccccddddaaaabbbbccccdddd"}]';;
*) exit 1;;
esac
`), 0755); err != nil {
		t.Fatal(err)
	}
	rt := Runtime{Name: exe, appleReady: true}
	if !rt.SupportsCompose() || !rt.SupportsInit() || !rt.SupportsFilteredNetwork() {
		t.Fatal("runtime capabilities")
	}
	if got := rt.ImageIDContext(t.Context(), "box"); got != "sha256:aaaabbbbccccddddaaaabbbbccccddddaaaabbbbccccddddaaaabbbbccccdddd" {
		t.Fatal(got)
	}
	if got := rt.ImageIDContext(t.Context(), "missing"); got != "" {
		t.Fatal(got)
	}
	stats, err := rt.ContainersUse(t.Context(), []string{"first"})
	if err != nil || len(stats) != 1 || stats["first"].CPUPercent != 50 || stats["first"].MemoryBytes != 456 {
		t.Fatal(stats, err)
	}
	rows, err := rt.ContainerLabels(t.Context(), "tag", "alpha", "key")
	if err != nil || len(rows) != 1 || rows[0].Labels["key"] != "1" || len(rows[0].Labels) != 1 {
		t.Fatal(rows, err)
	}
	ids, err := rt.RunningContainerIDsByLabel(t.Context(), "tag", "alpha")
	if err != nil || !slices.Equal(ids, []string{"first"}) {
		t.Fatal(ids, err)
	}
}

func TestAppleServiceObservationPass(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "container")
	script := `#!/bin/sh
cd "$(dirname "$0")"
echo "$1" >> calls
case "$1" in
system) echo '{"paths":{"appRoot":"/store","installRoot":"/usr/local"},"server":{"version":"1.8.0","commit":"test"}}';;
list) cat rows;;
*) exit 1;;
esac
`
	if err := os.WriteFile(exe, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "rows"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rt, err := (Runtime{Name: exe, appleReady: true}).FreezeCompose(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rt, err = rt.FreezeCompose(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const project = "com.docker.compose.project"
	instance := strings.Repeat("a", 64)
	write(fmt.Sprintf(`[{"id":"one","configuration":{"labels":{"%s":"p","service":"job","%s":"%s"}},"status":{"state":"stopped"}},
{"id":"two","configuration":{"labels":{"%s":"p","service":"web","%s%s":"true"}},"status":{"state":"running"}}]`, project, AppleInstance, instance, project, AppleCompleted, instance))
	observe := rt.ServiceObserver(ctx)
	job := map[string]string{project: "p", "service": "job"}
	c, ok, err := observe(job)
	if err != nil || !ok || !c.Completed || c.Running || c.ID != instance {
		t.Fatal(c, ok, err)
	}
	if _, ok, err := observe(map[string]string{project: "p"}); err == nil || ok {
		t.Fatal("ambiguous service accepted")
	}
	c, ok, err = observe(map[string]string{project: "p", "service": "web"})
	if err != nil || !ok || !c.Running {
		t.Fatal(c, ok, err)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || string(calls) != "system\nsystem\nsystem\nlist\n" {
		t.Fatalf("expected one status per bind or observation and one list, got %q, %v", calls, err)
	}
	write("[]")
	if _, ok, err := rt.ObserveServiceContainer(ctx, job); err != nil || ok {
		t.Fatal("reused previous inventory", err)
	}
	write("broken")
	if _, ok, err := rt.ServiceObserver(ctx)(job); err == nil || ok {
		t.Fatal("accepted broken inventory")
	}
	cancel()
	if _, ok, err := observe(job); !errors.Is(err, context.Canceled) || ok {
		t.Fatal("used cancelled observation", err)
	}
}

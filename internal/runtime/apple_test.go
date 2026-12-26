package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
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

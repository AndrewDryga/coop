package box

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
)

// A registry that did not answer is not a refused Compose file: the refusal stopped a loop for good,
// and "Docker image pull failed" named neither the image nor the reason.
func TestAFailedServiceImagePullIsRetryableAndNamesTheImage(t *testing.T) {
	repo := testComposeRepoWithServices(t, "db")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(dockersock.Info{ID: "fixture-daemon", OSType: "linux", Architecture: "amd64", ServerVersion: "29.1", KernelVersion: "fixture", SecurityOptions: []string{}})
	})))
	shim := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"  *\"config --services\"*) echo db ;;\n" +
		"  *\" pull \"*) echo 'Using default tag: latest' >&2; echo 'dial tcp: lookup registry.example: no such host' >&2; exit 1 ;;\nesac\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	previous := serviceFilesystemPrepare
	t.Cleanup(func() { serviceFilesystemPrepare = previous })
	serviceFilesystemPrepare = func(ctx context.Context, rt runtime.Runtime, _, _ string, _ []byte, _, _ []string, _, _ bool) (*serviceFilesystemStart, error) {
		return nil, pullServiceImage(ctx, rt, "db", "registry.example/db:1") // as a protected service whose image is missing
	}

	var err error
	start := func(ctx context.Context) string {
		return captureStderr(t, func() {
			_, err = startServicesFileContext(ctx, runtime.Runtime{Name: shim}, repo, ComposeFileAt(repo, filepath.Join(".agent", "compose.yml")), "", "", nil, io.Discard, io.Discard, false, true, nil, nil)
		})
	}
	// coop up says why it waits. A box launch does not: a loop repaints its terminal lines.
	if said := start(t.Context()); !strings.Contains(said, "Downloading registry.example/db:1 for service db…") {
		t.Fatalf("coop up downloads in silence: %q", said)
	}
	if said := start(context.WithValue(t.Context(), boxLaunchStartKey{}, true)); strings.Contains(said, "Downloading") {
		t.Fatalf("a box launch wrote over its own lines: %q", said)
	}
	if !errors.As(err, new(*ServicesNotStarted)) || errors.As(err, new(*ComposeRefused)) {
		t.Fatalf("a failed download = %T %v, want services that did not start", err, err)
	}
	if want := `download image "registry.example/db:1" for service "db": Docker image pull failed: dial tcp: lookup registry.example: no such host`; err.Error() != want {
		t.Fatalf("error = %q\nwant    %q", err, want)
	}
}

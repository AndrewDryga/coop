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

// A reference that can never name an image is refused before any download, so it stops a loop at once
// instead of being retried to the loop's failure limit, as a registry that did not answer is.
func TestAServiceImageThatCannotBeDownloadedIsRefused(t *testing.T) {
	repo := testComposeRepoWithServices(t, "db")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(dockersock.Info{ID: "fixture-daemon", OSType: "linux", Architecture: "amd64", ServerVersion: "29.1", KernelVersion: "fixture", SecurityOptions: []string{}})
	})))
	shim := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\ncase \"$*\" in *\"config --services\"*) echo db ;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	previous := serviceFilesystemPrepare
	t.Cleanup(func() { serviceFilesystemPrepare = previous })
	serviceFilesystemPrepare = func(ctx context.Context, rt runtime.Runtime, _, _ string, _ []byte, _, _ []string, _, _ bool) (*serviceFilesystemStart, error) {
		return nil, pullServiceImage(ctx, rt, "db", "--all-tags")
	}
	_, err := startServicesFileContext(context.WithValue(t.Context(), boxLaunchStartKey{}, true), runtime.Runtime{Name: shim}, repo, ComposeFileAt(repo, filepath.Join(".agent", "compose.yml")), "", "", nil, io.Discard, io.Discard, false, true, nil, nil)
	if errors.As(err, new(*ServicesNotStarted)) || !errors.As(err, new(*ComposeRefused)) || !strings.Contains(err.Error(), `image "--all-tags" for service "db": invalid service image reference`) {
		t.Fatalf("an image that can never download = %T %v, want a refusal that names it", err, err)
	}
}

// Compose reads the overrides coop generates for the first time in `compose up`. One it cannot read
// fails every attempt alike, so it is not services that did not start, which a loop retries. The same
// failed `compose up` over files Compose can read still is.
func TestAComposeUpOverFilesComposeCannotReadIsNotRetried(t *testing.T) {
	repo := testComposeRepoWithServices(t, "db")
	for _, tc := range []struct {
		name, config string
		retried      bool
	}{
		{"override rejected", "1", false},
		{"files accepted", "0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shim := filepath.Join(t.TempDir(), "runtime")
			script := "#!/bin/sh\ncase \"$*\" in\n" +
				"  *\"config --services\"*) echo db ;;\n" +
				"  *\"config --quiet\"*) exit " + tc.config + " ;;\n" +
				"  *\" up -d \"*) echo 'services.db.ports contains an invalid type' >&2; exit 1 ;;\nesac\n"
			if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			_, err := startServicesFileContext(t.Context(), runtime.Runtime{Name: shim}, repo, ComposeFileAt(repo, filepath.Join(".agent", "compose.yml")), "", "", nil, io.Discard, io.Discard, false, true, nil, nil)
			if err == nil || errors.As(err, new(*ServicesNotStarted)) != tc.retried {
				t.Fatalf("start = %T %v, want an error a loop retries: %v", err, err, tc.retried)
			}
		})
	}
}

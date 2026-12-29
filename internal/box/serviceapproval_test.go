package box

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

func TestRenamedTestUsesPrivateControllerRegistry(t *testing.T) {
	if os.Args[0] != "live.box" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$")
		cmd.Args[0] = "live.box"
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	root := t.TempDir()
	t.Setenv(ServiceStateRootEnv, root)
	if got, err := serviceStateRoot("filesystem-controllers"); err != nil || got != filepath.Join(root, "filesystem-controllers") {
		t.Fatalf("controller registry %q outside test root %q: %v", got, root, err)
	}
	t.Setenv(ServiceStateRootEnv, "")
	if got, err := serviceStateRoot("filesystem-controllers"); err == nil {
		t.Fatalf("selected %q without a test root", got)
	}
}

// serviceFixtureDaemon serves the fixture daemon's identity on a new socket: fixture-daemon,
// unless COOP_TEST_DAEMON names a replacement.
func serviceFixtureDaemon(t *testing.T, recorder string) string {
	t.Helper()
	return dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			id := os.Getenv("COOP_TEST_DAEMON")
			if id == "" {
				id = "fixture-daemon"
			}
			_ = json.NewEncoder(w).Encode(dockersock.Info{ID: id, OSType: "linux", Architecture: "amd64", ServerVersion: "29.1", KernelVersion: "fixture", SecurityOptions: []string{}})
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/volumes/") {
			name := strings.TrimPrefix(r.URL.Path, "/volumes/")
			if !recordServiceFixtureRead(t, w, recorder, "volume", name) {
				return
			}
			if state := os.Getenv("COOP_TEST_VOLUME_STATE"); state != "" {
				info, err := os.Stat(state)
				if err != nil || !info.Mode().IsRegular() {
					http.NotFound(w, r)
					return
				}
			}
			options := map[string]string{}
			if os.Getenv("COOP_TEST_VOLUME_OPTS") == "bind" {
				options = map[string]string{"type": "none", "o": "bind", "device": "/"}
			}
			mountpoint := os.Getenv("COOP_TEST_VOLUME_MOUNTPOINT")
			if mountpoint == "" {
				mountpoint = "/var/lib/docker/volumes/" + name + "/_data"
			}
			created := os.Getenv("COOP_TEST_VOLUME_CREATED")
			if created == "" {
				created = "2026-01-01T00:00:00Z"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": name, "Driver": "local", "Scope": "local", "Mountpoint": mountpoint, "CreatedAt": created, "Options": options})
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/images/") || !strings.HasSuffix(r.URL.Path, "/json") {
			http.NotFound(w, r)
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/images/"), "/json")
		if !recordServiceFixtureRead(t, w, recorder, "image", name) {
			return
		}
		immutable := strings.HasPrefix(name, "sha256:")
		state := os.Getenv("COOP_TEST_IMAGE_STATE")
		_, stateErr := os.Stat(state)
		if name == os.Getenv("COOP_TEST_MISSING_IMAGE") || (!immutable && (os.Getenv("COOP_TEST_MISSING_TAG") == "1" || (state != "" && stateErr != nil))) {
			http.NotFound(w, r)
			return
		}
		id := os.Getenv("COOP_TEST_IMAGE_ID")
		if id == "" {
			id = "sha256:" + strings.Repeat("a", 64)
		}
		if immutable {
			id = name
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Config": map[string]any{"Labels": map[string]string{}}})
	}))
}

func recordServiceFixtureRead(t *testing.T, w http.ResponseWriter, recorder, kind, name string) bool {
	t.Helper()
	if recorder == "" {
		return true
	}
	file, err := os.OpenFile(recorder, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Error(err)
		http.Error(w, "fixture failed", 500)
		return false
	}
	_, err = fmt.Fprintln(file, kind, "inspect", name)
	if closeErr := file.Close(); err != nil || closeErr != nil {
		t.Error("record fixture read", err, closeErr)
		return false
	}
	return true
}

func serviceReviewRuntime(t *testing.T, recorder string) runtime.Runtime {
	t.Helper()
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", serviceFixtureDaemon(t, recorder))
	// Named docker on purpose: it fronts a fake Docker daemon, so a start reads as Docker and takes
	// the deferred service shadows a real Docker start on a candidate filesystem takes.
	path := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\n"
	if recorder != "" {
		// the identity check is a socket request, so a review that runs no docker command
		// leaves an empty record rather than none
		if err := os.WriteFile(recorder, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		script += "echo \"$@\" >> " + strconv.Quote(recorder) + "\n"
	}
	script += `for last; do :; done
case "$*" in
  *" pull "*) if [ -n "$COOP_TEST_IMAGE_STATE" ]; then touch "$COOP_TEST_IMAGE_STATE"; fi ;;
  *"volume inspect"*)
	if [ -n "$COOP_TEST_VOLUME_STATE" ] && [ ! -f "$COOP_TEST_VOLUME_STATE" ]; then exit 1; fi
    options='{}'
    if [ "$COOP_TEST_VOLUME_OPTS" = bind ]; then options='{"type":"none","o":"bind","device":"/"}'; fi
    mountpoint="${COOP_TEST_VOLUME_MOUNTPOINT:-/var/lib/docker/volumes/$last/_data}"
    printf '{"Name":"%s","Driver":"local","Scope":"local","Mountpoint":"%s","CreatedAt":"%s","Options":%s}\n' "$last" "$mountpoint" "${COOP_TEST_VOLUME_CREATED:-2026-01-01T00:00:00Z}" "$options" ;;
	*"volume ls"*)
    for item; do case "$item" in name=*) selected="${item#name=}" ;; esac; done
    if [ -z "$COOP_TEST_VOLUME_STATE" ] || [ -f "$COOP_TEST_VOLUME_STATE" ]; then
      case "$*" in *"--quiet"*) printf '%s\n' "$selected" ;; *) printf '"%s"\n' "$selected" ;; esac
    fi ;;
	*"volume create"*) if [ -n "$COOP_TEST_VOLUME_STATE" ]; then printf '%s\n' "$last" > "$COOP_TEST_VOLUME_STATE"; fi; echo "$last" ;;
  *"config --services"*) echo db ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: path}
}

func serviceSecretReviewForApproval(t *testing.T, repo, compose string) *ServiceSecretReview {
	t.Helper()
	review, err := ReviewServiceStart(repo, compose, serviceReviewRuntime(t, ""), true)
	if err != nil {
		t.Fatal(err)
	}
	return review.Secrets
}

func TestApprovedServiceImageStaysPinnedWhenTagMoves(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	recorder := filepath.Join(t.TempDir(), "docker.log")
	rt := serviceReviewRuntime(t, recorder)
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "services:\n  elevated:\n    image: example/app:latest\n    volumes: [\"./tls.key:/key:ro\"]\n  ordinary:\n    image: example/ordinary:latest\n"
	if err := os.WriteFile(compose, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil || first.Secrets == nil {
		t.Fatalf("initial review = %+v, %v", first, err)
	}
	if err := first.Secrets.Approve(); err != nil {
		t.Fatal(err)
	}
	old := "sha256:" + strings.Repeat("a", 64)
	newID := "sha256:" + strings.Repeat("b", 64)
	bound, err := rt.FreezeCompose(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkOverride := func(want string) {
		t.Helper()
		args, cleanup, _, err := snapshotComposeArgsForStartPinned(t.Context(), bound, repo, compose, "", []byte(body), nil, false)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		path := args[len(args)-1]
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "image: "+want) || !strings.Contains(string(data), "pull_policy: never") || strings.Contains(string(data), "ordinary:") {
			t.Fatalf("image override = %s; want only elevated pinned to %s", data, want)
		}
	}
	checkOverride(old)
	t.Setenv("COOP_TEST_MISSING_TAG", "1")
	offline, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil || offline.Secrets != nil {
		t.Fatalf("uncached tag lost usable saved image: %+v, %v", offline, err)
	}
	t.Setenv("COOP_TEST_MISSING_TAG", "")
	t.Setenv("COOP_TEST_IMAGE_ID", newID)
	checkOverride(old) // automatic startup ignores the changed tag
	renewal, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil || renewal.Secrets == nil || !renewal.Secrets.Renewal() || renewal.Images()["elevated"] != newID {
		t.Fatalf("moved tag review = %+v, %v", renewal, err)
	}
	checkOverride(old) // declining the renewal leaves the saved grant unchanged
	if err := renewal.Secrets.Approve(); err != nil {
		t.Fatal(err)
	}
	checkOverride(newID)
	if calls, err := os.ReadFile(recorder); err != nil || strings.Contains(string(calls), " pull ") {
		t.Fatalf("locally available images should not be pulled: %v\n%s", err, calls)
	}
}

func TestMissingApprovedServiceImageRefusesBeforeCompose(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	recorder := filepath.Join(t.TempDir(), "docker.log")
	rt := serviceReviewRuntime(t, recorder)
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte("services:\n  app:\n    image: example/app:latest\n    volumes: [\"./tls.key:/key:ro\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	review, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Secrets.Approve(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_MISSING_IMAGE", "sha256:"+strings.Repeat("a", 64))
	if _, err := startAutomaticTestServices(rt, repo, compose, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "approved image") {
		t.Fatalf("missing image start = %v; want refusal before Compose", err)
	}
	if calls, err := os.ReadFile(recorder); err != nil || strings.Contains(string(calls), " up ") || strings.Contains(string(calls), " pull ") {
		t.Fatalf("missing pinned image reached Compose or network: %v\n%s", err, calls)
	}
}

func TestUnattendedSecretReviewDoesNotPullAnUnapprovedImage(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	t.Setenv("COOP_TEST_MISSING_TAG", "1")
	recorder := filepath.Join(t.TempDir(), "docker.log")
	rt := serviceReviewRuntime(t, recorder)
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte("services:\n  app:\n    image: example/uncached:1\n    volumes: [\"./tls.key:/key:ro\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	review, err := ReviewServiceStart(repo, compose, rt, false)
	if err != nil || review.Secrets == nil || len(review.Secrets.Paths()) != 1 {
		t.Fatalf("unattended review = %+v, %v; want decoy without a pull", review, err)
	}
	if calls, err := os.ReadFile(recorder); err != nil || strings.Contains(string(calls), " pull ") || strings.Contains(string(calls), "image inspect") {
		t.Fatalf("unattended review touched an unapproved image: %v\n%s", err, calls)
	}
}

func TestTerminalServiceReviewPullsAnUncachedImageThroughFrozenClient(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	state := filepath.Join(t.TempDir(), "image-cached")
	t.Setenv("COOP_TEST_IMAGE_STATE", state)
	recorder := filepath.Join(t.TempDir(), "docker.log")
	rt := serviceReviewRuntime(t, recorder)
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, []byte("services:\n  app:\n    image: example/uncached:1\n    volumes: [\"./tls.key:/key:ro\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The download says why the review waits, on stderr only: coop up --json's stdout is one document.
	review := func() (*ServiceStartReview, string, string) {
		t.Helper()
		var review *ServiceStartReview
		var err, captureErr error
		var stdout string
		stderr := captureStderr(t, func() {
			stdout, captureErr = procharness.CaptureOutput(func() { review, err = ReviewServiceStart(repo, compose, rt, true) }, &os.Stdout)
		})
		if captureErr != nil {
			t.Fatal(captureErr)
		}
		if err != nil || review.Secrets == nil || review.Images()["app"] == "" {
			t.Fatalf("terminal review did not resolve uncached image: %+v, %v", review, err)
		}
		return review, stdout, stderr
	}
	_, stdout, stderr := review()
	if stdout != "" || stderr != "Downloading example/uncached:1 for service app…\n" {
		t.Fatalf("the download's line: stdout %q, stderr %q", stdout, stderr)
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("pull did not cache the image: %v", err)
	}
	if calls, err := os.ReadFile(recorder); err != nil || !strings.Contains(string(calls), " pull example/uncached:1") || strings.Contains(string(calls), " compose pull ") {
		t.Fatalf("wrong Docker pull command: %v\n%s", err, calls)
	}
	if _, stdout, stderr := review(); stdout != "" || stderr != "" {
		t.Fatalf("a review of a local image printed: stdout %q, stderr %q", stdout, stderr)
	}
}

func TestUnpinnedLegacyServiceApprovalDoesNotRevealSecret(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := []byte("services:\n  app:\n    image: example/app:1\n    volumes: [\"./tls.key:/key:ro\"]\n")
	if err := os.WriteFile(compose, body, 0o600); err != nil {
		t.Fatal(err)
	}
	canonical, rel, anchor, key, err := serviceApprovalScope(repo, compose, body, true)
	if err != nil {
		t.Fatal(err)
	}
	root, err := serviceApprovalRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeServiceApproval(root, key, ServiceApproval{Version: 4, Anchor: anchor, Digest: composeDigest(body), File: rel, Workspace: canonical, Paths: []string{"tls.key"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := ApprovedServiceSecrets(repo, compose, body); ok {
		t.Fatal("legacy approval retained secret authority without an image ID")
	}
	_, cleanup, hidden, err := snapshotComposeArgs(repo, compose, false)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if !slices.Equal(hidden, []string{"tls.key"}) {
		t.Fatalf("legacy approval revealed secret: hidden=%v", hidden)
	}
}

func TestNewImageVolumeApprovalDoesNotInheritSecretAccess(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	rt := serviceReviewRuntime(t, "")
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "services:\n  app:\n    image: example/app:latest\n    volumes: [customer:/data, \"./tls.key:/key:ro\"]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n"
	if err := os.WriteFile(compose, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.ApproveVolumes(); err != nil {
		t.Fatal(err)
	}
	if err := first.Secrets.Approve(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_IMAGE_ID", "sha256:"+strings.Repeat("b", 64))
	next, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil || !next.VolumeApprovalNeeded || next.Secrets == nil || !next.Secrets.Renewal() {
		t.Fatalf("new image review = %+v, %v", next, err)
	}
	if err := next.ApproveVolumes(); err != nil {
		t.Fatal(err)
	}
	approval, ok := ApprovedServiceSecrets(repo, compose, []byte(body))
	if !ok || len(approval.Paths) != 0 || len(approval.Volumes) != 1 {
		t.Fatalf("volume-only renewal inherited secret privilege: %+v, %v", approval, ok)
	}
}

// A secret-looking bind stays a decoy until a human approves the compose file's exact content;
// the approval is content-keyed, so editing the file hides the path again.
func TestServiceSecretApprovalIsBoundToTheComposeContent(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("certs/tls.key", "-----BEGIN PRIVATE KEY-----\n")
	write("certs/tls.crt", "-----BEGIN CERTIFICATE-----\n")
	write("realm.json", "{}\n")
	composeBody := `services:
  keycloak:
    image: quay.io/keycloak/keycloak:26
    volumes:
      - "../certs/tls.crt:/certs/tls.crt:ro"
      - "../certs/tls.key:/certs/tls.key:ro"
      - "../realm.json:/opt/realm.json:ro"
`
	write(".agent/compose.yml", composeBody)
	compose := filepath.Join(repo, ".agent", "compose.yml")

	hasShadow := func(args []string) bool {
		for _, a := range args {
			if strings.HasSuffix(a, "coop-compose-override-shadow.yml") {
				return true
			}
		}
		return false
	}
	args, cleanup, hidden, err := snapshotComposeArgs(repo, compose, false)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if strings.Join(hidden, ",") != "certs/tls.key" || !hasShadow(args) {
		t.Fatalf("before approval: hidden=%v shadow=%v; want the key hidden behind a decoy", hidden, hasShadow(args))
	}

	review, err := ReviewServiceSecrets(repo, compose)
	if err != nil || review == nil || review.File != ".agent/compose.yml" || strings.Join(review.Paths(), ",") != "certs/tls.key" {
		t.Fatalf("review = %+v, err=%v; want the key listed for the human", review, err)
	}
	review = serviceSecretReviewForApproval(t, repo, compose)
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	if again, err := ReviewServiceSecrets(repo, compose); err != nil || again != nil {
		t.Fatalf("after approval review = %+v, err=%v; want nothing left to ask", again, err)
	}
	args, cleanup, hidden, err = snapshotComposeArgs(repo, compose, false)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if len(hidden) != 0 || hasShadow(args) {
		t.Fatalf("after approval: hidden=%v shadow=%v; want the service to read the real key", hidden, hasShadow(args))
	}
	approval, ok := ApprovedServiceSecrets(repo, compose, []byte(composeBody))
	if !ok || approval.File != ".agent/compose.yml" || strings.Join(approval.Paths, ",") != "certs/tls.key" || approval.ApprovedAt.IsZero() {
		t.Fatalf("stored approval = %+v, ok=%v", approval, ok)
	}

	// The one way a box can reach these binds is editing the file — which voids the approval.
	write(".agent/compose.yml", composeBody+"  extra:\n    image: alpine\n    volumes: [\"../certs/tls.key:/k:ro\"]\n")
	args, cleanup, hidden, err = snapshotComposeArgs(repo, compose, false)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if strings.Join(hidden, ",") != "certs/tls.key" || !hasShadow(args) {
		t.Fatalf("after an edit: hidden=%v shadow=%v; want the decoy back", hidden, hasShadow(args))
	}
	if review, err := ReviewServiceSecrets(repo, compose); err != nil || review == nil {
		t.Fatalf("after an edit review = %+v, err=%v; want a fresh review", review, err)
	}

	// An approval names exact files. A secret that appears LATER under an approved DIRECTORY bind
	// keeps its decoy: the human never saw it.
	write(".agent/compose.yml", "services:\n  keycloak:\n    image: quay.io/keycloak/keycloak:26\n    volumes:\n      - \"../certs:/certs:ro\"\n")
	review, err = ReviewServiceSecrets(repo, compose)
	if err != nil || review == nil || strings.Join(review.Paths(), ",") != "certs/tls.key" {
		t.Fatalf("directory bind review = %+v, err=%v", review, err)
	}
	review = serviceSecretReviewForApproval(t, repo, compose)
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	write("certs/.env", "STOLEN=1\n")
	args, cleanup, hidden, err = snapshotComposeArgs(repo, compose, false)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if strings.Join(hidden, ",") != "certs/.env" || !hasShadow(args) {
		t.Fatalf("new secret under an approved bind: hidden=%v shadow=%v; want it still hidden", hidden, hasShadow(args))
	}
	later, err := ReviewServiceSecrets(repo, compose)
	if err != nil || later == nil || strings.Join(later.Paths(), ",") != "certs/.env" {
		t.Fatalf("follow-up review = %+v, err=%v; want only the new file to approve", later, err)
	}
	later = serviceSecretReviewForApproval(t, repo, compose)
	if err := later.Approve(); err != nil {
		t.Fatal(err)
	}
	if approval, ok := ApprovedServiceSecrets(repo, compose, []byte(readFileString(t, compose))); !ok || strings.Join(approval.Paths, ",") != "certs/.env,certs/tls.key" {
		t.Fatalf("re-approval = %+v, ok=%v; want both files kept", approval, ok)
	}
	_, cleanup, hidden, err = snapshotComposeArgs(repo, compose, false)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if len(hidden) != 0 {
		t.Fatalf("after approving both: hidden=%v", hidden)
	}

	// A file that binds nothing secret-looking has nothing to review and records nothing.
	write(".agent/compose.yml", "services:\n  db:\n    image: postgres:18\n    volumes: [\"../realm.json:/r:ro\"]\n")
	if review, err := ReviewServiceSecrets(repo, compose); err != nil || review != nil {
		t.Fatalf("plain compose review = %+v, err=%v; want nil", review, err)
	}
	entries, _ := os.ReadDir(filepath.Join(os.Getenv(ServiceStateRootEnv), "service-approvals"))
	count := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("approval store has %d records, want one per approved compose content", count)
	}
}

func TestServiceApprovalCannotCrossRepositoriesOrCopiedMarkers(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	body := []byte("services:\n  web:\n    image: nginx:1\n    volumes: [\"./tls.key:/tls.key:ro\"]\n")
	makeRepo := func() (string, string) {
		t.Helper()
		repo := t.TempDir()
		compose := filepath.Join(repo, "compose.yml")
		if err := os.WriteFile(compose, body, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return repo, compose
	}
	a, fileA := makeRepo()
	b, fileB := makeRepo()
	review, err := ReviewServiceSecrets(a, fileA)
	if err != nil || review == nil {
		t.Fatalf("repository A review = %v, %v", review, err)
	}
	review = serviceSecretReviewForApproval(t, a, fileA)
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	if _, ok := ApprovedServiceSecrets(a, fileA, body); !ok {
		t.Fatal("repository A lost its approval")
	}
	if _, ok := ApprovedServiceSecrets(b, fileB, body); ok {
		t.Fatal("identical Compose content inherited another repository's approval")
	}
	marker, err := os.ReadFile(filepath.Join(a, serviceApprovalMarker))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, serviceApprovalMarker), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := ApprovedServiceSecrets(b, fileB, body); ok {
		t.Fatal("copied service marker inherited another repository's approval")
	}
	if review, err := ReviewServiceSecrets(b, fileB); err != nil || review == nil {
		t.Fatalf("copied marker should still need review: %v, %v", review, err)
	} else if err := review.Approve(); err == nil {
		t.Fatal("approval published against an unmatched copied marker")
	}
	// Replacing the public name cannot restore authority with its bytes.
	if err := os.Remove(filepath.Join(a, serviceApprovalMarker)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a, serviceApprovalMarker), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := ApprovedServiceSecrets(a, fileA, body); ok {
		t.Fatal("replaced marker inherited the old approval")
	}
}

func TestWritableSecretBindsAndSecretDirectoriesCannotBeApproved(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	for _, tc := range []struct{ name, bind, blocked string }{
		{"direct writable file", `./tls.key:/key`, "tls.key"},
		{"writable parent", `./certs:/certs`, "certs/tls.key"},
		{"secret directory", `./.ssh:/ssh:ro`, ".ssh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			if err := os.Mkdir(filepath.Join(repo, "certs"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(repo, ".ssh"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, rel := range []string{"tls.key", "certs/tls.key", ".ssh/id_key"} {
				if err := os.WriteFile(filepath.Join(repo, rel), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			compose := filepath.Join(repo, "compose.yml")
			body := "services:\n  app:\n    image: app:1\n    volumes: [\"" + tc.bind + "\"]\n"
			if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			review, err := ReviewServiceSecrets(repo, compose)
			if err != nil || review == nil || len(review.Files) != 0 || len(review.Blocked) != 1 || review.Blocked[0].Path != tc.blocked {
				t.Fatalf("unsafe secret review = %+v, %v", review, err)
			}
			if err := review.Approve(); err == nil {
				t.Fatal("unsafe secret source was approved")
			}
			_, cleanup, hidden, err := snapshotComposeArgs(repo, compose, false)
			if err != nil || !slices.Contains(hidden, tc.blocked) {
				t.Fatalf("unsafe source lost its decoy: %v, %v", hidden, err)
			}
			cleanup()
			if tc.name == "secret directory" {
				if err := os.WriteFile(filepath.Join(repo, ".ssh", "later.key"), []byte("new key"), 0o600); err != nil {
					t.Fatal(err)
				}
				_, cleanup, hidden, err = snapshotComposeArgs(repo, compose, false)
				if err != nil || !slices.Contains(hidden, ".ssh") {
					t.Fatalf("new child escaped hidden directory: %v, %v", hidden, err)
				}
				cleanup()
			}
		})
	}
}

func TestExternalVolumeApprovalNamesActualAccessAndExpiresOnEdit(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	rt := serviceReviewRuntime(t, "")
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	body := "services:\n  db:\n    image: postgres:18\n    volumes: [\"customer:/data:ro\"]\n  writer:\n    image: alpine\n    volumes:\n      - type: volume\n        source: customer\n        target: /backup\nvolumes:\n  customer:\n    name: actual-customer-data\n"
	if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	review, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil || len(review.Volumes) != 1 || review.Volumes[0].Name != "actual-customer-data" ||
		!review.Volumes[0].Writable || strings.Join(review.Volumes[0].Consumers, ",") != "db → /data,writer → /backup" {
		t.Fatalf("volume review = %+v, %v", review, err)
	}
	if err := review.ApproveVolumes(); err != nil {
		t.Fatal(err)
	}
	if again, err := ReviewServiceStart(repo, compose, rt, true); err != nil || again.VolumeApprovalNeeded {
		t.Fatalf("unchanged review = %+v, %v", again, err)
	}
	for _, changed := range []string{
		strings.Replace(body, "actual-customer-data", "different-data", 1),
		strings.Replace(body, "customer:/data:ro", "customer:/other:ro", 1),
		strings.Replace(body, "customer:/data:ro", "customer:/data", 1),
	} {
		if err := os.WriteFile(compose, []byte(changed), 0o644); err != nil {
			t.Fatal(err)
		}
		if again, err := ReviewServiceStart(repo, compose, rt, true); err != nil || !again.VolumeApprovalNeeded {
			t.Fatalf("edited volume inherited approval: %+v, %v", again, err)
		}
	}
}

func TestVolumeApprovalRefusesChangedDaemonOrVolumeObject(t *testing.T) {
	for _, change := range []string{"endpoint", "daemon", "created-at", "bind-backed"} {
		t.Run(change, func(t *testing.T) {
			t.Setenv(ServiceStateRootEnv, t.TempDir())
			recorder := filepath.Join(t.TempDir(), "runtime.log")
			rt := serviceReviewRuntime(t, recorder)
			repo := t.TempDir()
			compose := filepath.Join(repo, "compose.yml")
			body := "services:\n  db:\n    image: postgres:18\n    volumes: [customer:/data:ro]\nvolumes:\n  customer:\n    external: true\n    name: customer-data\n"
			if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			review, err := ReviewServiceStart(repo, compose, rt, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := review.ApproveVolumes(); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "endpoint":
				t.Setenv("DOCKER_HOST", serviceFixtureDaemon(t, ""))
			case "daemon":
				t.Setenv("COOP_TEST_DAEMON", "different-daemon")
			case "created-at":
				t.Setenv("COOP_TEST_VOLUME_CREATED", "2026-02-02T00:00:00Z")
			case "bind-backed":
				t.Setenv("COOP_TEST_VOLUME_OPTS", "bind")
			}
			if _, err := UpServicesReviewed(rt, repo, compose, review, io.Discard, io.Discard); err == nil {
				t.Fatal("changed Docker volume authority reached Compose")
			}
			if calls, err := os.ReadFile(recorder); err == nil && strings.Contains(string(calls), " up ") {
				t.Fatalf("Compose ran after authority changed: %s", calls)
			}
			if next, err := ReviewServiceStart(repo, compose, rt, true); change == "bind-backed" {
				if err == nil || next != nil {
					t.Fatalf("bind-backed local volume became approvable: %+v, %v", next, err)
				}
			} else if err != nil || !next.VolumeApprovalNeeded {
				t.Fatalf("changed Docker object reused saved grant: %+v, %v", next, err)
			}
		})
	}
}

func TestApprovedCustomVolumeIsCreatedPlainAndBoundToItsObject(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	state := filepath.Join(t.TempDir(), "created")
	t.Setenv("COOP_TEST_VOLUME_STATE", state)
	rt := serviceReviewRuntime(t, recorder)
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	body := "services:\n  db:\n    image: postgres:18\n    volumes: [customer:/data]\nvolumes:\n  customer:\n    name: customer-data\n"
	if err := os.WriteFile(compose, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	review, err := ReviewServiceStart(repo, compose, rt, true)
	if err != nil || !review.VolumeApprovalNeeded || !slices.Equal(review.NewVolumes, []string{"customer-data"}) {
		t.Fatalf("absent custom volume review = %+v, %v", review, err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("review created the volume before approval: %v", err)
	}
	if err := review.ApproveVolumes(); err != nil {
		t.Fatal(err)
	}
	if identity, ok := review.VolumeIdentity("customer-data"); !ok || identity.CreatedAt == "" {
		t.Fatalf("created volume identity = %+v, %t", identity, ok)
	}
	if next, err := ReviewServiceStart(repo, compose, rt, true); err != nil || next.VolumeApprovalNeeded {
		t.Fatalf("created plain volume required repeat review: %+v, %v", next, err)
	}
	if calls, err := os.ReadFile(recorder); err != nil || !strings.Contains(string(calls), "volume create --driver local customer-data") {
		t.Fatalf("approved volume was not created plain: %v\n%s", err, calls)
	}
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// `compose up -d` leaves the sidecars running long after coop exits, so the decoy a sidecar mounts
// has to survive the cleanup of the private per-start directory. It did not: the sidecar was left
// bound to a deleted path, and what it saw after a restart was whatever the runtime invented.
func TestServiceDecoySourcesOutliveTheComposeCommand(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  kc:\n    image: example/kc\n    volumes:\n      - \"../tls.key:/certs/tls.key:ro\"\n      - \"../.ssh:/ssh:ro\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args, cleanup, hidden, err := snapshotComposeArgs(repo, compose, false)
	if err != nil {
		t.Fatal(err)
	}
	override := ""
	for _, a := range args {
		if strings.HasSuffix(a, "coop-compose-override-shadow.yml") {
			override = a
		}
	}
	if override == "" || len(hidden) != 2 {
		t.Fatalf("args = %v, hidden = %v; want an override hiding both paths", args, hidden)
	}
	body, err := os.ReadFile(override)
	if err != nil {
		t.Fatal(err)
	}
	var sources []string
	for _, line := range strings.Split(string(body), "\n") {
		if _, rest, ok := strings.Cut(strings.TrimSpace(line), "source: "); ok {
			sources = append(sources, strings.Trim(rest, `"`))
		}
	}
	if len(sources) != 2 {
		t.Fatalf("override sources = %v, want one per hidden path:\n%s", sources, body)
	}
	cleanup() // coop is done with the command; the sidecars it started are not
	for _, source := range sources {
		info, err := os.Stat(source)
		if err != nil {
			t.Fatalf("decoy source %s is gone after the command: %v", source, err)
		}
		if info.IsDir() {
			continue
		}
		if info.Size() != 0 {
			t.Fatalf("decoy source %s is not empty", source)
		}
	}
}

// The notice naming a hidden file must reach the user's terminal on EVERY start path. A box start
// hands compose a buffer it reads only when the start fails, so a notice written there is thrown
// away — which is exactly how a shadowed key reached a session as a service that just crashed.
func TestHiddenServiceFileNoticeGoesToTheUserNotTheComposeWriter(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tls.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(repo, ".agent", "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  kc:\n    image: example/kc\n    volumes:\n      - \"../tls.key:/certs/tls.key:ro\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\ncase \"$*\" in *\"config --services\"*) echo kc ;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var composeWriter bytes.Buffer
	var runErr error
	seen := captureStderr(t, func() {
		sections := newLaunchSections(RunSpec{Agent: "antigravity"})
		sections.internet(&config.Config{Egress: "open"}, RunSpec{Agent: "antigravity"}, nil, nil)
		_, runErr = startAutomaticTestServices(runtime.Runtime{Name: shim}, repo, compose, io.Discard, &composeWriter)
		sections.servicesFailed("Container project-db Running\nContainer project-keycloak Waiting")
	})
	if runErr != nil {
		t.Fatalf("start = %v", runErr)
	}
	if !strings.Contains(seen, "Services cannot read tls.key") {
		t.Fatalf("the notice never reached the user:\nstderr: %q\ncompose writer: %q", seen, composeWriter.String())
	}
	if strings.Contains(composeWriter.String(), "Services cannot read") {
		t.Fatalf("the notice went to the compose writer, which a box start discards: %q", composeWriter.String())
	}
	want := "Configuring network access\n  ⚠ Unrestricted: nothing is blocked\n\n" +
		"⚠ Services cannot read tls.key because it looks like a secret. Run `coop up` in a terminal to review eligible read-only files; secret directories and writable binds remain hidden\n\n" +
		"⚠ Project services could not start\n\n" +
		"      Container project-db Running\n      Container project-keycloak Waiting\n\n  Run coop up to retry.\n"
	if seen != want {
		t.Fatalf("service warnings lost their separating paragraphs:\ngot %q\nwant %q", seen, want)
	}
}

// The repo can say which files its services genuinely need. That request grants nothing: it labels
// the prompt, so a file nobody asked for stands out, and a file that appeared since the last yes is
// called out even when a compose edit voided the approval that covered it.
func TestReviewLabelsWhatTheRepoAsksForAndWhatIsNew(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("certs/tls.key", "-----BEGIN PRIVATE KEY-----\n")
	write("certs/.env", "SMUGGLED=1\n")
	write(".agent/project.yaml", "services:\n  require_real_files:\n    - certs/tls.key\n")
	write(".agent/compose.yml", "services:\n  kc:\n    image: example/kc\n    volumes:\n      - \"../certs:/certs:ro\"\n")
	compose := filepath.Join(repo, ".agent", "compose.yml")

	review, err := ReviewServiceSecrets(repo, compose)
	if err != nil || review == nil || len(review.Files) != 2 {
		t.Fatalf("review = %+v, err = %v; want both hidden files", review, err)
	}
	byPath := map[string]ReviewFile{}
	for _, f := range review.Files {
		byPath[f.Path] = f
	}
	if key := byPath["certs/tls.key"]; !key.Requested || key.New {
		t.Fatalf("requested file = %+v", key)
	}
	if env := byPath["certs/.env"]; env.Requested || env.New {
		t.Fatalf("unrequested file = %+v", env)
	}
	// The list keeps the files' own order, so a reader can follow it against their Compose file;
	// what deserves a second look is carried by each path's LABEL, not by its position (the
	// approved prompt in the CLI design shows exactly that shape).
	if got, want := review.Paths(), []string{"certs/.env", "certs/tls.key"}; !slices.Equal(got, want) {
		t.Fatalf("review order = %v, want the files' own order %v", got, want)
	}
	review = serviceSecretReviewForApproval(t, repo, compose)
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}

	// An agent edits the compose file, which voids the approval, and a third secret appears. The
	// human is asked again: the two they already vouched for read as known, the third as new.
	write("certs/extra.pem", "-----BEGIN PRIVATE KEY-----\n")
	write(".agent/compose.yml", "services:\n  kc:\n    image: example/kc\n    volumes:\n      - \"../certs:/certs:ro\"\n    environment:\n      X: \"1\"\n")
	again, err := ReviewServiceSecrets(repo, compose)
	if err != nil || again == nil || len(again.Files) != 3 {
		t.Fatalf("review after the edit = %+v, err = %v; want every file asked again", again, err)
	}
	byPath = map[string]ReviewFile{}
	for _, f := range again.Files {
		byPath[f.Path] = f
	}
	if byPath["certs/tls.key"].New || byPath["certs/.env"].New {
		t.Fatalf("already-approved paths read as new: %+v", again.Files)
	}
	// Still the files' own order; "new since your last approval" is a label on the path, not a
	// promotion to the top of the list.
	if got, want := again.Paths(), []string{"certs/.env", "certs/extra.pem", "certs/tls.key"}; !slices.Equal(got, want) {
		t.Fatalf("review order after the edit = %v, want the files' own order %v", got, want)
	}
	extra := byPath["certs/extra.pem"]
	if !extra.New || extra.Requested {
		t.Fatalf("the new file = %+v", extra)
	}
}

// ReviewServiceSecrets returns the review a human must see before workspace's compose file (an
// absolute path inside it) hands services any secret-looking file, or nil when nothing is hidden
// or every hidden file is already approved for this exact content. A compose file the host would
// refuse to run is an error here too, so `coop up` reports the violation before asking anything.
func ReviewServiceSecrets(workspace, file string) (*ServiceSecretReview, error) {
	data, err := readValidatedCompose(file, workspace, false)
	if err != nil {
		return nil, err
	}
	return reviewServiceSecretsData(nil, workspace, file, data, false)
}

// A version 4 approval labels nothing on the review prompt and grants nothing: it is not read, and
// its file stays as it is.
func TestVersionFourServiceApprovalIsNotRead(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	compose := filepath.Join(repo, "compose.yml")
	body := []byte("services:\n  app:\n    image: example/app:1\n    volumes: [\"./tls.key:/key:ro\"]\n")
	if err := os.WriteFile(compose, body, 0o600); err != nil {
		t.Fatal(err)
	}
	canonical, rel, anchor, key, err := serviceApprovalScope(repo, compose, body, true)
	if err != nil {
		t.Fatal(err)
	}
	root, err := serviceApprovalRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeServiceApproval(root, key, ServiceApproval{Version: 4, Anchor: anchor, Digest: composeDigest(body), File: rel, Workspace: canonical, Paths: []string{"tls.key"}}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(root, key+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if last, ok := lastApprovalFor(repo, rel); ok || len(last.Paths) != 0 {
		t.Fatalf("lastApprovalFor read a version 4 approval: %v", last.Paths)
	}
	if _, ok := ApprovedServiceSecrets(repo, compose, body); ok {
		t.Fatal("a version 4 approval granted access")
	}
	if after, err := os.ReadFile(filepath.Join(root, key+".json")); err != nil || string(after) != string(before) {
		t.Fatalf("the approval changed or went: %v", err)
	}
}

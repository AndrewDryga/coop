package box

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func appleCleanupFixture(t *testing.T, script string) runtime.Runtime {
	t.Helper()
	cli := filepath.Join(t.TempDir(), "container")
	const status = `#!/bin/sh
if [ "$1" = system ]; then
 echo '{"status":"running","host":{"architecture":"arm64"},"paths":{"appRoot":"/a","installRoot":"/i"},"server":{"version":"1.7.1","commit":"a"},"client":{"version":"1.7.1"}}'
 exit 0
fi
`
	if err := os.WriteFile(cli, []byte(status+script), 0700); err != nil {
		t.Fatal(err)
	}
	rt, err := runtime.DetectContext(t.Context(), cli)
	if err != nil || !rt.AppleReady() {
		t.Fatalf("fixture: %v", err)
	}
	return rt
}

func TestAppleTagCleanupRequiresProof(t *testing.T) {
	const alias = "coop-apple-run:temporary"
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, list string
		removed    bool
	}{
		{"already gone", "[]", true},
		{"invalid inventory", "null", false},
		{"still present", fmt.Sprintf(`[{"configuration":{"name":"docker.io/library/%s"},"id":"%s"}]`, alias, id), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`case "$1 $2" in
  'image tag') exit 0 ;;
  'image inspect') echo '[{"id":"%s"}]' ;;
  'image rm') exit 1 ;;
  'image list') echo '%s' ;;
  *) exit 2 ;;
esac
`, id, tc.list)
			rt := appleCleanupFixture(t, script)
			release, err := pinAppleTag(t.Context(), rt, "source", alias, "sha256:"+id)
			if err != nil {
				t.Fatal(err)
			}
			if err = release(); (err == nil) != tc.removed {
				t.Fatalf("alias cleanup: %v", err)
			}
		})
	}
}

func TestAppleSettlementDuringAutoRemoval(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		gone       bool
	}{
		{"retired", "[]", true},
		{"replaced", `[{"id":"box","configuration":{"labels":{"coop.apple.network":"other"}}}]`, false},
		{"unreadable", "null", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`case "$1" in
 list)
  if mkdir "$0.seen" 2>/dev/null; then
    echo '[{"id":"box","configuration":{"labels":{"coop.apple.network":"run"}},"status":{"state":"stopped"}}]'
  else
    echo '%s'
  fi ;;
 rm) touch "$0.removed"; exit 1 ;;
 *) exit 2 ;;
esac
`, tc.next)
			rt := appleCleanupFixture(t, script)
			id, root, err := rt.AppleIdentity(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			r := networkstate.Execution{ID: "run", DaemonID: id, Endpoint: root, WorkloadStarted: true, Resources: []networkstate.Resource{{Role: "agent", Name: "box"}}}
			if _, err = settleAppleRun(t.Context(), rt, nil, r, false, nil); (err == nil) != tc.gone {
				t.Fatalf("settle: %v", err)
			}
			if _, err := os.Stat(rt.Name + ".removed"); !os.IsNotExist(err) {
				t.Fatal("forced removal raced auto-removal")
			}
		})
	}
}

// Setup compares the name after the probe with the one returned before launch.
// A toolchain alone doesn't select a project image for a filtered Apple run.
func TestAppleFilteredToolImage(t *testing.T) {
	raw := strings.Repeat("a", 64)
	rt := appleCleanupFixture(t, fmt.Sprintf(`[ "$1 $2" = "image inspect" ] || exit 1
echo '[{"id":"%s"}]'
`, raw))
	_, repo, capture := noDestinationsLaunch(t)
	base, id := appleBase(), "sha256:"+raw
	capture.QualificationID = appleQualification + id
	for _, prefix := range []string{"apple-stock-", "apple-smoke-"} {
		if err := capture.Store.ApproveProjectBuild(prefix+base, baseDefHash(), id); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		name, gotID, err := FilteredImage(t.Context(), rt, capture)
		if err != nil || name != want || gotID != id {
			t.Fatalf("before probe: %q %q %v, want %q %q", name, gotID, err, want, id)
		}
		if after, err := FilteredImageName(t.Context(), rt, repo); err != nil || after != name {
			t.Fatalf("after probe: %q %v, want %q", after, err, name)
		}
	}
	writeCopyFixture(t, filepath.Join(repo, ".tool-versions"), "golang 1.26.0\n")
	check(base)
	writeCopyFixture(t, filepath.Join(repo, ".agent", "Dockerfile"), "FROM "+base+"\n")
	tag := ImageForRepo(repo, base, "")
	inputs, err := appleInputs(t.Context(), repo, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := capture.Store.ApproveProjectBuild("apple-"+tag, inputs, id); err != nil {
		t.Fatal(err)
	}
	check(tag)
}

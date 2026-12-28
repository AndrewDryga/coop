package box

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// slowServices is a runtime whose db never becomes ready but stays in state: `compose up` waits as
// long as it is told to, then exits with status. It reports ready at once when it is told no limit.
func slowServices(t *testing.T, status int, state string) (shim, calls string) {
	t.Helper()
	prior := serviceReadyLimit
	serviceReadyLimit = time.Second
	t.Cleanup(func() { serviceReadyLimit = prior })
	calls = filepath.Join(t.TempDir(), "calls")
	shim = filepath.Join(t.TempDir(), "runtime")
	id := strings.Repeat("a", 64)
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(calls) + "\n" +
		"case \"$*\" in\n" +
		"  *'config --services'*) echo db ;;\n" +
		"  *'up -d --wait'*'--wait-timeout 1') sleep 1.1; echo 'application not healthy after 1s' >&2; exit " + strconv.Itoa(status) + " ;;\n" +
		"  'ps -q -a --no-trunc'*) echo " + id + " ;;\n" +
		"  'inspect --format'*) echo '{\"Service\":\"db\",\"ExitCode\":0," + state + "}' ;;\n" +
		"esac\n"
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return shim, calls
}

// A box launch gives up on services that never become ready and names them, also when Compose exits
// 0 as its limit ends the wait. The person's own coop up waits for as long as they let it.
func TestABoxLaunchStopsWaitingForServicesThatNeverBecomeReady(t *testing.T) {
	const definition = "services:\n  db:\n    image: postgres:18\n"
	const starting = `"Status":"running","Health":"starting"`
	for _, tc := range []struct {
		name, state string
		status      int
		owner       string // a loop's or editor session's own stack, which coop up does not start
	}{
		{"still starting, compose exits 1", starting, 1, ""},
		{"still starting, compose exits 0", starting, 0, ""},
		// What it depends on, such as a long migration, held it back for the whole limit.
		{"never started, compose exits 1", `"Status":"created","Health":""`, 1, ""},
		{"never started, compose exits 0", `"Status":"created","Health":""`, 0, "loop"},
		// With exit 1 Compose's own error names it.
		{"unhealthy, compose exits 0", `"Status":"running","Health":"unhealthy"`, 0, ""},
	} {
		t.Run("open, "+tc.name, func(t *testing.T) {
			repo, _ := writeCompose(t, definition)
			shim, _ := slowServices(t, tc.status, tc.state)
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open", AutoUp: true}
			said := captureStderr(t, func() {
				if code, err := Run(cfg, runtime.Runtime{Name: shim}, RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Network: true}); err != nil || code != 0 {
					t.Errorf("Run = %d, %v", code, err)
				}
			})
			if !strings.Contains(said, "not ready after 1s: db") {
				t.Fatalf("the launch does not name the service it gave up on:\n%s", said)
			}
		})
		t.Run("filtered, "+tc.name, func(t *testing.T) {
			repo, compose := writeCompose(t, definition)
			shim, _ := slowServices(t, tc.status, tc.state)
			services := &preparedFilteredServices{checkout: testServiceCheckout(t, repo), runtime: runtime.Runtime{Name: shim}, repo: repo, owner: tc.owner, file: compose,
				data: []byte(definition), selected: []string{"db"}, addresses: map[string]netip.Addr{"db": netip.MustParseAddr("172.31.0.16")}, cleanup: func() {}}
			err := services.start(t.Context())
			if !errors.As(err, new(*ServicesNotStarted)) || !strings.Contains(err.Error(), "not ready after 1s: db") || strings.Contains(err.Error(), "(run 'coop up' to retry)") != (tc.owner == "") {
				t.Fatalf("start = %v, want services that did not start, named, and coop up as the next step only for its own services", err)
			}
		})
	}
	t.Run("coop up", func(t *testing.T) {
		repo, compose := writeCompose(t, definition)
		shim, calls := slowServices(t, 1, starting)
		start, err := LockComposeStart(t.Context(), runtime.Runtime{Name: shim}, repo)
		if err != nil {
			t.Fatal(err)
		}
		defer start.Release()
		if _, err := start.Up(compose, nil, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		if data, _ := os.ReadFile(calls); bytes.Contains(data, []byte("--wait-timeout")) {
			t.Fatalf("coop up got a limit:\n%s", data)
		}
	})
	t.Run("Apple", func(t *testing.T) {
		slowServices(t, 1, starting)
		step := appleStep{name: "db", check: []string{"ready"}, startup: time.Hour, grace: time.Hour}
		ctx := context.WithValue(t.Context(), boxLaunchStartKey{}, true)
		if err := step.wait(ctx, nil, "", "", false); err == nil || err.Error() != "not ready after 1s: db" {
			t.Fatalf("wait = %v", err)
		}
	})
}

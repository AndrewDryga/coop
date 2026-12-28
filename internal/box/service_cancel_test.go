package box

import (
	"context"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// slowServiceRuntime answers like Compose with one db service whose `up` never finishes. It creates
// the returned file when that `up` begins.
func slowServiceRuntime(t *testing.T) (runtime.Runtime, string) {
	t.Helper()
	dir := t.TempDir()
	shim, begun := filepath.Join(dir, "rt"), filepath.Join(dir, "begun")
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"  *\"config --services\"*) echo db ;;\n" +
		"  *\"up -d --wait\"*) : > " + strconv.Quote(begun) + "; exec sleep 60 ;;\nesac\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}, begun
}

// stopOnceBegun cancels a start once its `up` runs, and fails if the start then waits for it.
func stopOnceBegun(t *testing.T, begun string, start func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- start(ctx) }()
	for {
		if _, err := os.Stat(begun); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the start ended before Compose began: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stopped start reported success")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the start still waited for its services after it was stopped")
	}
}

// Ctrl-C reaches co:op, never Compose, which runs in its own process group. A start that ignored its
// context kept a stopped launch waiting until every service was healthy.
func TestCancelStopsTheWaitForServices(t *testing.T) {
	t.Run("open", func(t *testing.T) {
		repo := testComposeRepoWithServices(t, "db")
		rt, begun := slowServiceRuntime(t)
		stopOnceBegun(t, begun, func(ctx context.Context) error {
			_, err := startServicesFileContext(ctx, rt, repo, ComposeFileAt(repo, filepath.Join(".agent", "compose.yml")), "", "", nil, io.Discard, io.Discard, false, true, nil, nil)
			return err
		})
	})
	t.Run("filtered", func(t *testing.T) {
		repo := t.TempDir()
		compose := filepath.Join(repo, "compose.yml")
		if err := os.WriteFile(compose, []byte("services:\n  db:\n    image: app:1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
		if err != nil {
			t.Fatal(err)
		}
		id := strings.Repeat("c", 64)
		docker := &filteredDaemonFixture{
			networkMembers:  map[string]netip.Addr{id: netip.MustParseAddr("172.31.0.2")},
			composeServices: map[string]string{"db": id},
			extraNetworks: []runtime.DockerNetwork{{Name: ComposeProject(repo) + "_filtered", Internal: true, IsolatedGateway: true,
				Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")}}},
		}
		rt, begun := slowServiceRuntime(t)
		_, _, _, prepared, err := resolveServiceBindings(t.Context(), docker, rt, RunSpec{Repo: repo}, compose,
			&networkstate.Approval{Services: digests}, serviceGrants(servicePolicy(t, "db")), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(prepared.cleanup)
		stopOnceBegun(t, begun, prepared.start)
	})
}

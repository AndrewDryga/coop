package box

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
)

// TestAppendPublish: with egress open, a serve port becomes a localhost -p to its deterministic host
// port; egress off or no serve config publishes nothing. The port probe is injected rather than
// bound for real: the host-port window overlaps the OS ephemeral range, so claiming the assigned
// port made this test contend with every other process on the machine — and both branches now run
// on every machine instead of skipping when the port happened to be taken.
func TestAppendPublish(t *testing.T) {
	repo := t.TempDir()
	host := project.HostPort(repo, 5173)
	spec := RunSpec{Repo: repo, servePorts: []int{5173}}
	free := func(int) bool { return true }
	inUse := func(int) bool { return false }

	// egress open + a free host port → -p 127.0.0.1:<host>:5173
	got := appendPublish(nil, &config.Config{Egress: "open"}, spec, free)
	if joined := strings.Join(got, " "); !strings.Contains(joined, "-p") || !strings.Contains(joined, fmt.Sprintf("127.0.0.1:%d:5173", host)) {
		t.Errorf("egress-open publish = %v, want a -p 127.0.0.1:%d:5173", got, host)
	}
	// the box learns its host-facing URL for the port.
	if !strings.Contains(strings.Join(got, " "), fmt.Sprintf("COOP_SERVE_URL_5173=http://localhost:%d", host)) {
		t.Errorf("publish should inject COOP_SERVE_URL_5173: %v", got)
	}

	// An occupied assigned port cannot be published by this box, but its deterministic URL remains
	// available for workspace-aware tooling (for example when the host dev server owns it).
	occupied := appendPublish(nil, &config.Config{Egress: "open"}, spec, inUse)
	joined := strings.Join(occupied, " ")
	if strings.Contains(joined, "-p") {
		t.Errorf("occupied port must not be published: %v", occupied)
	}
	if !strings.Contains(joined, fmt.Sprintf("COOP_SERVE_URL_5173=http://localhost:%d", host)) {
		t.Errorf("occupied port lost its assigned URL: %v", occupied)
	}

	// A fork inherits serve.ports from its PolicyRepo but allocates the host port from its OWN
	// workspace path — so it never collides with the parent (that's the fork-distinct-ports fix).
	forkWs := t.TempDir()
	forkHost := project.HostPort(forkWs, 5173)
	if forkHost == host {
		t.Skip("workspace-path hash collided (astronomically unlikely) — can't prove distinctness")
	}
	forkGot := strings.Join(appendPublish(nil, &config.Config{Egress: "open"}, RunSpec{Repo: forkWs, PolicyRepo: repo, servePorts: []int{5173}}, free), " ")
	if !strings.Contains(forkGot, fmt.Sprintf("127.0.0.1:%d:5173", forkHost)) {
		t.Errorf("a fork must publish on its own host port %d (from its workspace), got %v", forkHost, forkGot)
	}
	if strings.Contains(forkGot, fmt.Sprintf("127.0.0.1:%d:5173", host)) {
		t.Errorf("a fork must NOT reuse the policy repo's host port %d, got %v", host, forkGot)
	}

	// egress not open → nothing published (-p can't bind under --network none).
	if got := appendPublish(nil, &config.Config{Egress: "none"}, spec, free); len(got) != 0 {
		t.Errorf("egress-off must not publish, got %v", got)
	}

	// no serve config → nothing published.
	if got := appendPublish(nil, &config.Config{Egress: "open"}, RunSpec{Repo: t.TempDir()}, free); len(got) != 0 {
		t.Errorf("no serve config must not publish, got %v", got)
	}
}

// Every publishing path (open, native broker, filtered controller) tells the person the same thing:
// a warning naming the port this box binds for a skipped port, and the host link for a published one.
func TestAnnounceServePlanNamesEachOutcome(t *testing.T) {
	out := captureStderr(t, func() {
		newLaunchSections(RunSpec{}).announceServePlan([]servePublication{
			{Port: 3000, Host: 42076, Published: true},
			{Port: 5173, Host: 56119, Bind: 41234},
		}, project.Serve{})
	})
	for _, want := range []string{"Available on this host", "http://localhost:42076 → box port 3000", "Could not publish box port 5173", "Host port 41234 is already in use."} {
		if !strings.Contains(out, want) {
			t.Errorf("announcement lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "5173 → ") || strings.Contains(out, "42076 is already") {
		t.Errorf("announcement mixed up the two ports:\n%s", out)
	}
	if !strings.Contains(out, "start the box again.\n\nAvailable on this host\n") {
		t.Errorf("warning runs into the published links: %q", out)
	}
}

func TestDevServerLaunchSeparatesSetupLinksAndAppOutput(t *testing.T) {
	pinLaunchClock(t)
	serve := project.Serve{
		Ports: []int{3000, 8083},
		Named: []project.ServePort{{Port: 3000, Name: "web"}, {Port: 8083, Name: "mqtt", Scheme: "ws"}},
	}
	out := captureStderr(t, func() {
		s := newLaunchSections(RunSpec{ActivityLabel: "Dev server", Cmd: []string{"sh", ".agent/web-dev.sh"}})
		s.secrets(2, 0)
		s.announceServePlan([]servePublication{
			{Port: 3000, Host: 51304, Published: true},
			{Port: 8083, Host: 26917, Published: true},
		}, serve)
		s.starting()
	})
	want := "Protecting secrets\n  ✓ 2 secret paths hidden from the box\n\n" +
		"Available on this host\n  web   http://localhost:51304 → box port 3000\n" +
		"  mqtt  ws://localhost:26917 → box port 8083\n\n" +
		"Starting dev server · setup took 0s\n\n"
	if out != want {
		t.Fatalf("dev server setup = %q, want %q", out, want)
	}
}

// TestHostPortFree covers the seam's production side — the probe appendPublish is given in Run. The
// port comes from the OS (:0), never from a fixed number, so the test cannot collide with anything.
func TestHostPortFree(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if hostPortFree(port) {
		t.Errorf("host port %d is held by this test's listener, want not free", port)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if !hostPortFree(port) {
		t.Errorf("host port %d was released, want free", port)
	}
}

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/AndrewDryga/coop/internal/networkgateway"
)

// The relay listens only at the release's socket path: a caller naming another path gets nothing
// made anywhere.
func TestSSHAgentRelayListensOnlyAtTheFixedPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.sock")
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	os.Args = []string{"coop-net", "ssh-agent-relay", path}
	if err := run(); err != networkgateway.Failure("ssh_agent_socket_invalid") {
		t.Fatalf("run = %v, want ssh_agent_socket_invalid", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("a socket was made at a caller's path: %v", err)
	}
}

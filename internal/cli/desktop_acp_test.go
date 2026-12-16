package cli

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestDesktopACPHostSharesOnlyRecovery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := box.NetworkStatePath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := networkstate.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var replies bytes.Buffer
	if code := desktopACPHost(strings.NewReader("DD"), &replies); code != 0 || replies.String() != "++" {
		t.Fatalf("two launches: exit %d, replies %q", code, replies.String())
	}
	if err := os.WriteFile(filepath.Join(root, "execution-"+strings.Repeat("a", 32)+".json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	replies.Reset()
	if code := desktopACPHost(strings.NewReader("D!"), &replies); code != 1 || replies.String() != "~" {
		t.Fatalf("partial inventory then invalid request: exit %d, replies %q", code, replies.String())
	}
}

func TestDesktopRecoveryFallsBackOnceOnLostHost(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		local       int
	}{
		{"shared", "+", 0},
		{"partial", "~", 0},
		{"failed", "-", 1},
		{"disconnected", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := stubRecoverNetworkRuns(t, nil, nil)
			worker, host := net.Pipe()
			defer worker.Close()
			request := make(chan byte, 1)
			go func() {
				defer host.Close()
				var b [1]byte
				_, _ = io.ReadFull(host, b[:])
				request <- b[0]
				if tc.reply != "" {
					_, _ = io.WriteString(host, tc.reply)
				}
			}()
			a := &app{rt: runtime.Runtime{Name: "docker"}, desktopRecovery: worker}
			a.recoverDesktopACP()
			a.settleInterruptedFilteredRuns()
			if got := <-request; got != 'D' || *calls != tc.local {
				t.Fatalf("request = %q, local scans = %d, want %d", got, *calls, tc.local)
			}
		})
	}
}

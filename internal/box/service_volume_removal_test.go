package box

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// Deleting a large volume can take minutes, so coop down gives the removal no time limit. A Docker
// that stopped answering must not hold the command, and stopping coop must not leave its client behind.
func TestVolumeRemovalEndsWithDockerOrWithCoop(t *testing.T) {
	prior := volumeRemovalCheck
	volumeRemovalCheck = 10 * time.Millisecond
	t.Cleanup(func() { volumeRemovalCheck = prior })
	docker := func(t *testing.T, info, remove string) (runtime.Runtime, string) {
		dir := t.TempDir()
		shim, state := filepath.Join(dir, "docker"), filepath.Join(dir, "state")
		script := "#!/bin/sh\nstate=" + strconv.Quote(state) + "\ncase \"$1\" in\ninfo) " + info + " ;;\nvolume) " + remove + " ;;\nesac\n"
		if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return runtime.Runtime{Name: shim}, state
	}
	removal := func(t *testing.T, rt runtime.Runtime) <-chan error {
		done := make(chan error, 1)
		go func() { done <- removeServiceVolumes(rt, []ServiceVolume{{Name: "data"}}, io.Discard, io.Discard) }()
		return done
	}
	ended := func(t *testing.T, done <-chan error) error {
		select {
		case err := <-done:
			return err
		case <-time.After(30 * time.Second):
			t.Fatal("the removal still waits")
			return nil
		}
	}

	t.Run("Docker stopped answering", func(t *testing.T) {
		rt, _ := docker(t, "exit 1", "exec sleep 60")
		if err := ended(t, removal(t, rt)); !errors.Is(err, runtime.ErrDaemonUnavailable) {
			t.Fatalf("removal = %v, want a Docker that does not answer", err)
		}
	})
	t.Run("a slow removal", func(t *testing.T) {
		// Ends only after Docker answered five probes, two in a row unanswered.
		rt, _ := docker(t, `echo x >> "$state"; n=$(wc -l < "$state"); [ "$n" -ne 2 ] && [ "$n" -ne 3 ]`,
			`while [ ! -e "$state" ] || [ "$(wc -l < "$state")" -lt 6 ]; do sleep .01; done`)
		if err := ended(t, removal(t, rt)); err != nil {
			t.Fatalf("a removal Docker was still doing failed: %v", err)
		}
	})
	t.Run("coop is stopped", func(t *testing.T) {
		rt, state := docker(t, "exit 0", `echo $$ > "$state.new"; mv "$state.new" "$state"; exec sleep 60`)
		done := removal(t, rt)
		wait.For(t, "the removal to begin", func() bool { return exists(state) })
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := ended(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("removal = %v, want it stopped", err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(mustReadFile(t, state))))
		if err != nil || syscall.Kill(pid, 0) == nil {
			t.Fatalf("the runtime client %d outlived the stop (%v)", pid, err)
		}
	})
}

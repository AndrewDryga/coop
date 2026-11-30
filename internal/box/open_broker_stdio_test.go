package box

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestOpenBrokerReadinessReleasesItsReader(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         string // the error's end; "" when the helper must be ready
	}{
		{"ready", "printf '127.0.0.1\\n'; while read -r line; do :; done", ""},
		{"invalid address", "printf 'invalid\\n'; while read -r line; do :; done", "named no usable address"},
		// The output closes before the exit is seen; that is still a stop, told in the helper's words.
		{"early exit", "echo 'broker: listen failed' >&2; exit 7", "stopped before it was ready: broker: listen failed"},
		{"timeout", "while read -r line; do :; done", "no agent started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := &tailBuffer{max: 8 << 10}
			helper, err := (runtime.Runtime{Name: "sh"}).StartHelper(stderr, "-c", tc.script)
			if err != nil {
				t.Fatal(err)
			}
			broker := &openBroker{helper: helper, stderr: stderr}
			t.Cleanup(func() {
				if err := broker.stop(runtime.Runtime{Name: "true"}); err != nil {
					t.Errorf("stop: %v", err)
				}
			})
			// No stdout is ever written by the timeout fixture; this is its actual deadline.
			timeout := time.Minute
			if tc.name == "timeout" {
				timeout = 10 * time.Millisecond
			}
			err = broker.waitReadyWithin(startedChannel(), time.Minute, timeout)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasSuffix(err.Error(), tc.want)) {
				t.Fatalf("readiness = %v, want error ending %q", err, tc.want)
			}
			if _, err := helper.Stdout.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("readiness reader remains open: %v", err)
			}
		})
	}
}

// The helper's ready limit counts from Docker's start, not from `docker run`: a loaded host's slow
// start must not use it up, while a started helper that stays silent still times out.
func TestOpenBrokerReadinessCountsFromDockersStart(t *testing.T) {
	const readyLimit = 50 * time.Millisecond
	start := func(t *testing.T, script string) (*openBroker, *runtime.Helper) {
		stderr := &tailBuffer{max: 8 << 10}
		helper, err := (runtime.Runtime{Name: "sh"}).StartHelper(stderr, "-c", script)
		if err != nil {
			t.Fatal(err)
		}
		broker := &openBroker{helper: helper, stderr: stderr}
		t.Cleanup(func() {
			if err := broker.stop(runtime.Runtime{Name: "true"}); err != nil {
				t.Errorf("stop: %v", err)
			}
		})
		return broker, helper
	}
	for _, tc := range []struct {
		name, script string
		want         string // the error's end; "" when the helper must be ready
	}{
		// Prints its address as soon as the test lets it, right after the late start.
		{"slow start then ready", "read -r line; printf '127.0.0.1\\n'; while read -r line; do :; done", ""},
		{"started, never ready", "while read -r line; do :; done", "did not become ready within " + readyLimit.String() + "; no agent started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broker, helper := start(t, tc.script)
			started := make(chan struct{})
			go func() {
				time.Sleep(5 * readyLimit)
				close(started)
				_, _ = helper.Stdin.Write([]byte("go\n"))
			}()
			err := broker.waitReadyWithin(started, time.Minute, readyLimit)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasSuffix(err.Error(), tc.want)) {
				t.Fatalf("readiness = %v, want error ending %q", err, tc.want)
			}
		})
	}
	t.Run("never started", func(t *testing.T) {
		broker, _ := start(t, "while read -r line; do :; done")
		err := broker.waitReadyWithin(make(chan struct{}), readyLimit, time.Minute)
		if err == nil || !strings.Contains(err.Error(), "container did not start within "+readyLimit.String()) {
			t.Fatalf("unstarted helper = %v, want the start timeout", err)
		}
	})
}

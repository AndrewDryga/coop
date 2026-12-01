package runtime

import (
	"context"
	"errors"
	"testing"
	"time"
)

// An exec passes its process's exit status through the Docker client, so a watch can tell a
// status the process chose apart from a client that failed. The status is the only fact kept.
func TestExitStatusKeepsTheProcessStatus(t *testing.T) {
	for _, want := range []int{1, 3} {
		_, err := dockerCommandOutput(context.Background(), "/bin/sh", nil, 10*time.Second, 1024, false, "-c", "echo private >&2; exit "+string(rune('0'+want)))
		if got := ExitStatus(err); got != want {
			t.Fatalf("ExitStatus = %d, want %d (%v)", got, want, err)
		}
		if err.Error() != (dockerFailure{}).Error() {
			t.Fatalf("the failure text carries client output: %q", err)
		}
	}
	if ExitStatus(errors.New("Docker evidence source unavailable")) != 0 || ExitStatus(nil) != 0 {
		t.Fatal("a non-command error has an exit status")
	}
}

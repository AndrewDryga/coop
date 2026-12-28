package cli

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// Ctrl-C while the volumes are being deleted exits 130, as it did when it ended coop itself.
func TestDownInterruptedWhileDeletingVolumesExits130(t *testing.T) {
	a := &app{rt: runtime.Runtime{Name: "docker"}, rtSet: true}
	for err, want := range map[error]int{
		fmt.Errorf("stopped: %w", context.Canceled):  130,
		errors.New("volume rm exited with status 1"): 1,
	} {
		_ = captureStderr(t, func() {
			if code, reportedErr := a.downResult(err, true, []box.ServiceVolume{{Name: "data"}}); code != want || reportedErr == nil {
				t.Errorf("downResult(%v) = %d, %v; want %d", err, code, reportedErr, want)
			}
		})
	}
}

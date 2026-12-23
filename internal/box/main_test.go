package box

import (
	"fmt"
	"os"
	"testing"

	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/teststate"
)

// TestMain keeps the package's tests out of the developer's real Coop state.
var cleanupFilesystemRuntime func() error

// beginFilesystemRuntime runs before the tests of a live build, for what its cleanup compares with.
var beginFilesystemRuntime func() error

// realServiceStartsNeedBarrier is the host check TestMain replaces, for a test that asks it.
var realServiceStartsNeedBarrier = serviceStartsNeedBarrier

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == ApplePublishCommand {
		os.Exit(RunApplePublisher(os.Args[2:]))
	}
	// Whether a service start waits for the boxes in its workspace depends on the host (kernel filesystem
	// protection); the package's tests pick it, and expect the wait unless a test says otherwise.
	serviceStartsNeedBarrier = func(runtime.Runtime, string) bool { return true }
	ownsState := os.Getenv("COOP_TEST_STATE_ROOT") == ""
	os.Exit(teststate.Isolate(func() int {
		if code, ok := runLifelineTestProcess(); ok {
			return code
		}
		if ownsState && beginFilesystemRuntime != nil {
			if err := beginFilesystemRuntime(); err != nil {
				fmt.Fprintln(os.Stderr, "filesystem controllers could not be listed before the tests:", err)
				return 1
			}
		}
		code := m.Run()
		if ownsState && cleanupFilesystemRuntime != nil {
			if err := cleanupFilesystemRuntime(); err != nil {
				// Returning through Isolate would erase the only receipts for a retry.
				fmt.Fprintf(os.Stderr, "filesystem cleanup failed, test state retained at %s: %v\n", teststate.Dir(), err)
				os.Exit(1)
			}
		}
		return code
	}))
}

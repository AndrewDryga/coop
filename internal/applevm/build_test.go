package applevm

import (
	"context"
	"os"
	"testing"

	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestAppleBootAssets(t *testing.T) {
	dir := os.Getenv("COOP_TEST_APPLE_BOOT")
	if dir == "" {
		t.Skip("needs an isolated Apple Container installation")
	}
	rt, err := runtime.Detect("container")
	if err != nil {
		t.Fatal(err)
	}
	boot, err := Ensure(context.Background(), rt, dir, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if verifyKernel(boot.Kernel) != nil || rt.ImageID(boot.Image) == "" {
		t.Fatal("missing boot assets")
	}
	again, err := EnsureForLaunch(t.Context(), rt, dir, func(message string) {
		t.Errorf("unexpected warm preparation: %s", message)
	})
	if err != nil || again != boot {
		t.Fatalf("warm launch returned %+v, %v, want %+v", again, err, boot)
	}
	t.Log(boot)
}

func TestRejectChangedKernel(t *testing.T) {
	path := t.TempDir() + "/Image"
	for name, data := range map[string]string{path: "image", path + ".sha256": digest([]byte("image"))} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if verifyKernel(path) == nil {
		t.Fatal("accepted replaced kernel")
	}
}

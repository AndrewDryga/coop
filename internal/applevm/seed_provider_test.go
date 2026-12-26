//go:build providerlivee2e

package applevm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSeedProviderBoot(t *testing.T) {
	host := t.TempDir()
	seed := filepath.Join(host, "coop")
	source := filepath.Join(seed, "apple-vm")
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Image-" + kernelHash[:32], strings.TrimPrefix(initImage(), "coop-vminit:") + ".id", "unrelated"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, override := range []string{"", seed} {
		t.Setenv("COOP_TEST_APPLE_BOOT", override)
		local := t.TempDir()
		if err := SeedProviderBoot(host, local); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(local, "coop", "apple-vm")
		files, err := os.ReadDir(dest)
		if err != nil || len(files) != 2 {
			t.Fatalf("boot files: %v %v", files, err)
		}
		for _, file := range files {
			data, err := os.ReadFile(filepath.Join(dest, file.Name()))
			if err != nil || file.Name() == "unrelated" || string(data) != file.Name() {
				t.Fatalf("unexpected boot asset %s: %v", file.Name(), err)
			}
		}
	}
	t.Setenv("COOP_TEST_APPLE_BOOT", t.TempDir())
	if err := SeedProviderBoot(host, t.TempDir()); err == nil {
		t.Fatal("ignored a missing explicit seed")
	}
}

//go:build acpe2e || boxruntimee2e || filesystemruntimee2e || reviewwritee2e || networkruntimee2e || providerlivee2e

package applevm

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// SeedProviderBoot keeps an open-network provider probe from spending its
// version-check deadline building a kernel. Filtered probes already use the
// host state home. Copy only the two boot inputs into disposable state.
func SeedProviderBoot(hostState, localState string) error {
	seed := os.Getenv("COOP_TEST_APPLE_BOOT")
	if seed == "" {
		seed = filepath.Join(hostState, "coop")
	}
	return SeedTestBoot(seed, filepath.Join(localState, "coop"))
}

// SeedTestBoot reuses just the kernel and init identity in disposable test
// homes. Ensure still checks the kernel digest and installed image at launch.
func SeedTestBoot(seed, local string) error {
	if seed == "" {
		return nil
	}
	if !filepath.IsAbs(seed) || !filepath.IsAbs(local) {
		return errors.New("expected absolute Apple boot directories")
	}
	src, err := os.OpenRoot(filepath.Join(seed, "apple-vm"))
	if err != nil {
		return err
	}
	defer src.Close()
	dst := filepath.Join(local, "apple-vm")
	if err := os.MkdirAll(dst, 0700); err != nil {
		return err
	}
	for name, limit := range map[string]int64{
		"Image-" + kernelHash[:32]:                              128 << 20,
		strings.TrimPrefix(initImage(), "coop-vminit:") + ".id": 128,
	} {
		path := filepath.Join(dst, name)
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		info, err := src.Lstat(name)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > limit {
			return errors.New("invalid Apple boot asset")
		}
		file, err := src.Open(name)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(file, limit+1))
		file.Close()
		if err != nil {
			return err
		}
		if int64(len(data)) != info.Size() {
			return errors.New("source Apple boot asset changed while copying")
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			return err
		}
	}
	return nil
}

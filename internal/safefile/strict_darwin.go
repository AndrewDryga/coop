package safefile

import (
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Older kernels could ignore an unknown open flag. Restrict the single
// lookup to macOS 13+ and use the component walk on anything unrecognized.
var noFollowAny = func() bool {
	version, err := unix.Sysctl("kern.osrelease")
	major, _, _ := strings.Cut(version, ".")
	n, parse := strconv.Atoi(major)
	return err == nil && parse == nil && n >= 22
}()

func strictOpen(dir int, name string, flags int) (int, error) {
	if !noFollowAny {
		return -1, unix.ENOTSUP
	}
	return unix.Openat(dir, name, flags&^unix.O_NOFOLLOW|unix.O_NOFOLLOW_ANY, 0)
}

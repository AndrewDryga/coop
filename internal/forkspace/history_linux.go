package forkspace

import (
	"time"

	"golang.org/x/sys/unix"
)

// Created is when the file or folder at path was made, or zero where the disk
// does not say. It does not follow a link.
func Created(path string) time.Time {
	var stat unix.Statx_t
	if unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &stat) != nil || stat.Mask&unix.STATX_BTIME == 0 || stat.Btime.Sec <= 0 {
		return time.Time{}
	}
	return time.Unix(stat.Btime.Sec, int64(stat.Btime.Nsec)).UTC()
}

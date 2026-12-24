package forkspace

import (
	"syscall"
	"time"
)

func anchorCreated(path string) time.Time {
	var stat syscall.Stat_t
	if syscall.Lstat(path, &stat) != nil || stat.Birthtimespec.Sec <= 0 {
		return time.Time{}
	}
	return time.Unix(stat.Birthtimespec.Unix()).UTC()
}
